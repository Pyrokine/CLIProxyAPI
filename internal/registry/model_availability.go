package registry

import (
	"slices"
	"sort"
	"strings"
	"time"
)

const modelQuotaCooldownDuration = 5 * time.Minute

// ModelAvailability describes the configured and currently usable runtime clients for one model.
type ModelAvailability struct {
	ModelID              string                    `json:"model_id"`
	Info                 *ModelInfo                `json:"model_info,omitempty"`
	ConfiguredClients    int                       `json:"configured_clients"`
	AvailableClients     int                       `json:"available_clients"`
	QuotaCooldownClients int                       `json:"quota_cooldown_clients"`
	SuspendedClients     int                       `json:"suspended_clients"`
	ConfiguredProviders  []string                  `json:"configured_providers,omitempty"`
	AvailableProviders   []string                  `json:"available_providers,omitempty"`
	PreferredProvider    string                    `json:"preferred_provider,omitempty"`
	Clients              []ModelAvailabilityClient `json:"-"`
}

type modelClientState uint8

const (
	ModelClientSuspended modelClientState = iota
	ModelClientQuotaCooldown
	ModelClientAvailable
)

// ModelAvailabilityClient identifies a credential's registration before public IDs are grouped in the catalog.
type ModelAvailabilityClient struct {
	ID          string
	Provider    string
	CatalogName string
	State       modelClientState
}

type modelAvailabilityState struct {
	availability       ModelAvailability
	modelIDs           []string
	configuredProvider map[string]int
	availableProvider  map[string]int
}

// GetModelAvailabilitySnapshot returns one entry per runtime-registered model.
func (r *ModelRegistry) GetModelAvailabilitySnapshot() []ModelAvailability {
	if r == nil {
		return nil
	}
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	states := make(map[string]*modelAvailabilityState, len(r.models))
	for modelID, registration := range r.models {
		if registration == nil {
			continue
		}
		key := modelAvailabilityKey(modelID)
		if key == "" {
			continue
		}
		state := states[key]
		if state == nil {
			state = &modelAvailabilityState{
				configuredProvider: make(map[string]int),
				availableProvider:  make(map[string]int),
			}
			states[key] = state
		}
		state.modelIDs = append(state.modelIDs, modelID)
	}

	now := time.Now()
	for clientID, modelIDs := range r.clientModels {
		provider := strings.ToLower(strings.TrimSpace(r.clientProviders[clientID]))
		best := make(map[string]ModelAvailabilityClient, len(modelIDs))
		for _, modelID := range modelIDs {
			key := modelAvailabilityKey(modelID)
			registration := r.models[modelID]
			if states[key] == nil || registration == nil {
				continue
			}
			status := registration.clientState(clientID, now)
			// Any available registration keeps the credential available for this normalized model.
			if current, exists := best[key]; exists && current.State >= status {
				continue
			}
			client := ModelAvailabilityClient{ID: clientID, Provider: provider, State: status}
			if info := r.clientModelInfos[clientID][modelID]; info != nil {
				client.CatalogName = info.CatalogName
			}
			best[key] = client
		}

		for key, client := range best {
			state := states[key]
			state.availability.ConfiguredClients++
			if provider != "" {
				state.configuredProvider[provider]++
			}
			switch client.State {
			case ModelClientSuspended:
				state.availability.SuspendedClients++
			case ModelClientQuotaCooldown:
				state.availability.QuotaCooldownClients++
			case ModelClientAvailable:
				state.availability.AvailableClients++
				if provider != "" {
					state.availableProvider[provider]++
				}
			}
			state.availability.Clients = append(state.availability.Clients, client)
		}
	}

	result := make([]ModelAvailability, 0, len(states))
	for key, state := range states {
		availability := state.availability
		availability.ConfiguredProviders = sortedProvidersByCount(state.configuredProvider)
		availability.AvailableProviders = sortedProvidersByCount(state.availableProvider)
		if len(availability.AvailableProviders) > 0 {
			availability.PreferredProvider = availability.AvailableProviders[0]
		} else if len(availability.ConfiguredProviders) > 0 {
			availability.PreferredProvider = availability.ConfiguredProviders[0]
		}

		// Prefer the exact canonical ID for the name, even when its metadata comes from another registration.
		slices.Sort(state.modelIDs)
		availability.ModelID = state.modelIDs[0]
		if slices.Contains(state.modelIDs, key) {
			availability.ModelID = key
		}
		primary := r.models[availability.ModelID]
		info := primary.InfoByProvider[availability.PreferredProvider]
		if info == nil {
			for _, modelID := range state.modelIDs {
				if info = r.models[modelID].InfoByProvider[availability.PreferredProvider]; info != nil {
					break
				}
			}
		}
		if info == nil {
			info = primary.Info
		}
		availability.Info = cloneModelInfo(info)
		result = append(result, availability)
	}
	sort.Slice(
		result, func(i, j int) bool {
			return strings.ToLower(result[i].ModelID) < strings.ToLower(result[j].ModelID)
		},
	)
	return result
}

func modelAvailabilityKey(modelID string) string {
	modelID = strings.TrimSpace(modelID)
	if len(modelID) >= len("models/") && strings.EqualFold(modelID[:len("models/")], "models/") {
		modelID = modelID[len("models/"):]
	}
	return strings.ToLower(strings.TrimSpace(modelID))
}

func sortedProvidersByCount(counts map[string]int) []string {
	providers := make([]string, 0, len(counts))
	for provider, count := range counts {
		if provider != "" && count > 0 {
			providers = append(providers, provider)
		}
	}
	sort.Slice(
		providers, func(i, j int) bool {
			if counts[providers[i]] == counts[providers[j]] {
				return providers[i] < providers[j]
			}
			return counts[providers[i]] > counts[providers[j]]
		},
	)
	return providers
}
