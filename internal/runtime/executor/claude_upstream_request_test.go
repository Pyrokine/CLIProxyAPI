package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func closeClaudeTestBody(t *testing.T, body io.Closer) {
	t.Helper()
	if err := body.Close(); err != nil {
		t.Errorf("close %T: %v", body, err)
	}
}

func TestClaudeUpstreamRequestGzip(t *testing.T) {
	const official = "https://api.anthropic.com/v1/messages"
	for _, tc := range []struct {
		name, url, encoding string
		size, status        int
		message             string
		gzip, retry         bool
	}{
		{"disabled", official, "", 5000, 200, "", false, false},
		{"small", official, "", 4095, 200, "", false, false},
		{"gateway", "https://proxy.invalid/v1/messages", "", 5000, 415, "", false, false},
		{"already encoded", official, "br", 5000, 200, "", false, false},
		{"eligible", official, "", 4096, 200, "", true, false},
		{"415", official, "", 5000, 415, "", true, true},
		{"encoding", official, "", 5000, 400, `{"error":{"message":"Unsupported Content-Encoding: gzip"}}`, true, true},
		{"code", official, "", 5000, 400, `{"error":{"code":"request_body_encoding_invalid"}}`, true, true},
		{
			"schema", official, "", 5000, 400,
			`{"error":{"message":"Tool parameter content-encoding is not supported"}}`, true, false,
		},
		{
			"path", official, "", 5000, 400,
			`{"error":{"message":"properties.content-encoding: invalid schema"}}`, true, false,
		},
		{"other", official, "", 5000, 500, "Unsupported Content-Encoding", true, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				cfg := midSystemConfig()
				cfg.Claude.UpstreamRequestCompression = tc.name != "disabled"
				body := bytes.Repeat([]byte("x"), tc.size)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.url, bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				if tc.encoding != "" {
					req.Header["content-encoding"] = []string{tc.encoding}
				}
				calls := 0
				client := &http.Client{
					Transport: protectedUtlsRoundTripFunc(
						func(r *http.Request) (*http.Response, error) {
							calls++
							data, errRead := io.ReadAll(r.Body)
							if errRead != nil || int64(len(data)) != r.ContentLength {
								t.Fatal("body length", errRead)
							}
							if tc.gzip && calls == 1 {
								if r.Header.Get("Content-Encoding") != "gzip" || len(data) >= len(body) {
									t.Fatal("not compressed")
								}
								clone, errClone := r.GetBody()
								if errClone != nil {
									t.Fatal(errClone)
								}
								defer closeClaudeTestBody(t, clone)
								z, errZip := gzip.NewReader(clone)
								if errZip != nil {
									t.Fatal(errZip)
								}
								defer closeClaudeTestBody(t, z)
								data, errRead = io.ReadAll(z)
							} else if helps.HeaderValueCaseInsensitive(r.Header, "Content-Encoding") != tc.encoding {
								t.Fatal("unexpected wire encoding")
							}
							if errRead != nil || !bytes.Equal(body, data) {
								t.Fatal("changed request", errRead)
							}
							resp := copilotTestResponse(r, tc.message)
							if calls == 1 {
								resp.StatusCode = tc.status
							}
							return resp, nil
						},
					),
				}
				resp, err := NewClaudeExecutor(cfg).doClaudeUpstreamRequest(client, req, body)
				if err != nil {
					t.Fatal(err)
				}
				defer closeClaudeTestBody(t, resp.Body)
				got, err := io.ReadAll(resp.Body)
				if err != nil || string(got) != tc.message || (calls == 2) != tc.retry || calls > 2 {
					t.Fatalf("calls=%d, response=%s, err=%v", calls, got, err)
				}
			},
		)
	}
	readErr := errors.New("truncated")
	resp := &http.Response{
		StatusCode: 400, Body: io.NopCloser(
			io.MultiReader(
				strings.NewReader("Unsupported Content-Encoding"), claudeProbeReadError{readErr},
			),
		),
	}
	rejected := claudeEncodingRejected(resp)
	defer closeClaudeTestBody(t, resp.Body)
	if rejected {
		t.Fatal("retried a truncated response")
	}
	got, err := io.ReadAll(resp.Body)
	if string(got) != "Unsupported Content-Encoding" || !errors.Is(err, readErr) {
		t.Fatal("lost original error")
	}
}

func TestClaudeUpstreamGzipAllOperations(t *testing.T) {
	for _, mode := range []string{"execute", "stream", "count"} {
		t.Run(
			mode, func(t *testing.T) {
				cfg := midSystemConfig()
				cfg.Claude.UpstreamRequestCompression = true
				e := NewClaudeExecutor(cfg)
				var mock midSystemUpstream
				ctx := mock.context(t, nil)
				transport := util.RoundTripperValue(ctx).(http.RoundTripper)
				ctx = util.WithRoundTripper(
					ctx, protectedUtlsRoundTripFunc(
						func(r *http.Request) (*http.Response, error) {
							if r.Header.Get("Content-Encoding") != "gzip" {
								return nil, errors.New("missing gzip")
							}
							body, err := gzip.NewReader(r.Body)
							if err != nil {
								return nil, err
							}
							defer closeClaudeTestBody(t, body)
							r.Body = body
							return transport.RoundTrip(r)
						},
					),
				)
				payload := []byte(`{"model":"claude-opus-5","max_tokens":32,"messages":[{"role":"user","content":"` +
					strings.Repeat("hello ", 1024) + `"}]}`)
				req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: translator.FormatClaude, OriginalRequest: payload}
				var err error
				switch mode {
				case "execute":
					_, err = e.Execute(ctx, midSystemAuth(), req, opts)
				case "stream":
					stream, errStream := e.ExecuteStream(ctx, midSystemAuth(), req, opts)
					if errStream != nil {
						t.Fatal(errStream)
					}
					for chunk := range stream.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
					}
				case "count":
					_, err = e.CountTokens(ctx, midSystemAuth(), req, opts)
				}
				if err != nil || !mock.called || !gjson.ValidBytes(mock.body) {
					t.Fatalf("call=%t err=%v", mock.called, err)
				}
			},
		)
	}
}

func TestClaudeCalendarChildIsolation(t *testing.T) {
	for _, key := range []string{"X-Session-Id", "X-Session-Affinity"} {
		h := http.Header{key: {"parent"}, "x-opencode-session-id": {"child"}}
		want := helps.ClaudeCalendarSession(http.Header{key: {"child"}}, nil, nil, false)
		parent := helps.ClaudeCalendarSession(http.Header{key: {"parent"}}, nil, nil, false)
		got := helps.ClaudeCalendarSession(h, nil, nil, false)
		if got != want || got == parent || h.Get(key) != "parent" {
			t.Fatalf("calendar key mismatch for %s", key)
		}
		if got := helps.ClaudeCalendarSession(h, nil, nil, true); got != parent {
			t.Fatalf("native client unexpectedly used child header for %s", key)
		}
	}
}

func TestClaudeGlobalCacheScopeOrder(t *testing.T) {
	body := []byte(`{"tools":[{"name":"bar","cache_control":{"type":"ephemeral","scope":"global"}}],
		"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"b",
		"cache_control":{"type":"ephemeral","scope":"global","ttl":"1h"}}]}],
		"cache_control":{"type":"ephemeral","scope":"global"}}`)
	out, err := normalizeClaudeCacheScope(body)
	if err != nil || gjson.GetBytes(out, "tools.0.cache_control.scope").Str != "global" ||
		gjson.GetBytes(out, "messages.0.content.0.cache_control.scope").Exists() ||
		gjson.GetBytes(out, "messages.0.content.0.cache_control.ttl").Str != "1h" ||
		gjson.GetBytes(out, "cache_control.scope").Exists() {
		t.Fatalf("%s %v", out, err)
	}
}

func TestClaudeResponsesToolAdditionEligibility(t *testing.T) {
	const payload = `{"instructions":"base","input":[{"role":"user","content":"hi"},
		{"type":"additional_tools","tools":[{"type":"function","name":"later","parameters":{"type":"object"}}]}]}`
	for _, tc := range []struct {
		model  string
		inline bool
	}{
		{"claude-opus-5", true}, {"claude-sonnet-5", false}, {"claude-sonnet-4-6", false},
	} {
		req, err := NewClaudeExecutor(midSystemConfig()).prepareClaudeRequest(
			context.Background(), midSystemAuth(),
			cliproxyexecutor.Request{Model: tc.model, Payload: []byte(payload)},
			cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse}, false,
		)
		if err != nil {
			t.Fatal(err)
		}
		if claudeIncludeInlineTools(req.upstreamBody, nil) != tc.inline ||
			gjson.GetBytes(req.upstreamBody, "tools.0").Exists() == tc.inline {
			t.Fatalf("%s: unexpected tool placement: %s", tc.model, req.upstreamBody)
		}
		betas := helps.HeaderValueCaseInsensitive(req.httpReq.Header, "Anthropic-Beta")
		if tc.inline && (!strings.Contains(betas, claudeInlineToolsBeta) ||
			!strings.Contains(betas, claudeMidConvToolChangesBeta)) {
			t.Fatalf("missing tool betas: %s", betas)
		}
	}
}
