package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestGoogleRuntimeProjectRefreshTOSPartialResult(t *testing.T) {
	for _, scenario := range []string{
		"load", "onboard", "untyped", "wrong origin", "wrong bearer", "truncated", "network",
	} {
		t.Run(
			scenario, func(t *testing.T) {
				manager, exec, credential := registerAntigravityTOSFixture(t, "", &config.Config{})
				delete(credential.Metadata, "project_id")
				oauthCalls, projectCalls := 0, 0
				transport := antigravityRoundTripFunc(
					func(req *http.Request) (*http.Response, error) {
						if req.URL.Path == "/token" {
							oauthCalls++
							return googlePayloadResponse(
								req,
								`{"access_token":"rotated-access","refresh_token":"rotated-refresh",`+
									`"expires_in":3600,"scope":"rotated-scope"}`,
							), nil
						}
						projectCalls++
						if req.Header.Get("Authorization") != "Bearer rotated-access" {
							t.Fatal("project discovery did not use the issued access token")
						}
						if scenario == "network" {
							return nil, io.ErrUnexpectedEOF
						}
						if scenario == "onboard" && req.URL.Path == antigravityLoadCodeAssistPath {
							return googlePayloadResponse(
								req, `{"allowedTiers":[{"id":"synthetic-tier","isDefault":true}]}`,
							), nil
						}
						body := strings.ReplaceAll(
							fixtureAntigravityTOSDenied, "TOS_VIOLATION", "WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT",
						)
						final := req
						switch scenario {
						case "untyped":
							body = strings.Replace(body, `"@type":"type.googleapis.com/google.rpc.ErrorInfo",`, "", 1)
						case "wrong origin":
							final = req.Clone(req.Context())
							final.URL, _ = url.Parse("https://other.synthetic.invalid" + req.URL.Path)
						case "wrong bearer":
							final = req.Clone(req.Context())
							final.Header.Set("Authorization", "Bearer other-synthetic-access")
						case "truncated":
							body = body[:len(body)-1]
						}
						return &http.Response{
							StatusCode: http.StatusForbidden, Header: make(http.Header),
							Body: io.NopCloser(strings.NewReader(body)), Request: final,
						}, nil
					},
				)
				updated, err := exec.Refresh(util.WithRoundTripper(t.Context(), transport), credential)
				partial, marked := errors.AsType[interface {
					error
					OAuthRefreshTOSViolation() bool
				}](err)
				wantPartial := scenario == "load" || scenario == "onboard"
				if marked != wantPartial || marked && !partial.OAuthRefreshTOSViolation() ||
					!wantPartial && err != nil {
					t.Fatalf("partial=%t error=%v, want partial=%t", marked, err, wantPartial)
				}
				if updated == nil || updated.Metadata["access_token"] != "rotated-access" ||
					updated.Metadata["refresh_token"] != "rotated-refresh" ||
					updated.Metadata["scope"] != "rotated-scope" || oauthCalls != 1 {
					t.Fatalf("refresh lost issued metadata: updated=%v OAuth calls=%d", updated != nil, oauthCalls)
				}
				if wantPartial {
					denied, trusted := errors.AsType[interface {
						error
						IsAntigravityTOSViolation() bool
					}](err)
					if !trusted || !denied.IsAntigravityTOSViolation() ||
						testExecutorStatusCode(err) != http.StatusForbidden || strings.Contains(
						err.Error(), "private",
					) {
						t.Fatalf("partial result lost the trusted, sanitized HTTP denial: %v", err)
					}
					wantProjectCalls := 1
					if scenario == "onboard" {
						wantProjectCalls = 2
					}
					if projectCalls != wantProjectCalls {
						t.Fatalf("discovery continued after terminal TOS: %d calls", projectCalls)
					}
				}
				current, _ := manager.GetByID(credential.ID)
				if coreauth.HasAntigravityTOSViolation(current) ||
					current.Metadata["refresh_token"] != "synthetic-grant" {
					t.Fatal("runtime published a stop or rotated the stored grant before Manager commit")
				}
			},
		)
	}
}

func TestGoogleRuntimeProjectRefreshTOSManagerCommit(t *testing.T) {
	for _, scenario := range []string{"tos", "cancel after denial", "relogin", "network"} {
		t.Run(
			scenario, func(t *testing.T) {
				manager, _, credential := registerAntigravityTOSFixture(t, "", &config.Config{})
				delete(credential.Metadata, "project_id")
				var err error
				credential, err = manager.Update(t.Context(), credential)
				if err != nil {
					t.Fatal(err)
				}
				oauthCalls, projectCalls := 0, 0
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				transport := antigravityRoundTripFunc(
					func(req *http.Request) (*http.Response, error) {
						if req.URL.Path == "/token" {
							oauthCalls++
							if scenario == "relogin" {
								replacement := credential.Clone()
								replacement.Metadata["access_token"] = "relogin-access"
								replacement.Metadata["refresh_token"] = "relogin-grant"
								replacement.Metadata["project_id"] = "relogin-project"
								if _, errRegister := manager.Register(t.Context(), replacement); errRegister != nil {
									t.Fatal(errRegister)
								}
							}
							return googlePayloadResponse(
								req,
								`{"access_token":"committed-access","refresh_token":"committed-refresh",`+
									`"expires_in":3600,"scope":"committed-scope"}`,
							), nil
						}
						projectCalls++
						if req.Header.Get("Authorization") != "Bearer committed-access" {
							t.Fatal("discovery used a different credential from the refresh result")
						}
						if scenario == "network" {
							return nil, io.ErrUnexpectedEOF
						}
						if scenario == "cancel after denial" {
							cancel()
						}
						return &http.Response{
							StatusCode: http.StatusForbidden, Header: make(http.Header),
							Body: io.NopCloser(strings.NewReader(fixtureAntigravityTOSDenied)), Request: req,
						}, nil
					},
				)
				_, err = manager.ForceRefreshAuth(util.WithRoundTripper(ctx, transport), credential.ID)
				current, _ := manager.GetByID(credential.ID)
				wantToken := "committed-refresh"
				wantTOS := scenario == "tos" || scenario == "cancel after denial"
				if scenario == "relogin" {
					wantToken = "relogin-grant"
					if err == nil || !strings.Contains(err.Error(), "stale") {
						t.Fatalf("relogin did not reject the old refresh: %v", err)
					}
				} else if wantTOS && testExecutorStatusCode(err) != http.StatusForbidden || !wantTOS && err != nil {
					t.Fatalf("refresh outcome=%v, want TOS=%t", err, wantTOS)
				}
				if current == nil || current.Metadata["refresh_token"] != wantToken ||
					coreauth.HasAntigravityTOSViolation(current) != wantTOS ||
					wantTOS && current.Status != coreauth.StatusDisabled || oauthCalls != 1 {
					t.Fatalf(
						"committed state: current=%v TOS=%t OAuth=%d error=%v", current != nil,
						coreauth.HasAntigravityTOSViolation(current), oauthCalls, err,
					)
				}
				if wantTOS && (current.Metadata["scope"] != "committed-scope" || projectCalls != 1) {
					t.Fatalf(
						"TOS commit lost scope or repeated discovery: scope=%v project calls=%d",
						current.Metadata["scope"], projectCalls,
					)
				}
				data, errRead := os.ReadFile(credential.Attributes[coreauth.AttributePath])
				if errRead != nil || gjson.GetBytes(data, "refresh_token").Str != wantToken {
					t.Fatalf("durable refresh result was lost: %v", errRead)
				}
				if wantTOS {
					store := sdkauth.NewFileTokenStore()
					store.SetBaseDir(filepath.Dir(credential.Attributes[coreauth.AttributePath]))
					reopened := coreauth.NewManager(store, nil, nil)
					t.Cleanup(func() { _ = reopened.StopDeferredAuthRecreates(context.Background()) })
					if errLoad := reopened.Load(t.Context()); errLoad != nil {
						t.Fatal(errLoad)
					}
					restored, _ := reopened.GetByID(credential.ID)
					if restored == nil || restored.Metadata["refresh_token"] != wantToken ||
						!coreauth.HasAntigravityTOSViolation(restored) || restored.Status != coreauth.StatusDisabled {
						t.Fatal("reload lost the rotated grant or its terminal stop")
					}
				}
			},
		)
	}
}

func TestGoogleRuntimeProjectPrepareReportsTrustedTOS(t *testing.T) {
	manager, _, credential := registerAntigravityTOSFixture(t, "", &config.Config{})
	delete(credential.Metadata, "project_id")
	if _, err := manager.Update(t.Context(), credential); err != nil {
		t.Fatal(err)
	}
	calls := 0
	transport := antigravityRoundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			calls++
			if req.URL.Path != antigravityLoadCodeAssistPath {
				return nil, fmt.Errorf("unexpected synthetic path: %s", req.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusForbidden, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(fixtureAntigravityTOSDenied)), Request: req,
			}, nil
		},
	)
	_, err := manager.ExecuteCount(
		util.WithRoundTripper(t.Context(), transport), []string{"antigravity"}, core.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"synthetic"}]}]}}`),
		}, core.Options{SourceFormat: translator.FormatAntigravity},
	)
	current, _ := manager.GetByID(credential.ID)
	if testExecutorStatusCode(err) != http.StatusForbidden ||
		!coreauth.HasAntigravityTOSViolation(current) || calls != 1 {
		t.Fatalf(
			"request preparation lost native TOS: status=%d TOS=%t calls=%d", testExecutorStatusCode(err),
			coreauth.HasAntigravityTOSViolation(current), calls,
		)
	}
}
