package test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/openai"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
)

type cpaFixtureRoundTripper func(*http.Request) (*http.Response, error)

func (f cpaFixtureRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (f cpaFixtureRoundTripper) RoundTripperFor(*auth.Auth) http.RoundTripper { return f }

func fixtureHTTPResponse(r *http.Request, status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Request: r, Header: http.Header{"Content-Type": {contentType}},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func sendGoogleFixture(
	t *testing.T, ctx context.Context, provider, endpoint string, stream bool, primary cpaFixtureRoundTripper,
) (*httptest.ResponseRecorder, []string) {
	t.Helper()
	const primaryHost, alternateHost = "primary.invalid", "alternate.invalid"
	model := "cpa-google-failover-fixture"
	reply := `{"responseId":"fixture","candidates":[{"content":{"role":"model",` +
		`"parts":[{"text":"alternate delivery"}]},"finishReason":"STOP"}],` +
		`"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":2,"totalTokenCount":4}}`
	manager := auth.NewManager(nil, &auth.FillFirstSelector{}, nil)
	manager.SetHomeClientProvider(func() auth.HomeClient { return nil })
	switch provider {
	case "antigravity":
		model = "claude-sonnet-4-6"
		manager.RegisterExecutor(runtimeexecutor.NewAntigravityExecutor(&config.Config{}))
		reply = `{"response":` + reply + `}`
	case "gemini":
		manager.RegisterExecutor(runtimeexecutor.NewGeminiExecutor(&config.Config{}))
	default:
		t.Fatalf("unexpected fixture provider %q", provider)
	}
	var callsMu sync.Mutex
	var hosts []string
	manager.SetRoundTripperProvider(
		cpaFixtureRoundTripper(
			func(r *http.Request) (*http.Response, error) {
				host := r.URL.Hostname()
				callsMu.Lock()
				hosts = append(hosts, host)
				callsMu.Unlock()
				switch host {
				case primaryHost:
					return primary(r)
				case alternateHost:
					if stream {
						return fixtureHTTPResponse(r, http.StatusOK, "text/event-stream", "data: "+reply+"\n\n"), nil
					}
					return fixtureHTTPResponse(r, http.StatusOK, "application/json", reply), nil
				default:
					return nil, fmt.Errorf("unexpected fixture destination %q", host)
				}
			},
		),
	)
	reg := registry.GetGlobalRegistry()
	for _, entry := range []struct{ prefix, host string }{{"0", primaryHost}, {"1", alternateHost}} {
		id := entry.prefix + "-" + t.Name()
		credential := &auth.Auth{
			ID: id, Provider: provider, Status: auth.StatusActive,
			Attributes: map[string]string{"base_url": "https://" + entry.host},
		}
		if provider == "antigravity" {
			credential.Metadata = map[string]any{
				"access_token": "fixture", "project_id": "fixture-project",
				"expired": time.Now().Add(time.Hour).Format(time.RFC3339),
			}
		} else {
			credential.Attributes["api_key"] = "fixture"
		}
		if _, err := manager.Register(t.Context(), credential); err != nil {
			t.Fatal(err)
		}
		reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, Type: provider}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}
	base := handlers.NewBaseAPIHandlers(
		&config.SDKConfig{Streaming: config.StreamingConfig{BootstrapRetries: 1}}, manager,
	)
	router := gin.New()
	router.POST("/v1/messages", claude.NewCodeAPIHandler(base).ClaudeMessages)
	router.POST("/v1/chat/completions", openai.NewAPIHandler(base).ChatCompletions)
	router.POST("/v1/responses", openai.NewResponsesAPIHandler(base).Responses)
	payload := fmt.Sprintf(
		`{"model":%q,"max_tokens":64,"messages":[{"role":"user","content":"fixture"}],"stream":%t}`,
		model, stream,
	)
	if endpoint == "/v1/responses" {
		payload = fmt.Sprintf(`{"model":%q,"input":"fixture","stream":%t}`, model, stream)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	callsMu.Lock()
	defer callsMu.Unlock()
	return recorder, append([]string(nil), hosts...)
}

func TestIssue7513GoogleHTTPFailoverPreservesDeliveryBoundary(t *testing.T) {
	for _, endpoint := range []string{"/v1/messages", "/v1/chat/completions", "/v1/responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream=%t", endpoint, stream), func(t *testing.T) {
					rec, hosts := sendGoogleFixture(
						t, t.Context(), "gemini", endpoint, stream, func(r *http.Request) (*http.Response, error) {
							return fixtureHTTPResponse(
								r, http.StatusForbidden, "application/json",
								(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"fixture ` +
									`credential rejected"}}`),
							), nil
						},
					)
					if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "alternate delivery") ||
						strings.Join(hosts, ",") != "primary.invalid,alternate.invalid" {
						t.Fatalf("HTTP=%d upstream=%v body=%s", rec.Code, hosts, rec.Body)
					}
				},
			)
		}
	}

	const text = `"content":{"parts":[{"text":"partial fixture answer"}]}`
	const partial = `data: {"responseId":"fixture","candidates":[{` + text + `}]}` + "\n\n"
	const malformed = `"finishReason":"MALFORMED_FUNCTION_CALL"`
	const usage = `"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3}`
	for _, tc := range []struct {
		name, frames string
		wantUsage    bool
	}{
		{"EOF", partial, false},
		{"malformed function call", partial + `data: {"candidates":[{` + malformed + `}]}` + "\n\n", false},
		{
			"malformed function call with usage",
			partial + `data: {"candidates":[{` + malformed + `}],` + usage + `}` + "\n\n", true,
		},
		{
			"malformed function call with text and usage",
			`data: {"candidates":[{` + text + `,` + malformed + `}],` + usage + `}` + "\n\n", true,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				rec, hosts := sendGoogleFixture(
					t, t.Context(), "gemini", "/v1/messages", true, func(r *http.Request) (*http.Response, error) {
						return fixtureHTTPResponse(r, http.StatusOK, "text/event-stream", tc.frames), nil
					},
				)
				body := rec.Body.String()
				textAt := strings.Index(body, "partial fixture answer")
				errorAt := strings.Index(body, "event: error\n")
				if rec.Code != http.StatusOK || strings.Join(hosts, ",") != "primary.invalid" ||
					textAt < 0 || errorAt <= textAt || strings.Count(body, "event: error\n") != 1 ||
					strings.Contains(body, "event: message_stop") || strings.Contains(
					body, `"stop_reason":"end_turn"`,
				) {
					t.Fatalf("HTTP=%d upstream=%v body=%s", rec.Code, hosts, body)
				}
				if tc.wantUsage && !strings.Contains(
					body[textAt:errorAt], `"usage":{"input_tokens":2,"output_tokens":1}`,
				) {
					t.Fatalf("usage not delivered before the error: %s", body)
				}
			},
		)
	}
}

func TestIssue7513AntigravityHTTPKeepsDeliveredContentAndSingleFailure(t *testing.T) {
	const first = ((`data: {"response":{"responseId":"fixture","candidates":[{"content":{` +
		`"parts":[{"text":"first fixture `) +
		`reply"}]}}]}}`) + "\n\n"
	const failed = ((`data: {"response":{"responseId":"fixture","candidates":[{"content":{` +
		`"parts":[{"text":"last fixture reply"}]`) +
		`},`) +
		(`"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":3,` +
			`"candidatesTokenCount":2,"totalTokenCount":5}}}`) + "\n\n"
	rec, hosts := sendGoogleFixture(
		t, t.Context(), "antigravity", "/v1/messages", true, func(r *http.Request) (*http.Response, error) {
			return fixtureHTTPResponse(r, http.StatusOK, "text/event-stream", first+failed), nil
		},
	)
	body := rec.Body.String()
	firstAt, lastAt, errorAt := strings.Index(body, "first fixture reply"), strings.Index(
		body, "last fixture reply",
	), strings.Index(body, "event: error\n")
	if rec.Code != http.StatusOK || strings.Join(hosts, ",") != "primary.invalid" ||
		firstAt < 0 || lastAt <= firstAt || errorAt <= lastAt || strings.Count(body, "event: error\n") != 1 ||
		strings.Contains(body, "event: message_stop") || strings.Contains(body, `"stop_reason":"end_turn"`) {
		t.Fatalf("HTTP=%d upstream=%v body=%s", rec.Code, hosts, body)
	}
	if !strings.Contains(body[lastAt:errorAt], `"usage":{"input_tokens":3,"output_tokens":2}`) {
		t.Fatalf("usage not delivered before the error: %s", body)
	}
}
