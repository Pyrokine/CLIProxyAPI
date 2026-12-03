package api

import (
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/httpwire"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

func closeUnreadHTTP1OnError(c *gin.Context) {
	if c.Request.ProtoMajor != 1 || c.Request.Body == nil || c.Request.Body == http.NoBody {
		c.Next()
		return
	}
	body := &trackedHTTP1Body{ReadCloser: c.Request.Body}
	c.Request.Body = body
	writer := &unreadHTTP1ErrorWriter{ResponseWriter: c.Writer, body: body}
	c.Writer = writer
	c.Next()
	// Gin can commit a status-only response after the middleware returns.
	writer.closeUnreadBody()
}

type trackedHTTP1Body struct {
	io.ReadCloser
	eof atomic.Bool
}

func (b *trackedHTTP1Body) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.eof.Store(true)
	}
	return n, err
}

type unreadHTTP1ErrorWriter struct {
	gin.ResponseWriter
	body    *trackedHTTP1Body
	closing bool
}

func (w *unreadHTTP1ErrorWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *unreadHTTP1ErrorWriter) closeUnreadBody() {
	if w.closing || w.Written() || w.Status() < http.StatusBadRequest || w.body.eof.Load() {
		return
	}
	w.closing = true
	w.Header().Set("Connection", "close")
	// The transport also closes the original request body after sending the response.
	if err := http.NewResponseController(w.ResponseWriter).SetReadDeadline(time.Now()); err != nil {
		log.WithError(err).Debug("could not stop reading rejected HTTP/1 request body")
	}
}

func (w *unreadHTTP1ErrorWriter) WriteHeaderNow() {
	w.closeUnreadBody()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *unreadHTTP1ErrorWriter) Write(p []byte) (int, error) {
	w.WriteHeaderNow()
	return w.ResponseWriter.Write(p)
}

func (w *unreadHTTP1ErrorWriter) WriteString(s string) (int, error) {
	w.WriteHeaderNow()
	return w.ResponseWriter.WriteString(s)
}

func (w *unreadHTTP1ErrorWriter) Flush() { _ = w.FlushError() }

func (w *unreadHTTP1ErrorWriter) FlushError() error {
	w.WriteHeaderNow()
	return httpwire.FlushResponse(w.ResponseWriter)
}
