package registry

import (
	"slices"
	"time"
)

// ModelCapacity uses zero for an unreported limit, including one missing pool member.
type ModelCapacity struct {
	ContextLength       int `json:"context_length,omitempty"`
	MaxContextLength    int `json:"max_context_length,omitempty"`
	MaxCompletionTokens int `json:"max_completion_tokens,omitempty"`
}

func (c ModelCapacity) Intersect(other ModelCapacity) ModelCapacity {
	return ModelCapacity{
		ContextLength:       min(c.ContextLength, other.ContextLength),
		MaxContextLength:    min(c.MaxContextLength, other.MaxContextLength),
		MaxCompletionTokens: min(c.MaxCompletionTokens, other.MaxCompletionTokens),
	}
}

type ModelTarget struct {
	Name string
	ModelCapacity
}

type ModelRoute struct {
	ModelAvailabilityClient `json:"-"`
	ModelTarget
	RetryAt     time.Time
	UserDefined bool `json:"-"`
	IsCompat    bool `json:"-"`
}

func (r *ModelRegistry) ModelRoutes(modelID string, now time.Time) []ModelRoute {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return r.modelRoutesLocked(modelID, now)
}

func (r *ModelRegistry) modelRoutesLocked(modelID string, now time.Time) []ModelRoute {
	registration := r.models[modelID]
	if registration == nil {
		return nil
	}
	routes := make([]ModelRoute, 0, registration.Count)
	for id, info := range registration.Clients {
		if info == nil {
			continue
		}
		route := ModelRoute{
			ID: id, Provider: r.clientProviders[id],
			CatalogName: info.CatalogName, State: registration.clientState(id, now),
			UserDefined: info.UserDefined, IsCompat: info.IsCompat,
		}
		if block, ok := registration.SuspendedClients[id]; ok && block.active(now) {
			route.RetryAt = block.until
		} else if until := registration.QuotaExceededClients[id]; until.After(now) {
			route.RetryAt = until
		}
		if len(info.AliasTargets) > 0 {
			for _, target := range info.AliasTargets {
				route.ModelTarget = target
				routes = append(routes, route)
			}
			continue
		}
		capacity := ModelCapacity{info.ContextLength, info.MaxContextLength, info.MaxCompletionTokens}
		if capacity.ContextLength <= 0 {
			capacity.ContextLength = max(0, info.MaxContextLength)
		}
		if info.InputTokenLimit > 0 && (capacity.ContextLength <= 0 || info.InputTokenLimit < capacity.ContextLength) {
			capacity.ContextLength = info.InputTokenLimit
		}
		if info.OutputTokenLimit > 0 &&
			(capacity.MaxCompletionTokens <= 0 || info.OutputTokenLimit < capacity.MaxCompletionTokens) {
			capacity.MaxCompletionTokens = info.OutputTokenLimit
		}
		route.ModelTarget = ModelTarget{Name: info.CatalogName, ModelCapacity: capacity}
		if route.Name == "" {
			route.Name = modelID
		}
		routes = append(routes, route)
	}
	return routes
}

// ModelForProviders projects the public entry without changing lookup or execution metadata.
func (r *ModelRegistry) ModelForProviders(
	modelID, format string, providers []string, minimumContext int,
) map[string]any {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return r.modelForProvidersLocked(modelID, format, providers, minimumContext, time.Now())
}

func (r *ModelRegistry) modelForProvidersLocked(
	modelID, format string, providers []string, minimumContext int, now time.Time,
) map[string]any {
	var selected *ModelRoute
	var capacity ModelCapacity
	count := 0
	suspended := false
	for _, route := range r.modelRoutesLocked(modelID, now) {
		if providers != nil && !slices.Contains(providers, route.Provider) {
			continue
		}
		if minimumContext > 0 && max(route.ContextLength, route.MaxContextLength) < minimumContext {
			// Native Codex treats [1m] as a client hint. The selected credential still validates it.
			if route.Provider != "codex" || route.UserDefined || route.IsCompat ||
				route.MaxContextLength > 0 || route.ContextLength <= 0 {
				continue
			}
		}
		if route.State == ModelClientSuspended {
			suspended = true
			continue
		}
		// Keep quota-only models discoverable but never include cooling routes when a ready route exists.
		if selected == nil || route.State > selected.State {
			selected, capacity, count = &route, route.ModelCapacity, 1
		} else if route.State == selected.State {
			capacity = capacity.Intersect(route.ModelCapacity)
			count++
			if route.Provider < selected.Provider || route.Provider == selected.Provider && route.ID < selected.ID {
				selected = &route
			}
		}
	}
	if selected == nil || selected.State == ModelClientQuotaCooldown && suspended {
		return nil
	}
	info := *r.clientModelInfos[selected.ID][modelID]
	if count > 1 || len(info.AliasTargets) > 0 {
		info.ContextLength, info.MaxContextLength = capacity.ContextLength, capacity.MaxContextLength
		info.MaxCompletionTokens = capacity.MaxCompletionTokens
		info.InputTokenLimit, info.OutputTokenLimit = capacity.ContextLength, capacity.MaxCompletionTokens
	}
	model := r.convertModelToMap(&info, format)
	if count > 1 && format == "claude" {
		if capacity.ContextLength <= 0 {
			delete(model, "max_input_tokens")
		}
		if capacity.MaxCompletionTokens <= 0 {
			delete(model, "max_tokens")
		}
	}
	return model
}
