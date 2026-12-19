package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
	"github.com/gin-gonic/gin"
)

func TestUsageSummaryReturnsCacheHitSamplesInEverySeries(t *testing.T) {
	p := usage.NewPersister(t.TempDir(), config.UsageRetention{Days: -1})
	p.Start(t.Context())
	defer p.Stop()
	if !p.IsReady() {
		t.Fatal("temporary persister did not start")
	}
	if _, err := p.Import(
		[]byte(`[
		{"timestamp":"2026-11-01T10:05:00Z","model":"m","provider":"p","source":"c","api_key":"k","auth_index":"a",
		 "cache_read_reported":true,"tokens":{"input_tokens":100,"cache_read_tokens":80,"total_tokens":100}},
		{"timestamp":"2026-11-01T11:10:00Z","model":"m","provider":"p","source":"c","api_key":"k","auth_index":"a",
		 "cache_read_reported":true,"failed":true,` +
			`"tokens":{"input_tokens":900,"cache_write_tokens":50,"total_tokens":900}},
		{"timestamp":"2026-11-01T12:15:00Z","model":"m","provider":"p","source":"c","api_key":"k","auth_index":"a",
		 "tokens":{"input_tokens":400,"total_tokens":400}}
	]`),
	); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(&config.Config{}, "", nil, withEnvSecret(""), withUsagePersister(p))
	query := url.Values{
		"from": {"2026-11-01T10:00:00Z"}, "to": {"2026-11-01T12:30:00Z"}, "auth_index_groups": {"true"},
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/usage/summary?"+query.Encode(), nil)
	h.GetUsageSummary(c)
	var summary summaryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	want := usage.CacheHitStats{InputTokens: 1000, CacheReadTokens: 80}
	if rec.Code != http.StatusOK || summary.Totals.Tokens.CacheHit == nil || *summary.Totals.Tokens.CacheHit != want ||
		summary.Totals.Tokens.Input != 1400 || summary.Totals.Success != 2 || summary.Totals.Failure != 1 {
		t.Fatalf("status=%d totals=%+v body=%s", rec.Code, summary.Totals, rec.Body.String())
	}
	check := func(dimension string, points []summaryTimePoint) {
		t.Helper()
		if len(points) != 3 || points[0].Tokens.CacheHit == nil || *points[0].Tokens.CacheHit != (usage.CacheHitStats{
			InputTokens: 100, CacheReadTokens: 80,
		}) ||
			points[1].Tokens.CacheHit == nil || *points[1].Tokens.CacheHit != (usage.CacheHitStats{InputTokens: 900}) ||
			points[1].Failure != 1 || points[2].Tokens.CacheHit != nil {
			t.Fatalf("%s points=%+v body=%s", dimension, points, rec.Body.String())
		}
	}
	check("total", summary.TimeSeries)
	for dimension, groups := range map[string]map[string][]summaryTimePoint{
		"model": summary.TimeSeriesByModel, "credential": summary.TimeSeriesByCredential,
		"api_key": summary.TimeSeriesByAPIKey, "auth_index": summary.TimeSeriesByAuthIndex,
	} {
		if len(groups) != 1 {
			t.Fatalf("%s groups=%+v", dimension, groups)
		}
		for _, points := range groups {
			check(dimension, points)
		}
	}
}

func TestUsageSummaryAndEventsShareExactHTTPRange(t *testing.T) {
	dir := t.TempDir()
	p := usage.NewPersister(dir, config.UsageRetention{Days: -1})
	p.Start(context.Background())
	defer p.Stop()
	if !p.IsReady() {
		t.Fatal("temporary persister did not start")
	}
	if _, err := p.Import(
		[]byte((`[{"timestamp":"2026-11-01T10:05:00Z","model":"m","auth_index":"auth-a"` +
			`,"tokens":{"total_tokens":1}},{"timestamp":"2026-11-01T10:15:00Z","mod` +
			`el":"m","auth_index":"auth-a","tokens":{"total_tokens":5}},{"timestamp` +
			`":"2026-11-01T10:25:00Z","model":"m","auth_index":"auth-a","tokens":{"` +
			`total_tokens":9}},{"timestamp":"2026-11-01T10:55:00Z","model":"m","aut` +
			`h_index":"auth-a","tokens":{"total_tokens":20}}]`)),
	); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(&config.Config{}, "", nil, withEnvSecret(""), withUsagePersister(p))
	values := url.Values{
		"from": {"2026-11-01T10:15:00Z"}, "to": {"2026-11-01T10:25:00Z"}, "auth_index_groups": {"true"},
		"auth_index_granularity": {"10m"},
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/usage/summary?"+values.Encode(), nil)
	h.GetUsageSummary(c)
	var summary struct {
		Totals struct {
			Requests int64 `json:"requests"`
			Tokens   struct {
				Total int64 `json:"total"`
			} `json:"tokens"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || summary.Totals.Requests != 2 || summary.Totals.Tokens.Total != 14 {
		t.Fatalf("status=%d summary=%s", rec.Code, rec.Body.String())
	}
	eventRec := httptest.NewRecorder()
	eventCtx, _ := gin.CreateTestContext(eventRec)
	eventCtx.Request = httptest.NewRequest(http.MethodGet, "/usage/events?"+values.Encode(), nil)
	h.GetUsageEvents(eventCtx)
	var events struct {
		Total int64 `json:"total"`
	}
	if err := json.Unmarshal(eventRec.Body.Bytes(), &events); err != nil {
		t.Fatal(err)
	}
	if eventRec.Code != http.StatusOK || events.Total != 2 {
		t.Fatalf("status=%d events=%s", eventRec.Code, eventRec.Body.String())
	}
}
