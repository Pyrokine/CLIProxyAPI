package auth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

const quotaReserved = "quota_reserved"

type quotaTarget struct {
	auth     *Auth
	model    string
	snapshot QuotaSchedulingSnapshot
	reserved bool
}

// A file may be replaced before the quota scheduler observes its new credential revision.
type quotaReserveProvider interface {
	ReserveSnapshots(
		provider, model string, indexes []string, floor float64, now time.Time,
	) (map[string]QuotaSchedulingSnapshot, map[string]string)
}

func readQuotaTargets(provider QuotaSchedulingProvider, targets []quotaTarget, floor float64, now time.Time) {
	type scope struct{ provider, model string }
	groups := make(map[scope]map[string][]int)
	for i, target := range targets {
		if target.auth == nil {
			continue
		}
		key := scope{executorKeyFromAuth(target.auth), target.model}
		index := strings.TrimSpace(target.auth.Index)
		if key.provider == "" || index == "" {
			continue
		}
		if groups[key] == nil {
			groups[key] = make(map[string][]int)
		}
		groups[key][index] = append(groups[key][index], i)
	}
	for key, group := range groups {
		indexes := make([]string, 0, len(group))
		for index := range group {
			indexes = append(indexes, index)
		}
		sort.Strings(indexes)
		var snapshots map[string]QuotaSchedulingSnapshot
		var revisions map[string]string
		bound, supportsBinding := provider.(quotaReserveProvider)
		checkBinding := supportsBinding && floor > 0
		if checkBinding {
			snapshots, revisions = bound.ReserveSnapshots(key.provider, key.model, indexes, floor, now)
		} else if provider != nil {
			snapshots = provider.Snapshots(key.provider, key.model, indexes)
		}
		for index, positions := range group {
			snapshot := snapshots[index]
			expired := floor > 0 && snapshot.ResetAt != nil && !snapshot.ResetAt.After(now)
			if snapshot.Status == QuotaSchedulingStatusFresh && (expired || math.IsNaN(snapshot.Headroom) ||
				snapshot.Headroom < 0 || snapshot.Headroom > 1) {
				snapshot.Status = QuotaSchedulingStatusStale
			}
			for _, i := range positions {
				target := &targets[i]
				if checkBinding && (revisions[index] == "" || revisions[index] != target.auth.quotaPersistedRevision) {
					continue
				}
				target.snapshot = snapshot
				target.reserved = floor > 0 && snapshot.Status == QuotaSchedulingStatusFresh &&
					snapshot.Headroom <= floor
			}
		}
	}
}

type quotaReservation struct {
	snapshot   QuotaSchedulingSnapshot
	generation uint64
	percent    int
}

// A decision lives for one pick. A later pick always reads current quota, even for a sticky session.
type quotaReserve map[string]quotaReservation
type quotaReserveKey struct{}

func quotaReserveFromContext(ctx context.Context) quotaReserve {
	if ctx == nil {
		return nil
	}
	reserve, _ := ctx.Value(quotaReserveKey{}).(quotaReserve)
	return reserve
}

func (r quotaReserve) withContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, quotaReserveKey{}, r)
}

func (r quotaReserve) allows(a *Auth) bool {
	entry, known := r[a.ID]
	return !known || entry.percent == 0 && entry.generation == a.credentialGeneration
}

func (m *Manager) quotaReservePercent() int {
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	if cfg == nil || m.scheduler == nil || cfg.Routing.QuotaReservePercent < 1 || cfg.Routing.QuotaReservePercent > 99 {
		return 0
	}
	return cfg.Routing.QuotaReservePercent
}

func (m *Manager) readQuotaReserve(targets []quotaTarget, percent int, now time.Time) {
	// The provider may report either the remaining fraction or one minus the used fraction.
	floor := max(float64(percent)/100, 1-float64(100-percent)/100)
	m.scheduler.mu.Lock()
	provider := m.scheduler.quotaProvider
	m.scheduler.mu.Unlock()
	readQuotaTargets(provider, targets, floor, now)
}

func (m *Manager) applyQuotaReserve(
	candidates []*Auth, selector Selector, model string, providers []string, opts core.Options,
) (quotaReserve, []*Auth, error) {
	percent := m.quotaReservePercent()
	if percent == 0 || len(candidates) == 0 {
		return nil, candidates, nil
	}
	now := time.Now()
	strategy := selectorStrategy(selector)
	targets := m.quotaReserveTargets(candidates, strategy, model, now)
	if len(targets) == 0 {
		return nil, candidates, nil
	}
	m.readQuotaReserve(targets, percent, now)
	reserve := make(quotaReserve, len(candidates))
	for _, target := range targets {
		id := target.auth.ID
		previous, exists := reserve[id]
		// A model alias pool remains usable while at least one of its targets is eligible.
		if exists && (previous.percent == 0 ||
			target.reserved && !earlierQuotaReset(target.snapshot.ResetAt, previous.snapshot.ResetAt)) {
			continue
		}
		entry := quotaReservation{snapshot: target.snapshot, generation: target.auth.credentialGeneration}
		if target.reserved {
			entry.percent = percent
		}
		reserve[id] = entry
	}
	var earliest *time.Time
	available := candidates[:0]
	excluded := 0
	for _, a := range candidates {
		entry := reserve[a.ID]
		if entry.percent == 0 {
			available = append(available, a)
			continue
		}
		excluded++
		if earlierQuotaReset(entry.snapshot.ResetAt, earliest) {
			earliest = entry.snapshot.ResetAt
		}
		recordRouteDecisionCandidateExclusion(opts, a, quotaReserved)
		event := core.RouteTraceEvent{
			Provider: executorKeyFromAuth(a), Model: model, Action: "candidate.excluded", Reason: quotaReserved,
		}
		if entry.snapshot.ResetAt != nil {
			event.RetryAfterMS = entry.snapshot.ResetAt.Sub(now).Milliseconds()
		}
		publishAuthRouteTraceEvent(opts, a, event)
	}
	if excluded == len(reserve) {
		publishObservedRouteDecision(opts, providers, model, strategy, nil, "", "")
		return reserve, available, newQuotaReservedError(percent, earliest)
	}
	return reserve, available, nil
}

func (m *Manager) quotaReserveTargets(
	candidates []*Auth, strategy schedulerStrategy, model string, now time.Time,
) []quotaTarget {
	targets := make([]quotaTarget, 0, len(candidates))
	for _, a := range candidates {
		if schedulerStrategyUsesWeights(strategy) && authWeight(a) <= 0 {
			continue
		}
		for _, alias := range m.executionModelAliases(a, rewriteModelForAuth(model, a)) {
			target := alias.UpstreamModel
			if blocked, _, _ := isAuthBlockedForModel(a, stateModelForExecution(a, model, target), now); blocked {
				continue
			}
			if thinking.HasContext1MTag(model) && !m.executionModelSupportsContext1M(a, model, target) {
				continue
			}
			targets = append(targets, quotaTarget{auth: a, model: canonicalModelKey(target)})
		}
	}
	return targets
}

func earlierQuotaReset(at, previous *time.Time) bool {
	return at != nil && (previous == nil || at.Before(*previous))
}

func newQuotaReservedError(percent int, reset *time.Time) error {
	message := fmt.Sprintf("All eligible accounts have %d%% or less quota remaining", percent)
	var retryAt string
	var wait time.Duration
	if reset != nil {
		stamp := reset.UTC().Format(time.RFC3339Nano)
		message += "; next known reset: " + stamp
		retryAt = fmt.Sprintf(`,"retry_at":%q`, stamp)
		wait = max(time.Until(*reset), 0)
	}
	body := fmt.Sprintf(
		`{"error":{"type":"rate_limit_error","code":%q,"message":%q%s}}`,
		quotaReserved,
		message,
		retryAt,
	)
	rejection := newSchedulerRejectionError(
		quotaReserved, message, pluginapi.SchedulerPickResponse{
			RejectHTTPStatus: http.StatusTooManyRequests, RejectBody: []byte(body),
		},
	)
	rejection.retryAfter = wait
	return rejection
}

func isQuotaReservedError(err error) bool {
	rejection, ok := errors.AsType[*schedulerRejectionError](err)
	return ok && rejection.base.Code == quotaReserved
}

func (m *Manager) checkExecutionQuota(a *Auth, target string) error {
	percent := m.quotaReservePercent()
	if percent == 0 {
		return nil
	}
	targets := []quotaTarget{{auth: a, model: canonicalModelKey(target)}}
	m.readQuotaReserve(targets, percent, time.Now())
	if targets[0].reserved {
		return newQuotaReservedError(percent, targets[0].snapshot.ResetAt)
	}
	return nil
}

func (m *Manager) previewQuotaReserve(ids []string, candidates []RouteCandidate, now time.Time) {
	percent := m.quotaReservePercent()
	if percent == 0 {
		return
	}
	targets := make([]quotaTarget, 0, len(ids))
	positions := make([]int, 0, len(ids))
	m.scheduler.mu.Lock()
	for i, id := range ids {
		if candidates[i].Reason != "" {
			continue
		}
		_, meta := m.scheduler.scheduledAuthMetaLocked(id)
		if meta == nil || meta.providerKey != candidates[i].Provider {
			continue
		}
		if schedulerStrategyUsesWeights(m.scheduler.strategy) && meta.weight <= 0 {
			candidates[i].Reason = "weight_non_positive"
			continue
		}
		target := rewriteModelForAuth(candidates[i].Target, meta.auth)
		targets = append(targets, quotaTarget{auth: meta.auth, model: canonicalModelKey(target)})
		positions = append(positions, i)
	}
	m.scheduler.mu.Unlock()
	m.readQuotaReserve(targets, percent, now)
	for i, target := range targets {
		if !target.reserved {
			continue
		}
		candidate := &candidates[positions[i]]
		candidate.Reason = quotaReserved
		if target.snapshot.ResetAt != nil {
			candidate.RetryAt = *target.snapshot.ResetAt
		}
	}
}
