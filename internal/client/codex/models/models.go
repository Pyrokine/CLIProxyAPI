// Package models builds model catalogs for official Codex clients.
package models

import (
	"bytes"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
)

type codexClientModelsPayload struct {
	Models []map[string]any `json:"models"`
}

// ProvidersForModelFunc returns the providers registered for a model.
type ProvidersForModelFunc func(string) []string

// WebSearchCapabilityForModelFunc returns explicit conservative capability
// metadata for an exact public model ID. nil means unknown.
type WebSearchCapabilityForModelFunc func(string) *bool

type ApplyPatchCapabilityForModelFunc func(string) bool

// ToolCapabilities separates the apply_patch bridge from native grammar support on exact Home routes.
type ToolCapabilities struct {
	ApplyPatch  ApplyPatchCapabilityForModelFunc
	HomeGrammar map[string]bool
}

var (
	codexClientModelTemplatesMu       sync.Mutex
	codexClientModelTemplatesLoaded   bool
	codexClientModelTemplatesRevision uint64
	codexClientModelTemplates         map[string]map[string]any
	codexClientDefaultTemplate        map[string]any
	codexClientModelTemplatesErr      error
)

var codexClientAllowedReasoningLevels = map[string]struct{}{
	"none":       {},
	"minimal":    {},
	"low":        {},
	"medium":     {},
	"high":       {},
	"xhigh":      {},
	"max":        {},
	"ultra":      {},
	"persistent": {},
}

var codexClientLegacyAllowedReasoningLevels = map[string]struct{}{
	"none":    {},
	"minimal": {},
	"low":     {},
	"medium":  {},
	"high":    {},
	"xhigh":   {},
}

// BuildResponse builds a Codex client model response from available models.
func BuildResponse(
	availableModels []map[string]any,
	providersForModel ProvidersForModelFunc,
	optimizeMultiAgentV2 bool,
) map[string]any {
	return BuildResponseForClient(availableModels, providersForModel, optimizeMultiAgentV2, "")
}

// BuildResponseForClient builds a Codex client model response from available models
// tailored for a specific client version.
func BuildResponseForClient(
	availableModels []map[string]any,
	providersForModel ProvidersForModelFunc,
	optimizeMultiAgentV2 bool,
	clientVersion string,
) map[string]any {
	return BuildResponseForClientWithCPACapabilities(
		availableModels,
		providersForModel,
		registry.GetGlobalRegistry().GetResponsesWebSearchCapability,
		optimizeMultiAgentV2,
		clientVersion,
	)
}

// BuildResponseForClientWithCPACapabilities builds a client response while
// allowing Home to supply capability metadata independent of the local registry.
func BuildResponseForClientWithCPACapabilities(
	availableModels []map[string]any,
	providersForModel ProvidersForModelFunc,
	webSearchCapabilityForModel WebSearchCapabilityForModelFunc,
	optimizeMultiAgentV2 bool,
	clientVersion string,
	capabilities ...ToolCapabilities,
) map[string]any {
	var tools ToolCapabilities
	if len(capabilities) > 0 {
		tools = capabilities[0]
	}
	return map[string]any{
		"models": buildCodexClientModels(
			availableModels,
			providersForModel,
			webSearchCapabilityForModel,
			optimizeMultiAgentV2,
			clientVersion,
			tools,
		),
	}
}

// ApplyNativeToolSearch sets the Codex client flag using exact route evidence.
// A nil decision leaves the catalog's existing Codex tool search behavior intact.
func ApplyNativeToolSearch(payload map[string]any, capability func(string) *bool) {
	models, _ := payload["models"].([]map[string]any)
	for _, model := range models {
		id := strings.TrimSpace(stringModelValue(model, "slug"))
		if supported := capability(id); supported != nil {
			model["supports_search_tool"] = *supported && !isCodexClientNonTextModel(id)
		}
	}
}

// MarshalCompact serializes a Codex client catalog without HTML escaping or a trailing newline.
func MarshalCompact(payload any) ([]byte, error) {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(body.Bytes(), []byte{'\n'}), nil
}

func buildCodexClientModels(
	models []map[string]any,
	providersForModel ProvidersForModelFunc,
	webSearchCapabilityForModel WebSearchCapabilityForModelFunc,
	optimizeMultiAgentV2 bool,
	clientVersion string,
	tools ToolCapabilities,
) []map[string]any {
	templates, defaultTemplate, err := loadCodexClientModelTemplates()
	if err != nil {
		return nil
	}

	result := make([]map[string]any, 0, len(models))
	byID := make(map[string]map[string]any, len(models))
	ids := make([]string, 0, len(models))
	for _, model := range models {
		id := strings.TrimSpace(stringModelValue(model, "id"))
		if id == "" {
			continue
		}
		if previous, duplicate := byID[id]; duplicate {
			if modalities, explicit := codexClientInputModalities(model); explicit {
				if priorModalities, priorExplicit := codexClientInputModalities(previous); priorExplicit {
					modalities = intersectStringSlices(priorModalities, modalities)
				}
				previous["supportedInputModalities"] = modalities
			}
			if _, explicit := model["thinking"]; explicit {
				thinking := codexClientThinkingSupport(model)
				if thinking == nil {
					thinking = &registry.ThinkingSupport{Levels: []string{}}
				}
				if _, priorExplicit := previous["thinking"]; priorExplicit {
					priorThinking := codexClientThinkingSupport(previous)
					if priorThinking == nil {
						priorThinking = &registry.ThinkingSupport{Levels: []string{}}
					}
					thinking = intersectThinkingSupport(priorThinking, thinking)
				}
				previous["thinking"] = thinking
			}
			continue
		}
		byID[id] = cloneCodexClientModelMap(model)
		ids = append(ids, id)
	}
	home := tools.HomeGrammar != nil
	metadataFor := codexClientMetadataModelID
	if home {
		metadataFor = func(id string) string {
			if _, base, ok := strings.Cut(id, "/"); ok {
				return strings.TrimSpace(base)
			}
			return id
		}
	}
	for _, id := range ids {
		model := byID[id]
		metadataID := metadataFor(id)

		var info *registry.ModelInfo
		if !home {
			info = registry.LookupModelInfo(id)
		} else if stringModelValue(model, "type") == registry.OpenAIImageModelType {
			info = &registry.ModelInfo{Type: registry.OpenAIImageModelType}
		}
		template, hasTemplate := templates[metadataID]
		if !hasTemplate {
			template = defaultTemplate
			if template == nil {
				continue
			}
		}
		entry := cloneCodexClientModelMap(template)
		if hasTemplate {
			entry["slug"] = id
			if modalities, explicit := codexClientInputModalities(entry); explicit {
				filtered := filterCodexClientInputModalities(modalities, false)
				entry["input_modalities"] = filtered
				if !slices.Contains(filtered, "image") {
					delete(entry, "supports_image_detail_original")
				}
			}
			applyCodexClientModelCapabilities(entry, id, metadataID, info, providersForModel, clientVersion)
			applyCodexClientDisplayName(entry, model)
			applyCodexClientDescription(entry, model)
			applyCodexClientBaseInstructions(entry, model)
			applyCodexClientMaxContextLengthOverride(entry, model)
			if thinkingSupport := codexClientThinkingSupport(model); thinkingSupport != nil {
				applyCodexClientThinkingMetadata(entry, thinkingSupport, clientVersion)
			}
			if modalities, explicit := codexClientInputModalities(model); explicit && providersForModel == nil {
				applyCodexClientExplicitInputModalities(entry, modalities)
			}
			if clientVersion == "pi" && home {
				entry["supports_openai_grammar_tools"] = tools.HomeGrammar[id] &&
					entry["apply_patch_tool_type"] == "freeform" && supportsGrammarText(entry, id)
			} else {
				applyCodexGrammarCapability(entry, model, id, clientVersion, providersForModel)
			}
		} else {
			if clientVersion == "pi" {
				entry["supports_openai_grammar_tools"] = false
			}
			applyCodexClientModelMetadata(
				entry, id, model, info, providersForModel, optimizeMultiAgentV2, clientVersion,
			)
		}
		applyCodexClientMaxTokens(entry, model)
		applyCodexClientProviderCapabilities(entry, id, hasTemplate, providersForModel)
		applyCPAWebSearchCapability(entry, id, webSearchCapabilityForModel, clientVersion)
		sanitizeCodexClientReasoningMetadata(entry, clientVersion)
		applyCodexClientVisibilityOverride(entry, id)
		if hasTemplate && optimizeMultiAgentV2 {
			entry["multi_agent_version"] = "v2"
		}
		if isCodexClientDevinModel(id, model, providersForModel, home) {
			applyCodexClientDevinDisplayName(entry, id)
		}
		applyCodexClientApplyPatchCapability(entry, id, tools.ApplyPatch)
		result = append(result, entry)
	}

	applyCodexClientNonTemplatePriorities(result, templates, metadataFor)

	sort.SliceStable(
		result, func(i, j int) bool {
			return codexClientModelPriority(result[i]) < codexClientModelPriority(result[j])
		},
	)

	return result
}

func maxCodexClientTemplatePriority(templates map[string]map[string]any) int {
	maxPriority := 0
	for _, template := range templates {
		priority := codexClientModelPriority(template)
		if priority > maxPriority {
			maxPriority = priority
		}
	}
	return maxPriority
}

func applyCodexClientNonTemplatePriorities(
	result []map[string]any, templates map[string]map[string]any, metadataFor func(string) string,
) {
	if len(result) == 0 {
		return
	}

	basePriority := maxCodexClientTemplatePriority(templates)
	type nonTemplateEntry struct {
		index       int
		displayName string
		slug        string
	}

	pending := make([]nonTemplateEntry, 0)
	for index, entry := range result {
		slug := stringModelValue(entry, "slug")
		if _, ok := templates[metadataFor(slug)]; ok {
			continue
		}
		displayName := stringModelValue(entry, "display_name")
		if displayName == "" {
			displayName = slug
		}
		pending = append(
			pending, nonTemplateEntry{
				index:       index,
				displayName: displayName,
				slug:        slug,
			},
		)
	}

	sort.SliceStable(
		pending, func(i, j int) bool {
			left := strings.ToLower(pending[i].displayName)
			right := strings.ToLower(pending[j].displayName)
			if left == right {
				return pending[i].slug < pending[j].slug
			}
			return left < right
		},
	)

	for rank, entry := range pending {
		result[entry.index]["priority"] = basePriority + 100*(rank+1)
	}
}

func loadCodexClientModelTemplates() (map[string]map[string]any, map[string]any, error) {
	raw, revision := registry.GetCodexClientModelsSnapshot()
	return loadCodexClientModelTemplatesSnapshot(raw, revision)
}

func loadCodexClientModelTemplatesSnapshot(
	raw []byte,
	revision uint64,
) (map[string]map[string]any, map[string]any, error) {
	codexClientModelTemplatesMu.Lock()
	defer codexClientModelTemplatesMu.Unlock()
	if codexClientModelTemplatesLoaded && codexClientModelTemplatesRevision == revision {
		return codexClientModelTemplates, codexClientDefaultTemplate, codexClientModelTemplatesErr
	}

	var payload codexClientModelsPayload
	err := json.Unmarshal(raw, &payload)
	var templates map[string]map[string]any
	var defaultTemplate map[string]any
	if err == nil {
		templates = make(map[string]map[string]any, len(payload.Models))
		for _, model := range payload.Models {
			delete(model, "supports_decisions")
			delete(model, "supports_openai_grammar_tools")
			slug := strings.TrimSpace(stringModelValue(model, "slug"))
			if slug == "" {
				continue
			}
			templates[slug] = cloneCodexClientModelMap(model)
			if slug == registry.CodexClientDefaultTemplateSlug {
				defaultTemplate = cloneCodexClientModelMap(model)
			}
		}
		if defaultTemplate == nil {
			defaultTemplate = registry.EmbeddedCodexClientDefaultTemplate()
		}
		delete(defaultTemplate, "supports_decisions")
		delete(defaultTemplate, "supports_openai_grammar_tools")
	}

	codexClientModelTemplatesLoaded = true
	codexClientModelTemplatesRevision = revision
	codexClientModelTemplates = templates
	codexClientDefaultTemplate = defaultTemplate
	codexClientModelTemplatesErr = err
	return codexClientModelTemplates, codexClientDefaultTemplate, codexClientModelTemplatesErr
}

func codexClientMetadataModelID(id string) string {
	id = strings.TrimSpace(id)
	if info := registry.LookupModelInfo(id); info != nil {
		if metadataID := strings.TrimSpace(info.CatalogName); metadataID != "" {
			return metadataID
		}
	}
	if index := strings.Index(id, "/"); index != -1 {
		base := strings.TrimSpace(id[index+1:])
		if info := registry.LookupModelInfo(base); info != nil {
			if metadataID := strings.TrimSpace(info.CatalogName); metadataID != "" {
				return metadataID
			}
		}
		return base
	}
	return id
}

func applyCodexClientDisplayName(entry map[string]any, model map[string]any) {
	if displayName := stringModelValue(model, "display_name"); displayName != "" {
		entry["display_name"] = displayName
	}
}

func applyCodexClientDevinDisplayName(entry map[string]any, id string) {
	displayName := stringModelValue(entry, "display_name")
	if displayName == "" {
		displayName = id
	}
	if strings.HasSuffix(strings.ToLower(displayName), "(devin)") {
		displayName = strings.TrimSpace(displayName[:len(displayName)-len("(devin)")])
	}
	entry["display_name"] = displayName + " (Devin)"
}

func isCodexClientDevinModel(
	id string, model map[string]any, providersForModel ProvidersForModelFunc, home bool,
) bool {
	lowerID := strings.ToLower(strings.TrimSpace(id))
	if strings.HasPrefix(lowerID, "devin/") || strings.Contains(lowerID, "/devin/") ||
		strings.EqualFold(stringModelValue(model, "type"), "devin") ||
		strings.EqualFold(stringModelValue(model, "owned_by"), "cognition") {
		return true
	}
	if home {
		return false
	}
	lookupIDs := []string{id}
	if _, after, ok := strings.Cut(id, "/"); ok {
		lookupIDs = append(lookupIDs, strings.TrimSpace(after))
	}
	for _, lookupID := range lookupIDs {
		if info := registry.LookupModelInfo(lookupID); info != nil &&
			(strings.EqualFold(info.Type, "devin") || strings.EqualFold(info.OwnedBy, "cognition")) {
			return true
		}
	}
	for _, provider := range codexClientProviders(id, providersForModel) {
		if strings.EqualFold(strings.TrimSpace(provider), "devin") {
			return true
		}
	}
	return false
}

func applyCodexClientDescription(entry map[string]any, model map[string]any) {
	if description := stringModelValue(model, "description"); description != "" {
		entry["description"] = description
	}
}

func applyCodexClientBaseInstructions(entry map[string]any, model map[string]any) {
	if baseInstructions := stringModelValue(model, "base_instructions"); baseInstructions != "" {
		entry["base_instructions"] = baseInstructions
	}
}

func applyCodexClientModelCapabilities(
	entry map[string]any,
	id string,
	metadataID string,
	info *registry.ModelInfo,
	providersForModel ProvidersForModelFunc,
	clientVersion string,
) {
	if info != nil && info.Type == registry.OpenAIImageModelType {
		entry["visibility"] = "hide"
		delete(entry, "input_modalities")
		delete(entry, "supports_image_detail_original")
		return
	}

	providers := codexClientProviders(id, providersForModel)
	isAlias := metadataID != "" && !strings.EqualFold(id, metadataID)

	applyCodexRouteModalities(entry, id, info, providers)

	var constrainedThinking *registry.ThinkingSupport
	hasThinkingConstraint := false
	for _, provider := range providers {
		providerInfo := codexClientProviderModelInfo(id, provider)
		if providerInfo == nil {
			continue
		}
		isCodex := strings.EqualFold(strings.TrimSpace(provider), "codex")
		if (!isCodex && isAlias) || providerInfo.ExplicitThinking {
			hasThinkingConstraint = true
			providerThinking := providerInfo.Thinking
			if providerThinking == nil {
				providerThinking = &registry.ThinkingSupport{Levels: []string{}}
			}
			if constrainedThinking == nil {
				constrainedThinking = providerThinking
			} else {
				constrainedThinking = intersectThinkingSupport(constrainedThinking, providerThinking)
			}
		}
	}
	if !hasThinkingConstraint && info != nil && info.ExplicitThinking {
		constrainedThinking = info.Thinking
		if constrainedThinking == nil {
			constrainedThinking = &registry.ThinkingSupport{Levels: []string{}}
		}
		hasThinkingConstraint = true
	}
	if hasThinkingConstraint {
		applyCodexClientThinkingMetadata(entry, constrainedThinking, clientVersion)
	} else {
		if info == nil || info.Thinking == nil {
			info = registry.LookupStaticModelInfo(metadataID)
		}
		if info != nil && info.Thinking != nil {
			applyCodexClientModes(entry, info.Thinking)
		}
	}
}

func applyCodexRouteModalities(entry map[string]any, id string, info *registry.ModelInfo, providers []string) bool {
	var common []string
	known, unknown := false, false
	for _, provider := range providers {
		route := codexClientProviderModelInfo(id, provider)
		if route != nil && !route.ExplicitInputModalities && len(route.SupportedInputModalities) == 0 {
			lookup := strings.TrimSpace(route.CatalogName)
			if lookup == "" {
				lookup = route.ID
			}
			route = registry.LookupStaticModelInfoByChannel(lookup, provider)
		}
		if route == nil || !route.ExplicitInputModalities && len(route.SupportedInputModalities) == 0 {
			unknown = true
			continue
		}
		if !known {
			common, known = route.SupportedInputModalities, true
		} else {
			common = intersectStringSlices(common, route.SupportedInputModalities)
		}
	}
	if len(providers) == 0 && info != nil && (info.ExplicitInputModalities || len(info.SupportedInputModalities) != 0) {
		common, known = info.SupportedInputModalities, true
	}
	if known {
		if unknown {
			baseline, _ := codexClientInputModalities(entry)
			common = intersectStringSlices(common, baseline)
		}
		applyCodexClientExplicitInputModalities(entry, common)
	}
	return known
}

func codexClientProviders(id string, providersForModel ProvidersForModelFunc) []string {
	if providersForModel == nil {
		return nil
	}
	providers := providersForModel(id)
	if len(providers) == 0 {
		if _, after, ok := strings.Cut(id, "/"); ok {
			providers = providersForModel(strings.TrimSpace(after))
		}
	}
	return providers
}

func codexClientProviderModelInfo(id, provider string) *registry.ModelInfo {
	candidates := []string{id}
	if _, base, prefixed := strings.Cut(id, "/"); prefixed {
		candidates = append(candidates, strings.TrimSpace(base))
	}
	for _, candidate := range candidates {
		if slices.Contains(registry.GetGlobalRegistry().GetModelProviders(candidate), provider) {
			return registry.LookupModelInfo(candidate, provider)
		}
		if info := registry.LookupStaticModelInfoByChannel(candidate, provider); info != nil {
			return info
		}
	}
	return nil
}

func intersectThinkingSupport(left, right *registry.ThinkingSupport) *registry.ThinkingSupport {
	if left == nil {
		return right
	}
	if right == nil {
		return left
	}
	minimum := max(right.Min, left.Min)
	maximum := left.Max
	if right.Max > 0 && (maximum == 0 || right.Max < maximum) {
		maximum = right.Max
	}
	return &registry.ThinkingSupport{
		Min:            minimum,
		Max:            maximum,
		ZeroAllowed:    left.ZeroAllowed && right.ZeroAllowed,
		DynamicAllowed: left.DynamicAllowed && right.DynamicAllowed,
		Levels:         intersectStringSlices(left.Levels, right.Levels),
		Modes:          intersectStringSlices(left.Modes, right.Modes),
	}
}

func intersectStringSlices(left, right []string) []string {
	if len(left) == 0 || len(right) == 0 {
		return []string{}
	}
	rightSet := make(map[string]struct{}, len(right))
	for _, item := range right {
		rightSet[strings.ToLower(strings.TrimSpace(item))] = struct{}{}
	}
	result := make([]string, 0, len(left))
	seen := make(map[string]struct{}, len(left))
	for _, item := range left {
		key := strings.ToLower(strings.TrimSpace(item))
		if _, present := rightSet[key]; !present {
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, item)
	}
	return result
}

func applyCodexClientMaxContextLengthOverride(entry map[string]any, model map[string]any) {
	maxContextLength := intModelValue(model, "max_context_length")
	explicitMaxContextLength := maxContextLength > 0
	if maxContextLength <= 0 {
		maxContextLength = intModelValue(model, "context_length")
	}
	if maxContextLength <= 0 {
		return
	}
	entry["context_window"] = maxContextLength
	entry["max_context_window"] = maxContextLength
	if explicitMaxContextLength {
		entry["max_context_length"] = maxContextLength
	}
}

func applyCodexClientMaxTokens(entry map[string]any, model map[string]any) {
	if maxCompletionTokens := intModelValue(model, "max_completion_tokens"); maxCompletionTokens > 0 {
		entry["max_tokens"] = maxCompletionTokens
	}
}

func applyCPAWebSearchCapability(
	entry map[string]any,
	id string,
	capabilityForModel WebSearchCapabilityForModelFunc,
	clientVersion string,
) {
	delete(entry, "cpa_capabilities")
	if clientVersion != "cpa" || capabilityForModel == nil {
		return
	}
	if supported := capabilityForModel(strings.TrimSpace(id)); supported != nil {
		entry["cpa_capabilities"] = map[string]any{"web_search": *supported}
	}
}

func applyCodexClientProviderCapabilities(
	entry map[string]any,
	id string,
	templateModel bool,
	providersForModel ProvidersForModelFunc,
) {
	if providersForModel != nil {
		entry["supports_reasoning_effort_updates"] = isPureCodexProvider(id, providersForModel) &&
			registry.GetGlobalRegistry().SupportsConfigurationUpdates(id)
	} else if !templateModel {
		entry["supports_reasoning_effort_updates"] = false
	}
	if !templateModel {
		applyCodexClientSearchToolSupport(entry, id, false, providersForModel)
		return
	}
	if providersForModel != nil && !isPureCodexProvider(id, providersForModel) {
		entry["supports_search_tool"] = false
		entry["prefer_websockets"] = false
		entry["service_tiers"] = []any{}
		if _, exists := entry["supports_image_detail_original"]; exists {
			entry["supports_image_detail_original"] = false
		}
		resetCodexClientTemplateOptions(entry)
		return
	}
	applyCodexClientSearchToolSupport(entry, id, true, providersForModel)
}

func applyCodexGrammarCapability(entry, model map[string]any, id, version string, lookup ProvidersForModelFunc) {
	if version != "pi" {
		return
	}
	const field = "supports_openai_grammar_tools"
	entry[field] = false
	if lookup == nil || entry["apply_patch_tool_type"] != "freeform" || isCodexClientNonTextModel(id) {
		return
	}
	providers := lookup(id)
	if len(providers) == 0 {
		return
	}
	for _, provider := range providers {
		if !strings.EqualFold(strings.TrimSpace(provider), "codex") {
			return
		}
	}
	entry[field] = supportsGrammarText(entry, id) && grammarRouteAllowsText(model) &&
		grammarTargetAllowsText(registry.LookupModelInfo(id, "codex"))
}

func hasTextModality(values []string) bool {
	return slices.ContainsFunc(values, func(v string) bool { return strings.EqualFold(strings.TrimSpace(v), "text") })
}

func supportsGrammarText(entry map[string]any, id string) bool {
	input, _ := codexClientInputModalities(entry)
	return !isCodexClientNonTextModel(id) && hasTextModality(input)
}

func mediaOnly(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case registry.OpenAIImageModelType, "image", "video", "audio", "speech", "tts", "embedding":
		return true
	}
	return false
}

func grammarRouteAllowsText(model map[string]any) bool {
	if mediaOnly(stringModelValue(model, "type")) {
		return false
	}
	for _, key := range []string{
		"supportedInputModalities", "input_modalities", "supportedOutputModalities", "output_modalities",
	} {
		if raw, declared := model[key]; declared && !hasTextModality(codexModalities(raw)) {
			return false
		}
	}
	return true
}

func grammarTargetAllowsText(info *registry.ModelInfo) bool {
	return info == nil || !mediaOnly(info.Type) &&
		(len(info.SupportedInputModalities) == 0 || hasTextModality(info.SupportedInputModalities)) &&
		(len(info.SupportedOutputModalities) == 0 || hasTextModality(info.SupportedOutputModalities))
}

// HomeGrammarRoute checks one route before aliases with the same public ID are combined.
func HomeGrammarRoute(model map[string]any, target string) bool {
	return !isCodexClientNonTextModel(target) && grammarRouteAllowsText(model) &&
		grammarTargetAllowsText(registry.LookupStaticModelInfoByChannel(target, "codex"))
}

func applyCodexClientApplyPatchCapability(
	entry map[string]any,
	id string,
	capability ApplyPatchCapabilityForModelFunc,
) {
	if capability == nil {
		return
	}
	entry["apply_patch_tool_type"] = nil
	if isCodexClientNonTextModel(id) {
		return
	}
	if slices.Contains(codexModalities(entry["input_modalities"]), "text") && capability(strings.TrimSpace(id)) {
		entry["apply_patch_tool_type"] = "freeform"
	}
}

func resetCodexClientTemplateOptions(entry map[string]any) {
	entry["apply_patch_tool_type"] = nil
	entry["tool_mode"] = "direct"
	entry["use_responses_lite"] = false
	entry["upgrade"] = nil
	entry["availability_nux"] = nil
}

func isPureCodexProvider(id string, providersForModel ProvidersForModelFunc) bool {
	providers := codexClientProviders(id, providersForModel)
	if len(providers) == 0 {
		return false
	}
	for _, provider := range providers {
		if !strings.EqualFold(strings.TrimSpace(provider), "codex") {
			return false
		}
	}
	return true
}

func applyCodexClientSearchToolSupport(
	entry map[string]any,
	id string,
	templateModel bool,
	providersForModel ProvidersForModelFunc,
) {
	supportsSearch, _ := entry["supports_search_tool"].(bool)
	if !supportsSearch {
		return
	}
	if !templateModel {
		entry["supports_search_tool"] = false
		return
	}
	if providersForModel == nil {
		return
	}

	providers := codexClientProviders(id, providersForModel)
	if len(providers) == 0 {
		entry["supports_search_tool"] = false
		return
	}
	for _, provider := range providers {
		if !strings.EqualFold(strings.TrimSpace(provider), "codex") {
			entry["supports_search_tool"] = false
			return
		}
	}
}

func applyCodexClientModelMetadata(
	entry map[string]any,
	id string,
	model map[string]any,
	info *registry.ModelInfo,
	providersForModel ProvidersForModelFunc,
	optimizeMultiAgentV2 bool,
	clientVersion string,
) {
	displayName := stringModelValue(model, "display_name")
	description := stringModelValue(model, "description")
	contextWindow := intModelValue(model, "context_length")
	thinkingSupport := codexClientThinkingSupport(model)
	inputModalities, explicitInputModalities := codexClientInputModalities(model)

	entry["visibility"] = "list"
	entry["supported_in_api"] = true
	if info != nil {
		if displayName == "" && info.DisplayName != "" {
			displayName = info.DisplayName
		}
		if description == "" && info.Description != "" {
			description = info.Description
		}
		if contextWindow <= 0 && info.ContextLength > 0 {
			contextWindow = info.ContextLength
		}
		if info.Type == registry.OpenAIImageModelType {
			entry["visibility"] = "hide"
			delete(entry, "input_modalities")
			delete(entry, "supports_image_detail_original")
		}
		if thinkingSupport == nil {
			thinkingSupport = info.Thinking
		}
	}
	if info == nil || info.Type != registry.OpenAIImageModelType {
		if explicitInputModalities {
			applyCodexClientExplicitInputModalities(entry, inputModalities)
		} else {
			providers := codexClientProviders(id, providersForModel)
			baseline, _ := codexClientInputModalities(entry)
			applyCodexClientFilteredInputModalities(entry, filterCodexClientInputModalities(baseline, false))
			if !applyCodexRouteModalities(entry, id, info, providers) {
				applyCodexClientExplicitInputModalities(entry, nil)
			}
		}
	}
	if thinkingSupport == nil {
		thinkingSupport = &registry.ThinkingSupport{Levels: []string{}}
	}
	applyCodexClientThinkingMetadata(entry, thinkingSupport, clientVersion)

	if maxContextLength := intModelValue(model, "max_context_length"); maxContextLength > 0 {
		contextWindow = maxContextLength
	}

	if displayName == "" {
		displayName = id
	}
	if description == "" {
		description = id
	}

	entry["slug"] = id
	entry["display_name"] = displayName
	entry["description"] = description
	entry["prefer_websockets"] = false
	if optimizeMultiAgentV2 {
		entry["multi_agent_version"] = "v2"
	}
	entry["service_tiers"] = []any{}
	resetCodexClientTemplateOptions(entry)

	if contextWindow > 0 {
		entry["context_window"] = contextWindow
		entry["max_context_window"] = contextWindow
		if intModelValue(model, "max_context_length") > 0 {
			entry["max_context_length"] = contextWindow
		}
	}

	if plans, ok := model["available_in_plans"]; ok {
		entry["available_in_plans"] = cloneCodexClientModelValue(plans)
	}
	useCompactCodexClientInstructions(entry, model)
}

const codexClientFallbackInstructions = "You are Codex, a coding agent. You and the user share one workspace."

func useCompactCodexClientInstructions(entry, model map[string]any) {
	instructions := stringModelValue(model, "base_instructions")
	if instructions == "" {
		instructions = codexClientFallbackInstructions
	}
	entry["base_instructions"] = instructions
	entry["model_messages"] = map[string]any{
		"instructions_template":  instructions,
		"instructions_variables": nil,
		"approvals":              nil,
		"collaboration_modes":    nil,
		"auto_review":            nil,
		"permissions":            nil,
		"multi_agent":            nil,
	}
}

func codexClientThinkingSupport(model map[string]any) *registry.ThinkingSupport {
	raw, ok := model["thinking"]
	if !ok || raw == nil {
		return nil
	}
	switch thinking := raw.(type) {
	case *registry.ThinkingSupport:
		return thinking
	case registry.ThinkingSupport:
		return &thinking
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var thinking registry.ThinkingSupport
	if err = json.Unmarshal(data, &thinking); err != nil {
		return nil
	}
	return &thinking
}

func codexClientInputModalities(model map[string]any) ([]string, bool) {
	for _, key := range []string{"supportedInputModalities", "input_modalities"} {
		raw, exists := model[key]
		if !exists {
			continue
		}
		return codexModalities(raw), true
	}
	return nil, false
}

func codexModalities(raw any) []string {
	switch modalities := raw.(type) {
	case []string:
		return slices.Clone(modalities)
	case []any:
		result := make([]string, 0, len(modalities))
		for _, modality := range modalities {
			if value, ok := modality.(string); ok {
				result = append(result, value)
			}
		}
		return result
	}
	return nil
}

func applyCodexClientVisibilityOverride(entry map[string]any, id string) {
	if isCodexClientNonTextModel(id) {
		entry["visibility"] = "hide"
	}
}

func isCodexClientNonTextModel(id string) bool {
	target := strings.ToLower(strings.TrimSpace(id))
	if index := strings.LastIndex(target, "/"); index != -1 {
		target = strings.TrimSpace(target[index+1:])
	}
	if registry.IsOpenAIImageModel(target) {
		return true
	}
	switch target {
	case "grok-imagine-image-quality",
		"grok-imagine-image",
		"grok-imagine-image-2.0",
		"grok-imagine-video",
		"grok-imagine-video-1.5",
		"grok-imagine-video-1.5-preview",
		"grok-imagine-video-1.5-lite",
		"muse-image-1.0",
		"muse-image-2.0",
		"muse-voice-transcribe-1.0",
		"grok-tts",
		"grok-voice-tts-1.0":
		return true
	default:
		return false
	}
}

func applyCodexClientExplicitInputModalities(entry map[string]any, modalities []string) {
	applyCodexClientFilteredInputModalities(entry, filterCodexClientInputModalities(modalities, true))
}

func filterCodexClientInputModalities(modalities []string, declared bool) []any {
	codexModalities := make([]any, 0, 2)
	seen := make(map[string]struct{}, 2)
	for _, raw := range modalities {
		switch modality := strings.ToLower(strings.TrimSpace(raw)); modality {
		case "text", "image", "audio":
			if modality == "audio" && !declared {
				continue
			}
			if _, duplicate := seen[modality]; duplicate {
				continue
			}
			seen[modality] = struct{}{}
			codexModalities = append(codexModalities, modality)
		}
	}
	return codexModalities
}

func applyCodexClientFilteredInputModalities(entry map[string]any, modalities []any) {
	entry["input_modalities"] = modalities
	for _, modality := range modalities {
		if modality == "image" {
			entry["supports_image_detail_original"] = true
			return
		}
	}
	delete(entry, "supports_image_detail_original")
}

func applyCodexClientThinkingMetadata(entry map[string]any, thinking *registry.ThinkingSupport, clientVersion string) {
	if thinking == nil {
		return
	}

	levels := make([]any, 0, len(thinking.Levels))
	defaultLevel := ""
	firstLevel := ""
	for _, rawLevel := range thinking.Levels {
		level := normalizeCodexClientReasoningLevel(rawLevel, clientVersion)
		if level == "" {
			continue
		}
		if firstLevel == "" {
			firstLevel = level
		}
		if (defaultLevel == "" && level != "none") || level == "medium" {
			defaultLevel = level
		}
		levels = append(
			levels, map[string]any{
				"effort":      level,
				"description": codexClientReasoningDescription(level),
			},
		)
	}
	if len(levels) == 0 {
		entry["supported_reasoning_levels"] = levels
		delete(entry, "default_reasoning_level")
		return
	}
	if defaultLevel == "" {
		defaultLevel = firstLevel
	}

	entry["supported_reasoning_levels"] = levels
	entry["default_reasoning_level"] = defaultLevel
	applyCodexClientModes(entry, thinking)
}

func applyCodexClientModes(entry map[string]any, thinking *registry.ThinkingSupport) {
	levels, ok := entry["supported_reasoning_levels"].([]any)
	if !ok {
		return
	}
	modes := map[string]bool{"ultra": slices.Contains(thinking.Levels, "ultra")}
	for _, mode := range thinking.Modes {
		modes[strings.ToLower(strings.TrimSpace(mode))] = true
	}
	regular := levels[:0]
	for _, raw := range levels {
		level, _ := raw.(map[string]any)
		switch stringModelValue(level, "effort") {
		case "ultra", "persistent":
			continue
		}
		regular = append(regular, raw)
	}
	if len(regular) > 0 {
		for _, mode := range []string{"ultra", "persistent"} {
			if modes[mode] {
				regular = append(
					regular, map[string]any{
						"effort": mode, "description": codexClientReasoningDescription(mode),
					},
				)
			}
		}
	}
	entry["supported_reasoning_levels"] = regular
}

func sanitizeCodexClientReasoningMetadata(entry map[string]any, clientVersion string) {
	rawLevels, ok := entry["supported_reasoning_levels"].([]any)
	if !ok {
		return
	}

	levels := make([]any, 0, len(rawLevels))
	allowedDefaults := make(map[string]struct{}, len(rawLevels))
	for _, rawLevelEntry := range rawLevels {
		levelEntry, ok := rawLevelEntry.(map[string]any)
		if !ok {
			continue
		}
		level := normalizeCodexClientReasoningLevel(stringModelValue(levelEntry, "effort"), clientVersion)
		if level == "" {
			continue
		}
		if level == "persistent" {
			messages, _ := entry["model_messages"].(map[string]any)
			budget, _ := messages["persistent_turn_budget"].(map[string]any)
			if stringModelValue(messages, "persistent_instructions") == "" ||
				intModelValue(budget, "budget_seconds") <= 0 {
				continue
			}
		}
		clonedEntry := cloneCodexClientModelMap(levelEntry)
		clonedEntry["effort"] = level
		levels = append(levels, clonedEntry)
		allowedDefaults[level] = struct{}{}
	}

	if len(levels) == 0 {
		entry["supported_reasoning_levels"] = levels
		delete(entry, "default_reasoning_level")
		return
	}

	defaultLevel := normalizeCodexClientReasoningLevel(
		stringModelValue(entry, "default_reasoning_level"), clientVersion,
	)
	if _, ok := allowedDefaults[defaultLevel]; !ok || defaultLevel == "ultra" || defaultLevel == "persistent" {
		defaultLevel = stringModelValue(levels[0].(map[string]any), "effort")
	}

	entry["supported_reasoning_levels"] = levels
	entry["default_reasoning_level"] = defaultLevel
}

func normalizeCodexClientReasoningLevel(rawLevel string, clientVersion string) string {
	level := strings.ToLower(strings.TrimSpace(rawLevel))
	if level == "persistent" {
		if cmp, ok := compareDottedVersions(clientVersion, "0.177.0"); ok && cmp < 0 {
			return ""
		}
	}
	if !supportsExtendedReasoningLevels(clientVersion) {
		if _, ok := codexClientLegacyAllowedReasoningLevels[level]; !ok {
			return ""
		}
		return level
	}
	if _, ok := codexClientAllowedReasoningLevels[level]; !ok {
		return ""
	}
	return level
}

// supportsExtendedReasoningLevels reports whether the client supports the max and ultra levels.
// Empty or unparseable versions preserve modern capabilities.
func supportsExtendedReasoningLevels(clientVersion string) bool {
	clientVersion = strings.TrimSpace(clientVersion)
	if clientVersion == "" {
		return true
	}
	cmp, ok := compareDottedVersions(clientVersion, "0.144.0")
	if !ok {
		return true
	}
	return cmp >= 0
}

func parseDottedVersion(version string) []int64 {
	version = strings.TrimSpace(version)
	if strings.HasPrefix(version, "v") || strings.HasPrefix(version, "V") {
		version = version[1:]
	}
	if index := strings.IndexAny(version, "-+"); index != -1 {
		version = version[:index]
	}
	parts := strings.Split(version, ".")
	numbers := make([]int64, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		number, errParse := strconv.ParseInt(part, 10, 64)
		if errParse != nil || number < 0 {
			return nil
		}
		numbers = append(numbers, number)
	}
	return numbers
}

func compareDottedVersions(left, right string) (int, bool) {
	leftNumbers := parseDottedVersion(left)
	rightNumbers := parseDottedVersion(right)
	if len(leftNumbers) == 0 || len(rightNumbers) == 0 {
		return 0, false
	}
	maxLength := max(len(rightNumbers), len(leftNumbers))
	for index := range maxLength {
		var leftValue, rightValue int64
		if index < len(leftNumbers) {
			leftValue = leftNumbers[index]
		}
		if index < len(rightNumbers) {
			rightValue = rightNumbers[index]
		}
		if leftValue < rightValue {
			return -1, true
		}
		if leftValue > rightValue {
			return 1, true
		}
	}
	return 0, true
}

func codexClientReasoningDescription(level string) string {
	switch level {
	case "none":
		return "No reasoning"
	case "minimal":
		return "Fastest responses with minimal reasoning"
	case "low":
		return "Fast responses with lighter reasoning"
	case "medium":
		return "Balances speed and reasoning depth for everyday tasks"
	case "high":
		return "Greater reasoning depth for complex problems"
	case "xhigh":
		return "Extra high reasoning depth for complex problems"
	case "max":
		return "Maximum available reasoning depth for complex problems"
	case "ultra":
		return "Maximum reasoning with automatic task delegation"
	case "persistent":
		return "Continue working on long tasks"
	default:
		return level
	}
}

func codexClientModelPriority(model map[string]any) int {
	if priority, ok := model["priority"].(int); ok {
		return priority
	}
	if priority, ok := model["priority"].(float64); ok {
		return int(priority)
	}
	return 100
}

func stringModelValue(model map[string]any, key string) string {
	if model == nil {
		return ""
	}
	value, ok := model[key]
	if !ok {
		return ""
	}
	if s, ok := value.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func intModelValue(model map[string]any, key string) int {
	if model == nil {
		return 0
	}
	switch value := model[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}

func cloneCodexClientModelMap(model map[string]any) map[string]any {
	if model == nil {
		return nil
	}
	cloned := make(map[string]any, len(model))
	for key, value := range model {
		cloned[key] = cloneCodexClientModelValue(value)
	}
	return cloned
}

func cloneCodexClientModelValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneCodexClientModelMap(typed)
	case []any:
		cloned := make([]any, len(typed))
		for i, entry := range typed {
			cloned[i] = cloneCodexClientModelValue(entry)
		}
		return cloned
	case []string:
		return append([]string(nil), typed...)
	default:
		return value
	}
}
