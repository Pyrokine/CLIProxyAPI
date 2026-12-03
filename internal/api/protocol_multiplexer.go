package api

import (
	"bufio"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

func normalizeHTTPServeError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func normalizeListenerError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (s *Server) trackRedisConnection(conn net.Conn) bool {
	if s == nil || conn == nil {
		return false
	}
	s.redisConnectionsMu.Lock()
	defer s.redisConnectionsMu.Unlock()
	if s.stopping.Load() {
		return false
	}
	if s.redisConnections == nil {
		s.redisConnections = make(map[net.Conn]struct{})
	}
	s.redisConnections[conn] = struct{}{}
	s.redisConnectionsWG.Add(1)
	return true
}

func (s *Server) untrackRedisConnection(conn net.Conn) {
	if s == nil || conn == nil {
		return
	}
	s.redisConnectionsMu.Lock()
	_, tracked := s.redisConnections[conn]
	if tracked {
		delete(s.redisConnections, conn)
	}
	s.redisConnectionsMu.Unlock()
	if tracked {
		s.redisConnectionsWG.Done()
	}
}

func (s *Server) closeRedisConnections(match func(net.Conn) bool) {
	if s == nil {
		return
	}
	s.redisConnectionsMu.Lock()
	connections := make([]net.Conn, 0, len(s.redisConnections))
	for conn := range s.redisConnections {
		if match == nil || match(conn) {
			connections = append(connections, conn)
		}
	}
	s.redisConnectionsMu.Unlock()
	for _, conn := range connections {
		if errClose := conn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			log.Debugf("failed to close Redis connection: %v", errClose)
		}
	}
}

func (s *Server) acceptMuxConnections(listener net.Listener, httpListener *muxListener) error {
	if s == nil || listener == nil {
		return net.ErrClosed
	}

	var httpClosed <-chan struct{}
	if httpListener != nil {
		httpClosed = httpListener.closeCh
	}
	var retryDelay time.Duration
	for !s.stopping.Load() {
		conn, errAccept := listener.Accept()
		if errAccept != nil {
			var temporary net.Error
			//lint:ignore SA1019 Listeners can report a retryable Accept error without a timeout.
			if errors.Is(errAccept, net.ErrClosed) || !errors.As(errAccept, &temporary) || !temporary.Temporary() {
				return errAccept
			}
			if retryDelay == 0 {
				retryDelay = 5 * time.Millisecond
			} else {
				retryDelay = min(2*retryDelay, time.Second)
			}
			log.Warnf("shared listener accept error: %v; retrying in %v", errAccept, retryDelay)
			timer := time.NewTimer(retryDelay)
			select {
			case <-httpClosed:
				timer.Stop()
				return net.ErrClosed
			case <-timer.C:
			}
			continue
		}
		retryDelay = 0
		if conn == nil {
			continue
		}

		// Dispatch each connection to a goroutine so that slow/idle clients
		// cannot block the accept loop. Previously, TLS handshake and
		// reader.Peek(1) were performed inline; an idle TCP connection that
		// never sent bytes would block Peek indefinitely, preventing all
		// subsequent connections from being accepted (issue #3267).
		go s.routeMuxConnection(conn, httpListener)
	}
	return net.ErrClosed
}

// routeMuxConnection performs per-connection protocol detection and routing.
func (s *Server) routeMuxConnection(conn net.Conn, httpListener *muxListener) {
	// Limit how long an idle connection can wait for protocol detection.
	const muxSniffDeadline = 10 * time.Second
	_ = conn.SetReadDeadline(time.Now().Add(muxSniffDeadline))

	var proto string
	tlsConn, isTLS := conn.(*tls.Conn)
	if isTLS {
		if errHandshake := tlsConn.Handshake(); errHandshake != nil {
			if errClose := conn.Close(); errClose != nil {
				log.Errorf("failed to close connection after TLS handshake error: %v", errClose)
			}
			return
		}
		proto = strings.TrimSpace(tlsConn.ConnectionState().NegotiatedProtocol)
	}

	httpConn := conn
	if proto != "h2" && proto != "http/1.1" {
		reader := bufio.NewReader(conn)
		prefix, errPeek := reader.Peek(1)
		if errPeek != nil {
			if errClose := conn.Close(); errClose != nil {
				log.Errorf("failed to close connection after protocol peek failure: %v", errClose)
			}
			return
		}

		if isRedisRESPPrefix(prefix[0]) {
			if !s.trackRedisConnection(conn) {
				_ = conn.Close()
				return
			}
			defer s.untrackRedisConnection(conn)
			_ = conn.SetReadDeadline(time.Time{})
			s.handleRedisConnection(conn, reader)
			return
		}

		buffered := &bufferedConn{Conn: conn, reader: reader}
		httpConn = buffered
		if isTLS {
			httpConn = &bufferedTLSConn{bufferedConn: buffered, tlsConn: tlsConn}
		}
	}

	if httpListener == nil {
		if errClose := conn.Close(); errClose != nil {
			log.Errorf("failed to close connection without HTTP listener: %v", errClose)
		}
		return
	}

	// Clear the sniff deadline before Serve can install its own deadlines.
	_ = conn.SetReadDeadline(time.Time{})
	if errPut := httpListener.put(httpConn); errPut != nil {
		log.Debugf("failed to route HTTP connection: %v", errPut)
		if errClose := conn.Close(); errClose != nil {
			log.Errorf("failed to close connection after HTTP routing failure: %v", errClose)
		}
	}
}
