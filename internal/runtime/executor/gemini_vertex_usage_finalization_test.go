package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

type vertexUsageRoundTripFunc func(*http.Request) (*http.Response, error)

func (f vertexUsageRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestVertexExecuteUsesExplicitDynamicHeaderSource(t *testing.T) {
	var upstreamHeaders http.Header
	ctx := util.WithSessionID(context.Background(), "vertex-session")
	ctx = util.WithRoundTripper(
		ctx, vertexUsageRoundTripFunc(
			func(req *http.Request) (*http.Response, error) {
				upstreamHeaders = req.Header.Clone()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(
						strings.NewReader(
							`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"fi` +
								`nishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidates` +
								`TokenCount":1,"totalTokenCount":2}}`,
						),
					),
					Request: req,
				}, nil
			},
		),
	)

	exec := &GeminiVertexExecutor{}
	_, err := exec.Execute(
		ctx,
		&cliproxyauth.Auth{
			Provider: "vertex",
			Attributes: map[string]string{
				"api_key":              "vertex-key",
				"base_url":             "https://vertex.example.com",
				"header:X-Copied":      "$x-client-value",
				"header:X-CPA-Session": "$CPA-SESSION-ID",
			},
		},
		cliproxyexecutor.Request{
			Model: "gemini-2.5-pro",
			Payload: []byte(
				`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			),
		},
		cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Headers:        http.Header{"x-ClIeNt-VaLuE": []string{"from-options"}},
		},
	)
	if err != nil {
		t.Fatalf("Execute error = %v", err)
	}
	if got := upstreamHeaders.Get("X-Copied"); got != "from-options" {
		t.Fatalf("X-Copied = %q, want from-options", got)
	}
	if got := upstreamHeaders.Get("X-CPA-Session"); got != "vertex-session" {
		t.Fatalf("X-CPA-Session = %q, want vertex-session", got)
	}
	if got := upstreamHeaders.Get("x-goog-api-key"); got != "vertex-key" {
		t.Fatalf("x-goog-api-key = %q, want vertex-key", got)
	}
}

func TestVertexStreamPreservesNonZeroUsageAfterZeroPlaceholder(t *testing.T) {
	plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
	registerTestUsagePlugin(t, plugin)
	ctx := usage.WithRequestedModelAlias(context.Background(), "vertex-nonzero-usage-finalizer")
	reporter := newUsageReporter(ctx, "vertex", "gemini-test", nil)
	client := &http.Client{
		Transport: vertexUsageRoundTripFunc(
			func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(
						strings.NewReader(
							`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}],` +
								(`"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":7,` +
									`"thoughtsTokenCount":3,"totalTokenCount":15}}`) + "\n\n" +
								`data: {"candidates":[{"finishReason":"STOP"}],` +
								(`"usageMetadata":{"promptTokenCount":0,"candidatesTokenCount":0,` +
									`"thoughtsTokenCount":0,"totalTokenCount":0}}`) + "\n\n",
						),
					),
				}, nil
			},
		),
	}
	httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/stream", nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}

	stream, errStream := handleGeminiStreamResponse(
		ctx, nil, "vertex",
		client,
		httpReq,
		sdktranslator.FormatGemini,
		sdktranslator.FormatGemini,
		cliproxyexecutor.Request{Model: "gemini-test"},
		cliproxyexecutor.Options{},
		nil,
		reporter,
	)
	if errStream != nil {
		t.Fatal(errStream)
	}
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	}

	select {
	case record := <-plugin.records:
		if record.Alias != "vertex-nonzero-usage-finalizer" {
			t.Fatalf("usage alias = %q", record.Alias)
		}
		if record.Failed {
			t.Fatalf("usage record = %#v, want success", record)
		}
		if record.Detail.InputTokens != 5 || record.Detail.OutputTokens != 7 ||
			record.Detail.ReasoningTokens != 3 || record.Detail.TotalTokens != 15 {
			t.Fatalf("usage detail = %+v", record.Detail)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for usage record")
	}
}

func TestVertexStreamCancellationWinsOverBufferedUsage(t *testing.T) {
	plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
	registerTestUsagePlugin(t, plugin)
	baseCtx := usage.WithRequestedModelAlias(context.Background(), "vertex-cancel-finalizer")
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()
	reporter := newUsageReporter(ctx, "vertex", "gemini-test", nil)
	body := &cancelThenEOFBody{
		reader: strings.NewReader(
			"data: {\"candidates\":[],\"usageMetadata\":{\"promptTokenCount\":3,\"" +
				"candidatesTokenCount\":4,\"totalTokenCount\":7}}\n",
		),
		ctx:     ctx,
		started: make(chan struct{}),
	}
	client := &http.Client{
		Transport: vertexUsageRoundTripFunc(
			func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       body,
				}, nil
			},
		),
	}
	httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/stream", nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}

	stream, errStream := handleGeminiStreamResponse(
		ctx, nil, "vertex",
		client,
		httpReq,
		sdktranslator.FormatGemini,
		sdktranslator.FormatGemini,
		cliproxyexecutor.Request{Model: "gemini-test"},
		cliproxyexecutor.Options{},
		nil,
		reporter,
	)
	if errStream != nil {
		t.Fatal(errStream)
	}
	cancelGeminiStreamAfterUsage(t, body, cancel, stream.Chunks)

	select {
	case record := <-plugin.records:
		if record.Alias != "vertex-cancel-finalizer" {
			t.Fatalf("usage alias = %q", record.Alias)
		}
		if !record.Failed || record.Fail.StatusCode != 499 {
			t.Fatalf("usage record = %#v, want canceled failure", record)
		}
		if record.Detail.InputTokens != 3 || record.Detail.OutputTokens != 4 || record.Detail.TotalTokens != 7 {
			t.Fatalf("failure usage detail = %+v, want observed 3/4/7", record.Detail)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for canceled usage record")
	}
	select {
	case record := <-plugin.records:
		if record.Alias == "vertex-cancel-finalizer" {
			t.Fatalf("received duplicate usage record: %#v", record)
		}
	case <-time.After(20 * time.Millisecond):
	}
}

func TestVertexStreamCanceledReadAfterTerminalPreservesUsage(t *testing.T) {
	for _, terminal := range []struct {
		name, reason string
	}{
		{"completed", "STOP"},
		{"incomplete", "MAX_TOKENS"},
	} {
		t.Run(
			terminal.name, func(t *testing.T) {
				plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
				registerTestUsagePlugin(t, plugin)
				ctx, cancel := context.WithCancel(
					usage.WithRequestedModelAlias(
						context.Background(), "vertex-"+terminal.name,
					),
				)
				defer cancel()
				reporter := newUsageReporter(ctx, "vertex", "gemini-test", nil)
				payload := `data: {"candidates":[{"content":{"parts":[{"text":"hello"}]},` +
					`"finishReason":` +
					`"` +
					terminal.reason +
					(`"}],"usageMeta` +
						`data":{"prompt` +
						`TokenCount":3,` +
						`"candidatesTok` +
						`enCount":4,` +
						`"totalTokenCou` +
						`nt":` +
						`7}}`) +
					"\n"
				client := &http.Client{
					Transport: vertexUsageRoundTripFunc(
						func(*http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: http.StatusOK, Header: make(http.Header),
								Body: io.NopCloser(
									&terminalErrorReader{data: []byte(payload), err: context.Canceled},
								),
							}, nil
						},
					),
				}
				httpReq, err := http.NewRequestWithContext(
					ctx,
					http.MethodPost,
					"https://example.com/stream",
					nil,
				)
				if err != nil {
					t.Fatal(err)
				}
				stream, err := handleGeminiStreamResponse(
					ctx, nil, "vertex", client, httpReq,
					sdktranslator.FormatGemini, sdktranslator.FormatGemini,
					cliproxyexecutor.Request{Model: "gemini-test"}, cliproxyexecutor.Options{}, nil, reporter,
				)
				if err != nil {
					t.Fatal(err)
				}
				terminalReceived := false
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream error after terminal: %v", chunk.Err)
					}
					if isGeminiStreamTerminalChunk(chunk.Payload) {
						terminalReceived = true
						cancel()
					}
				}
				if !terminalReceived {
					t.Fatal("terminal chunk was not delivered")
				}
				select {
				case record := <-plugin.records:
					if record.Failed || record.Detail.InputTokens != 3 || record.Detail.OutputTokens != 4 ||
						record.Detail.TotalTokens != 7 {
						t.Fatalf("usage after terminal cancellation = %+v", record)
					}
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for usage after terminal")
				}
			},
		)
	}
}

func TestVertexStreamReadErrorWinsOverBufferedUsage(t *testing.T) {
	plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
	registerTestUsagePlugin(t, plugin)
	ctx := usage.WithRequestedModelAlias(context.Background(), "vertex-read-error-finalizer")
	reporter := newUsageReporter(ctx, "vertex", "gemini-test", nil)
	client := &http.Client{
		Transport: vertexUsageRoundTripFunc(
			func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body: io.NopCloser(
						&terminalErrorReader{
							data: []byte(
								("data: {\"candidates\":[],\"usageMetadata\":{\"promptTokenCount\":3,\"" +
									"candidatesTokenCount\":4,\"totalTokenCount\":7}}\n"),
							),
							err: io.ErrUnexpectedEOF,
						},
					),
				}, nil
			},
		),
	}
	httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/stream", nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}

	stream, errStream := handleGeminiStreamResponse(
		ctx, nil, "vertex",
		client,
		httpReq,
		sdktranslator.FormatGemini,
		sdktranslator.FormatGemini,
		cliproxyexecutor.Request{Model: "gemini-test"},
		cliproxyexecutor.Options{},
		nil,
		reporter,
	)
	if errStream != nil {
		t.Fatal(errStream)
	}
	var output strings.Builder
	var streamErr error
	for chunk := range stream.Chunks {
		output.Write(chunk.Payload)
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	if !errors.Is(streamErr, io.ErrUnexpectedEOF) {
		t.Fatalf("stream error = %v, want unexpected EOF", streamErr)
	}
	if strings.Contains(output.String(), "[DONE]") {
		t.Fatalf("read-error stream emitted terminal marker before error: %q", output.String())
	}

	select {
	case record := <-plugin.records:
		if record.Alias != "vertex-read-error-finalizer" {
			t.Fatalf("usage alias = %q", record.Alias)
		}
		if !record.Failed || !strings.Contains(record.Fail.Body, io.ErrUnexpectedEOF.Error()) ||
			record.Detail.InputTokens != 3 || record.Detail.OutputTokens != 4 || record.Detail.TotalTokens != 7 {
			t.Fatalf("usage record = %#v, want read failure", record)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for failed usage record")
	}
	select {
	case record := <-plugin.records:
		if record.Alias == "vertex-read-error-finalizer" {
			t.Fatalf("received duplicate usage record: %#v", record)
		}
	case <-time.After(20 * time.Millisecond):
	}
}

func TestGeminiFamilyStreamRejectsMalformedCompletionWithoutOutput(t *testing.T) {
	for _, provider := range []string{"gemini", "vertex"} {
		t.Run(
			provider, func(t *testing.T) {
				capture := &captureUsagePlugin{records: make(chan usage.Record, 2)}
				registerTestUsagePlugin(t, capture)
				ctx := usage.WithRequestedModelAlias(t.Context(), t.Name())
				fixture := `data: {"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}]}` + "\n" +
					`data: {"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":0,"totalTokenCount":9}}` + "\n"
				client := &http.Client{
					Transport: vertexUsageRoundTripFunc(
						func(req *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": {"text/event-stream"}},
								Body:       io.NopCloser(strings.NewReader(fixture)),
								Request:    req,
							}, nil
						},
					),
				}
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://fixture.test/stream", nil)
				if err != nil {
					t.Fatal(err)
				}
				stream, err := handleGeminiStreamResponse(
					ctx, nil, provider, client, request, sdktranslator.FormatGemini, sdktranslator.FormatOpenAI,
					cliproxyexecutor.Request{Model: "gemini-test"}, cliproxyexecutor.Options{}, nil,
					newUsageReporter(ctx, provider, "gemini-test", nil),
				)
				if err != nil {
					t.Fatal(err)
				}
				var failure error
				for chunk := range stream.Chunks {
					if isGeminiStreamTerminalChunk(chunk.Payload) {
						t.Fatalf("false terminal event: %q", chunk.Payload)
					}
					if chunk.Err != nil {
						failure = chunk.Err
					}
				}
				var disposition cliproxyexecutor.ExecutionDispositionError
				if testExecutorStatusCode(failure) != http.StatusBadGateway || !errors.As(failure, &disposition) ||
					!strings.Contains(failure.Error(), "MALFORMED_FUNCTION_CALL") {
					t.Fatalf("malformed completion returned %v", failure)
				}
				result := disposition.ExecutionDisposition()
				if result.EffectScope != cliproxyexecutor.StateEffectScopeRequest ||
					result.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry {
					t.Fatalf("malformed completion assigned credential state: %+v", result)
				}
				select {
				case record := <-capture.records:
					if !record.Failed || record.Detail.InputTokens != 9 || record.Detail.TotalTokens != 9 {
						t.Fatalf("failed response usage = %+v", record)
					}
				case <-time.After(time.Second):
					t.Fatal("failed response usage missing")
				}
			},
		)
	}
}

func TestVertexStreamPublishesSuccessfulZeroUsageOnce(t *testing.T) {
	plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
	registerTestUsagePlugin(t, plugin)
	ctx := usage.WithRequestedModelAlias(context.Background(), "vertex-zero-usage-finalizer")
	reporter := newUsageReporter(ctx, "vertex", "gemini-test", nil)
	client := &http.Client{
		Transport: vertexUsageRoundTripFunc(
			func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(
						strings.NewReader(
							(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},` +
								`"finishReason":"STOP"}]}`) + "\n\n",
						),
					),
				}, nil
			},
		),
	}
	httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/stream", nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}

	stream, errStream := handleGeminiStreamResponse(
		ctx, nil, "vertex",
		client,
		httpReq,
		sdktranslator.FromString("gemini"),
		sdktranslator.FromString("gemini"),
		cliproxyexecutor.Request{Model: "gemini-test"},
		cliproxyexecutor.Options{},
		nil,
		reporter,
	)
	if errStream != nil {
		t.Fatal(errStream)
	}
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	}

	select {
	case record := <-plugin.records:
		if record.Alias != "vertex-zero-usage-finalizer" {
			t.Fatalf("usage alias = %q", record.Alias)
		}
		if record.Failed {
			t.Fatalf("usage record = %#v, want success", record)
		}
		if record.Detail.InputTokens != 0 || record.Detail.OutputTokens != 0 || record.Detail.TotalTokens != 0 {
			t.Fatalf("usage detail = %+v, want zero usage", record.Detail)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for zero-usage record")
	}
	select {
	case record := <-plugin.records:
		if record.Alias == "vertex-zero-usage-finalizer" {
			t.Fatalf("received duplicate usage record: %#v", record)
		}
	case <-time.After(20 * time.Millisecond):
	}
}

func TestPrepareVertexGeminiBodyNormalizesBoundaryTurns(t *testing.T) {
	executor := NewGeminiVertexExecutor(nil)
	prepared, errPrepare := executor.prepareVertexGeminiBody(
		context.Background(),
		cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"contents":[{"role":"model","parts":[{"text":"answer"}]}]}`),
		},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini},
		"gemini-2.5-pro",
		false,
	)
	if errPrepare != nil {
		t.Fatalf("prepareVertexGeminiBody() error = %v", errPrepare)
	}
	assertGeminiBoundaryRoles(t, prepared.body, []string{"user", "model", "user"})
}

func TestPrepareVertexGeminiBodyCountTokensPreservesTrailingModelTurn(t *testing.T) {
	executor := NewGeminiVertexExecutor(nil)
	prepared, errPrepare := executor.prepareVertexGeminiBody(
		context.Background(),
		cliproxyexecutor.Request{
			Model:    "gemini-2.5-pro",
			Payload:  []byte(`{"contents":[{"role":"model","parts":[{"text":"answer"}]}]}`),
			Metadata: map[string]any{"action": "countTokens"},
		},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini},
		"gemini-2.5-pro",
		false,
	)
	if errPrepare != nil {
		t.Fatalf("prepareVertexGeminiBody() error = %v", errPrepare)
	}
	assertGeminiBoundaryRoles(t, prepared.body, []string{"user", "model"})
}
