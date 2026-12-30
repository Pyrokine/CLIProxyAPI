package management

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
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

	selection := "&group_by=model&model=perf-model&speed=standard&speed=UNKNOWN&speed=unknown" +
		"&requested_speed=fast&requested_speed=ULTRAFAST&requested_speed=fast"
	summaryPath := strings.Replace(query, "/usage/performance?", "/usage/summary?", 1)
	response = roundtripRequest(
		router, http.MethodGet, summaryPath+selection+"&status=success", nil, roundtripManagementKey,
	)
	var summary summaryResponse
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &summary) != nil ||
		summary.Totals.Requests != 1 || summary.Totals.Tokens.Output != 100 || summary.StatusFilter != "success" ||
		!slices.Equal(summary.RequestedSpeedFilters, []string{"fast", "ultrafast"}) {
		t.Fatalf("summary did not distinguish the requested tier from the response: %s", response.Body.String())
	}
	assertUsageSpeedFilter(t, response.Body.Bytes(), "standard", "unknown")
	for _, status := range []string{"", "failure", "success", "failure"} {
		response = roundtripRequest(
			router, http.MethodGet, query+selection+"&status="+status, nil, roundtripManagementKey,
		)
		var result performanceResponse
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil ||
			!result.Available || result.StatusFilter != status || result.RequestedSpeedFilter != "" ||
			!slices.Equal(result.RequestedSpeedFilters, []string{"fast", "ultrafast"}) {
			t.Fatalf("performance filter %q: HTTP %d %s", status, response.Code, response.Body.String())
		}
		assertUsageSpeedFilter(t, response.Body.Bytes(), "standard", "unknown")
		if status == "failure" {
			if result.Buckets == nil || len(result.Buckets) != 0 || result.Groups == nil || len(result.Groups) != 0 ||
				result.Summary.Throughput.Count != 0 || result.Summary.TTFT.Mean != nil ||
				result.Summary.Duration.Count != 0 {
				t.Fatalf("failure filter returned performance samples: %s", response.Body.String())
			}
		} else if result.Summary.Throughput.Count != 1 || *result.Summary.Throughput.Mean != 50 ||
			len(result.Groups["perf-model"]) != 1 || result.Groups["perf-model"][0].Duration.Count != 1 {
			t.Fatalf("requested speed did not filter performance: %s", response.Body.String())
		}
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

func TestUsageOverviewFilterValidationWithoutPersistence(t *testing.T) {
	h := &Handler{cfg: &config.Config{}, usageStats: usage.NewRequestStatistics()}
	for _, endpoint := range []string{"summary", "performance"} {
		handle := h.GetUsageSummary
		if endpoint == "performance" {
			handle = h.GetUsagePerformance
		}
		path := "/usage/" + endpoint + "?model=missing&"
		for _, invalid := range []string{
			"status=pending", "status=success&status=failure", "speed=fast,flex", "speed=fast&speed=",
			"requested_speed=priority", "requested_speed=unknown&requested_speed=",
		} {
			rec := runConfigListRequest(handle, http.MethodGet, path+invalid, "")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s accepted %q: HTTP %d", endpoint, invalid, rec.Code)
			}
		}
		rec := runConfigListRequest(
			handle, http.MethodGet, path+"speed=FAST&requested_speed=flex&requested_speed=FLEX&status=failure", "",
		)
		var filters usageOverviewFilterResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &filters) != nil ||
			filters.SpeedFilter != "fast" || filters.RequestedSpeedFilter != "flex" ||
			filters.RequestedSpeedFilters != nil ||
			filters.StatusFilter != "failure" {
			t.Fatalf("%s did not acknowledge empty result filters: %s", endpoint, rec.Body.String())
		}
		rec = runConfigListRequest(handle, http.MethodGet, path+"speed=&requested_speed=&status=", "")
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "_filter") {
			t.Fatalf("%s returned inactive filters: %s", endpoint, rec.Body.String())
		}
	}
}

func TestUsagePerformanceGroups(t *testing.T) {
	const rawClient = "synthetic-client-key"
	const rawCredential = "synthetic-performance-provider-secret"
	keySource := usage.TagAPIKeyCredentialSource(rawCredential, false)
	display, _, _ := usage.DecodeCredentialSource(keySource)
	identitySource := usage.TagIdentityCredentialSource(display)
	keyFilter := usage.EncodeCredentialFilter(display, coreusage.CredentialSourceKindAPIKey)
	identityFilter := usage.EncodeCredentialFilter(display, coreusage.CredentialSourceKindIdentity)
	keyIdentity := coreusage.HashAPIKeyIdentity(rawClient)
	literalNone := coreusage.HashAPIKeyIdentity("(none)")

	ctx := t.Context()
	dir := t.TempDir()
	retention := config.UsageRetention{Days: -1}
	persister := usage.NewPersister(dir, retention)
	persister.Start(ctx)
	t.Cleanup(func() { persister.Stop() })
	base := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	for index, row := range []struct {
		min                             int
		model, provider, source, apiKey string
		output, duration, firstByte     int64
		failed                          bool
	}{
		{0, "perf-a", "codex", rawCredential, rawClient, 100, 1000, 100, false},
		{10, "perf-a", "codex", keySource, "", 120, 2000, 300, false},
		{15, "perf-a", "codex", keySource, "(none)", 0, 3000, 0, false},
		{20, "perf-b", "codex", identitySource, "synthetic-other-client-key", 840, 2000, 0, false},
		{25, "perf-b", "codex", identitySource, "", 100, 0, 50, false},
		{30, "perf-empty", "codex", keySource, "", 100, 0, 0, false},
		{35, "perf-b", "codex", identitySource, "(none)", 9999, 1000, 9999, true},
		{130, "perf-a", "claude", keySource, rawClient, 500, 1000, 150, false},
		{40, "perf-comma,literal", "codex", keySource, "", 300, 1000, 100, false},
	} {
		detail := usage.FlatDetail{
			Timestamp: base.Add(time.Duration(row.min) * time.Minute), RequestID: fmt.Sprintf("perf-group-%d", index),
			Model: row.model, Provider: row.provider, Source: row.source, APIKey: row.apiKey,
			TotalDurationMs: row.duration, TimeToFirstByteMs: row.firstByte, Failed: row.failed, Completed: true,
		}
		detail.Tokens.OutputTokens, detail.Tokens.TotalTokens = row.output, row.output
		if !persister.Record(detail) {
			t.Fatal("synthetic performance event was not recorded")
		}
	}
	persister.Stop()
	persister = usage.NewPersister(dir, retention)
	persister.Start(ctx)
	if !persister.IsReady() {
		t.Fatal("synthetic SQLite did not reopen")
	}
	router := roundtripRouter(persister)
	query := "/usage/performance?from=2026-12-01T01:05:00Z&to=2026-12-01T03:05:00Z&granularity=hourly"
	request := func(values url.Values) (performanceResponse, []byte) {
		t.Helper()
		rec := roundtripRequest(router, http.MethodGet, query+"&"+values.Encode(), nil, roundtripManagementKey)
		var result performanceResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &result); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("performance response: HTTP %d, error %v, body %s", rec.Code, err, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), rawClient) || strings.Contains(rec.Body.String(), rawCredential) {
			t.Fatal("performance response exposed a raw credential")
		}
		return result, rec.Body.Bytes()
	}
	assertStats := func(values usage.PerformanceStatValues, count int64, mean, p50, p95, p99 float64) {
		t.Helper()
		if values.Count != count {
			t.Fatalf("sample count = %d, want %d", values.Count, count)
		}
		for i, value := range []*float64{values.Mean, values.P50, values.P95, values.P99} {
			want := [4]float64{mean, p50, p95, p99}[i]
			if (count == 0 && value != nil) || (count > 0 && (value == nil || math.Abs(*value-want) > 1e-9)) {
				t.Fatalf("statistic %d = %v, want %g with %d samples", i, value, want, count)
			}
		}
	}

	t.Run(
		"model samples, sparse buckets and aggregate compatibility", func(t *testing.T) {
			selections := url.Values{"model": {"perf-a,perf-b,perf-empty,perf-missing"}}
			baseline, body := request(selections)
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(
				body, &fields,
			); err != nil || fields["group_by"] != nil || fields["groups"] != nil {
				t.Fatalf("legacy response includes group fields: %s", body)
			}
			selections.Set("group_by", "model")
			grouped, _ := request(selections)
			if grouped.GroupBy != "model" || !reflect.DeepEqual(grouped.Buckets, baseline.Buckets) ||
				!reflect.DeepEqual(grouped.Summary, baseline.Summary) || grouped.Period != baseline.Period {
				t.Fatalf("grouping changed the original payload: %+v", grouped)
			}
			a, b := grouped.Groups["perf-a"], grouped.Groups["perf-b"]
			if len(grouped.Groups) != 2 || len(a) != 2 || len(b) != 1 || baseline.Summary.Throughput.Count != 2 {
				t.Fatalf("sparse groups or exact summary = %+v", grouped)
			}
			if a[0].Start != baseline.Buckets[0].Start || a[1].Start != baseline.Buckets[2].Start ||
				b[0].End != baseline.Buckets[0].End {
				t.Fatalf("group buckets are not aligned: %+v", grouped.Groups)
			}
			assertStats(a[0].Throughput, 2, 80, 80, 98, 99.6)
			assertStats(a[0].TTFT, 2, 200, 200, 290, 298)
			assertStats(a[0].Duration, 3, 2000, 2000, 2900, 2980)
			assertStats(b[0].Throughput, 1, 420, 420, 420, 420)
			assertStats(b[0].TTFT, 1, 50, 50, 50, 50)
			assertStats(b[0].Duration, 1, 2000, 2000, 2000, 2000)
			assertStats(a[1].Throughput, 1, 500, 500, 500, 500)

			literal, _ := request(url.Values{"group_by": {"model"}, "model": {"perf-comma,literal"}})
			if buckets := literal.Groups["perf-comma,literal"]; len(buckets) != 1 || buckets[0].Throughput.Count != 1 {
				t.Fatalf("literal model name groups = %+v", literal.Groups)
			}
			missing, body := request(url.Values{"group_by": {"model"}, "model": {"perf-missing"}})
			if missing.GroupBy != "model" || missing.Groups == nil || len(missing.Groups) != 0 ||
				missing.Summary.Duration.Count != 0 {
				t.Fatalf("unmatched group response = %s", body)
			}
		},
	)

	t.Run(
		"credential filter keys use provider scope and source kind", func(t *testing.T) {
			codexKey, codexIdentity := "codex:"+keyFilter, "codex:"+identityFilter
			grouped, _ := request(
				url.Values{
					"group_by": {"credential"}, "credential": {codexKey + "," + codexIdentity + "," + keyFilter},
					"model": {"perf-a,perf-b"},
				},
			)
			key, identity := grouped.Groups[codexKey], grouped.Groups[codexIdentity]
			wildcard := grouped.Groups[keyFilter]
			if grouped.GroupBy != "credential" || len(key) != 1 || len(identity) != 1 || len(wildcard) != 2 {
				t.Fatalf("credential groups = %+v", grouped.Groups)
			}
			assertStats(key[0].Throughput, 2, 80, 80, 98, 99.6)
			assertStats(identity[0].Throughput, 1, 420, 420, 420, 420)
			assertStats(wildcard[1].Throughput, 1, 500, 500, 500, 500)

			privateKey := usage.EncodeCredentialFilter(rawCredential, coreusage.CredentialSourceKindAPIKey)
			legacy, body := request(
				url.Values{
					"group_by": {"credential"}, "credential": {privateKey}, "model": {"perf-a"},
				},
			)
			if legacy.Summary.Duration.Count != 2 || len(legacy.Groups) != 0 || strings.Contains(
				string(body), privateKey,
			) {
				t.Fatalf("private filter changed aggregate behavior or was echoed: %s", body)
			}
		},
	)

	t.Run(
		"canonical API key filters distinguish missing key and literal none", func(t *testing.T) {
			grouped, _ := request(
				url.Values{
					"group_by": {"api_key"}, "api_key_identity": {"canonical"},
					"api_key": {keyIdentity, "(none)", literalNone},
					"model":   {"perf-a,perf-b"},
				},
			)
			client, none, literal := grouped.Groups[keyIdentity], grouped.Groups["(none)"], grouped.Groups[literalNone]
			if grouped.GroupBy != "api_key" || len(grouped.Groups) != 3 ||
				len(client) != 2 || len(none) != 1 || len(literal) != 1 {
				t.Fatalf("API key groups = %+v", grouped.Groups)
			}
			assertStats(client[0].Throughput, 1, 100, 100, 100, 100)
			assertStats(none[0].Throughput, 1, 60, 60, 60, 60)
			assertStats(literal[0].Throughput, 0, 0, 0, 0, 0)
			assertStats(literal[0].Duration, 1, 3000, 3000, 3000, 3000)
			expanded, _ := request(url.Values{"group_by": {"api_key"}, "api_key": {rawClient}})
			if len(expanded.Groups) != 1 || len(expanded.Groups[keyIdentity]) != 2 {
				t.Fatalf("presenter did not resolve API key groups: %+v", expanded.Groups)
			}

			combined, _ := request(
				url.Values{
					"group_by": {"model"}, "model": {"perf-a,perf-b"}, "credential": {"codex:" + identityFilter},
					"api_key_identity": {"canonical"}, "api_key": {"(none)"},
				},
			)
			if buckets := combined.Groups["perf-b"]; len(combined.Groups) != 1 || len(buckets) != 1 ||
				buckets[0].Duration.Count != 0 || buckets[0].TTFT.Count != 1 || combined.Summary.TTFT.Count != 1 {
				t.Fatalf("combined model, credential and API key filter = %+v", combined)
			}
		},
	)

	for _, path := range []string{
		query + "&group_by=source",
		query + "&group_by=api_key&api_key_identity=unknown",
		"/usage/performance?from=2026-01-01T00:00:00Z&to=2026-12-01T00:00:00Z&granularity=hourly&group_by=model",
	} {
		rec := roundtripRequest(router, http.MethodGet, path, nil, roundtripManagementKey)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid performance request: HTTP %d %s", rec.Code, rec.Body.String())
		}
	}
}
