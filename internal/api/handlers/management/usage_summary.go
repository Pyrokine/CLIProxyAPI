package management

import (
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

// summaryTokens holds a token breakdown.
type summaryTokens struct {
	Input      int64                `json:"input"`
	Output     int64                `json:"output"`
	Cached     int64                `json:"cached"`
	CacheRead  int64                `json:"cache_read"`
	CacheWrite int64                `json:"cache_write"`
	CacheHit   *usage.CacheHitStats `json:"cache_hit,omitempty"`
	Reasoning  int64                `json:"reasoning"`
	Total      int64                `json:"total"`
}

type usageOverviewFilterResponse struct {
	usageSpeedFilterResponse
	usageRequestedSpeedFilterResponse
	StatusFilter string `json:"status_filter,omitempty"`
}

func usageOverviewFilters(c *gin.Context, presenter usageAPIKeyPresenter) (usage.EventFilters, bool) {
	filters, ok := usageEventFilters(c, presenter)
	if !ok {
		return usage.EventFilters{}, false
	}
	status := strings.ToLower(strings.TrimSpace(c.Query("status")))
	if len(c.QueryArray("status")) > 1 || (status != "" && status != "success" && status != "failure") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status parameter"})
		return usage.EventFilters{}, false
	}
	filters.Status = status
	return filters, true
}

func appliedUsageOverviewFilters(filters usage.EventFilters) usageOverviewFilterResponse {
	return usageOverviewFilterResponse{
		usageSpeedFilterResponse:          appliedUsageSpeeds(filters.Speeds),
		usageRequestedSpeedFilterResponse: appliedUsageRequestedSpeeds(filters.RequestedSpeeds),
		StatusFilter:                      filters.Status,
	}
}

// summaryTotals holds the global aggregation.
type summaryTotals struct {
	Requests           int64              `json:"requests"`
	Success            int64              `json:"success"`
	Failure            int64              `json:"failure"`
	Tokens             summaryTokens      `json:"tokens"`
	Cost               float64            `json:"cost"`
	CostCoverage       usage.CostCoverage `json:"cost_coverage"`
	AverageLatencyMs   *float64           `json:"average_latency_ms,omitempty"`
	TotalLatencyMs     *int64             `json:"total_latency_ms,omitempty"`
	LatencySampleCount int64              `json:"latency_sample_count,omitempty"`
}

// summaryCredentialStats holds per-credential aggregation.
// Provider/Source are surfaced so the frontend can render dropdowns and
// stat cards without parsing the map key. FilterKey is a stable, type-aware
// query value; map keys add a readable source-kind suffix for chart labels.
type summaryCredentialStats struct {
	Success    int64  `json:"success"`
	Failure    int64  `json:"failure"`
	Provider   string `json:"provider,omitempty"`
	Source     string `json:"source,omitempty"`
	SourceKind string `json:"source_kind,omitempty"`
	FilterKey  string `json:"filter_key,omitempty"`
}

type summaryProviderStats struct {
	Provider  string  `json:"provider"`
	Requests  int64   `json:"requests"`
	Success   int64   `json:"success"`
	Failure   int64   `json:"failure"`
	ErrorRate float64 `json:"error_rate"`
}

// summaryTimePoint represents a single time bucket.
type summaryTimePoint struct {
	Time     string        `json:"time"`
	Requests int64         `json:"requests"`
	Success  int64         `json:"success"`
	Failure  int64         `json:"failure"`
	Tokens   summaryTokens `json:"tokens"`
	Cost     float64       `json:"cost"`
	HasCost  bool          `json:"has_cost"`
}

// summaryStats holds grouped usage totals and optional API key labels.
type summaryStats struct {
	Alias              string              `json:"alias,omitempty"`
	DisplayName        string              `json:"display_name,omitempty"`
	Requests           int64               `json:"requests"`
	Success            int64               `json:"success"`
	Failure            int64               `json:"failure"`
	Tokens             summaryTokens       `json:"tokens"`
	Cost               float64             `json:"cost"`
	CostCoverage       *usage.CostCoverage `json:"cost_coverage,omitempty"`
	AverageLatencyMs   *float64            `json:"average_latency_ms,omitempty"`
	TotalLatencyMs     *int64              `json:"total_latency_ms,omitempty"`
	LatencySampleCount int64               `json:"latency_sample_count,omitempty"`
}

type summaryCredentialAccumulator struct {
	Success    int64
	Failure    int64
	Provider   string
	Source     string
	SourceKind string
	FilterKey  string
}

type summaryAPIKeyAccumulator struct {
	Requests       int64
	Success        int64
	Failure        int64
	Tokens         summaryTokens
	Cost           float64
	CostCoverage   usage.CostCoverage
	TotalLatencyMs int64
	LatencySamples int64
}

type summaryTimePointAccumulator struct {
	Requests int64
	Success  int64
	Failure  int64
	Tokens   summaryTokens
	CacheHit usage.CacheHitStats
	Cost     float64
}

// summaryResponse is the full response for GET /usage/summary.
type summaryResponse struct {
	usageOverviewFilterResponse
	Period                 summaryPeriod                      `json:"period"`
	Totals                 summaryTotals                      `json:"totals"`
	ByModel                map[string]*summaryStats           `json:"by_model"`
	ByCredential           map[string]*summaryCredentialStats `json:"by_credential"`
	ByProvider             map[string]*summaryProviderStats   `json:"by_provider"`
	ByAPIKey               map[string]*summaryStats           `json:"by_api_key"`
	ByAuthIndex            map[string]*summaryStats           `json:"by_auth_index,omitempty"`
	TimeSeries             []summaryTimePoint                 `json:"time_series"`
	TimeSeriesByModel      map[string][]summaryTimePoint      `json:"time_series_by_model"`
	TimeSeriesByCredential map[string][]summaryTimePoint      `json:"time_series_by_credential"`
	TimeSeriesByAPIKey     map[string][]summaryTimePoint      `json:"time_series_by_api_key"`
	TimeSeriesByAuthIndex  map[string][]summaryTimePoint      `json:"time_series_by_auth_index,omitempty"`
}

type summaryPeriod struct {
	From        string `json:"from"`
	To          string `json:"to"`
	Granularity string `json:"granularity,omitempty"`
}

// GetUsageSummary returns aggregated usage data for dashboard rendering.
//
//	GET /v0/management/usage/summary?from=...&to=...&granularity=hourly|daily
func (h *Handler) GetUsageSummary(c *gin.Context) {
	start := time.Now()
	now := time.Now().UTC()

	from, errFrom := parseTimeParam(c.Query("from"), now.AddDate(0, 0, -30))
	to, errTo := parseTimeParam(c.Query("to"), now)
	if errFrom != nil || errTo != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from/to parameter"})
		return
	}
	if from.After(to) {
		from, to = to, from
	}

	granularity := strings.ToLower(strings.TrimSpace(c.DefaultQuery("granularity", "hourly")))
	if granularity != "hourly" && granularity != "daily" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid granularity parameter"})
		return
	}
	apiKeyPresenter := newUsageAPIKeyPresenter(h.configSnapshot())
	filters, ok := usageOverviewFilters(c, apiKeyPresenter)
	if !ok {
		return
	}

	authIndexGranularity := strings.ToLower(strings.TrimSpace(c.Query("auth_index_granularity")))
	if authIndexGranularity != "" && authIndexGranularity != "10m" &&
		authIndexGranularity != "hourly" && authIndexGranularity != "daily" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid auth_index_granularity parameter"})
		return
	}

	includeGroups := c.DefaultQuery("groups", "all") != "none"
	includeAuthIndex := strings.EqualFold(strings.TrimSpace(c.Query("auth_index_groups")), "true")

	query := h.usageStats.QuerySummary
	if h.usagePersister != nil {
		query = h.usagePersister.QuerySummary
	}
	qr, err := query(
		c.Request.Context(), from, to, filters, granularity, authIndexGranularity, includeGroups, includeAuthIndex,
	)
	if c.Request.Context().Err() != nil {
		return
	}
	if err != nil {
		switch {
		case errors.Is(err, usage.ErrSummaryPrecisionUnavailable):
			c.JSON(
				http.StatusConflict, gin.H{
					"error":   "summary_precision_unavailable",
					"message": "historical aggregates do not contain the requested time or credential precision",
				},
			)
			return
		case errors.Is(err, usage.ErrSummaryQueryTooLarge):
			c.JSON(
				http.StatusBadRequest,
				gin.H{"error": "summary range or dimension count exceeds the supported resource limit"},
			)
			return
		case errors.Is(err, usage.ErrTimestampOutOfRange):
			c.JSON(http.StatusBadRequest, gin.H{"error": "from/to parameter is outside the supported time range"})
			return
		}
		log.Errorf("usage: GetUsageSummary query failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to query summary"})
		return
	}

	resp := buildSummaryResponse(
		from,
		to,
		qr,
		newUsageCredentialMasker(h.configSnapshot()),
		apiKeyPresenter,
		filters.CanonicalAPIKeys,
	)
	resp.usageOverviewFilterResponse = appliedUsageOverviewFilters(filters)

	log.Debugf(
		"usage: GetUsageSummary took %v (from=%s, to=%s)",
		time.Since(start), from.Format(time.RFC3339), to.Format(time.RFC3339),
	)
	c.JSON(http.StatusOK, resp)
}

func buildSummaryResponse(
	from,
	to time.Time,
	qr usage.QueryResult,
	credentialMasker usageCredentialMasker,
	apiKeyPresenter usageAPIKeyPresenter,
	canonicalAPIKeys bool,
) summaryResponse {
	apiKeyMapKey := func(key string) string {
		if !canonicalAPIKeys {
			return apiKeyPresenter.present(key).display
		}
		if key == "(none)" || strings.TrimSpace(key) == "" {
			return "(none)"
		}
		return coreusage.EnsureAPIKeyIdentity(key)
	}
	totalAverageLatency, totalLatency, totalLatencySamples := latencyResponseFields(
		qr.Totals.Latency.TotalMs,
		qr.Totals.Latency.SampleCount,
	)
	resp := summaryResponse{
		Period: summaryPeriod{
			From:        from.Format(time.RFC3339),
			To:          to.Format(time.RFC3339),
			Granularity: qr.Granularity,
		},
		Totals: summaryTotals{
			Requests: qr.Totals.Requests,
			Success:  qr.Totals.Success,
			Failure:  qr.Totals.Failure,
			Tokens: summaryTokens{
				Input:      qr.Totals.Tokens.InputTokens,
				Output:     qr.Totals.Tokens.OutputTokens,
				Cached:     qr.Totals.Tokens.CachedTokens,
				CacheRead:  qr.Totals.Tokens.CacheReadTokens,
				CacheWrite: qr.Totals.Tokens.CacheWriteTokens,
				CacheHit:   cacheHitResponse(qr.Totals.CacheHit),
				Reasoning:  qr.Totals.Tokens.ReasoningTokens,
				Total:      qr.Totals.Tokens.TotalTokens,
			},
			Cost:               qr.Totals.Cost,
			CostCoverage:       qr.Totals.CostCoverage,
			AverageLatencyMs:   totalAverageLatency,
			TotalLatencyMs:     totalLatency,
			LatencySampleCount: totalLatencySamples,
		},
		ByModel:               make(map[string]*summaryStats, len(qr.ByModel)),
		ByCredential:          make(map[string]*summaryCredentialStats, len(qr.ByCredential)),
		ByProvider:            make(map[string]*summaryProviderStats),
		ByAPIKey:              make(map[string]*summaryStats, len(qr.ByAPIKey)),
		ByAuthIndex:           make(map[string]*summaryStats, len(qr.ByAuthIndex)),
		TimeSeriesByModel:     make(map[string][]summaryTimePoint, len(qr.TimeSeriesByModel)),
		TimeSeriesByAuthIndex: make(map[string][]summaryTimePoint, len(qr.TimeSeriesByAuthIndex)),
	}

	for model, stats := range qr.ByModel {
		resp.ByModel[model] = summaryGroupStats(stats)
		resp.ByModel[model].CostCoverage = &stats.CostCoverage
	}

	credentialDisplayKeys := make(map[string]string, len(qr.ByCredential))
	credentialAccumulators := make(
		map[string]*summaryCredentialAccumulator,
		len(qr.ByCredential),
	)
	for cred, cs := range qr.ByCredential {
		displaySource, kind := credentialMasker.describe(cs.Source)
		displayKey := summaryCredentialMapKey(
			cs.Provider,
			usage.DisambiguateCredentialSource(displaySource, kind),
		)
		filterKey := summaryCredentialMapKey(
			cs.Provider,
			usage.EncodeCredentialFilter(displaySource, kind),
		)
		credentialDisplayKeys[cred] = displayKey
		accumulator := credentialAccumulators[displayKey]
		if accumulator == nil {
			accumulator = &summaryCredentialAccumulator{
				Provider:   cs.Provider,
				Source:     displaySource,
				SourceKind: string(kind),
				FilterKey:  filterKey,
			}
			credentialAccumulators[displayKey] = accumulator
		}
		accumulator.Success += cs.Success
		accumulator.Failure += cs.Failure

		provider := strings.ToLower(strings.TrimSpace(cs.Provider))
		if provider == "" {
			provider = "unknown"
		}
		providerStats := resp.ByProvider[provider]
		if providerStats == nil {
			providerStats = &summaryProviderStats{Provider: provider}
			resp.ByProvider[provider] = providerStats
		}
		providerStats.Success += cs.Success
		providerStats.Failure += cs.Failure
		providerStats.Requests += cs.Success + cs.Failure
		if providerStats.Requests > 0 {
			providerStats.ErrorRate = float64(providerStats.Failure) / float64(providerStats.Requests)
		}
	}
	for key, accumulator := range credentialAccumulators {
		resp.ByCredential[key] = &summaryCredentialStats{
			Success:    accumulator.Success,
			Failure:    accumulator.Failure,
			Provider:   accumulator.Provider,
			Source:     accumulator.Source,
			SourceKind: accumulator.SourceKind,
			FilterKey:  accumulator.FilterKey,
		}
	}

	apiKeyAccumulators := make(map[string]*summaryAPIKeyAccumulator, len(qr.ByAPIKey))
	for key, aks := range qr.ByAPIKey {
		groupKey := apiKeyMapKey(key)
		accumulator := apiKeyAccumulators[groupKey]
		if accumulator == nil {
			accumulator = &summaryAPIKeyAccumulator{}
			apiKeyAccumulators[groupKey] = accumulator
		}
		accumulator.Requests += aks.Requests
		accumulator.Success += aks.Success
		accumulator.Failure += aks.Failure
		accumulator.Tokens.Input += aks.Tokens.InputTokens
		accumulator.Tokens.Output += aks.Tokens.OutputTokens
		accumulator.Tokens.Cached += aks.Tokens.CachedTokens
		accumulator.Tokens.CacheRead += aks.Tokens.CacheReadTokens
		accumulator.Tokens.CacheWrite += aks.Tokens.CacheWriteTokens
		accumulator.Tokens.Reasoning += aks.Tokens.ReasoningTokens
		accumulator.Tokens.Total += aks.Tokens.TotalTokens
		accumulator.Cost += aks.Cost
		accumulator.CostCoverage.Complete.Requests += aks.CostCoverage.Complete.Requests
		accumulator.CostCoverage.Complete.Tokens += aks.CostCoverage.Complete.Tokens
		accumulator.CostCoverage.Partial.Requests += aks.CostCoverage.Partial.Requests
		accumulator.CostCoverage.Partial.Tokens += aks.CostCoverage.Partial.Tokens
		accumulator.CostCoverage.Unpriced.Requests += aks.CostCoverage.Unpriced.Requests
		accumulator.CostCoverage.Unpriced.Tokens += aks.CostCoverage.Unpriced.Tokens
		accumulator.TotalLatencyMs += aks.Latency.TotalMs
		accumulator.LatencySamples += aks.Latency.SampleCount
	}
	for key, accumulator := range apiKeyAccumulators {
		averageLatency, totalLatency, latencySamples := latencyResponseFields(
			accumulator.TotalLatencyMs,
			accumulator.LatencySamples,
		)
		resp.ByAPIKey[key] = &summaryStats{
			Requests:           accumulator.Requests,
			Success:            accumulator.Success,
			Failure:            accumulator.Failure,
			Tokens:             accumulator.Tokens,
			Cost:               accumulator.Cost,
			CostCoverage:       &accumulator.CostCoverage,
			AverageLatencyMs:   averageLatency,
			TotalLatencyMs:     totalLatency,
			LatencySampleCount: latencySamples,
		}
		if canonicalAPIKeys {
			presentation := apiKeyPresenter.present(key)
			resp.ByAPIKey[key].Alias = presentation.alias
			resp.ByAPIKey[key].DisplayName = presentation.display
		}
	}

	for authIndex, stats := range qr.ByAuthIndex {
		resp.ByAuthIndex[authIndex] = summaryGroupStats(stats)
	}

	resp.TimeSeries = summaryTimeSeries(qr.TimeSeries)
	for model, points := range qr.TimeSeriesByModel {
		resp.TimeSeriesByModel[model] = summaryTimeSeries(points)
	}
	for authIndex, points := range qr.TimeSeriesByAuthIndex {
		resp.TimeSeriesByAuthIndex[authIndex] = summaryTimeSeries(points)
	}
	resp.TimeSeriesByCredential = groupedSummaryTimeSeries(qr.TimeSeriesByCredential, func(cred string) string {
		if displayKey := credentialDisplayKeys[cred]; displayKey != "" {
			return displayKey
		}
		return maskSummaryCredentialMapKey(cred, credentialMasker)
	})
	resp.TimeSeriesByAPIKey = groupedSummaryTimeSeries(qr.TimeSeriesByAPIKey, apiKeyMapKey)

	return resp
}

func summaryGroupStats(stats *usage.SummaryStats) *summaryStats {
	averageLatency, totalLatency, latencySamples := latencyResponseFields(
		stats.Latency.TotalMs,
		stats.Latency.SampleCount,
	)
	return &summaryStats{
		Requests: stats.Requests,
		Success:  stats.Success,
		Failure:  stats.Failure,
		Tokens: summaryTokens{
			Input:      stats.Tokens.InputTokens,
			Output:     stats.Tokens.OutputTokens,
			Cached:     stats.Tokens.CachedTokens,
			CacheRead:  stats.Tokens.CacheReadTokens,
			CacheWrite: stats.Tokens.CacheWriteTokens,
			Reasoning:  stats.Tokens.ReasoningTokens,
			Total:      stats.Tokens.TotalTokens,
		},
		Cost:               stats.Cost,
		AverageLatencyMs:   averageLatency,
		TotalLatencyMs:     totalLatency,
		LatencySampleCount: latencySamples,
	}
}

func summaryTimeSeries(points []usage.TimePoint) []summaryTimePoint {
	converted := make([]summaryTimePoint, len(points))
	for i, tp := range points {
		converted[i] = summaryTimePoint{
			Time:     tp.Time,
			Requests: tp.Requests,
			Success:  tp.Success,
			Failure:  tp.Failure,
			Tokens: summaryTokens{
				Input:      tp.Tokens.InputTokens,
				Output:     tp.Tokens.OutputTokens,
				Cached:     tp.Tokens.CachedTokens,
				CacheRead:  tp.Tokens.CacheReadTokens,
				CacheWrite: tp.Tokens.CacheWriteTokens,
				CacheHit:   cacheHitResponse(tp.CacheHit),
				Reasoning:  tp.Tokens.ReasoningTokens,
				Total:      tp.Tokens.TotalTokens,
			},
			Cost:    tp.Cost,
			HasCost: tp.Cost > 0,
		}
	}
	return converted
}

func groupedSummaryTimeSeries(
	series map[string][]usage.TimePoint, keyFor func(string) string,
) map[string][]summaryTimePoint {
	groups := make(map[string]map[string]*summaryTimePointAccumulator, len(series))
	for raw, points := range series {
		key := keyFor(raw)
		byTime := groups[key]
		if byTime == nil {
			byTime = make(map[string]*summaryTimePointAccumulator, len(points))
			groups[key] = byTime
		}
		for _, tp := range points {
			accumulator := byTime[tp.Time]
			if accumulator == nil {
				accumulator = &summaryTimePointAccumulator{}
				byTime[tp.Time] = accumulator
			}
			accumulator.Requests += tp.Requests
			accumulator.Success += tp.Success
			accumulator.Failure += tp.Failure
			accumulator.Tokens.Input += tp.Tokens.InputTokens
			accumulator.Tokens.Output += tp.Tokens.OutputTokens
			accumulator.Tokens.Cached += tp.Tokens.CachedTokens
			accumulator.Tokens.CacheRead += tp.Tokens.CacheReadTokens
			accumulator.Tokens.CacheWrite += tp.Tokens.CacheWriteTokens
			accumulator.Tokens.Reasoning += tp.Tokens.ReasoningTokens
			accumulator.Tokens.Total += tp.Tokens.TotalTokens
			accumulator.CacheHit.InputTokens += tp.CacheHit.InputTokens
			accumulator.CacheHit.CacheReadTokens += tp.CacheHit.CacheReadTokens
			accumulator.Cost += tp.Cost
		}
	}
	result := make(map[string][]summaryTimePoint, len(groups))
	for key, byTime := range groups {
		result[key] = summaryTimeSeriesFromAccumulator(byTime)
	}
	return result
}

func summaryTimeSeriesFromAccumulator(byTime map[string]*summaryTimePointAccumulator) []summaryTimePoint {
	times := make([]string, 0, len(byTime))
	for pointTime := range byTime {
		times = append(times, pointTime)
	}
	sort.Strings(times)
	converted := make([]summaryTimePoint, 0, len(times))
	for _, pointTime := range times {
		accumulator := byTime[pointTime]
		tokens := accumulator.Tokens
		tokens.CacheHit = cacheHitResponse(accumulator.CacheHit)
		converted = append(
			converted, summaryTimePoint{
				Time:     pointTime,
				Requests: accumulator.Requests,
				Success:  accumulator.Success,
				Failure:  accumulator.Failure,
				Tokens:   tokens,
				Cost:     accumulator.Cost,
				HasCost:  accumulator.Cost > 0,
			},
		)
	}
	return converted
}

func cacheHitResponse(samples usage.CacheHitStats) *usage.CacheHitStats {
	if samples.InputTokens <= 0 {
		return nil
	}
	return &samples
}

func summaryCredentialMapKey(provider, source string) string {
	if strings.TrimSpace(provider) == "" {
		return source
	}
	return provider + ":" + source
}

func maskSummaryCredentialMapKey(key string, masker usageCredentialMasker) string {
	provider, source := splitSummaryCredentialMapKey(key)
	return summaryCredentialMapKey(provider, masker.mask(source))
}

func splitSummaryCredentialMapKey(key string) (string, string) {
	separator := strings.Index(key, ":")
	if separator <= 0 || separator >= len(key)-1 {
		return "", key
	}
	return key[:separator], key[separator+1:]
}

func latencyResponseFields(totalMs, sampleCount int64) (*float64, *int64, int64) {
	if sampleCount <= 0 {
		return nil, nil, 0
	}
	average := new(float64)
	*average = float64(totalMs) / float64(sampleCount)
	total := new(int64)
	*total = totalMs
	return average, total, sampleCount
}

func parseTimeParam(value string, fallback time.Time) (time.Time, error) {
	if value == "" {
		return fallback, nil
	}
	// RFC3339: 2026-03-10T12:00:00Z
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		// datetime-local format from HTML input: 2026-03-10T12:00
		t, err = time.Parse("2006-01-02T15:04", value)
		if err != nil {
			// Date-only: 2026-03-10
			t, err = time.Parse("2006-01-02", value)
			if err != nil {
				return time.Time{}, err
			}
		}
	}
	return t.UTC(), nil
}
