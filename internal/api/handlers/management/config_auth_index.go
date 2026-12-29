package management

import (
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

type configAuthIndexViews struct {
	gemini         []string
	interactions   []string
	claude         []string
	codex          []string
	meta           []string
	xai            []string
	vertex         []string
	openAIEntries  [][]string
	openAIFallback []string
}

type configAuthIndexResponse struct {
	Gemini         []string   `json:"gemini"`
	Interactions   []string   `json:"interactions"`
	Claude         []string   `json:"claude"`
	Codex          []string   `json:"codex"`
	Meta           []string   `json:"meta"`
	XAI            []string   `json:"xai"`
	Vertex         []string   `json:"vertex"`
	OpenAIEntries  [][]string `json:"openai-entries"`
	OpenAIFallback []string   `json:"openai-fallback"`
}

func (views configAuthIndexViews) response() configAuthIndexResponse {
	return configAuthIndexResponse{
		Gemini:         views.gemini,
		Interactions:   views.interactions,
		Claude:         views.claude,
		Codex:          views.codex,
		Meta:           views.meta,
		XAI:            views.xai,
		Vertex:         views.vertex,
		OpenAIEntries:  views.openAIEntries,
		OpenAIFallback: views.openAIFallback,
	}
}

type geminiKeyWithAuthIndex struct {
	config.GeminiKey
	AuthIndex string `json:"auth-index,omitempty"`
	AliasRef  string `json:"alias-ref,omitempty"`
}

type claudeKeyWithAuthIndex struct {
	config.ClaudeKey
	AuthIndex string `json:"auth-index,omitempty"`
	AliasRef  string `json:"alias-ref,omitempty"`
}

type codexKeyWithAuthIndex struct {
	config.CodexKey
	AuthIndex string `json:"auth-index,omitempty"`
	AliasRef  string `json:"alias-ref,omitempty"`
}

type xaiKeyWithAuthIndex struct {
	config.XAIKey
	AuthIndex string `json:"auth-index,omitempty"`
	AliasRef  string `json:"alias-ref,omitempty"`
}

type vertexCompatKeyWithAuthIndex struct {
	config.VertexCompatKey
	AuthIndex string `json:"auth-index,omitempty"`
	AliasRef  string `json:"alias-ref,omitempty"`
}

type openAICompatibilityAPIKeyWithAuthIndex struct {
	config.OpenAICompatibilityAPIKey
	AuthIndex string `json:"auth-index,omitempty"`
	AliasRef  string `json:"alias-ref,omitempty"`
}

type openAICompatibilityWithAuthIndex struct {
	Name                  string                                   `json:"name"`
	Priority              int                                      `json:"priority,omitempty"`
	Disabled              bool                                     `json:"disabled,omitempty"`
	Prefix                string                                   `json:"prefix,omitempty"`
	BaseURL               string                                   `json:"base-url"`
	APIKeyEntries         []openAICompatibilityAPIKeyWithAuthIndex `json:"api-key-entries,omitempty"`
	Models                []config.OpenAICompatibilityModel        `json:"models,omitempty"`
	Headers               map[string]string                        `json:"headers,omitempty"`
	APIFormat             config.OpenAIAPIFormat                   `json:"api-format,omitempty"`
	SupportPromptCacheKey bool                                     `json:"support-prompt-cache-key,omitempty"`
	DisableCooling        *bool                                    `json:"disable-cooling,omitempty"`
	RequestRetry          *int                                     `json:"request-retry,omitempty"`
	RequestScopedErrors   []config.RequestScopedErrorRule          `json:"request-scoped-errors,omitempty"`
	ConnectionPool        *config.ProxyConnectionPoolConfig        `json:"connection-pool,omitempty"`
	AuthIndex             string                                   `json:"auth-index,omitempty"`
}

func (h *Handler) buildConfigAuthIndexViews(cfg *config.Config) configAuthIndexViews {
	if h == nil || cfg == nil {
		return configAuthIndexViews{}
	}

	liveIndexByID := map[string]string{}
	if h.authManager != nil {
		for _, auth := range h.authManager.List() {
			if auth == nil || strings.TrimSpace(auth.ID) == "" {
				continue
			}
			auth.EnsureIndex()
			if auth.Index == "" {
				continue
			}
			liveIndexByID[auth.ID] = auth.Index
		}
	}

	views := configAuthIndexViews{
		gemini:         make([]string, len(cfg.GeminiKey)),
		interactions:   make([]string, len(cfg.InteractionsKey)),
		claude:         make([]string, len(cfg.ClaudeKey)),
		codex:          make([]string, len(cfg.CodexKey)),
		meta:           make([]string, len(cfg.MetaKey)),
		xai:            make([]string, len(cfg.XAIKey)),
		vertex:         make([]string, len(cfg.VertexCompatAPIKey)),
		openAIEntries:  make([][]string, len(cfg.OpenAICompatibility)),
		openAIFallback: make([]string, len(cfg.OpenAICompatibility)),
	}

	auths, errSynthesize := synthesizer.NewConfigSynthesizer().Synthesize(
		&synthesizer.SynthesisContext{
			Config:      cfg,
			Now:         time.Now(),
			IDGenerator: synthesizer.NewStableIDGenerator(),
		},
	)
	if errSynthesize != nil {
		return views
	}

	for i, group := range cfg.OpenAICompatibility {
		if !group.Disabled && len(group.APIKeyEntries) != 0 {
			views.openAIEntries[i] = make([]string, len(group.APIKeyEntries))
		}
	}
	for _, auth := range auths {
		if auth == nil || auth.ID == "" {
			continue
		}
		position, err := strconv.Atoi(auth.Attributes[coreauth.AttributeConfigIndex])
		if err != nil || position < 0 {
			continue
		}
		index := liveIndexByID[auth.ID]
		var indexes []string
		switch {
		case strings.HasPrefix(auth.ID, "gemini:apikey:"):
			indexes = views.gemini
		case strings.HasPrefix(auth.ID, "gemini-interactions:apikey:"):
			indexes = views.interactions
		case strings.HasPrefix(auth.ID, "claude:apikey:"):
			indexes = views.claude
		case strings.HasPrefix(auth.ID, "codex:apikey:"):
			indexes = views.codex
		case strings.HasPrefix(auth.ID, "meta:apikey:"):
			indexes = views.meta
		case strings.HasPrefix(auth.ID, "xai:apikey:"):
			indexes = views.xai
		case strings.HasPrefix(auth.ID, "vertex:apikey:"):
			indexes = views.vertex
		case strings.HasPrefix(auth.ID, "openai-compatibility:") && position < len(views.openAIEntries):
			if keyIndex, err := strconv.Atoi(auth.Attributes[synthesizer.ConfigAPIKeyEntryIndex]); err == nil {
				indexes = views.openAIEntries[position]
				position = keyIndex
			} else {
				indexes = views.openAIFallback
			}
		}
		if position >= 0 && position < len(indexes) {
			indexes[position] = index
		}
	}

	return views
}

func (h *Handler) geminiKeysWithAuthIndex() []geminiKeyWithAuthIndex {
	cfg := h.configSnapshot()
	if cfg == nil {
		return nil
	}
	views := h.buildConfigAuthIndexViews(cfg)
	out := make([]geminiKeyWithAuthIndex, len(cfg.GeminiKey))
	for i := range cfg.GeminiKey {
		out[i] = geminiKeyWithAuthIndex{
			GeminiKey: cfg.GeminiKey[i],
			AuthIndex: views.gemini[i],
			AliasRef:  providerKeyAliasReference(cfg.GeminiKey[i].APIKey),
		}
	}
	return out
}

func (h *Handler) interactionsKeysWithAuthIndex() []geminiKeyWithAuthIndex {
	cfg := h.configSnapshot()
	if cfg == nil {
		return nil
	}
	views := h.buildConfigAuthIndexViews(cfg)
	out := make([]geminiKeyWithAuthIndex, len(cfg.InteractionsKey))
	for i := range cfg.InteractionsKey {
		out[i] = geminiKeyWithAuthIndex{
			GeminiKey: cfg.InteractionsKey[i],
			AuthIndex: views.interactions[i],
			AliasRef:  providerKeyAliasReference(cfg.InteractionsKey[i].APIKey),
		}
	}
	return out
}

func (h *Handler) claudeKeysWithAuthIndex() []claudeKeyWithAuthIndex {
	cfg := h.configSnapshot()
	if cfg == nil {
		return nil
	}
	views := h.buildConfigAuthIndexViews(cfg)
	out := make([]claudeKeyWithAuthIndex, len(cfg.ClaudeKey))
	for i := range cfg.ClaudeKey {
		out[i] = claudeKeyWithAuthIndex{
			ClaudeKey: cfg.ClaudeKey[i],
			AuthIndex: views.claude[i],
			AliasRef:  providerKeyAliasReference(cfg.ClaudeKey[i].APIKey),
		}
	}
	return out
}

func (h *Handler) codexKeysWithAuthIndex() []codexKeyWithAuthIndex {
	cfg := h.configSnapshot()
	if cfg == nil {
		return nil
	}
	views := h.buildConfigAuthIndexViews(cfg)
	out := make([]codexKeyWithAuthIndex, len(cfg.CodexKey))
	for i := range cfg.CodexKey {
		out[i] = codexKeyWithAuthIndex{
			CodexKey:  cfg.CodexKey[i],
			AuthIndex: views.codex[i],
			AliasRef:  providerKeyAliasReference(cfg.CodexKey[i].APIKey),
		}
	}
	return out
}

func (h *Handler) metaKeysWithAuthIndex() []codexKeyWithAuthIndex {
	cfg := h.configSnapshot()
	if cfg == nil {
		return nil
	}
	views := h.buildConfigAuthIndexViews(cfg)
	out := make([]codexKeyWithAuthIndex, len(cfg.MetaKey))
	for i := range cfg.MetaKey {
		out[i] = codexKeyWithAuthIndex{
			CodexKey:  cfg.MetaKey[i],
			AuthIndex: views.meta[i],
			AliasRef:  providerKeyAliasReference(cfg.MetaKey[i].APIKey),
		}
	}
	return out
}

func (h *Handler) xaiKeysWithAuthIndex() []xaiKeyWithAuthIndex {
	cfg := h.configSnapshot()
	if cfg == nil {
		return nil
	}
	views := h.buildConfigAuthIndexViews(cfg)
	out := make([]xaiKeyWithAuthIndex, len(cfg.XAIKey))
	for i := range cfg.XAIKey {
		out[i] = xaiKeyWithAuthIndex{
			XAIKey:    cfg.XAIKey[i],
			AuthIndex: views.xai[i],
			AliasRef:  providerKeyAliasReference(cfg.XAIKey[i].APIKey),
		}
	}
	return out
}

func (h *Handler) vertexCompatKeysWithAuthIndex() []vertexCompatKeyWithAuthIndex {
	cfg := h.configSnapshot()
	if cfg == nil {
		return nil
	}
	views := h.buildConfigAuthIndexViews(cfg)
	out := make([]vertexCompatKeyWithAuthIndex, len(cfg.VertexCompatAPIKey))
	for i := range cfg.VertexCompatAPIKey {
		out[i] = vertexCompatKeyWithAuthIndex{
			VertexCompatKey: cfg.VertexCompatAPIKey[i],
			AuthIndex:       views.vertex[i],
			AliasRef:        providerKeyAliasReference(cfg.VertexCompatAPIKey[i].APIKey),
		}
	}
	return out
}

func (h *Handler) openAICompatibilityWithAuthIndex() []openAICompatibilityWithAuthIndex {
	cfg := h.configSnapshot()
	if cfg == nil {
		return nil
	}

	views := h.buildConfigAuthIndexViews(cfg)
	normalized := normalizedOpenAICompatibilityEntries(cfg.OpenAICompatibility)
	out := make([]openAICompatibilityWithAuthIndex, len(normalized))
	for i := range normalized {
		entry := normalized[i]
		response := openAICompatibilityWithAuthIndex{
			Name:                  entry.Name,
			Priority:              entry.Priority,
			Disabled:              entry.Disabled,
			Prefix:                entry.Prefix,
			BaseURL:               entry.BaseURL,
			Models:                entry.Models,
			Headers:               entry.Headers,
			APIFormat:             entry.APIFormat,
			SupportPromptCacheKey: entry.SupportPromptCacheKey,
			DisableCooling:        entry.DisableCooling,
			RequestRetry:          entry.RequestRetry,
			RequestScopedErrors:   entry.RequestScopedErrors,
			ConnectionPool:        entry.ConnectionPool,
			AuthIndex:             views.openAIFallback[i],
		}
		if len(entry.APIKeyEntries) > 0 {
			response.APIKeyEntries = make([]openAICompatibilityAPIKeyWithAuthIndex, len(entry.APIKeyEntries))
			for j := range entry.APIKeyEntries {
				authIndex := ""
				if i < len(views.openAIEntries) && j < len(views.openAIEntries[i]) {
					authIndex = views.openAIEntries[i][j]
				}
				response.APIKeyEntries[j] = openAICompatibilityAPIKeyWithAuthIndex{
					OpenAICompatibilityAPIKey: entry.APIKeyEntries[j],
					AuthIndex:                 authIndex,
					AliasRef:                  providerKeyAliasReference(entry.APIKeyEntries[j].APIKey),
				}
			}
		}
		out[i] = response
	}
	return out
}
