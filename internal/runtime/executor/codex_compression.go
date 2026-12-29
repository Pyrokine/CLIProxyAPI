package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/klauspost/compress/zstd"
)

func (e *codexExecutor) compressCodexHTTPRequest(req *http.Request, body []byte) error {
	if e.cfg == nil || !e.cfg.Codex.UpstreamRequestCompression || codexSIWCSelected(req.Context()) ||
		req.URL.Scheme != "https" || req.URL.Host != "chatgpt.com" ||
		(req.URL.Path != "/backend-api/codex/responses" && req.URL.Path != "/backend-api/codex/responses/compact") {
		return nil
	}
	minimum := e.cfg.Codex.UpstreamRequestCompressionMinBytes
	if minimum <= 0 {
		minimum = 1024
	}
	if len(body) < minimum {
		return nil
	}
	writer, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return fmt.Errorf("initialize Codex request compression: %w", err)
	}
	defer func() { _ = writer.Close() }()
	compressed := writer.EncodeAll(body, nil)
	req.Body = io.NopCloser(bytes.NewReader(compressed))
	req.ContentLength = int64(len(compressed))
	req.GetBody = nil
	req.Header.Set("Content-Encoding", "zstd")
	return nil
}

func doCodexResponsesRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil && req.Context().Err() == nil && (req.Header.Get("Content-Encoding") == "zstd" ||
		codexSIWCSelected(req.Context()) || codexCompactionFromContext(req.Context()).nativeAuto()) {
		return resp, codexRequestOutcomeUnknown{err}
	}
	return resp, err
}

func (e *codexExecutor) sendCodexResponsesRequest(
	ctx context.Context, auth *cliproxyauth.Auth, req *http.Request,
) (*http.Response, error) {
	resp, err := doCodexResponsesRequest(e.codexResponseHTTPClient(ctx, auth), req)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err, resp)
		return nil, err
	}
	recordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone(), resp)
	if err := decodeCodexHTTPResponse(resp); err != nil {
		recordAPIResponseError(ctx, e.cfg, err, resp)
		return nil, err
	}
	return resp, nil
}

type codexRequestOutcomeUnknown struct{ error }

func (e codexRequestOutcomeUnknown) Unwrap() error { return e.error }

func (codexRequestOutcomeUnknown) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	return cliproxyexecutor.ExecutionDisposition{
		DispatchPhase: cliproxyexecutor.DispatchPhaseMaybeSent, Outcome: cliproxyexecutor.ExecutionOutcomeUnknown,
		RetryDirective: cliproxyexecutor.RetryDirectiveNoRetry, EffectScope: cliproxyexecutor.StateEffectScopeRequest,
	}
}

func codexHTTPResponseError(req *http.Request, resp *http.Response, body []byte) error {
	err := newCodexStatusErr(resp.StatusCode, body, resp.Header)
	if req.Header.Get("Content-Encoding") == "zstd" &&
		(resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnsupportedMediaType) {
		// Rejection does not authorize replaying the request with different bytes.
		err.code = resp.StatusCode
		err.retryAfter = nil
		err.requestScoped = true
	}
	return codexStatusWithEvidence(err, resp.Header)
}

func (e *codexExecutor) readCodexHTTPError(
	ctx context.Context, req *http.Request, resp *http.Response, identity codexIdentityConfuseState,
) ([]byte, error) {
	body, err := readCodexResponseBody(resp.Body, maxCodexResponseBytes)
	body = applyCodexIdentityConfuseResponsePayload(body, identity)
	if len(body) > 0 {
		appendAPIResponseChunk(ctx, e.cfg, body)
	}
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		failure := newUpstreamStatusErrMessage(
			resp.StatusCode, fmt.Sprintf("read Codex error response: %v", err), resp.Header,
		)
		return nil, markResponseStarted(codexRequestOutcomeUnknown{codexStatusWithEvidence(failure, resp.Header)})
	}
	if resp.StatusCode == http.StatusBadRequest {
		if rejected := claudeGPTReplayError(ctx, body, nil); rejected != nil {
			return nil, rejected
		}
	}
	logWithRequestID(ctx).Debugf(
		"request error, error status: %d, error message: %s", resp.StatusCode,
		summarizeErrorBody(resp.Header.Get("Content-Type"), body),
	)
	return body, codexHTTPResponseError(req, resp, body)
}

func decodeCodexHTTPResponse(resp *http.Response) error {
	encoding := strings.Join(resp.Header.Values("Content-Encoding"), ",")
	if encoding == "" {
		return nil
	}
	decoded, err := decodeResponseBody(resp.Body, encoding)
	if err != nil {
		return markResponseStarted(
			statusErr{
				code: http.StatusBadGateway, msg: fmt.Sprintf("decode Codex response: %v", err),
			},
		)
	}
	resp.Body = decoded
	resp.Header = resp.Header.Clone()
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	return nil
}
