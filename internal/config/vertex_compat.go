package config

import (
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
)

// VertexCompatKey represents the configuration for Vertex AI-compatible API keys.
// This supports third-party services that use Vertex AI-style endpoint paths
// (/publishers/google/models/{model}:streamGenerateContent) but authenticate
// with simple API keys instead of Google Cloud service account credentials.
//
// Example services: zenmux.ai and similar Vertex-compatible providers.
type VertexCompatKey struct {
	// APIKey is the authentication key for accessing the Vertex-compatible API.
	// Maps to the x-goog-api-key header.
	APIKey string `yaml:"api-key" json:"api-key"`

	StreamFunctionCallArguments bool `yaml:"stream-function-call-arguments,omitempty" json:"stream-function-call-arguments,omitempty"`

	// Interactions 为此凭证启用 Vertex 原生 Interactions 路由，nil 和 false 保持原路径
	Interactions *bool `yaml:"interactions,omitempty" json:"interactions,omitempty"`

	// OpenAPI 覆盖按模型发布者自动选择的接口
	OpenAPI *bool `yaml:"openapi,omitempty" json:"openapi,omitempty"`

	// OpenAPILocation 指定 OpenAPI 请求使用的区域
	OpenAPILocation string `yaml:"openapi-location,omitempty" json:"openapi-location,omitempty"`

	// Priority controls selection preference when multiple credentials match.
	// Higher values are preferred; defaults to 0.
	Priority int `yaml:"priority,omitempty" json:"priority,omitempty"`

	// Weight controls proportional selection under weighted-round-robin.
	// An omitted value defaults to 1; non-positive values exclude this credential; maximum 1,000,000.
	Weight *int `yaml:"weight,omitempty" json:"weight,omitempty"`

	// Prefix optionally namespaces model aliases for this credential (e.g., "teamA/vertex-pro").
	Prefix string `yaml:"prefix,omitempty" json:"prefix,omitempty"`

	// BaseURL optionally overrides the Vertex-compatible API endpoint.
	// The executor will append "/v1/publishers/google/models/{model}:action" to this.
	// When empty, requests fall back to the default Vertex API base URL.
	BaseURL string `yaml:"base-url,omitempty" json:"base-url,omitempty"`

	// ProxyURL optionally overrides the global proxy for this API key.
	ProxyURL string `yaml:"proxy-url,omitempty" json:"proxy-url,omitempty"`

	// Headers optionally adds extra HTTP headers for requests sent with this key.
	// Commonly used for cookies, user-agent, and other authentication headers.
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`

	// Models defines the model configurations including aliases for routing.
	Models []VertexCompatModel `yaml:"models,omitempty" json:"models,omitempty"`

	// ExcludedModels lists model IDs that should be excluded for this provider.
	ExcludedModels []string `yaml:"excluded-models,omitempty" json:"excluded-models,omitempty"`

	// DisableCooling 覆盖全局冷却策略，nil 继承，false 明确启用冷却
	DisableCooling *bool `yaml:"disable-cooling,omitempty" json:"disable-cooling,omitempty"`

	// RequestRetry 指定额外重试轮数，nil 或负值继承，零禁用额外重试
	RequestRetry   *int                       `yaml:"request-retry,omitempty" json:"request-retry,omitempty"`
	ConnectionPool *ProxyConnectionPoolConfig `yaml:"connection-pool,omitempty" json:"connection-pool,omitempty"`

	// RequestScopedErrors controls how errors from this credential affect retries and cooldown.
	RequestScopedErrors []RequestScopedErrorRule `yaml:"request-scoped-errors,omitempty" json:"request-scoped-errors,omitempty"`
}

func (k VertexCompatKey) GetAPIKey() string  { return k.APIKey }
func (k VertexCompatKey) GetBaseURL() string { return k.BaseURL }

func (k VertexCompatKey) DedupKey() [3]string {
	return [3]string{strings.TrimSpace(k.APIKey), strings.TrimSpace(k.BaseURL), k.ConnectionPool.Identity()}
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (k VertexCompatKey) GetPrefix() string { return k.Prefix }

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (k VertexCompatKey) GetProxyURL() string { return k.ProxyURL }

// VertexCompatModel represents a model configuration for Vertex compatibility,
// including the actual model name and its alias for API routing.
type VertexCompatModel struct {
	// Name is the actual model name used by the external provider.
	Name string `yaml:"name" json:"name"`

	// Alias is the model name alias that clients will use to reference this model.
	Alias string `yaml:"alias" json:"alias"`

	// DisplayName is the optional human-readable name shown in model catalogs.
	DisplayName string `yaml:"display-name,omitempty" json:"display-name,omitempty"`

	MaxContextLength int `yaml:"max-context-length,omitempty" json:"max-context-length,omitempty"`

	// ForceMapping rewrites the response model to the configured alias.
	ForceMapping bool `yaml:"force-mapping,omitempty" json:"force-mapping,omitempty"`

	// OpenAPI 优先于凭证级设置，nil 继承凭证的行为
	OpenAPI *bool `yaml:"openapi,omitempty" json:"openapi,omitempty"`

	// Thinking overrides the upstream model's thinking capability.
	Thinking *registry.ThinkingSupport `yaml:"thinking,omitempty" json:"thinking,omitempty"`
}

func (m VertexCompatModel) GetMaxContextLength() int { return m.MaxContextLength }
func (m VertexCompatModel) GetName() string          { return m.Name }
func (m VertexCompatModel) GetAlias() string         { return m.Alias }
func (m VertexCompatModel) GetForceMapping() bool    { return m.ForceMapping }
func (m VertexCompatModel) GetDisplayName() string   { return m.DisplayName }
func (m VertexCompatModel) GetThinking() *registry.ThinkingSupport {
	return m.Thinking
}

// SanitizeVertexCompatKeys deduplicates and normalizes Vertex-compatible API key credentials.
func (cfg *Config) SanitizeVertexCompatKeys() {
	if cfg == nil {
		return
	}

	seen := make(map[[3]string]struct{}, len(cfg.VertexCompatAPIKey))
	out := cfg.VertexCompatAPIKey[:0]
	for i := range cfg.VertexCompatAPIKey {
		entry := cfg.VertexCompatAPIKey[i]
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		if entry.APIKey == "" {
			continue
		}
		entry.Prefix = NormalizeModelPrefix(entry.Prefix)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		entry.OpenAPILocation = strings.TrimSpace(entry.OpenAPILocation)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		entry.RequestScopedErrors = sanitizeRequestScopedErrorRules(entry.RequestScopedErrors)

		sanitizedModels := make([]VertexCompatModel, 0, len(entry.Models))
		for _, model := range entry.Models {
			model.Name = strings.TrimSpace(model.Name)
			if model.Name == "" {
				continue
			}
			model.Alias = strings.TrimSpace(model.Alias)
			if model.Alias == "" {
				model.Alias = model.Name
			}
			sanitizedModels = append(sanitizedModels, model)
		}
		entry.Models = sanitizedModels

		uniqueKey := entry.DedupKey()
		if _, exists := seen[uniqueKey]; exists {
			continue
		}
		seen[uniqueKey] = struct{}{}
		out = append(out, entry)
	}
	cfg.VertexCompatAPIKey = out
}
