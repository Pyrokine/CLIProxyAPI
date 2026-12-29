package usage

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

func TestUsageExportSnapshotFreezesTiesAndLateWrites(t *testing.T) {
	ctx := t.Context()
	at := time.Date(2026, 10, 15, 10, 30, 0, 0, time.UTC)
	store := openTestStore(t)
	p := &Persister{store: store, writer: newWriter(store, nil)}
	stats := NewRequestStatistics()
	logger := NewLoggerPlugin(nil, stats, func() bool { return true })
	insert := func(count int, stamp time.Time, prefix string) {
		t.Helper()
		batch := make([]FlatDetail, count)
		for i := range batch {
			id := fmt.Sprintf("%s-%d", prefix, i)
			batch[i] = FlatDetail{Timestamp: stamp, Model: "fixture", RequestID: id, Tokens: tokenStats{TotalTokens: 1}}
			logger.HandleUsage(
				ctx, coreusage.Record{
					RequestedAt: stamp, Model: "fixture", RequestID: id, Detail: coreusage.Detail{TotalTokens: 1},
				},
			)
		}
		if err := p.writer.flush(batch); err != nil {
			t.Fatal(err)
		}
	}
	insert(1000, at, "original")
	for _, source := range []struct {
		name  string
		query func(
			context.Context, time.Time, time.Time, EventFilters, int, int, string, bool,
		) ([]FlatDetail, int, error)
	}{
		{"sqlite", p.QueryEventsContext}, {"memory", stats.QueryEventsContext},
	} {
		for _, field := range []string{"timestamp", "tokens", "model", "latency_ms", "cost"} {
			for _, descending := range []bool{false, true} {
				filters := EventFilters{Snapshot: &EventSnapshot{}, Model: "fixture"}
				for page := 1; page <= 2; page++ {
					events, total, err := source.query(
						ctx, at.Add(-time.Minute), at.Add(time.Minute), filters, page, 500, field, descending,
					)
					if err != nil || total != 1000 || len(events) != 500 {
						t.Fatalf("%s %s page %d: count %d/%d err=%v", source.name, field, page, len(events), total, err)
					}
					for i, event := range events {
						index := (page-1)*500 + i
						if descending {
							index = 999 - index
						}
						if want := fmt.Sprintf("original-%d", index); event.RequestID != want {
							t.Fatalf("%s %s: got %s want %s", source.name, field, event.RequestID, want)
						}
					}
				}
			}
		}
	}
	var disk, memory EventSnapshot
	for page := 1; page <= 2; page++ {
		if page == 2 {
			insert(1, at.Add(-time.Second), "late")
		}
		for _, scope := range []*EventSnapshot{&disk, &memory} {
			query := p.QueryEventsContext
			if scope == &memory {
				query = stats.QueryEventsContext
			}
			rows, total, err := query(
				ctx, at.Add(-time.Hour), at.Add(time.Hour), EventFilters{Snapshot: scope},
				page, 500, "timestamp", false,
			)
			if err != nil || total != 1000 || len(rows) != 500 ||
				rows[499].RequestID != fmt.Sprintf("original-%d", page*500-1) {
				t.Fatalf("late insert moved page %d: count %d/%d err=%v", page, len(rows), total, err)
			}
		}
	}
}

func TestTrimPreviewScopeAndExportInvalidation(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	p := &Persister{store: store, writer: newWriter(store, nil), retention: config.UsageRetention{Days: 30}}
	stamp := time.Now().UTC().Add(-45 * 24 * time.Hour)
	if err := p.writer.flush(
		[]FlatDetail{
			{Timestamp: stamp, Model: "first"}, {Timestamp: stamp, Model: "second"},
			{Timestamp: stamp.Add(31 * 24 * time.Hour), Model: "keep"},
		},
	); err != nil {
		t.Fatal(err)
	}
	preview, err := p.TrimPreview(ctx)
	if err != nil || preview.Days != 30 || preview.FilesCount != 1 ||
		preview.EventCount != 2 || preview.PreviewID == "" {
		t.Fatalf("preview=%+v error=%v", preview, err)
	}
	p.SetRetention(config.UsageRetention{Days: 7})
	p.SetRetention(config.UsageRetention{Days: 30})
	if _, err := p.TrimPreviewed(ctx, preview.PreviewID); !errors.Is(err, ErrTrimPreviewChanged) {
		t.Fatalf("stale preview: %v", err)
	}
	if !p.Record(FlatDetail{Timestamp: stamp, Model: "late"}) {
		t.Fatal("could not queue in-flight event")
	}
	preview, err = p.TrimPreview(ctx)
	if err != nil || preview.EventCount != 2 {
		t.Fatalf("refreshed preview=%+v error=%v", preview, err)
	}
	cutoff, err := time.Parse(time.RFC3339Nano, preview.Cutoff)
	if err != nil {
		t.Fatal(err)
	}
	scope := EventFilters{Snapshot: &EventSnapshot{}}
	query := func(page int) error {
		_, _, err := p.QueryEventsContext(ctx, stamp.Add(-time.Hour), time.Now(), scope, page, 1, "cost", false)
		return err
	}
	if err := query(1); err != nil {
		t.Fatal(err)
	}
	if !p.Record(FlatDetail{Timestamp: cutoff, Model: "on-boundary"}) {
		t.Fatal("could not queue cutoff event")
	}
	p.writer.start(ctx)
	p.writer.Stop()
	if written := p.writer.stats().EventCommitted; written != 2 {
		t.Fatalf("committed %d of 2 queued events", written)
	}
	if deleted, err := p.TrimPreviewed(ctx, preview.PreviewID); err != nil || deleted != 2 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	if err := query(2); !errors.Is(err, ErrEventSnapshotChanged) {
		t.Fatalf("page after trim: %v", err)
	}
	if _, err := p.TrimPreviewed(ctx, preview.PreviewID); !errors.Is(err, ErrTrimPreviewChanged) {
		t.Fatalf("preview reused: %v", err)
	}
	events, total, err := p.QueryEventsContext(
		ctx, stamp.Add(-time.Hour), time.Now(), EventFilters{}, 1, 10, "timestamp", false,
	)
	if err != nil || total != 3 || len(events) != 3 || events[0].Model != "late" ||
		events[1].Model != "on-boundary" || events[2].Model != "keep" {
		t.Fatalf("retained events=%+v total=%d err=%v", events, total, err)
	}
	scope.Snapshot = &EventSnapshot{}
	if err := query(1); err != nil {
		t.Fatal(err)
	}
	p.SetPriceFunc(func(string) (float64, float64, float64, bool) { return 1, 2, 0, true })
	if _, err := p.RecalculateCostsContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := query(2); !errors.Is(err, ErrEventSnapshotChanged) {
		t.Fatalf("page after repricing: %v", err)
	}
}

func TestUsageWriteHealthCoversRefusalAndAsyncFailure(t *testing.T) {
	store := openTestStore(t)
	writer := newWriter(store, nil)
	p := &Persister{store: store, writer: writer, retention: config.UsageRetention{MaxDBSizeMB: 1}}
	p.dbSizeCapped.Store(true)
	if p.Record(FlatDetail{Timestamp: time.Now(), Model: "refused"}) {
		t.Fatal("record accepted at capacity")
	}
	p.dbSizeCapped.Store(false)
	if !p.Record(FlatDetail{Timestamp: time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC), Model: "out-of-range"}) {
		t.Fatal("invalid timestamp was not queued")
	}
	if h := p.WriteHealth(); !h.Failed || h.LastFailure == "" || h.Pending != 1 || h.Rejected != 1 {
		t.Fatalf("before flush: %+v", h)
	}
	writer.start(t.Context())
	writer.Stop()
	if h := p.WriteHealth(); !h.Failed || h.LastFailure == "" || h.Pending != 0 || h.Rejected != 2 {
		t.Fatalf("after flush: %+v", h)
	}
}
