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
)

// ErrPerformanceRangeTooLarge reports a performance range with too many buckets.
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

// PerformanceSummary aggregates the exact requested window without bucket alignment.
type PerformanceSummary struct {
	Throughput PerformanceStatValues `json:"throughput"`
	TTFT       PerformanceStatValues `json:"ttft"`
	Duration   PerformanceStatValues `json:"duration"`
}

// PerformanceResult is the /usage/performance payload.
type PerformanceResult struct {
	Available bool                `json:"available"`
	Period    PerformancePeriod   `json:"period"`
	Buckets   []PerformanceBucket `json:"buckets"`
	Summary   PerformanceSummary  `json:"summary"`
}

type performanceAccumulator struct {
	throughput []float64
	ttft       []float64
	duration   []float64
}

const performanceCacheTTL = 30 * time.Second

type performanceCacheEntry struct {
	result  PerformanceResult
	expires time.Time
}

func performanceCacheKey(from, to time.Time, granularity string, filters EventFilters) string {
	return fmt.Sprintf(
		"%d|%d|%s|%q|%q|%q|%t|%q|%q",
		from.UnixNano(), to.UnixNano(), granularity,
		filters.Model, filters.Source, filters.APIKey, filters.CanonicalAPIKeys,
		strings.Join(filters.APIKeys, "\x1f"), strings.Join(filters.Speeds, "\x1f"),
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
	p.performanceMu.Lock()
	defer p.performanceMu.Unlock()
	now := time.Now()
	for existing, entry := range p.performanceCache {
		if now.After(entry.expires) {
			delete(p.performanceCache, existing)
		}
	}
	if p.performanceCache == nil {
		p.performanceCache = make(map[string]performanceCacheEntry)
	}
	p.performanceCache[key] = performanceCacheEntry{result: result, expires: now.Add(performanceCacheTTL)}
}

// QueryPerformanceContext returns bucketed throughput, first-response and duration statistics.
func (p *Persister) QueryPerformanceContext(
	parent context.Context,
	from, to time.Time,
	filters EventFilters,
	granularity string,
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
	key := performanceCacheKey(from, to, granularity, filters)
	if result, ok := p.cachedPerformance(key); ok {
		return result, nil
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	result, err := s.queryPerformance(ctx, from, to, filters, granularity)
	if err != nil {
		return PerformanceResult{}, err
	}
	p.storePerformance(key, result)
	return result, nil
}

func (s *sqliteStore) queryPerformance(
	ctx context.Context,
	from, to time.Time,
	filters EventFilters,
	granularity string,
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
	result := PerformanceResult{Available: true, Buckets: []PerformanceBucket{}}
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
	pageQuery, err := prepareEventsPageQuery(ctx, tx, fromNs, toNs+grainNs-1, filters, "", false)
	if err != nil {
		return PerformanceResult{}, err
	}
	accumulators := make([]performanceAccumulator, bucketCount)
	var summary performanceAccumulator
	if pageQuery.whereSQL != "" {
		dataQ := "SELECT events.ts_ns, events.output_tokens, events.total_duration_ms, " +
			"events.time_to_first_byte_ms FROM " + pageQuery.fromSQL + " " + pageQuery.whereSQL +
			" ORDER BY events.ts_ns ASC"
		rows, err := tx.QueryContext(ctx, dataQ, pageQuery.whereArgs...)
		if err != nil {
			return PerformanceResult{}, fmt.Errorf("usage: query performance events: %w", err)
		}
		for rows.Next() {
			var tsNs, outputTokens, durationMs, ttftMs sql.NullInt64
			if err := rows.Scan(&tsNs, &outputTokens, &durationMs, &ttftMs); err != nil {
				_ = rows.Close()
				return PerformanceResult{}, fmt.Errorf("usage: scan performance row: %w", err)
			}
			if !tsNs.Valid {
				continue
			}
			index := (tsNs.Int64 - fromNs) / grainNs
			if index < 0 || index >= int64(len(accumulators)) {
				continue
			}
			bucket := &accumulators[index]
			durationValue := durationMs.Valid && durationMs.Int64 > 0
			throughputValue := false
			if durationValue {
				bucket.duration = append(bucket.duration, float64(durationMs.Int64))
				if outputTokens.Valid && outputTokens.Int64 > 0 {
					bucket.throughput = append(
						bucket.throughput,
						float64(outputTokens.Int64)/(float64(durationMs.Int64)/1000),
					)
					throughputValue = true
				}
			}
			ttftValue := ttftMs.Valid && ttftMs.Int64 > 0
			if ttftValue {
				bucket.ttft = append(bucket.ttft, float64(ttftMs.Int64))
			}
			if tsNs.Int64 >= exactFromNs && tsNs.Int64 <= exactToNs {
				if durationValue {
					summary.duration = append(summary.duration, float64(durationMs.Int64))
				}
				if throughputValue {
					summary.throughput = append(summary.throughput, bucket.throughput[len(bucket.throughput)-1])
				}
				if ttftValue {
					summary.ttft = append(summary.ttft, float64(ttftMs.Int64))
				}
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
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

	result.Period = PerformancePeriod{
		From:        performanceBucketTime(fromNs),
		To:          performanceBucketTime(fromNs + bucketCount*grainNs),
		Granularity: granularity,
	}
	result.Summary = PerformanceSummary{
		Throughput: performanceStatValues(summary.throughput),
		TTFT:       performanceStatValues(summary.ttft),
		Duration:   performanceStatValues(summary.duration),
	}
	for index, bucket := range accumulators {
		start := fromNs + int64(index)*grainNs
		result.Buckets = append(
			result.Buckets, PerformanceBucket{
				Start:      performanceBucketTime(start),
				End:        performanceBucketTime(start + grainNs),
				Throughput: performanceStatValues(bucket.throughput),
				TTFT:       performanceStatValues(bucket.ttft),
				Duration:   performanceStatValues(bucket.duration),
			},
		)
	}
	return result, nil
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
