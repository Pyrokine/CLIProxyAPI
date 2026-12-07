package management

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

func TestUsagePerformanceAndRequestedFilter(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	persister := usage.NewPersister(dir, config.UsageRetention{Days: -1})
	persister.Start(ctx)
	if !persister.IsReady() {
		t.Fatal("synthetic SQLite did not start")
	}
	logger := usage.NewLoggerPlugin(persister, nil, func() bool { return true })
	base := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	for _, record := range []coreusage.Record{
		{
			RequestID: "perf-ultrafast", RequestedAt: base, Model: "perf-model", Provider: "codex",
			ServiceTier: "ultrafast", RequestServiceTier: "ultrafast",
			RequestedServiceTier: "default", SentServiceTier: "ultrafast", ResponseServiceTier: "default",
			TotalDurationMs: 2000, TimeToFirstByteMs: 100,
			Detail: coreusage.Detail{OutputTokens: 100, TotalTokens: 100},
		},
		{
			RequestID: "perf-standard", RequestedAt: base.Add(10 * time.Minute), Model: "perf-model",
			Provider: "codex", ServiceTier: "default", RequestServiceTier: "default",
			RequestedServiceTier: "default", SentServiceTier: "default", ResponseServiceTier: "default",
			TotalDurationMs: 2000, TimeToFirstByteMs: 300,
			Detail: coreusage.Detail{OutputTokens: 300, TotalTokens: 300},
		},
	} {
		logger.HandleUsage(ctx, record)
	}
	persister.Stop()
	persister = usage.NewPersister(dir, config.UsageRetention{Days: -1})
	persister.Start(ctx)
	t.Cleanup(persister.Stop)
	if !persister.IsReady() {
		t.Fatal("synthetic SQLite did not reopen")
	}
	router := roundtripRouter(persister)

	type statValues struct {
		Mean  *float64 `json:"mean"`
		Count int64    `json:"count"`
	}
	var performance struct {
		Available bool `json:"available"`
		Period    struct {
			Granularity string `json:"granularity"`
		} `json:"period"`
		Buckets []struct {
			Throughput statValues `json:"throughput"`
			TTFT       statValues `json:"ttft"`
		} `json:"buckets"`
		SpeedFilter string `json:"speed_filter"`
	}
	query := "/usage/performance?from=2026-12-01T01:00:00Z&to=2026-12-01T02:00:00Z&granularity=hourly"
	response := roundtripRequest(router, http.MethodGet, query, nil, roundtripManagementKey)
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &performance) != nil {
		t.Fatalf("performance: HTTP %d %s", response.Code, response.Body.String())
	}
	if !performance.Available || performance.Period.Granularity != "hourly" || len(performance.Buckets) != 2 {
		t.Fatalf("performance payload = %+v", performance)
	}
	if performance.Buckets[0].Throughput.Count != 2 || performance.Buckets[0].Throughput.Mean == nil ||
		*performance.Buckets[0].Throughput.Mean != 100 || performance.Buckets[0].TTFT.Count != 2 {
		t.Fatalf("first bucket = %+v", performance.Buckets[0])
	}
	if performance.Buckets[1].Throughput.Count != 0 || performance.Buckets[1].Throughput.Mean != nil {
		t.Fatalf("empty bucket = %+v", performance.Buckets[1])
	}

	response = roundtripRequest(router, http.MethodGet, query+"&speed=unknown", nil, roundtripManagementKey)
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &performance) != nil ||
		performance.SpeedFilter != "unknown" || performance.Buckets[0].Throughput.Count != 1 {
		t.Fatalf("filtered performance: HTTP %d %s", response.Code, response.Body.String())
	}

	var events struct {
		Total                 int      `json:"total"`
		RequestedSpeedFilter  string   `json:"requested_speed_filter"`
		RequestedSpeedFilters []string `json:"requested_speed_filters"`
	}
	eventsQuery := "/usage/events?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z" +
		"&requested_speed=fast&requested_speed=ultrafast"
	response = roundtripRequest(router, http.MethodGet, eventsQuery, nil, roundtripManagementKey)
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &events) != nil {
		t.Fatalf("requested filter: HTTP %d %s", response.Code, response.Body.String())
	}
	if events.Total != 1 || !slices.Equal(events.RequestedSpeedFilters, []string{"fast", "ultrafast"}) {
		t.Fatalf("requested filter echo = %+v", events)
	}
	response = roundtripRequest(
		router, http.MethodGet,
		"/usage/events?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z&requested_speed=ultrafast",
		nil, roundtripManagementKey,
	)
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &events) != nil ||
		events.Total != 1 || events.RequestedSpeedFilter != "ultrafast" {
		t.Fatalf("single requested filter: HTTP %d %s", response.Code, response.Body.String())
	}
}
