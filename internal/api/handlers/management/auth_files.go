package management

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/antigravity"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	geminiAuth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/gemini"
	iflowauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/iflow"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/kimi"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/oauthcommon"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/qwen"
	xaiauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/xai"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/credentialweight"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

var (
	lastRefreshKeys = []string{
		"last_refresh",
		"lastRefresh",
		"last_refreshed_at",
		"lastRefreshedAt",
	}
	errInvalidAuthUpload             = errors.New("invalid auth file")
	errAuthFileChangedDuringDeletion = errors.New("auth file changed during deletion")
	errPluginVirtualAuth             = errors.New(
		"plugin virtual auth cannot be modified directly; edit or delete the source auth file",
	)
)

const (
	anthropicCallbackPort = 54545
	geminiCallbackPort    = 8085
	codexCallbackPort     = 1455
	authUploadByteLimit   = 10 << 20
)

type callbackForwarder struct {
	provider string
	port     int
	server   *http.Server
	done     chan struct{}
}

var (
	callbackForwardersMu sync.Mutex
	callbackForwarders   = make(map[int]*callbackForwarder)
)

func extractLastRefreshTimestamp(meta map[string]any) (time.Time, bool) {
	if len(meta) == 0 {
		return time.Time{}, false
	}
	for _, key := range lastRefreshKeys {
		if val, ok := meta[key]; ok {
			if ts, ok1 := parseLastRefreshValue(val); ok1 {
				return ts, true
			}
		}
	}
	return time.Time{}, false
}

func parseLastRefreshValue(v any) (time.Time, bool) {
	switch val := v.(type) {
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return time.Time{}, false
		}
		layouts := []string{time.RFC3339, time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05Z07:00"}
		for _, layout := range layouts {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts.UTC(), true
			}
		}
		if unix, err := strconv.ParseInt(s, 10, 64); err == nil && unix > 0 {
			return time.Unix(unix, 0).UTC(), true
		}
	case float64:
		if val <= 0 {
			return time.Time{}, false
		}
		return time.Unix(int64(val), 0).UTC(), true
	case int64:
		if val <= 0 {
			return time.Time{}, false
		}
		return time.Unix(val, 0).UTC(), true
	case int:
		if val <= 0 {
			return time.Time{}, false
		}
		return time.Unix(int64(val), 0).UTC(), true
	case json.Number:
		if i, err := val.Int64(); err == nil && i > 0 {
			return time.Unix(i, 0).UTC(), true
		}
	}
	return time.Time{}, false
}

func isWebUIRequest(c *gin.Context) bool {
	raw := strings.TrimSpace(c.Query("is_webui"))
	if raw == "" {
		return false
	}
	switch strings.ToLower(raw) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func callbackForwardHandler(provider, targetBase string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if provider == "codex" {
			for _, state := range r.URL.Query()["state"] {
				if session, ok := oauthSessions.get(state); ok && session.Provider == siwcFlowProvider {
					// SIWC requires the initiating management session and nonce on its dedicated POST.
					w.Header().Set("Referrer-Policy", "no-referrer")
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					_, _ = io.WriteString(w, "Paste this tab’s full address into the ChatGPT authorization dialog.")
					return
				}
			}
		}
		target := targetBase
		if raw := r.URL.RawQuery; raw != "" {
			if strings.Contains(target, "?") {
				target += "&" + raw
			} else {
				target += "?" + raw
			}
		}
		http.Redirect(w, r, target, http.StatusFound)
	}
}

func startCallbackForwarder(port int, provider, targetBase string) (*callbackForwarder, error) {
	callbackForwardersMu.Lock()
	prev := callbackForwarders[port]
	if prev != nil {
		delete(callbackForwarders, port)
	}
	callbackForwardersMu.Unlock()

	if prev != nil {
		stopForwarderInstance(port, prev)
	}

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on %s: %w", addr, err)
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port

	srv := &http.Server{
		Handler:           callbackForwardHandler(provider, targetBase),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
	}
	done := make(chan struct{})

	go func() {
		if errServe := srv.Serve(ln); errServe != nil && !errors.Is(errServe, http.ErrServerClosed) {
			log.WithError(errServe).Warnf("callback forwarder for %s stopped unexpectedly", provider)
		}
		close(done)
	}()

	forwarder := &callbackForwarder{
		provider: provider,
		port:     actualPort,
		server:   srv,
		done:     done,
	}

	callbackForwardersMu.Lock()
	callbackForwarders[actualPort] = forwarder
	callbackForwardersMu.Unlock()

	log.Infof("callback forwarder for %s listening on 127.0.0.1:%d", provider, actualPort)

	return forwarder, nil
}

func stopCallbackForwarderInstance(port int, forwarder *callbackForwarder) {
	if forwarder == nil {
		return
	}
	callbackForwardersMu.Lock()
	if current := callbackForwarders[port]; current == forwarder {
		delete(callbackForwarders, port)
	}
	callbackForwardersMu.Unlock()

	stopForwarderInstance(port, forwarder)
}

func stopForwarderInstance(port int, forwarder *callbackForwarder) {
	if forwarder == nil || forwarder.server == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := forwarder.server.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.WithError(err).Warnf("failed to shut down callback forwarder on port %d", port)
	}

	select {
	case <-forwarder.done:
	case <-time.After(2 * time.Second):
	}

	log.Infof("callback forwarder on port %d stopped", port)
}

func (h *Handler) authDirSnapshot() string {
	cfg := h.configSnapshot()
	if cfg == nil {
		return ""
	}
	return strings.TrimSpace(cfg.AuthDir)
}

func (h *Handler) authFlowConfig(c *gin.Context) (*config.Config, bool) {
	if c.Request.Method == http.MethodGet && SessionID(c.Request.Context()) != ([sha256.Size]byte{}) {
		proofs := c.Request.Header.Values(oauthNonceHeader)
		if len(proofs) != 1 || len(strings.TrimSpace(proofs[0])) == 0 || len(proofs[0]) > maxOAuthNonceLength {
			rejectMutation(c.Request.Context())
			c.JSON(http.StatusBadRequest, gin.H{"error": "oauth initiator credential is required"})
			return nil, false
		}
	}
	cfg := h.configSnapshot()
	if cfg == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "config unavailable"})
		return nil, false
	}
	flowCfg, err := config.Clone(cfg)
	if err != nil {
		log.WithError(err).Error("failed to snapshot config for authentication flow")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to snapshot config"})
		return nil, false
	}
	if strings.TrimSpace(flowCfg.AuthDir) == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth directory not configured"})
		return nil, false
	}
	if options := oauthStartFromContext(c.Request.Context()); options != nil {
		if flowCfg.Home.Enabled {
			rejectMutation(c.Request.Context())
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "local OAuth is unavailable in Home mode"})
			return nil, false
		}
		flowCfg.ProxyURL = options.effectiveProxy(flowCfg.ProxyURL)
		if !validOAuthProxy(flowCfg.ProxyURL) {
			rejectMutation(c.Request.Context())
			c.JSON(http.StatusBadRequest, gin.H{"error": "effective login proxy is invalid"})
			return nil, false
		}
		if target := options.target; target != nil {
			if resolved, ok := oauthReloginPath(
				flowCfg.AuthDir, target.path, target.id,
			); !ok || resolved != target.realPath {
				rejectMutation(c.Request.Context())
				c.JSON(http.StatusConflict, gin.H{"error": "selected credential changed; start login again"})
				return nil, false
			}
		}
	}
	return flowCfg, true
}

func managementCallbackURL(cfg *config.Config, path string) (string, error) {
	if cfg == nil || cfg.Port <= 0 {
		return "", fmt.Errorf("server port is not configured")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	scheme := "http"
	if cfg.TLS.Enable {
		scheme = "https"
	}
	return fmt.Sprintf("%s://127.0.0.1:%d%s", scheme, cfg.Port, path), nil
}

func (h *Handler) ListAuthFiles(c *gin.Context) {
	if h == nil {
		c.JSON(500, gin.H{"error": "handler not initialized"})
		return
	}
	pagination, err := parseAuthFilesPagination(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if h.authManager == nil {
		authDir := h.authDirSnapshot()
		if authDir == "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth directory not configured"})
			return
		}
		h.listAuthFilesFromDisk(c, authDir, pagination)
		return
	}
	nameFilter := strings.TrimSpace(c.Query("name"))
	authIndexFilter := strings.TrimSpace(c.Query("auth_index"))
	auths := h.authManager.List()
	if authIndexFilter != "" {
		var exact []*coreauth.Auth
		for _, auth := range auths {
			if auth != nil && strings.TrimSpace(auth.Index) == authIndexFilter && matchesAuthFileLookup(
				auth, nameFilter, "",
			) {
				exact = append(exact, auth)
			}
		}
		if len(exact) > 0 {
			auths = exact
		}
	}
	observedAt := time.Now().UTC()
	cooldownsKnown := !h.authManager.HomeEnabled()
	var selectQuotaPlugin func(string) string
	if host := h.quotaPluginHost(); host != nil {
		selectQuotaPlugin = host.QuotaPluginSelector(c.Request.Context())
	}
	total, end := 0, 0
	if pagination.enabled {
		auths, total, end = sortedPaginatedAuths(auths, nameFilter, authIndexFilter, pagination)
	}
	files := make([]gin.H, 0, len(auths))
	for _, auth := range auths {
		if !pagination.enabled && !matchesAuthFileLookup(auth, nameFilter, authIndexFilter) {
			continue
		}
		auth.EnsureIndex()
		if entry := h.buildAuthFileEntry(auth); entry != nil {
			var pluginID string
			if selectQuotaPlugin != nil {
				pluginID = selectQuotaPlugin(auth.Provider)
			}
			if pluginID != "" {
				entry["supports_quota"] = true
				entry["quota_provider"] = auth.Provider
				if !auth.Disabled && auth.Status != coreauth.StatusDisabled {
					entry["quota_plugin_id"] = pluginID
				}
			} else if _, hasProbe := quotaProbeFromAuth(auth); hasProbe {
				entry["supports_quota"] = true
			}
			entry["cooldowns"] = nil
			if cooldownsKnown {
				entry["cooldowns"] = coreauth.CooldownSnapshotForAuth(auth, observedAt)
			}
			files = append(files, entry)
		}
	}
	if !pagination.enabled {
		sort.Slice(
			files, func(i, j int) bool {
				nameI, _ := files[i]["name"].(string)
				nameJ, _ := files[j]["name"].(string)
				return strings.ToLower(nameI) < strings.ToLower(nameJ)
			},
		)
	}
	response := authFilesListResponse(files, pagination, total, end)
	response["observed_at"] = observedAt
	c.JSON(http.StatusOK, response)
}

func matchesAuthFileLookup(auth *coreauth.Auth, name, authIndex string) bool {
	if auth == nil {
		return false
	}
	name = strings.TrimSpace(name)
	authIndex = strings.TrimSpace(authIndex)
	if name != "" && strings.TrimSpace(auth.ID) != name && strings.TrimSpace(auth.FileName) != name {
		return false
	}
	return authIndex == "" || auth.MatchesIndex(authIndex)
}

func (h *Handler) lookupAuthFile(name, authIndex string) (*coreauth.Auth, bool) {
	name = strings.TrimSpace(name)
	authIndex = strings.TrimSpace(authIndex)
	if h == nil || h.authManager == nil || name == "" && authIndex == "" {
		return nil, false
	}
	var legacyMatch *coreauth.Auth
	ambiguous := false
	for _, auth := range h.authManager.List() {
		if !matchesAuthFileLookup(auth, name, authIndex) {
			continue
		}
		if authIndex == "" || strings.TrimSpace(auth.Index) == authIndex {
			return auth, true
		}
		if legacyMatch != nil {
			ambiguous = true
		}
		legacyMatch = auth
	}
	if ambiguous {
		return nil, false
	}
	return legacyMatch, legacyMatch != nil
}

// GetAuthFileModels returns the models supported by a specific auth file
func (h *Handler) GetAuthFileModels(c *gin.Context) {
	name := c.Query("name")
	if name == "" {
		c.JSON(400, gin.H{"error": "name is required"})
		return
	}

	authID := name
	if authIndex, provided := c.GetQuery("auth_index"); provided {
		if strings.TrimSpace(authIndex) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "auth_index must not be empty"})
			return
		}
		auth, found := h.lookupAuthFile(name, authIndex)
		if !found {
			c.JSON(http.StatusConflict, gin.H{"error": "credential identity has changed; refresh and select it again"})
			return
		}
		authID = auth.ID
	} else if h.authManager != nil {
		if _, explicitID := h.authManager.GetByID(name); !explicitID {
			var fileID string
			for _, auth := range h.authManager.List() {
				if auth.FileName != name {
					continue
				}
				if fileID != "" {
					c.JSON(
						http.StatusConflict,
						gin.H{"error": "multiple credentials use this name; auth_index is required"},
					)
					return
				}
				fileID = auth.ID
			}
			if fileID != "" {
				authID = fileID
			}
		}
	}

	// Get models from registry
	reg := registry.GetGlobalRegistry()
	models := reg.GetModelsForClient(authID)

	result := make([]gin.H, 0, len(models))
	for _, m := range models {
		entry := gin.H{
			"id": m.ID,
		}
		if m.DisplayName != "" {
			entry["display_name"] = m.DisplayName
		}
		if m.Type != "" {
			entry["type"] = m.Type
		}
		if m.OwnedBy != "" {
			entry["owned_by"] = m.OwnedBy
		}
		result = append(result, entry)
	}

	c.JSON(200, gin.H{"models": result})
}

// List auth files from disk when the auth manager is unavailable.
func (h *Handler) listAuthFilesFromDisk(c *gin.Context, authDir string, pagination authFilesPagination) {
	entries, err := os.ReadDir(authDir)
	if err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("failed to read auth dir: %v", err)})
		return
	}
	nameFilter := strings.TrimSpace(c.Query("name"))
	if strings.TrimSpace(c.Query("auth_index")) != "" {
		c.JSON(http.StatusOK, authFilesListResponse([]gin.H{}, pagination, 0, 0))
		return
	}
	matching := make([]diskAuthFileCandidate, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if nameFilter != "" && name != nameFilter {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(name), ".json") {
			continue
		}
		if info, errInfo := e.Info(); errInfo == nil {
			matching = append(matching, diskAuthFileCandidate{entry: e, info: info})
		}
	}
	total := len(matching)
	start, end := pagination.bounds(total)
	files := make([]gin.H, 0, end-start)
	for _, candidate := range matching[start:end] {
		name := candidate.entry.Name()
		fileData := gin.H{
			"name": name, "size": candidate.info.Size(), "modtime": candidate.info.ModTime(), "quota": nil,
			"model_quotas": nil,
		}

		full := filepath.Join(authDir, name)
		if data, errRead := os.ReadFile(full); errRead == nil {
			fileData["type"] = gjson.GetBytes(data, "type").String()
			fileData["email"] = gjson.GetBytes(data, "email").String()
			provider := normalizeAuthProvider(fileData["type"].(string))
			if provider == "claude" {
				for _, key := range []string{"organization_type", "rate_limit_tier"} {
					value := gjson.GetBytes(data, key)
					if value.Type == gjson.String && strings.TrimSpace(value.String()) != "" {
						fileData[key] = strings.TrimSpace(value.String())
					}
				}
			}
			if projectID := strings.TrimSpace(gjson.GetBytes(data, "project_id").String()); projectID != "" {
				fileData["project_id"] = projectID
			}
			if metadata, err := coreauth.DecodeCredentialMetadata(data); err == nil {
				coreauth.NormalizeCredentialMetadata(metadata)
				auth := &coreauth.Auth{Provider: provider, Metadata: metadata}
				sdkAuth.ApplyFileAuthKind(auth, metadata)
				addAuthFileTransport(fileData, auth)
			}
		}
		files = append(files, fileData)
	}
	c.JSON(http.StatusOK, authFilesListResponse(files, pagination, total, end))
}

type authFileRuntimeError struct {
	Code            string     `json:"code,omitempty"`
	Message         string     `json:"message"`
	HTTPStatus      int        `json:"http_status,omitempty"`
	Model           string     `json:"model,omitempty"`
	EffectScope     string     `json:"effect_scope,omitempty"`
	EffectKey       string     `json:"effect_key,omitempty"`
	NextRetryAfter  *time.Time `json:"next_retry_after,omitempty"`
	StateGeneration uint64     `json:"state_generation,omitempty"`
	ObservedAt      *time.Time `json:"observed_at,omitempty"`
}

type authFileRuntimeErrorCandidate struct {
	err             *coreauth.Error
	statusMessage   string
	model           string
	effectScope     string
	effectKey       string
	nextRetryAfter  time.Time
	nextRecoverAt   time.Time
	stateGeneration uint64
	observedAt      time.Time
}

func buildAuthFileRuntimeError(auth *coreauth.Auth) *authFileRuntimeError {
	if auth == nil {
		return nil
	}

	selected := authFileRuntimeErrorCandidate{
		err:             auth.LastError,
		statusMessage:   auth.StatusMessage,
		effectScope:     string(auth.StateEffectScope),
		effectKey:       auth.StateEffectKey,
		nextRetryAfter:  auth.NextRetryAfter,
		nextRecoverAt:   auth.Quota.NextRecoverAt,
		stateGeneration: auth.StateGeneration,
		observedAt:      auth.UpdatedAt,
	}
	hasSelected := auth.LastError != nil ||
		auth.Status == coreauth.StatusError && strings.TrimSpace(auth.StatusMessage) != ""

	models := make([]string, 0, len(auth.ModelStates))
	for model := range auth.ModelStates {
		models = append(models, model)
	}
	sort.Strings(models)
	for _, model := range models {
		state := auth.ModelStates[model]
		if state == nil || state.LastError == nil && state.Status != coreauth.StatusError {
			continue
		}
		selectedScope := selected.effectScope
		if selected.err != nil {
			if disposition := selected.err.ExplicitExecutionDisposition(); disposition.EffectScope != "" {
				selectedScope = string(disposition.EffectScope)
			}
		}
		selectedIsModelAggregate := selected.model == "" &&
			(selectedScope == "exact_model" || selectedScope == "quota_family")
		if hasSelected && !selectedIsModelAggregate && !state.UpdatedAt.After(selected.observedAt) {
			continue
		}
		selected = authFileRuntimeErrorCandidate{
			err:             state.LastError,
			statusMessage:   state.StatusMessage,
			model:           model,
			effectScope:     string(state.EffectScope),
			effectKey:       state.EffectKey,
			nextRetryAfter:  state.NextRetryAfter,
			nextRecoverAt:   state.Quota.NextRecoverAt,
			stateGeneration: state.Generation,
			observedAt:      state.UpdatedAt,
		}
		hasSelected = true
	}
	if !hasSelected {
		return nil
	}

	result := &authFileRuntimeError{
		Message:         selected.statusMessage,
		Model:           strings.TrimSpace(selected.model),
		EffectScope:     strings.TrimSpace(selected.effectScope),
		EffectKey:       strings.TrimSpace(selected.effectKey),
		StateGeneration: selected.stateGeneration,
	}
	if selected.err != nil {
		result.Code = strings.TrimSpace(selected.err.Code)
		if message := strings.TrimSpace(selected.err.Message); message != "" {
			result.Message = message
		}
		result.HTTPStatus = selected.err.HTTPStatus
		disposition := selected.err.ExplicitExecutionDisposition()
		if disposition.EffectScope != "" {
			result.EffectScope = string(disposition.EffectScope)
		}
		if effectKey := strings.TrimSpace(disposition.EffectKey); effectKey != "" {
			result.EffectKey = effectKey
		}
		if generation := selected.err.ExecutionStateGeneration(); generation != 0 {
			result.StateGeneration = generation
		}
	}
	result.Message = strings.TrimSpace(string(util.MaskSensitivePayload([]byte(result.Message))))
	if result.Message == "" {
		result.Message = result.Code
	}
	if result.Message == "" {
		result.Message = "request failed"
	}
	if result.Model == "" && result.EffectScope == "exact_model" {
		result.Model = result.EffectKey
	}
	if selected.nextRetryAfter.IsZero() {
		selected.nextRetryAfter = selected.nextRecoverAt
	}
	if !selected.nextRetryAfter.IsZero() {
		nextRetryAfter := selected.nextRetryAfter.UTC()
		result.NextRetryAfter = &nextRetryAfter
	}
	if !selected.observedAt.IsZero() {
		observedAt := selected.observedAt.UTC()
		result.ObservedAt = &observedAt
	}
	return result
}

func isPersistentAuthFailure(auth *coreauth.Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	if auth.Unavailable && auth.Status == coreauth.StatusError && auth.NextRefreshAfter.IsZero() &&
		auth.LastError != nil &&
		(auth.LastError.StatusCode() == http.StatusUnauthorized || strings.EqualFold(
			auth.LastError.Code, "unauthorized",
		)) {
		return true
	}
	if expiresAt, ok := auth.AccessTokenExpirationTime(); ok && !expiresAt.IsZero() && !expiresAt.After(now) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(auth.StatusMessage), "token expired")
}

func isModelStateBlocked(state *coreauth.ModelState, now time.Time) bool {
	if state == nil {
		return false
	}
	if state.Status == coreauth.StatusDisabled {
		return true
	}
	if !state.Unavailable && !state.Quota.Exceeded {
		return false
	}
	if state.NextRetryAfter.After(now) || state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now) {
		return true
	}
	return state.NextRetryAfter.IsZero() && (!state.Quota.Exceeded || state.Quota.NextRecoverAt.IsZero())
}

func reconcileAuthFileCooldownState(
	auth *coreauth.Auth,
	now time.Time,
) (bool, coreauth.Status, string, time.Time) {
	if auth == nil {
		return false, coreauth.StatusActive, "", time.Time{}
	}
	unavailable, status, statusMessage := auth.Unavailable, auth.Status, auth.StatusMessage
	nextRetry := auth.NextRetryAfter
	if auth.Disabled || status == coreauth.StatusDisabled {
		return unavailable, coreauth.StatusDisabled, statusMessage, nextRetry
	}
	if isPersistentAuthFailure(auth, now) {
		if !nextRetry.After(now) {
			nextRetry = time.Time{}
		}
		return true, coreauth.StatusError, statusMessage, nextRetry
	}

	activeCredentialCooldown := false
	if auth.Unavailable || auth.Quota.Exceeded {
		activeCredentialCooldown = auth.NextRetryAfter.After(now)
		if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" &&
			auth.Quota.NextRecoverAt.After(now) {
			activeCredentialCooldown = true
			if auth.Quota.NextRecoverAt.After(nextRetry) {
				nextRetry = auth.Quota.NextRecoverAt
			}
		}
	}

	hasModels, allModelsBlocked, activeModelCooldown, hadModelCooldown := false, true, false, false
	for _, state := range auth.ModelStates {
		if state == nil || state.Status == coreauth.StatusDisabled {
			continue
		}
		hasModels = true
		if !state.NextRetryAfter.IsZero() || state.Quota.Exceeded && !state.Quota.NextRecoverAt.IsZero() {
			hadModelCooldown = true
		}
		if state.NextRetryAfter.After(now) || state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now) {
			activeModelCooldown = true
		}
		if !isModelStateBlocked(state, now) {
			allModelsBlocked = false
		}
	}
	hadCooldown := !auth.NextRetryAfter.IsZero() || auth.Quota.Exceeded && !auth.Quota.NextRecoverAt.IsZero() ||
		hadModelCooldown
	if activeCredentialCooldown || hasModels && allModelsBlocked && auth.Unavailable {
		if !nextRetry.After(now) {
			nextRetry = time.Time{}
		}
		return true, coreauth.StatusError, statusMessage, nextRetry
	}
	if !auth.Unavailable {
		if status == coreauth.StatusError && hasModels && !allModelsBlocked {
			status, statusMessage = coreauth.StatusActive, ""
		}
		return false, status, statusMessage, time.Time{}
	}
	if hadCooldown && (!activeModelCooldown || hasModels && !allModelsBlocked) ||
		!activeModelCooldown && coreauth.IsOrphanedAuthUnavailable(auth, now) {
		return false, coreauth.StatusActive, "", time.Time{}
	}
	if !nextRetry.After(now) {
		nextRetry = time.Time{}
	}
	return unavailable, status, statusMessage, nextRetry
}

func quotaObservationPayloadForProvider(provider string, quota coreauth.QuotaState) gin.H {
	if !coreauth.ProviderSupportsQuotaObservation(provider) {
		return quotaObservationPayload(coreauth.QuotaState{})
	}
	return quotaObservationPayload(quota)
}

func quotaObservationPayload(quota coreauth.QuotaState) gin.H {
	observed := gin.H{}
	if !quota.ObservedAt.IsZero() {
		observed["observed_at"] = quota.ObservedAt
	}
	signals := make(map[string]string, len(quota.Signals))
	maps.Copy(signals, quota.Signals)
	observed["signals"] = signals
	return observed
}

func modelQuotaObservationPayload(provider string, states map[string]*coreauth.ModelState) gin.H {
	observations := gin.H{}
	if !coreauth.ProviderSupportsQuotaObservation(provider) {
		return observations
	}
	for model, state := range states {
		if state == nil || state.Quota.ObservedAt.IsZero() && len(state.Quota.Signals) == 0 {
			continue
		}
		observations[model] = quotaObservationPayloadForProvider(provider, state.Quota)
	}
	return observations
}

func (h *Handler) buildAuthFileEntry(auth *coreauth.Auth) gin.H {
	if auth == nil {
		return nil
	}
	auth.EnsureIndex()
	runtimeOnly := isRuntimeOnlyAuth(auth)
	if runtimeOnly && (auth.Disabled || auth.Status == coreauth.StatusDisabled) {
		return nil
	}
	path := strings.TrimSpace(authAttribute(auth, "path"))
	if path == "" && !runtimeOnly {
		return nil
	}
	name := strings.TrimSpace(auth.FileName)
	if name == "" {
		name = auth.ID
	}
	unavailable, status, statusMessage, nextRetryAfter := reconcileAuthFileCooldownState(auth, time.Now().UTC())
	entry := gin.H{
		"id":              auth.ID,
		"auth_index":      auth.Index,
		"auth_generation": auth.Generation,
		"name":            name,
		"type":            strings.TrimSpace(auth.Provider),
		"provider":        strings.TrimSpace(auth.Provider),
		"label":           auth.Label,
		"status":          status,
		"status_message":  strings.TrimSpace(string(util.MaskSensitivePayload([]byte(statusMessage)))),
		"disabled":        auth.Disabled || coreauth.HasAntigravityTOSViolation(auth),
		"unavailable":     unavailable,
		"runtime_only":    runtimeOnly,
		"source":          "memory",
		"size":            int64(0),
		"success":         auth.Success,
		"failed":          auth.Failed,
		"recent_requests": auth.RecentRequestsSnapshot(time.Now()),
	}
	if portal, ok := auth.Metadata["plugin_oauth_portal"].(string); ok {
		if canonical, err := normalizePluginOAuthProvider(portal); err == nil && canonical != "" {
			entry["oauth_provider"] = canonical
		}
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		for _, key := range []string{"organization_type", "rate_limit_tier"} {
			if value := strings.TrimSpace(claude.ReadMetadataString(&auth.Metadata, key)); value != "" {
				entry[key] = value
			}
		}
	}
	if !runtimeOnly && auth.AuthKind() == coreauth.AuthKindOAuth {
		entry["requires_sign_in"] = false
		switch {
		case strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") &&
			(auth.Disabled || auth.Status == coreauth.StatusDisabled) &&
			(auth.Metadata["disabled_reason"] == claude.AccountOnHoldCode ||
				auth.LastError != nil && auth.LastError.Code == claude.AccountOnHoldCode):
			entry["disabled"] = true
			entry["status_message"] = claude.AccountOnHoldCode
			entry["refresh_error"] = gin.H{
				"code": claude.AccountOnHoldCode, "message": claude.AccountOnHoldCode,
				"http_status": http.StatusBadRequest,
			}
		case !auth.Disabled && auth.Status != coreauth.StatusDisabled && h.authManager.ClaudeRefreshUnavailable(auth):
			entry["requires_sign_in"] = true
			entry["next_action"] = "sign_in"
			entry["renewal_state"] = "sign_in_required"
			if expiry, known := auth.AccessTokenExpirationTime(); known && !expiry.After(time.Now()) {
				entry["renewal_state"] = "expired_sign_in_required"
			}
		case auth.LastError != nil && (auth.LastError.Code == "refresh_token_expired" ||
			coreauth.HasDisabledInvalidGrantFailure(auth) ||
			coreauth.HasUnauthorizedAuthFailure(auth) && auth.LastError.Message == "invalid_grant"):
			entry["requires_sign_in"] = true
			entry["renewal_state"] = "sign_in_required"
			entry["next_action"] = "sign_in"
			if statusMessage == "" {
				entry["status_message"] = "Sign in again to renew this credential"
			}
		}
	}
	entry["quota"] = quotaObservationPayloadForProvider(auth.Provider, auth.Quota)
	entry["model_quotas"] = modelQuotaObservationPayload(auth.Provider, auth.ModelStates)
	if runtimeError := buildAuthFileRuntimeError(auth); runtimeError != nil {
		entry["runtime_error"] = runtimeError
	}
	if email := authEmail(auth); email != "" {
		entry["email"] = email
	}
	if accountType, account := authFileAccountInfo(auth); accountType != "" || account != "" {
		if accountType != "" {
			entry["account_type"] = accountType
		}
		if account != "" && accountType != "api_key" {
			entry["account"] = account
		}
	}
	if !auth.CreatedAt.IsZero() {
		entry["created_at"] = auth.CreatedAt
	}
	if !auth.UpdatedAt.IsZero() {
		entry["modtime"] = auth.UpdatedAt
		entry["updated_at"] = auth.UpdatedAt
	}
	if !auth.LastRefreshedAt.IsZero() {
		entry["last_refresh"] = auth.LastRefreshedAt
	}
	if !nextRetryAfter.IsZero() {
		entry["next_retry_after"] = nextRetryAfter
	}
	if path != "" {
		entry["path"] = path
		entry["source"] = "file"
		if info, err := os.Stat(path); err == nil {
			entry["size"] = info.Size()
			entry["modtime"] = info.ModTime()
		} else if os.IsNotExist(err) {
			// Hide credentials removed from disk but still lingering in memory.
			if !runtimeOnly && (auth.Disabled || auth.Status == coreauth.StatusDisabled || strings.EqualFold(
				strings.TrimSpace(auth.StatusMessage), "removed via management api",
			)) {
				return nil
			}
			entry["source"] = "memory"
		} else {
			log.WithError(err).Warnf("failed to stat auth file %s", path)
		}
	}
	if claims := extractCodexIDTokenClaims(auth); claims != nil {
		entry["id_token"] = claims
	}
	if !runtimeOnly && strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") &&
		auth.AuthKind() == coreauth.AuthKindOAuth && auth.AuthSourceKind() == coreauth.AuthSourceFile {
		cfg := h.configSnapshot()
		if h.siwcConfigured(cfg) {
			now := time.Now()
			state, expiresAt := siwcStateForAuth(auth, cfg.CodexSIWCClientID, now)
			if auth.Disabled || auth.Status == coreauth.StatusDisabled {
				state, expiresAt = "off", time.Time{}
			} else if revision := authAttribute(
				auth, coreauth.PersistedSHA256Attribute,
			); entry["source"] == "file" && revision != "" {
				enabled := codex.SIWCEnabled(auth.Metadata)
				canEnable := canEnableSIWC(auth.Metadata, cfg.CodexSIWCClientID, now)
				if enabled || canEnable {
					entry["siwc_preference"] = gin.H{"enabled": enabled, "can_enable": canEnable, "revision": revision}
				}
			}
			entry["siwc_status"] = state
			if !expiresAt.IsZero() {
				entry["siwc_expires_at"] = expiresAt.UTC().Format(time.RFC3339Nano)
			}
		}
	}
	if priority, ok := authPriorityValue(auth); ok {
		entry["priority"] = priority
	}
	if weight, ok := authWeightValue(auth); ok {
		entry["weight"] = weight
	}
	if note := authNoteValue(auth); note != "" {
		entry["note"] = note
	}
	addAuthFileTransport(entry, auth)
	if disableCooling, ok := authMetadataBool(auth, "disable_cooling", "disable-cooling"); ok {
		entry["disable_cooling"] = disableCooling
	}
	if retry, ok := auth.RequestRetryOverride(); ok {
		entry["request_retry"] = retry
	}
	if excludedModels := authFileExcludedModels(auth); len(excludedModels) > 0 {
		entry["excluded_models"] = excludedModels
	}
	if projectID := authProjectID(auth); projectID != "" {
		entry["project_id"] = projectID
	}
	if isMetaAuthFile(auth) {
		entry["manual_refresh_available"] = metaManualRefreshAvailable(auth)
	}
	return entry
}

func authPriorityValue(auth *coreauth.Auth) (int, bool) {
	if auth == nil {
		return 0, false
	}
	if raw, ok := auth.Metadata["priority"]; ok {
		switch v := raw.(type) {
		case int:
			return v, true
		case int64:
			return int(v), true
		case float64:
			return int(v), true
		case string:
			priority := strings.TrimSpace(v)
			if parsed, err := strconv.Atoi(priority); err == nil {
				return parsed, true
			}
		}
	}
	if auth.Attributes != nil {
		if parsed, err := strconv.Atoi(strings.TrimSpace(auth.Attributes["priority"])); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func authWeightValue(auth *coreauth.Auth) (int64, bool) {
	if auth == nil {
		return 0, false
	}
	if raw, ok := auth.Metadata[coreauth.AttributeWeight]; ok {
		weight, errParse := credentialweight.ParseValue(raw)
		if errParse == nil {
			return weight, true
		}
	}
	if auth.Attributes != nil {
		raw, ok := auth.Attributes[coreauth.AttributeWeight]
		if ok {
			weight, errParse := credentialweight.ParseString(raw)
			if errParse == nil {
				return weight, true
			}
		}
	}
	return 0, false
}

func authNoteValue(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if raw, ok := auth.Metadata["note"].(string); ok {
		return strings.TrimSpace(raw)
	}
	if auth.Attributes != nil {
		return strings.TrimSpace(auth.Attributes["note"])
	}
	return ""
}

func extractCodexIDTokenClaims(auth *coreauth.Auth) gin.H {
	if auth == nil || auth.Metadata == nil {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return nil
	}
	idTokenRaw, ok := auth.Metadata["id_token"].(string)
	if !ok {
		return nil
	}
	idToken := strings.TrimSpace(idTokenRaw)
	if idToken == "" {
		return nil
	}
	claims, err := codex.ParseJWTToken(idToken)
	if err != nil || claims == nil {
		return nil
	}

	result := gin.H{}
	if v := strings.TrimSpace(claims.AuthInfo.ChatgptAccountID); v != "" {
		result["chatgpt_account_id"] = v
	}
	if v := strings.TrimSpace(claims.AuthInfo.ChatgptPlanType); v != "" {
		result["plan_type"] = v
	}
	if v := claims.AuthInfo.ChatgptSubscriptionActiveStart; v != nil {
		result["chatgpt_subscription_active_start"] = v
	}
	if v := claims.AuthInfo.ChatgptSubscriptionActiveUntil; v != nil {
		result["chatgpt_subscription_active_until"] = v
	}

	if len(result) == 0 {
		return nil
	}
	return result
}

func addAuthFileTransport(entry gin.H, auth *coreauth.Auth) {
	for _, key := range []string{"websockets", "using_api", "http_to_websockets"} {
		if key == "http_to_websockets" && (!strings.EqualFold(auth.Provider, "codex") ||
			auth.AuthKind() != coreauth.AuthKindOAuth) {
			continue
		}
		if enabled, ok := sdkAuth.ParseCredentialBool(auth.Attributes[key]); ok {
			entry[key] = enabled
		} else if enabled, ok := sdkAuth.ParseCredentialBool(auth.Metadata[key]); ok {
			entry[key] = enabled
		}
	}
}

func authMetadataBool(auth *coreauth.Auth, keys ...string) (bool, bool) {
	if auth == nil || auth.Metadata == nil {
		return false, false
	}
	for _, key := range keys {
		if value, ok := auth.Metadata[key]; ok {
			if parsed, valid := sdkAuth.ParseCredentialBool(value); valid {
				return parsed, true
			}
		}
	}
	return false, false
}

func authFileExcludedModels(auth *coreauth.Auth) []string {
	if auth == nil || auth.Metadata == nil {
		return nil
	}
	raw, ok := auth.Metadata["excluded_models"]
	if !ok {
		raw = auth.Metadata["excluded-models"]
	}
	var values []string
	switch typed := raw.(type) {
	case []string:
		values = typed
	case []any:
		values = make([]string, 0, len(typed))
		for _, item := range typed {
			if value, okString := item.(string); okString {
				values = append(values, value)
			}
		}
	}
	return normalizeAuthFileExcludedModels(values)
}

func parseAuthFileExcludedModels(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	entries, ok := raw.([]any)
	if !ok {
		return nil, errors.New("excluded_models must be an array of strings")
	}
	models := make([]string, 0, len(entries))
	for _, item := range entries {
		value, ok := item.(string)
		if !ok {
			return nil, errors.New("each excluded_models item must be a string")
		}
		models = append(models, value)
	}
	return normalizeAuthFileExcludedModels(models), nil
}

func normalizeAuthFileExcludedModels(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		model := strings.ToLower(strings.TrimSpace(value))
		if model == "" {
			continue
		}
		if _, ok := seen[model]; ok {
			continue
		}
		seen[model] = struct{}{}
		normalized = append(normalized, model)
	}
	sort.Strings(normalized)
	return normalized
}

func syncAuthFileExcludedModelsAttribute(auth *coreauth.Auth, cfg *config.Config) {
	if auth == nil {
		return
	}
	combined := authFileExcludedModels(auth)
	if auth.AuthKind() != coreauth.AuthKindAPIKey && cfg != nil {
		provider := strings.ToLower(strings.TrimSpace(auth.Provider))
		combined = normalizeAuthFileExcludedModels(append(combined, cfg.OAuthExcludedModels[provider]...))
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	if len(combined) == 0 {
		delete(auth.Attributes, "excluded_models")
		delete(auth.Attributes, "excluded_models_hash")
		return
	}
	auth.Attributes["excluded_models"] = strings.Join(combined, ",")
	encoded, _ := json.Marshal(combined)
	hash := sha256.Sum256(encoded)
	auth.Attributes["excluded_models_hash"] = hex.EncodeToString(hash[:])
}

func authProjectID(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if value, ok := auth.Metadata["project_id"].(string); ok {
			return strings.TrimSpace(value)
		}
	}
	return strings.TrimSpace(authAttribute(auth, "project_id"))
}

func setAuthFileBool(auth *coreauth.Auth, key string, value bool) {
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata[key] = value
	auth.Attributes[key] = strconv.FormatBool(value)
}

func authFileAccountInfo(auth *coreauth.Auth) (string, string) {
	if auth == nil {
		return "", ""
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "devin") || isMetaAuthFile(auth) {
		if email := authEmail(auth); email != "" {
			return "oauth", email
		}
		return "", ""
	}
	return auth.AccountInfo()
}

func authEmail(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["email"].(string); ok {
			return strings.TrimSpace(v)
		}
	}
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["email"]); v != "" {
			return v
		}
		if v := strings.TrimSpace(auth.Attributes["account_email"]); v != "" {
			return v
		}
	}
	return ""
}

func authAttribute(auth *coreauth.Auth, key string) string {
	if auth == nil || len(auth.Attributes) == 0 {
		return ""
	}
	return auth.Attributes[key]
}

func isRuntimeOnlyAuth(auth *coreauth.Auth) bool {
	if auth == nil || len(auth.Attributes) == 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes["runtime_only"]), "true")
}

// validateAuthFileName checks that name is a safe, non-traversal .json filename
// and returns the resolved absolute path under authDir.
func validateAuthFileName(authDir, name string) (string, error) {
	authDir = strings.TrimSpace(authDir)
	if authDir == "" {
		return "", fmt.Errorf("auth directory not configured")
	}
	if name == "" || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid name")
	}
	if !strings.HasSuffix(strings.ToLower(name), ".json") {
		return "", fmt.Errorf("name must end with .json")
	}
	base := filepath.Base(name)
	full, err := filepath.Abs(filepath.Join(authDir, base))
	if err != nil {
		return "", fmt.Errorf("failed to resolve path")
	}
	authAbs, err := filepath.Abs(authDir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve auth dir")
	}
	if !strings.HasPrefix(full, authAbs+string(os.PathSeparator)) && full != authAbs {
		return "", fmt.Errorf("path escapes auth directory")
	}
	return full, nil
}

// DownloadAuthFile downloads a single auth file by name.
func (h *Handler) DownloadAuthFile(c *gin.Context) {
	authDir := h.authDirSnapshot()
	if authDir == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth directory not configured"})
		return
	}
	full, err := validateAuthFileName(authDir, c.Query("name"))
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	root, err := os.OpenRoot(authDir)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to open auth directory"})
		return
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(filepath.Base(full))
	if err != nil {
		if os.IsNotExist(err) {
			c.JSON(404, gin.H{"error": "file not found"})
		} else {
			c.JSON(500, gin.H{"error": fmt.Sprintf("failed to read file: %v", err)})
		}
		return
	}
	safeName := strings.ReplaceAll(filepath.Base(full), "\"", "_")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", safeName))
	c.Data(200, "application/json", util.MaskSensitivePayload(data))
}

type uploadedAuthParser interface {
	ParseAuth(context.Context, pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error)
}

type uploadedAuthPersister interface {
	PersistAuthFiles(context.Context, string, ...string) error
}

func applyPersistedAuthDigest(auth *coreauth.Auth, data []byte) error {
	if auth == nil {
		return fmt.Errorf("auth is nil")
	}
	digest, err := coreauth.DigestPersistedJSON(data)
	if err != nil {
		return fmt.Errorf("digest persisted auth: %w", err)
	}
	if err := coreauth.BindPersistedAuthDigest(auth, digest); err != nil {
		log.WithError(err).Warn("auth file: quota material proof unavailable")
	}
	return nil
}

func authsFromUploadedFile(
	ctx context.Context,
	parser uploadedAuthParser,
	authDir,
	path string,
	data []byte,
) ([]*coreauth.Auth, bool, bool, error) {
	metadata, err := coreauth.DecodeCredentialMetadata(data)
	if err != nil {
		return nil, false, false, fmt.Errorf("%w: invalid JSON object", errInvalidAuthUpload)
	}
	if value, set := metadata["type"]; set {
		if _, ok := value.(string); !ok {
			return nil, false, false, fmt.Errorf("%w: type must be a string", errInvalidAuthUpload)
		}
	}
	rawExclusions, present := metadata["excluded_models"]
	if !present {
		rawExclusions = metadata["excluded-models"]
	}
	if _, err = parseAuthFileExcludedModels(rawExclusions); err != nil {
		return nil, false, false, fmt.Errorf("%w: %w", errInvalidAuthUpload, err)
	}
	if parser != nil {
		coreauth.NormalizeCredentialMetadata(metadata)
		if _, errAliases := coreauth.OAuthModelAliasesFromMetadata(metadata); errAliases != nil {
			return nil, false, false, fmt.Errorf("%w: %w", errInvalidAuthUpload, errAliases)
		}
		if _, _, errProfile := coreauth.ClaudeFingerprintProfile(&coreauth.Auth{Metadata: metadata}); errProfile !=
			nil {
			return nil, false, false, fmt.Errorf("%w: %w", errInvalidAuthUpload, errProfile)
		}
		provider, _ := metadata["type"].(string)
		parseCtx := sdkAuth.WithPluginAuthParser(ctx, parser)
		auths, handled, errParse := sdkAuth.ParsePluginAuthFiles(
			parseCtx,
			strings.TrimSpace(provider),
			path,
			filepath.Base(path),
			data,
		)
		if errParse != nil {
			return nil, false, false, fmt.Errorf("parse plugin auth: %w", errParse)
		}
		if handled {
			for _, auth := range auths {
				if errDigest := applyPersistedAuthDigest(auth, data); errDigest != nil {
					return nil, false, true, errDigest
				}
			}
			return auths, false, true, nil
		}
	}
	auth, hasLastRefresh, errAuth := authFromFileMetadata(authDir, path, data, metadata)
	if errAuth != nil {
		return nil, hasLastRefresh, false, fmt.Errorf("%w: %w", errInvalidAuthUpload, errAuth)
	}
	return []*coreauth.Auth{auth}, hasLastRefresh, false, nil
}

func authFromUploadedFile(
	ctx context.Context,
	parser uploadedAuthParser,
	authDir,
	path string,
	data []byte,
) (*coreauth.Auth, bool, error) {
	auths, hasLastRefresh, _, errParse := authsFromUploadedFile(ctx, parser, authDir, path, data)
	if errParse != nil || len(auths) == 0 {
		return nil, hasLastRefresh, errParse
	}
	return auths[0], hasLastRefresh, nil
}

func persistUploadedAuthFile(
	ctx context.Context,
	store coreauth.Store,
	path string,
	data []byte,
) error {
	var unlockFile func()
	var err error
	if _, local := store.(*sdkAuth.FileTokenStore); local || store == nil {
		_, unlockFile, err = authfile.LockTokenFileMutation(ctx, path)
	} else {
		unlockFile, err = authfile.LockFileMutationContext(ctx, path)
	}
	if err != nil {
		return err
	}
	defer unlockFile()
	previous, errRead := authfile.ReadTokenFile(path)
	existed := errRead == nil
	if errRead != nil && !errors.Is(errRead, os.ErrNotExist) {
		return fmt.Errorf("read existing auth file: %w", errRead)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if errWrite := authfile.WriteTokenFileAtomic(path, data); errWrite != nil {
		return fmt.Errorf("failed to write auth file: %w", errWrite)
	}
	persister, ok := store.(uploadedAuthPersister)
	if !ok {
		RecordMutationEffect(ctx, "credential.persisted", "credential")
		return nil
	}
	if errPersist := persister.PersistAuthFiles(ctx, "Upload auth "+filepath.Base(path), path); errPersist != nil {
		var errRestore error
		if existed {
			errRestore = authfile.WriteTokenFileAtomic(path, previous)
		} else if errRemove := os.Remove(path); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			errRestore = errRemove
		}
		return errors.Join(fmt.Errorf("persist uploaded auth: %w", errPersist), errRestore)
	}
	RecordMutationEffect(ctx, "credential.persisted", "credential")
	return nil
}

func (h *Handler) disableSupersededFileAuths(
	ctx context.Context,
	path string,
	updated *coreauth.Auth,
) error {
	if h == nil || h.authManager == nil || updated == nil {
		return nil
	}
	syncCtx := coreauth.WithSkipPersist(context.WithoutCancel(ctx))
	for _, candidate := range h.authManager.List() {
		if candidate == nil || candidate.ID == updated.ID || !authMatchesPath(candidate, path) {
			continue
		}
		candidate.Disabled = true
		candidate.Status = coreauth.StatusDisabled
		candidate.StatusMessage = "superseded by file-backed auth sync"
		candidate.UpdatedAt = updated.UpdatedAt
		disabledAuth, errUpdate := h.authManager.Update(syncCtx, candidate)
		if errUpdate != nil {
			return fmt.Errorf("disable superseded auth %s: %w", candidate.ID, errUpdate)
		}
		if disabledAuth == nil {
			return fmt.Errorf("disable superseded auth %s: update was superseded", candidate.ID)
		}
		h.syncQuotaSchedulerForAuth(disabledAuth)
		if h.postAuthPersistHook != nil {
			if errHook := h.postAuthPersistHook(syncCtx, disabledAuth); errHook != nil {
				return fmt.Errorf("synchronize superseded auth %s: %w", candidate.ID, errHook)
			}
		}
	}
	return nil
}

func (h *Handler) publishUploadedPluginAuths(
	ctx context.Context,
	path string,
	data []byte,
	auths []*coreauth.Auth,
) error {
	if h == nil || h.authManager == nil {
		return fmt.Errorf("core auth manager unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	publicationCtx := coreauth.WithAllowAuthRecreate(
		coreauth.WithSkipPersist(context.WithoutCancel(ctx)),
	)
	updatedAuths := make([]*coreauth.Auth, 0, len(auths))
	if len(auths) == 0 {
		if errPersist := persistUploadedAuthFile(ctx, h.tokenStore, path, data); errPersist != nil {
			return errPersist
		}
	} else {
		first := auths[0]
		updated, errMutate := h.authManager.MutatePersistentAuth(
			coreauth.WithAllowAuthRecreate(ctx),
			first.ID,
			func(persistCtx context.Context) (*coreauth.Auth, error) {
				if errPersist := persistUploadedAuthFile(persistCtx, h.tokenStore, path, data); errPersist != nil {
					return nil, errPersist
				}
				return first, nil
			},
		)
		if errMutate != nil {
			return errMutate
		}
		if updated == nil {
			return fmt.Errorf("persisted plugin auth mutation was superseded")
		}
		RecordMutationEffect(ctx, "credential.published", "credential")
		updatedAuths = append(updatedAuths, updated)

		for _, auth := range auths[1:] {
			var (
				published  *coreauth.Auth
				errPublish error
			)
			if _, exists := h.authManager.GetByID(auth.ID); exists {
				published, errPublish = h.authManager.Update(publicationCtx, auth)
			} else {
				published, errPublish = h.authManager.Register(publicationCtx, auth)
			}
			if errPublish != nil {
				return fmt.Errorf("publish plugin auth %s: %w", auth.ID, errPublish)
			}
			if published == nil {
				return fmt.Errorf("publish plugin auth %s: update was superseded", auth.ID)
			}
			RecordMutationEffect(ctx, "credential.published", "credential")
			updatedAuths = append(updatedAuths, published)
		}
	}

	currentIDs := make(map[string]struct{}, len(updatedAuths))
	for _, auth := range updatedAuths {
		currentIDs[auth.ID] = struct{}{}
	}
	removeCtx := coreauth.WithRuntimeOnlyRemove(publicationCtx)
	for _, candidate := range findAuthsByPath(h.authManager.List(), path) {
		if _, current := currentIDs[candidate.ID]; current {
			continue
		}
		removed, errRemove := h.authManager.RemoveIfGeneration(
			removeCtx,
			candidate.ID,
			candidate.Generation,
		)
		if errRemove != nil {
			return fmt.Errorf("remove stale plugin auth %s: %w", candidate.ID, errRemove)
		}
		if !removed {
			return fmt.Errorf("remove stale plugin auth %s: update was superseded", candidate.ID)
		}
	}

	h.syncQuotaSchedulerRemoval(path)
	for _, auth := range updatedAuths {
		h.syncQuotaSchedulerForAuth(auth)
		if h.postAuthPersistHook != nil {
			if errHook := h.postAuthPersistHook(publicationCtx, auth); errHook != nil {
				return fmt.Errorf("failed to synchronize plugin auth %s: %w", auth.ID, errHook)
			}
		}
	}
	return nil
}

func (h *Handler) saveUploadedAuth(ctx context.Context, authDir, path string, data []byte) error {
	if h == nil || h.authManager == nil {
		return fmt.Errorf("core auth manager unavailable")
	}
	var parser uploadedAuthParser
	if candidate, ok := h.pluginHost.(uploadedAuthParser); ok {
		parser = candidate
	}
	auths, hasLastRefresh, pluginHandled, errValidate := authsFromUploadedFile(ctx, parser, authDir, path, data)
	if errValidate != nil {
		rejectMutation(ctx)
		return errValidate
	}
	if pluginHandled {
		return h.publishUploadedPluginAuths(ctx, path, data, auths)
	}
	if len(auths) != 1 || auths[0] == nil {
		return fmt.Errorf("uploaded auth file did not produce an auth")
	}
	auth := auths[0]
	mutationCtx := coreauth.WithAllowAuthRecreate(ctx)
	updated, errMutate := h.authManager.MutatePersistentAuth(
		mutationCtx,
		auth.ID,
		func(persistCtx context.Context) (*coreauth.Auth, error) {
			if current, ok := h.authManager.GetByID(auth.ID); ok && refreshOwnerMatches(current, auth) {
				if !hasLastRefresh {
					auth.LastRefreshedAt = current.LastRefreshedAt
				}
				auth.NextRefreshAfter = current.NextRefreshAfter
			}
			if errPersist := persistUploadedAuthFile(persistCtx, h.tokenStore, path, data); errPersist != nil {
				return nil, errPersist
			}
			return auth, nil
		},
	)
	if errMutate != nil {
		return errMutate
	}
	if updated == nil {
		return fmt.Errorf("persisted auth mutation was superseded")
	}

	RecordMutationEffect(ctx, "credential.published", "credential")
	if errSync := h.disableSupersededFileAuths(mutationCtx, path, updated); errSync != nil {
		return errSync
	}
	h.syncQuotaSchedulerForAuth(updated)
	if h.postAuthPersistHook != nil {
		if errHook := h.postAuthPersistHook(ctx, updated); errHook != nil {
			return fmt.Errorf("failed to synchronize auth runtime: %w", errHook)
		}
	}
	return nil
}

// UploadAuthFile uploads auth files via multipart or raw JSON with ?name= parameter.
func (h *Handler) UploadAuthFile(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	authDir := h.authDirSnapshot()
	if authDir == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth directory not configured"})
		return
	}
	ctx := c.Request.Context()
	form, err := c.MultipartForm()
	if managementBodyErrorStatus(c, err) == http.StatusRequestEntityTooLarge {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "failed to read body"})
		return
	}
	if err == nil && form != nil && len(form.File) > 0 {
		files := form.File["file"]
		fields := make([]string, 0, len(form.File))
		for field := range form.File {
			if field != "file" {
				fields = append(fields, field)
			}
		}
		sort.Strings(fields)
		for _, field := range fields {
			files = append(files, form.File[field]...)
		}
		uploadedFiles := make([]string, 0, len(files))
		failed := make([]gin.H, 0)
		invalid := 0
		for _, file := range files {
			dst, errV := validateAuthFileName(authDir, filepath.Base(file.Filename))
			if errV != nil {
				failed = append(failed, gin.H{"name": file.Filename, "error": errV.Error()})
				continue
			}
			source, errOpen := file.Open()
			if errOpen != nil {
				failed = append(
					failed,
					gin.H{"name": file.Filename, "error": fmt.Sprintf("failed to open upload: %v", errOpen)},
				)
				continue
			}
			data, errRead := io.ReadAll(io.LimitReader(source, authUploadByteLimit+1))
			errClose := source.Close()
			if len(data) > authUploadByteLimit {
				failed = append(failed, gin.H{"name": file.Filename, "error": "auth file exceeds 10 MiB"})
				continue
			}
			if errRead != nil || errClose != nil {
				failed = append(failed, gin.H{"name": file.Filename, "error": "failed to read upload"})
				continue
			}
			if errSave := h.saveUploadedAuth(ctx, authDir, dst, data); errSave != nil {
				if errors.Is(errSave, errInvalidAuthUpload) {
					invalid++
				}
				failed = append(failed, gin.H{"name": file.Filename, "error": errSave.Error()})
				continue
			}
			uploadedFiles = append(uploadedFiles, filepath.Base(dst))
		}
		status := "ok"
		statusCode := http.StatusOK
		if len(failed) > 0 {
			status = "partial"
			statusCode = http.StatusMultiStatus
			if invalid == len(files) {
				statusCode = http.StatusBadRequest
			}
			failMutation(ctx)
		} else {
			CompleteMutation(ctx)
		}
		c.JSON(
			statusCode,
			gin.H{"status": status, "uploaded": len(uploadedFiles), "files": uploadedFiles, "failed": failed},
		)
		return
	}
	dst, errV := validateAuthFileName(authDir, c.Query("name"))
	if errV != nil {
		c.JSON(400, gin.H{"error": errV.Error()})
		return
	}
	data, err := io.ReadAll(io.LimitReader(c.Request.Body, authUploadByteLimit+1))
	if err != nil {
		c.JSON(managementBodyErrorStatus(c, err), gin.H{"error": "failed to read body"})
		return
	}
	if len(data) > authUploadByteLimit {
		rejectMutation(ctx)
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "auth file exceeds 10 MiB"})
		return
	}
	if err = h.saveUploadedAuth(ctx, authDir, dst, data); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errInvalidAuthUpload) {
			status = http.StatusBadRequest
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	CompleteMutation(ctx)
	c.JSON(
		200,
		gin.H{"status": "ok", "uploaded": 1, "files": []string{filepath.Base(dst)}, "failed": []string{}},
	)
}

// DeleteAuthFile deletes auth files: single by name, batch by body, or all.
func (h *Handler) DeleteAuthFile(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	authDir := h.authDirSnapshot()
	if authDir == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth directory not configured"})
		return
	}
	ctx := c.Request.Context()
	if all := c.Query("all"); all == "true" || all == "1" || all == "*" {
		if c.GetHeader("X-Confirm-Action") != "delete-all-auth-files" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "delete-all confirmation required"})
			return
		}
		entries, err := os.ReadDir(authDir)
		if err != nil {
			c.JSON(500, gin.H{"error": fmt.Sprintf("failed to read auth dir: %v", err)})
			return
		}
		deleted := 0
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasSuffix(strings.ToLower(name), ".json") {
				continue
			}
			full := filepath.Join(authDir, name)
			if !filepath.IsAbs(full) {
				if abs, errAbs := filepath.Abs(full); errAbs == nil {
					full = abs
				}
			}
			if errDelete := h.deleteAuthFile(ctx, authDir, full); errDelete != nil {
				status := http.StatusInternalServerError
				if errors.Is(errDelete, errAuthFileChangedDuringDeletion) {
					status = http.StatusConflict
				} else if errors.Is(errDelete, os.ErrPermission) {
					status = http.StatusForbidden
				}
				c.JSON(status, gin.H{"error": errDelete.Error()})
				return
			}
			deleted++
			h.syncQuotaSchedulerRemoval(full)
		}
		CompleteMutation(ctx)
		c.JSON(200, gin.H{"status": "ok", "deleted": deleted})
		return
	}
	names := c.QueryArray("name")
	batch := false
	data, errRead := io.ReadAll(c.Request.Body)
	if errRead != nil {
		status := managementBodyErrorStatus(c, errRead)
		if status == http.StatusRequestEntityTooLarge || len(names) == 0 {
			c.JSON(status, gin.H{"error": "failed to read body"})
			return
		}
	}
	if data = bytes.TrimSpace(data); errRead == nil && len(data) > 0 {
		var errParse error
		if data[0] == '[' {
			var arrayNames []string
			errParse = json.Unmarshal(data, &arrayNames)
			if errParse == nil && len(names) == 0 {
				names = arrayNames
			}
		} else {
			var body struct {
				Name  string   `json:"name"`
				Names []string `json:"names"`
			}
			errParse = json.Unmarshal(data, &body)
			if errParse == nil {
				if len(body.Names) > 0 {
					names = append([]string{body.Name}, body.Names...)
					batch = true
				} else if len(names) == 0 {
					names = []string{body.Name}
				}
			}
		}
		if errParse != nil && len(names) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
	}
	seen := make(map[string]struct{}, len(names))
	uniqueNames := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		uniqueNames = append(uniqueNames, name)
	}
	names = uniqueNames
	if len(names) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid name"})
		return
	}
	if batch || len(names) > 1 {
		deletedFiles := make([]string, 0, len(names))
		failed := make([]gin.H, 0)
		for _, name := range names {
			if _, childIdentity := h.lookupPluginVirtualChildIdentity(name, ""); childIdentity {
				failed = append(failed, gin.H{"name": name, "error": errPluginVirtualAuth.Error()})
				continue
			}
			full, errV := validateAuthFileName(authDir, name)
			if errV != nil {
				failed = append(failed, gin.H{"name": name, "error": errV.Error()})
				continue
			}
			if _, errStat := os.Stat(full); errStat != nil {
				if os.IsNotExist(errStat) {
					failed = append(failed, gin.H{"name": name, "error": "file not found"})
				} else {
					failed = append(
						failed, gin.H{"name": name, "error": fmt.Sprintf("failed to stat file: %v", errStat)},
					)
				}
				continue
			}
			if errDelete := h.deleteAuthFile(ctx, authDir, full); errDelete != nil {
				failed = append(failed, gin.H{"name": name, "error": errDelete.Error()})
				continue
			}
			h.syncQuotaSchedulerRemoval(full)
			deletedFiles = append(deletedFiles, filepath.Base(full))
		}
		status := "ok"
		statusCode := http.StatusOK
		if len(failed) > 0 {
			status = "partial"
			statusCode = http.StatusMultiStatus
		}
		if len(failed) > 0 {
			failMutation(ctx)
		} else {
			CompleteMutation(ctx)
		}
		c.JSON(
			statusCode,
			gin.H{"status": status, "deleted": len(deletedFiles), "files": deletedFiles, "failed": failed},
		)
		return
	}

	name := names[0]
	authIndex := strings.TrimSpace(c.Query("auth_index"))
	if _, childIdentity := h.lookupPluginVirtualChildIdentity(name, authIndex); childIdentity {
		c.JSON(http.StatusConflict, gin.H{"error": errPluginVirtualAuth.Error()})
		return
	}
	full, errV := validateAuthFileName(authDir, name)
	if errV != nil {
		c.JSON(400, gin.H{"error": errV.Error()})
		return
	}
	if _, errStat := os.Stat(full); errStat != nil {
		if os.IsNotExist(errStat) {
			c.JSON(404, gin.H{"error": "file not found"})
		} else {
			c.JSON(500, gin.H{"error": fmt.Sprintf("failed to stat file: %v", errStat)})
		}
		return
	}
	if errDelete := h.deleteAuthFile(ctx, authDir, full); errDelete != nil {
		status := http.StatusInternalServerError
		if errors.Is(errDelete, errAuthFileChangedDuringDeletion) {
			status = http.StatusConflict
		} else if errors.Is(errDelete, os.ErrPermission) {
			status = http.StatusForbidden
		}
		c.JSON(status, gin.H{"error": errDelete.Error()})
		return
	}
	h.syncQuotaSchedulerRemoval(full)
	CompleteMutation(ctx)
	c.JSON(200, gin.H{"status": "ok", "deleted": 1, "files": []string{filepath.Base(full)}})
}

func authIDForPath(path, authDir string) string {
	return authfile.FileAuthID(path, authDir)
}

func normalizeAuthProvider(provider string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "gemini" {
		return string(quota.TypeGeminiCli)
	}
	if provider == "anthropic" {
		return string(quota.TypeClaude)
	}
	if provider == "cognition" {
		return string(quota.TypeDevin)
	}
	return provider
}

func quotaCredentialTypeForProvider(provider string) (quota.CredentialType, bool) {
	switch normalizeAuthProvider(provider) {
	case string(quota.TypeClaude):
		return quota.TypeClaude, true
	case string(quota.TypeCodex):
		return quota.TypeCodex, true
	case string(quota.TypeCopilot):
		return quota.TypeCopilot, true
	case string(quota.TypeGeminiCli):
		return quota.TypeGeminiCli, true
	case string(quota.TypeGoogleUltra):
		return quota.TypeGoogleUltra, true
	case string(quota.TypeAntigravity):
		return quota.TypeAntigravity, true
	case string(quota.TypeKimi):
		return quota.TypeKimi, true
	case string(quota.TypeXAI), "x-ai", "grok":
		return quota.TypeXAI, true
	case string(quota.TypeDevin), "cognition":
		return quota.TypeDevin, true
	default:
		return "", false
	}
}

func authFilePathsEqual(left, right string) bool {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if left == "" || right == "" {
		return false
	}
	if absolute, errAbsolute := filepath.Abs(left); errAbsolute == nil {
		left = absolute
	}
	if absolute, errAbsolute := filepath.Abs(right); errAbsolute == nil {
		right = absolute
	}
	left = filepath.Clean(left)
	right = filepath.Clean(right)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func authMatchesPath(auth *coreauth.Auth, path string) bool {
	if auth == nil {
		return false
	}
	if authFilePathsEqual(authAttribute(auth, "path"), path) {
		return true
	}
	return authFilePathsEqual(authAttribute(auth, "source"), path)
}

func pluginVirtualSourcePath(auth *coreauth.Auth) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	if source := strings.TrimSpace(auth.Attributes[coreauth.AttributeVirtualSource]); source != "" {
		return source
	}
	if source := strings.TrimSpace(auth.Attributes[coreauth.AttributeSource]); source != "" {
		return source
	}
	return strings.TrimSpace(auth.Attributes[coreauth.AttributePath])
}

func pluginVirtualChildIdentity(auth *coreauth.Auth, name, authIndex string) bool {
	if !coreauth.IsPluginVirtualAuth(auth) {
		return false
	}
	name = strings.TrimSpace(name)
	authIndex = strings.TrimSpace(authIndex)
	if authIndex != "" {
		return true
	}
	return name != "" && name != strings.TrimSpace(auth.FileName)
}

func (h *Handler) lookupPluginVirtualChildIdentity(name, authIndex string) (*coreauth.Auth, bool) {
	if h == nil || h.authManager == nil {
		return nil, false
	}
	name = strings.TrimSpace(name)
	authIndex = strings.TrimSpace(authIndex)
	for _, auth := range h.authManager.List() {
		if !coreauth.IsPluginVirtualAuth(auth) {
			continue
		}
		index := strings.TrimSpace(auth.EnsureIndex())
		if authIndex != "" && authIndex == index || name != "" &&
			name != strings.TrimSpace(auth.FileName) &&
			(name == strings.TrimSpace(auth.ID) || name == index) {
			return auth, true
		}
	}
	return nil, false
}

func (h *Handler) updatePluginVirtualAuthStatus(
	ctx context.Context,
	target *coreauth.Auth,
	disabled bool,
) error {
	if h == nil || h.authManager == nil || target == nil {
		return fmt.Errorf("core auth manager unavailable")
	}
	h.pluginVirtualStatusMu.Lock()
	defer h.pluginVirtualStatusMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	sourcePath := pluginVirtualSourcePath(target)
	if sourcePath == "" {
		return fmt.Errorf("plugin virtual auth source path is empty")
	}
	data, errRead := os.ReadFile(sourcePath)
	if errRead != nil {
		return fmt.Errorf("read plugin auth source: %w", errRead)
	}
	metadata, errUnmarshal := coreauth.DecodeCredentialMetadata(data)
	if errUnmarshal != nil {
		return fmt.Errorf("parse plugin auth source: %w", errUnmarshal)
	}
	coreauth.NormalizeCredentialMetadata(metadata)
	metadata["disabled"] = disabled
	updatedRaw, errMarshal := json.Marshal(metadata)
	if errMarshal != nil {
		return fmt.Errorf("encode plugin auth source: %w", errMarshal)
	}

	h.mu.RLock()
	pluginHost := h.pluginHost
	h.mu.RUnlock()
	parser, ok := pluginHost.(sdkAuth.PluginAuthParser)
	if !ok || parser == nil {
		return fmt.Errorf("plugin auth parser unavailable")
	}
	provider, _ := metadata["type"].(string)
	parseCtx := sdkAuth.WithPluginAuthParser(ctx, parser)
	parsed, handled, errParse := sdkAuth.ParsePluginAuthFiles(
		parseCtx,
		provider,
		sourcePath,
		filepath.Base(sourcePath),
		updatedRaw,
	)
	if errParse != nil {
		return fmt.Errorf("parse updated plugin auth source: %w", errParse)
	}
	if !handled || len(parsed) == 0 {
		return fmt.Errorf("plugin auth parser no longer owns source %s", filepath.Base(sourcePath))
	}

	currentByID := make(map[string]*coreauth.Auth)
	for _, auth := range findAuthsByPath(h.authManager.List(), sourcePath) {
		if coreauth.IsPluginVirtualAuth(auth) {
			currentByID[auth.ID] = auth
		}
	}
	if len(currentByID) != len(parsed) {
		return fmt.Errorf("plugin auth identities changed while updating source status")
	}
	snapshot := pluginLoginTargetSnapshot{path: sourcePath, existed: true, persisted: data}
	for _, auth := range parsed {
		current := currentByID[auth.ID]
		if current == nil || !coreauth.IsPluginVirtualAuth(auth) ||
			current.EnsureIndex() != auth.EnsureIndex() {
			return fmt.Errorf("plugin auth identities changed while updating source status")
		}
		snapshot.runtime = append(snapshot.runtime, current.Clone())
		snapshot.runtimeAfter = append(snapshot.runtimeAfter, current)
	}

	store := h.tokenStoreSnapshot()
	if store == nil {
		return fmt.Errorf("token store unavailable")
	}
	authDir := h.authDirSnapshot()
	sourceRecord := &coreauth.Auth{
		ID:       authIDForPath(sourcePath, authDir),
		Provider: strings.TrimSpace(provider),
		FileName: filepath.Base(sourcePath),
		Disabled: disabled,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributePath:          sourcePath,
			coreauth.AttributeSource:        sourcePath,
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: metadata,
	}
	if disabled {
		sourceRecord.Status = coreauth.StatusDisabled
	}
	version, errVersion := coreauth.PersistedVersionForAuth(sourcePath, sourceRecord)
	if errVersion != nil {
		return fmt.Errorf("version plugin auth source: %w", errVersion)
	}
	snapshot.version = &version
	restoreOnFailure := func(failure error) error {
		return errors.Join(
			failure,
			h.rollbackPluginLoginTargets(ctx, authDir, []pluginLoginTargetSnapshot{snapshot}),
		)
	}
	originalDigest, errDigest := coreauth.DigestPersistedJSON(data)
	if errDigest != nil {
		return fmt.Errorf("version original plugin auth source: %w", errDigest)
	}
	savedPath, errSave := func() (string, error) {
		unlockFile := authfile.LockFileMutation(sourcePath)
		defer unlockFile()
		current, errRead := coreauth.ReadPersistedVersion(sourcePath)
		if errRead != nil {
			return "", errRead
		}
		if current.SHA256 != originalDigest {
			return "", coreauth.ErrAuthGenerationConflict
		}
		return store.Save(ctx, sourceRecord)
	}()
	if errSave != nil {
		failure := fmt.Errorf("persist plugin auth source status: %w", errSave)
		if strings.TrimSpace(savedPath) != "" || errors.Is(errSave, coreauth.ErrAuthDurableStateUncertain) {
			return restoreOnFailure(failure)
		}
		return failure
	}

	now := time.Now().UTC()
	digestText := hex.EncodeToString(version.SHA256[:])
	publicationCtx := coreauth.WithSkipPersist(context.WithoutCancel(ctx))
	for index, parsedAuth := range parsed {
		current := currentByID[parsedAuth.ID]
		next := current.Clone()
		next.Disabled = parsedAuth.Disabled
		next.Status = parsedAuth.Status
		next.StatusMessage = parsedAuth.StatusMessage
		if next.Metadata == nil {
			next.Metadata = make(map[string]any)
		}
		if parsedAuth.Metadata != nil {
			if value, exists := parsedAuth.Metadata["disabled"]; exists {
				next.Metadata["disabled"] = value
			} else {
				delete(next.Metadata, "disabled")
			}
		} else {
			delete(next.Metadata, "disabled")
		}
		if next.Attributes == nil {
			next.Attributes = make(map[string]string)
		}
		next.Attributes[coreauth.PersistedSHA256Attribute] = digestText
		next.Attributes[coreauth.PersistedReadAtAttribute] = now.Format(time.RFC3339Nano)
		next.UpdatedAt = now
		updated, errUpdate := h.authManager.MutatePersistentAuth(
			coreauth.WithExpectedAuthGeneration(publicationCtx, current.Generation),
			next.ID,
			func(context.Context) (*coreauth.Auth, error) {
				persisted, errRead := coreauth.ReadPersistedVersion(sourcePath)
				if errRead != nil {
					return nil, errRead
				}
				if persisted.SHA256 != version.SHA256 {
					return nil, coreauth.ErrAuthGenerationConflict
				}
				return next, nil
			},
		)
		if errUpdate != nil {
			return restoreOnFailure(fmt.Errorf("publish plugin auth source status: %w", errUpdate))
		}
		if updated == nil {
			return restoreOnFailure(fmt.Errorf("plugin auth source status update was superseded"))
		}
		snapshot.runtimeAfter[index] = updated
		if updated.ID == sourceRecord.ID {
			snapshot.written = updated
		}
		h.syncQuotaSchedulerForAuth(updated)
		if h.postAuthPersistHook != nil {
			if errHook := h.postAuthPersistHook(publicationCtx, updated); errHook != nil {
				return restoreOnFailure(fmt.Errorf("failed to synchronize auth runtime: %w", errHook))
			}
		}
	}
	return nil
}

func findAuthsByPath(auths []*coreauth.Auth, path string) []*coreauth.Auth {
	matched := make([]*coreauth.Auth, 0, 2)
	for _, auth := range auths {
		if authMatchesPath(auth, path) {
			matched = append(matched, auth)
		}
	}
	return matched
}

func mergeAuthRuntimeState(target *coreauth.Auth, existing *coreauth.Auth, hasLastRefresh bool) {
	if target == nil || existing == nil {
		return
	}
	target.CreatedAt = existing.CreatedAt
	if !hasLastRefresh {
		target.LastRefreshedAt = existing.LastRefreshedAt
	}
	target.NextRefreshAfter = existing.NextRefreshAfter
	target.NextRetryAfter = existing.NextRetryAfter
	target.Runtime = existing.Runtime
	target.Quota = existing.Quota
	target.LastError = existing.LastError
	target.Unavailable = existing.Unavailable
	target.ModelStates = existing.ModelStates
	target.StateGeneration = existing.StateGeneration
	target.StateEffectScope = existing.StateEffectScope
	target.StateEffectKey = existing.StateEffectKey
	target.ResetAuthority = existing.ResetAuthority
	if target.StatusMessage == "" {
		target.StatusMessage = existing.StatusMessage
	}
	if target.Status == coreauth.StatusActive && existing.Status != "" &&
		existing.Status != coreauth.StatusActive {
		target.Status = existing.Status
	}
}

func (h *Handler) syncQuotaSchedulerForAuth(auth *coreauth.Auth) {
	if h == nil || h.quotaScheduler == nil || auth == nil {
		return
	}
	fileName := strings.TrimSpace(auth.FileName)
	if fileName == "" {
		return
	}
	credType, ok := quotaCredentialTypeForProvider(auth.Provider)
	if !ok {
		return
	}
	auth.EnsureIndex()
	credentialRevision, equivalent, err := coreauth.QuotaCredentialRevisions(auth)
	if err != nil {
		h.quotaScheduler.UnregisterBinding(fileName, credType, auth.Index)
		log.WithError(err).Warnf("quota: cannot fingerprint credential %s", fileName)
		return
	}
	h.quotaScheduler.RegisterBinding(fileName, credType, auth.Index, credentialRevision, equivalent...)
	h.quotaScheduler.SetBindingDisabled(
		fileName, credType, auth.Index, auth.Disabled || coreauth.HasAntigravityTOSViolation(auth),
	)
}

func (h *Handler) syncQuotaSchedulerRemoval(path string) {
	if h == nil || h.quotaScheduler == nil {
		return
	}
	fileName := strings.TrimSpace(filepath.Base(path))
	if fileName == "" {
		return
	}
	h.quotaScheduler.Unregister(fileName)
}

func authFromFile(authDir, path string, data []byte) (*coreauth.Auth, bool, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, false, fmt.Errorf("auth path is empty")
	}
	if data == nil {
		var errRead error
		data, errRead = os.ReadFile(path)
		if errRead != nil {
			return nil, false, fmt.Errorf("failed to read auth file: %w", errRead)
		}
	}
	metadata, errUnmarshal := coreauth.DecodeCredentialMetadata(data)
	if errUnmarshal != nil {
		return nil, false, fmt.Errorf("invalid auth file: %w", errUnmarshal)
	}
	return authFromFileMetadata(authDir, path, data, metadata)
}

func authFromFileMetadata(authDir, path string, data []byte, metadata map[string]any) (*coreauth.Auth, bool, error) {
	coreauth.NormalizeCredentialMetadata(metadata)
	if errWeight := coreauth.ValidateAuthWeight(&coreauth.Auth{Metadata: metadata}); errWeight != nil {
		return nil, false, errWeight
	}
	provider, _ := metadata["type"].(string)
	provider = normalizeAuthProvider(provider)
	if provider == "" {
		provider = "unknown"
	}
	label := provider
	if email, ok := metadata["email"].(string); ok && email != "" {
		label = email
	}
	lastRefresh, hasLastRefresh := extractLastRefreshTimestamp(metadata)
	authID := authIDForPath(path, authDir)
	if authID == "" {
		authID = path
	}
	attr := map[string]string{
		"path":   path,
		"source": path,
	}
	disabled, _ := metadata["disabled"].(bool)
	status := coreauth.StatusActive
	if disabled {
		status = coreauth.StatusDisabled
	}
	if rawStatus, ok := metadata["status"].(string); ok {
		switch candidate := coreauth.Status(strings.TrimSpace(rawStatus)); candidate {
		case coreauth.StatusUnknown,
			coreauth.StatusActive,
			coreauth.StatusPending,
			coreauth.StatusRefreshing,
			coreauth.StatusError,
			coreauth.StatusDisabled:
			status = candidate
		}
	}
	statusMessage, _ := metadata["status_message"].(string)
	auth := &coreauth.Auth{
		ID:            authID,
		Provider:      provider,
		FileName:      filepath.Base(path),
		Label:         label,
		Status:        status,
		StatusMessage: strings.TrimSpace(statusMessage),
		Disabled:      disabled,
		Attributes:    attr,
		Metadata:      metadata,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}
	if err := sdkAuth.ApplyFileRouting(auth); err != nil {
		return nil, false, err
	}
	if err := proxyutil.ValidateProxyURL(auth.ProxyURL); err != nil {
		return nil, false, fmt.Errorf("proxy URL rejected: %w", err)
	}
	if hasLastRefresh {
		auth.LastRefreshedAt = lastRefresh
	}
	if errDigest := applyPersistedAuthDigest(auth, data); errDigest != nil {
		return nil, false, errDigest
	}
	return auth, hasLastRefresh, nil
}

func (h *Handler) registerAuthFromFile(ctx context.Context, authDir, path string, data []byte) error {
	if h.authManager == nil {
		return nil
	}
	auth, hasLastRefresh, errLoad := authFromFile(authDir, path, data)
	if errLoad != nil {
		return errLoad
	}
	ctx = coreauth.WithAllowAuthRecreate(ctx)
	allAuths := h.authManager.List()
	existingByID, hasExistingByID := h.authManager.GetByID(auth.ID)
	var existingByPath *coreauth.Auth
	for _, candidate := range findAuthsByPath(allAuths, path) {
		if candidate != nil && !strings.EqualFold(candidate.ID, auth.ID) {
			existingByPath = candidate
			break
		}
	}
	if hasExistingByID {
		mergeAuthRuntimeState(auth, existingByID, hasLastRefresh)
	}
	if existingByPath != nil {
		mergeAuthRuntimeState(auth, existingByPath, hasLastRefresh)
	}
	if hasExistingByID {
		if _, errUpdate := h.authManager.Update(ctx, auth); errUpdate != nil {
			return errUpdate
		}
	} else {
		if _, errRegister := h.authManager.Register(ctx, auth); errRegister != nil {
			return errRegister
		}
	}
	for _, candidate := range allAuths {
		if candidate == nil || candidate.ID == auth.ID || !authMatchesPath(candidate, path) {
			continue
		}
		candidate.Disabled = true
		candidate.Status = coreauth.StatusDisabled
		candidate.StatusMessage = "superseded by file-backed auth sync"
		candidate.UpdatedAt = auth.UpdatedAt
		if _, errUpdate := h.authManager.Update(ctx, candidate); errUpdate != nil {
			return errUpdate
		}
	}
	h.syncQuotaSchedulerForAuth(auth)
	return nil
}

// PatchAuthFileStatus toggles the disabled state of an auth file
func (h *Handler) PatchAuthFileStatus(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}

	var req struct {
		Name          string          `json:"name"`
		AuthIndex     string          `json:"auth_index"`
		Disabled      *bool           `json:"disabled"`
		ExpectedProbe json.RawMessage `json:"expected_probe"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(managementBodyErrorStatus(c, err), gin.H{"error": "invalid request body"})
		return
	}

	name := strings.TrimSpace(req.Name)
	authIndex := strings.TrimSpace(req.AuthIndex)
	if name == "" && authIndex == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name or auth_index is required"})
		return
	}
	if req.Disabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "disabled is required"})
		return
	}

	var expectedProbe *accountInspectionExpectedProbe
	if len(req.ExpectedProbe) > 0 {
		expectedProbe = &accountInspectionExpectedProbe{}
		if err := json.Unmarshal(req.ExpectedProbe, expectedProbe); err != nil || !expectedProbe.complete() {
			rejectMutation(c.Request.Context())
			c.JSON(
				http.StatusBadRequest,
				gin.H{
					"error": "expected_probe requires auth_generation, credential_digest, " +
						"probe_revision and " +
						"checked_at",
				},
			)
			return
		}
	}

	h.authStatusMu.Lock()
	locked := true
	defer func() {
		if locked {
			h.authStatusMu.Unlock()
		}
	}()

	ctx := c.Request.Context()

	targetAuth, _ := h.lookupAuthFile(name, authIndex)
	if targetAuth == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth file not found"})
		return
	}
	if expectedProbe != nil &&
		(coreauth.IsPluginVirtualAuth(targetAuth) || targetAuth.AuthSourceKind() == coreauth.AuthSourceConfig) {
		rejectMutation(ctx)
		c.JSON(http.StatusConflict, gin.H{"error": "inspection_account_status_not_supported"})
		return
	}
	if coreauth.IsPluginVirtualAuth(targetAuth) {
		if pluginVirtualChildIdentity(targetAuth, name, authIndex) {
			c.JSON(http.StatusConflict, gin.H{"error": errPluginVirtualAuth.Error()})
			return
		}
		locked = false
		h.authStatusMu.Unlock()
		if errUpdate := h.updatePluginVirtualAuthStatus(ctx, targetAuth, *req.Disabled); errUpdate != nil {
			c.JSON(
				http.StatusInternalServerError,
				gin.H{"error": fmt.Sprintf("failed to update plugin auth source: %v", errUpdate)},
			)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok", "disabled": *req.Disabled})
		return
	}
	if targetAuth.AuthSourceKind() == coreauth.AuthSourceConfig {
		locked = false
		h.authStatusMu.Unlock()
		if _, ok := h.mutateConfig(
			c, func(next *config.Config) error {
				return toggleConfigAPIKeyExcludedAll(next, targetAuth, *req.Disabled)
			},
		); ok {
			if current, exists := h.authManager.GetByID(targetAuth.ID); exists &&
				current.Disabled == *req.Disabled {
				RecordMutationEffect(ctx, "credential.published", "credential")
				CompleteMutation(ctx)
			}
			c.JSON(http.StatusOK, gin.H{"status": "ok", "disabled": *req.Disabled})
		}
		return
	}

	expectedAuth := targetAuth.Clone()
	targetAuth.Disabled = *req.Disabled
	if *req.Disabled {
		targetAuth.Status = coreauth.StatusDisabled
		targetAuth.StatusMessage = "disabled via management API"
	} else if expectedAuth.Disabled || expectedAuth.Status == coreauth.StatusDisabled {
		targetAuth.Status = coreauth.StatusActive
		targetAuth.StatusMessage = ""
		if coreauth.IsOrphanedAuthUnavailable(targetAuth, time.Now()) {
			targetAuth.Unavailable = false
		}
	} else if targetAuth.Status == "" {
		targetAuth.Status = coreauth.StatusActive
	}
	targetAuth.UpdatedAt = time.Now()

	var updatedAuth *coreauth.Auth
	var errUpdate error
	publicationCtx := coreauth.WithDurableAuthPublication(ctx)
	if !*req.Disabled {
		publicationCtx = coreauth.WithAntigravityTOSReenable(publicationCtx)
	}
	if expectedProbe == nil {
		updatedAuth, errUpdate = h.authManager.Update(
			coreauth.WithExpectedAuthGeneration(publicationCtx, expectedAuth.Generation), targetAuth,
		)
		if errors.Is(errUpdate, coreauth.ErrAuthGenerationConflict) {
			rejectMutation(ctx)
			c.JSON(http.StatusConflict, gin.H{"error": "auth update was superseded"})
			return
		}
	} else {
		service := h.inspectionService()
		updatedAuth, errUpdate = h.authManager.MergePersistentUpdateConditional(
			publicationCtx, expectedAuth, targetAuth,
			func(reserve func() bool) bool {
				service.mu.Lock()
				defer service.mu.Unlock()
				return service.expectedProbeCurrentLocked(expectedAuth, expectedProbe) && reserve()
			},
		)
	}
	if errUpdate != nil {
		c.JSON(
			http.StatusInternalServerError,
			gin.H{"error": fmt.Sprintf("failed to update auth: %v", errUpdate)},
		)
		return
	}
	if updatedAuth == nil {
		if expectedProbe != nil {
			rejectMutation(ctx)
			c.JSON(http.StatusConflict, gin.H{"error": "inspection_result_outdated"})
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": "auth update was superseded"})
		return
	}

	RecordMutationEffect(ctx, "credential.published", "credential")
	h.syncQuotaSchedulerForAuth(updatedAuth)
	locked = false
	h.authStatusMu.Unlock()
	if h.postAuthPersistHook != nil {
		if errHook := h.postAuthPersistHook(ctx, updatedAuth); errHook != nil {
			log.Errorf("post-auth persist hook failed for status update on %s: %v", targetAuth.ID, errHook)
			c.JSON(
				http.StatusInternalServerError,
				gin.H{"error": fmt.Sprintf("failed to synchronize auth runtime: %v", errHook)},
			)
			return
		}
	}

	CompleteMutation(ctx)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "disabled": *req.Disabled})
}

func parseAuthFileRequestScopedErrors(raw json.RawMessage, original any) ([]any, error) {
	var values []any
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("request_scoped_errors must be an array: %w", err)
	}
	if len(values) == 0 {
		return values, nil
	}
	originalJSON, err := json.Marshal(original)
	if err != nil {
		return nil, fmt.Errorf("invalid existing request_scoped_errors: %w", err)
	}
	var previous any
	if err = json.Unmarshal(originalJSON, &previous); err != nil {
		return nil, fmt.Errorf("invalid existing request_scoped_errors: %w", err)
	}
	unchanged := make(map[string]int)
	if rows, ok := previous.([]any); ok {
		for _, row := range rows {
			encoded, errMarshal := json.Marshal(row)
			if errMarshal != nil {
				return nil, fmt.Errorf("invalid existing request_scoped_errors rule: %w", errMarshal)
			}
			unchanged[string(encoded)]++
		}
	}
	for i, value := range values {
		if _, ok := value.(map[string]any); !ok {
			return nil, fmt.Errorf("request_scoped_errors rule %d must be an object", i+1)
		}
		entry, errMarshal := json.Marshal(value)
		if errMarshal != nil {
			return nil, fmt.Errorf("invalid request_scoped_errors rule %d: %w", i+1, errMarshal)
		}
		if unchanged[string(entry)] > 0 {
			unchanged[string(entry)]--
			continue
		}
		var rule config.RequestScopedErrorRule
		if err := json.Unmarshal(entry, &rule); err != nil {
			return nil, fmt.Errorf("invalid request_scoped_errors rule %d: %w", i+1, err)
		}
		if rule.Status < 100 || rule.Status > 599 {
			return nil, fmt.Errorf("request_scoped_errors rule %d requires an HTTP status", i+1)
		}
		switch strings.ToLower(strings.TrimSpace(rule.Action)) {
		case coreauth.RequestScopedActionStop, coreauth.RequestScopedActionStopAndCooldown,
			coreauth.RequestScopedActionContinue, coreauth.RequestScopedActionContinueAndCooldown:
		default:
			return nil, fmt.Errorf("request_scoped_errors rule %d has an invalid action", i+1)
		}
		hasMatch := false
		for _, match := range rule.Match {
			hasMatch = hasMatch || match != ""
		}
		for _, pattern := range rule.MatchRegexr {
			if pattern == "" {
				continue
			}
			if _, err := regexp.Compile(pattern); err != nil {
				return nil, fmt.Errorf("request_scoped_errors rule %d has an invalid regex: %w", i+1, err)
			}
			hasMatch = true
		}
		if !hasMatch {
			return nil, fmt.Errorf("request_scoped_errors rule %d requires a match", i+1)
		}
	}
	return values, nil
}

// PatchAuthFileFields updates editable fields of an auth file.
func (h *Handler) PatchAuthFileFields(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}

	var req struct {
		Name                   string            `json:"name"`
		AuthIndex              string            `json:"auth-index"`
		Prefix                 *string           `json:"prefix"`
		ProxyURL               *string           `json:"proxy_url"`
		Priority               *int              `json:"priority"`
		Weight                 json.RawMessage   `json:"weight"`
		Headers                map[string]string `json:"headers"`
		Note                   *string           `json:"note"`
		DisableCooling         json.RawMessage   `json:"disable_cooling"`
		DisableCoolingLegacy   json.RawMessage   `json:"disable-cooling"`
		RequestRetry           json.RawMessage   `json:"request_retry"`
		RequestRetryLegacy     json.RawMessage   `json:"request-retry"`
		Websockets             *bool             `json:"websockets"`
		HTTPToWebsockets       *bool             `json:"http_to_websockets"`
		HTTPToWebsocketsLegacy *bool             `json:"http-to-websockets"`
		UsingAPI               *bool             `json:"using_api"`
		UsingAPILegacy         *bool             `json:"using-api"`
		UseSIWC                *bool             `json:"use_siwc"`
		SIWCRevision           string            `json:"siwc_revision"`
		ExcludedModels         json.RawMessage   `json:"excluded_models"`
		ExcludedModelsLegacy   json.RawMessage   `json:"excluded-models"`
		ModelAliases           json.RawMessage   `json:"model_aliases"`
		ModelAliasesLegacy     json.RawMessage   `json:"model-aliases"`
		RequestScopedErrors    json.RawMessage   `json:"request_scoped_errors"`
		RequestErrorsLegacy    json.RawMessage   `json:"request-scoped-errors"`
		FingerprintProfile     json.RawMessage   `json:"fingerprint_profile"`
		FingerprintLegacy      json.RawMessage   `json:"fingerprint-profile"`
		CloakCacheTTL          json.RawMessage   `json:"cloak_cache_ttl"`
	}
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		c.JSON(managementBodyErrorStatus(c, err), gin.H{"error": "invalid request body"})
		return
	}

	name := strings.TrimSpace(req.Name)
	authIndex := strings.TrimSpace(req.AuthIndex)
	if name == "" && authIndex == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name or auth-index is required"})
		return
	}

	h.authStatusMu.Lock()
	locked := true
	defer func() {
		if locked {
			h.authStatusMu.Unlock()
		}
	}()

	ctx := c.Request.Context()

	var targetAuth *coreauth.Auth
	if authIndex != "" {
		if auth, ok := h.authManager.GetByID(authIndex); ok {
			targetAuth = auth
		} else {
			targetAuth = h.authByIndex(authIndex)
		}
	}
	if targetAuth == nil && name != "" {
		if auth, ok := h.authManager.GetByID(name); ok {
			targetAuth = auth
		} else {
			for _, auth := range h.authManager.List() {
				if auth != nil && auth.FileName == name {
					targetAuth = auth
					break
				}
			}
		}
	}

	if targetAuth == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth file not found"})
		return
	}
	if (authIndex != "" && authIndex != targetAuth.ID && !targetAuth.MatchesIndex(authIndex)) ||
		(name != "" && name != targetAuth.ID && name != targetAuth.FileName) {
		c.JSON(http.StatusConflict, gin.H{"error": "auth file identity mismatch"})
		return
	}
	if coreauth.IsPluginVirtualAuth(targetAuth) {
		c.JSON(http.StatusConflict, gin.H{"error": errPluginVirtualAuth.Error()})
		return
	}
	if targetAuth.AuthSourceKind() == coreauth.AuthSourceConfig {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth file not found"})
		return
	}
	original := targetAuth.Clone()

	changed := false
	if len(req.CloakCacheTTL) > 0 {
		if !strings.EqualFold(strings.TrimSpace(targetAuth.Provider), "claude") {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cloak_cache_ttl requires a Claude credential"})
			return
		}
		var value string
		if string(req.CloakCacheTTL) == "null" || json.Unmarshal(req.CloakCacheTTL, &value) != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cloak_cache_ttl must be a string"})
			return
		}
		normalized, err := config.NormalizeClaudeCacheTTL(value)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		if normalized == "" {
			delete(targetAuth.Metadata, "cloak_cache_ttl")
		} else {
			targetAuth.Metadata["cloak_cache_ttl"] = normalized
		}
		changed = true
	}
	profileRaw := req.FingerprintProfile
	if len(profileRaw) == 0 {
		profileRaw = req.FingerprintLegacy
	}
	if len(profileRaw) > 0 {
		var value any
		if err := json.Unmarshal(profileRaw, &value); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid fingerprint-profile"})
			return
		}
		if err := coreauth.ApplyClaudeFingerprintProfileMetadata(
			targetAuth, map[string]any{
				coreauth.AttributeClaudeFingerprintProfile: value,
			},
		); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		changed = true
	}
	if req.Prefix != nil {
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		prefix := strings.Trim(strings.TrimSpace(*req.Prefix), "/")
		targetAuth.Prefix = prefix
		if strings.Contains(prefix, "/") && targetAuth.Attributes[sdkAuth.AttributePluginOwned] != "true" {
			targetAuth.Prefix = ""
		}
		if prefix == "" {
			delete(targetAuth.Metadata, "prefix")
		} else {
			targetAuth.Metadata["prefix"] = prefix
		}
		changed = true
	}
	if req.ProxyURL != nil {
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		proxyURL := strings.TrimSpace(*req.ProxyURL)
		if errValidate := proxyutil.ValidateProxyURL(proxyURL); errValidate != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errValidate.Error()})
			return
		}
		targetAuth.ProxyURL = proxyURL
		if proxyURL == "" {
			delete(targetAuth.Metadata, "proxy_url")
		} else {
			targetAuth.Metadata["proxy_url"] = proxyURL
		}
		changed = true
	}
	if req.Priority != nil {
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		if targetAuth.Attributes == nil {
			targetAuth.Attributes = make(map[string]string)
		}
		if *req.Priority == 0 {
			delete(targetAuth.Metadata, "priority")
			delete(targetAuth.Attributes, "priority")
			delete(targetAuth.Attributes, coreauth.AttributeFilePriority)
		} else {
			targetAuth.Metadata["priority"] = *req.Priority
			targetAuth.Attributes["priority"] = strconv.Itoa(*req.Priority)
			if targetAuth.AuthSourceKind() == coreauth.AuthSourceFile {
				targetAuth.Attributes[coreauth.AttributeFilePriority] = "true"
			}
		}
		changed = true
	}
	if len(req.Weight) > 0 {
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		if targetAuth.Attributes == nil {
			targetAuth.Attributes = make(map[string]string)
		}
		if strings.TrimSpace(string(req.Weight)) == "null" {
			delete(targetAuth.Metadata, coreauth.AttributeWeight)
			delete(targetAuth.Attributes, coreauth.AttributeWeight)
		} else {
			var rawWeight int
			if errUnmarshal := json.Unmarshal(req.Weight, &rawWeight); errUnmarshal != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "weight must be an integer"})
				return
			}
			weight, errWeight := credentialweight.Normalize(int64(rawWeight))
			if errWeight != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": errWeight.Error()})
				return
			}
			targetAuth.Metadata[coreauth.AttributeWeight] = weight
			targetAuth.Attributes[coreauth.AttributeWeight] = strconv.FormatInt(weight, 10)
		}
		changed = true
	}
	if req.Headers != nil {
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		merged := coreauth.ExtractCustomHeadersFromMetadata(targetAuth.Metadata)
		if merged == nil {
			merged = make(map[string]string)
		}
		for name, value := range req.Headers {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			value = strings.TrimSpace(value)
			if value == "" {
				delete(merged, name)
				continue
			}
			merged[name] = value
		}
		if err := coreauth.ValidateCustomHeaders(merged); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if len(merged) == 0 {
			delete(targetAuth.Metadata, "headers")
		} else {
			targetAuth.Metadata["headers"] = merged
		}
		if targetAuth.Attributes != nil {
			for key := range targetAuth.Attributes {
				if strings.HasPrefix(key, "header:") {
					delete(targetAuth.Attributes, key)
				}
			}
		}
		if err := coreauth.ApplyCustomHeadersFromMetadata(targetAuth); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		changed = true
	}
	if req.Note != nil {
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		note := strings.TrimSpace(*req.Note)
		if note == "" {
			delete(targetAuth.Metadata, "note")
		} else {
			targetAuth.Metadata["note"] = note
		}
		changed = true
	}
	coolingRaw, retryRaw := req.DisableCooling, req.RequestRetry
	if len(coolingRaw) == 0 {
		coolingRaw = req.DisableCoolingLegacy
	}
	if len(retryRaw) == 0 {
		retryRaw = req.RequestRetryLegacy
	}
	var cooling *bool
	var retry *int
	if err := (credentialOverridesPatch{DisableCooling: coolingRaw, RequestRetry: retryRaw}).apply(
		&cooling, &retry,
	); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(coolingRaw) > 0 || len(retryRaw) > 0 {
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		if len(coolingRaw) > 0 {
			delete(targetAuth.Metadata, "disable_cooling")
			delete(targetAuth.Metadata, "disable-cooling")
			if cooling != nil {
				targetAuth.Metadata["disable_cooling"] = *cooling
			}
		}
		if len(retryRaw) > 0 {
			delete(targetAuth.Metadata, "request_retry")
			delete(targetAuth.Metadata, "request-retry")
			if retry != nil && *retry >= 0 {
				targetAuth.Metadata["request_retry"] = *retry
			}
		}
		changed = true
	}
	if req.UsingAPI == nil {
		req.UsingAPI = req.UsingAPILegacy
	}
	if req.UsingAPI != nil {
		delete(targetAuth.Metadata, "using-api")
		setAuthFileBool(targetAuth, "using_api", *req.UsingAPI)
		changed = true
	}
	if req.HTTPToWebsockets == nil {
		req.HTTPToWebsockets = req.HTTPToWebsocketsLegacy
	}
	if req.HTTPToWebsockets != nil {
		if !strings.EqualFold(targetAuth.Provider, "codex") || targetAuth.AuthKind() != coreauth.AuthKindOAuth {
			c.JSON(http.StatusBadRequest, gin.H{"error": "http_to_websockets requires a Codex OAuth credential"})
			return
		}
		delete(targetAuth.Metadata, "http-to-websockets")
		setAuthFileBool(targetAuth, "http_to_websockets", *req.HTTPToWebsockets)
		changed = true
	}
	excludedModels := req.ExcludedModels
	if excludedModels == nil {
		excludedModels = req.ExcludedModelsLegacy
	}
	if excludedModels != nil {
		var value any
		if err := json.Unmarshal(excludedModels, &value); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid excluded_models"})
			return
		}
		normalized, err := parseAuthFileExcludedModels(value)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		targetAuth.Metadata["excluded_models"] = normalized
		delete(targetAuth.Metadata, "excluded-models")
		syncAuthFileExcludedModelsAttribute(targetAuth, h.configSnapshot())
		changed = true
	}
	if req.Websockets != nil {
		setAuthFileBool(targetAuth, "websockets", *req.Websockets)
		changed = true
	}
	aliasesRaw := req.ModelAliases
	if len(aliasesRaw) == 0 {
		aliasesRaw = req.ModelAliasesLegacy
	}
	if len(aliasesRaw) > 0 {
		if coreauth.OAuthModelAliasChannel(targetAuth.Provider, targetAuth.AuthKind()) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "credential does not support OAuth model aliases"})
			return
		}
		var raw any
		if err := json.Unmarshal(aliasesRaw, &raw); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid model_aliases"})
			return
		}
		aliases, errAliases := coreauth.OAuthModelAliasesFromMetadata(map[string]any{"model_aliases": raw})
		if errAliases != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errAliases.Error()})
			return
		}
		effectiveAliases := aliases
		if len(effectiveAliases) == 0 {
			effectiveAliases = coreauth.PluginOAuthModelAliasDefaults(targetAuth)
		}
		if errAliases = coreauth.SetOAuthModelAliasesAttribute(targetAuth, effectiveAliases); errAliases != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": errAliases.Error()})
			return
		}
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		delete(targetAuth.Metadata, "model-aliases")
		if len(aliases) == 0 {
			delete(targetAuth.Metadata, "model_aliases")
		} else {
			targetAuth.Metadata["model_aliases"] = aliases
		}
		changed = true
	}
	rulesRaw := req.RequestScopedErrors
	if len(rulesRaw) == 0 {
		rulesRaw = req.RequestErrorsLegacy
	}
	if len(rulesRaw) > 0 {
		original, found := targetAuth.Metadata["request_scoped_errors"]
		if !found {
			original = targetAuth.Metadata["request-scoped-errors"]
		}
		rules, errRules := parseAuthFileRequestScopedErrors(rulesRaw, original)
		if errRules != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errRules.Error()})
			return
		}
		if targetAuth.Metadata == nil {
			targetAuth.Metadata = make(map[string]any)
		}
		delete(targetAuth.Metadata, "request-scoped-errors")
		if len(rules) == 0 {
			delete(targetAuth.Metadata, "request_scoped_errors")
		} else {
			targetAuth.Metadata["request_scoped_errors"] = rules
		}
		changed = true
	}

	if !changed && req.UseSIWC == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no fields to update"})
		return
	}

	targetAuth.UpdatedAt = time.Now()

	var updatedAuth *coreauth.Auth
	var errUpdate error
	if req.UseSIWC == nil {
		updatedAuth, errUpdate = h.authManager.MergePersistentUpdate(ctx, original, targetAuth)
	} else {
		if authIndex == "" || req.SIWCRevision == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "auth-index and siwc_revision are required"})
			return
		}
		updatedAuth, errUpdate = h.persistSIWCPreference(ctx, targetAuth, req.SIWCRevision, *req.UseSIWC)
		if errors.Is(errUpdate, coreauth.ErrAuthGenerationConflict) {
			c.JSON(
				http.StatusPreconditionFailed,
				gin.H{"error": "credential changed; refresh the credential before saving"},
			)
			return
		}
		if errors.Is(errUpdate, errSIWCPreferenceUnavailable) {
			c.JSON(http.StatusConflict, gin.H{"error": errSIWCPreferenceUnavailable.Error()})
			return
		}
	}
	if errUpdate != nil {
		c.JSON(
			http.StatusInternalServerError,
			gin.H{"error": fmt.Sprintf("failed to update auth: %v", errUpdate)},
		)
		return
	}
	if updatedAuth == nil {
		rejectMutation(ctx)
		c.JSON(http.StatusConflict, gin.H{"error": "credential changed; refresh the credential before saving"})
		return
	}
	RecordMutationEffect(ctx, "credential.published", "credential")
	locked = false
	h.authStatusMu.Unlock()
	if h.postAuthPersistHook != nil {
		if errHook := h.postAuthPersistHook(ctx, updatedAuth); errHook != nil {
			c.JSON(
				http.StatusInternalServerError,
				gin.H{"error": fmt.Sprintf("failed to synchronize auth runtime: %v", errHook)},
			)
			return
		}
	}

	CompleteMutation(ctx)
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func authFileIDsEqual(left, right string) bool {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if left == "" || right == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func authsForDeletion(auths []*coreauth.Auth, authDir, path string) []*coreauth.Auth {
	authID := authIDForPath(path, authDir)
	matched := make([]*coreauth.Auth, 0, 2)
	seen := make(map[string]struct{})
	for _, auth := range auths {
		if auth == nil || strings.TrimSpace(auth.ID) == "" {
			continue
		}
		if !authMatchesPath(auth, path) &&
			!authFileIDsEqual(auth.ID, path) &&
			!authFileIDsEqual(auth.ID, authID) {
			continue
		}
		if _, ok := seen[auth.ID]; ok {
			continue
		}
		seen[auth.ID] = struct{}{}
		matched = append(matched, auth)
	}
	sort.SliceStable(
		matched, func(i, j int) bool {
			iExact := authFileIDsEqual(matched[i].ID, authID)
			jExact := authFileIDsEqual(matched[j].ID, authID)
			if iExact != jExact {
				return iExact
			}
			if runtime.GOOS == "windows" {
				return strings.ToLower(matched[i].ID) < strings.ToLower(matched[j].ID)
			}
			return matched[i].ID < matched[j].ID
		},
	)
	return matched
}

func (h *Handler) deleteAuthFile(ctx context.Context, authDir, path string) error {
	if h == nil || h.authManager == nil {
		return fmt.Errorf("core auth manager unavailable")
	}
	auths := h.authManager.List()
	for _, auth := range auths {
		if auth == nil || (auth.FileName != filepath.Base(path) && auth.ID != authIDForPath(path, authDir)) {
			continue
		}
		source := strings.TrimSpace(auth.Attributes[coreauth.AttributePath])
		if source == "" {
			source = strings.TrimSpace(auth.Attributes[coreauth.AttributeSource])
		}
		if source != "" && !authFilePathsEqual(source, path) {
			return fmt.Errorf(
				"%w: credential identity refers to a file outside the authorized auth directory",
				os.ErrPermission,
			)
		}
	}
	matched := authsForDeletion(auths, authDir, path)
	generations := make(map[string]uint64, len(matched))
	for _, auth := range matched {
		generations[auth.ID] = auth.Generation
	}
	store := h.tokenStoreSnapshot()
	if store == nil {
		return fmt.Errorf("token store unavailable")
	}
	versionedStore, versioned := store.(coreauth.VersionedStore)
	_, local := store.(*sdkAuth.FileTokenStore)
	var version coreauth.PersistedVersion
	if local {
		raw, err := authfile.ReadTokenFile(path)
		if err != nil {
			return fmt.Errorf("read auth version before deletion: %w", err)
		}
		digest, err := coreauth.DigestPersistedJSON(raw)
		if err != nil {
			return fmt.Errorf("read auth version before deletion: %w", err)
		}
		version = coreauth.PersistedVersion{Path: path, SHA256: digest}
		for _, auth := range matched {
			if observed := auth.Attributes[coreauth.PersistedSHA256Attribute]; observed != "" &&
				observed != hex.EncodeToString(digest[:]) {
				return errAuthFileChangedDuringDeletion
			}
		}
	} else if versioned {
		var err error
		version, err = coreauth.ReadPersistedVersion(path)
		if err != nil {
			return fmt.Errorf("read auth version before deletion: %w", err)
		}
	}
	removed, errRemove := h.authManager.RemoveIfGenerations(
		ctx, generations,
		func(deleteCtx context.Context) (bool, error) {
			current := authsForDeletion(h.authManager.List(), authDir, path)
			if len(current) != len(generations) {
				return false, errAuthFileChangedDuringDeletion
			}
			for _, auth := range current {
				if generation, ok := generations[auth.ID]; !ok || auth.Generation != generation {
					return false, errAuthFileChangedDuringDeletion
				}
			}
			if local {
				unlock, err := authfile.LockFileMutationContext(deleteCtx, path)
				if err != nil {
					return false, err
				}
				defer unlock()
			}
			deleted := true
			var errDelete error
			if versioned {
				deleted, errDelete = versionedStore.DeleteIfVersion(deleteCtx, path, version)
			} else {
				errDelete = store.Delete(deleteCtx, path)
			}
			if errDelete == nil && deleted {
				RecordMutationEffect(ctx, "credential.deleted", "credential")
			}
			return deleted, errDelete
		},
	)
	if errRemove != nil {
		return errRemove
	}
	if !removed {
		return fmt.Errorf("%w: %s", errAuthFileChangedDuringDeletion, filepath.Base(path))
	}
	return nil
}

func (h *Handler) removeAuth(ctx context.Context, authDir, id string) error {
	if h == nil || h.authManager == nil {
		return nil
	}
	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		return nil
	}
	var errRemove error
	removed := make(map[string]struct{})
	for _, auth := range h.authManager.List() {
		if auth == nil || strings.TrimSpace(auth.ID) == "" {
			continue
		}
		if authMatchesPath(auth, trimmedID) || authFileIDsEqual(auth.ID, trimmedID) {
			errRemove = errors.Join(errRemove, h.authManager.Remove(ctx, auth.ID))
			removed[auth.ID] = struct{}{}
		}
	}
	authID := authIDForPath(trimmedID, authDir)
	if authID == "" {
		authID = trimmedID
	}
	if _, ok := removed[authID]; !ok {
		errRemove = errors.Join(errRemove, h.authManager.Remove(ctx, authID))
	}
	return errRemove
}

func (h *Handler) deleteTokenRecord(ctx context.Context, path string, version coreauth.PersistedVersion) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("auth path is empty")
	}
	store := h.tokenStoreSnapshot()
	if store == nil {
		return fmt.Errorf("token store unavailable")
	}
	versionedStore, versioned := store.(coreauth.VersionedStore)
	if !versioned {
		if errDelete := store.Delete(ctx, path); errDelete != nil {
			return errDelete
		}
		RecordMutationEffect(ctx, "credential.deleted", "credential")
		return nil
	}
	deleted, errDelete := versionedStore.DeleteIfVersion(ctx, path, version)
	if errDelete != nil {
		return errDelete
	}
	if !deleted {
		return fmt.Errorf("%w: %s", errAuthFileChangedDuringDeletion, filepath.Base(path))
	}
	RecordMutationEffect(ctx, "credential.deleted", "credential")
	return nil
}

func (h *Handler) tokenStoreSnapshot() coreauth.Store {
	if h == nil {
		return nil
	}
	if h.tokenStore != nil {
		return h.tokenStore
	}
	return sdkAuth.GetTokenStore()
}

func (h *Handler) saveTokenRecord(
	ctx context.Context,
	authDir string,
	record *coreauth.Auth,
	saved ...**coreauth.Auth,
) (string, error) {
	if record == nil {
		return "", fmt.Errorf("token record is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cleanupLegacyFiles := coreauth.DeferAuthFileCleanup(ctx)
	authDir = strings.TrimSpace(authDir)
	if authDir == "" {
		return "", fmt.Errorf("auth directory not configured")
	}
	store := h.tokenStoreSnapshot()
	if store == nil {
		return "", fmt.Errorf("token store unavailable")
	}
	var reloginTarget *oauthReloginTarget
	if options := oauthStartFromContext(ctx); options != nil {
		reloginTarget = options.target
	}
	relogin := reloginTarget != nil
	_, local := store.(*sdkAuth.FileTokenStore)
	xaiLogin := record.Provider == "xai" && coreauth.HasAuthCreationIntent(ctx)
	localXAI := local && xaiLogin
	var xaiSubject string
	var xaiPredecessor bool
	if xaiLogin {
		var trusted bool
		xaiSubject, trusted = xaiauth.LoginSubject(record)
		if !trusted {
			return "", errOAuthAccountMismatch
		}
		if localXAI && !relogin {
			name, err := xaiauth.ResolveLocalLoginName(ctx, authDir, record)
			if err != nil {
				return "", err
			}
			xaiPredecessor = name != record.FileName
			record.ID, record.FileName = name, name
		}
	}
	if record.Attributes == nil {
		record.Attributes = make(map[string]string)
	}
	if strings.TrimSpace(record.Attributes["path"]) == "" {
		fileName := filepath.Base(strings.TrimSpace(record.FileName))
		if fileName == "." || fileName == "" {
			fileName = filepath.Base(strings.TrimSpace(record.ID))
		}
		if fileName == "." || fileName == "" {
			return "", fmt.Errorf("token record file name is empty")
		}
		fileName = coreauth.EnsureAuthJSONFileName(fileName)
		record.FileName = fileName
		record.Attributes["path"] = filepath.Join(authDir, fileName)
	}
	targetPath := strings.TrimSpace(record.Attributes["path"])
	authID := authIDForPath(targetPath, authDir)
	if authID == "" {
		authID = strings.TrimSpace(record.ID)
	}
	if authID == "" {
		return "", fmt.Errorf("token record auth id is empty")
	}

	if xaiLogin && !relogin && !authFilePathsEqual(targetPath, filepath.Join(authDir, record.FileName)) {
		return "", coreauth.ErrAuthGenerationConflict
	}
	if h.postAuthHook != nil {
		id, name := record.ID, record.FileName
		if errHook := h.postAuthHook(ctx, record); errHook != nil {
			return "", fmt.Errorf("post-auth hook failed: %w", errHook)
		}
		if reloginTarget != nil && (!authFilePathsEqual(
			targetPath, record.Attributes[coreauth.AttributePath],
		) || record.ID != reloginTarget.id) {
			return "", coreauth.ErrAuthGenerationConflict
		}
		if xaiLogin {
			subject, trusted := xaiauth.LoginSubject(record)
			if !trusted || subject != xaiSubject || record.ID != id || record.FileName != name ||
				!authFilePathsEqual(targetPath, record.Attributes[coreauth.AttributePath]) {
				return "", coreauth.ErrAuthGenerationConflict
			}
		}
	}
	var legacyClaude *coreauth.Auth
	var legacyClaudeVersion coreauth.PersistedVersion
	var legacyClaudeAuths []*coreauth.Auth
	cleanupLegacyClaude := func(ctx context.Context) error {
		if legacyClaude == nil {
			return nil
		}
		versionedStore, ok := store.(coreauth.VersionedStore)
		if !ok {
			return fmt.Errorf("legacy Claude credential cleanup requires conditional deletion")
		}
		deleteFile := func(deleteCtx context.Context) error {
			deleted, errDelete := versionedStore.DeleteIfVersion(
				deleteCtx, legacyClaudeVersion.Path, legacyClaudeVersion,
			)
			if errDelete != nil {
				return errDelete
			}
			if !deleted {
				return errAuthFileChangedDuringDeletion
			}
			RecordMutationEffect(ctx, "credential.deleted", "credential")
			return nil
		}
		if h.authManager == nil {
			return deleteFile(ctx)
		}
		generations := make(map[string]uint64, len(legacyClaudeAuths))
		for _, previous := range legacyClaudeAuths {
			generations[previous.ID] = previous.Generation
		}
		removed, errRemove := h.authManager.RemoveIfGenerations(
			ctx, generations,
			func(deleteCtx context.Context) (bool, error) {
				current := authsForDeletion(h.authManager.List(), authDir, legacyClaudeVersion.Path)
				if len(current) != len(generations) {
					return false, errAuthFileChangedDuringDeletion
				}
				for _, auth := range current {
					if generation, ok := generations[auth.ID]; !ok || auth.Generation != generation {
						return false, errAuthFileChangedDuringDeletion
					}
				}
				if errDelete := deleteFile(deleteCtx); errDelete != nil {
					return false, errDelete
				}
				return true, nil
			},
		)
		if errRemove != nil {
			return errRemove
		}
		if !removed {
			return errAuthFileChangedDuringDeletion
		}
		RecordMutationEffect(ctx, "credential.deleted", "credential")
		return nil
	}
	var lockedSnapshot *coreauth.Auth
	save := func(saveCtx context.Context) (string, error) {
		setOAuthSessionPhaseFromContext(saveCtx, "publishing_file")
		if (relogin || localXAI) && h.authManager != nil {
			unlock, err := authfile.LockFileMutationContext(saveCtx, targetPath)
			if err != nil {
				return "", err
			}
			defer unlock()
		}
		lockSnapshot := local && (relogin || xaiLogin || strings.EqualFold(record.Provider, "codex") ||
			coreauth.HasAuthCreationIntent(saveCtx) && tracksOAuthLogin(record.Provider))
		if lockSnapshot {
			locked, unlock, err := authfile.LockTokenFile(saveCtx, targetPath)
			if err != nil {
				return "", err
			}
			defer unlock()
			saveCtx = locked
		}
		readExisting := func() (*coreauth.Auth, error) {
			var raw []byte
			if lockSnapshot || xaiLogin {
				var err error
				raw, err = authfile.ReadTokenFile(targetPath)
				if err != nil {
					return nil, err
				}
			}
			existing, _, err := authFromFile(authDir, targetPath, raw)
			return existing, err
		}
		mergeExisting := coreauth.MergeExistingAuthMetadata
		if xaiLogin {
			mergeExisting = xaiauth.MergeLoginCredential
			if h.authManager != nil {
				if current, ok := h.authManager.GetByID(authID); ok &&
					(!authFilePathsEqual(current.Attributes[coreauth.AttributePath], targetPath) ||
						localXAI && current.AuthSourceKind() != coreauth.AuthSourceFile ||
						current.Provider != "xai" ||
						xaiSubject == "" || xaiauth.StoredSubject(current.Metadata) != xaiSubject) {
					return "", coreauth.ErrAuthGenerationConflict
				}
			}
		}
		if target := reloginTarget; target != nil {
			if resolved, ok := oauthReloginPath(
				h.authDirSnapshot(), targetPath, authID,
			); !ok || resolved != target.realPath {
				return "", coreauth.ErrAuthGenerationConflict
			}
			existing, errLoad := readExisting()
			if errLoad != nil || existing == nil ||
				existing.Attributes[coreauth.PersistedSHA256Attribute] != target.digest {
				return "", coreauth.ErrAuthGenerationConflict
			}
			if errMerge := mergeExisting(record, existing.Metadata); errMerge != nil {
				return "", fmt.Errorf("preserve existing credential settings: %w", errMerge)
			}
		} else if coreauth.HasAuthCreationIntent(saveCtx) {
			existing, errLoad := readExisting()
			if errLoad != nil && (xaiPredecessor || !errors.Is(errLoad, os.ErrNotExist)) {
				return "", fmt.Errorf("read existing credential settings: %w", errLoad)
			}
			if existing != nil {
				if errMerge := mergeExisting(record, existing.Metadata); errMerge != nil {
					return "", fmt.Errorf("preserve existing credential settings: %w", errMerge)
				}
			}
			var errLegacy error
			legacyClaude, errLegacy = claude.FindMatchingLegacyCredential(saveCtx, authDir, record)
			if errLegacy != nil {
				return "", fmt.Errorf("find matching Claude legacy credential: %w", errLegacy)
			}
			if legacyClaude != nil {
				legacyClaudeVersion.Path = legacyClaude.Attributes[coreauth.AttributePath]
				digest, errDigest := hex.DecodeString(
					legacyClaude.Attributes[coreauth.PersistedSHA256Attribute],
				)
				if errDigest != nil || len(digest) != len(legacyClaudeVersion.SHA256) {
					return "", fmt.Errorf("matching Claude legacy credential has no valid persisted version")
				}
				legacyClaudeVersion.SHA256 = [sha256.Size]byte(digest)
				if h.authManager != nil {
					legacyClaudeAuths = authsForDeletion(
						h.authManager.List(),
						authDir,
						legacyClaudeVersion.Path,
					)
					for _, previous := range legacyClaudeAuths {
						if source := previous.Attributes[coreauth.AttributePath]; source != "" &&
							!authFilePathsEqual(source, legacyClaudeVersion.Path) {
							return "", fmt.Errorf("legacy credential runtime refers to a different file")
						}
					}
				}
				if errMerge := coreauth.MergeExistingAuthMetadata(record, legacyClaude.Metadata); errMerge != nil {
					return "", fmt.Errorf("preserve Claude legacy settings: %w", errMerge)
				}
				if errCleanup := coreauth.FinishAuthFileCleanup(
					saveCtx, func(cleanupCtx context.Context) error {
						if err := cleanupLegacyClaude(cleanupCtx); err != nil {
							return fmt.Errorf("canonical Claude credential saved but legacy cleanup failed: %w", err)
						}
						return nil
					},
				); errCleanup != nil {
					return "", errCleanup
				}
			}
		}
		var path string
		var err error
		if scopedStore, ok := store.(interface {
			SaveWithBaseDir(context.Context, string, *coreauth.Auth) (string, error)
		}); ok {
			path, err = scopedStore.SaveWithBaseDir(saveCtx, authDir, record)
		} else {
			path, err = store.Save(saveCtx, record)
		}
		if err == nil {
			if coreauth.HasAuthCreationIntent(saveCtx) && strings.TrimSpace(path) == "" {
				return "", fmt.Errorf("credential was not persisted")
			}
			if strings.TrimSpace(path) != "" {
				RecordMutationEffect(saveCtx, "credential.persisted", "credential")
				setOAuthSessionPhaseFromContext(saveCtx, "publishing_auth")
				if lockSnapshot {
					if !authFilePathsEqual(path, targetPath) {
						return path, errors.New("saved credential no longer matches the selected file")
					}
					lockedSnapshot, err = readExisting()
					if err != nil {
						return path, err
					}
				}
			}
		}
		return path, err
	}

	if h.authManager == nil {
		unlockFile := authfile.LockFileMutation(targetPath)
		locked := true
		defer func() {
			if locked {
				unlockFile()
			}
		}()
		savedPath, errSave := save(ctx)
		if errSave != nil {
			return savedPath, errSave
		}
		persisted := lockedSnapshot
		if persisted == nil {
			parsePath := strings.TrimSpace(savedPath)
			if parsePath == "" || !filepath.IsAbs(parsePath) {
				parsePath = targetPath
			}
			var errLoad error
			persisted, _, errLoad = authFromFile(authDir, parsePath, nil)
			if errLoad != nil {
				raw, errMarshal := json.Marshal(record.Metadata)
				if errMarshal != nil {
					return savedPath, errors.Join(errLoad, errMarshal)
				}
				persisted, _, errLoad = authFromFile(authDir, targetPath, raw)
				if errLoad != nil {
					return savedPath, errLoad
				}
			}
		}
		if len(saved) > 0 && saved[0] != nil {
			*saved[0] = persisted.Clone()
		}
		locked = false
		unlockFile()
		if h.postAuthPersistHook != nil {
			if errHook := h.postAuthPersistHook(ctx, persisted); errHook != nil {
				return savedPath, fmt.Errorf("failed to synchronize auth runtime: %w", errHook)
			}
		}
		return savedPath, cleanupLegacyFiles(ctx)
	}

	var savedPath string
	mutationCtx := coreauth.WithAllowAuthRecreate(ctx)
	updated, errMutate := h.authManager.MutatePersistentAuth(
		mutationCtx,
		authID,
		func(saveCtx context.Context) (*coreauth.Auth, error) {
			var errSave error
			savedPath, errSave = save(saveCtx)
			if errSave != nil {
				return nil, errSave
			}
			if lockedSnapshot != nil {
				return lockedSnapshot, nil
			}
			parsePath := strings.TrimSpace(savedPath)
			if parsePath == "" || !filepath.IsAbs(parsePath) {
				parsePath = targetPath
			}
			loaded, _, errLoad := authFromFile(authDir, parsePath, nil)
			if errLoad == nil {
				return loaded, nil
			}
			raw, errMarshal := json.Marshal(record.Metadata)
			if errMarshal != nil {
				return nil, errors.Join(errLoad, errMarshal)
			}
			loaded, _, errLoad = authFromFile(authDir, targetPath, raw)
			return loaded, errLoad
		},
	)
	if errMutate != nil {
		return savedPath, errMutate
	}
	if updated == nil {
		return savedPath, fmt.Errorf("persisted auth mutation was superseded")
	}

	RecordMutationEffect(ctx, "credential.published", "credential")
	if len(saved) > 0 && saved[0] != nil {
		*saved[0] = updated.Clone()
	}
	if errSync := h.disableSupersededFileAuths(mutationCtx, targetPath, updated); errSync != nil {
		return savedPath, errSync
	}
	h.syncQuotaSchedulerForAuth(updated)
	if h.postAuthPersistHook != nil {
		if errHook := h.postAuthPersistHook(ctx, updated); errHook != nil {
			return savedPath, fmt.Errorf("failed to synchronize auth runtime: %w", errHook)
		}
	}
	return savedPath, cleanupLegacyFiles(ctx)
}

func (h *Handler) saveOAuthTokenRecord(
	ctx context.Context,
	authDir string,
	state string,
	provider string,
	record *coreauth.Auth,
) (string, error) {
	if err := guardOAuthSessionPendingForSave(state, provider); err != nil {
		return "", err
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	var committed *coreauth.Auth
	options := oauthStartFromContext(ctx)
	if options != nil && record != nil {
		if target := options.target; target != nil {
			if h.authManager == nil || !target.identity.matches(oauthIdentityForAuth(provider, record)) {
				return "", errOAuthAccountMismatch
			}
			saveCtx = coreauth.WithExpectedAuthGeneration(saveCtx, target.generation)
			record.ID, record.FileName = target.id, target.name
			if record.Attributes == nil {
				record.Attributes = make(map[string]string)
			}
			record.Attributes[coreauth.AttributePath] = target.path
		}
		if options.proxyURL != nil {
			applyLoginProxy(record, *options.proxyURL)
		}
	}
	savedPath, errSave := h.saveTokenRecord(
		withOAuthSessionContext(
			coreauth.WithAuthCreationIntent(saveCtx), state, provider,
		), authDir, record, &committed,
	)
	targeted := options != nil && options.target != nil
	if committed != nil && savedPath != "" && filepath.IsLocal(committed.ID) &&
		(targeted && errSave == nil && committed.Generation != 0 || !targeted && tracksOAuthLogin(provider)) {
		receipt := oauthSaveReceipt{
			AuthID: committed.ID, AuthIndex: committed.EnsureIndex(), Name: committed.FileName,
			digest: committed.Attributes[coreauth.PersistedSHA256Attribute],
		}
		if errSave == nil {
			receipt.Generation = committed.Generation
		}
		oauthSessions.recordSaveReceipt(state, provider, receipt)
	}
	if errSave != nil {
		return savedPath, errSave
	}
	fields := log.Fields{
		"provider": provider,
		"file":     filepath.Base(savedPath),
	}
	log.WithFields(fields).Info("OAuth credential file published")
	if h.authManager != nil {
		log.WithFields(fields).Info("OAuth credential published to runtime auth manager")
	}
	return savedPath, nil
}

// generatePKCEAndState generates PKCE codes and a random state parameter for OAuth flows.
// Returns false on failure after writing the error response to c.
func generatePKCEAndState(c *gin.Context, newState func() (string, error)) (*misc.PKCECodes, string, bool) {
	pkceCodes, err := misc.GeneratePKCECodes()
	if err != nil {
		log.Errorf("Failed to generate PKCE codes: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return nil, "", false
	}
	state, err := newState()
	if err != nil {
		log.Errorf("Failed to generate state parameter: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return nil, "", false
	}
	return pkceCodes, state, true
}

func (h *Handler) RequestAnthropicToken(c *gin.Context) {
	ctx := context.Background()
	ctx = populateAuthContext(ctx, c)
	flowCfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}

	log.Info("Initializing Claude authentication...")

	pkceCodes, state, ok := generatePKCEAndState(
		c, func() (string, error) {
			var random [32]byte
			if _, err := rand.Read(random[:]); err != nil {
				return "", err
			}
			return base64.RawURLEncoding.EncodeToString(random[:]), nil
		},
	)
	if !ok {
		return
	}

	// Initialize Claude auth service
	anthropicAuth := claude.NewAuth(flowCfg)

	// Generate authorization URL (then override redirect_uri to reuse server port)
	authURL, state, err := anthropicAuth.GenerateAuthURL(state, pkceCodes)
	if err != nil {
		log.Errorf("Failed to generate authorization URL: %v", oauthErrorForDiagnostics(ctx, err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	forwarder, ok := h.setupOAuthForwarder(
		c,
		flowCfg,
		"anthropic",
		anthropicCallbackPort,
		"/anthropic/callback",
	)
	if !ok {
		return
	}

	registerOAuthSessionForAuthDir(
		state, "anthropic", oauthRequestNonce(c), flowCfg.AuthDir, c.Request.Context(),
	)

	go func() {
		if forwarder != nil {
			defer stopCallbackForwarderInstance(anthropicCallbackPort, forwarder)
		}

		log.Info("Waiting for authentication callback...")
		resultMap, errWait := waitForOAuthCallback(flowCfg.AuthDir, "anthropic", state, 5*time.Minute)
		if errWait != nil {
			if errors.Is(errWait, errOAuthSessionCancelled) {
				return
			}
			authErr := oauthcommon.NewAuthenticationError(oauthcommon.ErrCallbackTimeout, errWait)
			log.Error(oauthcommon.GetUserFriendlyMessage(authErr))
			return
		}
		if errStr := resultMap["error"]; errStr != "" {
			oauthErr := oauthcommon.NewOAuthError(errStr, "", http.StatusBadRequest)
			log.Error(oauthcommon.GetUserFriendlyMessage(oauthErr))
			setOAuthSessionError(state, "Bad request")
			return
		}
		if resultMap["state"] != state {
			authErr := oauthcommon.NewAuthenticationError(
				oauthcommon.ErrInvalidState, fmt.Errorf("expected %s, got %s", state, resultMap["state"]),
			)
			log.Error(oauthcommon.GetUserFriendlyMessage(authErr))
			setOAuthSessionError(state, "State code error")
			return
		}

		// Parse code (Claude may append state after '#')
		rawCode := resultMap["code"]
		code, _, _ := strings.Cut(rawCode, "#")

		// Exchange code for tokens using internal auth service
		if !oauthSessions.setPhase(state, "anthropic", "exchanging") {
			return
		}
		bundle, errExchange := anthropicAuth.ExchangeCodeForTokens(ctx, code, state, pkceCodes)
		if errExchange != nil {
			authErr := oauthcommon.NewAuthenticationError(oauthcommon.ErrCodeExchangeFailed, errExchange)
			log.Errorf("Failed to exchange authorization code for tokens: %v", oauthErrorForDiagnostics(ctx, authErr))
			setOAuthSessionError(state, "Failed to exchange authorization code for tokens")
			return
		}

		// Create token storage
		tokenStorage := anthropicAuth.CreateTokenStorage(bundle)
		metadata := map[string]any{"email": tokenStorage.Email}
		if tokenStorage.AccountUUID != "" {
			metadata["account_uuid"] = tokenStorage.AccountUUID
		}
		if tokenStorage.OrganizationUUID != "" {
			metadata["organization_uuid"] = tokenStorage.OrganizationUUID
		}
		if tokenStorage.OrganizationName != "" {
			metadata["organization_name"] = tokenStorage.OrganizationName
		}
		if tokenStorage.OrganizationType != "" {
			metadata["organization_type"] = tokenStorage.OrganizationType
		}
		if tokenStorage.RateLimitTier != "" {
			metadata["rate_limit_tier"] = tokenStorage.RateLimitTier
		}
		if len(tokenStorage.DeviceIDs) > 0 {
			metadata[claude.DeviceIDsMetadataKey] = append([]string(nil), tokenStorage.DeviceIDs...)
		}
		fileName := claude.CredentialFileName(
			tokenStorage.Email, tokenStorage.OrganizationUUID, tokenStorage.AccountUUID,
		)
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "claude",
			FileName: fileName,
			Storage:  tokenStorage,
			Metadata: metadata,
		}
		savedPath, errSave := h.saveOAuthTokenRecord(ctx, flowCfg.AuthDir, state, "anthropic", record)
		if errSave != nil {
			log.Errorf("Failed to save authentication tokens: %v", oauthErrorForDiagnostics(ctx, errSave))
			message := "Failed to save authentication tokens"
			if savedPath != "" {
				message = "Credential saved; authentication synchronization did not complete"
			}
			setOAuthSaveError(state, errSave, message)
			return
		}

		log.Infof("Authentication successful! Token saved to %s", savedPath)
		if bundle.APIKey != "" {
			log.Info("API key obtained and saved")
		}
		log.Info("You can now use Claude services through this CLI")
		completeOAuthSession(state)
	}()

	CompleteMutation(c.Request.Context())
	c.JSON(200, gin.H{"status": "ok", "url": authURL, "state": state})
}

func (h *Handler) RequestGeminiCLIToken(c *gin.Context) {
	ctx := context.Background()
	ctx = populateAuthContext(ctx, c)
	flowCfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}
	proxyHTTPClient := util.SetProxy(&flowCfg.SDKConfig, &http.Client{})
	ctx = context.WithValue(ctx, oauth2.HTTPClient, proxyHTTPClient)

	// Optional project ID from query
	projectID := c.Query("project_id")

	log.Info("Initializing Google authentication...")

	// OAuth2 configuration using exported constants from internal/auth/gemini
	conf := &oauth2.Config{
		ClientID:     geminiAuth.ClientID,
		ClientSecret: geminiAuth.ClientSecret,
		RedirectURL:  fmt.Sprintf("http://localhost:%d/oauth2callback", geminiAuth.DefaultCallbackPort),
		Scopes:       geminiAuth.Scopes,
		Endpoint:     google.Endpoint,
	}

	// Build authorization URL and return it immediately
	randomState, errState := misc.GenerateRandomState()
	if errState != nil {
		c.JSON(500, gin.H{"error": "failed to generate state"})
		return
	}
	state := "gem-" + randomState
	authURL := conf.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", "consent"))

	registerOAuthSessionForAuthDir(
		state, "gemini", oauthRequestNonce(c), flowCfg.AuthDir, c.Request.Context(),
	)

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := managementCallbackURL(flowCfg, "/google/callback")
		if errTarget != nil {
			log.WithError(errTarget).Error("failed to compute gemini callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(geminiCallbackPort, "gemini", targetURL); errStart != nil {
			log.WithError(errStart).Error("failed to start gemini callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(geminiCallbackPort, forwarder)
		}

		log.Info("Waiting for authentication callback...")
		resultMap, errWait := waitForOAuthCallback(flowCfg.AuthDir, "gemini", state, 5*time.Minute)
		if errWait != nil {
			if errors.Is(errWait, errOAuthSessionCancelled) {
				return
			}
			log.Errorf("Gemini OAuth callback failed: %v", errWait)
			return
		}
		if errStr := resultMap["error"]; errStr != "" {
			log.Errorf("Authentication failed: %v", oauthErrorForDiagnostics(ctx, errors.New(errStr)))
			setOAuthSessionError(state, "Authentication failed")
			return
		}
		authCode := resultMap["code"]
		if authCode == "" {
			log.Error("Authentication failed: code not found")
			setOAuthSessionError(state, "Authentication failed: code not found")
			return
		}

		// Exchange authorization code for token
		if !oauthSessions.setPhase(state, "gemini", "exchanging") {
			return
		}
		token, err := conf.Exchange(ctx, authCode)
		if err != nil {
			log.Errorf("Failed to exchange token: %v", oauthErrorForDiagnostics(ctx, err))
			setOAuthSessionError(state, "Failed to exchange token")
			return
		}
		log.Info("Gemini OAuth token exchanged")

		requestedProjectID := strings.TrimSpace(projectID)

		// Create token storage (mirrors internal/auth/gemini createTokenStorage)
		authHTTPClient := conf.Client(ctx, token)
		req, errNewRequest := http.NewRequestWithContext(
			ctx, "GET", "https://www.googleapis.com/oauth2/v1/userinfo?alt=json", nil,
		)
		if errNewRequest != nil {
			log.Errorf("Could not get user info: %v", errNewRequest)
			setOAuthSessionError(state, "Could not get user info")
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token.AccessToken))

		resp, errDo := authHTTPClient.Do(req)
		if errDo != nil {
			log.Errorf("Failed to execute request: %v", oauthErrorForDiagnostics(ctx, errDo))
			setOAuthSessionError(state, "Failed to execute request")
			return
		}
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				log.Printf("warn: failed to close response body: %v", errClose)
			}
		}()

		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			log.Errorf(
				"Get user info request failed with status %d: %v", resp.StatusCode,
				oauthErrorForDiagnostics(ctx, errors.New(string(bodyBytes))),
			)
			setOAuthSessionError(
				state,
				fmt.Sprintf("Get user info request failed with status %d", resp.StatusCode),
			)
			return
		}

		email := gjson.GetBytes(bodyBytes, "email").String()
		if email != "" {
			log.Infof("Authenticated user email: %s", email)
		} else {
			log.Warn("Failed to get user email from token")
		}

		// Marshal/unmarshal oauth2.Token to generic map and enrich fields
		var ifToken map[string]any
		jsonData, _ := json.Marshal(token)
		if errUnmarshal := json.Unmarshal(jsonData, &ifToken); errUnmarshal != nil {
			log.Errorf("Failed to unmarshal token: %v", errUnmarshal)
			setOAuthSessionError(state, "Failed to unmarshal token")
			return
		}

		ifToken["token_uri"] = "https://oauth2.googleapis.com/token"
		ifToken["client_id"] = geminiAuth.ClientID
		ifToken["client_secret"] = geminiAuth.ClientSecret
		ifToken["scopes"] = geminiAuth.Scopes
		ifToken["universe_domain"] = "googleapis.com"

		ts := geminiAuth.TokenStorage{
			Token:     ifToken,
			ProjectID: requestedProjectID,
			Email:     email,
			Auto:      requestedProjectID == "",
		}

		var target *oauthReloginTarget
		if options := oauthStartFromContext(ctx); options != nil {
			target = options.target
		}
		if target != nil {
			if !target.identity.matches(oauthAccountIdentity{email: email}) {
				setOAuthSaveError(state, errOAuthAccountMismatch, "Authentication failed")
				return
			}
			if target.projectID == "" {
				setOAuthSessionError(state, "Selected credential has no saved project")
				return
			}
			ts.ProjectID, ts.Auto, ts.Checked = target.projectID, target.autoProject, target.checkedProject
		} else {
			// Initialize authenticated HTTP client via Auth to honor proxy settings
			gemAuth := geminiAuth.NewAuth()
			gemClient, errGetClient := gemAuth.GetAuthenticatedClient(
				ctx, &ts, flowCfg, &geminiAuth.WebLoginOptions{
					NoBrowser: true,
				},
			)
			if errGetClient != nil {
				log.Errorf("failed to get authenticated client: %v", oauthErrorForDiagnostics(ctx, errGetClient))
				setOAuthSessionError(state, "Failed to get authenticated client")
				return
			}
			log.Info("Authentication successful.")

			if strings.EqualFold(requestedProjectID, "ALL") {
				ts.Auto = false
				projects, errAll := onboardAllGeminiProjects(ctx, gemClient, &ts)
				if errAll != nil {
					log.Errorf("Failed to complete Gemini CLI onboarding: %v", oauthErrorForDiagnostics(ctx, errAll))
					setOAuthSessionError(
						state, oauthSessionErrorWithCause(
							"Failed to complete Gemini CLI onboarding", oauthErrorForDiagnostics(ctx, errAll),
						),
					)
					return
				}
				if errVerify := ensureGeminiProjectsEnabled(ctx, gemClient, projects); errVerify != nil {
					log.Errorf("Failed to verify Cloud AI API status: %v", oauthErrorForDiagnostics(ctx, errVerify))
					setOAuthSessionError(
						state, oauthSessionErrorWithCause(
							"Failed to verify Cloud AI API status", oauthErrorForDiagnostics(ctx, errVerify),
						),
					)
					return
				}
				ts.ProjectID = strings.Join(projects, ",")
				ts.Checked = true
			} else if strings.EqualFold(requestedProjectID, "GOOGLE_ONE") {
				ts.Auto = false
				if errSetup := geminiAuth.PerformCLISetup(ctx, gemClient, &ts, "", nil); errSetup != nil {
					log.Errorf("Google One auto-discovery failed: %v", oauthErrorForDiagnostics(ctx, errSetup))
					setOAuthSessionError(
						state, oauthSessionErrorWithCause(
							"Google One auto-discovery failed", oauthErrorForDiagnostics(ctx, errSetup),
						),
					)
					return
				}
				if strings.TrimSpace(ts.ProjectID) == "" {
					log.Error("Google One auto-discovery returned empty project ID")
					setOAuthSessionError(state, "Google One auto-discovery returned empty project ID")
					return
				}
				isChecked, errCheck := geminiAuth.CheckCloudAPIIsEnabled(ctx, gemClient, ts.ProjectID)
				if errCheck != nil {
					log.Errorf("Failed to verify Cloud AI API status: %v", errCheck)
					setOAuthSessionError(
						state, oauthSessionErrorWithCause("Failed to verify Cloud AI API status", errCheck),
					)
					return
				}
				ts.Checked = isChecked
				if !isChecked {
					log.Error("Cloud AI API is not enabled for the auto-discovered project")
					setOAuthSessionError(state, "Cloud AI API not enabled")
					return
				}
			} else {
				if errEnsure := ensureGeminiProjectAndOnboard(
					ctx, gemClient, &ts, requestedProjectID,
				); errEnsure != nil {
					log.Errorf("Failed to complete Gemini CLI onboarding: %v", oauthErrorForDiagnostics(ctx, errEnsure))
					setOAuthSessionError(
						state, oauthSessionErrorWithCause(
							"Failed to complete Gemini CLI onboarding", oauthErrorForDiagnostics(ctx, errEnsure),
						),
					)
					return
				}

				if strings.TrimSpace(ts.ProjectID) == "" {
					log.Error("Onboarding did not return a project ID")
					setOAuthSessionError(state, "Failed to resolve project ID")
					return
				}

				isChecked, errCheck := geminiAuth.CheckCloudAPIIsEnabled(ctx, gemClient, ts.ProjectID)
				if errCheck != nil {
					log.Errorf("Failed to verify Cloud AI API status: %v", errCheck)
					setOAuthSessionError(
						state, oauthSessionErrorWithCause("Failed to verify Cloud AI API status", errCheck),
					)
					return
				}
				ts.Checked = isChecked
				if !isChecked {
					log.Error("Cloud AI API is not enabled for the selected project")
					setOAuthSessionError(state, "Cloud AI API not enabled")
					return
				}
			}

		}

		recordMetadata := map[string]any{
			"email":      ts.Email,
			"project_id": ts.ProjectID,
			"auto":       ts.Auto,
			"checked":    ts.Checked,
		}

		fileName := geminiAuth.CredentialFileName(ts.Email, ts.ProjectID, true)
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "gemini",
			FileName: fileName,
			Storage:  &ts,
			Metadata: recordMetadata,
		}
		savedPath, errSave := h.saveOAuthTokenRecord(ctx, flowCfg.AuthDir, state, "gemini", record)
		if errSave != nil {
			log.Errorf("Failed to save token to file: %v", oauthErrorForDiagnostics(ctx, errSave))
			setOAuthSaveError(state, errSave, "Failed to save token to file")
			return
		}

		completeOAuthSession(state)
		log.Infof("You can now use Gemini CLI services through this CLI; token saved to %s", savedPath)
	}()

	CompleteMutation(c.Request.Context())
	c.JSON(200, gin.H{"status": "ok", "url": authURL, "state": state})
}

func (h *Handler) RequestCodexToken(c *gin.Context) {
	ctx := context.Background()
	ctx = populateAuthContext(ctx, c)
	flowCfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}

	log.Info("Initializing Codex authentication...")

	pkceCodes, state, ok := generatePKCEAndState(c, misc.GenerateRandomState)
	if !ok {
		return
	}

	// Initialize Codex auth service
	openaiAuth := codex.NewAuth(flowCfg)

	// Generate authorization URL
	authURL, err := openaiAuth.GenerateAuthURL(state, pkceCodes)
	if err != nil {
		log.Errorf("Failed to generate authorization URL: %v", oauthErrorForDiagnostics(ctx, err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	forwarder, ok := h.setupOAuthForwarder(c, flowCfg, "codex", codexCallbackPort, "/codex/callback")
	if !ok {
		return
	}

	registerOAuthSessionForAuthDir(
		state, "codex", oauthRequestNonce(c), flowCfg.AuthDir, c.Request.Context(),
	)

	go func() {
		if forwarder != nil {
			defer stopCallbackForwarderInstance(codexCallbackPort, forwarder)
		}

		resultMap, errWait := waitForOAuthCallback(flowCfg.AuthDir, "codex", state, 5*time.Minute)
		if errWait != nil {
			if errors.Is(errWait, errOAuthSessionCancelled) {
				return
			}
			authErr := oauthcommon.NewAuthenticationError(oauthcommon.ErrCallbackTimeout, errWait)
			log.Error(oauthcommon.GetUserFriendlyMessage(authErr))
			setOAuthSessionError(state, "Timeout waiting for OAuth callback")
			return
		}
		if errStr := resultMap["error"]; errStr != "" {
			oauthErr := oauthcommon.NewOAuthError(errStr, "", http.StatusBadRequest)
			log.Error(oauthcommon.GetUserFriendlyMessage(oauthErr))
			setOAuthSessionError(state, "Bad Request")
			return
		}
		if resultMap["state"] != state {
			authErr := oauthcommon.NewAuthenticationError(
				oauthcommon.ErrInvalidState, fmt.Errorf("expected %s, got %s", state, resultMap["state"]),
			)
			setOAuthSessionError(state, "State code error")
			log.Error(oauthcommon.GetUserFriendlyMessage(authErr))
			return
		}
		code := resultMap["code"]

		log.Debug("Authorization code received, exchanging for tokens...")
		// Exchange code for tokens using internal auth service
		if !oauthSessions.setPhase(state, "codex", "exchanging") {
			return
		}
		bundle, errExchange := openaiAuth.ExchangeCodeForTokens(ctx, code, pkceCodes)
		if errExchange != nil {
			authErr := oauthcommon.NewAuthenticationError(oauthcommon.ErrCodeExchangeFailed, errExchange)
			setOAuthSessionError(state, "Failed to exchange authorization code for tokens")
			log.Errorf("Failed to exchange authorization code for tokens: %v", oauthErrorForDiagnostics(ctx, authErr))
			return
		}

		// Extract additional info for filename generation
		claims, _ := codex.ParseJWTToken(bundle.TokenData.IDToken)
		planType := strings.TrimSpace(bundle.TokenData.PlanType)
		hashAccountID := ""
		if claims != nil {
			if claimPlan := strings.TrimSpace(claims.AuthInfo.ChatgptPlanType); claimPlan != "" {
				planType = claimPlan
			}
			if accountID := claims.GetAccountID(); accountID != "" {
				digest := sha256.Sum256([]byte(accountID))
				hashAccountID = hex.EncodeToString(digest[:])[:8]
			}
		}

		if planType == "" {
			planType = codex.DefaultPlanType
		}
		// Create token storage and persist
		tokenStorage := openaiAuth.CreateTokenStorage(bundle)
		tokenStorage.PlanType = planType
		fileName := codex.CredentialFileName(tokenStorage.Email, planType, hashAccountID, true)
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "codex",
			FileName: fileName,
			Storage:  tokenStorage,
			Metadata: map[string]any{
				"email":      tokenStorage.Email,
				"account_id": tokenStorage.AccountID,
				"plan_type":  planType,
			},
			Attributes: map[string]string{"plan_type": planType},
		}
		savedPath, errSave := h.saveOAuthTokenRecord(ctx, flowCfg.AuthDir, state, "codex", record)
		if errSave != nil {
			setOAuthSaveError(state, errSave, "Failed to save authentication tokens")
			log.Errorf("Failed to save authentication tokens: %v", oauthErrorForDiagnostics(ctx, errSave))
			return
		}
		log.Infof("Authentication successful! Token saved to %s", savedPath)
		if bundle.APIKey != "" {
			log.Info("API key obtained and saved")
		}
		log.Info("You can now use Codex services through this CLI")
		completeOAuthSession(state)
	}()

	CompleteMutation(c.Request.Context())
	c.JSON(200, gin.H{"status": "ok", "url": authURL, "state": state})
}

func (h *Handler) RequestAntigravityToken(c *gin.Context) {
	ctx := context.Background()
	ctx = populateAuthContext(ctx, c)
	flowCfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}

	log.Info("Initializing Antigravity authentication...")

	var existing map[string]any
	if options := oauthStartFromContext(ctx); options != nil && options.target != nil {
		current, found := h.authManager.GetByID(options.target.id)
		if !found || current.Generation != options.target.generation {
			rejectMutation(c.Request.Context())
			c.JSON(http.StatusConflict, gin.H{"error": "selected credential changed; start login again"})
			return
		}
		existing = current.Metadata
	}
	authSvc, errLogin := antigravity.NewLogin(flowCfg, existing)
	if errLogin != nil {
		rejectMutation(c.Request.Context())
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": errLogin.Error()})
		return
	}
	state, errState := misc.GenerateRandomState()
	if errState != nil {
		log.Errorf("Failed to generate state parameter: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	redirectURI := fmt.Sprintf("http://localhost:%d/oauth-callback", antigravity.CallbackPort)
	authURL := authSvc.BuildAuthURL(state, redirectURI)

	forwarder, ok := h.setupOAuthForwarder(
		c,
		flowCfg,
		"antigravity",
		antigravity.CallbackPort,
		"/antigravity/callback",
	)
	if !ok {
		return
	}

	registerOAuthSessionForAuthDir(
		state, "antigravity", oauthRequestNonce(c), flowCfg.AuthDir, c.Request.Context(),
	)

	go func() {
		if forwarder != nil {
			defer stopCallbackForwarderInstance(antigravity.CallbackPort, forwarder)
		}

		resultMap, errWait := waitForOAuthCallback(flowCfg.AuthDir, "antigravity", state, 5*time.Minute)
		if errWait != nil {
			if errors.Is(errWait, errOAuthSessionCancelled) {
				return
			}
			log.Error("oauth flow timed out")
			return
		}
		if errStr := strings.TrimSpace(resultMap["error"]); errStr != "" {
			log.Errorf("Authentication failed: %v", oauthErrorForDiagnostics(ctx, errors.New(errStr)))
			setOAuthSessionError(state, "Authentication failed")
			return
		}
		if resultMap["state"] != state {
			log.Errorf("Authentication failed: state mismatch")
			setOAuthSessionError(state, "Authentication failed: state mismatch")
			return
		}
		authCode := strings.TrimSpace(resultMap["code"])
		if authCode == "" {
			log.Error("Authentication failed: code not found")
			setOAuthSessionError(state, "Authentication failed: code not found")
			return
		}

		if !oauthSessions.setPhase(state, "antigravity", "exchanging") {
			return
		}
		loginCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if !setOAuthSessionCancel(state, "antigravity", cancel) {
			return
		}
		tokenResp, errToken := authSvc.ExchangeCodeForTokens(loginCtx, authCode, redirectURI)
		if errToken != nil {
			log.Errorf("Failed to exchange token: %v", oauthErrorForDiagnostics(ctx, errToken))
			setOAuthSessionError(state, antigravity.LoginErrorMessage(errToken))
			return
		}

		accessToken := strings.TrimSpace(tokenResp.AccessToken)
		if accessToken == "" {
			log.Error("antigravity: token exchange returned empty access token")
			setOAuthSessionError(state, "Failed to exchange token")
			return
		}

		if !oauthSessions.setPhase(state, "antigravity", "authorized") {
			return
		}
		email, errInfo := authSvc.FetchUserInfo(loginCtx, accessToken)
		if errInfo != nil {
			log.Errorf("Failed to fetch user info: %v", oauthErrorForDiagnostics(ctx, errInfo))
			setOAuthSessionError(state, "Failed to fetch user info")
			return
		}
		email = strings.TrimSpace(email)
		if email == "" {
			log.Error("antigravity: user info returned empty email")
			setOAuthSessionError(state, "Failed to fetch user info")
			return
		}

		projectID := ""
		if options := oauthStartFromContext(ctx); options != nil && options.target != nil {
			if !options.target.identity.matches(oauthAccountIdentity{email: email}) {
				setOAuthSaveError(state, errOAuthAccountMismatch, "Authentication failed")
				return
			}
			projectID = strings.TrimSpace(options.target.projectID)
		}
		if projectID == "" {
			fetchedProjectID, errProject := authSvc.FetchProjectID(loginCtx, accessToken)
			if errProject != nil {
				log.Errorf("antigravity: failed to fetch project ID: %v", oauthErrorForDiagnostics(ctx, errProject))
				setOAuthSessionError(state, "Failed to fetch project ID")
				return
			}
			projectID = strings.TrimSpace(fetchedProjectID)
			log.Infof("antigravity: obtained project ID %s", util.HideAPIKey(projectID))
		}
		if strings.TrimSpace(projectID) == "" {
			log.Error("antigravity: project ID discovery returned empty project")
			setOAuthSessionError(state, "Failed to fetch project ID")
			return
		}

		metadata := antigravity.BuildMetadata(tokenResp, email, projectID)

		fileName := antigravity.CredentialFileName(email)
		label := strings.TrimSpace(email)
		if label == "" {
			label = "antigravity"
		}

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "antigravity",
			FileName: fileName,
			Label:    label,
			Metadata: metadata,
		}
		savedPath, errSave := h.saveOAuthTokenRecord(ctx, flowCfg.AuthDir, state, "antigravity", record)
		if errSave != nil {
			log.Errorf("Failed to save token to file: %v", oauthErrorForDiagnostics(ctx, errSave))
			message := "Authorization granted; check credential storage and sign in again"
			if savedPath != "" {
				message = "Credential saved; authentication synchronization did not complete"
			}
			setOAuthSaveError(state, errSave, message)
			return
		}

		completeOAuthSession(state)
		log.Infof("Authentication successful! Token saved to %s", savedPath)
		if projectID != "" {
			log.Infof("Using GCP project: %s", util.HideAPIKey(projectID))
		}
		log.Info("You can now use Antigravity services through this CLI")
	}()

	CompleteMutation(c.Request.Context())
	c.JSON(200, gin.H{"status": "ok", "url": authURL, "state": state})
}

func (h *Handler) RequestQwenToken(c *gin.Context) {
	ctx := context.Background()
	ctx = populateAuthContext(ctx, c)
	flowCfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}

	log.Info("Initializing Qwen authentication...")

	randomState, errState := misc.GenerateRandomState()
	if errState != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create authentication session"})
		return
	}
	state := "qwe-" + randomState
	// Initialize Qwen auth service
	qwenAuth := qwen.NewAuth(flowCfg)

	// Generate authorization URL
	deviceFlow, err := qwenAuth.InitiateDeviceFlow(ctx)
	if err != nil {
		log.Errorf("Failed to generate authorization URL: %v", oauthErrorForDiagnostics(ctx, err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}
	authURL := deviceFlow.VerificationURIComplete

	registerOAuthSessionForAuthDir(
		state, "qwen", oauthRequestNonce(c), flowCfg.AuthDir, c.Request.Context(),
	)
	pollCtx, cancelPoll := context.WithCancel(ctx)
	if !setOAuthSessionCancel(state, "qwen", cancelPoll) {
		c.JSON(http.StatusConflict, gin.H{"error": "oauth session is no longer pending"})
		return
	}

	go func() {
		defer cancelPoll()
		log.Info("Waiting for authentication...")
		if !oauthSessions.setPhase(state, "qwen", "exchanging") {
			return
		}
		tokenData, errPollForToken := qwenAuth.PollForToken(
			pollCtx, deviceFlow.DeviceCode, deviceFlow.CodeVerifier,
		)
		if handleQwenPollError(state, oauthErrorForDiagnostics(pollCtx, errPollForToken)) {
			return
		}

		// Create token storage
		tokenStorage := qwenAuth.CreateTokenStorage(tokenData)

		tokenStorage.Email = fmt.Sprintf("%d", time.Now().UnixMilli())
		record := &coreauth.Auth{
			ID:       fmt.Sprintf("qwen-%s.json", tokenStorage.Email),
			Provider: "qwen",
			FileName: fmt.Sprintf("qwen-%s.json", tokenStorage.Email),
			Storage:  tokenStorage,
			Metadata: map[string]any{"email": tokenStorage.Email},
		}
		savedPath, errSave := h.saveOAuthTokenRecord(ctx, flowCfg.AuthDir, state, "qwen", record)
		if handleQwenSaveError(state, errSave) {
			return
		}

		log.Infof("Authentication successful! Token saved to %s", savedPath)
		log.Info("You can now use Qwen services through this CLI")
		completeOAuthSession(state)
	}()

	CompleteMutation(c.Request.Context())
	c.JSON(200, gin.H{"status": "ok", "url": authURL, "state": state})
}

func handleQwenPollError(state string, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	if !setPendingOAuthSessionError(state, "qwen", "Authentication failed") {
		return true
	}
	log.Errorf("Authentication failed: %v", err)
	return true
}

func handleQwenSaveError(state string, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errOAuthSessionNotPending) {
		return true
	}
	log.Errorf("Failed to save authentication tokens: %v", err)
	setOAuthSaveError(state, err, "Failed to save authentication tokens")
	return true
}

func (h *Handler) RequestKimiToken(c *gin.Context) {
	domain := strings.TrimSpace(c.Query("domain"))
	if domain == "" {
		domain = strings.TrimSpace(c.Query("channel"))
	}
	domain = normalizeKimiOAuthDomain(domain)
	if domain == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported Kimi domain"})
		return
	}
	h.requestKimiTokenWithDomain(c, domain)
}

func normalizeKimiOAuthDomain(domain string) string {
	switch strings.ToLower(strings.TrimSpace(domain)) {
	case "", kimi.DefaultDomain, "kimi", "com":
		return kimi.DefaultDomain
	case kimi.AIDomain, "kimi-ai", "ai":
		return kimi.AIDomain
	default:
		return ""
	}
}

func (h *Handler) RequestKimiAIToken(c *gin.Context) {
	h.requestKimiTokenWithDomain(c, kimi.AIDomain)
}

func (h *Handler) requestKimiTokenWithDomain(c *gin.Context, domain string) {
	ctx := populateAuthContext(context.Background(), c)
	flowCfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}

	provider := "kimi"
	statePrefix := "kmi-"
	if kimi.IsKimiAIDomain(domain) {
		provider = "kimi-ai"
		statePrefix = "kmi-ai-"
	}
	stateValue, err := misc.GenerateRandomState()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create authentication session"})
		return
	}
	state := statePrefix + stateValue
	kimiAuth := kimi.NewAuthWithDomain(flowCfg, domain)
	deviceFlow, err := kimiAuth.StartDeviceFlow(ctx)
	if err != nil {
		log.WithError(oauthErrorForDiagnostics(ctx, err)).Warnf("%s device authorization could not start", provider)
		c.JSON(http.StatusBadGateway, gin.H{"error": "device authorization could not start"})
		return
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(deviceFlow.VerificationURI)
	}

	registerOAuthSessionForAuthDir(
		state, provider, oauthRequestNonce(c), flowCfg.AuthDir, c.Request.Context(),
	)
	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		if !setOAuthSessionCancel(state, provider, cancelPoll) {
			return
		}
		if !oauthSessions.setPhase(state, provider, "exchanging") {
			return
		}
		authBundle, err := kimiAuth.WaitForAuthorization(pollCtx, deviceFlow)
		if err != nil {
			if isOAuthSessionPending(state, provider) {
				log.WithError(oauthErrorForDiagnostics(pollCtx, err)).Warnf(
					"%s device authorization did not complete", provider,
				)
				setPendingOAuthSessionError(
					state,
					provider,
					oauthSessionErrorWithCause("Authentication failed", oauthErrorForDiagnostics(pollCtx, err)),
				)
			}
			return
		}
		record, err := sdkAuth.KimiRecordFromBundle(kimiAuth, authBundle)
		if err != nil {
			log.WithError(err).Warnf("%s device authorization did not yield a credential", provider)
			setPendingOAuthSessionError(state, provider, "Authentication failed")
			return
		}
		if _, err = h.saveOAuthTokenRecord(pollCtx, flowCfg.AuthDir, state, provider, record); err != nil {
			if !errors.Is(err, errOAuthSessionNotPending) {
				log.WithError(oauthErrorForDiagnostics(pollCtx, err)).Warnf(
					"%s credential could not be saved", provider,
				)
				setOAuthSaveError(state, err, "Failed to save authentication tokens")
			}
			return
		}
		completeOAuthSession(state)
	}()

	CompleteMutation(c.Request.Context())
	c.JSON(
		http.StatusOK, gin.H{
			"status":                    "ok",
			"url":                       authURL,
			"state":                     state,
			"flow":                      "device",
			"user_code":                 strings.TrimSpace(deviceFlow.UserCode),
			"verification_uri":          strings.TrimSpace(deviceFlow.VerificationURI),
			"verification_uri_complete": strings.TrimSpace(deviceFlow.VerificationURIComplete),
			"expires_in":                deviceFlow.ExpiresIn,
			"interval":                  deviceFlow.Interval,
		},
	)
}

func (h *Handler) RequestIFlowToken(c *gin.Context) {
	ctx := context.Background()
	ctx = populateAuthContext(ctx, c)
	flowCfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}

	log.Info("Initializing iFlow authentication...")

	randomState, errState := misc.GenerateRandomState()
	if errState != nil {
		c.JSON(500, gin.H{"error": "failed to generate state"})
		return
	}
	state := "ifl-" + randomState
	authSvc := iflowauth.NewAuth(flowCfg)
	authURL, redirectURI := authSvc.AuthorizationURL(state, iflowauth.CallbackPort)

	forwarder, ok := h.setupOAuthForwarder(c, flowCfg, "iflow", iflowauth.CallbackPort, "/iflow/callback")
	if !ok {
		return
	}

	registerOAuthSessionForAuthDir(
		state, "iflow", oauthRequestNonce(c), flowCfg.AuthDir, c.Request.Context(),
	)

	go func() {
		if forwarder != nil {
			defer stopCallbackForwarderInstance(iflowauth.CallbackPort, forwarder)
		}
		log.Info("Waiting for authentication...")

		resultMap, errWait := waitForOAuthCallback(flowCfg.AuthDir, "iflow", state, 5*time.Minute)
		if errWait != nil {
			if errors.Is(errWait, errOAuthSessionCancelled) {
				return
			}
			setOAuthSessionError(state, "Authentication failed")
			log.Error("Authentication failed: timeout waiting for callback")
			return
		}

		if errStr := strings.TrimSpace(resultMap["error"]); errStr != "" {
			setOAuthSessionError(state, "Authentication failed")
			log.Errorf("Authentication failed: %v", oauthErrorForDiagnostics(ctx, errors.New(errStr)))
			return
		}
		if resultState := strings.TrimSpace(resultMap["state"]); resultState != state {
			setOAuthSessionError(state, "Authentication failed")
			log.Error("Authentication failed: state mismatch")
			return
		}

		code := strings.TrimSpace(resultMap["code"])
		if code == "" {
			setOAuthSessionError(state, "Authentication failed")
			log.Error("Authentication failed: code missing")
			return
		}

		if !oauthSessions.setPhase(state, "iflow", "exchanging") {
			return
		}
		tokenData, errExchange := authSvc.ExchangeCodeForTokens(ctx, code, redirectURI)
		if errExchange != nil {
			setOAuthSessionError(state, "Authentication failed")
			log.Errorf("Authentication failed: %v", oauthErrorForDiagnostics(ctx, errExchange))
			return
		}

		tokenStorage := authSvc.CreateTokenStorage(tokenData)
		identifier := strings.TrimSpace(tokenStorage.Email)
		if identifier == "" {
			identifier = fmt.Sprintf("%d", time.Now().UnixMilli())
			tokenStorage.Email = identifier
		}
		record := &coreauth.Auth{
			ID:       fmt.Sprintf("iflow-%s.json", identifier),
			Provider: "iflow",
			FileName: fmt.Sprintf("iflow-%s.json", identifier),
			Storage:  tokenStorage,
			Metadata: map[string]any{
				"email": identifier, "api_key": tokenStorage.APIKey, "auth_kind": coreauth.AuthKindOAuth,
			},
			Attributes: map[string]string{"api_key": tokenStorage.APIKey, "auth_kind": coreauth.AuthKindOAuth},
		}

		savedPath, errSave := h.saveOAuthTokenRecord(ctx, flowCfg.AuthDir, state, "iflow", record)
		if errSave != nil {
			setOAuthSaveError(state, errSave, "Failed to save authentication tokens")
			log.Errorf("Failed to save authentication tokens: %v", oauthErrorForDiagnostics(ctx, errSave))
			return
		}

		log.Infof("Authentication successful! Token saved to %s", savedPath)
		if tokenStorage.APIKey != "" {
			log.Info("API key obtained and saved")
		}
		log.Info("You can now use iFlow services through this CLI")
		completeOAuthSession(state)
	}()

	CompleteMutation(c.Request.Context())
	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": authURL, "state": state})
}

func (h *Handler) RequestIFlowCookieToken(c *gin.Context) {
	ctx := context.WithoutCancel(c.Request.Context())
	flowCfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}

	var payload struct {
		Cookie string `json:"cookie"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil {
		rejectMutation(c.Request.Context())
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "cookie is required"})
		return
	}

	cookieValue := strings.TrimSpace(payload.Cookie)

	if cookieValue == "" {
		rejectMutation(c.Request.Context())
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "cookie is required"})
		return
	}

	cookieValue, errNormalize := iflowauth.NormalizeCookie(cookieValue)
	if errNormalize != nil {
		rejectMutation(c.Request.Context())
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": errNormalize.Error()})
		return
	}

	// Check for duplicate BXAuth before authentication
	bxAuth := iflowauth.ExtractBXAuth(cookieValue)
	if existingFile, err := iflowauth.CheckDuplicateBXAuth(flowCfg.AuthDir, bxAuth); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "error": "failed to check duplicate"})
		return
	} else if existingFile != "" {
		existingFileName := filepath.Base(existingFile)
		rejectMutation(c.Request.Context())
		c.JSON(
			http.StatusConflict,
			gin.H{"status": "error", "error": "duplicate BXAuth found", "existing_file": existingFileName},
		)
		return
	}

	authSvc := iflowauth.NewAuth(flowCfg)
	tokenData, errAuth := authSvc.AuthenticateWithCookie(ctx, cookieValue)
	if errAuth != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": errAuth.Error()})
		return
	}

	tokenData.Cookie = cookieValue

	tokenStorage := authSvc.CreateCookieTokenStorage(tokenData)
	email := strings.TrimSpace(tokenStorage.Email)
	if email == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "failed to extract email from token"})
		return
	}

	fileName := iflowauth.SanitizeIFlowFileName(email)
	if fileName == "" {
		fileName = fmt.Sprintf("iflow-%d", time.Now().UnixMilli())
	} else {
		fileName = fmt.Sprintf("iflow-%s", fileName)
	}

	tokenStorage.Email = email
	timestamp := time.Now().Unix()

	record := &coreauth.Auth{
		ID:       fmt.Sprintf("%s-%d.json", fileName, timestamp),
		Provider: "iflow",
		FileName: fmt.Sprintf("%s-%d.json", fileName, timestamp),
		Storage:  tokenStorage,
		Metadata: map[string]any{
			"email":        email,
			"api_key":      tokenStorage.APIKey,
			"expired":      tokenStorage.Expire,
			"cookie":       tokenStorage.Cookie,
			"type":         tokenStorage.Type,
			"last_refresh": tokenStorage.LastRefresh,
		},
		Attributes: map[string]string{
			"api_key": tokenStorage.APIKey,
		},
	}

	savedPath, errSave := h.saveTokenRecord(ctx, flowCfg.AuthDir, record)
	if errSave != nil {
		c.JSON(
			http.StatusInternalServerError,
			gin.H{"status": "error", "error": "failed to save authentication tokens"},
		)
		return
	}

	if savedPath != "" {
		CompleteMutation(ctx)
	}
	log.Infof("iFlow cookie authentication successful. Token saved to %s", savedPath)
	c.JSON(
		http.StatusOK, gin.H{
			"status":     "ok",
			"saved_path": savedPath,
			"email":      email,
			"expired":    tokenStorage.Expire,
			"type":       tokenStorage.Type,
		},
	)
}

func ensureGeminiProjectAndOnboard(
	ctx context.Context,
	httpClient *http.Client,
	storage *geminiAuth.TokenStorage,
	requestedProject string,
) error {
	if storage == nil {
		return fmt.Errorf("gemini storage is nil")
	}

	trimmedRequest := strings.TrimSpace(requestedProject)
	if trimmedRequest == "" {
		projects, errProjects := geminiAuth.FetchGCPProjects(ctx, httpClient)
		if errProjects != nil {
			return fmt.Errorf("fetch project list: %w", errProjects)
		}
		if len(projects) == 0 {
			return fmt.Errorf("no Google Cloud projects available for this account")
		}
		trimmedRequest = strings.TrimSpace(projects[0].ProjectID)
		if trimmedRequest == "" {
			return fmt.Errorf("resolved project id is empty")
		}
		storage.Auto = true
	} else {
		storage.Auto = false
	}

	if err := geminiAuth.PerformCLISetup(ctx, httpClient, storage, trimmedRequest, nil); err != nil {
		return err
	}

	if strings.TrimSpace(storage.ProjectID) == "" {
		storage.ProjectID = trimmedRequest
	}

	return nil
}

func onboardAllGeminiProjects(
	ctx context.Context,
	httpClient *http.Client,
	storage *geminiAuth.TokenStorage,
) ([]string, error) {
	projects, errProjects := geminiAuth.FetchGCPProjects(ctx, httpClient)
	if errProjects != nil {
		return nil, fmt.Errorf("fetch project list: %w", errProjects)
	}
	if len(projects) == 0 {
		return nil, fmt.Errorf("no Google Cloud projects available for this account")
	}
	activated := make([]string, 0, len(projects))
	seen := make(map[string]struct{}, len(projects))
	for _, project := range projects {
		candidate := strings.TrimSpace(project.ProjectID)
		if candidate == "" {
			continue
		}
		if _, dup := seen[candidate]; dup {
			continue
		}
		if err := geminiAuth.PerformCLISetup(ctx, httpClient, storage, candidate, nil); err != nil {
			return nil, fmt.Errorf("onboard project %s: %w", candidate, err)
		}
		finalID := strings.TrimSpace(storage.ProjectID)
		if finalID == "" {
			finalID = candidate
		}
		activated = append(activated, finalID)
		seen[candidate] = struct{}{}
	}
	if len(activated) == 0 {
		return nil, fmt.Errorf("no Google Cloud projects available for this account")
	}
	return activated, nil
}

func ensureGeminiProjectsEnabled(ctx context.Context, httpClient *http.Client, projectIDs []string) error {
	for _, pid := range projectIDs {
		trimmed := strings.TrimSpace(pid)
		if trimmed == "" {
			continue
		}
		isChecked, errCheck := geminiAuth.CheckCloudAPIIsEnabled(ctx, httpClient, trimmed)
		if errCheck != nil {
			return fmt.Errorf("project %s: %w", trimmed, errCheck)
		}
		if !isChecked {
			return fmt.Errorf("project %s: Cloud AI API not enabled", trimmed)
		}
	}
	return nil
}

func (h *Handler) GetAuthStatus(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "state is required"})
		return
	}
	if err := validateOAuthState(state); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}

	session, ok := getOAuthSessionIntegrationDetails(state)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"status": "error", "phase": "expired", "error": "unknown or expired state"})
		return
	}
	if ok, status := session.authorizeManagementRequest(c); !ok {
		c.JSON(status, gin.H{"status": "error", "phase": "error", "error": "oauth initiator does not match"})
		return
	}
	payload := gin.H{"status": "wait", "phase": oauthSessionPhase(session)}
	switch {
	case session.Completed:
		payload["status"] = "ok"
	case session.Status != "":
		payload = gin.H{"status": "error", "phase": "error", "error": session.Status}
	case session.Source == oauthSessionSourcePlugin && session.Message != "":
		payload["message"] = session.Message
	}
	if session.Authorized {
		payload["authorized"] = true
	}
	if session.Saved {
		payload["saved"], payload["adopted"] = true, false
	}
	if receipt := session.Receipt; receipt.AuthID != "" && (session.Completed || session.Status != "") {
		if session.Completed && receipt.digest != "" && h.authManager != nil {
			if current, found := h.authManager.GetByID(receipt.AuthID); found && !isRuntimeOnlyAuth(current) &&
				current.Attributes[coreauth.PersistedSHA256Attribute] == receipt.digest &&
				current.FileName == receipt.Name && current.EnsureIndex() == receipt.AuthIndex &&
				normalizeAuthProvider(current.Provider) == normalizeAuthProvider(session.Provider) {
				receipt.Generation = current.Generation
			}
		}
		payload["credential"] = receipt
		payload["saved"] = true
		payload["adopted"] = session.Completed && receipt.Generation != 0
	}
	c.JSON(http.StatusOK, payload)
}

func (h *Handler) CancelAuthSession(c *gin.Context) {
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		rejectMutation(c.Request.Context())
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "state is required"})
		return
	}
	if err := validateOAuthState(state); err != nil {
		rejectMutation(c.Request.Context())
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}
	cancelled := false
	if session, exists := oauthSessions.get(state); exists {
		if ok, status := session.authorizeManagementRequest(c); !ok {
			rejectMutation(c.Request.Context())
			c.JSON(status, gin.H{"status": "error", "error": "oauth initiator does not match"})
			return
		}
		cancelled = oauthSessions.cancel(state, session.CreatedAt)
	}
	if cancelled {
		RecordMutationEffect(c.Request.Context(), "task.runtime_applied", "task")
		CompleteMutation(c.Request.Context())
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "cancelled": cancelled})
}

func (h *Handler) RequestXAIToken(c *gin.Context) {
	ctx := context.Background()
	ctx = populateAuthContext(ctx, c)
	flowCfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}

	log.Info("Initializing xAI authentication...")

	randomState, errState := misc.GenerateRandomState()
	if errState != nil {
		log.Errorf("Failed to generate state parameter: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	state := "xai-" + randomState

	authSvc := xaiauth.NewXAIAuth(flowCfg)
	deviceFlow, errStartDeviceFlow := authSvc.StartDeviceFlow(ctx)
	if errStartDeviceFlow != nil {
		log.Errorf("Failed to start xAI device flow: %v", oauthErrorForDiagnostics(ctx, errStartDeviceFlow))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(deviceFlow.VerificationURI)
	}

	registerOAuthSessionForAuthDir(
		state, "xai", oauthRequestNonce(c), flowCfg.AuthDir, c.Request.Context(),
	)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		if !setOAuthSessionCancel(state, "xai", cancelPoll) {
			return
		}

		log.Info("Waiting for xAI authentication...")
		if !oauthSessions.setPhase(state, "xai", "exchanging") {
			return
		}
		bundle, errWaitForAuthorization := authSvc.WaitForAuthorization(pollCtx, deviceFlow)
		if errWaitForAuthorization != nil {
			if !isOAuthSessionPending(state, "xai") {
				return
			}
			log.Errorf("xAI authentication failed: %v", oauthErrorForDiagnostics(ctx, errWaitForAuthorization))
			setOAuthSessionError(
				state,
				oauthSessionErrorWithCause(
					"Authentication failed", oauthErrorForDiagnostics(pollCtx, errWaitForAuthorization),
				),
			)
			return
		}

		record, errRecord := authSvc.CreateLoginRecord(bundle)
		if errRecord != nil {
			log.Error(errRecord)
			setOAuthSessionError(state, "Failed to exchange token")
			return
		}
		savedPath, errSave := h.saveOAuthTokenRecord(ctx, flowCfg.AuthDir, state, "xai", record)
		if errSave != nil {
			if errors.Is(errSave, errOAuthSessionNotPending) {
				return
			}
			log.Errorf("Failed to save xAI token to file: %v", oauthErrorForDiagnostics(ctx, errSave))
			setOAuthSaveError(state, errSave, "Failed to save token to file")
			return
		}

		completeOAuthSession(state)
		log.Infof("Authentication successful! Token saved to %s", savedPath)
		log.Info("You can now use xAI services through this CLI")
	}()

	expiresIn := deviceFlow.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = int(xaiauth.MaxPollDuration / time.Second)
	}
	CompleteMutation(c.Request.Context())
	c.JSON(
		http.StatusOK, gin.H{
			"status":                    "ok",
			"url":                       authURL,
			"state":                     state,
			"flow":                      "device",
			"user_code":                 strings.TrimSpace(deviceFlow.UserCode),
			"verification_uri":          strings.TrimSpace(deviceFlow.VerificationURI),
			"verification_uri_complete": strings.TrimSpace(deviceFlow.VerificationURIComplete),
			"expires_in":                expiresIn,
			"interval":                  deviceFlow.Interval,
		},
	)
}

// populateAuthContext extracts request info and adds it to the context
func populateAuthContext(ctx context.Context, c *gin.Context) context.Context {
	if options := oauthStartFromContext(c.Request.Context()); options != nil {
		ctx = context.WithValue(ctx, oauthStartContextKey{}, options)
	}
	query := c.Request.URL.Query()
	query.Del("nonce")
	headers := c.Request.Header.Clone()
	headers.Del(oauthNonceHeader)
	info := &coreauth.RequestInfo{Query: query, Headers: headers}
	return coreauth.WithRequestInfo(ctx, info)
}
