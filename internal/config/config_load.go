package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

// LoadConfig reads a YAML configuration file from the given path,
// unmarshals it into a Config struct, applies environment variable overrides,
// and returns it.
//
// Parameters:
//   - configFile: The path to the YAML configuration file
//
// Returns:
//   - *Config: The loaded configuration
//   - error: An error if the configuration could not be loaded
func LoadConfig(configFile string) (*Config, error) {
	return LoadConfigOptional(configFile, false)
}

func mergeConfigAPIKeys(rawYAML []byte, current []string) []string {
	keys := append([]string(nil), current...)
	var parsed struct {
		Auth struct {
			Providers map[string]struct {
				APIKeys []string    `yaml:"api-keys"`
				Entries []yaml.Node `yaml:"api-key-entries"`
			} `yaml:"providers"`
		} `yaml:"auth"`
	}
	if err := yaml.Unmarshal(rawYAML, &parsed); err != nil {
		return normalizeStringSlice(keys)
	}
	provider, ok := parsed.Auth.Providers["config-api-key"]
	if !ok {
		return normalizeStringSlice(keys)
	}
	keys = append(keys, provider.APIKeys...)
	for _, entry := range provider.Entries {
		var key string
		if err := entry.Decode(&key); err == nil {
			keys = append(keys, key)
			continue
		}
		var configured struct {
			APIKey string `yaml:"api-key"`
		}
		if err := entry.Decode(&configured); err != nil {
			return normalizeStringSlice(current)
		}
		keys = append(keys, configured.APIKey)
	}
	return normalizeStringSlice(keys)
}

func normalizeStringSlice(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		result = append(result, trimmed)
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

const (
	MaxImageArtifactRetentionDays = int(math.MaxInt64 / int64(24*time.Hour))
	MaxImageArtifactCacheSizeMB   = MaxStorageSizeMB

	defaultErrorLogsMaxFiles          = 10
	defaultImageArtifactRetentionDays = 7
	defaultImageArtifactCacheSizeMB   = 10240
	defaultAutoRefreshInterval        = 3 // seconds
	defaultModelRefreshInterval       = 3 // hours
)

func validateImageArtifactCacheConfig(cfg ImageArtifactCache) error {
	if cfg.RetentionDays > MaxImageArtifactRetentionDays {
		return fmt.Errorf("image-artifact-cache.retention-days must not exceed %d", MaxImageArtifactRetentionDays)
	}
	if cfg.MaxTotalSizeMB > MaxImageArtifactCacheSizeMB {
		return fmt.Errorf("image-artifact-cache.max-total-size-mb must not exceed %d", MaxImageArtifactCacheSizeMB)
	}
	if cfg.RetentionDays < 0 {
		return fmt.Errorf(
			"image-artifact-cache.retention-days %d is invalid (use 0 to disable or a positive integer)",
			cfg.RetentionDays,
		)
	}
	if cfg.MaxTotalSizeMB < 0 {
		return fmt.Errorf(
			"image-artifact-cache.max-total-size-mb %d is invalid (use 0 to disable or a positive integer)",
			cfg.MaxTotalSizeMB,
		)
	}
	return nil
}

func validateTransientErrorCooldownYAML(data []byte) error {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	if len(document.Content) == 0 {
		return nil
	}
	value, _, err := configYAMLEffectiveMappingValue(document.Content[0], "transient-error-cooldown-seconds", nil)
	if err != nil || value == nil {
		return err
	}
	if _, _, err := configYAMLScalarValue(value, nil); err != nil {
		return err
	}
	for value.Kind == yaml.AliasNode {
		value = value.Alias
	}
	if value.Kind == yaml.ScalarNode && (value.Tag == "!!int" || value.Tag == "!!null") {
		return nil
	}
	return fmt.Errorf("transient-error-cooldown-seconds must be an integer")
}

// defaultConfigForYAML supplies defaults for keys absent from the YAML document.
func defaultConfigForYAML() Config {
	var cfg Config
	cfg.Routing.SessionAffinityRebindOnModels = []string{}
	cfg.Host = "127.0.0.1" // Default to loopback only; explicit config required for network exposure.
	cfg.ErrorLogsMaxFiles = defaultErrorLogsMaxFiles
	cfg.RedisUsageQueueRetentionSeconds = 60
	cfg.ImageArtifactCache.RetentionDays = defaultImageArtifactRetentionDays
	cfg.ImageArtifactCache.MaxTotalSizeMB = defaultImageArtifactCacheSizeMB
	cfg.Pprof.Addr = DefaultPprofAddr
	cfg.RemoteManagement.PanelGitHubRepository = DefaultPanelGitHubRepository
	cfg.RemoteManagement.CPAGitHubRepository = defaultCPAGitHubRepository
	cfg.CredentialInFlight = DefaultCredentialInFlightConfig()
	cfg.WebsocketAuth = true // Require authentication for WebSocket connections by default.
	// Quota refresh defaults to disabled (R-095); intervals must match quota.DefaultConfig.
	cfg.QuotaRefresh.Interval = 600     // 10 minutes
	cfg.QuotaRefresh.MaxInterval = 1800 // 30 minutes
	// UsageRetention zero-values are handled by persister.NewPersister (0 → default, -1 → disabled).
	// The refresh intervals use 0 as disabled and need explicit defaults before decoding.
	cfg.AutoRefreshInterval = defaultAutoRefreshInterval
	cfg.ModelRefreshInterval = defaultModelRefreshInterval
	return cfg
}

// LoadConfigOptional reads YAML from configFile.
// If optional is true and the file is missing, it returns an empty Config.
// If optional is true and the file is empty or invalid, it returns an empty Config.
func LoadConfigOptional(configFile string, optional bool) (*Config, error) {
	base, err := ReadConfigFile(configFile)
	if err == nil && !base.Exists() {
		err = os.ErrNotExist
	}
	if err != nil {
		if optional {
			if os.IsNotExist(err) || errors.Is(err, syscall.EISDIR) {
				// Missing and optional: return empty config (cloud deploy standby).
				return &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
			}
		}
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	data, err := yamlParsingBytes(base.Data)
	if err != nil {
		return nil, fmt.Errorf("failed to decode config file: %w", err)
	}
	// In cloud deploy mode (optional=true), if file is empty or contains only whitespace, return empty config.
	if optional && len(data) == 0 {
		return &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
	}

	if _, errDecode := decodeConfigYAMLStream(data, false); errDecode != nil {
		if optional {
			log.Warn("invalid optional configuration; waiting for a valid configuration")
			return &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
		}
		return nil, fmt.Errorf("failed to parse config file: %w", errDecode)
	}

	if errValidate := validateManagementSecretYAML(data); errValidate != nil {
		if optional {
			return &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
		}
		return nil, fmt.Errorf("failed to validate config file: %w", errValidate)
	}

	if errValidate := validateCredentialWeightYAML(data); errValidate != nil {
		if optional {
			log.Warnf("invalid optional configuration; waiting for a valid configuration: %v", errValidate)
			cfgOptional := &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}
			cfgOptional.NormalizePluginsConfig()
			return cfgOptional, nil
		}
		return nil, errValidate
	}

	if errValidate := validateTransientErrorCooldownYAML(data); errValidate != nil {
		if optional {
			log.Warnf("invalid optional configuration; waiting for a valid configuration: %v", errValidate)
			return &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
		}
		return nil, fmt.Errorf("failed to validate config file: %w", errValidate)
	}

	cfg := defaultConfigForYAML()
	if err = yaml.Unmarshal(data, &cfg); err != nil {
		if optional {
			// In cloud deploy mode, if YAML parsing fails, return empty config instead of error.
			log.Warn("invalid optional configuration; waiting for a valid configuration")
			return &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
		}
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}
	if err = cfg.validatePayloadReplace(); err != nil {
		return nil, err
	}
	if cfg.Port < 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("port %d is out of range [0, 65535]", cfg.Port)
	}
	cfg.CredentialConcurrency = cfg.CredentialConcurrency.WithDefaults()
	if errValidate := cfg.CredentialInFlight.Validate(); errValidate != nil {
		if optional {
			return &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
		}
		return nil, errValidate
	}
	if errValidate := cfg.Codex.LiveMediaRelay.Validate(); errValidate != nil {
		if optional {
			return &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
		}
		return nil, errValidate
	}
	if errValidate := cfg.ValidateCredentialWeights(); errValidate != nil {
		if optional {
			return &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
		}
		return nil, errValidate
	}
	if errValidate := validateXAIKeys(cfg.XAIKey); errValidate != nil {
		if optional {
			return &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
		}
		return nil, errValidate
	}
	if errOptions := cfg.normalizeProviderOptions(); errOptions != nil {
		return nil, errOptions
	}
	if errValidate := validateMetaKeys(cfg.MetaKey); errValidate != nil {
		return nil, errValidate
	}
	if err = validateStorageSizeConfig(&cfg); err != nil {
		return nil, err
	}
	cfg.APIKeys = mergeConfigAPIKeys(data, cfg.APIKeys)

	storedSecret, errSecret := normalizeManagementSecret(cfg.RemoteManagement.SecretKey)
	if errSecret != nil {
		return nil, errSecret
	}
	if storedSecret != cfg.RemoteManagement.SecretKey {
		cfg.RemoteManagement.SecretKey = storedSecret
		if errSave := updateConfigNestedScalar(
			configFile, []string{"remote-management", "secret-key"}, storedSecret, &base,
		); errSave != nil {
			log.Warn("failed to persist the hashed management key; using it in memory")
		}
	}

	cfg.RemoteManagement.PanelGitHubRepository = strings.TrimSpace(cfg.RemoteManagement.PanelGitHubRepository)
	if cfg.RemoteManagement.PanelGitHubRepository == "" {
		cfg.RemoteManagement.PanelGitHubRepository = DefaultPanelGitHubRepository
	}

	cfg.RemoteManagement.CPAGitHubRepository = strings.TrimSpace(cfg.RemoteManagement.CPAGitHubRepository)
	if cfg.RemoteManagement.CPAGitHubRepository == "" {
		cfg.RemoteManagement.CPAGitHubRepository = defaultCPAGitHubRepository
	}
	cfg.RemoteManagement.TrustedProxies, err = normalizeTrustedProxies(cfg.RemoteManagement.TrustedProxies)
	if err != nil {
		return nil, err
	}

	cfg.Pprof.Addr = strings.TrimSpace(cfg.Pprof.Addr)
	if cfg.Pprof.Addr == "" {
		cfg.Pprof.Addr = DefaultPprofAddr
	}

	if cfg.LogsMaxTotalSizeMB < 0 {
		cfg.LogsMaxTotalSizeMB = 0
	}

	if cfg.ErrorLogsMaxFiles < 0 {
		cfg.ErrorLogsMaxFiles = defaultErrorLogsMaxFiles
	}

	if cfg.RedisUsageQueueRetentionSeconds <= 0 {
		cfg.RedisUsageQueueRetentionSeconds = 60
	} else if cfg.RedisUsageQueueRetentionSeconds > 3600 {
		cfg.RedisUsageQueueRetentionSeconds = 3600
	}

	if cfg.MaxRetryCredentials < 0 {
		cfg.MaxRetryCredentials = 0
	}

	cfg.NormalizePluginsConfig()
	if errResolvePluginsDir := cfg.ResolvePluginsDir(); errResolvePluginsDir != nil && cfg.Plugins.Enabled {
		return nil, errResolvePluginsDir
	}

	// Sanitize Gemini API key configuration and migrate legacy entries.
	cfg.SanitizeGeminiKeys()
	cfg.SanitizeInteractionsKeys()

	// Sanitize Vertex-compatible API keys. An omitted base URL uses the built-in endpoint.
	cfg.SanitizeVertexCompatKeys()

	// Sanitize Codex and xAI keys.
	cfg.SanitizeCodexKeys()
	cfg.SanitizeXAIKeys()
	cfg.SanitizeMetaKeys()
	cfg.SanitizeCodexHeaderDefaults()
	cfg.sanitizeClaudeHeaderDefaults()

	// Sanitize Claude key headers
	cfg.SanitizeClaudeKeys()

	// Sanitize OpenAI compatibility providers: drop entries without base-url
	cfg.SanitizeOpenAICompatibility()

	// Normalize OAuth provider model exclusion map.
	cfg.OAuthExcludedModels = NormalizeOAuthExcludedModels(cfg.OAuthExcludedModels)

	// Normalize global OAuth model name aliases.
	cfg.SanitizeOAuthModelAlias()
	cfg.SanitizeOAuthSettings()

	// Normalize OAuth request-scoped error rules.
	cfg.SanitizeOAuthRequestScopedErrors()

	cfg.sanitizeModelCatalog()

	// Validate raw payload rules and drop invalid entries.
	cfg.sanitizePayloadRules()

	// Return the populated configuration struct.
	return &cfg, nil
}

// LastGoodPath returns the path to the last-known-good config backup.
func LastGoodPath(configFilePath string) string {
	return configFilePath + ".last-good"
}

// SaveLastGood copies the current config file to config.yaml.last-good.
func SaveLastGood(configFilePath string) error {
	data, err := os.ReadFile(configFilePath)
	if err != nil {
		return err
	}
	return SaveLastGoodSnapshot(configFilePath, data)
}

var ErrInvalidLastGoodSnapshot = errors.New("current configuration is invalid; last-good backup was not updated")

// SaveLastGoodSnapshot backs up a valid revision without re-reading the source file.
func SaveLastGoodSnapshot(configFilePath string, data []byte) error {
	document, errDecode := decodeConfigYAMLStream(data, false)
	if errDecode != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return ErrInvalidLastGoodSnapshot
	}
	if _, err := ParseConfigBytes(data); err != nil {
		return ErrInvalidLastGoodSnapshot
	}
	_, err := WriteConfigFile(LastGoodPath(configFilePath), data, nil)
	return err
}

// LoadWithFallback tries to load configFilePath; on failure, falls back to config.yaml.last-good.
// Returns (config, actualPath, fallback, error).
// fallback is true when the last-good file was used instead of the primary config.
func LoadWithFallback(configFilePath string) (*Config, string, bool, error) {
	cfg, err := LoadConfig(configFilePath)
	if err == nil {
		// Primary config loaded successfully — save as last-good
		if errSave := SaveLastGood(configFilePath); errSave != nil {
			log.WithError(errSave).Warn("failed to save last-good config")
		}
		return cfg, configFilePath, false, nil
	}

	// Primary config failed — try last-good
	lastGood := LastGoodPath(configFilePath)
	if _, statErr := os.Stat(lastGood); statErr != nil {
		// No last-good backup available
		return nil, configFilePath, false, fmt.Errorf("config load failed and no last-good backup: %w", err)
	}

	cfgFallback, errFallback := LoadConfig(lastGood)
	if errFallback != nil {
		return nil, configFilePath, false, fmt.Errorf(
			"config load failed (primary: %v, last-good: %v)", err, errFallback,
		)
	}

	return cfgFallback, configFilePath, true, nil
}
