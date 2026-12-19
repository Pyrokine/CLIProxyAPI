package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/api/handlers/management"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type googleUltraQuotaTransport struct{ t *testing.T }

func (rt googleUltraQuotaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != "https://generativelanguage.googleapis.com/v1alpha:getUsagePerUserQuota" ||
		req.Method != "GET" || req.Header.Get("Authorization") != "Bearer synthetic-only" ||
		req.Header.Get("DPoP") != "" || req.Header.Get("X-Goog-User-Project") != "" {
		rt.t.Error("unexpected monthly allowance request")
	}
	return &http.Response{
		StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(
			strings.NewReader(
				`{"resetTime":"2030-12-31T10:00:00Z","extra":"omit"}`,
			),
		),
	}, nil
}

func TestGoogleUltraQuotaProviderRegistrationAndProjection(t *testing.T) {
	ctx := util.WithRoundTripper(t.Context(), googleUltraQuotaTransport{t})
	mgr := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{
		GoogleUltra: config.GoogleUltraConfig{
			ClientID: "test", ClientSecret: "test", ClientVersion: "test/1",
		},
	}
	const name = "google-ultra-fixture.json"
	auth, err := mgr.Register(
		ctx, &coreauth.Auth{
			ID: name, FileName: name, Provider: "google-ultra",
			Metadata: map[string]any{"account_id": "first", "access_token": "synthetic-only"},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if typ, ok := quotaCredentialTypeForFileName(name); !ok || typ != quota.TypeGoogleUltra {
		t.Fatal("filename not recognized")
	}
	if typ, ok := quotaCredentialTypeForProvider(auth.Provider); !ok || typ != quota.TypeGoogleUltra {
		t.Fatal("missing mapping")
	}
	mgr.RegisterExecutor(executor.NewGoogleUltraExecutor(cfg))
	scheduler := quota.NewSchedulerWithResult(
		quota.DefaultConfig(),
		func(ctx context.Context, entry *quota.Entry) (quota.FetchResult, error) {
			ctx = util.WithRoundTripper(ctx, googleUltraQuotaTransport{t})
			return fetchGoogleUltraQuotaResultContext(ctx, cfg, mgr, entry.AuthIndex)
		},
	)
	if registerAuthManagerForQuota(scheduler, mgr) != 1 {
		t.Fatal("unregistered monthly allowance")
	}
	targets, missing := scheduler.ResolveRefreshTargets([]string{name})
	if len(targets) != 1 || len(missing) != 0 || targets[0].AuthIndex != auth.Index {
		t.Fatal("wrong quota binding")
	}
	if result := scheduler.RefreshTarget(ctx, targets[0]); result.Outcome != quota.RefreshOutcomeSucceeded {
		t.Fatalf("refresh failed: %v", result.Error)
	}
	h := management.NewHandlerWithoutConfigFilePath(cfg, mgr)
	h.SetQuotaScheduler(scheduler)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/quota/status", nil)
	h.GetQuotaStatus(c)
	var status quota.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	entry := status.Credentials[quota.BindingEntryKey(quota.TypeGoogleUltra, name, auth.Index)]
	if entry == nil || entry.Type != quota.TypeGoogleUltra || entry.AuthIndex != auth.Index {
		t.Fatal("missing status entry")
	}
	data := gjson.ParseBytes(entry.Data)
	if data.Get("remainingPercentage").Raw != "0" || data.Get("resetTime").Str != "2030-12-31T10:00:00Z" ||
		data.Get("extra").Exists() || strings.Contains(rec.Body.String(), "synthetic-only") {
		t.Fatal("incorrect management projection")
	}
	if _, err = fetchGoogleUltraQuotaResultContext(ctx, cfg, mgr, "unknown"); err == nil {
		t.Fatal("missing binding accepted")
	}
}
