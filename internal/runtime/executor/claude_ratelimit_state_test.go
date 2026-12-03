package executor

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/google/uuid"
)

func TestClaudeModelScopedRateLimitDoesNotBlockSiblingModel(t *testing.T) {
	const rejection = `{"type":"error","error":{"type":"rate_limit_error","message":"model usage window rejected"}}`
	weeklyReset := time.Now().Add(6 * 24 * time.Hour).Format(time.RFC3339)
	tests := []struct {
		name        string
		targetModel string
		headers     http.Header
		wantDelay   time.Duration
	}{
		{
			name:        "missing status reset keeps scoped deadline",
			targetModel: "claude-sonnet-4-5",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-5h-Reset": {
					time.Now().Add(600 * time.Second).Format(time.RFC3339),
				},
			},
			wantDelay: 600 * time.Second,
		},
		{
			name:        "ordinary model rejection",
			targetModel: "claude-sonnet-4-5",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-5h-Status": {"allowed"},
				"Anthropic-Ratelimit-Unified-7d-Status": {"allowed_warning"},
			},
		},
		{
			name:        "overage-only spend cap",
			targetModel: "claude-sonnet-4-5",
			headers: http.Header{
				"Retry-After":                                         {"60"},
				"Anthropic-Ratelimit-Unified-Status":                  {"rejected"},
				"Anthropic-Ratelimit-Unified-7d-Status":               {"allowed"},
				"Anthropic-Ratelimit-Unified-5h-Utilization":          {"0.00"},
				"Anthropic-Ratelimit-Unified-Overage-Disabled-Reason": {"org_spend_cap_reached"},
			},
		},
		{
			name:        "Fable-only rejection with omitted 5h window",
			targetModel: "claude-fable-5-1",
			headers: http.Header{
				"Retry-After":                                      {"518400"},
				"Anthropic-Ratelimit-Unified-Status":               {"rejected"},
				"Anthropic-Ratelimit-Unified-7d-Status":            {"allowed"},
				"Anthropic-Ratelimit-Unified-7d_oi-Status":         {"rejected"},
				"Anthropic-Ratelimit-Unified-7d_oi-Reset":          {weeklyReset},
				"Anthropic-Ratelimit-Unified-Overage-Status":       {"rejected"},
				"Anthropic-Ratelimit-Unified-Representative-Claim": {"seven_day_overage_included"},
			},
		},
		{
			name:        "Fable-only rejection",
			targetModel: "claude-fable-5-1",
			headers: http.Header{
				"Retry-After":                              {"60"},
				"Anthropic-Ratelimit-Unified-Status":       {"rejected"},
				"Anthropic-Ratelimit-Unified-5h-Status":    {"allowed"},
				"Anthropic-Ratelimit-Unified-7d-Status":    {"allowed_warning"},
				"Anthropic-Ratelimit-Unified-7d_oi-Status": {"rejected"},
			},
		},
	}

	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				const siblingModel = "claude-opus-4-7"
				var targetAttempts, siblingAttempts int
				transport := &auditClaudeContractTransport{
					respond: func(req *http.Request) (*http.Response, error) {
						body, err := io.ReadAll(req.Body)
						if err != nil {
							return nil, err
						}
						status := http.StatusBadRequest
						headers := make(http.Header)
						var reply string
						if strings.Contains(string(body), test.targetModel) {
							targetAttempts++
							status = http.StatusTooManyRequests
							headers = test.headers.Clone()
							reply = rejection
						} else if strings.Contains(string(body), siblingModel) {
							siblingAttempts++
							status = http.StatusOK
							reply = `{"id":"msg-synthetic","type":"message","model":"claude-opus-4-7",` +
								`"role":"assistant","content":[{"type":"text","text":"ok"}]}`
						}
						headers.Set("Content-Type", "application/json")
						return &http.Response{
							StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(reply)),
							Request: req,
						}, nil
					},
				}

				cfg := &config.Config{}
				manager := cliproxyauth.NewManager(nil, nil, nil)
				manager.SetRetryConfig(0, 0, 0)
				manager.RegisterExecutor(NewClaudeExecutor(cfg))

				auth := &cliproxyauth.Auth{
					ID:       uuid.NewString() + "-claude-model-scope",
					Provider: "claude",
					Status:   cliproxyauth.StatusActive,
					Attributes: map[string]string{
						"api_key":  "synthetic-rate-limit-fixture",
						"base_url": "https://claude-rate-limit-fixture.invalid",
					},
				}
				ctx := auditClaudeContractContext(t, cfg, auth, transport)
				registry.GetGlobalRegistry().RegisterClient(
					auth.ID, "claude", []*registry.ModelInfo{
						{ID: test.targetModel},
						{ID: siblingModel},
					},
				)
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
					t.Fatalf("register auth: %v", errRegister)
				}

				requestPayload := []byte(`{"max_tokens":16,"messages":[{"role":"user","content":"reply OK"}]}`)
				options := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatClaude,
					ResponseFormat: sdktranslator.FormatClaude,
				}
				_, errTarget := manager.Execute(
					ctx, []string{"claude"}, cliproxyexecutor.Request{
						Model:   test.targetModel,
						Payload: requestPayload,
					}, options,
				)
				if code := testExecutorStatusCode(errTarget); code != http.StatusTooManyRequests {
					t.Fatalf("target status = %d, error = %v, want 429", code, errTarget)
				}
				if targetAttempts != 1 {
					t.Fatalf("target model attempts = %d, want 1", targetAttempts)
				}
				current, ok := manager.GetByID(auth.ID)
				if !ok || current == nil {
					t.Fatal("auth missing after model-scoped rejection")
				}
				if current.StateEffectScope == cliproxyexecutor.StateEffectScopeCredential ||
					(current.LastError !=
						nil &&
						current.LastError.ExplicitExecutionDisposition().EffectScope ==
							cliproxyexecutor.StateEffectScopeCredential) {
					t.Fatalf("model-scoped rejection became credential-scoped: %+v", current)
				}
				targetState := current.ModelStates[test.targetModel]
				if targetState == nil || !targetState.Unavailable ||
					targetState.EffectScope != cliproxyexecutor.StateEffectScopeExactModel {
					t.Fatalf("target model state = %+v, want exact-model unavailable", targetState)
				}

				remaining := time.Until(targetState.NextRetryAfter)
				if test.wantDelay > 0 {
					if remaining < test.wantDelay-time.Second || remaining > test.wantDelay+30*time.Second {
						t.Fatalf(
							"scoped deadline=%s want=[%s,%s]", remaining, test.wantDelay-time.Second,
							test.wantDelay+30*time.Second,
						)
					}
				} else if targetState.NextRetryAfter.IsZero() || remaining > time.Minute {
					t.Fatalf("scoped deadline = %v, want local quota backoff", targetState.NextRetryAfter)
				}

				response, errSibling := manager.Execute(
					ctx, []string{"claude"}, cliproxyexecutor.Request{
						Model:   siblingModel,
						Payload: requestPayload,
					}, options,
				)
				if errSibling != nil {
					t.Fatalf("sibling model error = %v", errSibling)
				}
				if len(response.Payload) == 0 {
					t.Fatal("sibling model response is empty")
				}
				if siblingAttempts != 1 {
					t.Fatalf("sibling model attempts = %d, want 1", siblingAttempts)
				}
			},
		)
	}
}
