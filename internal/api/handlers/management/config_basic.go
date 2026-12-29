package management

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/googleultra"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/buildinfo"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

const (
	latestReleaseUserAgent = "CLIProxyAPI"
	maxConfigYAMLBytes     = int64(10 << 20)
)

var (
	errConfigYAMLBodyTooLarge          = errors.New("config YAML body exceeds 10 MiB")
	errConfigYAMLChanged               = config.ErrConfigFileChanged
	errConfigYAMLManagementSecretAlias = errors.New(
		"remote-management.secret-key cannot use YAML aliases or merge keys",
	)
)

type remoteManagementConfigResponse struct {
	AllowRemote            bool     `json:"allow-remote"`
	TrustedProxies         []string `json:"trusted-proxies,omitempty"`
	SessionTTLSeconds      int64    `json:"session-ttl-seconds"`
	DisableControlPanel    bool     `json:"disable-control-panel"`
	AutoUpdatePanel        bool     `json:"auto-update-panel"`
	DisableAutoUpdatePanel bool     `json:"disable-auto-update-panel"`
	PanelGitHubRepository  string   `json:"panel-github-repository"`
	CPAGitHubRepository    string   `json:"cpa-github-repository"`
	AutoCheckUpdate        bool     `json:"auto-check-update"`
	AutoUpdateCPA          bool     `json:"auto-update-cpa"`
	CheckInterval          int      `json:"check-interval"`
}

type configValidationError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

type configValidationInternalError struct {
	err error
}

func (e *configValidationInternalError) Error() string {
	return "internal config validation failure"
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *configValidationInternalError) Unwrap() error {
	return e.err
}

var (
	configFieldPatterns = []struct {
		pattern *regexp.Regexp
		field   string
	}{
		{pattern: regexp.MustCompile(`\bapi-keys\[(\d+)]`), field: "api-keys"},
		{pattern: regexp.MustCompile(`\bport\b`), field: "port"},
		{pattern: regexp.MustCompile(`\bclaude\.cloak-cache-ttl\b`), field: "claude.cloak-cache-ttl"},
		{pattern: regexp.MustCompile(`\bcloak\.cache-ttl\b`), field: "claude-api-key.cloak.cache-ttl"},
		{pattern: regexp.MustCompile(`\bcodex-models-catalog-source\b`), field: "codex-models-catalog-source"},
		{pattern: regexp.MustCompile(`\bdevin-models-catalog-source\b`), field: "devin-models-catalog-source"},
		{pattern: regexp.MustCompile(`\bmodels-catalog-source\b`), field: "models-catalog-source"},
		{pattern: regexp.MustCompile(`\blogs-max-total-size-mb\b`), field: "logs-max-total-size-mb"},
		{pattern: regexp.MustCompile(`\brequest-retry\b`), field: "request-retry"},
		{pattern: regexp.MustCompile(`\bmax-retry-interval\b`), field: "max-retry-interval"},
		{pattern: regexp.MustCompile(`\busage-retention\.days\b`), field: "usage-retention.days"},
		{pattern: regexp.MustCompile(`\busage-retention\.max-db-size-mb\b`), field: "usage-retention.max-db-size-mb"},
		{
			pattern: regexp.MustCompile(`\busage-retention\.warning-threshold-pct\b`),
			field:   "usage-retention.warning-threshold-pct",
		},
		{
			pattern: regexp.MustCompile(`\bpanel-github-repository\b`),
			field:   "remote-management.panel-github-repository",
		},
		{pattern: regexp.MustCompile(`\bcpa-github-repository\b`), field: "remote-management.cpa-github-repository"},
		{pattern: regexp.MustCompile(`\btls cert\b`), field: "tls.cert"},
		{pattern: regexp.MustCompile(`\btls key\b`), field: "tls.key"},
	}
	yamlLinePattern              = regexp.MustCompile(`line\s+(\d+)`)
	deploymentConfigFieldPattern = regexp.MustCompile(
		`\b(max-request-body-bytes|response-compression\.min-bytes|codex\.upstream-request-compression-min-bytes|` +
			`codex-siwc-client-id|client\.codex\.web-search-result-cache(?:\.(?:enabled|ttl|limit))?|` +
			`routing\.session-affinity-rebind-on|tls-handshake-timeout-seconds|` +
			`remote-management\.session-ttl-seconds|antigravity\.tos-pause-window)\b`,
	)
	credentialInFlightFieldPattern = regexp.MustCompile(
		`\bcredential-in-flight\.(snapshot-interval|stale-after|max-part-bytes|` +
			`max-part-count|max-revision-bytes|max-aggregate-groups|max-details|max` +
			`-string-bytes|staging-retention)\b`,
	)
)

type configResponse struct {
	*config.Config
	RemoteManagement remoteManagementConfigResponse `json:"remote-management"`
	AuthIndexes      configAuthIndexResponse        `json:"auth-indexes"`
}

func (h *Handler) GetConfig(c *gin.Context) {
	cfg := h.configSnapshot()
	if cfg == nil {
		c.JSON(200, gin.H{})
		return
	}

	checkInterval := cfg.RemoteManagement.CheckInterval
	if checkInterval < minBackendUpdateCheckMinutes {
		checkInterval = int(defaultBackendUpdateCheckInterval / time.Minute)
	}

	authIndexes := h.buildConfigAuthIndexViews(cfg).response()
	payload, err := redactedManagementPayload(
		configResponse{
			Config:      cfg,
			AuthIndexes: authIndexes,
			RemoteManagement: remoteManagementConfigResponse{
				AllowRemote:            cfg.RemoteManagement.AllowRemote,
				TrustedProxies:         append([]string(nil), cfg.RemoteManagement.TrustedProxies...),
				SessionTTLSeconds:      int64(cfg.ManagementSessionTTL() / time.Second),
				DisableControlPanel:    cfg.RemoteManagement.DisableControlPanel,
				AutoUpdatePanel:        cfg.RemoteManagement.IsAutoUpdatePanel(),
				DisableAutoUpdatePanel: !cfg.RemoteManagement.IsAutoUpdatePanel(),
				PanelGitHubRepository:  cfg.RemoteManagement.PanelGitHubRepository,
				CPAGitHubRepository:    cfg.RemoteManagement.CPAGitHubRepository,
				AutoCheckUpdate:        cfg.RemoteManagement.AutoCheckUpdate,
				AutoUpdateCPA:          cfg.RemoteManagement.AutoUpdateCPA,
				CheckInterval:          checkInterval,
			},
		},
	)
	response, ok := payload.(map[string]any)
	if err != nil || !ok {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to redact management response"})
		return
	}
	response["google-ultra"] = gin.H{
		"configured":     !cfg.Home.Enabled && googleultra.IsConfigured(cfg),
		"client-version": cfg.GoogleUltra.ClientVersion,
	}
	addProviderKeyAliasReferences(response, cfg)
	c.JSON(http.StatusOK, response)
}

type releaseInfo struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	PublishedAt string `json:"published_at"`
}

// GetLatestVersion returns the latest release version from GitHub without downloading assets.
func (h *Handler) GetLatestVersion(c *gin.Context) {
	cfg := h.configSnapshot()
	client := &http.Client{Timeout: 10 * time.Second}
	proxyURL := ""
	if cfg != nil {
		proxyURL = strings.TrimSpace(cfg.ProxyURL)
	}
	if proxyURL != "" {
		sdkCfg := &sdkconfig.SDKConfig{ProxyURL: proxyURL}
		util.SetProxy(sdkCfg, client)
	}

	releaseURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", cpaRepositoryFromConfig(cfg))
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, releaseURL, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_create_failed", "message": err.Error()})
		return
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", latestReleaseUserAgent)
	if isGitHubAPIRequestURL(releaseURL) {
		if token := util.GitHubToken(); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "request_failed", "message": err.Error()})
		return
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("failed to close latest version response body")
		}
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		c.JSON(
			http.StatusBadGateway, gin.H{
				"error":   "unexpected_status",
				"message": fmt.Sprintf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(body))),
			},
		)
		return
	}

	var info releaseInfo
	if errDecode := json.NewDecoder(resp.Body).Decode(&info); errDecode != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "decode_failed", "message": errDecode.Error()})
		return
	}

	version := strings.TrimSpace(info.TagName)
	if version == "" {
		version = strings.TrimSpace(info.Name)
	}
	if version == "" {
		c.JSON(http.StatusBadGateway, gin.H{"error": "invalid_response", "message": "missing release version"})
		return
	}

	c.JSON(
		http.StatusOK, gin.H{
			"latest-version": version,
			"published-at":   strings.TrimSpace(info.PublishedAt),
		},
	)
}

// GetVersion returns the build metadata of the currently running server binary
// plus the minimum panel version required for compatibility. The management
// panel calls this on mount to decide whether to render a version mismatch banner.
func (h *Handler) GetVersion(c *gin.Context) {
	cfg := h.configSnapshot()
	var localRouting, localOAuth bool
	if cfg != nil && !cfg.Home.Enabled {
		localRouting = true
		localOAuth = strings.TrimSpace(cfg.AuthDir) != ""
	}
	targetedOAuth := localOAuth && h.authManager != nil
	copilotAvailable := localOAuth && sdkAuth.CopilotOAuthAvailable()
	googleUltraAvailable := localOAuth && googleultra.IsConfigured(cfg)
	response := gin.H{
		"version":           buildinfo.Version,
		"build_time":        buildinfo.BuildDate,
		"commit":            buildinfo.Commit,
		"min_panel_version": buildinfo.MinimumPanelVersion,
		"features": gin.H{
			"plugins":                            true,
			"payload_replace":                    true,
			"credential_connection_pool":         true,
			"deployment_config_settings":         true,
			"session_affinity_rebind":            localRouting,
			"session_affinity_rebind_on_models":  localRouting,
			"external_model_catalog_sources":     true,
			"codex_quota_reset_credit_selection": true,
			"tls_handshake_timeout":              true,
			"management_session_ttl":             true,
			"antigravity_tos_pause":              localRouting,
			"claude_native_tool_search_override": true,
			"vertex_openapi":                     true,
			"vertex_max_context_length":          true,
			"vertex_oauth_openapi":               localOAuth,
			"oauth_targeted_relogin":             targetedOAuth,
			"oauth_session_proxy":                localOAuth,
			"copilot_oauth":                      copilotAvailable,
			"google_ultra_oauth":                 googleUltraAvailable,
			"codex_siwc":                         h.supportsCodexSIWC(),
		},
	}
	if targetedOAuth {
		response["oauth_targeted_relogin_providers"] = oauthTargetedProviderNames(
			copilotAvailable, googleUltraAvailable,
		)
	}
	c.JSON(http.StatusOK, response)
}

func managementBodyErrorStatus(c *gin.Context, err error) int {
	limit := c.GetInt64(handlers.MaxRequestBodyBytesContextKey)
	if exceeded, ok := errors.AsType[*http.MaxBytesError](err); limit > 0 && ok && exceeded.Limit == limit {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

func readConfigYAMLBody(c *gin.Context) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxConfigYAMLBytes+1))
	if err == nil {
		if int64(len(body)) <= maxConfigYAMLBytes {
			return body, true
		}
		err = errConfigYAMLBodyTooLarge
	} else if _, ok := errors.AsType[*http.MaxBytesError](err); ok &&
		managementBodyErrorStatus(c, err) != http.StatusRequestEntityTooLarge {
		err = errConfigYAMLBodyTooLarge
	}

	rejectMutation(mutationRequestContext(c))
	if errors.Is(err, errConfigYAMLBodyTooLarge) ||
		managementBodyErrorStatus(c, err) == http.StatusRequestEntityTooLarge {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "body_too_large", "message": err.Error()})
	} else {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_yaml", "message": "cannot read request body"})
	}
	return nil, false
}

func (h *Handler) configYAMLRedactionKey() ([32]byte, error) {
	if h == nil || strings.TrimSpace(h.configFilePath) == "" {
		return configYAMLPlaceholderKey, nil
	}
	h.configYAMLKeyMu.Lock()
	defer h.configYAMLKeyMu.Unlock()
	if h.configYAMLKeyLoaded {
		return h.configYAMLKey, nil
	}
	key, err := loadOrCreateConfigYAMLRedactionKey(h.configFilePath)
	if err != nil {
		return [32]byte{}, err
	}
	h.configYAMLKey = key
	h.configYAMLKeyLoaded = true
	return key, nil
}

func loadOrCreateConfigYAMLRedactionKey(configFilePath string) ([32]byte, error) {
	root, keyName, err := openConfigYAMLRedactionKeyRoot(configFilePath)
	if err != nil {
		return [32]byte{}, err
	}
	defer func() { _ = root.Close() }()
	key, err := readConfigYAMLRedactionKey(root, keyName)
	if err == nil {
		return key, nil
	}
	if !os.IsNotExist(err) {
		return [32]byte{}, err
	}

	return withConfigYAMLRedactionKeyLock(
		root,
		keyName,
		func() ([32]byte, error) {
			key, err = readConfigYAMLRedactionKey(root, keyName)
			if err == nil {
				return key, nil
			}
			if !os.IsNotExist(err) {
				return [32]byte{}, err
			}
			if _, err = rand.Read(key[:]); err != nil {
				return [32]byte{}, fmt.Errorf("generate config YAML redaction key: %w", err)
			}
			file, tempName, errCreate := createConfigYAMLRedactionKeyCandidate(root, keyName)
			if errCreate != nil {
				return [32]byte{}, errCreate
			}
			fileOpen := true
			defer func() {
				if fileOpen {
					_ = file.Close()
				}
				if tempName != "" {
					_ = root.Remove(tempName)
				}
			}()
			if err = secureConfigYAMLRedactionKeyFile(file, false); err != nil {
				return [32]byte{}, fmt.Errorf("secure config YAML redaction key candidate: %w", err)
			}
			written, errWrite := file.Write(key[:])
			if errWrite != nil {
				return [32]byte{}, fmt.Errorf("write config YAML redaction key candidate: %w", errWrite)
			}
			if written != len(key) {
				return [32]byte{}, io.ErrShortWrite
			}
			if err = file.Sync(); err != nil {
				return [32]byte{}, fmt.Errorf("sync config YAML redaction key candidate: %w", err)
			}
			candidateInfo, errStat := file.Stat()
			if errStat != nil {
				return [32]byte{}, fmt.Errorf("inspect config YAML redaction key candidate: %w", errStat)
			}
			if err = file.Close(); err != nil {
				fileOpen = false
				return [32]byte{}, fmt.Errorf("close config YAML redaction key candidate: %w", err)
			}
			fileOpen = false
			pathInfo, errStat := root.Lstat(tempName)
			if errStat != nil {
				return [32]byte{}, fmt.Errorf("verify config YAML redaction key candidate: %w", errStat)
			}
			if !pathInfo.Mode().IsRegular() || !os.SameFile(candidateInfo, pathInfo) {
				return [32]byte{}, fmt.Errorf("config YAML redaction key candidate changed before publication")
			}
			if err = root.Rename(tempName, keyName); err != nil {
				return [32]byte{}, fmt.Errorf("publish config YAML redaction key: %w", err)
			}
			tempName = ""
			if err = syncConfigRoot(root); err != nil {
				return [32]byte{}, fmt.Errorf("sync config YAML redaction key directory: %w", err)
			}
			return key, nil
		},
	)
}

func DeriveArtifactAccessSigningKey(configFilePath string, namespace string) ([32]byte, error) {
	namespace = strings.TrimSpace(namespace)
	decodedNamespace, err := hex.DecodeString(namespace)
	if err != nil || len(decodedNamespace) != sha256.Size || namespace != strings.ToLower(namespace) {
		return [32]byte{}, fmt.Errorf("artifact instance namespace is invalid")
	}
	masterKey, err := loadOrCreateConfigYAMLRedactionKey(configFilePath)
	if err != nil {
		return [32]byte{}, fmt.Errorf("load config YAML redaction key for artifact access: %w", err)
	}
	mac := hmac.New(sha256.New, masterKey[:])
	_, _ = mac.Write([]byte("CLIProxyAPI/artifact-access-signing/v1"))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(namespace))
	return [sha256.Size]byte(mac.Sum(nil)), nil
}

func openConfigYAMLRedactionKeyRoot(configFilePath string) (*os.Root, string, error) {
	if writablePath := util.WritablePath(); writablePath != "" {
		root, err := util.OpenOrCreateDirectoryRoot(
			filepath.Join(writablePath, "management-state"), 0o700,
		)
		if err != nil {
			return nil, "", fmt.Errorf("open config YAML redaction key root: %w", err)
		}
		if err = secureConfigYAMLRedactionKeyRoot(root); err != nil {
			_ = root.Close()
			return nil, "", err
		}
		return root, "config-redaction.key", nil
	}

	keyPath, err := configYAMLRedactionKeyPath(configFilePath)
	if err != nil {
		return nil, "", err
	}
	dir := filepath.Dir(keyPath)
	root, err := util.OpenOrCreateDirectoryRoot(dir, 0o700)
	if err != nil {
		return nil, "", fmt.Errorf("open config YAML redaction key root: %w", err)
	}
	if err = secureConfigYAMLRedactionKeyRoot(root); err != nil {
		_ = root.Close()
		return nil, "", err
	}
	return root, filepath.Base(keyPath), nil
}

func secureConfigYAMLRedactionKeyRoot(root *os.Root) error {
	directory, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("open config YAML redaction key root directory: %w", err)
	}
	if err = secureConfigYAMLRedactionKeyFile(directory, true); err != nil {
		_ = directory.Close()
		return fmt.Errorf("secure config YAML redaction key root: %w", err)
	}
	if err = directory.Close(); err != nil {
		return fmt.Errorf("close config YAML redaction key root directory: %w", err)
	}
	return nil
}

func createConfigYAMLRedactionKeyCandidate(root *os.Root, keyName string) (*os.File, string, error) {
	for range 100 {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, "", fmt.Errorf("generate config YAML redaction key candidate name: %w", err)
		}
		name := fmt.Sprintf(".%s.tmp-%x", keyName, suffix)
		file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			return file, name, nil
		}
		if !os.IsExist(err) {
			return nil, "", fmt.Errorf("create config YAML redaction key candidate: %w", err)
		}
	}
	return nil, "", fmt.Errorf("create config YAML redaction key candidate: name collision limit exceeded")
}

func syncConfigRoot(root *os.Root) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := root.Open(".")
	if err != nil {
		return err
	}
	if err = directory.Sync(); err != nil {
		_ = directory.Close()
		return err
	}
	return directory.Close()
}

func configYAMLRedactionKeyPath(configFilePath string) (string, error) {
	if writablePath := util.WritablePath(); writablePath != "" {
		return filepath.Join(writablePath, "management-state", "config-redaction.key"), nil
	}
	targetPath, err := resolveConfigTargetPath(configFilePath)
	if err != nil {
		return "", err
	}
	absoluteTargetPath, err := filepath.Abs(targetPath)
	if err != nil {
		return "", fmt.Errorf("resolve config YAML redaction key target: %w", err)
	}
	targetIdentity, err := configYAMLRedactionKeyIdentity(absoluteTargetPath)
	if err != nil {
		return "", err
	}
	targetHash := sha256.Sum256([]byte(targetIdentity))
	return filepath.Join(
		filepath.Dir(absoluteTargetPath),
		fmt.Sprintf(".cliproxy-management-%x", targetHash),
		"config-redaction.key",
	), nil
}

func readConfigYAMLRedactionKey(root *os.Root, name string) ([32]byte, error) {
	var key [32]byte
	pathInfo, err := root.Lstat(name)
	if err != nil {
		return key, err
	}
	if !pathInfo.Mode().IsRegular() {
		return key, fmt.Errorf("config YAML redaction key is not a regular file")
	}
	file, err := root.Open(name)
	if err != nil {
		return key, err
	}
	defer func() { _ = file.Close() }()
	fileInfo, err := file.Stat()
	if err != nil {
		return key, err
	}
	if !fileInfo.Mode().IsRegular() || !os.SameFile(fileInfo, pathInfo) {
		return key, fmt.Errorf("config YAML redaction key changed during validation")
	}
	if err = secureConfigYAMLRedactionKeyFile(file, false); err != nil {
		return key, fmt.Errorf("secure config YAML redaction key: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(len(key)+1)))
	if err != nil {
		return key, err
	}
	if len(data) != len(key) {
		return key, fmt.Errorf("config YAML redaction key has invalid length")
	}
	copy(key[:], data)
	return key, nil
}

func resolveConfigTargetPath(path string) (string, error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		resolvedPath, errResolve := filepath.EvalSymlinks(path)
		if errResolve != nil {
			return "", errResolve
		}
		return resolvedPath, nil
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return path, nil
}

func respondConfigYAMLChanged(c *gin.Context, conditional bool) {
	status := http.StatusConflict
	if conditional {
		status = http.StatusPreconditionFailed
	}
	rejectMutation(mutationRequestContext(c))
	c.JSON(
		status, gin.H{
			"error":   "config_changed",
			"message": "config changed since it was loaded; review the latest version before saving again",
		},
	)
}

func configYAMLETag(data []byte, key [32]byte) string {
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write(data)
	return `"` + fmt.Sprintf("%x", mac.Sum(nil)) + `"`
}

func configYAMLMatchesIfMatch(header string, current []byte, key [32]byte) bool {
	expected := configYAMLETag(current, key)
	for candidate := range strings.SplitSeq(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || candidate == expected {
			return true
		}
	}
	return false
}

func (h *Handler) PutConfigYAML(c *gin.Context) {
	warnings := beginConfigCommitWarnings(c)
	body, ok := readConfigYAMLBody(c)
	if !ok {
		return
	}
	containsPlaceholder, errPlaceholder := configYAMLContainsPlaceholder(body)
	if errPlaceholder != nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_config", "message": errPlaceholder.Error()})
		return
	}

	h.commitMu.Lock()
	h.mu.Lock()
	commit, callback, ok := h.commitConfigYAMLLocked(c, body, containsPlaceholder)
	h.mu.Unlock()
	if commit.yamlCatalog != nil {
		defer h.commitMu.Unlock()
	} else {
		h.commitMu.Unlock()
	}
	if !ok {
		return
	}
	if !h.notifyConfigCommitted(c, callback, commit) || respondConfigDirectorySyncFailure(c, commit) {
		return
	}
	if warnings.cleanupErrorMessage() != "" {
		failMutation(mutationRequestContext(c))
	} else if commit.ModelCatalogPrepared {
		CompleteMutation(mutationRequestContext(c))
	} else if document, errDecode := decodeConfigYAML(body); errDecode == nil && len(document.Content) > 0 {
		aliases, _, aliasError := config.YAMLEffectiveMappingValue(document.Content[0], "oauth-model-alias")
		catalog, _, catalogError := config.YAMLEffectiveMappingValue(document.Content[0], "model-catalog")
		if aliasError == nil && catalogError == nil && aliases == nil && catalog == nil {
			CompleteMutation(mutationRequestContext(c))
		}
	}
	response := gin.H{"ok": true, "changed": []string{"config"}}
	if cleanupError := warnings.cleanupErrorMessage(); cleanupError != "" {
		response["cleanup_error"] = cleanupError
	}
	c.JSON(http.StatusOK, response)
}

// commitConfigYAMLLocked validates, persists and publishes a complete YAML config.
// Caller must hold h.mu and h.commitMu.
func (h *Handler) commitConfigYAMLLocked(
	c *gin.Context,
	body []byte,
	containsPlaceholder bool,
) (ConfigCommit, ConfigCommittedFunc, bool) {
	base, errRead := config.ReadConfigFile(h.configFilePath)
	if errRead != nil {
		log.WithError(errRead).Error("failed to read current config YAML")
		c.JSON(
			http.StatusInternalServerError, gin.H{"error": "read_failed", "message": "cannot read current config file"},
		)
		return ConfigCommit{}, nil, false
	}
	current, currentExists := base.Data, base.Exists()
	ifMatch := strings.TrimSpace(strings.Join(c.Request.Header.Values("If-Match"), ","))
	var placeholderKey [32]byte
	if currentExists && (containsPlaceholder || ifMatch != "") {
		var errKey error
		placeholderKey, errKey = h.configYAMLRedactionKey()
		if errKey != nil {
			log.WithError(errKey).Error("failed to load config YAML redaction key")
			c.JSON(
				http.StatusInternalServerError,
				gin.H{"error": "redaction_key_failed", "message": "failed to load config redaction state"},
			)
			return ConfigCommit{}, nil, false
		}
	}
	if ifMatch != "" && (!currentExists || !configYAMLMatchesIfMatch(ifMatch, current, placeholderKey)) {
		respondConfigYAMLChanged(c, true)
		return ConfigCommit{}, nil, false
	}
	switch {
	case currentExists && containsPlaceholder:
		var err error
		body, err = restoreConfigYAMLPlaceholdersWithKey(body, current, placeholderKey)
		if err != nil {
			rejectMutation(mutationRequestContext(c))
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_config", "message": err.Error()})
			return ConfigCommit{}, nil, false
		}
	case currentExists:
	case containsPlaceholder:
		rejectMutation(mutationRequestContext(c))
		c.JSON(
			http.StatusUnprocessableEntity,
			gin.H{"error": "invalid_config", "message": "redacted values require the current config file"},
		)
		return ConfigCommit{}, nil, false
	}

	newCfg, _, errValidate := h.validateConfigBody(body, current)
	if errValidate != nil {
		if internalError, ok := errors.AsType[*configValidationInternalError](errValidate); ok {
			log.WithError(internalError.Unwrap()).Error("failed to validate config YAML")
			c.JSON(
				http.StatusInternalServerError, gin.H{"error": "validation_failed", "message": internalError.Error()},
			)
			return ConfigCommit{}, nil, false
		}
		rejectMutation(mutationRequestContext(c))
		issue := configYAMLValidationDetail(errValidate)
		c.JSON(
			http.StatusUnprocessableEntity, gin.H{
				"error": "invalid_config", "message": issue.Message, "field": issue.Field,
			},
		)
		return ConfigCommit{}, nil, false
	}

	body, errValidate = config.MigrateRoutingSessionAffinityYAML(body)
	if errValidate != nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_config", "message": errValidate.Error()})
		return ConfigCommit{}, nil, false
	}

	persistedData, errPersisted := configYAMLWithManagementSecret(
		body,
		newCfg.RemoteManagement.SecretKey,
	)
	if errPersisted != nil {
		if errors.Is(errPersisted, errConfigYAMLManagementSecretAlias) || errors.Is(
			errPersisted, config.ErrRepeatedManagementSecret,
		) {
			rejectMutation(mutationRequestContext(c))
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_config", "message": errPersisted.Error()})
			return ConfigCommit{}, nil, false
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "write_failed", "message": "failed to secure config"})
		return ConfigCommit{}, nil, false
	}

	if currentExists {
		if errCheck := base.Check(h.configFilePath); errCheck != nil {
			if errors.Is(errCheck, errConfigYAMLChanged) {
				respondConfigYAMLChanged(c, ifMatch != "")
			} else {
				log.WithError(errCheck).Error("failed to recheck config YAML before backup")
				c.JSON(
					http.StatusInternalServerError,
					gin.H{"error": "read_failed", "message": "cannot read current config file"},
				)
			}
			return ConfigCommit{}, nil, false
		}
		if err := config.SaveLastGoodSnapshot(h.configFilePath, current); errors.Is(
			err, config.ErrInvalidLastGoodSnapshot,
		) {
			log.Warn(err.Error())
		} else if err != nil {
			log.WithError(err).Error("failed to save last-good config")
			c.JSON(
				http.StatusInternalServerError,
				gin.H{"error": "backup_failed", "message": "failed to save config backup"},
			)
			return ConfigCommit{}, nil, false
		}
	}

	catalog, errCatalog := h.prepareConfigYAMLCatalog(
		body, newCfg, current, currentExists, ifMatch != "" && ifMatch != "*",
	)
	if errCatalog != nil {
		respondModelCatalogMutationError(c, errCatalog)
		return ConfigCommit{}, nil, false
	}
	catalogPrepared := false
	defer func() {
		if catalog != nil && !catalogPrepared {
			if errRollback := catalog.transaction.Rollback(); errRollback != nil {
				log.WithError(errRollback).Error("failed to restore model catalog after YAML persistence failure")
			}
		}
	}()
	rollbackMigration, errMigration := h.prepareUsageDataDirMigration(newCfg)
	if errMigration != nil {
		c.JSON(
			http.StatusInternalServerError, gin.H{"error": "migration_state_failed", "message": errMigration.Error()},
		)
		return ConfigCommit{}, nil, false
	}
	writeConfig := config.WriteConfigFile
	if h.configFileWriter != nil {
		writeConfig = h.configFileWriter
	}
	written, err := writeConfig(h.configFilePath, persistedData, &base)
	if err != nil && !written.Exists() {
		if errRollback := rollbackMigration(); errRollback != nil {
			log.WithError(errRollback).
				Error("failed to restore usage directory migration after configuration write failure")
		}
		if errors.Is(err, errConfigYAMLChanged) {
			respondConfigYAMLChanged(c, ifMatch != "")
		} else {
			log.WithError(err).Error("failed to write config YAML")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "write_failed", "message": "failed to write config"})
		}
		return ConfigCommit{}, nil, false
	}
	if catalog != nil {
		catalog.rollbackUsage = rollbackMigration
		catalog.written = written
	}
	ctx := mutationRequestContext(c)
	recordConfigReplacement(ctx, err)
	digest := sha256.Sum256(written.Data)
	commit, callback := h.publishConfigLocked(newCfg, hex.EncodeToString(digest[:]))
	commit.directorySyncFailed = err != nil
	if catalog != nil {
		commit.ModelCatalogPrepared = true
		commit.yamlCatalog = catalog
		catalogPrepared = true
	}
	RecordMutationEffect(ctx, "configuration.published", "configuration")
	return commit, callback, true
}

func configYAMLWithManagementSecret(body []byte, secret string) ([]byte, error) {
	document, errDecode := decodeConfigYAML(body)
	if errDecode != nil {
		return nil, errDecode
	}
	if len(document.Content) == 0 || document.Content[0] == nil {
		return nil, fmt.Errorf("config YAML has no document root")
	}
	root := document.Content[0]
	remoteManagement, merged, errLookup := config.YAMLEffectiveMappingValue(root, "remote-management")
	if errLookup != nil {
		return nil, errLookup
	}
	if remoteManagement == nil {
		return body, nil
	}
	if merged || remoteManagement.Kind == yaml.AliasNode {
		return nil, errConfigYAMLManagementSecretAlias
	}
	secretNode, merged, errLookup := config.YAMLEffectiveMappingValue(remoteManagement, "secret-key")
	if errLookup != nil {
		return nil, errLookup
	}
	if secretNode == nil {
		return body, nil
	}
	if merged || secretNode.Kind == yaml.AliasNode {
		return nil, errConfigYAMLManagementSecretAlias
	}
	if err := config.CheckManagementSecretCopies(document, secretNode); err != nil {
		return nil, err
	}
	secretNode.Kind = yaml.ScalarNode
	secretNode.Tag = "!!str"
	secretNode.Value = secret
	secretNode.Content = nil
	secretNode.Alias = nil
	return config.RewriteConfigYAML(body, document)
}

// ValidateConfigYAML validates a YAML config body without saving.
func inferConfigValidationField(message string) string {
	if field := credentialInFlightFieldPattern.FindString(message); field != "" {
		return field
	}
	if field := deploymentConfigFieldPattern.FindString(message); field != "" {
		return field
	}
	for _, candidate := range configFieldPatterns {
		if candidate.pattern.MatchString(message) {
			return candidate.field
		}
	}
	if matches := yamlLinePattern.FindStringSubmatch(message); len(matches) == 2 {
		return "line " + matches[1]
	}
	if strings.Contains(message, "failed to parse config file") || strings.Contains(
		message, "YAML parse error",
	) || strings.Contains(message, "yaml:") {
		return "$yaml"
	}
	return ""
}

func (h *Handler) ValidateConfigYAML(c *gin.Context) {
	body, ok := readConfigYAMLBody(c)
	if !ok {
		return
	}
	warnings, errValidate := h.previewConfigYAML(body)
	if errValidate != nil {
		if internalError, ok := errors.AsType[*configValidationInternalError](errValidate); ok {
			log.WithError(internalError.Unwrap()).Error("failed to validate config YAML")
			c.JSON(
				http.StatusInternalServerError, gin.H{"error": "validation_failed", "message": internalError.Error()},
			)
			return
		}
		rejectMutation(mutationRequestContext(c))
		c.JSON(
			http.StatusOK, gin.H{
				"valid": false, "errors": []configValidationError{configYAMLValidationDetail(errValidate)},
				"warnings": warnings,
			},
		)
		return
	}
	c.JSON(
		http.StatusOK, gin.H{
			"valid":    true,
			"errors":   []configValidationError{},
			"warnings": warnings,
		},
	)
}

// validateConfigBody validates a YAML config body and returns the parsed config, warnings, and any error.
func (h *Handler) validateConfigBody(body []byte, baseline ...[]byte) (*config.Config, []string, error) {
	document, errDecode := decodeConfigYAML(body)
	if errDecode != nil {
		return nil, nil, errDecode
	}
	var cfg config.Config
	if err := document.Decode(&cfg); err != nil {
		return nil, nil, fmt.Errorf("YAML parse error: %w", err)
	}
	var warnings []string
	if len(baseline) > 0 {
		var err error
		warnings, err = validateConfigYAMLRules(&cfg, baseline[0])
		if err != nil {
			return nil, warnings, err
		}
	}

	loaded, err := config.ParseConfigBytes(body)
	if err != nil {
		return nil, nil, err
	}

	warnings = append(warnings, config.ValidateConfig(loaded)...)
	return loaded, warnings, nil
}

// GetConfigYAML returns config.yaml with sensitive scalar values redacted.
// YAML comments and mapping order are preserved.
func (h *Handler) GetConfigYAML(c *gin.Context) {
	data, err := os.ReadFile(h.configFilePath)
	if err != nil {
		if os.IsNotExist(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found", "message": "config file not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "read_failed", "message": err.Error()})
		return
	}
	placeholderKey, err := h.configYAMLRedactionKey()
	if err != nil {
		log.WithError(err).Error("failed to load config YAML redaction key")
		c.JSON(
			http.StatusInternalServerError,
			gin.H{"error": "redaction_key_failed", "message": "failed to load config redaction state"},
		)
		return
	}
	redacted, err := redactConfigYAMLWithKey(data, placeholderKey)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "redaction_failed", "message": err.Error()})
		return
	}
	c.Header("Content-Type", "application/yaml")
	c.Header("ETag", configYAMLETag(data, placeholderKey))
	c.Header("Cache-Control", "no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	if _, err = c.Writer.Write(redacted); err != nil {
		log.WithError(err).Warn("failed to write redacted config YAML response")
	}
}

// GetDebug returns the debug flag.
func (h *Handler) GetDebug(c *gin.Context) {
	cfg := h.configSnapshot()
	// configSnapshot may be nil for a handler created without runtime configuration.
	// noinspection GoDfaConstantCondition
	c.JSON(200, gin.H{"debug": cfg != nil && cfg.Debug})
}
func (h *Handler) PutDebug(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, v bool) { cfg.Debug = v })
}

// GetUsageStatisticsEnabled returns the usage statistics enabled flag.
func (h *Handler) GetUsageStatisticsEnabled(c *gin.Context) {
	cfg := h.configSnapshot()
	// configSnapshot may be nil for a handler created without runtime configuration.
	// noinspection GoDfaConstantCondition
	c.JSON(200, gin.H{"usage-statistics-enabled": cfg != nil && cfg.UsageStatisticsEnabled})
}
func (h *Handler) PutUsageStatisticsEnabled(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, v bool) { cfg.UsageStatisticsEnabled = v })
}

// GetLoggingToFile returns the logging-to-file flag.
func (h *Handler) GetLoggingToFile(c *gin.Context) {
	cfg := h.configSnapshot()
	// configSnapshot may be nil for a handler created without runtime configuration.
	// noinspection GoDfaConstantCondition
	c.JSON(200, gin.H{"logging-to-file": cfg != nil && cfg.LoggingToFile})
}
func (h *Handler) PutLoggingToFile(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, v bool) { cfg.LoggingToFile = v })
}

// GetLogsMaxTotalSizeMB returns the logs max total size in MB.
func (h *Handler) GetLogsMaxTotalSizeMB(c *gin.Context) {
	cfg := h.configSnapshot()
	value := 0
	if cfg != nil {
		value = cfg.LogsMaxTotalSizeMB
	}
	c.JSON(200, gin.H{"logs-max-total-size-mb": value})
}
func (h *Handler) PutLogsMaxTotalSizeMB(c *gin.Context) {
	var body struct {
		Value *int `json:"value"`
	}
	if errBindJSON := c.ShouldBindJSON(&body); errBindJSON != nil || body.Value == nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	value := max(*body.Value, 0)
	if value > config.MaxStorageSizeMB {
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusBadRequest, gin.H{"error": "logs-max-total-size-mb exceeds the supported range"})
		return
	}
	if _, ok := h.mutateConfig(
		c, func(cfg *config.Config) error {
			cfg.LogsMaxTotalSizeMB = value
			return nil
		},
	); ok {
		completeConfigMutation(mutationRequestContext(c))
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// GetErrorLogsMaxFiles returns the error logs max files count.
func (h *Handler) GetErrorLogsMaxFiles(c *gin.Context) {
	cfg := h.configSnapshot()
	value := 0
	if cfg != nil {
		value = cfg.ErrorLogsMaxFiles
	}
	c.JSON(200, gin.H{"error-logs-max-files": value})
}
func (h *Handler) PutErrorLogsMaxFiles(c *gin.Context) {
	var body struct {
		Value *int `json:"value"`
	}
	if errBindJSON := c.ShouldBindJSON(&body); errBindJSON != nil || body.Value == nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	value := *body.Value
	if value < 0 {
		value = 10
	}
	if _, ok := h.mutateConfig(
		c, func(cfg *config.Config) error {
			cfg.ErrorLogsMaxFiles = value
			return nil
		},
	); ok {
		completeConfigMutation(mutationRequestContext(c))
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// GetRequestLog returns the request log flag.
func (h *Handler) GetRequestLog(c *gin.Context) {
	cfg := h.configSnapshot()
	// configSnapshot may be nil for a handler created without runtime configuration.
	// noinspection GoDfaConstantCondition
	c.JSON(200, gin.H{"request-log": cfg != nil && cfg.RequestLog})
}
func (h *Handler) PutRequestLog(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, v bool) { cfg.RequestLog = v })
}

// GetWebsocketAuth returns the WebSocket auth flag.
func (h *Handler) GetWebsocketAuth(c *gin.Context) {
	cfg := h.configSnapshot()
	// configSnapshot may be nil for a handler created without runtime configuration.
	// noinspection GoDfaConstantCondition
	c.JSON(200, gin.H{"ws-auth": cfg != nil && cfg.WebsocketAuth})
}
func (h *Handler) PutWebsocketAuth(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, v bool) { cfg.WebsocketAuth = v })
}

// GetRequestRetry returns the request retry count.
func (h *Handler) GetRequestRetry(c *gin.Context) {
	cfg := h.configSnapshot()
	value := 0
	if cfg != nil {
		value = cfg.RequestRetry
	}
	c.JSON(200, gin.H{"request-retry": value})
}
func (h *Handler) PutRequestRetry(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, v int) { cfg.RequestRetry = v })
}

// GetMaxRetryCredentials 返回每次请求最多尝试的凭证数，非正数表示尝试全部可用凭证
func (h *Handler) GetMaxRetryCredentials(c *gin.Context) {
	cfg := h.configSnapshot()
	value := 0
	if cfg != nil {
		value = cfg.MaxRetryCredentials
	}
	c.JSON(http.StatusOK, gin.H{"max-retry-credentials": value})
}

func (h *Handler) PutMaxRetryCredentials(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, value int) { cfg.MaxRetryCredentials = value })
}

// GetMaxRetryInterval returns the max retry interval.
func (h *Handler) GetMaxRetryInterval(c *gin.Context) {
	cfg := h.configSnapshot()
	value := 0
	if cfg != nil {
		value = cfg.MaxRetryInterval
	}
	c.JSON(200, gin.H{"max-retry-interval": value})
}
func (h *Handler) PutMaxRetryInterval(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, v int) { cfg.MaxRetryInterval = v })
}

// GetForceModelPrefix returns the force model prefix flag.
func (h *Handler) GetForceModelPrefix(c *gin.Context) {
	cfg := h.configSnapshot()
	// configSnapshot may be nil for a handler created without runtime configuration.
	// noinspection GoDfaConstantCondition
	c.JSON(200, gin.H{"force-model-prefix": cfg != nil && cfg.ForceModelPrefix})
}
func (h *Handler) PutForceModelPrefix(c *gin.Context) {
	updateConfigField(h, c, func(cfg *config.Config, v bool) { cfg.ForceModelPrefix = v })
}

func normalizeRoutingStrategy(strategy string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(strategy))
	switch normalized {
	case "", "round-robin", "roundrobin", "rr":
		return "round-robin", true
	case "weighted-round-robin", "weightedroundrobin", "wrr":
		return "weighted-round-robin", true
	case "quota-aware", "quotaaware", "qa":
		return "quota-aware", true
	case "fill-first", "fillfirst", "ff":
		return "fill-first", true
	default:
		return "", false
	}
}

// GetRoutingStrategy returns the routing strategy.
func (h *Handler) GetRoutingStrategy(c *gin.Context) {
	cfg := h.configSnapshot()
	if cfg == nil {
		c.JSON(200, gin.H{"strategy": ""})
		return
	}
	strategy, ok := normalizeRoutingStrategy(cfg.Routing.Strategy)
	if !ok {
		c.JSON(200, gin.H{"strategy": strings.TrimSpace(cfg.Routing.Strategy)})
		return
	}
	c.JSON(200, gin.H{"strategy": strategy})
}
func (h *Handler) PutRoutingStrategy(c *gin.Context) {
	var body struct {
		Value *string `json:"value"`
	}
	if errBindJSON := c.ShouldBindJSON(&body); errBindJSON != nil || body.Value == nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	normalized, ok := normalizeRoutingStrategy(*body.Value)
	if !ok {
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid strategy"})
		return
	}
	if _, ok = h.mutateConfig(
		c, func(cfg *config.Config) error {
			cfg.Routing.Strategy = normalized
			return nil
		},
	); ok {
		completeConfigMutation(mutationRequestContext(c))
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// GetAutoRefreshInterval returns the auto refresh interval.
func (h *Handler) GetAutoRefreshInterval(c *gin.Context) {
	cfg := h.configSnapshot()
	value := 0
	if cfg != nil {
		value = cfg.AutoRefreshInterval
	}
	c.JSON(200, gin.H{"auto-refresh-interval": value})
}
func (h *Handler) PutAutoRefreshInterval(c *gin.Context) {
	var body struct {
		Value *int `json:"value"`
	}
	if errBindJSON := c.ShouldBindJSON(&body); errBindJSON != nil || body.Value == nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	value := max(*body.Value, 0)
	if _, ok := h.mutateConfig(
		c, func(cfg *config.Config) error {
			cfg.AutoRefreshInterval = value
			return nil
		},
	); ok {
		completeConfigMutation(mutationRequestContext(c))
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// GetProxyURL returns the proxy URL.
func (h *Handler) GetProxyURL(c *gin.Context) {
	cfg := h.configSnapshot()
	value := ""
	if cfg != nil {
		value = cfg.ProxyURL
	}
	c.JSON(200, gin.H{"proxy-url": value})
}
func (h *Handler) PutProxyURL(c *gin.Context) {
	h.updateStringFieldValidated(
		c, func(v string) error {
			if v == "" {
				return nil
			}
			if errValidate := proxyutil.ValidateProxyURL(v); errValidate != nil {
				return fmt.Errorf("invalid proxy-url: %w", errValidate)
			}
			return nil
		}, func(cfg *config.Config, v string) { cfg.ProxyURL = v },
	)
}
func (h *Handler) DeleteProxyURL(c *gin.Context) {
	if _, ok := h.mutateConfig(
		c, func(cfg *config.Config) error {
			cfg.ProxyURL = ""
			return nil
		},
	); ok {
		completeConfigMutation(mutationRequestContext(c))
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}
