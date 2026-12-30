package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

// ErrPerformanceRangeTooLarge reports a performance query with too many bucket points.
var ErrPerformanceRangeTooLarge = errors.New("usage: performance range exceeds bucket limit")

// PerformanceStatValues carries mean and percentile values for one metric.
// Pointers stay nil for empty buckets so the chart can break its line.
type PerformanceStatValues struct {
	Mean  *float64 `json:"mean"`
	P50   *float64 `json:"p50"`
	P95   *float64 `json:"p95"`
	P99   *float64 `json:"p99"`
	Count int64    `json:"count"`
}

// PerformanceBucket is one aligned time bucket of per-request performance values.
type PerformanceBucket struct {
	Start      string                `json:"start"`
	End        string                `json:"end"`
	Throughput PerformanceStatValues `json:"throughput"`
	TTFT       PerformanceStatValues `json:"ttft"`
	Duration   PerformanceStatValues `json:"duration"`
}

// PerformancePeriod describes the range and granularity of a performance series.
type PerformancePeriod struct {
	From        string `json:"from"`
	To          string `json:"to"`
	Granularity string `json:"granularity"`
}

// performanceSummary aggregates the exact requested window without bucket alignment.
type performanceSummary struct {
	Throughput PerformanceStatValues `json:"throughput"`
	TTFT       PerformanceStatValues `json:"ttft"`
	Duration   PerformanceStatValues `json:"duration"`
}

// PerformanceResult is the /usage/performance payload.
type PerformanceResult struct {
	Available bool                           `json:"available"`
	Period    PerformancePeriod              `json:"period"`
	Buckets   []PerformanceBucket            `json:"buckets"`
	Summary   performanceSummary             `json:"summary"`
	GroupBy   string                         `json:"group_by,omitempty"`
	Groups    map[string][]PerformanceBucket `json:"groups,omitzero"`
}

type performanceAccumulator struct {
	throughput []float64
	ttft       []float64
	duration   []float64
}

func (a *performanceAccumulator) add(throughput, ttft, duration float64) {
	if throughput > 0 {
		a.throughput = append(a.throughput, throughput)
	}
	if ttft > 0 {
		a.ttft = append(a.ttft, ttft)
	}
	if duration > 0 {
		a.duration = append(a.duration, duration)
	}
}

func (a *performanceAccumulator) stats() performanceSummary {
	return performanceSummary{
		Throughput: performanceStatValues(a.throughput),
		TTFT:       performanceStatValues(a.ttft),
		Duration:   performanceStatValues(a.duration),
	}
}

func (a *performanceAccumulator) bucket(start, end string) PerformanceBucket {
	stats := a.stats()
	return PerformanceBucket{
		Start: start, End: end, Throughput: stats.Throughput, TTFT: stats.TTFT, Duration: stats.Duration,
	}
}

const performanceCacheTTL = 30 * time.Second

type performanceCacheEntry struct {
	result  PerformanceResult
	expires time.Time
	points  int
}

func performanceCacheKey(from, to time.Time, granularity, groupBy string, filters EventFilters) string {
	return fmt.Sprintf(
		"%d|%d|%q|%q|%q|%q|%q|%t|%q|%q|%q|%q|%q|%q",
		from.UnixNano(), to.UnixNano(), granularity, groupBy,
		filters.Model, filters.Source, filters.APIKey, filters.CanonicalAPIKeys, filters.Status,
		filters.APIKeys, filters.Speeds, filters.RequestedSpeeds, filters.Search, filters.RequestID,
	)
}

func (p *Persister) cachedPerformance(key string) (PerformanceResult, bool) {
	p.performanceMu.Lock()
	defer p.performanceMu.Unlock()
	entry, ok := p.performanceCache[key]
	if !ok || time.Now().After(entry.expires) {
		delete(p.performanceCache, key)
		return PerformanceResult{}, false
	}
	return entry.result, true
}

func (p *Persister) storePerformance(key string, result PerformanceResult) {
	points := 1 + len(result.Buckets)
	for _, buckets := range result.Groups {
		points += len(buckets)
	}

	p.performanceMu.Lock()
	defer p.performanceMu.Unlock()
	now := time.Now()
	budget := maxSummaryTotalPoints
	if result.GroupBy != "" {
		// Leave space for aggregate queries when grouped responses are large.
		budget /= 2
	}
	for existing, entry := range p.performanceCache {
		if now.After(entry.expires) {
			delete(p.performanceCache, existing)
		} else if existing != key {
			budget -= entry.points
		}
	}
	if points > budget {
		return
	}
	if p.performanceCache == nil {
		p.performanceCache = make(map[string]performanceCacheEntry)
	}
	p.performanceCache[key] = performanceCacheEntry{
		result: result, expires: now.Add(performanceCacheTTL), points: points,
	}
}

// QueryPerformanceContext returns bucketed throughput, first-response and duration statistics.
func (p *Persister) QueryPerformanceContext(
	parent context.Context,
	from, to time.Time,
	filters EventFilters,
	granularity, groupBy string,
) (PerformanceResult, error) {
	if p == nil {
		return PerformanceResult{}, errors.New("usage: nil persister")
	}
	p.mu.RLock()
	s := p.store
	p.mu.RUnlock()
	if s == nil {
		return PerformanceResult{}, errors.New("usage: store not initialized")
	}
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return PerformanceResult{}, err
	}
	key := performanceCacheKey(from, to, granularity, groupBy, filters)
	if result, ok := p.cachedPerformance(key); ok {
		return result, nil
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	result, err := s.queryPerformance(ctx, from, to, filters, granularity, groupBy)
	if err != nil {
		return PerformanceResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return PerformanceResult{}, err
	}
	p.storePerformance(key, result)
	return result, nil
}

func (s *sqliteStore) queryPerformance(
	ctx context.Context,
	from, to time.Time,
	filters EventFilters,
	granularity, groupBy string,
) (PerformanceResult, error) {
	if s == nil || s.db == nil {
		return PerformanceResult{}, fmt.Errorf("usage: query performance on nil store")
	}
	if granularity != "daily" {
		granularity = "hourly"
	}
	grainNs := nsPerHour
	if granularity == "daily" {
		grainNs = nsPerDay
	}
	result := PerformanceResult{Available: true, Buckets: []PerformanceBucket{}, GroupBy: groupBy}
	if groupBy != "" {
		result.Groups = make(map[string][]PerformanceBucket)
	}
	if !from.Before(to) {
		return result, nil
	}
	fromNs, err := unixNanoUTC(from)
	if err != nil {
		return PerformanceResult{}, fmt.Errorf("usage: invalid performance start: %w", err)
	}
	toNs, err := unixNanoUTC(to)
	if err != nil {
		return PerformanceResult{}, fmt.Errorf("usage: invalid performance end: %w", err)
	}
	exactFromNs, exactToNs := fromNs, toNs
	fromNs, err = floorUnixNano(fromNs, grainNs)
	if err != nil {
		return PerformanceResult{}, err
	}
	toNs, err = floorUnixNano(toNs, grainNs)
	if err != nil {
		return PerformanceResult{}, err
	}
	bucketCount := (toNs-fromNs)/grainNs + 1
	if bucketCount <= 0 || bucketCount > maxSummaryBucketCount {
		return PerformanceResult{}, ErrPerformanceRangeTooLarge
	}
	result.Period = PerformancePeriod{
		From:        performanceBucketTime(fromNs),
		To:          performanceBucketTime(fromNs + bucketCount*grainNs),
		Granularity: granularity,
	}
	if filters.Status == "failure" {
		return result, nil
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PerformanceResult{}, fmt.Errorf("usage: begin performance transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	filters.Status = "success"
	pageQuery, err := prepareEventsQuery(ctx, tx, fromNs, toNs+grainNs-1, filters, "", false)
	if err != nil {
		return PerformanceResult{}, err
	}
	accumulators := make([]performanceAccumulator, bucketCount)
	var summary performanceAccumulator
	groupAccumulators := make(map[int64]map[string]*performanceAccumulator)
	pointCount := 1 + int(bucketCount)
	if pageQuery.whereSQL != "" {
		var groupColumns string
		var groupMatches map[performanceGroupMatch][]string
		if groupBy != "" {
			groupColumns, groupMatches, err = resolvePerformanceGroups(ctx, tx, filters, groupBy)
			if err != nil {
				return PerformanceResult{}, err
			}
		}
		var tsNs, outputTokens, durationMs, ttftMs sql.NullInt64
		var match performanceGroupMatch
		scan := []any{&tsNs, &outputTokens, &durationMs, &ttftMs}
		if len(groupMatches) > 0 {
			scan = append(scan, &match.id, &match.providerID)
		} else {
			groupColumns = ""
		}
		dataQ := "SELECT events.ts_ns, events.output_tokens, events.total_duration_ms, " +
			"events.time_to_first_byte_ms" + groupColumns + " FROM " + pageQuery.fromSQL + " " + pageQuery.whereSQL +
			" ORDER BY events.ts_ns ASC"
		rows, err := tx.QueryContext(ctx, dataQ, pageQuery.whereArgs...)
		if err != nil {
			return PerformanceResult{}, fmt.Errorf("usage: query performance events: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := rows.Scan(scan...); err != nil {
				return PerformanceResult{}, fmt.Errorf("usage: scan performance row: %w", err)
			}
			if !tsNs.Valid {
				continue
			}
			index := (tsNs.Int64 - fromNs) / grainNs
			if index < 0 || index >= bucketCount {
				continue
			}
			var throughput, ttft, duration float64
			if durationMs.Valid && durationMs.Int64 > 0 {
				duration = float64(durationMs.Int64)
				if outputTokens.Valid && outputTokens.Int64 > 0 {
					throughput = float64(outputTokens.Int64) / (duration / 1000)
				}
			}
			if ttftMs.Valid && ttftMs.Int64 > 0 {
				ttft = float64(ttftMs.Int64)
			}
			if duration == 0 && ttft == 0 {
				continue
			}
			accumulators[index].add(throughput, ttft, duration)
			if tsNs.Int64 >= exactFromNs && tsNs.Int64 <= exactToNs {
				summary.add(throughput, ttft, duration)
			}
			for key := match; len(groupMatches) > 0; {
				// The provider-agnostic selection can overlap a provider-specific selection.
				for _, name := range groupMatches[key] {
					byName := groupAccumulators[index]
					if byName == nil {
						byName = make(map[string]*performanceAccumulator)
						groupAccumulators[index] = byName
					}
					group := byName[name]
					if group == nil {
						if pointCount >= maxSummaryTotalPoints {
							return PerformanceResult{}, ErrPerformanceRangeTooLarge
						}
						pointCount++
						group = &performanceAccumulator{}
						byName[name] = group
					}
					group.add(throughput, ttft, duration)
				}
				if !key.providerID.Valid {
					break
				}
				key.providerID = sql.NullInt64{}
			}
		}
		if err := rows.Err(); err != nil {
			return PerformanceResult{}, fmt.Errorf("usage: read performance rows: %w", err)
		}
		if err := rows.Close(); err != nil {
			return PerformanceResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return PerformanceResult{}, fmt.Errorf("usage: commit performance transaction: %w", err)
	}
	committed = true

	result.Summary = summary.stats()
	result.Buckets = make([]PerformanceBucket, bucketCount)
	for index := range accumulators {
		if err := ctx.Err(); err != nil {
			return PerformanceResult{}, err
		}
		start := fromNs + int64(index)*grainNs
		startTime, endTime := performanceBucketTime(start), performanceBucketTime(start+grainNs)
		result.Buckets[index] = accumulators[index].bucket(startTime, endTime)
		for name, group := range groupAccumulators[int64(index)] {
			result.Groups[name] = append(result.Groups[name], group.bucket(startTime, endTime))
		}
	}
	return result, nil
}

type performanceGroupMatch struct {
	id         sql.NullInt64
	providerID sql.NullInt64
}

func resolvePerformanceGroups(
	ctx context.Context, tx *sql.Tx, filters EventFilters, groupBy string,
) (string, map[performanceGroupMatch][]string, error) {
	matches := make(map[performanceGroupMatch][]string)
	if groupBy == "credential" {
		seen := make(map[string]bool)
		for token := range strings.SplitSeq(filters.Source, ",") {
			name := strings.TrimSpace(token)
			if seen[name] {
				continue
			}
			seen[name] = true
			_, source := splitCredentialToken(name)
			display, kind, typed := decodeCredentialFilter(source)
			if !typed {
				continue
			}
			filter, err := resolveCredentialFilter(ctx, tx, name)
			if err != nil {
				return "", nil, err
			}
			if kind == coreusage.CredentialSourceKindAPIKey {
				public, err := performanceCredentialDisplayMatches(ctx, tx, display, filter.pairs)
				if err != nil {
					return "", nil, err
				}
				if !public {
					continue
				}
			}
			for _, pair := range filter.pairs {
				key := performanceGroupMatch{
					id: sql.NullInt64{Int64: pair.credentialID, Valid: true}, providerID: pair.providerID,
				}
				matches[key] = append(matches[key], name)
			}
		}
		return ", events.credential_id, events.provider_id", matches, nil
	}

	var table, columns, raw string
	var names []string
	switch groupBy {
	case "model":
		table, columns, raw = "dim_model", ", events.model_id, NULL", filters.Model
	case "api_key":
		table, columns, raw = "dim_api_key", ", events.api_key_id, NULL", filters.APIKey
		for _, value := range filters.APIKeys {
			if name := strings.TrimSpace(value); name != "" {
				names = append(names, name)
			}
		}
	default:
		return "", nil, errors.New("usage: invalid performance grouping dimension")
	}
	if len(names) <= 1 {
		raw = strings.TrimSpace(raw)
		if raw == "" && len(names) == 1 {
			raw = names[0]
		}
		names = []string{raw}
		// The legacy single value is split only when there is no exact name containing a comma.
		if strings.Contains(raw, ",") {
			ids, err := resolveDimensionNameIDs(ctx, tx, table, raw)
			if err != nil {
				return "", nil, err
			}
			if len(ids) == 0 {
				names = strings.Split(raw, ",")
			}
		}
	}
	seen := make(map[string]bool)
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if name == noneSentinel {
			key := performanceGroupMatch{}
			matches[key] = append(matches[key], name)
			if groupBy == "api_key" && filters.CanonicalAPIKeys {
				continue
			}
		} else if groupBy == "api_key" && coreusage.EnsureAPIKeyIdentity(name) != strings.ToLower(name) {
			continue
		}
		ids, err := resolveDimensionNameIDs(ctx, tx, table, name)
		if err != nil {
			return "", nil, err
		}
		for _, id := range ids {
			key := performanceGroupMatch{id: sql.NullInt64{Int64: id, Valid: true}}
			matches[key] = append(matches[key], name)
		}
	}
	return columns, matches, nil
}

// A legacy raw key can resolve as a filter, but only a display value may label a credential group.
func performanceCredentialDisplayMatches(ctx context.Context, tx *sql.Tx, display string, pairs []credentialPair) (
	bool,
	error,
) {
	for _, pair := range pairs {
		var source string
		if err := tx.QueryRowContext(
			ctx, "SELECT name FROM dim_credential WHERE id = ?", pair.credentialID,
		).Scan(&source); err != nil {
			return false, fmt.Errorf("usage: read performance credential display: %w", err)
		}
		presented, _, tagged := DecodeCredentialSource(source)
		if !tagged {
			presented = util.HideAPIKey(presented)
		}
		if presented == display {
			return true, nil
		}
	}
	return false, nil
}

func performanceBucketTime(ns int64) string {
	return time.Unix(0, ns).UTC().Format(time.RFC3339)
}

func performanceStatValues(values []float64) PerformanceStatValues {
	if len(values) == 0 {
		return PerformanceStatValues{}
	}
	sort.Float64s(values)
	var sum float64
	for _, value := range values {
		sum += value
	}
	mean := sum / float64(len(values))
	return PerformanceStatValues{
		Mean:  &mean,
		P50:   performancePercentile(values, 0.50),
		P95:   performancePercentile(values, 0.95),
		P99:   performancePercentile(values, 0.99),
		Count: int64(len(values)),
	}
}

// performancePercentile uses linear interpolation between adjacent sorted samples.
func performancePercentile(sorted []float64, fraction float64) *float64 {
	if len(sorted) == 0 {
		return nil
	}
	if len(sorted) == 1 {
		value := sorted[0]
		return &value
	}
	position := fraction * float64(len(sorted)-1)
	lower := int(math.Floor(position))
	upper := int(math.Ceil(position))
	if lower == upper {
		value := sorted[lower]
		return &value
	}
	value := sorted[lower] + (sorted[upper]-sorted[lower])*(position-float64(lower))
	return &value
}
