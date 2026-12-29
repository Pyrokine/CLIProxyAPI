package usage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/modelcatalog"
)

var (
	ErrCostPreviewStale = errors.New("usage: prices or historical requests changed; preview again")
	ErrCostPreviewBusy  = errors.New("usage: cost recalculation already running")
)

// CostRecalculationScope includes From and excludes To. An empty Model selects all models.
type CostRecalculationScope struct {
	Model string     `json:"model,omitempty"`
	From  *time.Time `json:"from,omitempty"`
	To    *time.Time `json:"to,omitempty"`
}

func (s CostRecalculationScope) Valid() bool {
	for _, at := range []*time.Time{s.From, s.To} {
		if at != nil && !time.Unix(0, at.UnixNano()).Equal(*at) {
			return false
		}
	}
	return (s.From == nil || s.To == nil || s.From.Before(*s.To)) && (s.Model == "" || modelPriceKey(s.Model) != "")
}

type CostRecalculationPreview struct {
	Scope          CostRecalculationScope `json:"scope"`
	PriceRevision  string                 `json:"price_revision"`
	Revision       string                 `json:"revision"`
	MinEventID     int64                  `json:"min_event_id,string"`
	MaxEventID     int64                  `json:"max_event_id,string"`
	FirstRequest   *time.Time             `json:"first_request,omitempty"`
	LastRequest    *time.Time             `json:"last_request,omitempty"`
	EventCount     int64                  `json:"event_count"`
	ChangedEvents  int64                  `json:"changed_events"`
	BeforeMicro    int64                  `json:"before_micro,string"`
	AfterMicro     int64                  `json:"after_micro,string"`
	DeltaMicro     int64                  `json:"delta_micro,string"`
	UnpricedBefore int64                  `json:"unpriced_before"`
	UnpricedAfter  int64                  `json:"unpriced_after"`
	PartialBefore  int64                  `json:"partial_before"`
	PartialAfter   int64                  `json:"partial_after"`
}

func (task *costRecalculationTask) eventFilter() (string, []any) {
	where := "e.id > ? AND e.id <= ?"
	args := []any{task.CursorEventID, task.MaxEventID}
	if scope := task.Scope; scope != nil {
		if scope.From != nil {
			where += " AND e.ts_ns >= ?"
			args = append(args, scope.From.UnixNano())
		}
		if scope.To != nil {
			where += " AND e.ts_ns < ?"
			args = append(args, scope.To.UnixNano())
		}
		if scope.Model != "" {
			where += " AND e.model_id IN (SELECT id FROM dim_model WHERE lower(trim(name)) IN (?, ?))"
			name := modelPriceKey(scope.Model)
			args = append(args, name, "models/"+name)
		}
	}
	return where, args
}

// 先从覆盖索引取得匹配记录的 ID 范围，再按 ID 分页，时间乱序时仍逐条应用原筛选条件
func (task *costRecalculationTask) limitToScope(ctx context.Context, db costTaskQueryer) error {
	scope := task.Scope
	if scope == nil || (scope.From == nil && scope.To == nil && scope.Model == "") {
		return nil
	}
	index := "idx_events_ts_ns"
	if scope.Model != "" {
		index = "idx_events_model_ts_ns"
	}
	where, args := task.eventFilter()
	return db.QueryRowContext(
		ctx,
		`SELECT COALESCE(MIN(e.id) - 1, 0), COALESCE(MAX(e.id), 0)
		 FROM events e INDEXED BY `+index+` WHERE `+where, args...,
	).Scan(&task.CursorEventID, &task.MaxEventID)
}

// The immutable identity survives changes made by a resumed task. The preview
// also binds the current derived prices, which may change between reviews.
type costEventVersion struct {
	events  hash.Hash
	costs   hash.Hash
	count   int64
	firstID int64
}

func newCostEventVersion() costEventVersion {
	return costEventVersion{events: sha256.New(), costs: sha256.New()}
}

func (v *costEventVersion) add(event *costRepriceEvent) {
	if v.count == 0 {
		v.firstID = event.id
	}
	// The import fingerprint omits cache splits, request metadata and the original receipt.
	_, _ = fmt.Fprintf(
		v.events, "%d/%d/%x/%d/%d/%d:%s/%d:%s\n", event.id, event.tsNs, event.fingerprint,
		event.tokens.CacheReadTokens, event.tokens.CacheWriteTokens,
		len(event.metadata.String), event.metadata.String, len(event.receiptRaw.String), event.receiptRaw.String,
	)
	_, _ = fmt.Fprintf(v.costs, "%d/%s/%q\n", event.current.Micro, event.current.Status, event.current.Reason)
	v.count++
}

func (v *costEventVersion) identity() string {
	return fmt.Sprintf("%x", v.events.Sum(nil))
}

func (v *costEventVersion) revision(preview CostRecalculationPreview) (string, error) {
	preview.Revision = ""
	digest := sha256.New()
	_, _ = digest.Write(v.events.Sum(nil))
	_, _ = digest.Write(v.costs.Sum(nil))
	if err := json.NewEncoder(digest).Encode(preview); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", digest.Sum(nil)), nil
}

func readCostEventVersion(ctx context.Context, query dbQueryer, task *costRecalculationTask) (costEventVersion, error) {
	version := newCostEventVersion()
	boundary := *task
	boundary.CursorEventID = 0
	if err := boundary.limitToScope(ctx, query); err != nil {
		return version, err
	}
	where, args := boundary.eventFilter()
	rows, err := query.QueryContext(
		ctx, `SELECT e.id, e.ts_ns, e.fingerprint, e.cost_micro, e.cost_status,
		e.cost_reason, e.cache_read_tokens, e.cache_write_tokens, e.metadata, e.pricing_receipt
		FROM events e NOT INDEXED WHERE `+where+` ORDER BY e.id`, args...,
	)
	if err != nil {
		return version, err
	}
	defer func() { _ = rows.Close() }()
	var event costRepriceEvent
	for rows.Next() {
		if err = rows.Scan(
			&event.id, &event.tsNs, &event.fingerprint,
			&event.current.Micro, &event.current.Status, &event.current.Reason, &event.tokens.CacheReadTokens,
			&event.tokens.CacheWriteTokens, &event.metadata, &event.receiptRaw,
		); err != nil {
			return version, err
		}
		version.add(&event)
	}
	return version, rows.Err()
}

func (preview *CostRecalculationPreview) add(event *costRepriceEvent) error {
	at := time.Unix(0, event.tsNs).UTC()
	preview.MaxEventID = event.id
	if preview.FirstRequest == nil || at.Before(*preview.FirstRequest) {
		preview.FirstRequest = &at
	}
	if preview.LastRequest == nil || at.After(*preview.LastRequest) {
		preview.LastRequest = &at
	}
	preview.EventCount++
	if event.current != event.updated {
		preview.ChangedEvents++
	}
	for i, result := range []costResult{event.current, event.updated} {
		amount, unpriced, partial := &preview.BeforeMicro, &preview.UnpricedBefore, &preview.PartialBefore
		if i == 1 {
			amount, unpriced, partial = &preview.AfterMicro, &preview.UnpricedAfter, &preview.PartialAfter
		}
		total, ok := checkedAddInt64(*amount, result.Micro)
		if !ok || result.Micro < 0 {
			return errors.New("usage: invalid preview amount")
		}
		*amount = total
		switch result.Status {
		case CostStatusUnpriced:
			*unpriced++
		case costStatusPartial:
			*partial++
		}
	}
	return nil
}

// PreviewCostRecalculation reads bounded pages using the same receipt and rate
// evaluation as the writer. It never prepares a task or repairs usage buckets.
func (p *Persister) PreviewCostRecalculation(
	parent context.Context, catalog modelcatalog.File,
	scope CostRecalculationScope,
) (CostRecalculationPreview, error) {
	var preview CostRecalculationPreview
	if !scope.Valid() {
		return preview, errors.New("usage: invalid preview range")
	}
	pricing := pricingSnapshot{
		detailedPriceFn: detailedPriceFuncFromCatalog(catalog), revision: catalogPriceRevision(catalog),
	}
	if pricing.detailedPriceFn == nil || pricing.revision == "" {
		return preview, errors.New("usage: no model prices configured")
	}
	if p.costRecalcRunning.Load() {
		return preview, ErrCostPreviewBusy
	}
	ctx, cancel := p.maintenanceContext(parent, 10*time.Minute)
	defer cancel()
	unlock, err := p.acquireMaintenance(ctx)
	if err != nil {
		return preview, err
	}
	defer unlock()
	p.mu.RLock()
	s := p.store
	p.mu.RUnlock()
	if s == nil || s.db == nil {
		return preview, errors.New("usage: store not initialized")
	}
	preview.Scope = scope
	preview.PriceRevision = pricing.revision
	task := costRecalculationTask{Scope: &scope}
	if err = s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM events").Scan(&task.MaxEventID); err != nil {
		return preview, err
	}
	if err = task.limitToScope(ctx, s.db); err != nil {
		return preview, err
	}
	version := newCostEventVersion()
	for task.CursorEventID < task.MaxEventID {
		batch, err := readCostRecalculationPage(ctx, s.db, pricing, &task)
		if err != nil {
			return preview, err
		}
		for i := range batch {
			version.add(&batch[i])
			if err := preview.add(&batch[i]); err != nil {
				return preview, err
			}
		}
		if len(batch) < repriceEventPageSize {
			break
		}
		task.CursorEventID = preview.MaxEventID
	}
	preview.MinEventID = version.firstID
	preview.DeltaMicro = preview.AfterMicro - preview.BeforeMicro
	preview.Revision, err = version.revision(preview)
	return preview, err
}

// StartReviewedCostRecalculation never queues a wider second pass. New requests
// beyond the reviewed event boundary stay at their original derived costs.
func (p *Persister) StartReviewedCostRecalculation(parent context.Context, preview CostRecalculationPreview) error {
	if !preview.Scope.Valid() || preview.MaxEventID <= 0 || preview.EventCount <= 0 ||
		strings.TrimSpace(preview.Revision) == "" {
		return ErrCostPreviewStale
	}
	if p.costRecalcRunning.Load() {
		return ErrCostPreviewBusy
	}
	ctx, cancel := p.maintenanceContext(parent, 2*time.Minute)
	defer cancel()
	unlock, err := p.acquireMaintenance(ctx)
	if err != nil {
		return err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			unlock()
		}
	}()
	p.mu.RLock()
	s, lifecycle := p.store, p.lifecycleCtx
	p.mu.RUnlock()
	if s == nil || s.db == nil {
		return errors.New("usage: store not initialized")
	}
	if lifecycle == nil {
		lifecycle = context.Background()
	}
	task := costRecalculationTask{
		Scope: &preview.Scope, MaxEventID: preview.MaxEventID, EventCount: preview.EventCount,
		PriceRevision: preview.PriceRevision, Phase: "repricing", Status: "running",
	}
	version, err := readCostEventVersion(ctx, s.db, &task)
	if err != nil {
		return err
	}
	revision, err := version.revision(preview)
	if err != nil {
		return err
	}
	pricing := p.pricingSnapshotForRecalculation()
	if version.count != preview.EventCount || version.firstID != preview.MinEventID || revision != preview.Revision ||
		pricing.revision == "" || pricing.revision != preview.PriceRevision {
		return ErrCostPreviewStale
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if !p.beginCostRecalculation(false) {
		return ErrCostPreviewBusy
	}
	task.CursorEventID = version.firstID - 1
	task.StartedAt = costTaskNow()
	task.UpdatedAt = task.StartedAt
	task.ID = fmt.Sprintf("%s-%d", task.StartedAt, task.EventCount)
	task.EventIdentity = version.identity()
	handedOff = true
	go func() {
		jobCtx, stop := p.maintenanceContext(lifecycle, 0)
		defer stop()
		var result RecalculateCostsResult
		err := retryCostRecalculationOperation(
			jobCtx, "reviewed cost recalculation", func() error {
				if err := ensureCostRecalculationBuckets(jobCtx, s); err != nil {
					return err
				}
				return writeCostRecalculationTask(jobCtx, s.db, task)
			},
		)
		if err == nil {
			result, err = p.runCostTask(jobCtx, s, pricing, task)
		}
		unlock()
		if p.finishCostRecalculation(result, err) {
			_, _ = p.runCostRecalculations(lifecycle)
		}
	}()
	return nil
}
