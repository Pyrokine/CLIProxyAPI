package auth

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
)

type RouteCandidate struct {
	Provider string    `json:"provider"`
	Target   string    `json:"target"`
	Priority int       `json:"priority"`
	Weight   int64     `json:"weight,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	RetryAt  time.Time `json:"retry_at,omitzero"`
	registry.ModelCapacity
}

type RoutePreview struct {
	Strategy   string                  `json:"strategy,omitempty"`
	External   bool                    `json:"external"`
	Candidates []RouteCandidate        `json:"candidates"`
	Capacity   *registry.ModelCapacity `json:"capacity,omitempty"`
}

// PreviewRoute reads published model and scheduling state. It never selects an auth or opens a model shard.
func (m *Manager) PreviewRoute(
	identity, model, registryID string, providers []string, now time.Time,
) RoutePreview {
	preview := RoutePreview{Candidates: []RouteCandidate{}}
	if m == nil || m.HomeEnabled() {
		preview.External = m.HomeEnabled()
		return preview
	}
	routes := registry.GetGlobalRegistry().ModelRoutes(registryID, now)
	sort.SliceStable(
		routes, func(i, j int) bool {
			if routes[i].Provider != routes[j].Provider {
				return routes[i].Provider < routes[j].Provider
			}
			return routes[i].ID < routes[j].ID
		},
	)
	m.mu.RLock()
	strategy := selectorStrategy(m.selector)
	preview.Strategy = schedulerStrategyName(strategy)
	plugin := m.pluginScheduler
	ids := make([]string, 0, len(routes))
	for _, route := range routes {
		current := m.auths[route.ID]
		if current != nil && !current.allowsRelayOwner(identity) {
			continue
		}
		candidate := RouteCandidate{Provider: route.Provider, Target: route.Name, ModelCapacity: route.ModelCapacity}
		switch {
		case !slices.Contains(providers, route.Provider):
			candidate.Reason = "provider_not_allowed"
		case current == nil || executorKeyFromAuth(current) != route.Provider:
			candidate.Reason = "credential_missing"
		case current.Disabled || current.Status == StatusDisabled:
			candidate.Reason = "disabled"
		case m.executors[route.Provider] == nil:
			candidate.Reason = "executor_missing"
		default:
			candidate.Reason, candidate.RetryAt = previewRouteBlock(current, model, route, now)
		}
		ids = append(ids, route.ID)
		preview.Candidates = append(preview.Candidates, candidate)
	}
	m.mu.RUnlock()
	preview.External = strategy == schedulerStrategyCustom || pluginSchedulerActive(plugin)
	if m.scheduler != nil {
		m.scheduler.previewCandidates(ids, registryID, preview.Candidates, now)
		m.previewQuotaReserve(ids, preview.Candidates, now)
	}
	for _, candidate := range preview.Candidates {
		if candidate.Reason != "" {
			continue
		}
		if preview.Capacity == nil {
			preview.Capacity = new(candidate.ModelCapacity)
		} else {
			*preview.Capacity = preview.Capacity.Intersect(candidate.ModelCapacity)
		}
	}
	return preview
}

func previewRouteBlock(a *Auth, model string, route registry.ModelRoute, now time.Time) (string, time.Time) {
	// Credential validation is already projected into the registry. Reuse the model/credential cooldown rules
	// with scheduling fields only, so evaluating a preview cannot parse tokens or load account material.
	state := &Auth{
		Provider: a.Provider, Prefix: a.Prefix, Status: a.Status, StatusMessage: a.StatusMessage,
		Unavailable: a.Unavailable, NextRetryAfter: a.NextRetryAfter, NextRefreshAfter: a.NextRefreshAfter,
		Quota: a.Quota, ModelStates: a.ModelStates, StateEffectScope: a.StateEffectScope,
		ResetAuthority: a.ResetAuthority, LastError: a.LastError, refreshTokenExpired: a.refreshTokenExpired,
	}
	if thinking.HasContext1MTag(model) {
		kind := normalizeAuthKind(a.Attributes[AttributeAuthKind])
		if kind == "" {
			kind = authMetadataString(a, AttributeAuthKind)
		}
		state.Attributes = map[string]string{
			AttributeAuthKind:             kind,
			"plan_type":                   a.Attributes["plan_type"],
			"base_url":                    a.Attributes["base_url"],
			homeUpstreamModelAttributeKey: a.Attributes[homeUpstreamModelAttributeKey],
		}
		if !modelAcceptsContext1MTag(
			state, &registry.ModelInfo{
				ID: route.Name, ContextLength: route.ContextLength, MaxContextLength: route.MaxContextLength,
				UserDefined: route.UserDefined, IsCompat: route.IsCompat,
			},
		) {
			return "context_1m_unsupported", time.Time{}
		}
	}
	target := stateModelForExecution(state, model, route.Name)
	blocked, reason, until := isAuthBlockedForModel(state, target, now)
	switch {
	case reason == blockReasonDisabled:
		return "disabled", time.Time{}
	case reason == blockReasonCooldown || route.State == registry.ModelClientQuotaCooldown:
		if route.RetryAt.After(until) {
			until = route.RetryAt
		}
		return "quota", until
	case blocked && until.After(now):
		return "cooldown", until
	case route.State == registry.ModelClientSuspended && route.RetryAt.After(now):
		return "cooldown", route.RetryAt
	case blocked || route.State == registry.ModelClientSuspended:
		return "unavailable", time.Time{}
	}
	return "", time.Time{}
}

func (s *authScheduler) previewCandidates(ids []string, model string, candidates []RouteCandidate, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, id := range ids {
		p, meta := s.scheduledAuthMetaLocked(id)
		candidate := &candidates[i]
		if meta == nil || meta.providerKey != candidate.Provider {
			if candidate.Reason == "" {
				candidate.Reason = "scheduler_unknown"
			}
			continue
		}
		candidate.Priority, candidate.Weight = meta.priority, meta.weight
		shard := p.modelShards[strings.TrimSpace(model)]
		if shard == nil || candidate.Reason != "" {
			continue
		}
		entry := shard.entries[id]
		if entry == nil || entry.state == scheduledStateReady ||
			!entry.nextRetryAt.IsZero() && !entry.nextRetryAt.After(now) {
			continue
		}
		candidate.RetryAt = entry.nextRetryAt
		switch {
		case entry.state == scheduledStateDisabled:
			candidate.Reason = "disabled"
		case entry.state == scheduledStateCooldown:
			candidate.Reason = "quota"
		case entry.nextRetryAt.After(now):
			candidate.Reason = "cooldown"
		default:
			candidate.Reason = "unavailable"
		}
	}
}
