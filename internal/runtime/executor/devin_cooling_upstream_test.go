package executor

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestDevinUpstreamCoolingOnlyRecognizedQuota(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, accepted := range []bool{false, true} {
			for _, message := range []string{
				"daily usage quota has been exhausted", "weekly usage quota has been exhausted",
				"model capacity exhausted", "monthly quota exhausted", "rate limit",
			} {
				cause := newUpstreamStatusErrMessage(429, message, http.Header{"Retry-After": {"30"}})
				err := devinQuotaScopedError(cause, nil, time.Now(), accepted, enabled)
				var marker interface{ IsDevinQuotaExhausted() bool }
				recognized := strings.Contains(message, "usage quota")
				if errors.As(err, &marker) != recognized {
					t.Fatalf("%q quota marker mismatch", message)
				}
				if recognized {
					disposition := err.(cliproxyexecutor.ExecutionDispositionError).ExecutionDisposition()
					want := cliproxyexecutor.StateEffectScopeCredential
					if enabled {
						want = cliproxyexecutor.StateEffectScopeExactModel
					}
					if disposition.EffectScope != want ||
						accepted && (disposition.Outcome != cliproxyexecutor.ExecutionOutcomeUnknown ||
							disposition.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry) {
						t.Fatalf("%q disposition=%+v", message, disposition)
					}
				}
			}
		}
	}
}

func TestDevinUpstreamCoolingReachesHTTPAndConnectConsumers(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, connect := range []bool{false, true} {
			t.Run(
				strings.Join(
					[]string{
						map[bool]string{false: "execute", true: "stream"}[streaming],
						map[bool]string{false: "http", true: "connect"}[connect],
					}, "/",
				), func(t *testing.T) {
					for _, enabled := range []bool{false, true} {
						cfg := &config.Config{}
						cfg.Devin.ModelLevelCooling = enabled
						ctx := util.WithRoundTripper(
							t.Context(), devinTestRoundTripper(
								func(req *http.Request) (*http.Response, error) {
									status, body := 429, []byte(`{"message":"daily usage quota has been exhausted"}`)
									if connect {
										status = 200
										body = helps.WrapConnectEnvelopeWithFlag(
											helps.ConnectFlagEndStream,
											[]byte(`{"error":{"code":"resource_exhausted",`+
												`"message":"daily usage quota has been exhausted"}}`),
										)
									}
									return &http.Response{
										StatusCode: status,
										Header:     http.Header{"Content-Type": {"application/connect+proto"}},
										Body:       io.NopCloser(bytes.NewReader(body)), Request: req,
									}, nil
								},
							),
						)
						e := NewDevinExecutor(cfg)
						a := &cliproxyauth.Auth{
							ID: "synthetic-devin", Provider: "devin", Attributes: map[string]string{
								"api_key": "synthetic-token", "base_url": "https://devin.invalid",
							},
						}
						req := cliproxyexecutor.Request{
							Model:   "devin/swe-2",
							Payload: []byte(`{"input":[{"type":"user_input","content":"hello"}]}`),
						}
						opts := cliproxyexecutor.Options{
							SourceFormat: translator.FormatInteractions, ResponseFormat: translator.FormatInteractions,
						}
						var failure error
						if streaming {
							result, err := e.ExecuteStream(ctx, a, req, opts)
							failure = err
							if err == nil {
								for chunk := range result.Chunks {
									if chunk.Err != nil {
										failure = chunk.Err
									}
								}
							}
						} else {
							_, failure = e.Execute(ctx, a, req, opts)
						}
						var marker interface{ IsDevinQuotaExhausted() bool }
						var disposition cliproxyexecutor.ExecutionDispositionError
						if !errors.As(failure, &marker) || !marker.IsDevinQuotaExhausted() || !errors.As(
							failure, &disposition,
						) {
							t.Fatalf("quota identity lost: %v", failure)
						}
						want := cliproxyexecutor.StateEffectScopeCredential
						if enabled {
							want = cliproxyexecutor.StateEffectScopeExactModel
						}
						actual := disposition.ExecutionDisposition()
						if actual.EffectScope != want ||
							connect && actual.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry {
							t.Fatalf("cooling=%v connect=%v disposition=%+v", enabled, connect, actual)
						}
					}
				},
			)
		}
	}
}
