package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/kimi"
	xaiauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/xai"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginhost"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginstore"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	"github.com/gin-gonic/gin"
)

var oauthTargetedProviders = []string{
	"anthropic", "antigravity", "codex", "copilot", "devin", "gemini", "google-ultra", "iflow", "meta", "xai",
}

func oauthTargetedProviderNames(copilotAvailable, googleUltraAvailable bool) []string {
	providers := make([]string, 0, len(oauthTargetedProviders))
	for _, provider := range oauthTargetedProviders {
		if provider == "copilot" && !copilotAvailable || provider == "google-ultra" && !googleUltraAvailable {
			continue
		}
		providers = append(providers, normalizeAuthProvider(provider))
	}
	return providers
}

var errOAuthAccountMismatch = errors.New("authorized account does not match selected credential")

type oauthStartContextKey struct{}

type oauthStartOptions struct {
	nonce    string
	proxyURL *string
	target   *oauthReloginTarget
}

type oauthReloginTarget struct {
	id, name, path, realPath, digest string
	proxyURL                         string
	generation                       uint64
	identity                         oauthAccountIdentity
	projectID                        string
	autoProject                      bool
	checkedProject                   bool
}

type oauthAccountIdentity struct {
	principal string
	tenant    string
	email     string
}

func oauthStartFromContext(ctx context.Context) *oauthStartOptions {
	if ctx == nil {
		return nil
	}
	options, _ := ctx.Value(oauthStartContextKey{}).(*oauthStartOptions)
	return options
}

// StartOAuth starts a built-in or plugin login using the requested proxy and optional target.
func (h *Handler) StartOAuth(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	fail := func(status int, message string) {
		rejectMutation(c.Request.Context())
		c.JSON(status, gin.H{"error": message})
	}
	query := c.Request.URL.Query()
	if query.Has("proxy_url") || query.Has("proxy-url") {
		fail(http.StatusBadRequest, "supply the login proxy only in the request body")
		return
	}
	var request struct {
		Provider  string          `json:"provider"`
		PluginID  json.RawMessage `json:"plugin_id"`
		Nonce     string          `json:"nonce"`
		Name      *string         `json:"name"`
		AuthIndex *string         `json:"auth_index"`
		Domain    *string         `json:"domain"`
		ProxyURL  json.RawMessage `json:"proxy_url"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		if _, oversized := errors.AsType[*http.MaxBytesError](err); oversized {
			fail(http.StatusRequestEntityTooLarge, "OAuth request body is too large")
			return
		}
		fail(http.StatusBadRequest, "invalid OAuth request body")
		return
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		fail(http.StatusBadRequest, "invalid OAuth request body")
		return
	}
	nonce := strings.TrimSpace(request.Nonce)
	if nonce == "" || len(request.Nonce) > maxOAuthNonceLength {
		fail(http.StatusBadRequest, "oauth initiator credential is required")
		return
	}
	var pluginID string
	if request.PluginID != nil {
		if err := json.Unmarshal(request.PluginID, &pluginID); err != nil {
			fail(http.StatusBadRequest, "invalid OAuth plugin id")
			return
		}
		pluginID = pluginstore.CanonicalPluginID(pluginID)
		if !pluginhost.ValidatePluginID(pluginID) {
			fail(http.StatusBadRequest, "invalid OAuth plugin id")
			return
		}
	}
	requestedProvider := request.Provider
	if pluginID == "" && strings.EqualFold(strings.TrimSpace(requestedProvider), "gemini-cli") {
		requestedProvider = "gemini"
	}
	provider, err := normalizeOAuthProvider(requestedProvider)
	var plugin pluginOAuthHost
	if err != nil || pluginID != "" {
		provider, err = normalizePluginOAuthProvider(request.Provider)
		plugin = h.pluginOAuthHost()
		if err != nil {
			fail(http.StatusBadRequest, "unsupported OAuth provider")
			return
		}
		if pluginID != "" {
			if _, supported := plugin.(pluginOAuthRouteHost); !supported {
				fail(http.StatusConflict, "selected OAuth plugin is unavailable")
				return
			}
		} else if plugin == nil || !plugin.HasAuthProvider(provider) {
			fail(http.StatusBadRequest, "unsupported OAuth provider")
			return
		}
	}
	if plugin == nil && provider == "copilot" && !sdkAuth.CopilotOAuthAvailable() {
		fail(http.StatusServiceUnavailable, "Copilot OAuth is not configured")
		return
	}
	kimiDomain := kimi.DefaultDomain
	if provider == "kimi-ai" {
		kimiDomain = kimi.AIDomain
	}
	if request.Domain != nil {
		if plugin != nil || provider != "kimi" && provider != "kimi-ai" {
			fail(http.StatusBadRequest, "domain is supported only for Kimi OAuth")
			return
		}
		kimiDomain = normalizeKimiOAuthDomain(*request.Domain)
		if kimiDomain == "" || provider == "kimi-ai" && kimiDomain != kimi.AIDomain {
			fail(http.StatusBadRequest, "unsupported Kimi domain")
			return
		}
		if kimiDomain == kimi.AIDomain {
			provider = "kimi-ai"
		}
	}
	proofs := c.Request.Header.Values(oauthNonceHeader)
	if len(proofs) > 1 || len(proofs) == 1 && strings.TrimSpace(proofs[0]) != nonce {
		fail(http.StatusBadRequest, "conflicting OAuth initiator credentials")
		return
	}
	setManagementMutationTarget(c, "provider", provider)
	options := &oauthStartOptions{nonce: nonce}
	if request.ProxyURL != nil {
		var proxyURL string
		if bytes.Equal(request.ProxyURL, []byte("null")) || json.Unmarshal(request.ProxyURL, &proxyURL) != nil {
			fail(http.StatusBadRequest, "proxy_url must be a string")
			return
		}
		proxyURL = strings.TrimSpace(proxyURL)
		if !validOAuthProxy(proxyURL) {
			fail(http.StatusBadRequest, "invalid login proxy URL")
			return
		}
		options.proxyURL = &proxyURL
	}
	if request.Name != nil || request.AuthIndex != nil {
		if plugin != nil || !slices.Contains(oauthTargetedProviders, provider) {
			fail(http.StatusUnprocessableEntity, "this provider does not identify the account for targeted login")
			return
		}
		if request.Name != nil && strings.TrimSpace(*request.Name) == "" ||
			request.AuthIndex != nil && strings.TrimSpace(*request.AuthIndex) == "" {
			fail(http.StatusBadRequest, "credential name and index must not be empty when provided")
			return
		}
		target, index := h.resolveOAuthReloginTarget(provider, request.Name, request.AuthIndex)
		if target == nil {
			fail(
				http.StatusConflict,
				"selected credential is unavailable or cannot be verified; reload and select it again",
			)
			return
		}
		options.target = target
		setManagementMutationTarget(c, "auth_index", index)
	}

	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), oauthStartContextKey{}, options))
	if plugin != nil {
		if !h.startPluginOAuth(c, provider, plugin, pluginID) {
			if pluginID != "" {
				fail(http.StatusConflict, "selected OAuth plugin or entry is unavailable")
			} else {
				fail(http.StatusServiceUnavailable, "authentication provider unavailable")
			}
		}
		return
	}
	switch provider {
	case "anthropic":
		h.RequestAnthropicToken(c)
	case "antigravity":
		h.RequestAntigravityToken(c)
	case "codex":
		h.RequestCodexToken(c)
	case "copilot":
		h.RequestCopilotToken(c)
	case "devin":
		h.RequestDevinToken(c)
	case "gemini":
		h.RequestGeminiCLIToken(c)
	case "google-ultra":
		h.RequestGoogleUltraToken(c)
	case "iflow":
		h.RequestIFlowToken(c)
	case "kimi", "kimi-ai":
		h.requestKimiTokenWithDomain(c, kimiDomain)
	case "meta":
		h.RequestMetaToken(c)
	case "qwen":
		h.RequestQwenToken(c)
	case "xai":
		h.RequestXAIToken(c)
	}
}

func validOAuthProxy(raw string) bool {
	setting, err := proxyutil.Parse(raw)
	if err != nil {
		return false
	}
	return setting.Mode != proxyutil.ModeProxy || proxyutil.ValidRequestProxy(raw) &&
		(setting.URL.Path == "" || setting.URL.Path == "/") && setting.URL.RawQuery == "" && setting.URL.Fragment == ""
}

func (options *oauthStartOptions) effectiveProxy(global string) string {
	if options.proxyURL != nil {
		if *options.proxyURL != "" {
			return *options.proxyURL
		}
	} else if options.target != nil && options.target.proxyURL != "" {
		return options.target.proxyURL
	}
	return global
}

func (h *Handler) resolveOAuthReloginTarget(provider string, name, index *string) (*oauthReloginTarget, string) {
	if h.authManager == nil {
		return nil, ""
	}
	var auth *coreauth.Auth
	if index != nil {
		expectedName := ""
		if name != nil {
			expectedName = *name
		}
		auth, _ = h.lookupAuthFile(expectedName, *index)
	} else {
		for _, candidate := range h.authManager.List() {
			if matchesAuthFileLookup(candidate, *name, "") {
				if auth != nil {
					return nil, ""
				}
				auth = candidate
			}
		}
	}
	if auth == nil || auth.Generation == 0 || normalizeAuthProvider(auth.Provider) != normalizeAuthProvider(provider) ||
		isRuntimeOnlyAuth(auth) || coreauth.IsPluginVirtualAuth(auth) || auth.AuthKind() != coreauth.AuthKindOAuth {
		return nil, ""
	}
	identity := oauthIdentityForAuth(provider, auth)
	digest := auth.Attributes[coreauth.PersistedSHA256Attribute]
	if identity.principal == "" && identity.email == "" || digest == "" {
		return nil, ""
	}
	if provider == "codex" && identity.tenant == "" || provider == "copilot" && identity.principal == "" {
		return nil, ""
	}
	authDir := h.authDirSnapshot()
	path := auth.Attributes[coreauth.AttributePath]
	realPath, ok := oauthReloginPath(authDir, path, auth.ID)
	if !ok {
		return nil, ""
	}
	autoProject, _ := authMetadataBool(auth, "auto")
	checkedProject, _ := authMetadataBool(auth, "checked")
	return &oauthReloginTarget{
		id: auth.ID, name: auth.FileName, path: path, realPath: realPath, digest: digest,
		proxyURL: strings.TrimSpace(auth.ProxyURL), generation: auth.Generation, identity: identity,
		projectID: firstMetadataString(auth.Metadata, "project_id"), autoProject: autoProject,
		checkedProject: checkedProject,
	}, auth.EnsureIndex()
}

func oauthReloginPath(authDir, path, id string) (string, bool) {
	if authDir == "" || path == "" || !strings.EqualFold(filepath.Ext(path), ".json") || authIDForPath(
		path, authDir,
	) != id {
		return "", false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	root, err := filepath.EvalSymlinks(authDir)
	if err != nil {
		return "", false
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", false
	}
	realPath, err = filepath.Abs(realPath)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(root, realPath)
	return realPath, err == nil && rel != "." && filepath.IsLocal(rel)
}

func oauthIdentityForAuth(provider string, auth *coreauth.Auth) oauthAccountIdentity {
	metadata := auth.Metadata
	var identity oauthAccountIdentity
	email := firstMetadataString(metadata, "email", "account_email")
	if local, domain, ok := strings.Cut(email, "@"); ok && local != "" && domain != "" {
		identity.email = email
	}
	switch provider {
	case "anthropic":
		identity.principal = firstMetadataString(metadata, "account_uuid")
		identity.tenant = firstMetadataString(metadata, "organization_uuid")
	case "codex":
		identity.tenant = firstMetadataString(metadata, "account_id")
		token := firstMetadataString(metadata, "id_token")
		if storage, ok := auth.Storage.(*codex.TokenStorage); ok && storage != nil && token == "" {
			token = storage.IDToken
		}
		if claims, err := codex.ParseJWTToken(token); err == nil && claims != nil {
			identity.principal = strings.TrimSpace(claims.Sub)
			if identity.tenant == "" {
				identity.tenant = strings.TrimSpace(claims.GetAccountID())
			}
		}
	case "copilot", "google-ultra":
		identity.principal = firstMetadataString(metadata, "account_id")
		identity.email = ""
	case "devin":
		identity.principal = firstMetadataString(metadata, "user_id")
	case "xai":
		identity.principal = xaiauth.StoredSubject(metadata)
		identity.email = ""
	}
	return identity
}

func (identity oauthAccountIdentity) matches(other oauthAccountIdentity) bool {
	if identity.tenant != "" && identity.tenant != other.tenant {
		return false
	}
	if identity.principal != "" {
		return identity.principal == other.principal
	}
	return identity.email != "" && strings.EqualFold(identity.email, other.email)
}

func setOAuthSaveError(state string, err error, message string) {
	switch {
	case errors.Is(err, errOAuthAccountMismatch):
		message = "Authorized account does not match the selected credential"
	case errors.Is(err, coreauth.ErrAuthGenerationConflict):
		message = "Selected credential changed; start login again"
	case errors.Is(err, errOAuthSessionNotPending):
		return
	}
	setOAuthSessionError(state, message)
}

func oauthErrorForDiagnostics(ctx context.Context, err error) error {
	if err == nil || oauthStartFromContext(ctx) == nil {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return errors.New("OAuth request did not complete")
}

func applyLoginProxy(record *coreauth.Auth, proxy string) {
	if record.Metadata == nil {
		record.Metadata = make(map[string]any)
	}
	record.ProxyURL = proxy
	record.Metadata["proxy_url"] = proxy
}
