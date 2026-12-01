package api

import (
	"compress/gzip"
	"context"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/httpwire"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	log "github.com/sirupsen/logrus"
)

const (
	defaultResponseCompressionMinBytes = 1024
	maxResponseCompressionMinBytes     = 64 << 10
)

func serveWithResponseCompression(c *gin.Context, minBytes int) {
	if !responseCompressionRoute(c) || c.Writer.Written() ||
		len(c.Request.Header.Values("Range")) != 0 || len(c.Request.Header.Values("Upgrade")) != 0 {
		c.Next()
		return
	}
	if c.Request.URL.RawQuery != "" {
		query := c.Request.URL.Query()
		if query.Has("key") || query.Has("auth_token") {
			c.Next()
			return
		}
	}

	if minBytes <= 0 {
		minBytes = defaultResponseCompressionMinBytes
	}
	encoding, identityAllowed := negotiateResponseEncoding(c.Request.Header.Values("Accept-Encoding"))
	if !identityAllowed {
		minBytes = 1
		if encoding == "" {
			log.Debug("no acceptable downstream encoding; keeping the original response")
		}
	}
	original := c.Writer
	writer := &responseCompressionWriter{
		ResponseWriter: original,
		ctx:            c.Request.Context(),
		encoding:       encoding,
		minBytes:       min(minBytes, maxResponseCompressionMinBytes),
		size:           -1,
	}
	c.Writer = writer
	defer func() {
		c.Writer = original
		if writer.pending != nil {
			// Recovery or cancellation discarded the staged body.
			original.Header().Del("Content-Length")
		}
		if writer.err == nil {
			writer.err = io.ErrClosedPipe
		}
	}()
	// A panic or failed delivery must not finalize a partial compressed stream.
	c.Next()
	if writer.err == nil && context.Cause(writer.ctx) == nil {
		if err := writer.finish(); err != nil {
			log.WithError(err).Warn("could not finish downstream response compression")
		}
	}
}

// Limit compression to registered proxy responses that do not return credentials or files.
func responseCompressionRoute(c *gin.Context) bool {
	switch c.Request.Method {
	case http.MethodGet:
		switch c.FullPath() {
		case "/v1/models", "/v1/models/*model", "/v1beta/models", "/v1beta/models/*action":
			return true
		}
	case http.MethodPost:
		switch c.FullPath() {
		case "/v1/chat/completions", "/v1/completions", "/v1/messages", "/v1/messages/count_tokens",
			"/v1/responses", "/v1/responses/compact", "/responses", "/responses/compact",
			"/backend-api/codex/responses", "/backend-api/codex/responses/compact",
			"/v1/alpha/search", "/backend-api/codex/alpha/search", "/v1beta/models/*action":
			return true
		}
	}
	return false
}

func negotiateResponseEncoding(values []string) (string, bool) {
	names := [...]string{"zstd", "gzip", "identity", "*"}
	weights := [len(names)]int{-1, -1, -1, -1}
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			name, parameter, hasParameter := strings.Cut(item, ";")
			i := slices.Index(names[:], strings.ToLower(strings.TrimSpace(name)))
			if i < 0 {
				continue
			}
			q := 1000
			if hasParameter {
				q = responseEncodingQuality(parameter)
			}
			if weights[i] < 0 || q < weights[i] {
				weights[i] = q
			}
		}
	}
	identity, wildcard := weights[2], weights[3]
	identityAllowed := identity > 0 || (identity < 0 && wildcard != 0)
	best, encoding := 0, ""
	for i, name := range names[:2] {
		q := weights[i]
		if q < 0 {
			q = wildcard
		}
		if q > best && q >= identity {
			best, encoding = q, name
		}
	}
	return encoding, identityAllowed
}

func responseEncodingQuality(parameter string) int {
	key, value, ok := strings.Cut(parameter, "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
		return 0
	}
	whole, decimals, _ := strings.Cut(strings.TrimSpace(value), ".")
	if (whole != "0" && whole != "1") || len(decimals) > 3 {
		return 0
	}
	q, place := 0, 100
	for _, digit := range decimals {
		if digit < '0' || digit > '9' || (whole == "1" && digit != '0') {
			return 0
		}
		q += int(digit-'0') * place
		place /= 10
	}
	if whole == "1" {
		return 1000
	}
	return q
}

func addResponseEncodingVary(header http.Header) {
	var tokens []string
	hasEncoding := false
	for _, value := range header.Values("Vary") {
		for token := range strings.SplitSeq(value, ",") {
			token = strings.TrimSpace(token)
			if token == "*" {
				header.Set("Vary", "*")
				return
			}
			if strings.EqualFold(token, "Accept-Encoding") {
				if hasEncoding {
					continue
				}
				hasEncoding = true
			}
			if token != "" {
				tokens = append(tokens, token)
			}
		}
	}
	if !hasEncoding {
		tokens = append(tokens, "Accept-Encoding")
	}
	header.Set("Vary", strings.Join(tokens, ", "))
}

type responseCompressionWriter struct {
	gin.ResponseWriter
	ctx      context.Context
	encoding string
	minBytes int
	size     int
	stream   bool
	pending  http.Header
	buffer   []byte
	encoder  responseCompressionEncoder
	err      error
}

func (w *responseCompressionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *responseCompressionWriter) Written() bool               { return w.Size() >= 0 }

func (w *responseCompressionWriter) Size() int {
	if w.size >= 0 {
		return w.size
	}
	return w.ResponseWriter.Size()
}

func (w *responseCompressionWriter) WriteHeader(status int) {
	if !w.Written() {
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *responseCompressionWriter) WriteHeaderNow() {
	if w.Written() {
		return
	}
	w.size = 0
	header := w.Header()
	mediaType, _, _ := strings.Cut(header.Get("Content-Type"), ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	stream := mediaType == "text/event-stream"
	json := mediaType == "application/json" ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
	if (stream || json) && responseCompressionAllowed(w.Status(), header) {
		addResponseEncodingVary(header)
		length, err := strconv.ParseInt(header.Get("Content-Length"), 10, 64)
		if w.encoding != "" && (err != nil || length < 0 || (length > 0 && (stream || length >= int64(w.minBytes)))) {
			// Logging requests a header commit before forwarding the first body write.
			w.pending = header.Clone()
			w.stream = stream
			return
		}
	}
	w.ResponseWriter.WriteHeaderNow()
}

func responseCompressionAllowed(status int, header http.Header) bool {
	if status < 200 || status >= 300 || status == http.StatusNoContent ||
		status == http.StatusResetContent || status == http.StatusPartialContent {
		return false
	}
	for _, name := range [...]string{
		"Content-Encoding", "Content-Range", "Content-Disposition", "Set-Cookie", "Etag",
		"Digest", "Content-Digest", "Repr-Digest", "Content-Md5", "Trailer",
	} {
		if len(header.Values(name)) != 0 {
			return false
		}
	}
	return true
}

func (w *responseCompressionWriter) Write(data []byte) (int, error) {
	if err := w.deliveryError(); err != nil {
		return 0, err
	}
	w.WriteHeaderNow()
	if w.pending != nil {
		if len(data) == 0 {
			return 0, nil
		}
		if !w.stream && len(data) < w.minBytes-len(w.buffer) {
			if w.buffer == nil {
				w.buffer = make([]byte, 0, w.minBytes)
			}
			w.buffer = append(w.buffer, data...)
			w.size += len(data)
			return len(data), nil
		}
		encoder, err := acquireResponseEncoder(w.encoding, checkedResponseWriter{w.ResponseWriter})
		if err != nil {
			log.WithError(err).Error("could not initialize downstream response compression")
		} else {
			w.encoder = encoder
			w.pending.Set("Content-Encoding", w.encoding)
			w.pending.Del("Content-Length")
		}
		if w.err = w.drainPending(); w.err != nil {
			return 0, w.err
		}
	}
	n, err := w.target().Write(data)
	w.err = err
	w.size += n
	return n, err
}

func (w *responseCompressionWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func (w *responseCompressionWriter) Flush() {
	if err := w.FlushError(); err != nil {
		log.WithError(err).Debug("could not flush downstream response")
	}
}

func (w *responseCompressionWriter) FlushError() error {
	if err := w.deliveryError(); err != nil {
		return err
	}
	w.WriteHeaderNow()
	w.err = w.drainPending()
	if w.err == nil && w.encoder != nil {
		w.err = w.encoder.Flush()
	}
	// R-680 acknowledges the event only after encoded bytes reach the transport and it flushes.
	if w.deliveryError() == nil {
		w.err = httpwire.FlushResponse(w.ResponseWriter)
	}
	return w.err
}

func (w *responseCompressionWriter) FinishStream() (bool, error) {
	if w.encoder == nil {
		return false, nil
	}
	if w.deliveryError() == nil {
		w.err = w.finish()
	}
	if w.deliveryError() == nil {
		w.err = httpwire.FlushResponse(w.ResponseWriter)
	}
	return true, w.deliveryError()
}

func (w *responseCompressionWriter) deliveryError() error {
	if w.err == nil {
		w.err = context.Cause(w.ctx)
	}
	return w.err
}

func (w *responseCompressionWriter) target() checkedResponseWriter {
	if w.encoder != nil {
		return checkedResponseWriter{w.encoder}
	}
	return checkedResponseWriter{w.ResponseWriter}
}

func (w *responseCompressionWriter) drainPending() error {
	if w.pending == nil {
		return nil
	}
	header := w.Header()
	for name := range header {
		if !strings.HasPrefix(name, http.TrailerPrefix) {
			delete(header, name)
		}
	}
	maps.Copy(header, w.pending)
	w.pending = nil
	w.ResponseWriter.WriteHeaderNow()
	if len(w.buffer) == 0 {
		return nil
	}
	buffer := w.buffer
	w.buffer = nil
	_, err := w.target().Write(buffer)
	return err
}

func (w *responseCompressionWriter) finish() error {
	w.WriteHeaderNow()
	if err := w.drainPending(); err != nil {
		return err
	}
	if w.encoder == nil {
		return nil
	}
	if err := w.encoder.Close(); err != nil {
		return err
	}
	w.encoder.Reset(io.Discard)
	select {
	case responseEncoderCache[w.encoding] <- w.encoder:
	default:
	}
	w.encoder = nil
	return nil
}

type checkedResponseWriter struct{ io.Writer }

func (w checkedResponseWriter) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}

type responseCompressionEncoder interface {
	io.WriteCloser
	Flush() error
	Reset(io.Writer)
}

var responseEncoderCache = map[string]chan responseCompressionEncoder{
	"gzip": make(chan responseCompressionEncoder, 4),
	"zstd": make(chan responseCompressionEncoder, 4),
}

func acquireResponseEncoder(encoding string, dst io.Writer) (responseCompressionEncoder, error) {
	select {
	case encoder := <-responseEncoderCache[encoding]:
		encoder.Reset(dst)
		return encoder, nil
	default:
	}
	if encoding == "zstd" {
		return zstd.NewWriter(
			dst, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(1<<20), zstd.WithLowerEncoderMem(true),
		)
	}
	return gzip.NewWriterLevel(dst, gzip.BestSpeed)
}
