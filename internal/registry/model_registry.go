// Package registry provides centralized model management for all AI service providers.
// It implements a dynamic model registry with reference counting to track active clients
// and automatically hide models when no clients are available or when quota is exceeded.
package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	log "github.com/sirupsen/logrus"
)

const OpenAIImageModelType = "openai-image"

const (
	defaultClaudeMaxInputTokens  = 200000
	defaultClaudeMaxOutputTokens = 64000
)

// NativeCapabilities contains tri-state native capability metadata from the catalog.
type NativeCapabilities struct {
	// WebSearch reports explicit per-model support for native web search.
	// nil means the catalog has not established support either way.
	WebSearch *bool `json:"web_search,omitempty"`
	// ToolSearch reports negotiated native tool search support; nil means unknown.
	ToolSearch *bool `json:"tool_search,omitempty"`
}

// ClaudeSupportsNativeToolSearch requires a known Anthropic wire model ID.
func ClaudeSupportsNativeToolSearch(model string) bool {
	switch strings.TrimSpace(model) {
	case "claude-haiku-4-5", "claude-haiku-4-5-20251001", "claude-haiku-5-5",
		"claude-sonnet-4-5", "claude-sonnet-4-5-20250929", "claude-sonnet-4-6", "claude-sonnet-5", "claude-sonnet-5-5",
		"claude-opus-4-5", "claude-opus-4-5-20251101", "claude-opus-4-6", "claude-opus-4-7", "claude-opus-4-8",
		"claude-opus-5", "claude-opus-5-5", "claude-fable-5", "claude-fable-5-1", "claude-fable-5-2",
		"claude-mythos-5", "claude-mythos-5-1", "claude-mythos-5-2":
		return true
	default:
		return false
	}
}

// ModelInfo represents information about an available model
type ModelInfo struct {
	// ID is the unique identifier for the model
	ID string `json:"id"`
	// Object type for the model (typically "model")
	Object string `json:"object"`
	// Created timestamp when the model was created
	Created int64 `json:"created"`
	// OwnedBy indicates the organization that owns the model
	OwnedBy string `json:"owned_by"`
	// Type indicates the model type (e.g., "claude", "gemini", "openai")
	Type string `json:"type"`
	// DisplayName is the human-readable name for the model
	DisplayName string `json:"display_name,omitempty"`
	// CatalogName is the backend model catalog entry controlling this model when ID is an exposed alias.
	CatalogName string `json:"-"`
	// ExplicitThinking indicates thinking/reasoning configuration was explicitly configured for this model.
	ExplicitThinking bool `json:"-"`
	// ExplicitInputModalities indicates input modalities were explicitly configured for this model.
	ExplicitInputModalities bool `json:"-"`
	// Name is used for Gemini-style model names
	Name string `json:"name,omitempty"`
	// Version is the model version
	Version string `json:"version,omitempty"`
	// Description provides detailed information about the model
	Description string `json:"description,omitempty"`
	// InputTokenLimit is the maximum input token limit
	InputTokenLimit int `json:"inputTokenLimit,omitempty"`
	// OutputTokenLimit is the maximum output token limit
	OutputTokenLimit int `json:"outputTokenLimit,omitempty"`
	// SupportedGenerationMethods lists supported generation methods
	SupportedGenerationMethods []string `json:"supportedGenerationMethods,omitempty"`
	// ContextLength is the context window size
	ContextLength int `json:"context_length,omitempty"`
	// MaxContextLength is an explicit per-model context window override from configuration.
	MaxContextLength int `json:"-"`
	// MaxCompletionTokens is the maximum completion tokens
	MaxCompletionTokens int `json:"max_completion_tokens,omitempty"`
	// SupportedParameters lists supported parameters
	SupportedParameters []string `json:"supported_parameters,omitempty"`
	// SupportedInputModalities lists supported input modalities (e.g., TEXT, IMAGE, VIDEO, AUDIO)
	SupportedInputModalities []string `json:"supportedInputModalities,omitempty"`
	// SupportedOutputModalities lists supported output modalities (e.g., TEXT, IMAGE)
	SupportedOutputModalities []string `json:"supportedOutputModalities,omitempty"`
	// SupportsWebSearch indicates this Antigravity model can execute native googleSearch.
	SupportsWebSearch bool `json:"supports_web_search,omitempty"`

	// SupportConfigurationUpdate reports internal support for configuration_update.
	SupportConfigurationUpdate bool `json:"-"`

	// NativeCapabilities holds explicit per-model capabilities from catalog or discovery.
	// Unlike SupportsWebSearch, nil preserves the absence of capability evidence.
	NativeCapabilities *NativeCapabilities `json:"-"`

	// CopilotRoute is scoped to the credential that discovered this model.
	CopilotRoute *CopilotRoute `json:"-"`

	// Thinking holds provider-specific reasoning/thinking capabilities.
	Thinking *ThinkingSupport `json:"thinking,omitempty"`

	// IsCompat enables compatibility-only request translation for configured API-key models.
	IsCompat bool `json:"-"`

	// Config holds model-specific runtime overrides loaded from models.json.
	Config *ModelConfig `json:"config,omitempty"`

	// UserDefined indicates this model was defined through config file's models[]
	// array (e.g., openai-compatibility.*.models[], *-api-key.models[]).
	// UserDefined models have thinking configuration passed through without validation.
	UserDefined bool `json:"-"`
}

// ThinkingSupport describes a model family's supported internal reasoning budget range.
// Values are interpreted in provider-native token units.
type ThinkingSupport struct {
	// Min is the minimum allowed thinking budget (inclusive).
	Min int `json:"min,omitempty" yaml:"min,omitempty"`
	// Max is the maximum allowed thinking budget (inclusive).
	Max int `json:"max,omitempty" yaml:"max,omitempty"`
	// ZeroAllowed indicates whether 0 is a valid value (to disable thinking).
	ZeroAllowed bool `json:"zero_allowed,omitempty" yaml:"zero-allowed,omitempty"`
	// DynamicAllowed indicates whether -1 is a valid value (dynamic thinking budget).
	DynamicAllowed bool `json:"dynamic_allowed,omitempty" yaml:"dynamic-allowed,omitempty"`
	// DisableType selects the native Claude thinking type for an explicit off request.
	DisableType string `json:"disable_type,omitempty" yaml:"disable-type,omitempty"`
	// Levels defines discrete reasoning effort levels (e.g., "low", "medium", "high").
	// When set, the model uses level-based reasoning instead of token budgets.
	Levels []string `json:"levels,omitempty" yaml:"levels,omitempty"`
}

// ModelConfig 保存模型的运行时覆盖配置
type ModelConfig struct {
	// OverrideHeader forces upstream request headers when non-empty.
	// Keys are header names; values replace any existing header.
	OverrideHeader map[string]string `json:"override_header,omitempty"`
}

// UnmarshalJSON loads internal native capability metadata without exposing it
// through ModelInfo's normal JSON serialization.
func (m *ModelInfo) UnmarshalJSON(data []byte) error {
	type modelInfoAlias ModelInfo
	aux := struct {
		*modelInfoAlias
		NativeCapabilities         *NativeCapabilities `json:"native_capabilities"`
		SupportConfigurationUpdate bool                `json:"support_configuration_update"`
	}{modelInfoAlias: (*modelInfoAlias)(m)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	m.NativeCapabilities = aux.NativeCapabilities
	m.SupportConfigurationUpdate = aux.SupportConfigurationUpdate
	return nil
}

// modelRegistration tracks a model's availability
type modelRegistration struct {
	// Info contains the model metadata
	Info *ModelInfo
	// InfoByProvider maps provider identifiers to specific ModelInfo to support differing capabilities.
	InfoByProvider map[string]*ModelInfo
	// Count is the number of active clients that can provide this model
	Count int
	// LastUpdated tracks when this registration was last modified
	LastUpdated time.Time
	// QuotaExceededClients records each quota cooldown deadline.
	QuotaExceededClients map[string]time.Time
	// Providers tracks available clients grouped by provider identifier.
	Providers        map[string]int
	SuspendedClients map[string]modelSuspension
}

type modelSuspension struct {
	reason string
	until  time.Time
}

func (s modelSuspension) active(now time.Time) bool {
	return s.until.IsZero() || s.until.After(now)
}

// ClientModelProjection describes the desired availability state for one client model.
type ClientModelProjection struct {
	ModelID       string
	Suspended     bool
	SuspendReason string
	SuspendUntil  time.Time
	QuotaExceeded bool
}

// modelRegistryHook provides optional callbacks for external integrations to track model list changes.
// Hook implementations must be non-blocking and resilient; calls are executed asynchronously and panics are recovered.
type modelRegistryHook interface {
	OnModelsRegistered(ctx context.Context, provider, clientID string, models []*ModelInfo)
	OnModelsUnregistered(ctx context.Context, provider, clientID string)
}

// ModelRegistry manages the global registry of available models
type ModelRegistry struct {
	// models maps model ID to registration information
	models map[string]*modelRegistration
	// clientModels maps client ID to the models it provides
	clientModels map[string][]string
	// clientModelInfos maps client ID to a map of model ID -> ModelInfo
	// This preserves the original model info provided by each client
	clientModelInfos map[string]map[string]*ModelInfo
	// clientProviders maps client ID to its provider identifier
	clientProviders map[string]string
	// clientEpochs tracks registration cycles across removal and re-registration
	clientEpochs map[string]uint64
	// clientGenerations tracks the latest projection generation accepted for each client
	clientGenerations map[string]uint64
	// generation tracks changes to model registrations and availability.
	generation uint64
	// mutex ensures thread-safe access to the registry
	mutex *sync.RWMutex
	// hook is an optional callback sink for model registration changes
	hook modelRegistryHook
}

// Global model registry instance
var globalRegistry *ModelRegistry
var registryOnce sync.Once

// GetGlobalRegistry returns the global model registry instance
func GetGlobalRegistry() *ModelRegistry {
	registryOnce.Do(
		func() {
			globalRegistry = &ModelRegistry{
				models:            make(map[string]*modelRegistration),
				clientModels:      make(map[string][]string),
				clientModelInfos:  make(map[string]map[string]*ModelInfo),
				clientProviders:   make(map[string]string),
				clientEpochs:      make(map[string]uint64),
				clientGenerations: make(map[string]uint64),
				mutex:             &sync.RWMutex{},
			}
		},
	)
	return globalRegistry
}

// GetGeneration returns the current model registration and availability generation.
func (r *ModelRegistry) GetGeneration() uint64 {
	if r == nil {
		return 0
	}
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return r.generation
}

// LookupModelInfo searches dynamic registry (provider-specific > global) then static definitions.
func LookupModelInfo(modelID string, provider ...string) *ModelInfo {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}

	p := ""
	if len(provider) > 0 {
		p = strings.ToLower(strings.TrimSpace(provider[0]))
	}

	if info := GetGlobalRegistry().getModelInfo(modelID, p); info != nil {
		return cloneModelInfo(info)
	}
	if p != "" {
		if info := LookupStaticModelInfoByChannel(modelID, p); info != nil {
			return info
		}
	}
	return LookupStaticModelInfo(modelID)
}

// NativeCapabilityRoute describes one registered route to a public model.
type NativeCapabilityRoute struct {
	Provider           string
	NativeCapabilities *NativeCapabilities
}

// ResolveResponsesWebSearchCapability conservatively resolves native web search
// across every route that can serve a public model. A known unsupported route or
// explicit model-level false wins; missing/unknown data produces unknown.
func ResolveResponsesWebSearchCapability(routes []NativeCapabilityRoute) *bool {
	if len(routes) == 0 {
		return nil
	}

	hasUnknown := false
	for _, route := range routes {
		if route.NativeCapabilities != nil && route.NativeCapabilities.WebSearch != nil &&
			!*route.NativeCapabilities.WebSearch {
			return new(false)
		}
		pathSupport := responsesWebSearchProviderPathSupport(route.Provider)
		if pathSupport == nil {
			hasUnknown = true
			continue
		}
		if !*pathSupport {
			return new(false)
		}
		if route.NativeCapabilities == nil || route.NativeCapabilities.WebSearch == nil {
			hasUnknown = true
		}
	}
	if hasUnknown {
		return nil
	}
	return new(true)
}

func responsesWebSearchProviderPathSupport(provider string) *bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	switch provider {
	case "codex", "xai", "claude", "antigravity", "gemini", "gemini-cli", "aistudio", "vertex":
		return new(true)
	case "openai",
		"openai-compatibility",
		"kimi",
		"kimi-ai",
		"kimi.ai",
		"kimi.com",
		"interactions",
		"gemini-interactions":
		return new(false)
	default:
		if strings.HasPrefix(provider, "openai-compatible-") {
			return new(false)
		}
		return nil
	}
}

// GetResponsesWebSearchCapability resolves capability metadata across every
// registered client route for the exact public model ID.
func (r *ModelRegistry) GetResponsesWebSearchCapability(modelID string) *bool {
	modelID = strings.TrimSpace(modelID)
	if r == nil || modelID == "" {
		return nil
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	routes := make([]NativeCapabilityRoute, 0)
	for clientID, modelIDs := range r.clientModels {
		for _, registeredID := range modelIDs {
			if strings.TrimSpace(registeredID) != modelID {
				continue
			}
			var nativeCapabilities *NativeCapabilities
			if info := r.clientModelInfos[clientID][registeredID]; info != nil {
				nativeCapabilities = info.NativeCapabilities
			}
			routes = append(
				routes, NativeCapabilityRoute{
					Provider:           r.clientProviders[clientID],
					NativeCapabilities: nativeCapabilities,
				},
			)
		}
	}
	return ResolveResponsesWebSearchCapability(routes)
}

func (r *ModelRegistry) SupportsConfigurationUpdates(modelID string) bool {
	modelID = strings.TrimSpace(modelID)
	if r == nil || modelID == "" {
		return false
	}
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	registered := false
	for clientID, modelIDs := range r.clientModels {
		for _, registeredID := range modelIDs {
			if strings.TrimSpace(registeredID) != modelID {
				continue
			}
			info := r.clientModelInfos[clientID][registeredID]
			if info == nil || !info.SupportConfigurationUpdate {
				return false
			}
			registered = true
		}
	}
	return registered
}

// ModelOverrideHeaders 返回所选 Provider 的动态覆盖头，未注册时查询模型目录
func ModelOverrideHeaders(modelID string, provider ...string) map[string]string {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}
	providerName := "codex"
	if len(provider) > 0 {
		providerName = strings.ToLower(strings.TrimSpace(provider[0]))
	}
	r := GetGlobalRegistry()
	r.mutex.RLock()
	var info *ModelInfo
	if registration := r.models[modelID]; registration != nil && registration.Providers[providerName] > 0 {
		info = registration.InfoByProvider[providerName]
	}
	headers := modelOverrideHeadersFromInfo(info)
	r.mutex.RUnlock()
	if info != nil {
		return headers
	}
	if headers := modelOverrideHeadersFromInfo(
		LookupStaticModelInfoByChannel(
			modelID, providerName,
		),
	); len(headers) > 0 {
		return headers
	}
	if headers := modelOverrideHeadersFromInfo(LookupStaticModelInfo(modelID)); len(headers) > 0 {
		return headers
	}
	return modelOverrideHeadersFromEmbeddedCatalog(modelID)
}

func modelOverrideHeadersFromEmbeddedCatalog(modelID string) map[string]string {
	catalog := embeddedModelsCatalog()
	if catalog == nil {
		return nil
	}
	sections := [][]*ModelInfo{
		catalog.Claude,
		catalog.Gemini,
		catalog.Vertex,
		catalog.GeminiCLI,
		catalog.AIStudio,
		catalog.CodexFree,
		catalog.CodexTeam,
		catalog.CodexPlus,
		catalog.CodexPro,
		catalog.Qwen,
		catalog.IFlow,
		catalog.Kimi,
		catalog.XAI,
		catalog.Devin,
		catalog.Meta,
	}
	for _, models := range sections {
		for _, model := range models {
			if model != nil && model.ID == modelID {
				return modelOverrideHeadersFromInfo(model)
			}
		}
	}
	return nil
}

func modelOverrideHeadersFromInfo(info *ModelInfo) map[string]string {
	if info == nil || info.Config == nil || len(info.Config.OverrideHeader) == 0 {
		return nil
	}
	out := make(map[string]string, len(info.Config.OverrideHeader))
	for key, value := range info.Config.OverrideHeader {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SetHook sets an optional hook for observing model registration changes.
func (r *ModelRegistry) SetHook(hook modelRegistryHook) {
	if r == nil {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.hook = hook
}

const defaultModelRegistryHookTimeout = 5 * time.Second

func (r *ModelRegistry) triggerModelsRegistered(provider, clientID string, models []*ModelInfo) {
	hook := r.hook
	if hook == nil {
		return
	}
	modelsCopy := cloneModelInfosUnique(models)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Errorf("model registry hook OnModelsRegistered panic: %v", recovered)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), defaultModelRegistryHookTimeout)
		defer cancel()
		hook.OnModelsRegistered(ctx, provider, clientID, modelsCopy)
	}()
}

func (r *ModelRegistry) triggerModelsUnregistered(provider, clientID string) {
	hook := r.hook
	if hook == nil {
		return
	}
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Errorf("model registry hook OnModelsUnregistered panic: %v", recovered)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), defaultModelRegistryHookTimeout)
		defer cancel()
		hook.OnModelsUnregistered(ctx, provider, clientID)
	}()
}

func (r *ModelRegistry) ensureClientVersionsLocked() {
	if r.clientEpochs == nil {
		r.clientEpochs = make(map[string]uint64)
	}
	if r.clientGenerations == nil {
		r.clientGenerations = make(map[string]uint64)
	}
}

// RegisterClient registers a client and its supported models
// Parameters:
//   - clientID: Unique identifier for the client
//   - clientProvider: Provider name (e.g., "gemini", "claude", "openai")
//   - models: List of models that this client can provide
func (r *ModelRegistry) RegisterClient(clientID, clientProvider string, models []*ModelInfo) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.registerClientLocked(clientID, clientProvider, models, false)
}

// ReplaceClientModels updates an unchanged registration while retaining scheduling state.
// An epoch mismatch rejects stale discovery results without changing the registry.
func (r *ModelRegistry) ReplaceClientModels(
	clientID, clientProvider string,
	expectedEpoch uint64,
	models []*ModelInfo,
) (uint64, bool) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.clientEpochs[clientID] != expectedEpoch {
		return 0, false
	}
	r.registerClientLocked(clientID, clientProvider, models, true)
	return r.clientEpochs[clientID], true
}

func (r *ModelRegistry) registerClientLocked(clientID, clientProvider string, models []*ModelInfo, preserveState bool) {
	provider := strings.ToLower(clientProvider)
	uniqueModelIDs := make([]string, 0, len(models))
	rawModelIDs := make([]string, 0, len(models))
	newModels := make(map[string]*ModelInfo, len(models))
	newCounts := make(map[string]int, len(models))
	for _, model := range models {
		if model == nil || model.ID == "" {
			continue
		}
		rawModelIDs = append(rawModelIDs, model.ID)
		newCounts[model.ID]++
		if _, exists := newModels[model.ID]; exists {
			continue
		}
		newModels[model.ID] = model
		uniqueModelIDs = append(uniqueModelIDs, model.ID)
	}

	if len(uniqueModelIDs) == 0 {
		// No models supplied; unregister existing client state if present.
		r.unregisterClientInternal(clientID)
		delete(r.clientModels, clientID)
		delete(r.clientModelInfos, clientID)
		delete(r.clientProviders, clientID)
		misc.LogCredentialSeparator()
		return
	}

	r.ensureClientVersionsLocked()
	oldModels, hadExisting := r.clientModels[clientID]
	oldProvider := r.clientProviders[clientID]
	providerChanged := oldProvider != provider
	r.clientEpochs[clientID]++
	if !preserveState || !hadExisting || providerChanged {
		delete(r.clientGenerations, clientID)
	}
	r.generation++

	now := time.Now()
	if !hadExisting {
		// Pure addition path.
		for _, modelID := range rawModelIDs {
			model := newModels[modelID]
			r.addModelRegistration(modelID, provider, model, now)
		}
		r.clientModels[clientID] = append([]string(nil), rawModelIDs...)
		// Store client's own model infos
		clientInfos := make(map[string]*ModelInfo, len(newModels))
		for id, m := range newModels {
			clientInfos[id] = cloneModelInfo(m)
		}
		r.clientModelInfos[clientID] = clientInfos
		if provider != "" {
			r.clientProviders[clientID] = provider
		} else {
			delete(r.clientProviders, clientID)
		}
		r.triggerModelsRegistered(provider, clientID, models)
		log.Debugf("Registered client %s from provider %s with %d models", clientID, clientProvider, len(rawModelIDs))
		misc.LogCredentialSeparator()
		return
	}

	oldCounts := make(map[string]int, len(oldModels))
	for _, id := range oldModels {
		oldCounts[id]++
	}

	added := make([]string, 0)
	for _, id := range uniqueModelIDs {
		if oldCounts[id] == 0 {
			added = append(added, id)
		}
	}

	removed := make([]string, 0)
	for id := range oldCounts {
		if newCounts[id] == 0 {
			removed = append(removed, id)
		}
	}

	// Handle provider change for overlapping models before modifications.
	if providerChanged && oldProvider != "" {
		for id, newCount := range newCounts {
			if newCount == 0 {
				continue
			}
			oldCount := oldCounts[id]
			if oldCount == 0 {
				continue
			}
			toRemove := min(oldCount, newCount)
			if reg, ok := r.models[id]; ok && reg.Providers != nil {
				if count, okProv := reg.Providers[oldProvider]; okProv {
					if count <= toRemove {
						delete(reg.Providers, oldProvider)
						if reg.InfoByProvider != nil {
							delete(reg.InfoByProvider, oldProvider)
						}
					} else {
						reg.Providers[oldProvider] = count - toRemove
					}
				}
			}
		}
	}

	// Apply removals first to keep counters accurate.
	for _, id := range removed {
		oldCount := oldCounts[id]
		for range oldCount {
			r.removeModelRegistration(clientID, id, oldProvider, now, false)
		}
	}

	for id, oldCount := range oldCounts {
		newCount := newCounts[id]
		if newCount == 0 || oldCount <= newCount {
			continue
		}
		overage := oldCount - newCount
		for range overage {
			r.removeModelRegistration(clientID, id, oldProvider, now, preserveState && !providerChanged)
		}
	}

	// Apply additions.
	for id, newCount := range newCounts {
		oldCount := oldCounts[id]
		if newCount <= oldCount {
			continue
		}
		model := newModels[id]
		diff := newCount - oldCount
		for range diff {
			r.addModelRegistration(id, provider, model, now)
		}
	}

	// Update metadata for models that remain associated with the client.
	addedSet := make(map[string]struct{}, len(added))
	for _, id := range added {
		addedSet[id] = struct{}{}
	}
	for _, id := range uniqueModelIDs {
		model := newModels[id]
		if reg, ok := r.models[id]; ok {
			reg.Info = cloneModelInfo(model)
			if provider != "" {
				if reg.InfoByProvider == nil {
					reg.InfoByProvider = make(map[string]*ModelInfo)
				}
				reg.InfoByProvider[provider] = cloneModelInfo(model)
			}
			reg.LastUpdated = now
			if !preserveState || providerChanged || oldCounts[id] == 0 {
				delete(reg.QuotaExceededClients, clientID)
				delete(reg.SuspendedClients, clientID)
			}
			if providerChanged && provider != "" {
				if _, newlyAdded := addedSet[id]; newlyAdded {
					continue
				}
				overlapCount := newCounts[id]
				if oldCount := oldCounts[id]; oldCount < overlapCount {
					overlapCount = oldCount
				}
				if overlapCount <= 0 {
					continue
				}
				if reg.Providers == nil {
					reg.Providers = make(map[string]int)
				}
				reg.Providers[provider] += overlapCount
			}
		}
	}

	// Update client bookkeeping.
	if len(rawModelIDs) > 0 {
		r.clientModels[clientID] = append([]string(nil), rawModelIDs...)
	}
	// Update client's own model infos
	clientInfos := make(map[string]*ModelInfo, len(newModels))
	for id, m := range newModels {
		clientInfos[id] = cloneModelInfo(m)
	}
	r.clientModelInfos[clientID] = clientInfos
	if provider != "" {
		r.clientProviders[clientID] = provider
	} else {
		delete(r.clientProviders, clientID)
	}

	r.triggerModelsRegistered(provider, clientID, models)
	if len(added) == 0 && len(removed) == 0 && !providerChanged {
		// Only metadata (e.g., display name) changed; skip separator when no log output.
		return
	}

	log.Debugf("Reconciled client %s (provider %s) models: +%d, -%d", clientID, provider, len(added), len(removed))
	misc.LogCredentialSeparator()
}

func (r *ModelRegistry) addModelRegistration(modelID, provider string, model *ModelInfo, now time.Time) {
	if model == nil || modelID == "" {
		return
	}
	if existing, exists := r.models[modelID]; exists {
		existing.Count++
		existing.LastUpdated = now
		existing.Info = cloneModelInfo(model)
		if existing.SuspendedClients == nil {
			existing.SuspendedClients = make(map[string]modelSuspension)
		}
		if existing.InfoByProvider == nil {
			existing.InfoByProvider = make(map[string]*ModelInfo)
		}
		if provider != "" {
			if existing.Providers == nil {
				existing.Providers = make(map[string]int)
			}
			existing.Providers[provider]++
			existing.InfoByProvider[provider] = cloneModelInfo(model)
		}
		log.Debugf("Incremented count for model %s, now %d clients", modelID, existing.Count)
		return
	}

	registration := &modelRegistration{
		Info:                 cloneModelInfo(model),
		InfoByProvider:       make(map[string]*ModelInfo),
		Count:                1,
		LastUpdated:          now,
		QuotaExceededClients: make(map[string]time.Time),
		SuspendedClients:     make(map[string]modelSuspension),
	}
	if provider != "" {
		registration.Providers = map[string]int{provider: 1}
		registration.InfoByProvider[provider] = cloneModelInfo(model)
	}
	r.models[modelID] = registration
	log.Debugf("Registered new model %s from provider %s", modelID, provider)
}

func (r *ModelRegistry) removeModelRegistration(clientID, modelID, provider string, now time.Time, preserveState bool) {
	registration, exists := r.models[modelID]
	if !exists {
		return
	}
	registration.Count--
	registration.LastUpdated = now
	if !preserveState {
		delete(registration.QuotaExceededClients, clientID)
		delete(registration.SuspendedClients, clientID)
	}
	if registration.Count < 0 {
		registration.Count = 0
	}
	if provider != "" && registration.Providers != nil {
		if count, ok := registration.Providers[provider]; ok {
			if count <= 1 {
				delete(registration.Providers, provider)
				if registration.InfoByProvider != nil {
					delete(registration.InfoByProvider, provider)
				}
			} else {
				registration.Providers[provider] = count - 1
			}
		}
	}
	log.Debugf("Decremented count for model %s, now %d clients", modelID, registration.Count)
	if registration.Count <= 0 {
		delete(r.models, modelID)
		log.Debugf("Removed model %s as no clients remain", modelID)
	}
}

// Clone copies the account-specific route so consumers cannot mutate a registry snapshot.
func (route *CopilotRoute) Clone() *CopilotRoute {
	if route == nil {
		return nil
	}
	cloned := *route
	return &cloned
}

func cloneModelInfo(model *ModelInfo) *ModelInfo {
	if model == nil {
		return nil
	}
	copyModel := *model
	copyModel.CopilotRoute = model.CopilotRoute.Clone()
	if model.NativeCapabilities != nil {
		copyCapabilities := *model.NativeCapabilities
		if model.NativeCapabilities.WebSearch != nil {
			webSearch := *model.NativeCapabilities.WebSearch
			copyCapabilities.WebSearch = &webSearch
		}
		if model.NativeCapabilities.ToolSearch != nil {
			copyCapabilities.ToolSearch = new(*model.NativeCapabilities.ToolSearch)
		}
		copyModel.NativeCapabilities = &copyCapabilities
	}
	if len(model.SupportedGenerationMethods) > 0 {
		copyModel.SupportedGenerationMethods = append([]string(nil), model.SupportedGenerationMethods...)
	}
	if len(model.SupportedParameters) > 0 {
		copyModel.SupportedParameters = append([]string(nil), model.SupportedParameters...)
	}
	if len(model.SupportedInputModalities) > 0 {
		copyModel.SupportedInputModalities = append([]string(nil), model.SupportedInputModalities...)
	}
	if len(model.SupportedOutputModalities) > 0 {
		copyModel.SupportedOutputModalities = append([]string(nil), model.SupportedOutputModalities...)
	}
	if model.Thinking != nil {
		copyThinking := *model.Thinking
		if len(model.Thinking.Levels) > 0 {
			copyThinking.Levels = append([]string(nil), model.Thinking.Levels...)
		}
		copyModel.Thinking = &copyThinking
	}
	if model.Config != nil {
		copyConfig := *model.Config
		if model.Config.OverrideHeader != nil {
			copyConfig.OverrideHeader = make(map[string]string, len(model.Config.OverrideHeader))
			maps.Copy(copyConfig.OverrideHeader, model.Config.OverrideHeader)
		}
		copyModel.Config = &copyConfig
	}
	return &copyModel
}

func cloneModelInfosUnique(models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	cloned := make([]*ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model == nil || model.ID == "" {
			continue
		}
		if _, exists := seen[model.ID]; exists {
			continue
		}
		seen[model.ID] = struct{}{}
		cloned = append(cloned, cloneModelInfo(model))
	}
	return cloned
}

// UnregisterClient removes a client and decrements counts for its models
// Parameters:
//   - clientID: Unique identifier for the client to remove
func (r *ModelRegistry) UnregisterClient(clientID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.unregisterClientInternal(clientID)
}

// unregisterClientInternal performs the actual client unregistration (internal, no locking)
func (r *ModelRegistry) unregisterClientInternal(clientID string) {
	r.ensureClientVersionsLocked()
	r.clientEpochs[clientID]++
	r.clientGenerations[clientID]++
	r.generation++

	models, exists := r.clientModels[clientID]
	provider, hasProvider := r.clientProviders[clientID]
	if !exists {
		if hasProvider {
			delete(r.clientProviders, clientID)
		}
		return
	}

	now := time.Now()
	for _, modelID := range models {
		if registration, isExists := r.models[modelID]; isExists {
			registration.Count--
			registration.LastUpdated = now

			// Remove quota tracking for this client
			delete(registration.QuotaExceededClients, clientID)
			if registration.SuspendedClients != nil {
				delete(registration.SuspendedClients, clientID)
			}

			if hasProvider && registration.Providers != nil {
				if count, ok := registration.Providers[provider]; ok {
					if count <= 1 {
						delete(registration.Providers, provider)
						if registration.InfoByProvider != nil {
							delete(registration.InfoByProvider, provider)
						}
					} else {
						registration.Providers[provider] = count - 1
					}
				}
			}

			log.Debugf("Decremented count for model %s, now %d clients", modelID, registration.Count)

			// Remove model if no clients remain
			if registration.Count <= 0 {
				delete(r.models, modelID)
				log.Debugf("Removed model %s as no clients remain", modelID)
			}
		}
	}

	delete(r.clientModels, clientID)
	delete(r.clientModelInfos, clientID)
	if hasProvider {
		delete(r.clientProviders, clientID)
	}
	log.Debugf("Unregistered client %s", clientID)
	// Separator line after completing client unregistration (after the summary line)
	misc.LogCredentialSeparator()
	r.triggerModelsUnregistered(provider, clientID)
}

// SetModelQuotaExceeded marks a model as quota exceeded for a specific client
// Parameters:
//   - clientID: The client that exceeded quota
//   - modelID: The model that exceeded quota
func (r *ModelRegistry) SetModelQuotaExceeded(clientID, modelID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if registration, exists := r.models[modelID]; exists {
		registration.QuotaExceededClients[clientID] = time.Now().Add(modelQuotaCooldownDuration)
		r.generation++
		log.Debugf("Marked model %s as quota exceeded for client %s", modelID, clientID)
	}
}

// ClearModelQuotaExceeded removes quota exceeded status for a model and client
// Parameters:
//   - clientID: The client to clear quota status for
//   - modelID: The model to clear quota status for
func (r *ModelRegistry) ClearModelQuotaExceeded(clientID, modelID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if registration, exists := r.models[modelID]; exists {
		if _, exceeded := registration.QuotaExceededClients[clientID]; exceeded {
			delete(registration.QuotaExceededClients, clientID)
			r.generation++
		}
		// log.Debugf("Cleared quota exceeded status for model %s and client %s", modelID, clientID)
	}
}

// ApplyClientModelProjections atomically publishes suspension and quota state for a client.
// The batch is rejected when its registration epoch is no longer current, its generation
// is older than the latest accepted generation, or any projected model is not registered
// by the client.
func (r *ModelRegistry) ApplyClientModelProjections(
	clientID string,
	epoch uint64,
	generation uint64,
	projections []ClientModelProjection,
) bool {
	if r == nil {
		return false
	}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" || len(projections) == 0 {
		return false
	}

	r.mutex.Lock()
	defer r.mutex.Unlock()

	r.ensureClientVersionsLocked()
	registeredModels, exists := r.clientModels[clientID]
	if !exists || len(registeredModels) == 0 || epoch != r.clientEpochs[clientID] {
		return false
	}
	if generation < r.clientGenerations[clientID] {
		return false
	}

	registeredSet := make(map[string]struct{}, len(registeredModels))
	for _, modelID := range registeredModels {
		modelID = strings.TrimSpace(modelID)
		if modelID != "" {
			registeredSet[modelID] = struct{}{}
		}
	}

	validated := make([]ClientModelProjection, 0, len(projections))
	seen := make(map[string]struct{}, len(projections))
	for _, projection := range projections {
		modelID := strings.TrimSpace(projection.ModelID)
		if modelID == "" {
			return false
		}
		if _, duplicate := seen[modelID]; duplicate {
			return false
		}
		if _, registered := registeredSet[modelID]; !registered {
			return false
		}
		registration, registered := r.models[modelID]
		if !registered || registration == nil {
			return false
		}
		seen[modelID] = struct{}{}
		projection.ModelID = modelID
		validated = append(validated, projection)
	}

	r.clientGenerations[clientID] = generation
	now := time.Now()
	changed := false
	for _, projection := range validated {
		registration := r.models[projection.ModelID]
		if projection.Suspended {
			if registration.SuspendedClients == nil {
				registration.SuspendedClients = make(map[string]modelSuspension)
			}
			if previous, suspended := registration.SuspendedClients[clientID]; !suspended ||
				previous.reason != projection.SuspendReason || !previous.until.Equal(projection.SuspendUntil) {
				registration.SuspendedClients[clientID] = modelSuspension{
					reason: projection.SuspendReason, until: projection.SuspendUntil,
				}
				registration.LastUpdated = now
				changed = true
			}
		} else if registration.SuspendedClients != nil {
			if _, suspended := registration.SuspendedClients[clientID]; suspended {
				delete(registration.SuspendedClients, clientID)
				registration.LastUpdated = now
				changed = true
			}
		}

		if projection.QuotaExceeded {
			if registration.QuotaExceededClients == nil {
				registration.QuotaExceededClients = make(map[string]time.Time)
			}
			previous := registration.QuotaExceededClients[clientID]
			deadline := projection.SuspendUntil
			if deadline.IsZero() {
				deadline = previous
				if deadline.IsZero() {
					deadline = now.Add(modelQuotaCooldownDuration)
				}
			}
			if !deadline.Equal(previous) {
				registration.QuotaExceededClients[clientID] = deadline
				registration.LastUpdated = now
				changed = true
			}
		} else if registration.QuotaExceededClients != nil {
			if _, exceeded := registration.QuotaExceededClients[clientID]; exceeded {
				delete(registration.QuotaExceededClients, clientID)
				registration.LastUpdated = now
				changed = true
			}
		}
	}
	if changed {
		r.generation++
	}
	return true
}

// IsModelSuspendedForClient reports whether the client model is currently suspended.
func (r *ModelRegistry) IsModelSuspendedForClient(clientID, modelID string) bool {
	clientID = strings.TrimSpace(clientID)
	modelID = strings.TrimSpace(modelID)
	if clientID == "" || modelID == "" {
		return false
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	registration := r.models[modelID]
	if registration == nil || registration.SuspendedClients == nil {
		return false
	}
	suspension, exists := registration.SuspendedClients[clientID]
	return exists && suspension.active(time.Now())
}

// IsModelQuotaExceededForClient reports whether the client model is quota limited.
func (r *ModelRegistry) IsModelQuotaExceededForClient(clientID, modelID string) bool {
	clientID = strings.TrimSpace(clientID)
	modelID = strings.TrimSpace(modelID)
	if clientID == "" || modelID == "" {
		return false
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	registration := r.models[modelID]
	if registration == nil || registration.QuotaExceededClients == nil {
		return false
	}
	return registration.QuotaExceededClients[clientID].After(time.Now())
}

// SuspendClientModel marks a client's model as temporarily unavailable until explicitly resumed.
// Parameters:
//   - clientID: The client to suspend
//   - modelID: The model affected by the suspension
//   - reason: Optional description for observability
func (r *ModelRegistry) SuspendClientModel(clientID, modelID, reason string) {
	if clientID == "" || modelID == "" {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()

	registration, exists := r.models[modelID]
	if !exists || registration == nil {
		return
	}
	if registration.SuspendedClients == nil {
		registration.SuspendedClients = make(map[string]modelSuspension)
	}
	if previous, already := registration.SuspendedClients[clientID]; already && previous.until.IsZero() {
		return
	}
	registration.SuspendedClients[clientID] = modelSuspension{reason: reason}
	registration.LastUpdated = time.Now()
	r.generation++
	if reason != "" {
		log.Debugf("Suspended client %s for model %s: %s", clientID, modelID, reason)
	} else {
		log.Debugf("Suspended client %s for model %s", clientID, modelID)
	}
}

// ResumeClientModel clears a previous suspension so the client counts toward availability again.
// Parameters:
//   - clientID: The client to resume
//   - modelID: The model being resumed
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (r *ModelRegistry) ResumeClientModel(clientID, modelID string) {
	if clientID == "" || modelID == "" {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()

	registration, exists := r.models[modelID]
	if !exists || registration == nil || registration.SuspendedClients == nil {
		return
	}
	if _, ok := registration.SuspendedClients[clientID]; !ok {
		return
	}
	delete(registration.SuspendedClients, clientID)
	registration.LastUpdated = time.Now()
	r.generation++
	log.Debugf("Resumed client %s for model %s", clientID, modelID)
}

// ClientSupportsModel reports whether the client registered support for modelID.
func (r *ModelRegistry) ClientSupportsModel(clientID, modelID string) bool {
	clientID = strings.TrimSpace(clientID)
	modelID = strings.TrimSpace(modelID)
	if clientID == "" || modelID == "" {
		return false
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	models, exists := r.clientModels[clientID]
	if !exists || len(models) == 0 {
		return false
	}

	for _, id := range models {
		if strings.EqualFold(strings.TrimSpace(id), modelID) {
			return true
		}
	}

	return false
}

// GetModelInfoForClient returns the model metadata registered by a specific client.
func (r *ModelRegistry) GetModelInfoForClient(clientID, modelID string) *ModelInfo {
	clientID = strings.TrimSpace(clientID)
	modelID = strings.TrimSpace(modelID)
	if clientID == "" || modelID == "" {
		return nil
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	clientInfos := r.clientModelInfos[clientID]
	if info := clientInfos[modelID]; info != nil {
		return cloneModelInfo(info)
	}
	for id, info := range clientInfos {
		if strings.EqualFold(strings.TrimSpace(id), modelID) {
			return cloneModelInfo(info)
		}
	}
	return nil
}

// GetAvailableModels returns all models that have at least one available client
// Parameters:
//   - handlerType: The handler type to filter models for (e.g., "openai", "claude", "gemini")
//
// Returns:
//   - []map[string]any: List of available models in the requested format
func (r *ModelRegistry) GetAvailableModels(handlerType string) []map[string]any {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	models := make([]map[string]any, 0)
	now := time.Now()

	for modelID, registration := range r.models {
		quota, suspended := r.modelBlockCounts(modelID, "", registration, now)
		if registration.Count > quota+suspended || quota > 0 && suspended == 0 {
			model := r.convertModelToMap(registration.Info, handlerType)
			if model != nil {
				models = append(models, model)
			}
		}
	}

	sort.Slice(
		models, func(i, j int) bool {
			idI, _ := models[i]["id"].(string)
			idJ, _ := models[j]["id"].(string)
			return idI < idJ
		},
	)

	return models
}

// GetAvailableModelsByProvider returns models available for the given provider identifier.
// Parameters:
//   - provider: Provider identifier (e.g., "codex", "gemini", "antigravity")
//
// Returns:
//   - []*ModelInfo: List of available models for the provider
func (r *ModelRegistry) GetAvailableModelsByProvider(provider string) []*ModelInfo {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return nil
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	type providerModel struct {
		count int
		info  *ModelInfo
	}

	providerModels := make(map[string]*providerModel)

	for clientID, clientProvider := range r.clientProviders {
		if clientProvider != provider {
			continue
		}
		modelIDs := r.clientModels[clientID]
		if len(modelIDs) == 0 {
			continue
		}
		clientInfos := r.clientModelInfos[clientID]
		for _, modelID := range modelIDs {
			modelID = strings.TrimSpace(modelID)
			if modelID == "" {
				continue
			}
			entry := providerModels[modelID]
			if entry == nil {
				entry = &providerModel{}
				providerModels[modelID] = entry
			}
			entry.count++
			if entry.info == nil {
				if clientInfos != nil {
					if info := clientInfos[modelID]; info != nil {
						entry.info = info
					}
				}
				if entry.info == nil {
					if reg, ok := r.models[modelID]; ok && reg != nil && reg.Info != nil {
						entry.info = reg.Info
					}
				}
			}
		}
	}

	if len(providerModels) == 0 {
		return nil
	}

	now := time.Now()
	result := make([]*ModelInfo, 0, len(providerModels))

	for modelID, entry := range providerModels {
		if entry == nil || entry.count <= 0 {
			continue
		}
		registration, ok := r.models[modelID]
		quota, suspended := r.modelBlockCounts(modelID, provider, registration, now)
		if entry.count > quota+suspended || quota > 0 && suspended == 0 {
			if entry.info != nil {
				result = append(result, cloneModelInfo(entry.info))
				continue
			}
			if ok && registration != nil && registration.Info != nil {
				result = append(result, cloneModelInfo(registration.Info))
			}
		}
	}

	return result
}

// getModelCount returns the number of available clients for a specific model
// Parameters:
//   - modelID: The model ID to check
//
// Returns:
//   - int: Number of available clients for the model
func (r *ModelRegistry) getModelCount(modelID string) int {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	registration := r.models[modelID]
	if registration == nil {
		return 0
	}
	quota, suspended := r.modelBlockCounts(modelID, "", registration, time.Now())
	return max(0, registration.Count-quota-suspended)
}

func (registration *modelRegistration) clientState(clientID string, now time.Time) modelClientState {
	if suspension, exists := registration.SuspendedClients[clientID]; exists && suspension.active(now) {
		switch strings.ToLower(strings.TrimSpace(suspension.reason)) {
		case "quota", "credential_quota":
			return ModelClientQuotaCooldown
		default:
			return ModelClientSuspended
		}
	}
	if registration.QuotaExceededClients[clientID].After(now) {
		return ModelClientQuotaCooldown
	}
	return ModelClientAvailable
}

func (r *ModelRegistry) modelBlockCounts(
	modelID, provider string, registration *modelRegistration, now time.Time,
) (quota, suspended int) {
	if registration == nil {
		return 0, 0
	}
	countClient := func(clientID string) {
		if provider != "" && r.clientProviders[clientID] != provider {
			return
		}
		state := registration.clientState(clientID, now)
		if state == ModelClientAvailable {
			return
		}
		for _, registered := range r.clientModels[clientID] {
			if registered == modelID {
				if state == ModelClientQuotaCooldown {
					quota++
				} else {
					suspended++
				}
			}
		}
	}
	for id := range registration.SuspendedClients {
		countClient(id)
	}
	for id := range registration.QuotaExceededClients {
		if _, counted := registration.SuspendedClients[id]; !counted {
			countClient(id)
		}
	}
	return quota, suspended
}

// GetModelProviders returns provider identifiers that currently supply the given model
// Parameters:
//   - modelID: The model ID to check
//
// Returns:
//   - []string: Provider identifiers ordered by availability count (descending)
func (r *ModelRegistry) GetModelProviders(modelID string) []string {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	registration, exists := r.models[modelID]
	if !exists || registration == nil || len(registration.Providers) == 0 {
		return nil
	}

	type providerCount struct {
		name  string
		count int
	}
	providers := make([]providerCount, 0, len(registration.Providers))
	// suspendedByProvider := make(map[string]int)
	// if registration.SuspendedClients != nil {
	// 	for clientID := range registration.SuspendedClients {
	// 		if provider, ok := r.clientProviders[clientID]; ok && provider != "" {
	// 			suspendedByProvider[provider]++
	// 		}
	// 	}
	// }
	for name, count := range registration.Providers {
		if count <= 0 {
			continue
		}
		// adjusted := count - suspendedByProvider[name]
		// if adjusted <= 0 {
		// 	continue
		// }
		// providers = append(providers, providerCount{name: name, count: adjusted})
		providers = append(providers, providerCount{name: name, count: count})
	}
	if len(providers) == 0 {
		return nil
	}

	sort.Slice(
		providers, func(i, j int) bool {
			if providers[i].count == providers[j].count {
				return providers[i].name < providers[j].name
			}
			return providers[i].count > providers[j].count
		},
	)

	result := make([]string, 0, len(providers))
	for _, item := range providers {
		result = append(result, item.name)
	}
	return result
}

// ResolveModelIDCaseInsensitive returns the registered model ID with its original casing.
// An empty result means no model matched or multiple IDs differ only by case.
func (r *ModelRegistry) ResolveModelIDCaseInsensitive(modelID string) string {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ""
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if _, exists := r.models[modelID]; exists {
		return modelID
	}

	matched := ""
	for registeredID := range r.models {
		if !strings.EqualFold(registeredID, modelID) {
			continue
		}
		if matched != "" {
			return ""
		}
		matched = registeredID
	}
	return matched
}

// getModelInfo returns ModelInfo, prioritizing provider-specific definition if available.
func (r *ModelRegistry) getModelInfo(modelID, provider string) *ModelInfo {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if reg, ok := r.models[modelID]; ok && reg != nil {
		// Try provider specific definition first
		if provider != "" && reg.InfoByProvider != nil {
			if reg.Providers != nil {
				if count, ok := reg.Providers[provider]; ok && count > 0 {
					if info, ok := reg.InfoByProvider[provider]; ok && info != nil {
						return info
					}
				}
			}
		}
		// Fallback to global info (last registered)
		return reg.Info
	}
	return nil
}

// convertModelToMap converts ModelInfo to the appropriate format for different handler types
func (r *ModelRegistry) convertModelToMap(model *ModelInfo, handlerType string) map[string]any {
	if model == nil {
		return nil
	}
	model = cloneModelInfo(model)

	switch handlerType {
	case "openai":
		result := map[string]any{
			"id":       model.ID,
			"object":   "model",
			"owned_by": model.OwnedBy,
		}
		if model.Created > 0 {
			result["created"] = model.Created
		}
		if model.Type != "" {
			result["type"] = model.Type
		}
		if model.DisplayName != "" {
			result["display_name"] = model.DisplayName
		}
		if model.Version != "" {
			result["version"] = model.Version
		}
		if model.Description != "" {
			result["description"] = model.Description
		}
		if model.ContextLength > 0 {
			result["context_length"] = model.ContextLength
		}
		if model.MaxContextLength > 0 {
			result["max_context_length"] = model.MaxContextLength
		}
		if model.MaxCompletionTokens > 0 {
			result["max_completion_tokens"] = model.MaxCompletionTokens
		}
		if len(model.SupportedParameters) > 0 {
			result["supported_parameters"] = model.SupportedParameters
		}
		if model.Thinking != nil {
			result["thinking"] = model.Thinking
		}
		return result

	case "claude":
		result := map[string]any{
			"id":       model.ID,
			"object":   "model",
			"owned_by": model.OwnedBy,
		}
		if model.Created > 0 {
			result["created_at"] = time.Unix(model.Created, 0).UTC().Format(time.RFC3339)
		}
		if model.Type != "" {
			result["type"] = "model"
		}
		if model.DisplayName != "" {
			result["display_name"] = model.DisplayName
		} else {
			result["display_name"] = model.ID
		}
		maxInput := model.ContextLength
		if maxInput <= 0 {
			maxInput = defaultClaudeMaxInputTokens
		}
		maxOutput := model.MaxCompletionTokens
		if maxOutput <= 0 {
			maxOutput = defaultClaudeMaxOutputTokens
		}
		result["max_input_tokens"] = maxInput
		result["max_tokens"] = maxOutput
		return result

	case "gemini":
		result := map[string]any{}
		if model.Name != "" {
			result["name"] = model.Name
		} else {
			result["name"] = model.ID
		}
		if model.Version != "" {
			result["version"] = model.Version
		}
		if model.DisplayName != "" {
			result["displayName"] = model.DisplayName
		}
		if model.Description != "" {
			result["description"] = model.Description
		}
		if model.InputTokenLimit > 0 {
			result["inputTokenLimit"] = model.InputTokenLimit
		}
		if model.OutputTokenLimit > 0 {
			result["outputTokenLimit"] = model.OutputTokenLimit
		}
		if len(model.SupportedGenerationMethods) > 0 {
			result["supportedGenerationMethods"] = model.SupportedGenerationMethods
		}
		if len(model.SupportedInputModalities) > 0 {
			result["supportedInputModalities"] = model.SupportedInputModalities
		}
		if len(model.SupportedOutputModalities) > 0 {
			result["supportedOutputModalities"] = model.SupportedOutputModalities
		}
		return result

	default:
		// Generic format
		result := map[string]any{
			"id":     model.ID,
			"object": "model",
		}
		if model.OwnedBy != "" {
			result["owned_by"] = model.OwnedBy
		}
		if model.Type != "" {
			result["type"] = model.Type
		}
		if model.Created != 0 {
			result["created"] = model.Created
		}
		return result
	}
}

// GetFirstAvailableModel returns the first available model for the given handler type.
// It prioritizes models by their creation timestamp (newest first) and checks if they have
// available clients that are not suspended or over quota.
//
// Parameters:
//   - handlerType: The API handler type (e.g., "openai", "claude", "gemini")
//
// Returns:
//   - string: The model ID of the first available model, or empty string if none available
//   - error: An error if no models are available
func (r *ModelRegistry) GetFirstAvailableModel(handlerType string) (string, error) {

	// Get all available models for this handler type
	models := r.GetAvailableModels(handlerType)
	if len(models) == 0 {
		return "", fmt.Errorf("no models available for handler type: %s", handlerType)
	}

	// Sort models by creation timestamp (newest first)
	sort.Slice(
		models, func(i, j int) bool {
			// Extract created timestamps from map
			createdI, okI := models[i]["created"].(int64)
			createdJ, okJ := models[j]["created"].(int64)
			if !okI || !okJ {
				return false
			}
			return createdI > createdJ
		},
	)

	// Find the first model with available clients
	for _, model := range models {
		if modelID, ok := model["id"].(string); ok {
			if count := r.getModelCount(modelID); count > 0 {
				return modelID, nil
			}
		}
	}

	return "", fmt.Errorf("no available clients for any model in handler type: %s", handlerType)
}

// GetModelsAndEpochForClient atomically returns a client's registered models and registration epoch.
func (r *ModelRegistry) GetModelsAndEpochForClient(clientID string) ([]*ModelInfo, uint64) {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	epoch := r.clientEpochs[clientID]
	modelIDs, exists := r.clientModels[clientID]
	if !exists || len(modelIDs) == 0 {
		return nil, epoch
	}

	// Try to use client-specific model infos first
	clientInfos := r.clientModelInfos[clientID]

	seen := make(map[string]struct{})
	result := make([]*ModelInfo, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		if _, dup := seen[modelID]; dup {
			continue
		}
		seen[modelID] = struct{}{}

		// Prefer client's own model info to preserve original type/owned_by
		if clientInfos != nil {
			if info, ok := clientInfos[modelID]; ok && info != nil {
				result = append(result, cloneModelInfo(info))
				continue
			}
		}
		// Fallback to global registry (for backwards compatibility)
		if reg, ok := r.models[modelID]; ok && reg.Info != nil {
			result = append(result, cloneModelInfo(reg.Info))
		}
	}
	return result, epoch
}

// ClientRegistrationEpoch returns the current registration epoch for clientID.
func (r *ModelRegistry) ClientRegistrationEpoch(clientID string) uint64 {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return r.clientEpochs[clientID]
}

// GetModelsForClient returns the models registered for a specific client.
// Parameters:
//   - clientID: The client identifier (typically auth file name or auth ID)
//
// Returns:
//   - []*ModelInfo: List of models registered for this client, nil if client not found
func (r *ModelRegistry) GetModelsForClient(clientID string) []*ModelInfo {
	models, _ := r.GetModelsAndEpochForClient(clientID)
	return models
}
