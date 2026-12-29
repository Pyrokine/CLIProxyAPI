package usage

import (
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/modelcatalog"
)

func TestReviewedCostRetainsReceiptAndRefusesStaleScope(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	detail := codexReferenceRecalcDetail()
	seedRepriceEvent(t, store, &detail, defaultConditionalSnapshot())
	beforeCost, receipt := readRepricedEvent(t, store)
	if beforeCost <= 0 || receipt.ReferenceSpeed != "ultrafast" {
		t.Fatalf("invalid seed: %d %+v", beforeCost, receipt)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	catalog := modelcatalog.File{
		Prices: map[string]modelcatalog.Price{
			"fixture-unrelated": {Prompt: 1},
		},
	}
	if err := modelcatalog.Save(path, catalog); err != nil {
		t.Fatal(err)
	}
	p := &Persister{store: store, lifecycleCtx: ctx, priceProvider: BuildModelPriceProvider(path)}
	preview, err := p.PreviewCostRecalculation(ctx, catalog, CostRecalculationScope{})
	if err != nil || preview.ChangedEvents != 1 || preview.DeltaMicro != -beforeCost ||
		preview.AfterMicro != 0 || preview.UnpricedAfter != 1 || preview.UnpricedBefore != 0 {
		t.Fatalf("unexpected preview: %+v, %v", preview, err)
	}
	if _, exists, err := readCostRecalculationTask(ctx, store.db); err != nil || exists {
		t.Fatalf("preview created a task: %v, %v", exists, err)
	}
	if cost, original := readRepricedEvent(t, store); cost != beforeCost || !reflect.DeepEqual(original, receipt) {
		t.Fatal("preview changed derived cost or original receipt")
	}
	if !p.beginCostRecalculation(false) {
		t.Fatal("could not simulate competing task")
	}
	if err := p.StartReviewedCostRecalculation(ctx, preview); !errors.Is(err, ErrCostPreviewBusy) ||
		p.costRecalcPending {
		t.Fatalf("busy confirmation queued or returned %v", err)
	}
	p.finishCostRecalculation(RecalculateCostsResult{}, nil)
	if err := p.StartReviewedCostRecalculation(ctx, preview); err != nil {
		t.Fatal(err)
	}
	waitForCostReview(t, p)
	if cost, original := readRepricedEvent(t, store); cost != 0 || !reflect.DeepEqual(original, receipt) {
		t.Fatal("confirmation changed the original receipt or left the old derived cost")
	}
	task, exists, err := readCostRecalculationTask(ctx, store.db)
	if err != nil || !exists || task.Scope == nil || task.EventIdentity == "" {
		t.Fatalf("missing reviewed scope: %+v, %v", task, err)
	}
	task.Status = "interrupted"
	if err := writeCostRecalculationTask(ctx, store.db, task); err != nil {
		t.Fatal(err)
	}
	pricing := p.pricingSnapshotForRecalculation()
	pricing.revision = "new-prices"
	if _, err := p.prepareCostRecalculationTask(ctx, store, pricing); !errors.Is(err, ErrCostPreviewStale) {
		t.Fatalf("interrupted scope expanded after revision change: %v", err)
	}
	if _, err := store.db.Exec("DELETE FROM events"); err != nil {
		t.Fatal(err)
	}
	_, err = p.prepareCostRecalculationTask(ctx, store, p.pricingSnapshotForRecalculation())
	if !errors.Is(err, ErrCostPreviewStale) {
		t.Fatalf("interrupted scope expanded after cleanup: %v", err)
	}
}

func waitForCostReview(t *testing.T, p *Persister) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if status := p.RecalculateCostsStatus(); !status.Running {
			if status.Status != "ok" {
				t.Fatalf("cost confirmation: %+v", status)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("cost confirmation timed out: %+v", p.RecalculateCostsStatus())
}

func TestReviewedCostBoundsKeepOriginalFiltersAcrossPages(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	from := codexReferenceRecalcDetail().Timestamp
	to := from.Add(time.Hour)
	pricing := defaultConditionalSnapshot()
	seed := func(at time.Time) {
		t.Helper()
		detail := codexReferenceRecalcDetail()
		detail.Timestamp = at
		seedRepriceEvent(t, store, &detail, pricing)
	}
	seed(from.Add(-time.Second))
	seed(from.Add(time.Minute))
	seed(to)
	for i := range repriceEventPageSize {
		seed(from.Add(time.Duration(i) * time.Millisecond))
	}
	last := int64(repriceEventPageSize + 3)
	seed(to.Add(time.Second))
	catalog := modelcatalog.File{Prices: map[string]modelcatalog.Price{"other": {Prompt: 1}}}
	p := &Persister{store: store, lifecycleCtx: ctx}
	for _, model := range []string{"", "models/GPT-6.2-SOL"} {
		scope := CostRecalculationScope{Model: model, From: &from, To: &to}
		task := costRecalculationTask{Scope: &scope, MaxEventID: last + 1}
		if err := task.limitToScope(ctx, store.db); err != nil || task.CursorEventID != 1 || task.MaxEventID != last {
			t.Fatalf("unexpected bounds: %+v, %v", task, err)
		}
		preview, err := p.PreviewCostRecalculation(ctx, catalog, scope)
		if err != nil || preview.MinEventID != 2 || preview.MaxEventID != last ||
			preview.EventCount != repriceEventPageSize+1 || preview.FirstRequest == nil ||
			!preview.FirstRequest.Equal(from) {
			t.Fatalf("paged preview: %+v, %v", preview, err)
		}
		task.CursorEventID = last - 1
		version, err := readCostEventVersion(ctx, store.db, &task)
		if err != nil || version.firstID != 2 || version.count != preview.EventCount || task.CursorEventID != last-1 {
			t.Fatalf("resume verification skipped reviewed events or moved the cursor: %+v, %v", version, err)
		}
	}
	empty, err := p.PreviewCostRecalculation(ctx, catalog, CostRecalculationScope{Model: "missing"})
	if err != nil || empty.EventCount != 0 || empty.MinEventID != 0 || empty.MaxEventID != 0 {
		t.Fatalf("empty scope: %+v, %v", empty, err)
	}
}

func TestReviewedCostRangeValidationAndOverflow(t *testing.T) {
	at := time.Now()
	outside := time.Date(2400, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, scope := range []CostRecalculationScope{
		{From: &at, To: &at}, {To: &outside}, {Model: "models/"},
	} {
		if scope.Valid() {
			t.Fatalf("accepted invalid scope: %+v", scope)
		}
	}
	preview := CostRecalculationPreview{BeforeMicro: math.MaxInt64}
	if err := preview.add(&costRepriceEvent{current: costResult{Micro: 1}}); err == nil {
		t.Fatal("accepted overflowing preview")
	}
}
