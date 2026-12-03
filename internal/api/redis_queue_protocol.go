package api

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/redisqueue"
	log "github.com/sirupsen/logrus"
)

const (
	redisUsageChannel              = "usage"
	redisErrorsChannel             = "errors"
	redisMaxArrayLength            = 16
	redisMaxBulkStringSize         = 1 << 20
	redisMaxLineSize               = 4096
	redisMaxCommandBytes           = 4 << 20
	redisCommandReadTimeout        = 10 * time.Second
	redisDefaultWriteTimeout       = 5 * time.Second
	redisNoAuthMessage             = "NOAUTH Authentication required."
	redisUnauthorizedMessage       = "ERR Unauthorized"
	redisAuthRateLimitErrorMessage = "ERR too many authentication failures, please try again later"
)

var redisSubscriptionWriteTimeout = redisDefaultWriteTimeout

var errRedisCommandTooLarge = errors.New("command exceeds maximum size")

type redisSubscriptionCommand struct {
	args []string
	err  error
}

func isRedisRESPPrefix(prefix byte) bool {
	switch prefix {
	case '*', '$', '+', '-', ':':
		return true
	default:
		return false
	}
}

func (s *Server) handleRedisConnection(conn net.Conn, reader *bufio.Reader) {
	if s == nil || conn == nil || s.stopping.Load() {
		return
	}
	if reader == nil {
		reader = bufio.NewReader(conn)
	}

	clientIP, localClient := resolveRemoteIP(conn.RemoteAddr())
	authed := false
	writer := bufio.NewWriter(conn)
	defer func() {
		if errClose := conn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			log.Errorf("redis connection close error: %v", errClose)
		}
	}()

	if redisConnectionRequiresTLS(s, conn) {
		_ = writeRedisError(writer, "ERR TLS required for redis usage output")
		_ = writer.Flush()
		return
	}

	flush := func() bool {
		if errFlush := writer.Flush(); errFlush != nil {
			log.Errorf("redis protocol flush error: %v", errFlush)
			return false
		}
		return true
	}

	if cfg := s.configSnapshot(); cfg != nil && cfg.Home.Enabled {
		_ = writeRedisError(writer, "ERR redis usage output disabled in home mode")
		_ = writer.Flush()
		return
	}

	for {
		if s.stopping.Load() || !s.managementRoutesEnabled.load() {
			return
		}

		args, errRead := readRedisCommand(conn, reader)
		if errRead != nil {
			if !errors.Is(errRead, io.EOF) {
				if errDeadline := conn.SetWriteDeadline(time.Now().Add(redisDefaultWriteTimeout)); errDeadline != nil {
					log.Debugf("redis protocol set error response deadline: %v", errDeadline)
					return
				}
				_ = writeRedisError(writer, "ERR "+errRead.Error())
				flush()
			}
			return
		}
		if len(args) == 0 {
			_ = writeRedisError(writer, "ERR empty command")
			if !flush() {
				return
			}
			continue
		}

		cmd := strings.ToUpper(strings.TrimSpace(args[0]))

		if cmd != "AUTH" && !authed {
			if s.mgmt != nil {
				_, statusCode, _ := s.mgmt.AuthenticateManagementKey(clientIP, localClient, "")
				if statusCode == http.StatusTooManyRequests {
					_ = writeRedisError(writer, redisAuthRateLimitErrorMessage)
				} else {
					_ = writeRedisError(writer, redisNoAuthMessage)
				}
			} else {
				_ = writeRedisError(writer, redisNoAuthMessage)
			}
			if !flush() {
				return
			}
			continue
		}

		switch cmd {
		case "AUTH":
			password, ok := parseAuthPassword(args)
			if !ok {
				if s.mgmt != nil {
					_, statusCode, _ := s.mgmt.AuthenticateManagementKey(clientIP, localClient, "")
					if statusCode == http.StatusTooManyRequests {
						_ = writeRedisError(writer, redisAuthRateLimitErrorMessage)
						if !flush() {
							return
						}
						continue
					}
				}
				_ = writeRedisError(writer, "ERR wrong number of arguments for 'auth' command")
				if !flush() {
					return
				}
				continue
			}
			if s.mgmt == nil {
				_ = writeRedisError(writer, redisUnauthorizedMessage)
				if !flush() {
					return
				}
				continue
			}
			allowed, statusCode, _ := s.mgmt.AuthenticateManagementKey(clientIP, localClient, password)
			if !allowed {
				if statusCode == http.StatusTooManyRequests {
					_ = writeRedisError(writer, redisAuthRateLimitErrorMessage)
				} else {
					_ = writeRedisError(writer, redisUnauthorizedMessage)
				}
				if !flush() {
					return
				}
				continue
			}
			authed = true
			_ = writeRedisSimpleString(writer, "OK")
			if !flush() {
				return
			}
		case "SUBSCRIBE":
			if s.stopping.Load() {
				return
			}
			channel, ok := parseSubscribeChannel(args)
			if !ok {
				_ = writeRedisError(writer, "ERR wrong number of arguments for 'subscribe' command")
				if !flush() {
					return
				}
				continue
			}
			var messages <-chan []byte
			var unsubscribe func()
			var subscribed bool
			switch {
			case strings.EqualFold(channel, redisUsageChannel):
				channel = redisUsageChannel
				messages, unsubscribe, subscribed = s.usageQueue.TrySubscribeUsage()
			case strings.EqualFold(channel, redisErrorsChannel):
				channel = redisErrorsChannel
				messages, unsubscribe, subscribed = s.usageQueue.TrySubscribeErrors()
			default:
				_ = writeRedisError(writer, fmt.Sprintf("ERR unsupported channel '%s'", channel))
				if !flush() {
					return
				}
				continue
			}
			if !subscribed {
				_ = writeRedisError(writer, fmt.Sprintf("ERR maximum %s subscriptions reached", channel))
				if !flush() {
					return
				}
				continue
			}
			if errWrite := writeRedisPubSubSubscribe(writer, channel, 1); errWrite != nil {
				unsubscribe()
				log.Errorf("redis protocol subscribe response error: %v", errWrite)
				return
			}
			if !flush() {
				unsubscribe()
				return
			}
			s.streamRedisSubscription(conn, reader, writer, channel, messages, unsubscribe)
			return
		case "LPOP", "RPOP":
			count, hasCount, ok := parsePopCount(args)
			if !ok {
				_ = writeRedisError(writer, "ERR wrong number of arguments for '"+strings.ToLower(cmd)+"' command")
				if !flush() {
					return
				}
				continue
			}
			if count <= 0 || count > redisqueue.MaxPopCount {
				_ = writeRedisError(writer, "ERR value is not an integer or out of range")
				if !flush() {
					return
				}
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(args[1]), redisUsageChannel) {
				_ = writeRedisError(writer, "ERR unsupported queue")
				if !flush() {
					return
				}
				continue
			}
			items := s.usageQueue.PopOldest(count)
			if hasCount {
				_ = writeRedisArrayOfBulkStrings(writer, items)
				if !flush() {
					return
				}
				continue
			}
			if len(items) == 0 {
				_ = writeRedisNilBulkString(writer)
				if !flush() {
					return
				}
				continue
			}
			_ = writeRedisBulkString(writer, items[0])
			if !flush() {
				return
			}
		default:
			_ = writeRedisError(writer, fmt.Sprintf("ERR unknown command '%s'", strings.ToLower(cmd)))
			if !flush() {
				return
			}
		}
	}
}

func (s *Server) streamRedisSubscription(
	conn net.Conn,
	reader *bufio.Reader,
	writer *bufio.Writer,
	channel string,
	messages <-chan []byte,
	unsubscribe func(),
) {
	if unsubscribe == nil {
		return
	}
	defer unsubscribe()

	done := make(chan struct{})
	readerDone := make(chan struct{})
	defer func() {
		close(done)
		if conn != nil {
			_ = conn.Close()
		}
		<-readerDone
	}()

	commands := make(chan redisSubscriptionCommand, 1)
	go func() {
		defer close(readerDone)
		readRedisSubscriptionCommands(conn, reader, commands, done)
	}()

	for {
		select {
		case msg, ok := <-messages:
			if !ok {
				return
			}
			if errDeadline := setRedisSubscriptionWriteDeadline(conn); errDeadline != nil {
				log.Errorf("redis protocol set write deadline error: %v", errDeadline)
				return
			}
			if errWrite := writeRedisPubSubMessage(writer, channel, msg); errWrite != nil {
				log.Errorf("redis protocol publish message error: %v", errWrite)
				return
			}
			if errFlush := writer.Flush(); errFlush != nil {
				log.Errorf("redis protocol flush error: %v", errFlush)
				return
			}
			_ = conn.SetWriteDeadline(time.Time{})
		case command, ok := <-commands:
			if !ok {
				return
			}
			if errDeadline := setRedisSubscriptionWriteDeadline(conn); errDeadline != nil {
				log.Errorf("redis protocol set write deadline error: %v", errDeadline)
				return
			}
			keepOpen := handleRedisSubscriptionCommand(writer, channel, command)
			if errFlush := writer.Flush(); errFlush != nil {
				log.Errorf("redis protocol flush error: %v", errFlush)
				return
			}
			_ = conn.SetWriteDeadline(time.Time{})
			if !keepOpen {
				return
			}
		}
	}
}

func setRedisSubscriptionWriteDeadline(conn net.Conn) error {
	if conn == nil {
		return net.ErrClosed
	}
	return conn.SetWriteDeadline(time.Now().Add(redisSubscriptionWriteTimeout))
}

func readRedisSubscriptionCommands(
	conn net.Conn,
	reader *bufio.Reader,
	commands chan<- redisSubscriptionCommand,
	done <-chan struct{},
) {
	defer close(commands)

	for {
		args, errRead := readRedisCommand(conn, reader)
		if errRead != nil {
			if !errors.Is(errRead, io.EOF) {
				select {
				case commands <- redisSubscriptionCommand{err: errRead}:
				case <-done:
				}
			}
			return
		}
		select {
		case commands <- redisSubscriptionCommand{args: args}:
		case <-done:
			return
		}
	}
}

func handleRedisSubscriptionCommand(writer *bufio.Writer, channel string, command redisSubscriptionCommand) bool {
	if command.err != nil {
		_ = writeRedisError(writer, "ERR "+command.err.Error())
		return false
	}
	if len(command.args) == 0 {
		_ = writeRedisError(writer, "ERR empty command")
		return true
	}

	cmd := strings.ToUpper(strings.TrimSpace(command.args[0]))
	switch cmd {
	case "PING":
		payload := []byte(nil)
		if len(command.args) > 1 {
			payload = []byte(command.args[1])
		}
		_ = writeRedisPubSubPong(writer, payload)
		return true
	case "UNSUBSCRIBE":
		_ = writeRedisPubSubUnsubscribe(writer, channel, 0)
		return false
	case "QUIT":
		_ = writeRedisSimpleString(writer, "OK")
		return false
	default:
		_ = writeRedisError(writer, fmt.Sprintf("ERR unknown command '%s'", strings.ToLower(cmd)))
		return true
	}
}

func redisConnectionRequiresTLS(s *Server, conn net.Conn) bool {
	if s == nil || conn == nil {
		return false
	}
	cfg := s.configSnapshot()
	if cfg == nil || !cfg.TLS.RequireForAuth {
		return false
	}
	if _, ok := conn.(*tls.Conn); ok {
		return false
	}
	return !isLoopbackAddr(conn.RemoteAddr())
}

func isLoopbackAddr(addr net.Addr) bool {
	host := remoteAddrHost(addr)
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func remoteAddrHost(addr net.Addr) string {
	if addr == nil {
		return ""
	}

	var host string
	switch a := addr.(type) {
	case *net.TCPAddr:
		if a != nil && a.IP != nil {
			if ip4 := a.IP.To4(); ip4 != nil {
				host = ip4.String()
			} else {
				host = a.IP.String()
			}
		}
	default:
		host = addr.String()
		if h, _, errSplit := net.SplitHostPort(host); errSplit == nil {
			host = h
		}
		host = strings.TrimSpace(host)
		if raw, _, ok := strings.Cut(host, "%"); ok {
			host = raw
		}
		if parsed := net.ParseIP(host); parsed != nil {
			if ip4 := parsed.To4(); ip4 != nil {
				host = ip4.String()
			} else {
				host = parsed.String()
			}
		}
	}
	return strings.TrimSpace(host)
}

func resolveRemoteIP(addr net.Addr) (ip string, localClient bool) {
	host := remoteAddrHost(addr)
	return host, isLoopbackAddr(addr)
}

func parseAuthPassword(args []string) (string, bool) {
	switch len(args) {
	case 2:
		return args[1], true
	case 3:
		return args[2], true
	default:
		return "", false
	}
}

func parseSubscribeChannel(args []string) (string, bool) {
	if len(args) != 2 {
		return "", false
	}
	return strings.TrimSpace(args[1]), true
}

func parsePopCount(args []string) (count int, hasCount bool, ok bool) {
	if len(args) != 2 && len(args) != 3 {
		return 0, false, false
	}
	if len(args) == 2 {
		return 1, false, true
	}
	parsed, errParse := strconv.Atoi(strings.TrimSpace(args[2]))
	if errParse != nil {
		return 0, true, true
	}
	return parsed, true, true
}

func readRedisCommand(conn net.Conn, reader *bufio.Reader) ([]string, error) {
	// An idle connection waits indefinitely between commands, including subscriptions.
	if _, err := reader.Peek(1); err != nil {
		return nil, err
	}
	if err := conn.SetReadDeadline(time.Now().Add(redisCommandReadTimeout)); err != nil {
		return nil, err
	}
	args, err := readRESPArray(reader, redisMaxCommandBytes)
	if err != nil {
		return nil, err
	}
	if err = conn.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return args, nil
}

func readRESPArray(reader *bufio.Reader, remaining int) ([]string, error) {
	if remaining < 1 {
		return nil, errRedisCommandTooLarge
	}
	prefix, errRead := reader.ReadByte()
	if errRead != nil {
		return nil, errRead
	}
	if prefix != '*' {
		return nil, fmt.Errorf("protocol error")
	}
	remaining--
	line, errLine := readRESPLine(reader, &remaining)
	if errLine != nil {
		return nil, errLine
	}
	count, errParse := strconv.Atoi(line)
	if errParse != nil || count < 0 || count > redisMaxArrayLength {
		return nil, fmt.Errorf("protocol error")
	}
	args := make([]string, 0, count)
	for range count {
		value, errString := readRESPString(reader, &remaining)
		if errString != nil {
			return nil, errString
		}
		args = append(args, value)
	}
	return args, nil
}

func readRESPString(reader *bufio.Reader, remaining *int) (string, error) {
	if *remaining == 0 {
		return "", errRedisCommandTooLarge
	}
	prefix, errRead := reader.ReadByte()
	if errRead != nil {
		return "", errRead
	}
	*remaining -= 1
	switch prefix {
	case '$':
		return readRESPBulkString(reader, remaining)
	case '+', ':':
		return readRESPLine(reader, remaining)
	default:
		return "", fmt.Errorf("protocol error")
	}
}

func readRESPBulkString(reader *bufio.Reader, remaining *int) (string, error) {
	line, errLine := readRESPLine(reader, remaining)
	if errLine != nil {
		return "", errLine
	}
	length, errParse := strconv.Atoi(line)
	if errParse != nil {
		return "", fmt.Errorf("protocol error")
	}
	if length < 0 {
		return "", nil
	}
	if length > redisMaxBulkStringSize {
		return "", fmt.Errorf("protocol error")
	}
	if length+2 > *remaining {
		return "", errRedisCommandTooLarge
	}
	*remaining -= length + 2
	buf := make([]byte, length+2)
	if _, errRead := io.ReadFull(reader, buf); errRead != nil {
		return "", errRead
	}
	if buf[length] != '\r' || buf[length+1] != '\n' {
		return "", fmt.Errorf("protocol error")
	}
	return string(buf[:length]), nil
}

func readRESPLine(reader *bufio.Reader, remaining *int) (string, error) {
	var line []byte
	for {
		if *remaining == 0 {
			return "", errRedisCommandTooLarge
		}
		part, errRead := reader.ReadSlice('\n')
		if len(line)+len(part) > redisMaxLineSize {
			return "", fmt.Errorf("protocol error")
		}
		if len(part) > *remaining {
			return "", errRedisCommandTooLarge
		}
		*remaining -= len(part)
		line = append(line, part...)
		if errRead == nil {
			break
		}
		if errors.Is(errRead, bufio.ErrBufferFull) {
			continue
		}
		return "", errRead
	}
	if len(line) == 0 || line[len(line)-1] != '\n' {
		return "", fmt.Errorf("protocol error")
	}
	line = line[:len(line)-1]
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	return string(line), nil
}

func writeRedisSimpleString(writer *bufio.Writer, value string) error {
	if writer == nil {
		return net.ErrClosed
	}
	_, errWrite := writer.WriteString("+" + value + "\r\n")
	return errWrite
}

func writeRedisError(writer *bufio.Writer, message string) error {
	if writer == nil {
		return net.ErrClosed
	}
	_, errWrite := writer.WriteString("-" + message + "\r\n")
	return errWrite
}

func writeRedisNilBulkString(writer *bufio.Writer) error {
	if writer == nil {
		return net.ErrClosed
	}
	_, errWrite := writer.WriteString("$-1\r\n")
	return errWrite
}

func writeRedisBulkString(writer *bufio.Writer, payload []byte) error {
	if writer == nil {
		return net.ErrClosed
	}
	if payload == nil {
		return writeRedisNilBulkString(writer)
	}
	if _, errWrite := writer.WriteString("$" + strconv.Itoa(len(payload)) + "\r\n"); errWrite != nil {
		return errWrite
	}
	if _, errWrite := writer.Write(payload); errWrite != nil {
		return errWrite
	}
	_, errWrite := writer.WriteString("\r\n")
	return errWrite
}

func writeRedisArrayOfBulkStrings(writer *bufio.Writer, items [][]byte) error {
	if writer == nil {
		return net.ErrClosed
	}
	if _, errWrite := writer.WriteString("*" + strconv.Itoa(len(items)) + "\r\n"); errWrite != nil {
		return errWrite
	}
	for i := range items {
		if errWrite := writeRedisBulkString(writer, items[i]); errWrite != nil {
			return errWrite
		}
	}
	return nil
}

func writeRedisInteger(writer *bufio.Writer, value int) error {
	if writer == nil {
		return net.ErrClosed
	}
	_, errWrite := writer.WriteString(":" + strconv.Itoa(value) + "\r\n")
	return errWrite
}

func writeRedisArrayHeader(writer *bufio.Writer, count int) error {
	if writer == nil {
		return net.ErrClosed
	}
	_, errWrite := writer.WriteString("*" + strconv.Itoa(count) + "\r\n")
	return errWrite
}

func writeRedisPubSubSubscribe(writer *bufio.Writer, channel string, count int) error {
	if errWrite := writeRedisArrayHeader(writer, 3); errWrite != nil {
		return errWrite
	}
	if errWrite := writeRedisBulkString(writer, []byte("subscribe")); errWrite != nil {
		return errWrite
	}
	if errWrite := writeRedisBulkString(writer, []byte(channel)); errWrite != nil {
		return errWrite
	}
	return writeRedisInteger(writer, count)
}

func writeRedisPubSubUnsubscribe(writer *bufio.Writer, channel string, count int) error {
	if errWrite := writeRedisArrayHeader(writer, 3); errWrite != nil {
		return errWrite
	}
	if errWrite := writeRedisBulkString(writer, []byte("unsubscribe")); errWrite != nil {
		return errWrite
	}
	if errWrite := writeRedisBulkString(writer, []byte(channel)); errWrite != nil {
		return errWrite
	}
	return writeRedisInteger(writer, count)
}

func writeRedisPubSubMessage(writer *bufio.Writer, channel string, payload []byte) error {
	if errWrite := writeRedisArrayHeader(writer, 3); errWrite != nil {
		return errWrite
	}
	if errWrite := writeRedisBulkString(writer, []byte("message")); errWrite != nil {
		return errWrite
	}
	if errWrite := writeRedisBulkString(writer, []byte(channel)); errWrite != nil {
		return errWrite
	}
	return writeRedisBulkString(writer, payload)
}

func writeRedisPubSubPong(writer *bufio.Writer, payload []byte) error {
	if errWrite := writeRedisArrayHeader(writer, 2); errWrite != nil {
		return errWrite
	}
	if errWrite := writeRedisBulkString(writer, []byte("pong")); errWrite != nil {
		return errWrite
	}
	return writeRedisBulkString(writer, payload)
}
