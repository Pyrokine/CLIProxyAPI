package executor

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

func (e *ClaudeExecutor) doClaudeUpstreamRequest(
	client *http.Client, req *http.Request, body []byte,
) (*http.Response, error) {
	applyClaudeWireHeaderCasing(req)
	if e.cfg == nil || !e.cfg.Claude.UpstreamRequestCompression || len(body) < 4096 ||
		!helps.IsAnthropicUpstreamURL(req.URL) ||
		len(helps.HeaderValuesCaseInsensitive(req.Header, "Content-Encoding")) > 0 {
		return client.Do(req)
	}
	var compressed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	_, err = writer.Write(body)
	if closeErr := writer.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	if compressed.Len() >= len(body) {
		return client.Do(req)
	}
	wire := req.Clone(req.Context())
	wire.ContentLength = int64(compressed.Len())
	wire.Header.Del("Content-Length")
	wire.Header.Set("Content-Encoding", "gzip")
	wire.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(compressed.Bytes())), nil }
	wire.Body, _ = wire.GetBody()
	bound := *client
	if bound.CheckRedirect == nil {
		bound.CheckRedirect = checkUpstreamRedirect
	}
	resp, err := bound.Do(wire)
	if err != nil || req.Context().Err() != nil || !claudeEncodingRejected(resp) {
		return resp, err
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		log.Warnf("claude: closing rejected gzip response: %v", closeErr)
	}
	log.Debug("claude: upstream rejected gzip, resending uncompressed")
	return bound.Do(req)
}

type claudeProbeReadError struct{ err error }

func (r claudeProbeReadError) Read([]byte) (int, error) { return 0, r.err }

func claudeEncodingRejected(resp *http.Response) bool {
	if resp.StatusCode != http.StatusBadRequest {
		return resp.StatusCode == http.StatusUnsupportedMediaType
	}
	// Probe a copy so unrelated 400s keep their original bytes, headers and read errors.
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var rest io.Reader = resp.Body
	if err != nil {
		rest = claudeProbeReadError{err}
	}
	resp.Body = &compositeReadCloser{
		Reader: io.MultiReader(bytes.NewReader(raw), rest), closers: []func() error{resp.Body.Close},
	}
	if err != nil || len(raw) > limit {
		return false
	}
	decoded, err := decodeResponseBody(io.NopCloser(bytes.NewReader(raw)), claudeResponseContentEncoding(resp.Header))
	if err != nil {
		return false
	}
	text, err := io.ReadAll(io.LimitReader(decoded, limit+1))
	if closeErr := decoded.Close(); err != nil || closeErr != nil || len(text) > limit {
		return false
	}
	message := string(text)
	if gjson.ValidBytes(text) {
		root := gjson.ParseBytes(text)
		for _, name := range []string{"error.type", "error.code", "type", "code"} {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(root.Get(name).Str)), "request_body_encoding_") {
				return true
			}
		}
		message = root.Get("error.message").Str
		if message == "" {
			message = root.Get("message").Str
		}
	}
	message = strings.ToLower(strings.TrimSpace(message))
	for _, prefix := range []string{
		"request_body_encoding_unsupported", "request_body_encoding_invalid",
		"request_body_encoding_malformed",
	} {
		if message == prefix || strings.HasPrefix(message, prefix+":") {
			return true
		}
	}
	message = strings.ReplaceAll(message, "content encoding", "content-encoding")
	if !strings.Contains(message, "content-encoding") || strings.Contains(message, ".content-encoding") ||
		strings.Contains(message, "content-encoding.") {
		return false
	}
	for _, field := range []string{"parameter", "property", "schema", "field", "argument", "tool"} {
		if strings.Contains(message, field) {
			return false
		}
	}
	for _, reason := range []string{
		"unsupported", "invalid", "not supported", "not accepted", "unknown",
		"malformed", "unrecognized", "not allowed", "failed to decode", "decompress", "rejected",
	} {
		if strings.Contains(message, reason) {
			return true
		}
	}
	return false
}

var claudeWireHeaderCasing = map[string]string{
	"X-Stainless-Os":      "X-Stainless-OS",
	"Anthropic-Beta":      "anthropic-beta",
	"Anthropic-Version":   "anthropic-version",
	"X-App":               "x-app",
	"X-Client-Request-Id": "x-client-request-id",

	"Anthropic-Dangerous-Direct-Browser-Access": "anthropic-dangerous-direct-browser-access",
}

func applyClaudeWireHeaderCasing(r *http.Request) {
	if r == nil || r.Header == nil || !helps.IsAnthropicUpstreamURL(r.URL) {
		return
	}
	for canonical, wire := range claudeWireHeaderCasing {
		values, ok := r.Header[canonical]
		if !ok {
			continue
		}
		delete(r.Header, canonical)
		r.Header[wire] = values
	}
}
