package management

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	"github.com/gin-gonic/gin"
)

const (
	siwcBindTTL      = 5 * time.Minute
	siwcFlowProvider = "siwc"
	siwcFlowMetadata = "siwc_bind"
	siwcTargetKey    = "siwc_target"
)

type siwcBindFlow struct {
	owner         *Handler
	manager       *coreauth.Manager
	auth          *coreauth.Auth
	authDir, path string
	digest        [sha256.Size]byte
	service       *codex.Auth
	pkce          *misc.PKCECodes
	clientID      string
	issuerNonce   string
	ctx           context.Context
}

func (h *Handler) GetSIWCStatus(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	name := strings.TrimSpace(c.Query("name"))
	if name == "" {
		name = strings.TrimSpace(c.Query("id"))
	}
	index := strings.TrimSpace(c.Query("auth_index"))
	if index == "" {
		index = strings.TrimSpace(c.Query("authIndex"))
	}
	if name == "" && index == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name or auth_index is required"})
		return
	}
	target := h.findSIWCTarget(name, index)
	if target == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Codex credential not found"})
		return
	}
	result := "off"
	bindable := false
	cfg := h.configSnapshot()
	if h.siwcConfigured(cfg) {
		result, _ = siwcStateForAuth(target, cfg.CodexSIWCClientID, time.Now())
		if result == "expired" {
			result = "invalid"
		}
		if siwcBindEligible(target) && SessionID(c.Request.Context()) != ([sha256.Size]byte{}) {
			_, _, _, disk, err := readSIWCBindTarget(cfg.AuthDir, target)
			bindable = err == nil && codex.HasSIWCOuterIdentity(stringValue(disk, "id_token"))
		}
	}
	c.JSON(http.StatusOK, gin.H{"status": result, "bindable": bindable})
}

func siwcStateForAuth(auth *coreauth.Auth, clientID string, now time.Time) (string, time.Time) {
	if !codex.SIWCEnabled(auth.Metadata) {
		return "off", time.Time{}
	}
	grant := codex.SIWCFromMetadata(auth.Metadata)
	expiry, err := time.Parse(time.RFC3339Nano, grant.Expire)
	if err != nil || grant.ClientID != clientID || !grant.Usable(expiry.Add(-time.Nanosecond)) {
		return "invalid", time.Time{}
	}
	if !now.Before(expiry) {
		return "expired", expiry
	}
	return "valid", expiry
}

// supportsCodexSIWC reports whether this deployment can start a local binding.
func (h *Handler) supportsCodexSIWC() bool {
	return h != nil && h.authManager != nil && h.siwcConfigured(h.configSnapshot())
}

func (h *Handler) siwcConfigured(cfg *config.Config) bool {
	_, local := h.tokenStoreSnapshot().(*sdkauth.FileTokenStore)
	return local && cfg != nil && !cfg.Home.Enabled && codex.ValidSIWCClientID(cfg.CodexSIWCClientID)
}

func siwcBindEligible(target *coreauth.Auth) bool {
	return target != nil && !target.Disabled && target.Status != coreauth.StatusDisabled &&
		target.AuthKind() == coreauth.AuthKindOAuth && target.AuthSourceKind() == coreauth.AuthSourceFile
}

func (h *Handler) StartSIWCBind(c *gin.Context) {
	ctx := c.Request.Context()
	c.Header("Cache-Control", "no-store")
	fail := func(status int, message string) {
		rejectMutation(ctx)
		c.JSON(status, gin.H{"error": message})
	}
	initiator := SessionID(ctx)
	if initiator == ([sha256.Size]byte{}) {
		fail(http.StatusForbidden, "SIWC binding requires a management session")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var req struct {
		Name  string `json:"name"`
		Nonce string `json:"nonce"`
	}
	if c.ShouldBindJSON(&req) != nil || strings.TrimSpace(req.Name) == "" {
		fail(http.StatusBadRequest, "credential name is required")
		return
	}
	managementNonce := strings.TrimSpace(c.GetHeader(oauthNonceHeader))
	if supplied := strings.TrimSpace(req.Nonce); supplied != "" {
		if managementNonce != "" && supplied != managementNonce {
			fail(http.StatusBadRequest, "conflicting oauth initiator credentials")
			return
		}
		managementNonce = supplied
	}
	if len(managementNonce) > maxOAuthNonceLength || len(c.Request.Header.Values(oauthNonceHeader)) > 1 {
		fail(http.StatusBadRequest, "invalid oauth initiator credential")
		return
	}
	if managementNonce == "" {
		managementNonce = rand.Text()
	}
	cfg, ok := h.authFlowConfig(c)
	if !ok {
		return
	}
	if !h.siwcConfigured(cfg) {
		fail(
			http.StatusServiceUnavailable, "SIWC requires a configured provider-issued client ID and local credentials",
		)
		return
	}
	target := h.findSIWCTarget(strings.TrimSpace(req.Name), "")
	if target == nil {
		fail(http.StatusNotFound, "Codex credential not found")
		return
	}
	if !siwcBindEligible(target) {
		fail(http.StatusBadRequest, "SIWC binding requires an enabled, file-backed Codex OAuth credential")
		return
	}
	dir, path, raw, disk, err := readSIWCBindTarget(cfg.AuthDir, target)
	if err != nil {
		fail(http.StatusConflict, "Codex credential has changed or is not available locally")
		return
	}
	if !codex.HasSIWCOuterIdentity(stringValue(disk, "id_token")) {
		fail(http.StatusBadRequest, "Codex credential needs a new sign-in before SIWC binding")
		return
	}
	proxy := target.ProxyURL
	if diskProxy, exists := disk["proxy_url"]; exists {
		if diskProxy != nil {
			var ok bool
			proxy, ok = diskProxy.(string)
			if !ok {
				fail(http.StatusBadRequest, "invalid credential proxy")
				return
			}
		} else {
			proxy = ""
		}
	}
	if strings.TrimSpace(proxy) == "" {
		proxy = cfg.ProxyURL
	}
	transport, _, err := proxyutil.BuildHTTPTransport(proxy)
	if err != nil {
		fail(http.StatusBadRequest, "invalid credential proxy")
		return
	}
	client := &http.Client{Timeout: 30 * time.Second}
	if transport != nil {
		client.Transport = transport
	}
	service := codex.NewAuth(cfg, client)
	pkce, err := misc.GeneratePKCECodes()
	if err != nil {
		fail(http.StatusInternalServerError, "failed to initialize SIWC authorization")
		return
	}
	state, issuerNonce := rand.Text(), rand.Text()
	link, err := service.GenerateSIWCAuthURL(state, issuerNonce, cfg.CodexSIWCClientID, pkce)
	if err != nil {
		fail(http.StatusBadRequest, "SIWC authorization cannot be started for this credential")
		return
	}
	flowCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), siwcBindTTL)
	flow := &siwcBindFlow{
		owner: h, manager: h.authManager, auth: target, authDir: dir, path: path, digest: sha256.Sum256(raw),
		service: service, pkce: pkce, clientID: cfg.CodexSIWCClientID, issuerNonce: issuerNonce, ctx: flowCtx,
	}
	if !oauthSessions.registerSIWC(state, managementNonce, initiator, flow, cancel) {
		cancel()
		fail(http.StatusConflict, "a SIWC binding is already active for this credential")
		return
	}
	RecordMutationEffect(ctx, "task.runtime_applied", "task")
	CompleteMutation(ctx)
	c.JSON(
		http.StatusOK, gin.H{
			"status": "ok", "url": link, "state": state, "nonce": managementNonce, "flow": siwcFlowMetadata,
			"expires_in": int(siwcBindTTL.Seconds()),
		},
	)
}

func (h *Handler) findSIWCTarget(name, index string) *coreauth.Auth {
	if h == nil || h.authManager == nil {
		return nil
	}
	if name != "" && index == "" {
		if target, ok := h.authManager.GetByID(name); ok {
			if strings.EqualFold(target.Provider, "codex") {
				return target
			}
			return nil
		}
	}
	var match *coreauth.Auth
	for _, candidate := range h.authManager.List() {
		if candidate == nil || !strings.EqualFold(candidate.Provider, "codex") {
			continue
		}
		if name != "" && candidate.ID != name && candidate.FileName != name ||
			index != "" && candidate.EnsureIndex() != index {
			continue
		}
		if match != nil {
			return nil
		}
		match = candidate
	}
	return match
}

func (s *oauthSessionStore) registerSIWC(
	state, nonce string,
	initiator [sha256.Size]byte,
	flow *siwcBindFlow,
	cancel context.CancelFunc,
) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.purgeExpiredLocked(now)
	if _, exists := s.sessions[state]; exists {
		return false
	}
	for _, session := range s.sessions {
		if session.Provider == siwcFlowProvider && !session.Completed && session.Status == "" &&
			session.Metadata[siwcTargetKey] == flow.path {
			return false
		}
	}
	s.sessions[state] = oauthSession{
		Provider: siwcFlowProvider, Source: oauthSessionSourceBuiltin, CreatedAt: now, ExpiresAt: now.Add(siwcBindTTL),
		NonceHash: hashOAuthNonce(nonce), Initiator: initiator, cancel: cancel,
		Metadata: map[string]any{siwcFlowMetadata: flow, siwcTargetKey: flow.path},
	}
	return true
}

type siwcCallbackRequest struct {
	oauthCallbackRequest
	ClientID string `json:"client_id"`
}

func (req *siwcCallbackRequest) parse() error {
	if req.Provider != "" && req.Provider != siwcFlowProvider {
		return errors.New("invalid SIWC provider")
	}
	if req.RedirectURL != "" {
		u, err := url.Parse(strings.TrimSpace(req.RedirectURL))
		if err != nil || u.Scheme != "http" || u.Host != "127.0.0.1:1455" || u.EscapedPath() != "/auth/callback" ||
			u.User != nil || u.Fragment != "" || u.Opaque != "" {
			return errors.New("invalid SIWC redirect_url")
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return errors.New("invalid SIWC redirect_url parameters")
		}
		for name, destination := range map[string]*string{
			"state": &req.State, "code": &req.Code, "client_id": &req.ClientID, "error": &req.Error,
		} {
			if values := q[name]; len(values) != 0 {
				if len(values) != 1 || *destination != "" && *destination != values[0] {
					return errors.New("conflicting SIWC callback parameters")
				}
				*destination = values[0]
			}
		}
	}
	if validateOAuthState(req.State) != nil || req.State == "" || req.Error != "" && req.Code != "" ||
		len(req.Code) > 8192 {
		return errors.New("invalid SIWC callback parameters")
	}
	return nil
}

func (h *Handler) PostSIWCCallback(c *gin.Context) {
	ctx := c.Request.Context()
	c.Header("Cache-Control", "no-store")
	fail := func(status int, message string) {
		rejectMutation(ctx)
		c.JSON(status, gin.H{"status": "error", "error": message})
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16384)
	var req siwcCallbackRequest
	if c.ShouldBindJSON(&req) != nil || req.parse() != nil {
		fail(http.StatusBadRequest, "invalid SIWC callback")
		return
	}
	initiator := oauthCallbackInitiator{sessionID: SessionID(ctx), nonce: oauthRequestNonce(c)}
	oauthSessions.mu.Lock()
	oauthSessions.purgeExpiredLocked(time.Now())
	session, ok := oauthSessions.sessions[req.State]
	if !ok || session.Provider != siwcFlowProvider {
		oauthSessions.mu.Unlock()
		fail(http.StatusNotFound, "unknown or expired SIWC state")
		return
	}
	if initiator.sessionID == ([sha256.Size]byte{}) || !session.acceptsManualCallback(initiator) {
		oauthSessions.mu.Unlock()
		fail(http.StatusForbidden, "oauth initiator does not match")
		return
	}
	flow, _ := session.Metadata[siwcFlowMetadata].(*siwcBindFlow)
	if flow == nil || flow.owner != h || session.CallbackAccepted || session.Completed || session.Saving ||
		session.Status != "" {
		oauthSessions.mu.Unlock()
		fail(http.StatusConflict, "SIWC session is no longer accepting callbacks")
		return
	}
	if req.ClientID == "" {
		req.ClientID = flow.clientID
	}
	if req.Error == "" && (req.Code == "" || req.ClientID != flow.clientID) {
		oauthSessions.mu.Unlock()
		fail(http.StatusBadRequest, "invalid SIWC authorization code or client")
		return
	}
	delete(session.Metadata, siwcFlowMetadata)
	session.CallbackAccepted = true
	session.Phase = "exchanging"
	oauthSessions.sessions[req.State] = session
	oauthSessions.mu.Unlock()
	if req.Error != "" {
		oauthSessions.setError(req.State, "SIWC authorization was declined", session.CreatedAt)
	} else {
		go oauthSessions.exchangeSIWC(flow, req.State, req.Code, req.ClientID, session.CreatedAt)
	}
	RecordMutationEffect(ctx, "task.runtime_applied", "task")
	CompleteMutation(ctx)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "phase": "accepted"})
}

func (s *oauthSessionStore) exchangeSIWC(f *siwcBindFlow, state, code, clientID string, createdAt time.Time) {
	cfg := f.owner.configSnapshot()
	if !f.owner.siwcConfigured(cfg) || cfg.CodexSIWCClientID != clientID {
		s.setError(state, "SIWC configuration changed", createdAt)
		return
	}
	grant, err := f.service.ExchangeSIWCCodeForTokens(f.ctx, code, clientID, f.issuerNonce, f.pkce)
	if err != nil || grant == nil {
		s.setError(state, "SIWC authorization exchange failed", createdAt)
		return
	}
	if !s.claimForSave(state, siwcFlowProvider, createdAt) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(f.ctx), 30*time.Second)
	defer cancel()
	if err = f.save(ctx, *grant); err != nil {
		s.setError(state, "SIWC credential changed or could not be saved", createdAt)
		return
	}
	s.complete(state, createdAt)
}
