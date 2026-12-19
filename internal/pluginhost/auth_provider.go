package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	internalauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

func (h *Host) hostConfigSummaryLocked() pluginapi.HostConfigSummary {
	if h == nil || h.runtimeConfig == nil {
		return pluginapi.HostConfigSummary{}
	}
	cfg := h.runtimeConfig
	return pluginapi.HostConfigSummary{
		AuthDir:          strings.TrimSpace(cfg.AuthDir),
		ProxyURL:         strings.TrimSpace(cfg.ProxyURL),
		ForceModelPrefix: cfg.ForceModelPrefix,
		OAuthModelAlias:  pluginOAuthModelAliases(cfg.OAuthModelAlias),
		ExcludedModels:   cloneStringSliceMap(cfg.OAuthExcludedModels),
	}
}

func (h *Host) hostConfigSummary() pluginapi.HostConfigSummary {
	if h == nil {
		return pluginapi.HostConfigSummary{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hostConfigSummaryLocked()
}

func pluginOAuthModelAliases(in map[string][]config.OAuthModelAlias) map[string][]pluginapi.ModelAlias {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]pluginapi.ModelAlias, len(in))
	for provider, aliases := range in {
		key := normalizeProviderID(provider)
		if key == "" {
			continue
		}
		for _, alias := range aliases {
			name := strings.TrimSpace(alias.Name)
			value := strings.TrimSpace(alias.Alias)
			if name == "" || value == "" {
				continue
			}
			out[key] = append(out[key], pluginapi.ModelAlias{Name: name, Alias: value})
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneStringSliceMap(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for key, values := range in {
		cleanKey := normalizeProviderID(key)
		if cleanKey == "" {
			continue
		}
		out[cleanKey] = cloneStringSlice(values)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

const pluginOAuthPortalMetadataKey = "plugin_oauth_portal"

func normalizeProviderID(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

func authIDForPath(path, authDir string) string {
	return filepath.ToSlash(internalauth.FileAuthID(path, authDir))
}

func recordAuthProviders(record capabilityRecord) []pluginapi.AuthProvider {
	var providers []pluginapi.AuthProvider
	if provider := record.plugin.Capabilities.AuthProvider; provider != nil {
		providers = append(providers, provider)
	}
	if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders {
		providers = append(providers, record.plugin.Capabilities.AuthProviders...)
	}
	return providers
}

func (h *Host) authProviderEntries(
	record capabilityRecord,
	provider pluginapi.AuthProvider,
) (entries []pluginapi.AuthProviderEntry) {
	if provider == nil || h.isPluginFused(record.id) {
		return nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "AuthProvider.AuthEntries", recovered)
			entries = nil
		}
	}()
	seen := make(map[string]int)
	add := func(entry pluginapi.AuthProviderEntry) {
		entry.Identifier = normalizeProviderID(entry.Identifier)
		if entry.Identifier == "" {
			return
		}
		if index, exists := seen[entry.Identifier]; exists {
			if name := strings.TrimSpace(entry.Name); name != "" {
				entries[index].Name = name
			}
			if logo := strings.TrimSpace(entry.Logo); logo != "" {
				entries[index].Logo = logo
			}
			return
		}
		entry.Name = strings.TrimSpace(entry.Name)
		entry.Logo = strings.TrimSpace(entry.Logo)
		seen[entry.Identifier] = len(entries)
		entries = append(entries, entry)
	}
	add(pluginapi.AuthProviderEntry{Identifier: provider.Identifier()})
	if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders {
		if multi, ok := provider.(pluginapi.MultiAuthProvider); ok {
			for _, id := range multi.Identifiers() {
				add(pluginapi.AuthProviderEntry{Identifier: id})
			}
		}
		if named, ok := provider.(pluginapi.AuthProviderEntries); ok {
			for _, entry := range named.AuthEntries() {
				add(entry)
			}
		}
	}
	return entries
}

func (h *Host) credentialProviderIDs(record capabilityRecord, provider pluginapi.AuthProvider) (ids []string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "AuthProvider.CredentialProviders", recovered)
			ids = nil
		}
	}()
	if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders {
		if declared, ok := provider.(pluginapi.AuthCredentialProviders); ok {
			for _, id := range declared.CredentialProviders() {
				if id = normalizeProviderID(id); id != "" && !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
			if len(ids) > 0 {
				return ids
			}
		}
	}
	for _, entry := range h.authProviderEntries(record, provider) {
		ids = append(ids, entry.Identifier)
	}
	return ids
}

func (h *Host) authProviderIdentifiers() []string {
	var out []string
	for _, record := range h.activeRecords() {
		for _, provider := range recordAuthProviders(record) {
			for _, id := range h.credentialProviderIDs(record, provider) {
				if !slices.Contains(out, id) {
					out = append(out, id)
				}
			}
		}
	}
	return out
}

func (h *Host) HasAuthProvider(provider string) bool {
	return h.authProviderRecord(provider) != nil || h.authProviderRoute(provider, true) != nil
}

// AllowsOAuthPortalProvider reports whether the selected schema 10 portal accepts the credential provider.
func (h *Host) AllowsOAuthPortalProvider(portal, provider string) bool {
	provider = normalizeProviderID(provider)
	if h == nil || provider == "" {
		return false
	}
	snapshot := h.Snapshot()
	record := h.authProviderRouteFromSnapshot(snapshot, portal, true, "")
	return record != nil && record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders &&
		slices.Contains(h.credentialProviderIDs(*record, record.plugin.Capabilities.AuthProvider), provider) &&
		h.Snapshot() == snapshot
}

func (h *Host) authProviderRecord(provider string) *capabilityRecord {
	return h.authProviderRoute(provider, false)
}

func (h *Host) authProviderRoute(id string, login bool) *capabilityRecord {
	return h.authProviderRouteFromSnapshot(h.Snapshot(), id, login, "")
}

func (h *Host) authProviderRouteFromSnapshot(
	snapshot *Snapshot,
	id string,
	login bool,
	pluginID string,
) *capabilityRecord {
	id = normalizeProviderID(id)
	if h == nil || id == "" {
		return nil
	}
	for _, record := range h.activeRecordsFromSnapshot(snapshot) {
		if (pluginID != "" && record.id != pluginID) || h.isPluginFused(record.id) {
			continue
		}
		for _, provider := range recordAuthProviders(record) {
			var matches bool
			if login {
				matches = slices.ContainsFunc(
					h.authProviderEntries(record, provider), func(entry pluginapi.AuthProviderEntry) bool {
						return entry.Identifier == id
					},
				)
			} else {
				matches = slices.Contains(h.credentialProviderIDs(record, provider), id)
			}
			if matches && h.recordCurrent(record) {
				record.plugin.Capabilities.AuthProvider = provider
				return &record
			}
		}
	}
	return nil
}

func (h *Host) callAuthProviderIdentifier(pluginID string, provider pluginapi.AuthProvider) (
	identifier string,
	ok bool,
) {
	if h == nil || provider == nil || h.isPluginFused(pluginID) {
		return "", false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(pluginID, "AuthProvider.Identifier", recovered)
			identifier = ""
			ok = false
		}
	}()
	return normalizeProviderID(provider.Identifier()), true
}

func (h *Host) ParseAuth(ctx context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	auths, handled, errParse := h.ParseAuths(ctx, req)
	if errParse != nil || !handled || len(auths) == 0 {
		return nil, handled, errParse
	}
	return auths[0], true, nil
}

// ParseAuths expands one plugin-owned source into zero or more runtime auths.
func (h *Host) ParseAuths(ctx context.Context, req pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
	if h == nil {
		return nil, false, nil
	}
	if strings.TrimSpace(req.Provider) != "" {
		record := h.authProviderRecord(req.Provider)
		if record == nil {
			return nil, false, nil
		}
		return h.callParseAuths(ctx, *record, req)
	}
	for _, record := range h.activeRecords() {
		for _, provider := range recordAuthProviders(record) {
			record.plugin.Capabilities.AuthProvider = provider
			auths, handled, errParse := h.callParseAuths(ctx, record, req)
			if errParse != nil || handled {
				return auths, handled, errParse
			}
		}
	}
	return nil, false, nil
}

func (h *Host) callParseAuths(
	ctx context.Context,
	record capabilityRecord,
	req pluginapi.AuthParseRequest,
) (auths []*coreauth.Auth, handled bool, err error) {
	provider := record.plugin.Capabilities.AuthProvider
	if h == nil || provider == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) {
		return nil, false, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "AuthProvider.ParseAuth", recovered)
			auths = nil
			handled = false
			err = fmt.Errorf("auth provider panic: %v", recovered)
		}
	}()
	host := h.hostConfigSummary()
	if req.Host.AuthDir == "" {
		req.Host = host
	}
	if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders && strings.TrimSpace(req.Path) != "" {
		if err := validatePluginAuthSource(host.AuthDir, req.Path); err != nil {
			return nil, false, err
		}
	}
	req.Provider = normalizeProviderID(req.Provider)
	if req.Provider == "" {
		ids := h.credentialProviderIDs(record, provider)
		if len(ids) > 0 {
			req.Provider = ids[0]
		}
	}
	req.RawJSON = bytes.Clone(req.RawJSON)
	resp, errParse := provider.ParseAuth(ctx, req)
	if errParse != nil {
		return nil, false, errParse
	}
	if !resp.Handled {
		return nil, false, nil
	}
	authData := pluginAuthParseResponseAuths(resp)
	auths = make([]*coreauth.Auth, 0, len(authData))
	for _, data := range authData {
		if strings.TrimSpace(data.Provider) == "" {
			data.Provider = req.Provider
		}
		if strings.TrimSpace(data.Provider) == "" {
			data.Provider = normalizeProviderID(provider.Identifier())
		}
		if normalizeProviderID(data.Provider) == "" {
			return nil, true, fmt.Errorf("auth provider %s returned auth without provider", record.id)
		}
		if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders &&
			!slices.Contains(h.credentialProviderIDs(record, provider), normalizeProviderID(data.Provider)) {
			return nil, true, fmt.Errorf("auth provider %s returned an undeclared credential provider", record.id)
		}
		if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders {
			data.Metadata = cloneAnyMap(data.Metadata)
			delete(data.Metadata, pluginOAuthPortalMetadataKey)
			var stored map[string]json.RawMessage
			var portal string
			if json.Unmarshal(req.RawJSON, &stored) == nil && json.Unmarshal(
				stored[pluginOAuthPortalMetadataKey], &portal,
			) == nil {
				if portal = normalizeProviderID(portal); portal != "" {
					if data.Metadata == nil {
						data.Metadata = make(map[string]any, 1)
					}
					data.Metadata[pluginOAuthPortalMetadataKey] = portal
				}
			}
		}
		parsed := h.authDataToCoreAuth(data, req.Path, req.FileName)
		if parsed == nil {
			return nil, true, fmt.Errorf("auth provider %s returned invalid auth data", record.id)
		}
		auths = append(auths, parsed)
	}
	return auths, true, nil
}

func validatePluginAuthSource(authDir, path string) error {
	if strings.TrimSpace(authDir) == "" {
		return fmt.Errorf("plugin auth file requires a configured auth directory")
	}
	root, err := filepath.EvalSymlinks(authDir)
	if err != nil {
		return fmt.Errorf("resolve plugin auth directory: %w", err)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		// Management upload can validate a new file before persisting it.
		parent, errParent := filepath.EvalSymlinks(filepath.Dir(path))
		if errParent != nil {
			return fmt.Errorf("resolve plugin auth file parent: %w", errParent)
		}
		if _, errLink := os.Lstat(path); !errors.Is(errLink, os.ErrNotExist) {
			return fmt.Errorf("plugin auth file path cannot be resolved")
		}
		resolved, err = filepath.Join(parent, filepath.Base(path)), nil
	}
	if err != nil {
		return fmt.Errorf("resolve plugin auth file: %w", err)
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(relative) || relative == "." {
		return fmt.Errorf("plugin auth file is outside the configured auth directory")
	}
	return nil
}

func pluginAuthParseResponseAuths(resp pluginapi.AuthParseResponse) []pluginapi.AuthData {
	if resp.Auths != nil {
		return append([]pluginapi.AuthData(nil), resp.Auths...)
	}
	return []pluginapi.AuthData{resp.Auth}
}

// StartLogin starts a provider login flow through an active auth-provider plugin.
func (h *Host) StartLogin(
	ctx context.Context,
	provider string,
	baseURL string,
	metadata ...map[string]any,
) (pluginapi.AuthLoginStartResponse, bool, error) {
	return h.startLogin(ctx, provider, baseURL, metadata...)
}

func (h *Host) startLogin(
	ctx context.Context,
	provider string,
	baseURL string,
	metadata ...map[string]any,
) (pluginapi.AuthLoginStartResponse, bool, error) {
	record := h.authProviderRoute(provider, true)
	if record == nil {
		return pluginapi.AuthLoginStartResponse{}, false, nil
	}
	var startMetadata map[string]any
	if len(metadata) > 0 {
		startMetadata = metadata[0]
	}
	return h.callStartLogin(ctx, *record, provider, baseURL, startMetadata)
}

func (h *Host) callStartLogin(
	ctx context.Context,
	record capabilityRecord,
	provider string,
	baseURL string,
	metadata map[string]any,
) (resp pluginapi.AuthLoginStartResponse, handled bool, err error) {
	authProvider := record.plugin.Capabilities.AuthProvider
	if h == nil || authProvider == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) {
		return pluginapi.AuthLoginStartResponse{}, false, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "AuthProvider.StartLogin", recovered)
			resp = pluginapi.AuthLoginStartResponse{}
			handled = false
			err = fmt.Errorf("auth provider start login panic: %v", recovered)
		}
	}()
	host, proxy, errProxy := h.oauthProxyConfig(ctx)
	if errProxy != nil {
		return pluginapi.AuthLoginStartResponse{}, true, errProxy
	}
	req := pluginapi.AuthLoginStartRequest{
		Provider:   normalizeProviderID(provider),
		BaseURL:    strings.TrimSpace(baseURL),
		Host:       host,
		HTTPClient: h.newHTTPClientWithProxy(nil, proxy, provider),
		Metadata:   cloneInterceptorMetadata(metadata),
	}
	resp, errStart := authProvider.StartLogin(ctx, req)
	if errStart != nil {
		return pluginapi.AuthLoginStartResponse{}, true, errStart
	}
	if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders {
		if id := normalizeProviderID(resp.Provider); id != "" && id != req.Provider {
			return pluginapi.AuthLoginStartResponse{}, true, fmt.Errorf("plugin login returned a different portal")
		}
		resp.Provider = req.Provider
	}
	return resp, true, nil
}

// PollLogin polls a provider login flow through an active auth-provider plugin.
func (h *Host) PollLogin(
	ctx context.Context,
	provider, state string,
	metadata ...map[string]any,
) (pluginapi.AuthLoginPollResponse, bool, error) {
	return h.pollLogin(ctx, provider, state, metadata...)
}

func (h *Host) pollLogin(
	ctx context.Context,
	provider, state string,
	metadata ...map[string]any,
) (pluginapi.AuthLoginPollResponse, bool, error) {
	record := h.authProviderRoute(provider, true)
	if record == nil {
		return pluginapi.AuthLoginPollResponse{}, false, nil
	}
	var pollMetadata map[string]any
	if len(metadata) > 0 {
		pollMetadata = metadata[0]
	}
	return h.callPollLogin(ctx, *record, provider, state, pollMetadata)
}

func (h *Host) callPollLogin(
	ctx context.Context,
	record capabilityRecord,
	provider, state string,
	metadata map[string]any,
) (resp pluginapi.AuthLoginPollResponse, handled bool, err error) {
	authProvider := record.plugin.Capabilities.AuthProvider
	if h == nil || authProvider == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) {
		return pluginapi.AuthLoginPollResponse{}, false, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "AuthProvider.PollLogin", recovered)
			resp = pluginapi.AuthLoginPollResponse{}
			handled = false
			err = fmt.Errorf("auth provider poll login panic: %v", recovered)
		}
	}()
	host, proxy, errProxy := h.oauthProxyConfig(ctx)
	if errProxy != nil {
		return pluginapi.AuthLoginPollResponse{}, true, errProxy
	}
	req := pluginapi.AuthLoginPollRequest{
		Provider:   normalizeProviderID(provider),
		State:      strings.TrimSpace(state),
		Host:       host,
		HTTPClient: h.newHTTPClientWithProxy(nil, proxy, provider),
		Metadata:   cloneInterceptorMetadata(metadata),
	}
	resp, errPoll := authProvider.PollLogin(ctx, req)
	if errPoll != nil {
		return pluginapi.AuthLoginPollResponse{}, true, errPoll
	}
	if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders &&
		resp.Status == pluginapi.AuthLoginStatusSuccess {
		if !h.recordCurrent(record) {
			return pluginapi.AuthLoginPollResponse{}, true, context.Canceled
		}
		ids := h.credentialProviderIDs(record, authProvider)
		validate := func(data *pluginapi.AuthData) bool {
			id := normalizeProviderID(data.Provider)
			if id == "" {
				if slices.Contains(ids, req.Provider) {
					id = req.Provider
				} else if len(ids) == 1 {
					id = ids[0]
				}
			}
			if id == "" || !slices.Contains(ids, id) {
				return false
			}
			data.Provider = id
			data.Metadata = cloneAnyMap(data.Metadata)
			if data.Metadata == nil {
				data.Metadata = make(map[string]any, 1)
			}
			data.Metadata[pluginOAuthPortalMetadataKey] = req.Provider
			return true
		}
		if resp.Auths != nil {
			resp.Auths = slices.Clone(resp.Auths)
			for index := range resp.Auths {
				if !validate(&resp.Auths[index]) {
					return pluginapi.AuthLoginPollResponse{}, true, fmt.Errorf(
						"plugin login returned an undeclared credential provider",
					)
				}
			}
		} else if !validate(&resp.Auth) {
			return pluginapi.AuthLoginPollResponse{},
				true, fmt.Errorf("plugin login returned an undeclared credential provider")
		}
	}
	return resp, true, nil
}

type oauthProxyContextKey struct{}

// WithOAuthProxyURL binds the selected proxy to one authorized OAuth session.
func WithOAuthProxyURL(ctx context.Context, raw string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, oauthProxyContextKey{}, strings.TrimSpace(raw))
}

func oauthProxyURL(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	raw, _ := ctx.Value(oauthProxyContextKey{}).(string)
	return raw
}

func (h *Host) oauthProxyConfig(ctx context.Context) (pluginapi.HostConfigSummary, string, error) {
	proxy := oauthProxyURL(ctx)
	if err := validateHostModelProxy(proxy); err != nil {
		return pluginapi.HostConfigSummary{}, "", err
	}
	host := h.hostConfigSummary()
	if proxy != "" {
		host.ProxyURL = proxy
	}
	return host, proxy, nil
}

func (h *Host) refreshAuth(
	ctx context.Context,
	auth *coreauth.Auth,
) (refreshed *coreauth.Auth, handled bool, err error) {
	if h == nil || auth == nil {
		return nil, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	applyGeneration := h.currentApplyGeneration()
	record := h.authProviderRecord(authProvider(auth))
	if record == nil || record.plugin.Capabilities.AuthProvider == nil {
		return nil, false, nil
	}
	if auth.Disabled || auth.Status == coreauth.StatusDisabled {
		return auth.Clone(), true, nil
	}
	portal, _ := auth.Metadata[pluginOAuthPortalMetadataKey].(string)
	if portal = normalizeProviderID(portal); portal != "" {
		owner := h.authProviderRouteFromSnapshot(h.Snapshot(), portal, true, record.id)
		switch {
		case owner != nil && owner.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders &&
			slices.Contains(
				h.credentialProviderIDs(*owner, owner.plugin.Capabilities.AuthProvider),
				normalizeProviderID(auth.Provider),
			):
			record = owner
		case record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders:
			return nil, true, fmt.Errorf("the credential's OAuth portal is unavailable")
		default:
			portal = ""
		}
	}
	token, okToken := h.capturePluginOperationToken(*record, applyGeneration)
	if !okToken {
		return nil, true, fmt.Errorf("auth provider refresh owner changed: %w", context.Canceled)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "AuthProvider.RefreshAuth", recovered)
			refreshed = nil
			handled = true
			err = fmt.Errorf("auth provider refresh invalidated: %v: %w", recovered, context.Canceled)
		}
	}()

	pluginResp, errRefresh := record.plugin.Capabilities.AuthProvider.RefreshAuth(
		withPluginAuthModels(ctx, auth), pluginapi.AuthRefreshRequest{
			AuthID:        authID(auth),
			AuthProvider:  authProvider(auth),
			OAuthProvider: portal,
			StorageJSON:   storageJSONFromAuth(auth),
			Metadata:      cloneAnyMap(authMetadata(auth)),
			Attributes:    authAttributes(auth),
			Host:          h.hostConfigSummary(),
			HTTPClient:    h.newHTTPClient(auth),
		},
	)
	if !h.pluginOperationTokenCurrent(token) {
		return nil, true, fmt.Errorf("auth provider refresh result is stale: %w", context.Canceled)
	}
	if errRefresh != nil {
		guarded := auth.Clone()
		if guarded != nil {
			guarded.RefreshCommit = &pluginRefreshCommitGuard{host: h, token: token}
		}
		return guarded, true, errRefresh
	}
	data := pluginResp.Auth
	expectedProvider := authProvider(auth)
	expectedID := authID(auth)
	if returnedProvider := strings.TrimSpace(data.Provider); returnedProvider != "" &&
		returnedProvider != expectedProvider {
		return nil, true, fmt.Errorf("auth provider refresh changed auth provider")
	}
	if returnedID := strings.TrimSpace(data.ID); returnedID != "" && returnedID != expectedID {
		return nil, true, fmt.Errorf("auth provider refresh changed auth id")
	}
	data.Provider = expectedProvider
	data.ID = expectedID
	data.FileName = auth.FileName
	data.Label = auth.Label
	data.Prefix = auth.Prefix
	data.ProxyURL = auth.ProxyURL
	data.Disabled = auth.Disabled
	attributes := cloneStringMap(auth.Attributes)
	if attributes == nil {
		attributes = make(map[string]string)
	}
	maps.Copy(attributes, data.Attributes)
	for _, key := range []string{
		coreauth.AttributePath, coreauth.AttributeSource, coreauth.AttributeSourceBackend,
		coreauth.AttributeAuthKind, coreauth.AttributeConfigIndex, coreauth.AttributeRuntimeOnly,
		coreauth.AttributePluginVirtual, coreauth.AttributeVirtualSource, coreauth.AttributeAuthIndexSeed,
		coreauth.AttributeFilePriority,
	} {
		if value, exists := auth.Attributes[key]; exists {
			attributes[key] = value
		} else {
			delete(attributes, key)
		}
	}
	if auth.Attributes[coreauth.AttributeSourceBackend] == coreauth.AuthSourceFile &&
		auth.Attributes[coreauth.AttributeFilePriority] == "true" {
		if priority, exists := auth.Attributes["priority"]; exists {
			attributes["priority"] = priority
		} else {
			delete(attributes, "priority")
		}
	} else {
		delete(attributes, coreauth.AttributeFilePriority)
	}
	data.Attributes = attributes
	if len(data.Metadata) == 0 {
		data.Metadata = cloneAnyMap(auth.Metadata)
	} else {
		data.Metadata = cloneAnyMap(data.Metadata)
		// Refresh may rotate tokens but cannot change the file's authentication mode.
		for _, key := range []string{coreauth.AttributeAuthKind, "use_siwc"} {
			if value, ok := auth.Metadata[key]; ok {
				data.Metadata[key] = value
			}
		}
	}
	if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders {
		if portal == "" {
			delete(data.Metadata, pluginOAuthPortalMetadataKey)
		} else {
			if data.Metadata == nil {
				data.Metadata = make(map[string]any, 1)
			}
			data.Metadata[pluginOAuthPortalMetadataKey] = portal
		}
	}
	if auth.Attributes[coreauth.AttributeSourceBackend] == coreauth.AuthSourceFile &&
		auth.Attributes[coreauth.AttributeFilePriority] == "true" {
		if data.Metadata == nil {
			data.Metadata = make(map[string]any)
		}
		if priority, ok := auth.Metadata["priority"]; ok {
			data.Metadata["priority"] = priority
		} else {
			delete(data.Metadata, "priority")
		}
	}
	if len(data.StorageJSON) == 0 {
		data.StorageJSON = storageJSONFromAuth(auth)
	} else if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders {
		var patch map[string]any
		if err := decodePluginStorageJSON(data.StorageJSON, &patch); err != nil || patch == nil {
			return nil, true, fmt.Errorf("plugin credential refresh returned invalid storage")
		}
		delete(patch, pluginOAuthPortalMetadataKey)
		merged, err := mergedStorageJSON(storageJSONFromAuth(auth), patch, expectedProvider)
		if err != nil {
			return nil, true, err
		}
		data.StorageJSON = merged
	}
	if pluginResp.NextRefreshAfter.IsZero() {
		data.NextRefreshAfter = auth.NextRefreshAfter
	} else {
		data.NextRefreshAfter = pluginResp.NextRefreshAfter
	}
	providerUpdate := h.authDataToCoreAuth(data, auth.Attributes[coreauth.AttributePath], data.FileName)
	if providerUpdate == nil {
		return nil, true, fmt.Errorf("auth provider refresh returned invalid auth data")
	}
	next := auth.Clone()
	next.Storage = providerUpdate.Storage
	next.Metadata = providerUpdate.Metadata
	next.Attributes = providerUpdate.Attributes
	next.NextRefreshAfter = providerUpdate.NextRefreshAfter
	next.RefreshCommit = &pluginRefreshCommitGuard{host: h, token: token}
	return next, true, nil
}

// AuthDataToCoreAuth converts plugin auth data into the host auth representation.
func (h *Host) AuthDataToCoreAuth(data pluginapi.AuthData, path, fileName string) *coreauth.Auth {
	return h.authDataToCoreAuth(data, path, fileName)
}

func (h *Host) authDataToCoreAuth(data pluginapi.AuthData, path, fileName string) *coreauth.Auth {
	authDir := ""
	if h != nil {
		authDir = h.hostConfigSummary().AuthDir
	}
	return pluginAuthDataToCoreAuth(data, path, fileName, authDir)
}

type pluginTokenStorage struct {
	provider string
	rawJSON  []byte
	meta     map[string]any
}

func (s *pluginTokenStorage) CloneForPersistence() coreauth.TokenStorage {
	if s == nil {
		return nil
	}
	copyStorage := *s
	copyStorage.rawJSON = bytes.Clone(s.rawJSON)
	copyStorage.meta = cloneAnyMap(s.meta)
	return &copyStorage
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (s *pluginTokenStorage) SetMetadata(meta map[string]any) {
	if s == nil {
		return
	}
	_, hadPriority := s.meta["priority"]
	_, hasPriority := meta["priority"]
	_, hasKind := meta[coreauth.AttributeAuthKind]
	if len(s.rawJSON) > 0 && (hadPriority && !hasPriority || !hasKind) {
		var raw map[string]any
		if err := decodePluginStorageJSON(s.rawJSON, &raw); err != nil {
			log.WithError(err).Warn("pluginhost: invalid storage while clearing credential metadata")
		} else {
			size := len(raw)
			if hadPriority && !hasPriority {
				delete(raw, "priority")
			}
			if !hasKind {
				delete(raw, coreauth.AttributeAuthKind)
			}
			if len(raw) != size {
				if cleaned, err := json.Marshal(raw); err == nil {
					s.rawJSON = cleaned
				} else {
					log.WithError(err).Warn("pluginhost: failed to clear stored credential metadata")
				}
			}
		}
	}
	s.meta = cloneAnyMap(meta)
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (s *pluginTokenStorage) RawJSON() []byte {
	if s == nil {
		return nil
	}
	payload, errPayload := mergedStorageJSON(s.rawJSON, s.meta, s.provider)
	if errPayload != nil {
		return nil
	}
	return payload
}

func (s *pluginTokenStorage) SaveTokenToFile(path string) error {
	if s == nil {
		return fmt.Errorf("plugin token storage is nil")
	}
	payload, errPayload := mergedStorageJSON(s.rawJSON, s.meta, s.provider)
	if errPayload != nil {
		return errPayload
	}
	if len(bytes.TrimSpace(payload)) == 0 {
		return fmt.Errorf("plugin token storage payload is empty")
	}
	if pluginTokenStorageFileCurrent(path, payload) {
		return nil
	}
	return internalauth.WriteTokenFileAtomic(path, payload)
}

func pluginTokenStorageFileCurrent(path string, payload []byte) bool {
	if strings.TrimSpace(path) == "" || len(bytes.TrimSpace(payload)) == 0 {
		return false
	}
	current, errRead := os.ReadFile(path)
	if errRead != nil {
		return false
	}
	return jsonPayloadEqual(current, payload)
}

func decodePluginStorageJSON(raw []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("plugin token storage contains multiple JSON values")
	}
	return nil
}

func jsonPayloadEqual(left, right []byte) bool {
	var leftValue any
	if errUnmarshalLeft := decodePluginStorageJSON(left, &leftValue); errUnmarshalLeft != nil {
		return false
	}
	var rightValue any
	if errUnmarshalRight := decodePluginStorageJSON(right, &rightValue); errUnmarshalRight != nil {
		return false
	}
	return reflect.DeepEqual(leftValue, rightValue)
}

func mergedStorageJSON(raw []byte, metadata map[string]any, provider string) ([]byte, error) {
	out := make(map[string]any)
	if len(bytes.TrimSpace(raw)) > 0 {
		if errUnmarshal := decodePluginStorageJSON(raw, &out); errUnmarshal != nil {
			return nil, fmt.Errorf("decode plugin token storage: %w", errUnmarshal)
		}
		if out == nil {
			out = make(map[string]any)
		}
	}
	maps.Copy(out, metadata)
	coreauth.NormalizeCredentialMetadata(out)
	provider = normalizeProviderID(provider)
	if provider != "" {
		out["type"] = provider
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("plugin token storage payload is empty")
	}
	payload, errMarshal := json.Marshal(out)
	if errMarshal != nil {
		return nil, fmt.Errorf("encode plugin token storage: %w", errMarshal)
	}
	return payload, nil
}

func pluginAuthDataToCoreAuth(data pluginapi.AuthData, path, fileName string, authDir string) *coreauth.Auth {
	provider := normalizeProviderID(data.Provider)
	if provider == "" {
		return nil
	}
	metadata := cloneAnyMap(data.Metadata)
	if metadata == nil {
		metadata = make(map[string]any)
	}
	coreauth.NormalizeCredentialMetadata(metadata)
	if len(data.StorageJSON) != 0 {
		var stored map[string]any
		if err := decodePluginStorageJSON(data.StorageJSON, &stored); err == nil {
			kind, _ := metadata[coreauth.AttributeAuthKind].(string)
			if strings.TrimSpace(kind) == "" {
				if explicit, _ := stored[coreauth.AttributeAuthKind].(string); strings.TrimSpace(explicit) != "" {
					metadata[coreauth.AttributeAuthKind] = strings.TrimSpace(explicit)
				}
			}
			if _, present := metadata["use_siwc"]; !present {
				switch value := stored["use_siwc"].(type) {
				case bool, string:
					metadata["use_siwc"] = value
				}
			}
		} else {
			log.WithError(err).Warn("pluginhost: invalid credential storage metadata")
		}
	}
	metadata["type"] = provider
	attributes := cloneStringMap(data.Attributes)
	if attributes == nil {
		attributes = make(map[string]string)
	}
	attributes[sdkauth.AttributePluginOwned] = "true"
	path = strings.TrimSpace(path)
	if path != "" {
		attributes[coreauth.AttributePath] = path
		attributes[coreauth.AttributeSource] = path
		if attributes[coreauth.AttributeSourceBackend] == "" {
			attributes[coreauth.AttributeSourceBackend] = coreauth.AuthSourceFile
		}
	}
	fileName = strings.TrimSpace(firstNonEmpty(data.FileName, fileName))
	if fileName != "" && attributes["source"] == "" {
		attributes["source"] = fileName
	}
	id := strings.TrimSpace(data.ID)
	if id == "" {
		id = authIDForPath(firstNonEmpty(path, fileName), authDir)
	}
	status := coreauth.StatusActive
	if data.Disabled {
		status = coreauth.StatusDisabled
	}
	now := time.Now().UTC()
	auth := &coreauth.Auth{
		Provider: provider,
		ID:       id,
		FileName: fileName,
		Label:    strings.TrimSpace(data.Label),
		Prefix:   strings.TrimSpace(data.Prefix),
		ProxyURL: strings.TrimSpace(data.ProxyURL),
		Disabled: data.Disabled,
		Status:   status,
		Storage: &pluginTokenStorage{
			provider: provider, rawJSON: bytes.Clone(data.StorageJSON), meta: cloneAnyMap(metadata),
		},
		Metadata:         metadata,
		Attributes:       attributes,
		CreatedAt:        now,
		UpdatedAt:        now,
		NextRefreshAfter: data.NextRefreshAfter,
	}
	return auth
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
