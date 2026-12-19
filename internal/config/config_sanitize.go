package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// ConfiguredProviderKeyRows returns the credential key values in config order, including disabled providers.
func (cfg *Config) ConfiguredProviderKeyRows() map[string][][]string {
	rows := map[string][][]string{
		"gemini-api-key":       singleProviderKeyRows(cfg.GeminiKey),
		"interactions-api-key": singleProviderKeyRows(cfg.InteractionsKey),
		"claude-api-key":       singleProviderKeyRows(cfg.ClaudeKey),
		"codex-api-key":        singleProviderKeyRows(cfg.CodexKey),
		"meta-api-key":         singleProviderKeyRows(cfg.MetaKey),
		"xai-api-key":          singleProviderKeyRows(cfg.XAIKey),
		"vertex-api-key":       singleProviderKeyRows(cfg.VertexCompatAPIKey),
	}
	compatibility := make([][]string, len(cfg.OpenAICompatibility))
	for i, provider := range cfg.OpenAICompatibility {
		for _, entry := range provider.APIKeyEntries {
			compatibility[i] = append(compatibility[i], entry.APIKey)
		}
	}
	rows["openai-compatibility"] = compatibility
	return rows
}

func singleProviderKeyRows[T interface{ GetAPIKey() string }](rows []T) [][]string {
	keys := make([][]string, len(rows))
	for i, row := range rows {
		keys[i] = []string{row.GetAPIKey()}
	}
	return keys
}

// sanitizePayloadRules validates raw JSON payload rule params and drops invalid rules.
func (cfg *Config) sanitizePayloadRules() {
	if cfg == nil {
		return
	}
	cfg.Payload.DefaultRaw = sanitizePayloadRawRules(cfg.Payload.DefaultRaw, "default-raw")
	cfg.Payload.OverrideRaw = sanitizePayloadRawRules(cfg.Payload.OverrideRaw, "override-raw")
}

func sanitizePayloadRawRules(rules []PayloadRule, section string) []PayloadRule {
	if len(rules) == 0 {
		return rules
	}
	out := make([]PayloadRule, 0, len(rules))
	for i := range rules {
		rule := rules[i]
		if len(rule.Params) == 0 {
			continue
		}
		if path, invalid := InvalidRawPayloadParam(rule); invalid {
			log.WithFields(
				log.Fields{
					"section": section, "rule_index": i + 1, "param": path,
				},
			).Warn("payload rule dropped: invalid raw JSON")
			continue
		}
		out = append(out, rule)
	}
	return out
}

// InvalidRawPayloadParam identifies an invalid JSON fragment without returning its content.
func InvalidRawPayloadParam(rule PayloadRule) (string, bool) {
	var first string
	var invalid bool
	for path, value := range rule.Params {
		if raw, ok := payloadRawString(value); ok && !json.Valid(bytes.TrimSpace(raw)) && (!invalid || path < first) {
			first, invalid = path, true
		}
	}
	return first, invalid
}

func payloadRawString(value any) ([]byte, bool) {
	switch typed := value.(type) {
	case string:
		return []byte(typed), true
	case []byte:
		return typed, true
	default:
		return nil, false
	}
}

// SanitizeOAuthModelAlias normalizes and deduplicates global OAuth model name aliases.
// It trims whitespace, normalizes channel keys to lower-case, drops empty entries,
// allows multiple aliases per upstream name, and ensures aliases are unique within each channel.
func (cfg *Config) SanitizeOAuthModelAlias() {
	if cfg == nil || len(cfg.OAuthModelAlias) == 0 {
		return
	}
	cfg.OAuthModelAlias = SanitizeOAuthModelAliasMap(cfg.OAuthModelAlias)
}

// groupOAuthChannels keeps all entries when multiple keys name the same channel.
// Original key order is lexical so first- and last-match rules are deterministic.
func groupOAuthChannels[T any](entries map[string][]T) map[string][]T {
	grouped := make(map[string][]T, len(entries))
	for _, raw := range slices.Sorted(maps.Keys(entries)) {
		channel := strings.ToLower(strings.TrimSpace(raw))
		if channel != "" && len(entries[raw]) > 0 {
			grouped[channel] = append(grouped[channel], entries[raw]...)
		}
	}
	return grouped
}

func SanitizeOAuthModelAliasMap(entries map[string][]OAuthModelAlias) map[string][]OAuthModelAlias {
	if len(entries) == 0 {
		return nil
	}
	out := groupOAuthChannels(entries)
	for channel, aliases := range out {
		seenAlias := make(map[string]struct{}, len(aliases))
		clean := aliases[:0]
		for _, entry := range aliases {
			name := strings.TrimSpace(entry.Name)
			alias := strings.TrimSpace(entry.Alias)
			if name == "" || alias == "" {
				continue
			}
			if strings.EqualFold(name, alias) {
				continue
			}
			aliasKey := strings.ToLower(alias)
			if _, ok := seenAlias[aliasKey]; ok {
				continue
			}
			seenAlias[aliasKey] = struct{}{}
			entry.Name, entry.Alias = name, alias
			entry.DisplayName = strings.TrimSpace(entry.DisplayName)
			if entry.OpenAPI != nil {
				entry.OpenAPI = new(*entry.OpenAPI)
			}
			clean = append(clean, entry)
		}
		if len(clean) > 0 {
			out[channel] = clean
		} else {
			delete(out, channel)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SanitizeOAuthSettings normalizes channels and keeps the last rule for each model and alias.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (cfg *Config) SanitizeOAuthSettings() {
	if cfg == nil || len(cfg.OAuthSettings) == 0 {
		return
	}
	out := groupOAuthChannels(cfg.OAuthSettings)
	for channel, settings := range out {
		seen := make(map[string]struct{}, len(settings))
		reversed := make([]OAuthModelSetting, 0, len(settings))
		for _, entry := range slices.Backward(settings) {
			entry.Name = strings.TrimSpace(entry.Name)
			entry.Alias = strings.TrimSpace(entry.Alias)
			if entry.Name == "" {
				continue
			}
			key := strings.ToLower(entry.Name) + "->" + strings.ToLower(entry.Alias)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			if entry.OpenAPI != nil {
				entry.OpenAPI = new(*entry.OpenAPI)
			}
			reversed = append(reversed, entry)
		}
		if len(reversed) > 0 {
			slices.Reverse(reversed)
			out[channel] = reversed
		} else {
			delete(out, channel)
		}
	}
	cfg.OAuthSettings = out
}

// SanitizeOAuthRequestScopedErrors normalizes global OAuth request-scoped error rules.
func (cfg *Config) SanitizeOAuthRequestScopedErrors() {
	if cfg == nil || len(cfg.OAuthRequestScopedErrors) == 0 {
		return
	}
	out := groupOAuthChannels(cfg.OAuthRequestScopedErrors)
	for channel, rules := range out {
		if clean := sanitizeRequestScopedErrorRules(rules); len(clean) > 0 {
			out[channel] = clean
		} else {
			delete(out, channel)
		}
	}
	if len(out) == 0 {
		out = nil
	}
	cfg.OAuthRequestScopedErrors = out
}

func sanitizeRequestScopedErrorRules(rules []RequestScopedErrorRule) []RequestScopedErrorRule {
	var clean []RequestScopedErrorRule
	for _, rule := range rules {
		rule.Match = trimNonEmptyStrings(rule.Match)
		rule.MatchRegexr = trimNonEmptyStrings(rule.MatchRegexr)
		rule.Action = strings.ToLower(strings.TrimSpace(rule.Action))
		if rule.Status > 0 && (len(rule.Match) > 0 || len(rule.MatchRegexr) > 0) && rule.Action != "" {
			clean = append(clean, rule)
		}
	}
	return clean
}

func trimNonEmptyStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SanitizeOpenAICompatibility removes OpenAI-compatibility provider entries that are
// not actionable, specifically those missing a BaseURL. It trims whitespace before
// evaluation and preserves the relative order of remaining entries.
func (cfg *Config) SanitizeOpenAICompatibility() {
	if cfg == nil || len(cfg.OpenAICompatibility) == 0 {
		return
	}
	out := make([]OpenAICompatibility, 0, len(cfg.OpenAICompatibility))
	for i := range cfg.OpenAICompatibility {
		e := cfg.OpenAICompatibility[i]
		e.Name = strings.TrimSpace(e.Name)
		e.Prefix = NormalizeModelPrefix(e.Prefix)
		e.BaseURL = strings.TrimSpace(e.BaseURL)
		e.Headers = NormalizeHeaders(e.Headers)
		for j := range e.APIKeyEntries {
			e.APIKeyEntries[j].APIKey = strings.TrimSpace(e.APIKeyEntries[j].APIKey)
			e.APIKeyEntries[j].ProxyURL = strings.TrimSpace(e.APIKeyEntries[j].ProxyURL)
		}
		if e.BaseURL == "" {
			// Skip providers with no base-url; treated as removed
			continue
		}
		out = append(out, e)
	}
	cfg.OpenAICompatibility = out
}

func (cfg *Config) normalizeProviderOptions() error {
	google := &cfg.GoogleUltra
	google.ClientID = strings.TrimSpace(google.ClientID)
	google.ClientSecret = strings.TrimSpace(google.ClientSecret)
	google.ClientVersion = strings.TrimSpace(google.ClientVersion)
	pool := &cfg.Meta.ConnectionPool
	pool.IdleConnTimeout = strings.TrimSpace(pool.IdleConnTimeout)
	var products []string
	for _, raw := range cfg.Client.Codex.ExtraUserAgents {
		product := strings.TrimSpace(raw)
		if strings.TrimRight(product, "/") == "" || slices.ContainsFunc(
			products, func(s string) bool {
				return strings.EqualFold(s, product)
			},
		) {
			continue
		}
		products = append(products, product)
	}
	cfg.Client.Codex.ExtraUserAgents = products
	return cfg.ValidateProviderOptions()
}

// ValidateProviderOptions checks provider settings before saving or publishing an SDK configuration.
func (cfg *Config) ValidateProviderOptions() error {
	for _, c := range cfg.GoogleUltra.ClientVersion {
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("google-ultra.client-version contains a control character")
		}
	}
	if raw := strings.TrimSpace(cfg.Meta.ConnectionPool.IdleConnTimeout); raw != "" {
		if timeout, err := time.ParseDuration(raw); err != nil || timeout <= 0 {
			return fmt.Errorf("meta.connection-pool.idle-conn-timeout must be a positive duration")
		}
	}
	return nil
}

// SanitizeCodexHeaderDefaults trims whitespace from the default Codex headers.
func (cfg *Config) SanitizeCodexHeaderDefaults() {
	if cfg == nil {
		return
	}
	cfg.CodexHeaderDefaults.UserAgent = strings.TrimSpace(cfg.CodexHeaderDefaults.UserAgent)
	cfg.CodexHeaderDefaults.BetaFeatures = strings.TrimSpace(cfg.CodexHeaderDefaults.BetaFeatures)
}

func (cfg *Config) sanitizeClaudeHeaderDefaults() {
	if cfg == nil {
		return
	}
	cfg.ClaudeHeaderDefaults.UserAgent = strings.TrimSpace(cfg.ClaudeHeaderDefaults.UserAgent)
	cfg.ClaudeHeaderDefaults.PackageVersion = strings.TrimSpace(cfg.ClaudeHeaderDefaults.PackageVersion)
	cfg.ClaudeHeaderDefaults.RuntimeVersion = strings.TrimSpace(cfg.ClaudeHeaderDefaults.RuntimeVersion)
	cfg.ClaudeHeaderDefaults.OS = strings.TrimSpace(cfg.ClaudeHeaderDefaults.OS)
	cfg.ClaudeHeaderDefaults.Arch = strings.TrimSpace(cfg.ClaudeHeaderDefaults.Arch)
	cfg.ClaudeHeaderDefaults.Timeout = strings.TrimSpace(cfg.ClaudeHeaderDefaults.Timeout)
	cfg.ClaudeHeaderDefaults.Timezone = strings.TrimSpace(cfg.ClaudeHeaderDefaults.Timezone)
}

func (cfg *Config) SanitizeCodexKeys() {
	if cfg == nil || len(cfg.CodexKey) == 0 {
		return
	}
	out := make([]CodexKey, 0, len(cfg.CodexKey))
	for i := range cfg.CodexKey {
		e := cfg.CodexKey[i]
		e.Prefix = NormalizeModelPrefix(e.Prefix)
		e.BaseURL = strings.TrimSpace(e.BaseURL)
		e.Headers = NormalizeHeaders(e.Headers)
		e.ExcludedModels = NormalizeExcludedModels(e.ExcludedModels)
		if e.BaseURL == "" {
			log.Warnf("codex-api-key[%d].base-url is required; credential is inactive", i)
			continue
		}
		out = append(out, e)
	}
	cfg.CodexKey = out
}

func (cfg *Config) SanitizeMetaKeys() {
	if cfg == nil || len(cfg.MetaKey) == 0 {
		return
	}
	for i := range cfg.MetaKey {
		entry := &cfg.MetaKey[i]
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		entry.Prefix = NormalizeModelPrefix(entry.Prefix)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		if entry.BaseURL == "" {
			entry.BaseURL = "https://api.meta.ai/v1"
		}
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		entry.Websockets = false
		entry.HTTPToWebsockets = false
		entry.DisableImageGeneration = nil
		entry.AlphaSearch = false
	}
}

// SanitizeXAIKeys normalizes xAI API key entries and removes unusable entries.
func (cfg *Config) SanitizeXAIKeys() {
	if cfg == nil || len(cfg.XAIKey) == 0 {
		return
	}
	out := make([]XAIKey, 0, len(cfg.XAIKey))
	for i := range cfg.XAIKey {
		e := cfg.XAIKey[i]
		e.APIKey = strings.TrimSpace(e.APIKey)
		e.AlphaSearch = false
		e.HTTPToWebsockets = false
		e.DisableImageGeneration = nil
		e.Prefix = NormalizeModelPrefix(e.Prefix)
		e.BaseURL = strings.TrimSpace(e.BaseURL)
		e.ProxyURL = strings.TrimSpace(e.ProxyURL)
		e.Headers = NormalizeHeaders(e.Headers)
		e.ExcludedModels = NormalizeExcludedModels(e.ExcludedModels)
		if e.BaseURL == "" {
			continue
		}
		out = append(out, e)
	}
	cfg.XAIKey = out
}

// NormalizeCloakConfig 清理 cloak 配置中的字段空白
func NormalizeCloakConfig(cloak *CloakConfig) *CloakConfig {
	if cloak == nil {
		return nil
	}
	cloak.Mode = strings.TrimSpace(cloak.Mode)
	cloak.CacheTTL = strings.ToLower(strings.TrimSpace(cloak.CacheTTL))
	cloak.SensitiveWords = trimNonEmptyStrings(cloak.SensitiveWords)
	return cloak
}

// SanitizeClaudeKeys normalizes headers for Claude credentials.
func (cfg *Config) SanitizeClaudeKeys() {
	if cfg == nil || len(cfg.ClaudeKey) == 0 {
		return
	}
	for i := range cfg.ClaudeKey {
		entry := &cfg.ClaudeKey[i]
		if profile, ok := NormalizeClaudeFingerprintProfile(entry.FingerprintProfile); ok {
			entry.FingerprintProfile = profile
		}
		entry.Prefix = NormalizeModelPrefix(entry.Prefix)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		entry.Cloak = NormalizeCloakConfig(entry.Cloak)
	}
}

func sanitizeGeminiKeyEntries(entries []GeminiKey) []GeminiKey {
	seen := make(map[string]struct{}, len(entries))
	out := entries[:0]
	for i := range entries {
		entry := entries[i]
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		entry.Prefix = NormalizeModelPrefix(entry.Prefix)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		if entry.APIKey == "" && entry.BaseURL == "" {
			continue
		}
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		uniqueKey := formatGeminiKeyDedupID(entry)
		if _, exists := seen[uniqueKey]; exists {
			continue
		}
		seen[uniqueKey] = struct{}{}
		out = append(out, entry)
	}
	return out
}

func formatGeminiKeyDedupID(entry GeminiKey) string {
	var b strings.Builder
	b.WriteString(entry.APIKey)
	b.WriteByte(0)
	b.WriteString(entry.BaseURL)
	b.WriteByte(0)
	b.WriteString(entry.ProxyURL)
	b.WriteByte(0)
	b.WriteString(entry.Prefix)
	b.WriteByte(0)
	b.WriteString(FormatSortedHeaders(entry.Headers))
	b.WriteByte(0)
	b.WriteString(entry.ConnectionPool.Identity())
	return b.String()
}

// FormatSortedHeaders serializes headers deterministically with null byte separators.
func FormatSortedHeaders(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		b.WriteString(key)
		b.WriteByte(0)
		b.WriteString(headers[key])
		b.WriteByte(0)
	}
	return b.String()
}

// SanitizeGeminiKeys deduplicates and normalizes Gemini credentials.
// It uses API key, base URL, proxy URL, prefix, and custom headers as the uniqueness key.
func (cfg *Config) SanitizeGeminiKeys() {
	if cfg == nil {
		return
	}
	cfg.GeminiKey = sanitizeGeminiKeyEntries(cfg.GeminiKey)
}

// SanitizeInteractionsKeys deduplicates and normalizes native Interactions credentials.
// It uses API key, base URL, proxy URL, prefix, and custom headers as the uniqueness key.
func (cfg *Config) SanitizeInteractionsKeys() {
	if cfg == nil {
		return
	}
	cfg.InteractionsKey = sanitizeGeminiKeyEntries(cfg.InteractionsKey)
}

// NormalizeModelPrefix trims whitespace and surrounding slashes from a model route prefix.
func NormalizeModelPrefix(prefix string) string {
	trimmed := strings.TrimSpace(prefix)
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "/") {
		return ""
	}
	return trimmed
}

// NormalizeHeaders trims header keys and values and removes empty pairs.
func NormalizeHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	clean := make(map[string]string, len(headers))
	for k, v := range headers {
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if key == "" || val == "" {
			continue
		}
		clean[key] = val
	}
	if len(clean) == 0 {
		return nil
	}
	return clean
}

// NormalizeExcludedModels trims, lowercases, and deduplicates model exclusion patterns.
// It preserves the order of first occurrences and drops empty entries.
func NormalizeExcludedModels(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(models))
	out := make([]string, 0, len(models))
	for _, raw := range models {
		trimmed := strings.ToLower(strings.TrimSpace(raw))
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// NormalizeOAuthExcludedModels cleans provider -> excluded models mappings by normalizing provider keys
// and applying model exclusion normalization to each entry.
func NormalizeOAuthExcludedModels(entries map[string][]string) map[string][]string {
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string][]string, len(entries))
	for key, models := range groupOAuthChannels(entries) {
		normalized := NormalizeExcludedModels(models)
		spelling := make(map[string]string, len(normalized))
		for _, raw := range models {
			trimmed := strings.TrimSpace(raw)
			canonical := strings.ToLower(trimmed)
			if _, exists := spelling[canonical]; !exists {
				spelling[canonical] = trimmed
			}
		}
		for i, canonical := range normalized {
			normalized[i] = spelling[canonical]
		}
		if len(normalized) == 0 {
			continue
		}
		out[key] = normalized
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ValidateClaudeCacheTTL checks cache lifetimes supplied by SDK callers before publication.
func (cfg *Config) ValidateClaudeCacheTTL() error {
	if _, err := NormalizeClaudeCacheTTL(cfg.Claude.CloakCacheTTL); err != nil {
		return fmt.Errorf("claude.cloak-cache-ttl: %w", err)
	}
	for i, key := range cfg.ClaudeKey {
		if key.Cloak != nil {
			if _, err := NormalizeClaudeCacheTTL(key.Cloak.CacheTTL); err != nil {
				return fmt.Errorf("claude-api-key[%d].cloak.cache-ttl: %w", i, err)
			}
		}
	}
	return nil
}
