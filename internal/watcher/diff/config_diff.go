package diff

import (
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

// BuildConfigChangeDetails computes a redacted, human-readable list of config changes.
// Secrets are never printed; only structural or non-sensitive fields are surfaced.
func BuildConfigChangeDetails(oldCfg, newCfg *config.Config) []string {
	changes := make([]string, 0, 16)
	if oldCfg == nil || newCfg == nil {
		return changes
	}

	for _, field := range []struct{ name, old, next string }{
		{"models-catalog-source", oldCfg.ModelsCatalogSource, newCfg.ModelsCatalogSource},
		{"codex-models-catalog-source", oldCfg.CodexModelsCatalogSource, newCfg.CodexModelsCatalogSource},
		{"devin-models-catalog-source", oldCfg.DevinModelsCatalogSource, newCfg.DevinModelsCatalogSource},
	} {
		if field.old != field.next {
			changes = append(changes, field.name+": updated")
		}
	}
	if oldCfg.GoogleUltra != newCfg.GoogleUltra {
		changes = append(changes, "google-ultra: updated")
	}
	if !reflect.DeepEqual(oldCfg.Meta.ConnectionPool, newCfg.Meta.ConnectionPool) {
		changes = append(changes, "meta.connection-pool: updated")
	}
	if oldCfg.CooldownStatusCode != newCfg.CooldownStatusCode {
		changes = append(
			changes,
			fmt.Sprintf("cooldown-status-code: %d -> %d", oldCfg.CooldownStatusCode, newCfg.CooldownStatusCode),
		)
	}
	if !slices.Equal(oldCfg.Client.Codex.ExtraUserAgents, newCfg.Client.Codex.ExtraUserAgents) {
		changes = append(changes, "client.codex.extra-user-agents: updated")
	}
	if oldCfg.Claude.UpstreamRequestCompression != newCfg.Claude.UpstreamRequestCompression {
		changes = append(changes, "claude.upstream-request-compression: updated")
	}
	if oldCfg.Claude.CloakCacheTTL != newCfg.Claude.CloakCacheTTL {
		changes = append(
			changes,
			fmt.Sprintf("claude.cloak-cache-ttl: %q -> %q", oldCfg.Claude.CloakCacheTTL, newCfg.Claude.CloakCacheTTL),
		)
	}
	if oldCfg.Devin.ModelLevelCooling != newCfg.Devin.ModelLevelCooling {
		changes = append(
			changes, fmt.Sprintf(
				"devin.model-level-cooling: %t -> %t", oldCfg.Devin.ModelLevelCooling, newCfg.Devin.ModelLevelCooling,
			),
		)
	}
	if !slices.Equal(oldCfg.Routing.SessionAffinityRebindOnModels, newCfg.Routing.SessionAffinityRebindOnModels) {
		changes = append(
			changes, fmt.Sprintf(
				"routing.session-affinity-rebind-on-models: updated (%d -> %d entries)",
				len(oldCfg.Routing.SessionAffinityRebindOnModels), len(newCfg.Routing.SessionAffinityRebindOnModels),
			),
		)
	}
	// Simple scalars
	if oldCfg.Port != newCfg.Port {
		changes = append(changes, fmt.Sprintf("port: %d -> %d", oldCfg.Port, newCfg.Port))
	}
	if oldCfg.AuthDir != newCfg.AuthDir {
		changes = append(changes, fmt.Sprintf("auth-dir: %s -> %s", oldCfg.AuthDir, newCfg.AuthDir))
	}
	if oldCfg.Debug != newCfg.Debug {
		changes = append(changes, fmt.Sprintf("debug: %t -> %t", oldCfg.Debug, newCfg.Debug))
	}
	if oldCfg.Pprof.Enable != newCfg.Pprof.Enable {
		changes = append(changes, fmt.Sprintf("pprof.enable: %t -> %t", oldCfg.Pprof.Enable, newCfg.Pprof.Enable))
	}
	if strings.TrimSpace(oldCfg.Pprof.Addr) != strings.TrimSpace(newCfg.Pprof.Addr) {
		changes = append(
			changes, fmt.Sprintf(
				"pprof.addr: %s -> %s", strings.TrimSpace(oldCfg.Pprof.Addr), strings.TrimSpace(newCfg.Pprof.Addr),
			),
		)
	}
	if oldCfg.LoggingToFile != newCfg.LoggingToFile {
		changes = append(changes, fmt.Sprintf("logging-to-file: %t -> %t", oldCfg.LoggingToFile, newCfg.LoggingToFile))
	}
	if oldCfg.UsageStatisticsEnabled != newCfg.UsageStatisticsEnabled {
		changes = append(
			changes, fmt.Sprintf(
				"usage-statistics-enabled: %t -> %t", oldCfg.UsageStatisticsEnabled, newCfg.UsageStatisticsEnabled,
			),
		)
	}
	if oldCfg.RedisUsageQueueRetentionSeconds != newCfg.RedisUsageQueueRetentionSeconds {
		changes = append(
			changes, fmt.Sprintf(
				"redis-usage-queue-retention-seconds: %d -> %d", oldCfg.RedisUsageQueueRetentionSeconds,
				newCfg.RedisUsageQueueRetentionSeconds,
			),
		)
	}
	if oldCfg.TransientErrorCooldownSeconds != newCfg.TransientErrorCooldownSeconds {
		changes = append(
			changes, fmt.Sprintf(
				"transient-error-cooldown-seconds: %d -> %d", oldCfg.TransientErrorCooldownSeconds,
				newCfg.TransientErrorCooldownSeconds,
			),
		)
	}
	if oldCfg.DisableClaudeCloakMode != newCfg.DisableClaudeCloakMode {
		changes = append(
			changes, fmt.Sprintf(
				"disable-claude-cloak-mode: %t -> %t", oldCfg.DisableClaudeCloakMode, newCfg.DisableClaudeCloakMode,
			),
		)
	}
	if oldCfg.DisableImageGeneration != newCfg.DisableImageGeneration {
		changes = append(
			changes, fmt.Sprintf(
				"disable-image-generation: %s -> %s", oldCfg.DisableImageGeneration, newCfg.DisableImageGeneration,
			),
		)
	}
	if oldCfg.DisableCooling != newCfg.DisableCooling {
		changes = append(
			changes, fmt.Sprintf("disable-cooling: %t -> %t", oldCfg.DisableCooling, newCfg.DisableCooling),
		)
	}
	if oldCfg.SaveCooldownStatus != newCfg.SaveCooldownStatus {
		changes = append(
			changes,
			fmt.Sprintf("save-cooldown-status: %t -> %t", oldCfg.SaveCooldownStatus, newCfg.SaveCooldownStatus),
		)
	}
	if oldCfg.Client.Codex.EnableApplyPatch != newCfg.Client.Codex.EnableApplyPatch {
		changes = append(
			changes,
			fmt.Sprintf(
				"client.codex.enable-apply-patch: %t -> %t",
				oldCfg.Client.Codex.EnableApplyPatch,
				newCfg.Client.Codex.EnableApplyPatch,
			),
		)
	}
	oldSearchCache, newSearchCache := oldCfg.Client.Codex.WebSearchResultCache, newCfg.Client.Codex.WebSearchResultCache
	if oldSearchCache != newSearchCache {
		oldTTL, oldLimit, oldErr := oldSearchCache.Bounds()
		newTTL, newLimit, newErr := newSearchCache.Bounds()
		if oldErr != nil || newErr != nil {
			changes = append(changes, "client.codex.web-search-result-cache: invalid bounds")
		} else {
			changes = append(
				changes, fmt.Sprintf(
					"client.codex.web-search-result-cache: enabled %t -> %t; ttl %s -> %s; limit %d -> %d",
					oldSearchCache.Enabled, newSearchCache.Enabled, oldTTL, newTTL, oldLimit, newLimit,
				),
			)
		}
	}
	if oldCfg.ClaudeCode.DisableCloakingModelList != newCfg.ClaudeCode.DisableCloakingModelList {
		changes = append(
			changes,
			fmt.Sprintf(
				"claude-code.disable-cloaking-model-list: %t -> %t",
				oldCfg.ClaudeCode.DisableCloakingModelList,
				newCfg.ClaudeCode.DisableCloakingModelList,
			),
		)
	}
	if before, after := oldCfg.ClaudeCode.GPTNativeCompaction, newCfg.ClaudeCode.GPTNativeCompaction; before != after {
		changes = append(changes, fmt.Sprintf("claude-code.gpt-native-compaction: %t -> %t", before, after))
	}
	if oldCfg.RequestLog != newCfg.RequestLog {
		changes = append(changes, fmt.Sprintf("request-log: %t -> %t", oldCfg.RequestLog, newCfg.RequestLog))
	}
	if oldCfg.LogsMaxTotalSizeMB != newCfg.LogsMaxTotalSizeMB {
		changes = append(
			changes,
			fmt.Sprintf("logs-max-total-size-mb: %d -> %d", oldCfg.LogsMaxTotalSizeMB, newCfg.LogsMaxTotalSizeMB),
		)
	}
	if oldCfg.ErrorLogsMaxFiles != newCfg.ErrorLogsMaxFiles {
		changes = append(
			changes, fmt.Sprintf("error-logs-max-files: %d -> %d", oldCfg.ErrorLogsMaxFiles, newCfg.ErrorLogsMaxFiles),
		)
	}
	if oldCfg.RequestRetry != newCfg.RequestRetry {
		changes = append(changes, fmt.Sprintf("request-retry: %d -> %d", oldCfg.RequestRetry, newCfg.RequestRetry))
	}
	if oldCfg.MaxRetryCredentials != newCfg.MaxRetryCredentials {
		changes = append(
			changes,
			fmt.Sprintf("max-retry-credentials: %d -> %d", oldCfg.MaxRetryCredentials, newCfg.MaxRetryCredentials),
		)
	}
	if oldCfg.MaxRetryInterval != newCfg.MaxRetryInterval {
		changes = append(
			changes, fmt.Sprintf("max-retry-interval: %d -> %d", oldCfg.MaxRetryInterval, newCfg.MaxRetryInterval),
		)
	}
	if oldCfg.ProxyURL != newCfg.ProxyURL {
		changes = append(
			changes,
			fmt.Sprintf("proxy-url: %s -> %s", formatProxyURL(oldCfg.ProxyURL), formatProxyURL(newCfg.ProxyURL)),
		)
	}
	if oldCfg.WebsocketAuth != newCfg.WebsocketAuth {
		changes = append(changes, fmt.Sprintf("ws-auth: %t -> %t", oldCfg.WebsocketAuth, newCfg.WebsocketAuth))
	}
	if oldCfg.ForceModelPrefix != newCfg.ForceModelPrefix {
		changes = append(
			changes, fmt.Sprintf("force-model-prefix: %t -> %t", oldCfg.ForceModelPrefix, newCfg.ForceModelPrefix),
		)
	}
	if oldCfg.NonStreamKeepAliveInterval != newCfg.NonStreamKeepAliveInterval {
		changes = append(
			changes, fmt.Sprintf(
				"nonstream-keepalive-interval: %d -> %d", oldCfg.NonStreamKeepAliveInterval,
				newCfg.NonStreamKeepAliveInterval,
			),
		)
	}
	if strings.TrimSpace(oldCfg.GPTImage2BaseModel) != strings.TrimSpace(newCfg.GPTImage2BaseModel) {
		changes = append(
			changes,
			fmt.Sprintf(
				"gpt-image-2-base-model: %s -> %s", strings.TrimSpace(oldCfg.GPTImage2BaseModel),
				strings.TrimSpace(newCfg.GPTImage2BaseModel),
			),
		)
	}
	if oldCfg.Codex.IdentityConfuse != newCfg.Codex.IdentityConfuse {
		changes = append(
			changes,
			fmt.Sprintf(
				"codex.identity-confuse: %t -> %t", oldCfg.Codex.IdentityConfuse,
				newCfg.Codex.IdentityConfuse,
			),
		)
	}
	if oldCfg.Codex.DisableCodexCloaking != newCfg.Codex.DisableCodexCloaking {
		changes = append(
			changes,
			fmt.Sprintf(
				"codex.disable-codex-cloaking: %t -> %t", oldCfg.Codex.DisableCodexCloaking,
				newCfg.Codex.DisableCodexCloaking,
			),
		)
	}
	if oldCfg.Codex.OptimizeMultiAgentV2 != newCfg.Codex.OptimizeMultiAgentV2 {
		changes = append(
			changes,
			fmt.Sprintf(
				"codex.optimize-multi-agent-v2: %t -> %t", oldCfg.Codex.OptimizeMultiAgentV2,
				newCfg.Codex.OptimizeMultiAgentV2,
			),
		)
	}
	if oldCfg.Codex.OrphanDelegationCompatibility != newCfg.Codex.OrphanDelegationCompatibility {
		changes = append(
			changes,
			fmt.Sprintf(
				"codex.orphan-delegation-compatibility: %t -> %t",
				oldCfg.Codex.OrphanDelegationCompatibility,
				newCfg.Codex.OrphanDelegationCompatibility,
			),
		)
	}
	oldLiveRelay := oldCfg.Codex.LiveMediaRelay
	newLiveRelay := newCfg.Codex.LiveMediaRelay
	if oldLiveRelay.Enabled != newLiveRelay.Enabled {
		changes = append(
			changes,
			fmt.Sprintf("codex.live-media-relay.enabled: %t -> %t", oldLiveRelay.Enabled, newLiveRelay.Enabled),
		)
	}
	if oldLiveRelay.MaxSessions != newLiveRelay.MaxSessions {
		changes = append(
			changes,
			fmt.Sprintf(
				"codex.live-media-relay.max-sessions: %d -> %d",
				oldLiveRelay.MaxSessions,
				newLiveRelay.MaxSessions,
			),
		)
	}
	if oldLiveRelay.DisablePrivateRemoteIPs != newLiveRelay.DisablePrivateRemoteIPs {
		changes = append(
			changes,
			fmt.Sprintf(
				"codex.live-media-relay.disable-private-remote-ips: %t -> %t",
				oldLiveRelay.DisablePrivateRemoteIPs,
				newLiveRelay.DisablePrivateRemoteIPs,
			),
		)
	}
	if strings.TrimSpace(oldLiveRelay.PublicIP) != strings.TrimSpace(newLiveRelay.PublicIP) {
		changes = append(
			changes,
			fmt.Sprintf(
				"codex.live-media-relay.public-ip: %s -> %s",
				displayOptionalValue(oldLiveRelay.PublicIP),
				displayOptionalValue(newLiveRelay.PublicIP),
			),
		)
	}
	if oldLiveRelay.UDPPortMin != newLiveRelay.UDPPortMin {
		changes = append(
			changes,
			fmt.Sprintf(
				"codex.live-media-relay.udp-port-min: %d -> %d",
				oldLiveRelay.UDPPortMin,
				newLiveRelay.UDPPortMin,
			),
		)
	}
	if oldLiveRelay.UDPPortMax != newLiveRelay.UDPPortMax {
		changes = append(
			changes,
			fmt.Sprintf(
				"codex.live-media-relay.udp-port-max: %d -> %d",
				oldLiveRelay.UDPPortMax,
				newLiveRelay.UDPPortMax,
			),
		)
	}
	if !reflect.DeepEqual(oldLiveRelay.ICEServers, newLiveRelay.ICEServers) {
		changes = append(
			changes,
			fmt.Sprintf(
				"codex.live-media-relay.ice-servers: updated (%d -> %d entries, credentials redacted)",
				len(oldLiveRelay.ICEServers),
				len(newLiveRelay.ICEServers),
			),
		)
	}
	if !reflect.DeepEqual(oldCfg.Antigravity.SensitiveWords, newCfg.Antigravity.SensitiveWords) {
		changes = append(
			changes,
			fmt.Sprintf(
				"antigravity.sensitive-words: %d -> %d",
				len(oldCfg.Antigravity.SensitiveWords),
				len(newCfg.Antigravity.SensitiveWords),
			),
		)
	}
	oldPool := oldCfg.Antigravity.ConnectionPool
	newPool := newCfg.Antigravity.ConnectionPool
	if !reflect.DeepEqual(oldPool.Enabled, newPool.Enabled) {
		changes = append(
			changes,
			fmt.Sprintf(
				"antigravity.connection-pool.enabled: %s -> %s",
				formatOptionalConfigValue(oldPool.Enabled),
				formatOptionalConfigValue(newPool.Enabled),
			),
		)
	}
	if oldPool.IdleConnTimeout != newPool.IdleConnTimeout {
		changes = append(
			changes,
			fmt.Sprintf(
				"antigravity.connection-pool.idle-conn-timeout: %q -> %q",
				oldPool.IdleConnTimeout,
				newPool.IdleConnTimeout,
			),
		)
	}
	if !reflect.DeepEqual(oldPool.MaxIdleConnsPerHost, newPool.MaxIdleConnsPerHost) {
		changes = append(
			changes,
			fmt.Sprintf(
				"antigravity.connection-pool.max-idle-conns-per-host: %s -> %s",
				formatOptionalConfigValue(oldPool.MaxIdleConnsPerHost),
				formatOptionalConfigValue(newPool.MaxIdleConnsPerHost),
			),
		)
	}
	if !reflect.DeepEqual(oldCfg.Devin.SensitiveWords, newCfg.Devin.SensitiveWords) {
		changes = append(
			changes,
			fmt.Sprintf(
				"devin.sensitive-words: %d -> %d",
				len(oldCfg.Devin.SensitiveWords),
				len(newCfg.Devin.SensitiveWords),
			),
		)
	}
	if oldCfg.XAI.InjectXSearch != newCfg.XAI.InjectXSearch {
		changes = append(
			changes,
			fmt.Sprintf(
				"xai.inject-x-search: %t -> %t", oldCfg.XAI.InjectXSearch,
				newCfg.XAI.InjectXSearch,
			),
		)
	}

	// Quota-exceeded behavior
	if oldCfg.QuotaExceeded.SwitchProject != newCfg.QuotaExceeded.SwitchProject {
		changes = append(
			changes, fmt.Sprintf(
				"quota-exceeded.switch-project: %t -> %t", oldCfg.QuotaExceeded.SwitchProject,
				newCfg.QuotaExceeded.SwitchProject,
			),
		)
	}
	if oldCfg.QuotaExceeded.SwitchPreviewModel != newCfg.QuotaExceeded.SwitchPreviewModel {
		changes = append(
			changes, fmt.Sprintf(
				"quota-exceeded.switch-preview-model: %t -> %t", oldCfg.QuotaExceeded.SwitchPreviewModel,
				newCfg.QuotaExceeded.SwitchPreviewModel,
			),
		)
	}
	if oldCfg.QuotaExceeded.AntigravityCredits != newCfg.QuotaExceeded.AntigravityCredits {
		changes = append(
			changes, fmt.Sprintf(
				"quota-exceeded.antigravity-credits: %t -> %t", oldCfg.QuotaExceeded.AntigravityCredits,
				newCfg.QuotaExceeded.AntigravityCredits,
			),
		)
	}

	if oldCfg.Routing.Strategy != newCfg.Routing.Strategy {
		changes = append(
			changes, fmt.Sprintf("routing.strategy: %s -> %s", oldCfg.Routing.Strategy, newCfg.Routing.Strategy),
		)
	}
	if !reflect.DeepEqual(oldCfg.Payload, newCfg.Payload) {
		changes = appendPayloadConfigChanges(changes, oldCfg.Payload, newCfg.Payload)
	}

	// API keys (redacted) and counts
	if len(oldCfg.APIKeys) != len(newCfg.APIKeys) {
		changes = append(changes, fmt.Sprintf("api-keys count: %d -> %d", len(oldCfg.APIKeys), len(newCfg.APIKeys)))
	} else if !reflect.DeepEqual(trimStrings(oldCfg.APIKeys), trimStrings(newCfg.APIKeys)) {
		changes = append(changes, "api-keys: values updated (count unchanged, redacted)")
	}
	for _, provider := range []struct {
		key, label string
		old, new   []config.GeminiKey
	}{
		{"gemini-api-key", "gemini", oldCfg.GeminiKey, newCfg.GeminiKey},
		{"interactions-api-key", "interactions", oldCfg.InteractionsKey, newCfg.InteractionsKey},
	} {
		if len(provider.old) != len(provider.new) {
			changes = append(
				changes, fmt.Sprintf("%s count: %d -> %d", provider.key, len(provider.old), len(provider.new)),
			)
		}
		for i := 0; i < min(len(provider.old), len(provider.new)); i++ {
			o := provider.old[i]
			n := provider.new[i]
			changes = appendCredentialPoolChange(changes, provider.label, i, o.ConnectionPool, n.ConnectionPool)
			if o.Priority != n.Priority {
				changes = append(
					changes, fmt.Sprintf("%s[%d].priority: %d -> %d", provider.label, i, o.Priority, n.Priority),
				)
			}
			if !reflect.DeepEqual(o.Weight, n.Weight) {
				changes = append(
					changes, fmt.Sprintf(
						"%s[%d].weight: %s -> %s", provider.label, i, formatOptionalConfigValue(o.Weight),
						formatOptionalConfigValue(n.Weight),
					),
				)
			}
			if !reflect.DeepEqual(o.DisableCooling, n.DisableCooling) {
				changes = append(
					changes, fmt.Sprintf(
						"%s[%d].disable-cooling: %s -> %s", provider.label, i,
						formatOptionalConfigValue(o.DisableCooling), formatOptionalConfigValue(n.DisableCooling),
					),
				)
			}
			if !reflect.DeepEqual(o.RequestRetry, n.RequestRetry) {
				changes = append(
					changes, fmt.Sprintf(
						"%s[%d].request-retry: %s -> %s", provider.label, i, formatOptionalConfigValue(o.RequestRetry),
						formatOptionalConfigValue(n.RequestRetry),
					),
				)
			}
			if !reflect.DeepEqual(o.RequestScopedErrors, n.RequestScopedErrors) {
				changes = append(
					changes, fmt.Sprintf(
						"%s[%d].request-scoped-errors: updated (%d -> %d entries)", provider.label, i,
						len(o.RequestScopedErrors), len(n.RequestScopedErrors),
					),
				)
			}
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(
					changes, fmt.Sprintf(
						"%s[%d].base-url: %s -> %s", provider.label, i, formatURL(o.BaseURL), formatURL(n.BaseURL),
					),
				)
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(
					changes, fmt.Sprintf(
						"%s[%d].proxy-url: %s -> %s", provider.label, i, formatProxyURL(o.ProxyURL),
						formatProxyURL(n.ProxyURL),
					),
				)
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(
					changes, fmt.Sprintf(
						"%s[%d].prefix: %s -> %s", provider.label, i, strings.TrimSpace(o.Prefix),
						strings.TrimSpace(n.Prefix),
					),
				)
			}
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("%s[%d].api-key: updated", provider.label, i))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("%s[%d].headers: updated", provider.label, i))
			}
			oldModels := summarizeGeminiModels(o.Models)
			newModels := summarizeGeminiModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(
					changes,
					fmt.Sprintf(
						"%s[%d].models: updated (%d -> %d entries)",
						provider.label,
						i,
						oldModels.count,
						newModels.count,
					),
				)
			}
			oldExcluded := summarizeExcludedModels(o.ExcludedModels)
			newExcluded := summarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(
					changes, fmt.Sprintf(
						"%s[%d].excluded-models: updated (%d -> %d entries)", provider.label, i, oldExcluded.count,
						newExcluded.count,
					),
				)
			}
		}
	}

	if oldCfg.Claude.ToolSearch != newCfg.Claude.ToolSearch {
		changes = append(
			changes, fmt.Sprintf("claude.tool-search: %t -> %t", oldCfg.Claude.ToolSearch, newCfg.Claude.ToolSearch),
		)
	}
	if oldCfg.Claude.ServerSideFallback != newCfg.Claude.ServerSideFallback {
		changes = append(
			changes, fmt.Sprintf(
				"claude.server-side-fallback: %t -> %t", oldCfg.Claude.ServerSideFallback,
				newCfg.Claude.ServerSideFallback,
			),
		)
	}
	// Claude keys (do not print key material)
	if len(oldCfg.ClaudeKey) != len(newCfg.ClaudeKey) {
		changes = append(
			changes, fmt.Sprintf("claude-api-key count: %d -> %d", len(oldCfg.ClaudeKey), len(newCfg.ClaudeKey)),
		)
	} else {
		for i := range oldCfg.ClaudeKey {
			o := oldCfg.ClaudeKey[i]
			n := newCfg.ClaudeKey[i]
			changes = appendCredentialPoolChange(changes, "claude", i, o.ConnectionPool, n.ConnectionPool)
			if !reflect.DeepEqual(o.NativeToolSearch, n.NativeToolSearch) {
				changes = append(
					changes, fmt.Sprintf(
						"claude[%d].native-tool-search: %s -> %s", i,
						formatOptionalConfigValue(o.NativeToolSearch), formatOptionalConfigValue(n.NativeToolSearch),
					),
				)
			}
			if o.Priority != n.Priority {
				changes = append(changes, fmt.Sprintf("claude[%d].priority: %d -> %d", i, o.Priority, n.Priority))
			}
			if !reflect.DeepEqual(o.Weight, n.Weight) {
				changes = append(
					changes, fmt.Sprintf(
						"claude[%d].weight: %s -> %s", i, formatOptionalConfigValue(o.Weight),
						formatOptionalConfigValue(n.Weight),
					),
				)
			}
			if !reflect.DeepEqual(o.DisableCooling, n.DisableCooling) {
				changes = append(
					changes, fmt.Sprintf(
						"claude[%d].disable-cooling: %s -> %s", i, formatOptionalConfigValue(o.DisableCooling),
						formatOptionalConfigValue(n.DisableCooling),
					),
				)
			}
			if !reflect.DeepEqual(o.RequestRetry, n.RequestRetry) {
				changes = append(
					changes, fmt.Sprintf(
						"claude[%d].request-retry: %s -> %s", i, formatOptionalConfigValue(o.RequestRetry),
						formatOptionalConfigValue(n.RequestRetry),
					),
				)
			}
			if !reflect.DeepEqual(o.RequestScopedErrors, n.RequestScopedErrors) {
				changes = append(
					changes, fmt.Sprintf(
						"claude[%d].request-scoped-errors: updated (%d -> %d entries)", i, len(o.RequestScopedErrors),
						len(n.RequestScopedErrors),
					),
				)
			}
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(
					changes, fmt.Sprintf(
						"claude[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL),
					),
				)
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(
					changes, fmt.Sprintf(
						"claude[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL),
					),
				)
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(
					changes, fmt.Sprintf(
						"claude[%d].prefix: %s -> %s", i, strings.TrimSpace(o.Prefix), strings.TrimSpace(n.Prefix),
					),
				)
			}
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("claude[%d].api-key: updated", i))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("claude[%d].headers: updated", i))
			}
			oldModels := summarizeClaudeModels(o.Models)
			newModels := summarizeClaudeModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(
					changes,
					fmt.Sprintf("claude[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count),
				)
			}
			oldExcluded := summarizeExcludedModels(o.ExcludedModels)
			newExcluded := summarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(
					changes, fmt.Sprintf(
						"claude[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count,
						newExcluded.count,
					),
				)
			}
			oldProfile, _ := config.NormalizeClaudeFingerprintProfile(o.FingerprintProfile)
			newProfile, _ := config.NormalizeClaudeFingerprintProfile(n.FingerprintProfile)
			if oldProfile != newProfile {
				changes = append(changes, fmt.Sprintf("claude[%d].fingerprint-profile: updated", i))
			}
			if o.RebuildMidSystemMessage != n.RebuildMidSystemMessage {
				changes = append(
					changes,
					fmt.Sprintf(
						"claude[%d].rebuild-mid-system-message: %t -> %t",
						i, o.RebuildMidSystemMessage, n.RebuildMidSystemMessage,
					),
				)
			}
			if o.Cloak == nil && n.Cloak != nil {
				changes = append(changes, fmt.Sprintf("claude[%d].cloak: created", i))
			}
			if o.Cloak != nil && n.Cloak == nil {
				changes = append(changes, fmt.Sprintf("claude[%d].cloak: deleted", i))
			}
			if o.Cloak != nil && n.Cloak != nil {
				if o.Cloak.CacheTTL != n.Cloak.CacheTTL {
					changes = append(
						changes,
						fmt.Sprintf("claude[%d].cloak.cache-ttl: %q -> %q", i, o.Cloak.CacheTTL, n.Cloak.CacheTTL),
					)
				}
				if strings.TrimSpace(o.Cloak.Mode) != strings.TrimSpace(n.Cloak.Mode) {
					changes = append(
						changes, fmt.Sprintf("claude[%d].cloak.mode: %s -> %s", i, o.Cloak.Mode, n.Cloak.Mode),
					)
				}
				if o.Cloak.StrictMode != n.Cloak.StrictMode {
					changes = append(
						changes,
						fmt.Sprintf(
							"claude[%d].cloak.strict-mode: %t -> %t", i, o.Cloak.StrictMode, n.Cloak.StrictMode,
						),
					)
				}
				if len(o.Cloak.SensitiveWords) != len(n.Cloak.SensitiveWords) {
					changes = append(
						changes, fmt.Sprintf(
							"claude[%d].cloak.sensitive-words: %d -> %d", i, len(o.Cloak.SensitiveWords),
							len(n.Cloak.SensitiveWords),
						),
					)
				} else if !reflect.DeepEqual(o.Cloak.SensitiveWords, n.Cloak.SensitiveWords) {
					changes = append(
						changes, fmt.Sprintf(
							"claude[%d].cloak.sensitive-words: updated (%d -> %d entries)", i,
							len(o.Cloak.SensitiveWords), len(n.Cloak.SensitiveWords),
						),
					)
				}
			}
		}
	}

	// Codex keys (do not print key material)
	if len(oldCfg.CodexKey) != len(newCfg.CodexKey) {
		changes = append(
			changes, fmt.Sprintf("codex-api-key count: %d -> %d", len(oldCfg.CodexKey), len(newCfg.CodexKey)),
		)
	} else {
		for i := range oldCfg.CodexKey {
			o := oldCfg.CodexKey[i]
			n := newCfg.CodexKey[i]
			changes = appendCredentialPoolChange(changes, "codex", i, o.ConnectionPool, n.ConnectionPool)
			if o.Priority != n.Priority {
				changes = append(changes, fmt.Sprintf("codex[%d].priority: %d -> %d", i, o.Priority, n.Priority))
			}
			if !reflect.DeepEqual(o.Weight, n.Weight) {
				changes = append(
					changes, fmt.Sprintf(
						"codex[%d].weight: %s -> %s", i, formatOptionalConfigValue(o.Weight),
						formatOptionalConfigValue(n.Weight),
					),
				)
			}
			if !reflect.DeepEqual(o.DisableCooling, n.DisableCooling) {
				changes = append(
					changes, fmt.Sprintf(
						"codex[%d].disable-cooling: %s -> %s", i, formatOptionalConfigValue(o.DisableCooling),
						formatOptionalConfigValue(n.DisableCooling),
					),
				)
			}
			if !reflect.DeepEqual(o.DisableCodexCloaking, n.DisableCodexCloaking) {
				changes = append(
					changes, fmt.Sprintf(
						"codex[%d].disable-codex-cloaking: %s -> %s", i,
						formatOptionalConfigValue(o.DisableCodexCloaking),
						formatOptionalConfigValue(n.DisableCodexCloaking),
					),
				)
			}
			if !reflect.DeepEqual(o.RequestRetry, n.RequestRetry) {
				changes = append(
					changes, fmt.Sprintf(
						"codex[%d].request-retry: %s -> %s", i, formatOptionalConfigValue(o.RequestRetry),
						formatOptionalConfigValue(n.RequestRetry),
					),
				)
			}
			if !reflect.DeepEqual(o.RequestScopedErrors, n.RequestScopedErrors) {
				changes = append(
					changes, fmt.Sprintf(
						"codex[%d].request-scoped-errors: updated (%d -> %d entries)", i, len(o.RequestScopedErrors),
						len(n.RequestScopedErrors),
					),
				)
			}
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(
					changes, fmt.Sprintf(
						"codex[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL),
					),
				)
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(
					changes, fmt.Sprintf(
						"codex[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL),
					),
				)
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(
					changes, fmt.Sprintf(
						"codex[%d].prefix: %s -> %s", i, strings.TrimSpace(o.Prefix), strings.TrimSpace(n.Prefix),
					),
				)
			}
			if o.Websockets != n.Websockets {
				changes = append(changes, fmt.Sprintf("codex[%d].websockets: %t -> %t", i, o.Websockets, n.Websockets))
			}
			if o.HTTPToWebsockets != n.HTTPToWebsockets {
				changes = append(changes, fmt.Sprintf("codex[%d].http-to-websockets: updated", i))
			}
			if !reflect.DeepEqual(o.DisableImageGeneration, n.DisableImageGeneration) {
				changes = append(changes, fmt.Sprintf("codex[%d].disable-image-generation: updated", i))
			}
			if o.AlphaSearch != n.AlphaSearch {
				changes = append(
					changes, fmt.Sprintf("codex[%d].alpha-search: %t -> %t", i, o.AlphaSearch, n.AlphaSearch),
				)
			}
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("codex[%d].api-key: updated", i))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("codex[%d].headers: updated", i))
			}
			oldModels := summarizeCodexModels(o.Models)
			newModels := summarizeCodexModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(
					changes,
					fmt.Sprintf("codex[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count),
				)
			}
			oldExcluded := summarizeExcludedModels(o.ExcludedModels)
			newExcluded := summarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(
					changes, fmt.Sprintf(
						"codex[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count,
						newExcluded.count,
					),
				)
			}
		}
	}

	// Meta API keys (do not print key material)
	if len(oldCfg.MetaKey) != len(newCfg.MetaKey) {
		changes = append(changes, fmt.Sprintf("meta-api-key count: %d -> %d", len(oldCfg.MetaKey), len(newCfg.MetaKey)))
	} else if !reflect.DeepEqual(oldCfg.MetaKey, newCfg.MetaKey) {
		changes = append(changes, "meta-api-key entries: updated")
	}

	for i := range min(len(oldCfg.MetaKey), len(newCfg.MetaKey)) {
		changes = appendCredentialPoolChange(
			changes, "meta", i, oldCfg.MetaKey[i].ConnectionPool, newCfg.MetaKey[i].ConnectionPool,
		)
	}

	// xAI keys (do not print key material)
	if len(oldCfg.XAIKey) != len(newCfg.XAIKey) {
		changes = append(changes, fmt.Sprintf("xai-api-key count: %d -> %d", len(oldCfg.XAIKey), len(newCfg.XAIKey)))
	} else {
		for i := range oldCfg.XAIKey {
			o := oldCfg.XAIKey[i]
			n := newCfg.XAIKey[i]
			changes = appendCredentialPoolChange(changes, "xai", i, o.ConnectionPool, n.ConnectionPool)
			if !reflect.DeepEqual(o.DisableCooling, n.DisableCooling) {
				changes = append(
					changes, fmt.Sprintf(
						"xai[%d].disable-cooling: %s -> %s", i, formatOptionalConfigValue(o.DisableCooling),
						formatOptionalConfigValue(n.DisableCooling),
					),
				)
			}
			if !reflect.DeepEqual(o.RequestRetry, n.RequestRetry) {
				changes = append(
					changes, fmt.Sprintf(
						"xai[%d].request-retry: %s -> %s", i, formatOptionalConfigValue(o.RequestRetry),
						formatOptionalConfigValue(n.RequestRetry),
					),
				)
			}
			if !reflect.DeepEqual(o.RequestScopedErrors, n.RequestScopedErrors) {
				changes = append(
					changes, fmt.Sprintf(
						"xai[%d].request-scoped-errors: updated (%d -> %d entries)", i, len(o.RequestScopedErrors),
						len(n.RequestScopedErrors),
					),
				)
			}
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(
					changes, fmt.Sprintf("xai[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL)),
				)
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(
					changes, fmt.Sprintf(
						"xai[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL),
					),
				)
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(
					changes,
					fmt.Sprintf(
						"xai[%d].prefix: %s -> %s", i, strings.TrimSpace(o.Prefix), strings.TrimSpace(n.Prefix),
					),
				)
			}
			if o.Priority != n.Priority {
				changes = append(changes, fmt.Sprintf("xai[%d].priority: %d -> %d", i, o.Priority, n.Priority))
			}
			if !reflect.DeepEqual(o.Weight, n.Weight) {
				changes = append(changes, fmt.Sprintf("xai[%d].weight: updated", i))
			}
			if o.Websockets != n.Websockets {
				changes = append(changes, fmt.Sprintf("xai[%d].websockets: %t -> %t", i, o.Websockets, n.Websockets))
			}
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("xai[%d].api-key: updated", i))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("xai[%d].headers: updated", i))
			}
			oldModels := summarizeCodexModels(o.Models)
			newModels := summarizeCodexModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(
					changes,
					fmt.Sprintf("xai[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count),
				)
			}
			oldExcluded := summarizeExcludedModels(o.ExcludedModels)
			newExcluded := summarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(
					changes, fmt.Sprintf(
						"xai[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count, newExcluded.count,
					),
				)
			}
		}
	}

	if entries, _ := OAuthExcludedModelChanges(
		oldCfg.OAuthExcludedModels, newCfg.OAuthExcludedModels,
	); len(entries) > 0 {
		changes = append(changes, entries...)
	}
	if entries, _ := oAuthModelAliasChanges(oldCfg.OAuthModelAlias, newCfg.OAuthModelAlias); len(entries) > 0 {
		changes = append(changes, entries...)
	}
	if entries, _ := OAuthSettingsChanges(oldCfg.OAuthSettings, newCfg.OAuthSettings); len(entries) > 0 {
		changes = append(changes, entries...)
	}
	if entries, _ := oAuthRequestScopedErrorsChanges(
		oldCfg.OAuthRequestScopedErrors, newCfg.OAuthRequestScopedErrors,
	); len(entries) > 0 {
		changes = append(changes, entries...)
	}

	// Remote management (never print the key)
	if oldCfg.RemoteManagement.AllowRemote != newCfg.RemoteManagement.AllowRemote {
		changes = append(
			changes, fmt.Sprintf(
				"remote-management.allow-remote: %t -> %t", oldCfg.RemoteManagement.AllowRemote,
				newCfg.RemoteManagement.AllowRemote,
			),
		)
	}
	if !reflect.DeepEqual(oldCfg.RemoteManagement.TrustedProxies, newCfg.RemoteManagement.TrustedProxies) {
		changes = append(
			changes,
			fmt.Sprintf(
				"remote-management.trusted-proxies: [%s] -> [%s]",
				strings.Join(oldCfg.RemoteManagement.TrustedProxies, ", "),
				strings.Join(newCfg.RemoteManagement.TrustedProxies, ", "),
			),
		)
	}
	if oldCfg.RemoteManagement.DisableControlPanel != newCfg.RemoteManagement.DisableControlPanel {
		changes = append(
			changes, fmt.Sprintf(
				"remote-management.disable-control-panel: %t -> %t", oldCfg.RemoteManagement.DisableControlPanel,
				newCfg.RemoteManagement.DisableControlPanel,
			),
		)
	}
	if oldCfg.RemoteManagement.IsAutoUpdatePanel() != newCfg.RemoteManagement.IsAutoUpdatePanel() {
		changes = append(
			changes, fmt.Sprintf(
				"remote-management.auto-update-panel: %t -> %t", oldCfg.RemoteManagement.IsAutoUpdatePanel(),
				newCfg.RemoteManagement.IsAutoUpdatePanel(),
			),
		)
	}
	oldPanelRepo := strings.TrimSpace(oldCfg.RemoteManagement.PanelGitHubRepository)
	newPanelRepo := strings.TrimSpace(newCfg.RemoteManagement.PanelGitHubRepository)
	if oldPanelRepo != newPanelRepo {
		changes = append(
			changes,
			fmt.Sprintf(
				"remote-management.panel-github-repository: %s -> %s",
				formatURL(oldPanelRepo),
				formatURL(newPanelRepo),
			),
		)
	}
	oldCPARepo := strings.TrimSpace(oldCfg.RemoteManagement.CPAGitHubRepository)
	newCPARepo := strings.TrimSpace(newCfg.RemoteManagement.CPAGitHubRepository)
	if oldCPARepo != newCPARepo {
		changes = append(
			changes,
			fmt.Sprintf(
				"remote-management.cpa-github-repository: %s -> %s",
				formatURL(oldCPARepo),
				formatURL(newCPARepo),
			),
		)
	}
	if oldCfg.RemoteManagement.AutoCheckUpdate != newCfg.RemoteManagement.AutoCheckUpdate {
		changes = append(
			changes, fmt.Sprintf(
				"remote-management.auto-check-update: %t -> %t", oldCfg.RemoteManagement.AutoCheckUpdate,
				newCfg.RemoteManagement.AutoCheckUpdate,
			),
		)
	}
	if oldCfg.RemoteManagement.AutoUpdateCPA != newCfg.RemoteManagement.AutoUpdateCPA {
		changes = append(
			changes, fmt.Sprintf(
				"remote-management.auto-update-cpa: %t -> %t", oldCfg.RemoteManagement.AutoUpdateCPA,
				newCfg.RemoteManagement.AutoUpdateCPA,
			),
		)
	}
	if oldCfg.RemoteManagement.CheckInterval != newCfg.RemoteManagement.CheckInterval {
		changes = append(
			changes, fmt.Sprintf(
				"remote-management.check-interval: %d -> %d", oldCfg.RemoteManagement.CheckInterval,
				newCfg.RemoteManagement.CheckInterval,
			),
		)
	}
	if oldCfg.RemoteManagement.SecretKey != newCfg.RemoteManagement.SecretKey {
		switch {
		case oldCfg.RemoteManagement.SecretKey == "" && newCfg.RemoteManagement.SecretKey != "":
			changes = append(changes, "remote-management.secret-key: created")
		case oldCfg.RemoteManagement.SecretKey != "" && newCfg.RemoteManagement.SecretKey == "":
			changes = append(changes, "remote-management.secret-key: deleted")
		default:
			changes = append(changes, "remote-management.secret-key: updated")
		}
	}

	// OpenAI compatibility providers (summarized)
	if compat := openAICompatibility(oldCfg.OpenAICompatibility, newCfg.OpenAICompatibility); len(compat) > 0 {
		changes = append(changes, "openai-compatibility:")
		for _, c := range compat {
			changes = append(changes, "  "+c)
		}
	}

	// Vertex-compatible API keys
	if len(oldCfg.VertexCompatAPIKey) != len(newCfg.VertexCompatAPIKey) {
		changes = append(
			changes, fmt.Sprintf(
				"vertex-api-key count: %d -> %d", len(oldCfg.VertexCompatAPIKey), len(newCfg.VertexCompatAPIKey),
			),
		)
	} else {
		for i := range oldCfg.VertexCompatAPIKey {
			o := oldCfg.VertexCompatAPIKey[i]
			n := newCfg.VertexCompatAPIKey[i]
			changes = appendCredentialPoolChange(changes, "vertex", i, o.ConnectionPool, n.ConnectionPool)
			if o.Priority != n.Priority {
				changes = append(changes, fmt.Sprintf("vertex[%d].priority: %d -> %d", i, o.Priority, n.Priority))
			}
			if !reflect.DeepEqual(o.Weight, n.Weight) {
				changes = append(
					changes, fmt.Sprintf(
						"vertex[%d].weight: %s -> %s", i, formatOptionalConfigValue(o.Weight),
						formatOptionalConfigValue(n.Weight),
					),
				)
			}
			if !reflect.DeepEqual(o.DisableCooling, n.DisableCooling) {
				changes = append(
					changes, fmt.Sprintf(
						"vertex[%d].disable-cooling: %s -> %s", i, formatOptionalConfigValue(o.DisableCooling),
						formatOptionalConfigValue(n.DisableCooling),
					),
				)
			}
			if !reflect.DeepEqual(o.RequestRetry, n.RequestRetry) {
				changes = append(
					changes, fmt.Sprintf(
						"vertex[%d].request-retry: %s -> %s", i, formatOptionalConfigValue(o.RequestRetry),
						formatOptionalConfigValue(n.RequestRetry),
					),
				)
			}
			if !reflect.DeepEqual(o.RequestScopedErrors, n.RequestScopedErrors) {
				changes = append(
					changes, fmt.Sprintf(
						"vertex[%d].request-scoped-errors: updated (%d -> %d entries)",
						i, len(o.RequestScopedErrors), len(n.RequestScopedErrors),
					),
				)
			}
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(
					changes, fmt.Sprintf(
						"vertex[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL),
					),
				)
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(
					changes, fmt.Sprintf(
						"vertex[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL),
					),
				)
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(
					changes, fmt.Sprintf(
						"vertex[%d].prefix: %s -> %s", i, strings.TrimSpace(o.Prefix), strings.TrimSpace(n.Prefix),
					),
				)
			}
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("vertex[%d].api-key: updated", i))
			}
			if o.StreamFunctionCallArguments != n.StreamFunctionCallArguments {
				changes = append(changes, fmt.Sprintf("vertex[%d].stream-function-call-arguments: updated", i))
			}
			if !reflect.DeepEqual(o.OpenAPI, n.OpenAPI) {
				changes = append(
					changes, fmt.Sprintf(
						"vertex[%d].openapi: %s -> %s", i,
						formatOptionalConfigValue(o.OpenAPI), formatOptionalConfigValue(n.OpenAPI),
					),
				)
			}
			if strings.TrimSpace(o.OpenAPILocation) != strings.TrimSpace(n.OpenAPILocation) {
				changes = append(changes, fmt.Sprintf("vertex[%d].openapi-location: updated", i))
			}
			oldModels := summarizeVertexModels(o.Models)
			newModels := summarizeVertexModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(
					changes,
					fmt.Sprintf("vertex[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count),
				)
			}
			oldExcluded := summarizeExcludedModels(o.ExcludedModels)
			newExcluded := summarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(
					changes, fmt.Sprintf(
						"vertex[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count,
						newExcluded.count,
					),
				)
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("vertex[%d].headers: updated", i))
			}
		}
	}

	return changes
}

func trimStrings(in []string) []string {
	out := make([]string, len(in))
	for i := range in {
		out[i] = strings.TrimSpace(in[i])
	}
	return out
}

func appendPayloadConfigChanges(changes []string, oldPayload, newPayload config.PayloadConfig) []string {
	changes = appendPayloadRuleChanges(changes, "default", oldPayload.Default, newPayload.Default)
	changes = appendPayloadRuleChanges(changes, "default-raw", oldPayload.DefaultRaw, newPayload.DefaultRaw)
	changes = appendPayloadRuleChanges(changes, "override", oldPayload.Override, newPayload.Override)
	changes = appendPayloadRuleChanges(changes, "override-raw", oldPayload.OverrideRaw, newPayload.OverrideRaw)
	if !reflect.DeepEqual(oldPayload.Replace, newPayload.Replace) {
		changes = append(
			changes,
			fmt.Sprintf("payload.replace: updated (%d -> %d rules)", len(oldPayload.Replace), len(newPayload.Replace)),
		)
	}
	changes = appendPayloadFilterRuleChanges(changes, "filter", oldPayload.Filter, newPayload.Filter)
	return changes
}

func appendPayloadRuleChanges(changes []string, section string, oldRules, newRules []config.PayloadRule) []string {
	if reflect.DeepEqual(oldRules, newRules) {
		return changes
	}
	return append(changes, fmt.Sprintf("payload.%s: updated (%d -> %d rules)", section, len(oldRules), len(newRules)))
}

func appendPayloadFilterRuleChanges(
	changes []string,
	section string,
	oldRules, newRules []config.PayloadFilterRule,
) []string {
	if reflect.DeepEqual(oldRules, newRules) {
		return changes
	}
	return append(changes, fmt.Sprintf("payload.%s: updated (%d -> %d rules)", section, len(oldRules), len(newRules)))
}

func equalStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if value, ok := b[k]; !ok || value != v {
			return false
		}
	}
	return true
}

func displayOptionalValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "<none>"
	}
	return trimmed
}

func formatProxyURL(raw string) string {
	return formatURL(raw)
}

func formatURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "<none>"
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "<redacted>"
	}
	host := strings.TrimSpace(parsed.Host)
	scheme := strings.TrimSpace(parsed.Scheme)
	if host == "" {
		// Allow host:port style without scheme.
		//noinspection HttpUrlsUsage — scheme prefix required for url.Parse to extract host:port.
		parsed2, err2 := url.Parse("http://" + trimmed)
		if err2 == nil {
			host = strings.TrimSpace(parsed2.Host)
		}
		scheme = ""
	}
	if host == "" {
		return "<redacted>"
	}
	if scheme == "" {
		return host
	}
	return scheme + "://" + host
}

func formatOptionalConfigValue[T bool | int](value *T) string {
	if value == nil {
		return "inherit"
	}
	return fmt.Sprint(*value)
}
