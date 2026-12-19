package executor

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	exec "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func googleUltraFixture() (*GoogleUltraExecutor, *coreauth.Auth, exec.Request, exec.Options) {
	cfg := &config.Config{
		GoogleUltra: config.GoogleUltraConfig{
			ClientID: "synthetic-app", ClientSecret: "fixture", ClientVersion: "test/1",
		},
	}
	auth := &coreauth.Auth{
		ID: "test-auth", Provider: "google-ultra", Generation: 1,
		Metadata: map[string]any{"access_token": "synthetic", "account_id": "subject"},
	}
	req := exec.Request{
		Model: "gemini-4-neon", Payload: []byte(`{"model":"other","store":true,` +
			`"service_tier":"priority","input":[{"type":"user_input","content":[{"type":"text","text":"Hi"}]}]}`),
	}
	opts := exec.Options{
		SourceFormat: translator.FormatInteractions, Headers: http.Header{
			"X-Goog-Api-Key": {"unauthorized"}, "X-Goog-User-Project": {"other"},
			"Dpop": {"invalid"}, "Authorization": {"foreign"},
		},
	}
	return NewGoogleUltraExecutor(cfg), auth, req, opts
}

func TestGoogleUltraExecutorRequests(t *testing.T) {
	e, auth, req, opts := googleUltraFixture()
	if _, err := NewGoogleUltraExecutor(nil).Execute(t.Context(), auth, req, opts); err == nil {
		t.Fatal("enabled by default")
	}
	if _, err := e.CountTokens(t.Context(), auth, req, opts); err == nil || err.(statusErr).code != 501 {
		t.Fatal(err)
	}
	if _, err := e.Refresh(t.Context(), auth); err == nil {
		t.Fatal("accepted unbound refresh")
	}
	foreign, err := http.NewRequest(http.MethodPost, "https://example.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.PrepareRequest(foreign, auth); err == nil || foreign.Header.Get("Authorization") != "" {
		t.Fatal("credential escaped origin")
	}
	for _, stream := range []bool{false, true} {
		ctx := util.WithRoundTripper(
			t.Context(), googlePayloadTransport(
				func(r *http.Request) (*http.Response, error) {
					if r.URL.String() != googleUltraInteractionsURL || r.Method != "POST" ||
						r.Header.Get("Authorization") != "Bearer synthetic" ||
						r.Header.Get("Api-Revision") != geminiInteractionsAPIRevision ||
						r.Header.Get("X-Goog-Api-Client") != "test/1" || r.Header.Get("X-Goog-User-Project") != "" ||
						r.Header.Get("X-Goog-Api-Key") != "" || r.Header.Get("DPoP") != "" ||
						(r.Header.Get("Accept") == "text/event-stream") != stream {
						t.Fatal("unexpected inference headers")
					}
					data, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					body := gjson.ParseBytes(data)
					if body.Get("model").Str != req.Model || body.Get("store").Type != gjson.False ||
						body.Get("stream").Bool() != stream ||
						body.Get("service_tier").Exists() {
						t.Fatalf("unexpected inference body: %s", data)
					}
					response := googlePayloadResponse(
						r,
						"data: "+`{"event_type":"step.delta","delta":{"type":"text","text":"hello"}}`+
							"\r\n\r\ndata: "+
							`{"event_type":"interaction.complete","interaction":{"status":"completed"}}`+
							"\r\n\r\n",
					)
					response.Header.Set("Content-Type", "text/event-stream")
					return response, nil
				},
			),
		)
		if !stream {
			response, err := e.Execute(ctx, auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			if gjson.GetBytes(response.Payload, "steps.0.content.0.text").Str != "hello" {
				t.Fatalf("non-stream: %s", response.Payload)
			}
			continue
		}
		result, err := e.ExecuteStream(ctx, auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			text.Write(chunk.Payload)
		}
		if !strings.Contains(text.String(), "hello") || !strings.Contains(text.String(), "interaction.completed") {
			t.Fatal(text.String())
		}
	}
}

func TestGoogleUltraCloseErrorPreservesUpstreamStatus(t *testing.T) {
	e, auth, req, opts := googleUltraFixture()
	capture := captureClaudeProfileWarnings(t)
	body := &claudeDecodeTrackingBody{
		Reader: strings.NewReader(`{"error":{"message":"unavailable"}}`), closeErr: errors.New("fixture close failed"),
	}
	ctx := util.WithRoundTripper(
		t.Context(), googlePayloadTransport(
			func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: body, Request: r,
				}, nil
			},
		),
	)
	_, err := e.Execute(ctx, auth, req, opts)
	if testExecutorStatusCode(err) != http.StatusServiceUnavailable || body.closeCount != 1 {
		t.Fatalf("upstream error=%v, closes=%d", err, body.closeCount)
	}
	for _, entry := range capture.AllEntries() {
		if strings.Contains(entry.Message, "google-ultra: close error response body") {
			return
		}
	}
	t.Fatal("missing response close diagnostic")
}

func TestGoogleUltraStreamErrors(t *testing.T) {
	e, auth, req, opts := googleUltraFixture()
	for _, fixture := range []struct {
		payload string
		code    int
	}{
		{`{"event_type":"error","error":{"code":"UNAVAILABLE"}}`, 503},
		{`{"event_type":"interaction.completed","interaction":{"status":"failed"}}`, 502},
		{`{"event_type":"step.delta","delta":{"type":"text","text":"partial"}}`, 502},
		{`{"event_type":"error","error":{"code":"RESOURCE_EXHAUSTED","message":"daily limit"}}`, 429},
	} {
		ctx := util.WithRoundTripper(
			t.Context(), googlePayloadTransport(
				func(r *http.Request) (*http.Response, error) {
					if r.URL.String() != googleUltraInteractionsURL {
						return nil, errors.New("unexpected usage request")
					}
					return googlePayloadResponse(r, "data: "+fixture.payload+"\n\n"), nil
				},
			),
		)
		result, err := e.ExecuteStream(ctx, auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				err = chunk.Err
			}
		}
		var status interface{ StatusCode() int }
		if !errors.As(err, &status) || status.StatusCode() != fixture.code {
			t.Fatalf("%s: %v", fixture.payload, err)
		}
	}
}

func TestGoogleUltraMonthlyQuotaCooldown(t *testing.T) {
	e, auth, req, opts := googleUltraFixture()
	const message = "You have reached the Google AI Ultra monthly allowance"
	reset := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)
	for _, tc := range []struct {
		msg            string
		header         string
		remaining      string
		probes         int32
		monthly, delay bool
	}{
		{message, "", "", 1, true, true},
		{message, "", "\"remainingPercentage\":1,", 1, true, false},
		{message, "60", "", 0, true, true},
		{message + ", refreshes in 1 day, 2 hours and 3 minutes", "", "", 0, true, true},
		{"daily allowance reached", "", "", 0, false, false},
	} {
		e = NewGoogleUltraExecutor(e.cfg)
		var probes atomic.Int32
		ctx := util.WithRoundTripper(
			t.Context(), googlePayloadTransport(
				func(r *http.Request) (*http.Response, error) {
					if r.URL.String() == googleUltraUsageURL {
						probes.Add(1)
						if r.Header.Get("X-Goog-Api-Key") != "" || r.Header.Get("Authorization") != "Bearer synthetic" {
							return nil, errors.New("wrong quota headers")
						}
						return googlePayloadResponse(r, fmt.Sprintf(`{%s"resetTime":%q}`, tc.remaining, reset)), nil
					}
					body := fmt.Sprintf(`{"error":{"message":%q,"status":"RESOURCE_EXHAUSTED"}}`, tc.msg)
					resp := googlePayloadResponse(r, body)
					resp.StatusCode = 429
					if tc.header != "" {
						resp.Header.Set("Retry-After", tc.header)
					}
					return resp, nil
				},
			),
		)
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(
				func() {
					_, err := e.Execute(ctx, auth, req, opts)
					limit, ok := errors.AsType[googleUltraLimit](err)
					if !ok || limit.IsCredentialScoped() != tc.monthly || (limit.RetryAfter() != nil) != tc.delay ||
						(limit.ExecutionDisposition().EffectScope == exec.StateEffectScopeCredential) != tc.monthly {
						t.Errorf("quota disposition for %q: %v / %+v", tc.msg, err, limit.ExecutionDisposition())
					}
				},
			)
		}
		wg.Wait()
		if probes.Load() != tc.probes {
			t.Fatalf("%s: probes=%d", tc.msg, probes.Load())
		}
	}
}

func TestGoogleUltraResponsesAndThoughtReplay(t *testing.T) {
	e, auth, req, opts := googleUltraFixture()
	opts.SourceFormat = translator.FormatOpenAIResponse
	opts.Headers.Set("X-Session-Id", "session-a")
	opts.Metadata = map[string]any{exec.CallerScopeMetadataKey: "first"}
	sig := base64.StdEncoding.EncodeToString([]byte{0x12, 6, 0x0a, 4, 1, 2, 3, 4})
	resp := fmt.Sprintf(
		`{"status":"requires_action","model":%q,"steps":[{"type":"thought","signature":%q,`+
			`"summary":[{"type":"text","text":"plan"}]},{"type":"function_call","id":"call_1","name":"find",`+
			`"arguments":{"id":1}}]}`, req.Model, sig,
	)
	var sent []byte
	ctx := util.WithRoundTripper(
		t.Context(), googlePayloadTransport(
			func(r *http.Request) (*http.Response, error) {
				var err error
				sent, err = io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				return googlePayloadResponse(r, resp), nil
			},
		),
	)
	req.Payload = []byte(`{"reasoning":{"effort":"xhigh"},"input":[{"role":"user","content":"lookup"}]}`)
	first, err := e.Execute(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	if level := gjson.GetBytes(sent, "generation_config.thinking_level").Str; level != "xhigh" {
		t.Fatalf("unexpected thinking level %q", level)
	}
	if !bytes.Contains(first.Payload, []byte("call_1")) {
		t.Fatalf("responses: %s", first.Payload)
	}
	resp = googleInteractionSnapshot
	follow := `{"input":[{"role":"user","content":"lookup"},{"type":"function_call","name":"find",` +
		`"call_id":"call_1","arguments":"{\"id\":1}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`
	for _, tc := range []struct {
		caller, session, body string
		want                  bool
	}{
		{"first", "session-a", follow, true}, {"second", "session-a", follow, false},
		{"first", "session-b", follow, false},
		{"first", "session-a", strings.Replace(follow, ":1}", ":2}", 1), false},
	} {
		opts.Metadata[exec.CallerScopeMetadataKey] = tc.caller
		opts.Headers.Set("X-Session-Id", tc.session)
		req.Payload = []byte(tc.body)
		if _, err = e.Execute(ctx, auth, req, opts); err != nil {
			t.Fatal(err)
		}
		if (gjson.GetBytes(sent, "input.1.signature").Str == sig) != tc.want {
			t.Fatalf("wrong replay scope: %s", sent)
		}
	}
}

func TestGoogleUltraQuotaProbeCancellation(t *testing.T) {
	e, auth, _, _ := googleUltraFixture()
	started, stopped := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(
		util.WithRoundTripper(
			t.Context(), googlePayloadTransport(
				func(r *http.Request) (*http.Response, error) {
					close(started)
					<-r.Context().Done()
					close(stopped)
					return nil, r.Context().Err()
				},
			),
		),
	)
	defer cancel()
	finished := make(chan bool, 1)
	go func() { _, ok := e.probeAllowance(ctx, auth); finished <- ok }()
	select {
	case <-started:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("no probe")
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled request left orphaned probe")
	}
	if <-finished {
		t.Fatal("cancelled quota result published")
	}
}
