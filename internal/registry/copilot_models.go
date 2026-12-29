package registry

import (
	"slices"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
)

// CopilotRoute is immutable, private to the account's model registration.
type CopilotRoute struct {
	ModelID           string
	Endpoint          string
	Binding           [32]byte
	ExpiresAt         time.Time
	Adaptive          string
	NoTools           bool
	Grok              bool
	AdaptiveBinding   bool
	DefaultToolChoice string
	DefaultEffort     string
	DefaultBudget     int
	DefaultMaxTokens  int
	DefaultVerbosity  string
	NonStreamingLimit int
}

type copilotModelProfile struct {
	CopilotRoute
	levels string
}

var copilotProfiles = func() map[string]copilotModelProfile {
	m := make(map[string]copilotModelProfile)
	add := func(route CopilotRoute, levels, ids string) {
		for id := range strings.FieldsSeq(ids) {
			route.ModelID = id
			m[id] = copilotModelProfile{route, levels}
		}
	}
	const extended = "low medium high xhigh max"
	messages := CopilotRoute{
		Endpoint: copilot.MessagesEndpoint, Adaptive: "adaptive_only", DefaultEffort: "medium",
		NonStreamingLimit: 16000,
	}
	messages.DefaultMaxTokens = 32000
	add(messages, extended, "claude-fable-5 claude-fable-5.1")
	messages.DefaultMaxTokens = 48000
	add(messages, extended, "claude-fable-5.2 claude-opus-5.5 claude-opus-5.6")
	messages.DefaultMaxTokens = 128000
	add(messages, extended, "claude-haiku-5.5")
	messages.DefaultMaxTokens = 64000
	add(messages, extended, "claude-sonnet-5.5 claude-sonnet-5.6")
	messages.Adaptive = "required"
	add(messages, extended, "claude-sonnet-5")
	messages.DefaultMaxTokens = 32000
	add(messages, extended, "claude-opus-4.8-fast")
	messages.DefaultMaxTokens, messages.DefaultEffort = 0, ""
	add(messages, extended, "claude-opus-5")
	messages.Adaptive, messages.DefaultBudget, messages.DefaultMaxTokens = "", 1024, 8192
	add(messages, "", "claude-haiku-4.5")

	chat := CopilotRoute{Endpoint: copilot.ChatEndpoint, DefaultEffort: "medium"}
	add(chat, "low medium high", "gemini-4-argon gemini-4-carbon gemini-4-hydrogen gemini-4-neon")
	add(chat, "minimal low medium high xhigh", "gemini-helium")
	chat.DefaultEffort = "high"
	add(chat, "low high max", "kimi-k3")

	responses := CopilotRoute{Endpoint: copilot.ResponsesEndpoint, DefaultEffort: "medium", DefaultVerbosity: "low"}
	add(responses, "low medium high xhigh", "gpt-5.3-codex")
	add(responses, "none "+extended, "gpt-5.6-luna gpt-5.6-sol gpt-6-luna gpt-6-sol")
	add(
		responses, extended,
		"gpt-6-astra gpt-6.1-sol gpt-6.1-terra gpt-6.2-astra gpt-6.2-sol mai-code-2 mai-code-2-flash",
	)
	responses.DefaultVerbosity = ""
	add(responses, "low medium high", "mai-code-1.1-flash")
	responses.Grok = true
	add(responses, "low medium high xhigh", "grok-4.6")
	responses.DefaultEffort = "high"
	add(responses, "low medium high xhigh", "grok-4.7")
	return m
}()

// HasCopilotModel reports whether the exact public ID is currently registered for Copilot.
func (r *ModelRegistry) HasCopilotModel(modelID string) bool {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	entry := r.models[modelID]
	return entry != nil && entry.Providers[copilot.Provider] > 0
}

// GetCopilotModelForClient matches a literal public or native ID in an account's catalog.
func (r *ModelRegistry) GetCopilotModelForClient(clientID, modelID string) *ModelInfo {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if r.clientProviders[clientID] != copilot.Provider {
		return nil
	}
	infos := r.clientModelInfos[clientID]
	if info := infos[modelID]; info != nil && info.CopilotRoute != nil {
		return cloneModelInfo(info)
	}
	for _, info := range infos {
		if info != nil && info.CopilotRoute != nil && info.CopilotRoute.ModelID == modelID {
			return cloneModelInfo(info)
		}
	}
	return nil
}

// CopilotModelPreset describes a known protocol without asserting account entitlement.
func CopilotModelPreset(id string) *ModelInfo {
	profile, ok := copilotProfiles[id]
	if !ok {
		return nil
	}
	info := &ModelInfo{
		ID: id, CatalogName: id, Object: "model", Type: copilot.Provider, OwnedBy: copilot.Provider,
		SupportedInputModalities: []string{"TEXT", "IMAGE"}, CopilotRoute: &profile.CopilotRoute,
	}
	switch id {
	case "claude-opus-5.6", "claude-sonnet-5.6":
		info.CopilotRoute.AdaptiveBinding = true
		info.ContextLength, info.InputTokenLimit = 1000000, 1000000
		info.MaxCompletionTokens, info.OutputTokenLimit = 128000, 128000
		info.DisplayName = "Claude Opus 5.6"
		if id == "claude-sonnet-5.6" {
			info.DisplayName, info.InputTokenLimit = "Claude Sonnet 5.6", 936000
		}
	case "gemini-helium":
		info.CopilotRoute.DefaultToolChoice = "validated"
		info.DisplayName = "Gemini Helium"
		info.ContextLength, info.InputTokenLimit = 1048576, 983040
		info.MaxCompletionTokens, info.OutputTokenLimit = 65536, 65536
	}
	if levels := strings.Fields(profile.levels); len(levels) > 0 {
		info.Thinking = &ThinkingSupport{Levels: levels, ZeroAllowed: slices.Contains(levels, "none")}
	} else if profile.DefaultBudget > 0 {
		info.Thinking = &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true}
	}
	return info
}

func CopilotModelPresets() []*ModelInfo {
	ids := make([]string, 0, len(copilotProfiles))
	for id := range copilotProfiles {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	models := make([]*ModelInfo, 0, len(ids))
	for _, id := range ids {
		models = append(models, CopilotModelPreset(id))
	}
	return models
}
