package executor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	codexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	fileauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func makeTestCodexRefreshJWT(t *testing.T, planType, accountID string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	authInfo := map[string]any{"chatgpt_account_id": accountID}
	if planType != "" {
		authInfo["chatgpt_plan_type"] = planType
	}
	payload, err := json.Marshal(
		map[string]any{
			"email": "user@example.com", "https://api.openai.com/auth": authInfo,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + "."
}

func codexRefreshTestContext(t *testing.T, idToken, refreshToken string) context.Context {
	t.Helper()
	calls := 0
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	ctx = codexauth.WithRefreshJournal(ctx, codexauth.FileRefreshJournal{Dir: t.TempDir()})
	t.Cleanup(
		func() {
			if calls != 1 {
				t.Errorf("refresh request count = %d, want 1", calls)
			}
		},
	)
	return util.WithRoundTripper(
		ctx, devinTestRoundTripper(
			func(request *http.Request) (*http.Response, error) {
				calls++
				if request.Method != http.MethodPost || request.URL.String() != "https://auth.openai.com/oauth/token" {
					return nil, fmt.Errorf("unexpected synthetic OAuth request: %s %s", request.Method, request.URL)
				}
				if err := request.ParseForm(); err != nil {
					return nil, err
				}
				if request.Form.Get("refresh_token") != refreshToken {
					return nil, fmt.Errorf("refresh request did not preserve its selected credential")
				}
				body, err := json.Marshal(
					map[string]any{
						"access_token": "new-mock-access-token", "refresh_token": "new-mock-refresh-token",
						"id_token": idToken, "token_type": "Bearer", "expires_in": 3600,
					},
				)
				if err != nil {
					return nil, err
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader(string(body))), Request: request,
				}, nil
			},
		),
	)
}

func saveCodexRefreshPlan(
	t *testing.T, ctx context.Context, auth *cliproxyauth.Auth,
	filename, wantPlan string,
) map[string]any {
	t.Helper()
	dir := t.TempDir()
	store := fileauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	auth.Attributes[cliproxyauth.AttributePath] = filepath.Join(dir, filename)
	path, err := store.Save(ctx, auth)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if got := saved["plan_type"]; got != wantPlan {
		t.Errorf("credential file plan_type = %v, want %q", got, wantPlan)
	}
	return saved
}

func TestCodexExecutorRefresh_MissingPlanTypeDefaultsToFree(t *testing.T) {
	idToken := makeTestCodexRefreshJWT(t, "", "acc-codex-test")
	ctx := codexRefreshTestContext(t, idToken, "valid-refresh-token")
	storage := &codexauth.TokenStorage{
		IDToken: "old-id-token", AccessToken: "old-access-token",
		RefreshToken: "old-refresh-token", PlanType: "unknown",
	}
	auth := &cliproxyauth.Auth{
		ID: "test-codex-refresh", Provider: "codex", Storage: storage,
		Metadata:   map[string]any{"refresh_token": "valid-refresh-token"},
		Attributes: map[string]string{"plan_type": "unknown"},
	}
	refreshed, err := newCodexExecutor(&config.Config{}).Refresh(ctx, auth)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Attributes["plan_type"] != "free" || refreshed.Metadata["plan_type"] != "free" {
		t.Errorf(
			"refreshed plan_type = %q / %v, want free",
			refreshed.Attributes["plan_type"], refreshed.Metadata["plan_type"],
		)
	}
	if storage.PlanType != "unknown" {
		t.Errorf("original storage plan_type = %q, want unknown", storage.PlanType)
	}
	updated, ok := refreshed.Storage.(*codexauth.TokenStorage)
	if !ok || updated == nil || updated == storage || updated.PlanType != "free" {
		t.Fatalf("refreshed storage = %#v, want independent free plan storage", refreshed.Storage)
	}
	saveCodexRefreshPlan(t, ctx, refreshed, "codex-refreshed.json", "free")
}

func TestCodexExecutorRefresh_ExtractsPlanTypeWhenPresent(t *testing.T) {
	idToken := makeTestCodexRefreshJWT(t, "team", "acc-codex-test-team")
	ctx := codexRefreshTestContext(t, idToken, "valid-refresh-token-team")
	storage := &codexauth.TokenStorage{
		IDToken: "old-id-token", AccessToken: "old-access-token",
		RefreshToken: "old-refresh-token", PlanType: "free",
	}
	auth := &cliproxyauth.Auth{
		ID: "test-codex-refresh-team", Provider: "codex", Storage: storage,
		Metadata:   map[string]any{"refresh_token": "valid-refresh-token-team"},
		Attributes: map[string]string{"plan_type": "free"},
	}
	refreshed, err := newCodexExecutor(&config.Config{}).Refresh(ctx, auth)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Attributes["plan_type"] != "team" || refreshed.Metadata["plan_type"] != "team" {
		t.Errorf(
			"refreshed plan_type = %q / %v, want team",
			refreshed.Attributes["plan_type"], refreshed.Metadata["plan_type"],
		)
	}
	if storage.PlanType != "free" {
		t.Errorf("original storage plan_type = %q, want free", storage.PlanType)
	}
	updated, ok := refreshed.Storage.(*codexauth.TokenStorage)
	if !ok || updated == nil || updated == storage || updated.PlanType != "team" {
		t.Fatalf("refreshed storage = %#v, want independent team plan storage", refreshed.Storage)
	}
	saveCodexRefreshPlan(t, ctx, refreshed, "codex-team-refreshed.json", "team")
}

func TestCodexExecutorRefresh_EmptyAttributesSnapshotIsolation(t *testing.T) {
	idToken := makeTestCodexRefreshJWT(t, "", "acc-codex-empty-attrs")
	ctx := codexRefreshTestContext(t, idToken, "valid-refresh-token")
	emptyAttrs := map[string]string{}
	storage := &codexauth.TokenStorage{
		IDToken: "old-id-token", AccessToken: "old-access-token",
		RefreshToken: "old-refresh-token",
	}
	auth := &cliproxyauth.Auth{
		ID: "test-codex-empty-attrs", Provider: "codex", Storage: storage,
		Attributes: emptyAttrs, Metadata: map[string]any{"refresh_token": "valid-refresh-token"},
	}
	refreshed, err := newCodexExecutor(&config.Config{}).Refresh(ctx, auth)
	if err != nil {
		t.Fatal(err)
	}
	if got := refreshed.Attributes["plan_type"]; got != "free" {
		t.Errorf("refreshed plan_type = %q, want free", got)
	}
	if _, exists := emptyAttrs["plan_type"]; exists || len(emptyAttrs) != 0 {
		t.Errorf("original empty attributes changed: %#v", emptyAttrs)
	}
}

func TestCodexRefreshUsesRealFileTokenStoreJournal(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("unknown=%t", unknown), func(t *testing.T) {
				dir := t.TempDir()
				const name = "codex-fixture.json"
				path := filepath.Join(dir, name)
				seed := []byte(
					`{"type":"codex","access_token":"original","refresh_token":"synthetic-grant","plan_type":"free"}`,
				)
				if err := os.WriteFile(path, seed, 0o600); err != nil {
					t.Fatal(err)
				}
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), devinTestRoundTripper(
						func(r *http.Request) (*http.Response, error) {
							calls++
							if r.URL.String() != "https://auth.openai.com/oauth/token" || r.ParseForm() != nil ||
								r.Form.Get("refresh_token") != "synthetic-grant" {
								t.Fatal("unexpected issuer or refresh grant")
							}
							if unknown {
								return nil, io.ErrUnexpectedEOF
							}
							return &http.Response{
								StatusCode: http.StatusOK, Header: http.Header{}, Request: r,
								Body: io.NopCloser(
									strings.NewReader(
										`{"access_token":"rotated","refresh_token":"synthetic-next","expires_in":3600}`,
									),
								),
							}, nil
						},
					),
				)
				managers := 1
				if unknown {
					managers = 2
				}
				for range managers {
					store := fileauth.NewFileTokenStore()
					store.SetBaseDir(dir)
					manager := cliproxyauth.NewManager(store, nil, nil)
					manager.RegisterExecutor(NewCodexAutoExecutor(&config.Config{AuthDir: dir}))
					if err := manager.Load(ctx); err != nil {
						t.Fatal(err)
					}
					result, err := manager.ForceRefreshAuth(ctx, name)
					if unknown {
						if !codexauth.IsRefreshOutcomeUnknown(err) {
							t.Fatalf("unresolved authorization result = %v", err)
						}
					} else if err != nil || result.FileName != name || result.Provider != "codex" {
						t.Fatalf("FileTokenStore refresh result = %+v, %v", result, err)
					}
				}
				if calls != 1 {
					t.Fatalf("issuer submissions = %d, want exactly 1", calls)
				}
				receipts, err := os.ReadDir(filepath.Join(dir, ".codex-refresh"))
				if err != nil || len(receipts) != 1 {
					t.Fatalf("durable receipt not found under the actual store directory: %v", err)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if unknown {
					if string(raw) != string(seed) {
						t.Fatal("unknown outcome changed the outer credential file")
					}
				} else {
					metadata, err := cliproxyauth.DecodeCredentialMetadata(raw)
					if err != nil ||
						metadata["access_token"] != "rotated" || metadata["refresh_token"] != "synthetic-next" {
						t.Fatalf("known rotation was not persisted: %v", err)
					}
				}
			},
		)
	}
}

type codexSIWCRefreshHook struct {
	cliproxyauth.NoopHook
	updated chan struct{}
}

func (h codexSIWCRefreshHook) OnAuthUpdated(_ context.Context, auth *cliproxyauth.Auth) {
	if codexauth.SIWCFromMetadata(auth.Metadata).AccessToken != "updated-optional" {
		return
	}
	select {
	case h.updated <- struct{}{}:
	default:
	}
}

func TestCodexSIWCOnlyAutoRefreshUsesRealFileTokenStore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "codex-supplemental-fixture.json")
	now := time.Now()
	seed := syntheticSIWCAuth(now.Add(time.Minute)).Metadata
	seed["type"] = "codex"
	seed["expired"] = now.Add(7 * 24 * time.Hour).Format(time.RFC3339Nano)
	seed["last_refresh"] = now.Format(time.RFC3339Nano)
	fixture, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	ctx = util.WithRoundTripper(
		ctx, proxyTestRoundTripper(
			func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if r.URL.String() != "https://auth.openai.com/api/accounts/oauth/token" || r.ParseForm() != nil ||
					r.Form.Get("refresh_token") != "optional-refresh" || r.Form.Get("client_id") != "oaiapp_fixture" {
					return nil, fmt.Errorf("background refresh selected the wrong authorization partition")
				}
				return &http.Response{
					Request: r, StatusCode: http.StatusOK, Header: http.Header{},
					Body: io.NopCloser(
						strings.NewReader(
							`{"access_token":"updated-optional","refresh_token":"next-optional","expires_in":3600}`,
						),
					),
				}, nil
			},
		),
	)
	store := fileauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	hook := codexSIWCRefreshHook{updated: make(chan struct{}, 1)}
	manager := cliproxyauth.NewManager(store, nil, hook)
	manager.RegisterExecutor(NewCodexAutoExecutor(&config.Config{AuthDir: dir, CodexSIWCClientID: "oaiapp_fixture"}))
	if err = manager.Load(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(
		func() {
			cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelCleanup()
			if err := manager.StopAutoRefresh(cleanupCtx); err != nil {
				t.Errorf("stop auto refresh during cleanup: %v", err)
			}
		},
	)
	manager.StartAutoRefresh(ctx, time.Hour)
	select {
	case <-hook.updated:
	case <-ctx.Done():
		t.Fatalf("SIWC-only refresh did not publish a file update; issuer calls=%d", calls.Load())
	}
	if err = manager.StopAutoRefresh(ctx); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := cliproxyauth.DecodeCredentialMetadata(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"access_token", "refresh_token", "id_token", "expired", "last_refresh"} {
		if saved[field] != seed[field] {
			t.Errorf("SIWC refresh changed outer credential field %q", field)
		}
	}
	grant := codexauth.SIWCFromMetadata(saved)
	receipts, err := os.ReadDir(filepath.Join(dir, ".codex-refresh"))
	if grant.AccessToken != "updated-optional" || grant.RefreshToken != "next-optional" || calls.Load() != 1 ||
		len(receipts) != 1 ||
		err != nil {
		t.Fatalf("SIWC-only refresh did not publish the new grant and one durable receipt: %v", err)
	}
}

func TestCodexRefreshReadinessKeepsIndependentPartitionOutcomes(t *testing.T) {
	const awake = "Current System Capabilities are: CPU Graphics Network"
	const asleep = "Current System Capabilities are: CPU Network"
	for _, test := range []struct {
		name                string
		outer, siwc         string
		failure             bool
		wantDeferred        bool
		wantOuter, wantSIWC string
	}{
		{name: "both deferred", outer: asleep, siwc: asleep, wantDeferred: true},
		{name: "optional completed", outer: asleep, siwc: awake, wantOuter: "outer", wantSIWC: "updated"},
		{name: "outer completed", outer: awake, siwc: asleep, wantOuter: "updated", wantSIWC: "optional"},
		{name: "optional result unknown", outer: asleep, siwc: awake, failure: true},
		{name: "outer result unknown", outer: awake, siwc: asleep, failure: true},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				auth := syntheticSIWCAuth(time.Now().Add(time.Minute))
				ctx := codexauth.WithRefreshJournal(t.Context(), codexauth.FileRefreshJournal{Dir: t.TempDir()})
				checks, calls := 0, 0
				ctx = authfile.WithMacOSRefreshReadiness(
					ctx, func(context.Context) ([]byte, error) {
						checks++
						if checks == 1 {
							return []byte(test.outer), nil
						}
						return []byte(test.siwc), nil
					},
				)
				ctx = util.WithRoundTripper(
					ctx, devinTestRoundTripper(
						func(r *http.Request) (*http.Response, error) {
							calls++
							want := "/oauth/token"
							if test.siwc == awake {
								want = "/api/accounts/oauth/token"
							}
							if r.URL.Path != want {
								t.Fatalf("issuer path = %q, want %q", r.URL.Path, want)
							}
							if test.failure {
								return nil, io.ErrUnexpectedEOF
							}
							return &http.Response{
								StatusCode: http.StatusOK, Request: r, Header: make(http.Header),
								Body: io.NopCloser(strings.NewReader(`{"access_token":"updated","expires_in":3600}`)),
							}, nil
						},
					),
				)
				fresh, err := NewCodexAutoExecutor(&config.Config{CodexSIWCClientID: "oaiapp_fixture"}).Refresh(
					ctx, auth,
				)
				if checks != 2 || calls != map[bool]int{true: 0, false: 1}[test.wantDeferred] {
					t.Fatalf("readiness checks = %d, issuer calls = %d", checks, calls)
				}
				if errors.Is(
					err, authfile.ErrRefreshDeferred,
				) != test.wantDeferred || codexauth.IsRefreshOutcomeUnknown(err) != test.failure {
					t.Fatalf("renewal result = %v", err)
				}
				if test.wantDeferred || test.failure {
					if fresh != nil {
						t.Fatal("failed renewal returned a credential update")
					}
					return
				}
				if err != nil || fresh == nil || fresh.Metadata["access_token"] != test.wantOuter ||
					codexauth.SIWCFromMetadata(fresh.Metadata).AccessToken != test.wantSIWC {
					t.Fatalf("successful partition did not preserve its update: %v", err)
				}
				if auth.Metadata["access_token"] != "outer" ||
					codexauth.SIWCFromMetadata(auth.Metadata).AccessToken != "optional" {
					t.Fatal("renewal modified the input snapshot")
				}
			},
		)
	}
}

func TestCodexRefreshClonePreservesMetadataThroughFileTokenStore(t *testing.T) {
	for _, plan := range []string{"free", "team", ""} {
		t.Run(
			"claim="+plan, func(t *testing.T) {
				ctx := codexRefreshTestContext(t, makeTestCodexRefreshJWT(t, plan, "acc-codex-snapshot"), "old-refresh")
				originalMetadata := map[string]any{
					"refresh_token": "old-refresh", "plan_type": "pro",
					"custom_metadata": "preserved", "account_id": "old-account",
				}
				originalAttributes := map[string]string{"plan_type": "pro"}
				originalStorage := &codexauth.TokenStorage{
					PlanType: "pro", AccessToken: "old-access",
					RefreshToken: "old-refresh", Metadata: originalMetadata,
				}
				original := &cliproxyauth.Auth{
					ID: "codex-snapshot", Provider: "codex",
					Attributes: originalAttributes, Metadata: originalMetadata, Storage: originalStorage,
				}
				beforeMetadata := map[string]any{
					"refresh_token": "old-refresh", "plan_type": "pro",
					"custom_metadata": "preserved", "account_id": "old-account",
				}
				refreshed, err := newCodexExecutor(&config.Config{}).Refresh(ctx, original.Clone())
				if err != nil {
					t.Fatal(err)
				}
				wantPlan := plan
				if wantPlan == "" {
					wantPlan = "free"
				}
				beforeSave := refreshed.Storage
				saved := saveCodexRefreshPlan(t, ctx, refreshed, "codex-snapshot.json", wantPlan)
				if refreshed.Storage == beforeSave {
					t.Fatal("FileTokenStore did not prepare an independent token storage snapshot")
				}
				if saved["custom_metadata"] != "preserved" || saved["access_token"] != "new-mock-access-token" ||
					saved["refresh_token"] != "new-mock-refresh-token" || saved["account_id"] != "acc-codex-snapshot" {
					t.Fatal("FileTokenStore lost refreshed fields or original custom metadata")
				}
				if !reflect.DeepEqual(original.Metadata, beforeMetadata) ||
					!reflect.DeepEqual(originalStorage.Metadata, beforeMetadata) || len(originalAttributes) != 1 ||
					originalAttributes["plan_type"] != "pro" || originalStorage.PlanType != "pro" ||
					originalStorage.AccessToken != "old-access" || original.Storage != originalStorage {
					t.Fatal("refresh or file persistence changed the original credential snapshot")
				}
			},
		)
	}
}
