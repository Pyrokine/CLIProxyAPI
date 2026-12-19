package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/modelcatalog"
)

func codexConflictDetail(response, sent, requested string) FlatDetail {
	return FlatDetail{
		Provider: "codex", ResponseServiceTier: response, SentServiceTier: sent, RequestedServiceTier: requested,
		ServiceTier: sent, RequestServiceTier: sent,
	}
}

func TestCodexTierConflictObservation(t *testing.T) {
	for _, tc := range []struct {
		name               string
		detail             FlatDetail
		wantSpeed, wantSrc string
	}{
		{"sent_ultrafast", codexConflictDetail("default", "ultrafast", "default"), "unknown", "unknown"},
		{"requested_priority", codexConflictDetail("default", "", "priority"), "unknown", "unknown"},
		{"sent_default", codexConflictDetail("default", "default", "default"), "standard", "response_service_tier"},
		{
			"response_ultrafast", codexConflictDetail("ultrafast", "ultrafast", "default"), "ultrafast",
			"response_service_tier",
		},
		{
			"non_codex_scope",
			FlatDetail{Provider: "openai", ResponseServiceTier: "default", SentServiceTier: "ultrafast"},
			"standard", "response_service_tier",
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				speed, source := ObservedRequestSpeed(&tc.detail)
				if speed != tc.wantSpeed || source != tc.wantSrc {
					t.Fatalf("observation = %q, %q; want %q, %q", speed, source, tc.wantSpeed, tc.wantSrc)
				}
			},
		)
	}
}

func TestCodexTierConflictSQLiteParity(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	base := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		detail FlatDetail
	}{
		{"sent_ultrafast", codexConflictDetail("default", "ultrafast", "default")},
		{"requested_priority", codexConflictDetail("default", "", "priority")},
		{"sent_default", codexConflictDetail("default", "default", "default")},
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for i := range cases {
		detail := &cases[i].detail
		detail.Timestamp = base.Add(time.Duration(i) * time.Second)
		detail.RequestID = cases[i].name
		detail.Model = "codex-speed-model"
		detail.Source = "codex-speed-credential"
		detail.APIKey = "synthetic-codex-client"
		detail.Tokens = tokenStats{InputTokens: 1, TotalTokens: 1}
		if _, err := persistEvent(ctx, tx, store, detail, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		want, _ := ObservedRequestSpeed(&tc.detail)
		var actual string
		if err := store.db.QueryRowContext(
			ctx, "SELECT "+observedRequestSpeedSQL()+
				" FROM events WHERE json_extract(metadata, '$.request_id') = ?", tc.name,
		).Scan(&actual); err != nil {
			t.Fatal(err)
		}
		if actual != want {
			t.Fatalf("SQL %s = %q, Go = %q", tc.name, actual, want)
		}
	}
}

func TestCodexReferenceSpeedPricing(t *testing.T) {
	pricing := defaultConditionalSnapshot()
	base := conditionalPricingDetail("gpt-6.2-sol", "codex", 1000, 0, 0, 0, 0, 0, 1000)
	base.ResponseSpeed = ""
	base.ResponseServiceTier = "default"
	reference := base
	reference.SentServiceTier = "ultrafast"
	reference.RequestedServiceTier = "default"
	explicit := base
	explicit.ResponseServiceTier = "ultrafast"

	refCost, refReceipt, err := buildPricingReceipt(&reference, pricing, reference.Timestamp)
	if err != nil {
		t.Fatal(err)
	}
	explicitCost, _, err := buildPricingReceipt(&explicit, pricing, explicit.Timestamp)
	if err != nil {
		t.Fatal(err)
	}
	if refReceipt.Speed != "unknown" || refReceipt.SpeedSource != "unknown" ||
		refReceipt.ReferenceSpeed != "ultrafast" || refReceipt.ReferenceSpeedSource != "sent_service_tier" {
		t.Fatalf("reference receipt = %+v", refReceipt)
	}
	if refReceipt.SpeedMultiplier == nil || *refReceipt.SpeedMultiplier != 6 {
		t.Fatalf("reference multiplier = %v", refReceipt.SpeedMultiplier)
	}
	if refCost.Micro != explicitCost.Micro || refCost.Micro <= 0 {
		t.Fatalf("reference cost = %d, explicit ultrafast = %d", refCost.Micro, explicitCost.Micro)
	}
}

func seedPerformanceEvent(
	t *testing.T,
	ctx context.Context,
	store *sqliteStore,
	tx *sql.Tx,
	detail *FlatDetail,
) {
	t.Helper()
	if _, err := persistEvent(ctx, tx, store, detail, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRequestedSpeedFilter(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	base := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	details := []FlatDetail{
		{
			Provider: "codex", ServiceTier: "ultrafast", RequestServiceTier: "ultrafast",
			RequestedServiceTier: "default", SentServiceTier: "ultrafast", ResponseServiceTier: "default",
		},
		{
			Provider: "codex", ServiceTier: "default", RequestServiceTier: "default",
			RequestedServiceTier: "default", SentServiceTier: "default", ResponseServiceTier: "default",
		},
		{
			Provider: "codex", ServiceTier: "priority", RequestServiceTier: "priority",
			SentServiceTier: "priority", ResponseServiceTier: "default",
		},
		{
			Provider: "openai", ServiceTier: "ultrafast", RequestServiceTier: "ultrafast",
			SentServiceTier: "ultrafast", ResponseServiceTier: "default",
		},
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range details {
		details[i].Timestamp = base.Add(time.Duration(i) * time.Second)
		details[i].RequestID = fmt.Sprintf("requested-%d", i)
		details[i].Model = "requested-model"
		details[i].Source = "requested-credential"
		details[i].APIKey = "synthetic-requested-client"
		details[i].Tokens = tokenStats{InputTokens: 1, TotalTokens: 1}
		seedPerformanceEvent(t, ctx, store, tx, &details[i])
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	query := func(filters EventFilters) []string {
		t.Helper()
		events, _, err := store.queryEventsPage(
			ctx, base.Add(-time.Hour), base.Add(time.Hour), filters, 1, 50, "timestamp", false, true,
		)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, len(events))
		for i := range events {
			names[i] = events[i].RequestID
		}
		return names
	}
	if got := query(EventFilters{RequestedSpeeds: []string{"ultrafast"}}); !slices.Equal(
		got, []string{"requested-0", "requested-3"},
	) {
		t.Fatalf("requested ultrafast = %v", got)
	}
	if got := query(EventFilters{Speeds: []string{"unknown"}}); !slices.Equal(
		got, []string{"requested-0", "requested-2"},
	) {
		t.Fatalf("actual unknown = %v", got)
	}
	if got := query(EventFilters{Speeds: []string{"standard"}}); !slices.Equal(
		got, []string{"requested-1", "requested-3"},
	) {
		t.Fatalf("actual standard = %v", got)
	}
	if got := query(EventFilters{RequestedSpeeds: []string{"fast"}}); !slices.Equal(got, []string{"requested-2"}) {
		t.Fatalf("requested fast = %v", got)
	}
}

func TestPerformanceCacheReuse(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	base := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	seed := func(id string, at time.Time, output int64) {
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		detail := &FlatDetail{
			Timestamp: at, RequestID: id, Model: "perf-cache-model", Source: "perf-cache-cred",
			APIKey: "perf-cache-key", TotalDurationMs: 1000,
			Tokens: tokenStats{InputTokens: 1, OutputTokens: output, TotalTokens: output + 1},
		}
		seedPerformanceEvent(t, ctx, store, tx, detail)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	seed("cache-1", base, 100)
	persister := &Persister{store: store}
	from, to := base.Add(-time.Minute), base.Add(10*time.Minute)
	filters := EventFilters{Model: "perf-cache-model"}
	query := func(groupBy string) PerformanceResult {
		t.Helper()
		result, err := persister.QueryPerformanceContext(ctx, from, to, filters, "hourly", groupBy)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if first := query(""); first.Summary.Throughput.Count != 1 || first.Groups != nil {
		t.Fatalf("first summary = %+v", first)
	}
	seed("cache-2", base.Add(time.Minute), 300)
	if grouped := query("model"); grouped.Summary.Throughput.Count != 2 || len(grouped.Groups[filters.Model]) != 1 ||
		grouped.Groups[filters.Model][0].Throughput.Count != 2 {
		t.Fatalf("first model query = %+v", grouped)
	}
	seed("cache-3", base.Add(2*time.Minute), 500)
	if cached := query(""); cached.Summary.Throughput.Count != 1 || cached.Groups != nil {
		t.Fatalf("cached summary = %+v", cached)
	}
	if cached := query("model"); cached.Summary.Throughput.Count != 2 || cached.GroupBy != "model" {
		t.Fatalf("cached model query = %+v", cached)
	}
	if other := query("credential"); other.Summary.Throughput.Count != 3 || other.GroupBy != "credential" ||
		len(other.Groups) != 0 {
		t.Fatalf("first credential query = %+v", other)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := persister.QueryPerformanceContext(canceled, from, to, filters, "hourly", "model"); !errors.Is(
		err, context.Canceled,
	) {
		t.Fatalf("cached canceled request: %v", err)
	}
}

func TestQueryPerformanceBuckets(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	base := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	details := []FlatDetail{
		{
			Timestamp: base, Model: "perf-model", Source: "perf-cred", APIKey: "perf-key",
			Tokens:          tokenStats{InputTokens: 1, OutputTokens: 100, TotalTokens: 101},
			TotalDurationMs: 2000, TimeToFirstByteMs: 100,
		},
		{
			Timestamp: base.Add(10 * time.Minute), Model: "perf-model", Source: "perf-cred", APIKey: "perf-key",
			Tokens:          tokenStats{InputTokens: 1, OutputTokens: 300, TotalTokens: 301},
			TotalDurationMs: 2000, TimeToFirstByteMs: 300,
		},
		{
			Timestamp: base.Add(20 * time.Minute), Model: "perf-model", Source: "perf-cred", APIKey: "perf-key",
			Tokens:          tokenStats{InputTokens: 1, OutputTokens: 900, TotalTokens: 901},
			TotalDurationMs: 1000, TimeToFirstByteMs: 100, Failed: true,
		},
		{
			Timestamp: base.Add(65 * time.Minute), Model: "perf-model", Source: "perf-cred", APIKey: "perf-key",
			Tokens:          tokenStats{InputTokens: 1, OutputTokens: 50, TotalTokens: 51},
			TotalDurationMs: 1000,
		},
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range details {
		details[i].RequestID = fmt.Sprintf("perf-%d", i)
		seedPerformanceEvent(t, ctx, store, tx, &details[i])
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	result, err := store.queryPerformance(ctx, base, base.Add(2*time.Hour), EventFilters{}, "hourly", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Buckets) != 3 {
		t.Fatalf("buckets = %d, want 3", len(result.Buckets))
	}
	first := result.Buckets[0]
	if first.Throughput.Count != 2 || first.Throughput.Mean == nil || *first.Throughput.Mean != 100 {
		t.Fatalf("throughput = %+v", first.Throughput)
	}
	if first.TTFT.Count != 2 || first.TTFT.P50 == nil || *first.TTFT.P50 != 200 {
		t.Fatalf("ttft = %+v", first.TTFT)
	}
	if first.Duration.Count != 2 || first.Duration.P95 == nil || *first.Duration.P95 != 2000 {
		t.Fatalf("duration = %+v", first.Duration)
	}
	second := result.Buckets[1]
	if second.Throughput.Count != 1 || second.Throughput.Mean == nil || *second.Throughput.Mean != 50 {
		t.Fatalf("second throughput = %+v", second.Throughput)
	}
	if second.TTFT.Count != 0 || second.TTFT.Mean != nil {
		t.Fatalf("empty ttft = %+v", second.TTFT)
	}
	third := result.Buckets[2]
	if third.Throughput.Count != 0 || third.Duration.Mean != nil {
		t.Fatalf("empty bucket = %+v", third)
	}
	if result.Summary.Throughput.Count != 3 || result.Summary.Duration.Count != 3 ||
		result.Summary.TTFT.Count != 2 || result.Summary.Throughput.Mean == nil ||
		*result.Summary.Throughput.Mean != 250.0/3 {
		t.Fatalf("range summary = %+v", result.Summary)
	}

	partial, err := store.queryPerformance(ctx, base, base.Add(5*time.Minute), EventFilters{}, "hourly", "")
	if err != nil {
		t.Fatal(err)
	}
	if partial.Buckets[0].Throughput.Count != 2 || partial.Summary.Throughput.Count != 1 ||
		partial.Summary.TTFT.Count != 1 {
		t.Fatalf("window summary = buckets %+v summary %+v", partial.Buckets[0], partial.Summary)
	}
}

func seedRepriceEvent(t *testing.T, store *sqliteStore, detail *FlatDetail, pricing pricingSnapshot) {
	t.Helper()
	cost, receipt, err := buildPricingReceipt(detail, pricing, time.Now().UTC())
	if err != nil {
		t.Fatalf("price seeded event: %v", err)
	}
	detail.PricingReceipt = receipt
	detail.costMicro = cost.Micro
	detail.costTrusted = true
	detail.CostStatus, detail.CostReason = cost.Status, cost.Reason
	persistRepriceEvent(t, store, detail, pricing)
}

func persistRepriceEvent(t *testing.T, store *sqliteStore, detail *FlatDetail, pricing pricingSnapshot) {
	t.Helper()
	ctx := context.Background()
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seed: %v", err)
	}
	if _, err := persistEventWithPricing(ctx, tx, store, detail, pricing); err != nil {
		_ = tx.Rollback()
		t.Fatalf("persist event: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
}

func readRepricedEvent(t *testing.T, store *sqliteStore) (int64, *PricingReceipt) {
	t.Helper()
	var cost int64
	var status string
	var receiptRaw, metadata sql.NullString
	if err := store.db.QueryRow(
		"SELECT cost_micro, cost_status, pricing_receipt, metadata FROM events",
	).Scan(&cost, &status, &receiptRaw, &metadata); err != nil {
		t.Fatalf("read repriced event: %v", err)
	}
	receipt, err := decodePricingReceipt(receiptRaw, metadata)
	if err != nil {
		t.Fatalf("decode repriced receipt: %v", err)
	}
	if receipt == nil {
		t.Fatalf(
			"repriced event has no receipt: cost=%d status=%s receipt=%q metadata=%q",
			cost, status, receiptRaw.String, metadata.String,
		)
	}
	return cost, receipt
}

func defaultCatalogProvider(t *testing.T, model string, at time.Time) *scriptedDetailedPriceProvider {
	t.Helper()
	price, ok := detailedPriceFuncFromCatalog(modelcatalog.DefaultFile())(model, at)
	if !ok {
		t.Fatalf("default catalog has no price for %s", model)
	}
	return &scriptedDetailedPriceProvider{
		snapshots: []detailedPriceSnapshotFixture{{price: price, revision: "billing-performance-fixture"}},
	}
}

func codexReferenceRecalcDetail() FlatDetail {
	detail := conditionalPricingDetail("gpt-6.2-sol", "codex", 1000, 0, 0, 0, 0, 0, 1000)
	detail.Timestamp = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	detail.ResponseSpeed = ""
	detail.ResponseServiceTier = "default"
	detail.SentServiceTier = "ultrafast"
	detail.RequestedServiceTier = "default"
	return detail
}

func TestRecalculateKeepsCodexReferencePricing(t *testing.T) {
	store := openTestStore(t)
	detail := codexReferenceRecalcDetail()
	seedRepriceEvent(t, store, &detail, defaultConditionalSnapshot())

	beforeCost, before := readRepricedEvent(t, store)
	if before.Speed != "unknown" || before.ReferenceSpeed != "ultrafast" ||
		before.ReferenceSpeedSource != "sent_service_tier" ||
		before.SpeedMultiplier == nil || *before.SpeedMultiplier != 6 {
		t.Fatalf("seeded receipt = %+v", before)
	}

	persister := &Persister{store: store, priceProvider: defaultCatalogProvider(t, detail.Model, detail.Timestamp)}
	if _, err := persister.RecalculateCostsContext(context.Background()); err != nil {
		t.Fatalf("recalculate: %v", err)
	}

	afterCost, after := readRepricedEvent(t, store)
	if after.Speed != "unknown" || after.ReferenceSpeed != "ultrafast" ||
		after.ReferenceSpeedSource != "sent_service_tier" ||
		after.SpeedMultiplier == nil || *after.SpeedMultiplier != 6 {
		t.Fatalf("recalculated receipt = %+v", after)
	}
	if afterCost != beforeCost {
		t.Fatalf("recalculated cost = %d, want unchanged %d", afterCost, beforeCost)
	}
}

func TestRecalculateReclassifiesLegacyCodexTier(t *testing.T) {
	store := openTestStore(t)
	detail := codexReferenceRecalcDetail()
	standardPricing := pricingSnapshot{
		detailedPriceFn: func(model string, at time.Time) (detailedPrice, bool) {
			price, ok := detailedPriceFuncFromCatalog(modelcatalog.DefaultFile())(model, at)
			if !ok {
				return detailedPrice{}, false
			}
			price.SpeedRates = nil
			return price, true
		},
		revision: "standard-only-fixture",
	}
	legacy := detail
	legacy.SentServiceTier, legacy.RequestedServiceTier = "", ""
	legacyCost, legacyReceipt, err := buildPricingReceipt(&legacy, standardPricing, legacy.Timestamp)
	if err != nil {
		t.Fatalf("price legacy event: %v", err)
	}
	detail.PricingReceipt = legacyReceipt
	detail.costMicro = legacyCost.Micro
	detail.costTrusted = true
	detail.CostStatus, detail.CostReason = legacyCost.Status, legacyCost.Reason
	persistRepriceEvent(t, store, &detail, standardPricing)
	beforeCost, before := readRepricedEvent(t, store)
	if before.Speed != "standard" || before.ReferenceSpeed != "" {
		t.Fatalf("seeded legacy receipt = %+v", before)
	}

	explicit := detail
	explicit.ResponseServiceTier = "ultrafast"
	explicitCost, _, err := buildPricingReceipt(&explicit, defaultConditionalSnapshot(), explicit.Timestamp)
	if err != nil {
		t.Fatalf("explicit ultrafast pricing: %v", err)
	}
	if explicitCost.Micro <= beforeCost {
		t.Fatalf("ultrafast cost %d does not exceed legacy standard cost %d", explicitCost.Micro, beforeCost)
	}

	persister := &Persister{store: store, priceProvider: defaultCatalogProvider(t, detail.Model, detail.Timestamp)}
	if _, err := persister.RecalculateCostsContext(context.Background()); err != nil {
		t.Fatalf("recalculate: %v", err)
	}

	afterCost, _ := readRepricedEvent(t, store)
	if afterCost != explicitCost.Micro {
		t.Fatalf("recalculated legacy cost = %d, want ultrafast %d", afterCost, explicitCost.Micro)
	}
}
