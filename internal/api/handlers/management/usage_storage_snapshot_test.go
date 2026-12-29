package management

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
	"github.com/gin-gonic/gin"
)

func TestUsageStorageTrimRequiresCurrentPreview(t *testing.T) {
	gin.SetMode(gin.TestMode)
	p := usage.NewPersister(t.TempDir(), config.UsageRetention{Days: -1})
	p.Start(t.Context())
	t.Cleanup(p.Stop)
	h := &Handler{cfg: &config.Config{}, usagePersister: p}
	old := time.Now().UTC().Add(-42 * 24 * time.Hour)
	insert := func(model string, stamp time.Time) {
		t.Helper()
		payload, err := json.Marshal([]usage.FlatDetail{{Timestamp: stamp, Model: model}})
		if err != nil {
			t.Fatal(err)
		}
		if result, err := p.ImportContext(t.Context(), payload); err != nil || result.Added != 1 {
			t.Fatalf("seed: %+v %v", result, err)
		}
	}
	insert("expired", old)
	insert("newer", old.Add(28*24*time.Hour))
	preview := func(want int64) string {
		t.Helper()
		res := runConfigListRequest(h.TrimPreviewUsageStatistics, http.MethodGet, "/usage-retention/trim-preview", "")
		var plan usage.TrimPreviewResult
		if err := json.Unmarshal(res.Body.Bytes(), &plan); err != nil || res.Code != 200 ||
			plan.PreviewID == "" || plan.EventCount != want || plan.Cutoff == "" {
			t.Fatalf("preview %d %s err=%v", res.Code, res.Body, err)
		}
		return fmt.Sprintf(`{"preview_id":%q}`, plan.PreviewID)
	}
	trim := func(body string, want int) {
		t.Helper()
		res := runConfigListRequest(h.TrimUsageStatistics, http.MethodPost, "/usage-retention/trim", body)
		if res.Code != want || want == 200 && !strings.Contains(res.Body.String(), `"deleted":2`) {
			t.Fatalf("trim: %d %s", res.Code, res.Body)
		}
	}
	h.SetConfig(&config.Config{UsageRetention: config.UsageRetention{Days: 30}})
	stale := preview(1)
	h.SetConfig(&config.Config{UsageRetention: config.UsageRetention{Days: 7}})
	trim(stale, 409)
	trim(`{}`, 409)
	trim(`{"preview_id":"unknown"}`, 409)
	trim(`{"cutoff":"2099-01-01"}`, 400)
	trim(stale+`{}`, 400)
	current := preview(2)
	insert("late", old.Add(-time.Hour))
	trim(current, 200)
	trim(current, 409)
	if count, _, err := p.QueryRequestCountsContext(t.Context()); err != nil || count != 1 {
		t.Fatalf("remaining count=%d err=%v", count, err)
	}
}

func TestUsageStorageExportBindsFiltersAndRepricing(t *testing.T) {
	p := usage.NewPersister(t.TempDir(), config.UsageRetention{Days: -1})
	p.Start(t.Context())
	t.Cleanup(p.Stop)
	router := roundtripRouter(p)
	insert := func(ids ...string) {
		t.Helper()
		items := make([]usage.FlatDetail, len(ids))
		for i, id := range ids {
			items[i] = usage.FlatDetail{
				Model: "fixture", RequestID: id, Timestamp: time.Date(2026, 1, 3, 4, 5, 6, 0, time.UTC),
			}
		}
		data, err := json.Marshal(items)
		if err != nil {
			t.Fatal(err)
		}
		if result, err := p.ImportContext(t.Context(), data); err != nil || result.Added != int64(len(ids)) {
			t.Fatalf("seed: %+v %v", result, err)
		}
	}
	insert("first", "second", "third")
	const path = "/usage/events?export=true&from=2026-01-01T00:00:00Z&to=2026-02-01T00:00:00Z&page_size=2"
	type exportedPage struct {
		eventsPagination
		Events []struct {
			RequestID  string `json:"request_id"`
			ImportData string `json:"import_data"`
		} `json:"events"`
	}
	page := func(suffix string, status int) exportedPage {
		t.Helper()
		response := roundtripRequest(router, http.MethodGet, path+suffix, nil, roundtripManagementKey)
		var data exportedPage
		if response.Code != status || json.Unmarshal(response.Body.Bytes(), &data) != nil {
			t.Fatalf("export status=%d want=%d body=%s", response.Code, status, response.Body)
		}
		for _, event := range data.Events {
			if event.ImportData == "" {
				t.Fatalf("missing sealed import data for %q", event.RequestID)
			}
		}
		if status == http.StatusConflict && !strings.Contains(response.Body.String(), "usage_export_snapshot_changed") {
			t.Fatalf("missing export conflict: %s", response.Body)
		}
		return data
	}
	first := page("", 200)
	if first.ExportSnapshot == "" || first.Total != 3 || len(first.Events) != 2 ||
		first.Events[0].RequestID != "third" {
		t.Fatalf("first page total=%d rows=%d", first.Total, len(first.Events))
	}
	next := "&page=2&export_snapshot=" + first.ExportSnapshot
	insert("late")
	second := page(next, 200)
	if second.ExportSnapshot != first.ExportSnapshot || second.Total != 3 || len(second.Events) != 1 ||
		second.Events[0].RequestID != "first" {
		t.Fatalf("second page total=%d rows=%d", second.Total, len(second.Events))
	}
	page(next+"&order=asc", 409)
	page(next+"&model=fixture", 409)
	page("&export_snapshot=unknown", 409)
	p.SetPriceFunc(func(string) (float64, float64, float64, bool) { return 1, 1, 1, true })
	if _, err := p.RecalculateCostsContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	page(next, 409)
	if fresh := page("", 200); fresh.Total != 4 || fresh.ExportSnapshot == first.ExportSnapshot {
		t.Fatalf("new export total=%d", fresh.Total)
	}
}

func TestUsageStorageStatusReflectsActualRuntime(t *testing.T) {
	cfg := &config.Config{UsageStatisticsEnabled: true}
	status := func(h *Handler, want string, persistent bool) {
		t.Helper()
		r := runConfigListRequest(h.GetUsageDBSize, http.MethodGet, "/usage/db-size", "")
		var response struct {
			Storage usageStorageStatus `json:"storage"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &response); err != nil || r.Code != 200 ||
			response.Storage.State != want || response.Storage.Persistent != persistent {
			t.Fatalf("status %d %s, want %s, persistent=%v", r.Code, r.Body, want, persistent)
		}
	}
	h := NewHandler(&config.Config{}, "", nil, withEnvSecret(""))
	status(h, "disabled", false)
	h.SetConfig(cfg)
	status(h, "memory", false)
	status(NewHandler(cfg, "", nil, withEnvSecret("")), "error", false)
	p := usage.NewPersister(t.TempDir(), config.UsageRetention{Days: -1})
	p.Start(t.Context())
	t.Cleanup(p.Stop)
	h.SetUsagePersister(p)
	status(h, "persistent", true)
	h.SetConfig(&config.Config{})
	status(h, "disabled", true)
}
