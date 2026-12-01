package executor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executionregistry"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

const fixtureAntigravityTOSDenied = ((`{"error":{"code":403,"status":"PERMISSION_DENIED",` +
	`"message":"synthetic private message","details":[{`) +
	`"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://` +
	`synthetic.invalid/appeal?proof=private"}}]}}`)

func registerAntigravityTOSFixture(t *testing.T, base string, cfg *config.Config) (
	*coreauth.Manager,
	*AntigravityExecutor,
	*coreauth.Auth,
) {
	t.Helper()
	store := auth.NewFileTokenStore()
	store.SetBaseDir(t.TempDir())
	manager := coreauth.NewManager(store, nil, nil)
	t.Cleanup(func() { _ = manager.StopDeferredAuthRecreates(context.Background()) })
	manager.SetConfig(cfg)
	exec := NewAntigravityExecutor(cfg)
	manager.RegisterExecutor(exec)
	credential := antigravityCountTokensAuth(base, "tos.json")
	credential.Metadata["type"] = "antigravity"
	credential.Metadata["refresh_token"] = "synthetic-grant"
	credential.Status = coreauth.StatusActive
	registered, err := manager.Register(t.Context(), credential)
	if err != nil || registered == nil {
		t.Fatalf("register synthetic auth: %v", err)
	}
	models := registry.GetGlobalRegistry()
	models.RegisterClient(registered.ID, "antigravity", []*registry.ModelInfo{{ID: "gemini-2.5-flash"}})
	t.Cleanup(func() { models.UnregisterClient(registered.ID) })
	return manager, exec, registered
}

func TestAntigravityTOSNativeCallers(t *testing.T) {
	for _, path := range []string{
		antigravityGeneratePath, antigravityStreamPath, antigravityCountTokensPath, antigravityLoadCodeAssistPath,
		"/v1internal:retrieveUserQuotaSummary",
	} {
		t.Run(
			path, func(t *testing.T) {
				cfg := &config.Config{}
				manager, exec, credential := registerAntigravityTOSFixture(t, "", cfg)
				calls := 0
				transport := &auditClaudeContractTransport{
					respond: func(req *http.Request) (*http.Response, error) {
						calls++
						if req.URL.Path != path || !antigravityNativeTOSRequest(req) ||
							req.Header.Get("Authorization") != "Bearer test-token" {
							t.Fatalf("unexpected synthetic request: %s", req.URL)
						}
						if req.Body != nil {
							_ = req.Body.Close()
						}
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Body:       io.NopCloser(strings.NewReader(fixtureAntigravityTOSDenied)), Request: req,
						}, nil
					},
				}
				ctx := util.WithRoundTripper(t.Context(), transport)
				if newAntigravityHTTPClient(ctx, cfg, credential, 0).Transport != transport {
					t.Fatal("native TOS test transport is not memory-isolated")
				}
				req := core.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"synthetic"}]}]}}`),
				}
				opts := core.Options{SourceFormat: translator.FormatAntigravity}
				var err error
				var body string
				switch path {
				case antigravityGeneratePath:
					_, err = manager.Execute(ctx, []string{"antigravity"}, req, opts)
				case antigravityStreamPath:
					_, err = manager.ExecuteStream(ctx, []string{"antigravity"}, req, opts)
				case antigravityCountTokensPath:
					_, err = manager.ExecuteCount(ctx, []string{"antigravity"}, req, opts)
				case antigravityLoadCodeAssistPath:
					exec.updateAntigravityCreditsBalance(ctx, credential, "test-token")
				default:
					httpReq, errReq := http.NewRequestWithContext(
						ctx, http.MethodPost, antigravityBaseURLDaily+path, nil,
					)
					if errReq != nil {
						t.Fatal(errReq)
					}
					resp, errReq := manager.HttpRequest(ctx, credential, httpReq)
					if errReq != nil || resp.StatusCode != http.StatusForbidden {
						t.Fatalf("raw SDK response = %v, %v", resp, errReq)
					}
					data, errRead := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if errRead != nil {
						t.Fatal(errRead)
					}
					body = string(data)
				}
				if path == antigravityGeneratePath || path == antigravityStreamPath ||
					path == antigravityCountTokensPath {
					if outcome, ok := errors.AsType[core.ExecutionDispositionError](err); !ok ||
						testExecutorStatusCode(
							err,
						) != http.StatusForbidden ||
						outcome.ExecutionDisposition().RetryDirective != core.RetryDirectiveNoRetry {
						t.Fatalf("expected a non-retryable 403, got %v", err)
					}
					body = err.Error()
				}
				if strings.Contains(body, "private") || strings.Contains(
					body, "appeal",
				) || body != "" && !strings.Contains(body, "TOS_VIOLATION") {
					t.Fatalf("denial details escaped sanitization: %s", body)
				}
				if calls != 1 {
					t.Fatalf("attempts = %d, want 1", calls)
				}
				stopped, ok := manager.GetByID(credential.ID)
				if !ok || !coreauth.HasAntigravityTOSViolation(stopped) || stopped.Disabled ||
					stopped.Status != coreauth.StatusDisabled {
					t.Fatal("credential did not acquire an independent terminal stop")
				}
				if _, err = manager.Register(ctx, credential.Clone()); err != nil {
					t.Fatal(err)
				}
				if _, err = manager.ExecuteCount(ctx, []string{"antigravity"}, req, opts); err == nil || calls != 1 {
					t.Fatalf("terminal credential was selected after a same-grant registration: %v", err)
				}
				reopened := auth.NewFileTokenStore()
				reopened.SetBaseDir(filepath.Dir(credential.Attributes[coreauth.AttributePath]))
				restarted := coreauth.NewManager(reopened, nil, nil)
				t.Cleanup(func() { _ = restarted.StopDeferredAuthRecreates(context.Background()) })
				if err = restarted.Load(ctx); err != nil {
					t.Fatal(err)
				}
				stopAfterLoad, _ := restarted.GetByID(credential.ID)
				if !coreauth.HasAntigravityTOSViolation(stopAfterLoad) ||
					stopAfterLoad.Status != coreauth.StatusDisabled {
					t.Fatal("manager reload lost the terminal stop")
				}
			},
		)
	}
}

func TestAntigravityTOSDirectRequiresTrustedCompleteResponse(t *testing.T) {
	for _, tc := range []struct {
		name, url, responseURL, host, body string
		readError                          bool
	}{
		{name: "plain forbidden", body: `{"error":{"message":"TOS_VIOLATION"}}`},
		{
			name: "wrong type",
			body: strings.Replace(fixtureAntigravityTOSDenied, "google.rpc.ErrorInfo", "other.ErrorInfo", 1),
		},
		{
			name: "validation required",
			body: strings.Replace(fixtureAntigravityTOSDenied, "TOS_VIOLATION", "VALIDATION_REQUIRED", 1),
		},
		{name: "partial read", body: fixtureAntigravityTOSDenied, readError: true},
		{name: "unknown path", url: antigravityBaseURLDaily + "/custom", body: fixtureAntigravityTOSDenied},
		{
			name: "wrong port", url: "https://daily-cloudcode-pa.googleapis.com:8443" + antigravityGeneratePath,
			body: fixtureAntigravityTOSDenied,
		},
		{
			name: "wrong scheme", url: "http://daily-cloudcode-pa.googleapis.com" + antigravityGeneratePath,
			body: fixtureAntigravityTOSDenied,
		},
		{name: "wrong host override", host: "untrusted.synthetic.invalid", body: fixtureAntigravityTOSDenied},
		{
			name: "wrong final origin", responseURL: "https://untrusted.synthetic.invalid" + antigravityGeneratePath,
			body: fixtureAntigravityTOSDenied,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				manager, _, credential := registerAntigravityTOSFixture(t, "", &config.Config{})
				const root = "https://daily-cloudcode-pa.googleapis.com"
				target := tc.url
				if target == "" {
					target = root + antigravityGeneratePath
				}
				failure := io.ErrUnexpectedEOF
				transport := antigravityCountTokensRoundTripFunc(
					func(req *http.Request) (*http.Response, error) {
						finalReq := req
						if tc.responseURL != "" {
							var err error
							finalReq, err = http.NewRequest(req.Method, tc.responseURL, nil)
							if err != nil {
								t.Fatal(err)
							}
							finalReq.Header = req.Header.Clone()
						}
						var data io.Reader = strings.NewReader(tc.body)
						if tc.readError {
							data = io.MultiReader(data, iotest.ErrReader(failure))
						}
						return &http.Response{
							StatusCode: http.StatusForbidden, Body: io.NopCloser(data), Request: finalReq,
						}, nil
					},
				)
				ctx := util.WithRoundTripper(t.Context(), transport)
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
				if err != nil {
					t.Fatal(err)
				}
				if tc.host != "" {
					req.Host = tc.host
				}
				resp, err := manager.HttpRequest(ctx, credential, req)
				if err != nil || resp.StatusCode != http.StatusForbidden {
					t.Fatalf("raw response = %v, %v", resp, err)
				}
				got, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if string(got) != tc.body || tc.readError && !errors.Is(err, failure) || !tc.readError && err != nil {
					t.Fatalf("raw unrelated 403 body or error changed: %s, %v", got, err)
				}
				current, _ := manager.GetByID(credential.ID)
				if coreauth.HasAntigravityTOSViolation(current) || current.Status != coreauth.StatusActive {
					t.Fatal("ineligible response disabled the credential")
				}
			},
		)
	}
}
func TestAntigravityTOSHomeOwnsCredential(t *testing.T) {
	cfg := &config.Config{
		Home: config.HomeConfig{Enabled: true}, Antigravity: config.AntigravityConfig{TOSPauseWindow: "1m"},
	}
	manager, _, credential := registerAntigravityTOSFixture(t, "", cfg)
	const model = "gemini-2.5-flash"
	selected := credential.Clone()
	selected.Index = "synthetic-home-index"
	payload, err := json.Marshal(map[string]any{"auth_index": selected.Index, "model": model, "auth": selected})
	if err != nil {
		t.Fatal(err)
	}
	manager.PublishHomeDispatch(&homeOpenAICompatDispatcher{payload: payload}, executionregistry.New(), 1)
	calls := 0
	transport := antigravityCountTokensRoundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(fixtureAntigravityTOSDenied)),
				Request: req,
			}, nil
		},
	)
	ctx := util.WithRoundTripper(t.Context(), transport)
	request := core.Request{
		Model: model, Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"synthetic"}]}]}}`),
	}
	_, err = manager.Execute(
		ctx, []string{"antigravity"}, request, core.Options{SourceFormat: translator.FormatAntigravity},
	)
	if d, ok := errors.AsType[core.ExecutionDispositionError](err); !ok ||
		testExecutorStatusCode(err) != http.StatusForbidden ||
		d.ExecutionDisposition().RetryDirective != core.RetryDirectiveNoRetry ||
		calls != 1 {
		t.Fatalf("Home TOS response = %v, attempts = %d", err, calls)
	}
	current, _ := manager.GetByID(credential.ID)
	if current.Status != coreauth.StatusActive || coreauth.HasAntigravityTOSViolation(current) || current.Failed != 0 {
		t.Fatal("Home's denial changed a local credential with the same ID")
	}
}

func TestAntigravityTOSDoesNotOverwriteFileReplacedBeforeWatcher(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{TOSPauseWindow: "1m"}}
	manager, _, credential := registerAntigravityTOSFixture(t, "", cfg)
	const replacement = ((`{"type":"antigravity","access_token":"replacement-access",` +
		`"refresh_token":"replacement-grant",`) +
		`"project_id":"synthetic"}`)
	path := credential.Attributes[coreauth.AttributePath]
	transport := antigravityCountTokensRoundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			if err := os.WriteFile(path, []byte(replacement), 0o600); err != nil {
				t.Fatal(err)
			}
			return &http.Response{
				StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(fixtureAntigravityTOSDenied)),
				Request: req,
			}, nil
		},
	)
	ctx := util.WithRoundTripper(t.Context(), transport)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, antigravityBaseURLDaily+antigravityGeneratePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := manager.HttpRequest(ctx, credential, req)
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("raw SDK response = %v, %v", resp, err)
	}
	_ = resp.Body.Close()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != replacement {
		t.Fatalf("late response overwrote replacement: %v", err)
	}
	if err := manager.Load(ctx); err != nil {
		t.Fatal(err)
	}
	current, _ := manager.GetByID(credential.ID)
	if current == nil || current.Status != coreauth.StatusActive || coreauth.HasAntigravityTOSViolation(current) {
		t.Fatal("replacement inherited the stop")
	}
	if _, err := current.CheckAntigravityTOS(ctx); err != nil {
		t.Fatalf("response from replaced file paused the new grant: %v", err)
	}
}
