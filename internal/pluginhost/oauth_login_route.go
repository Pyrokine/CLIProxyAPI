package pluginhost

import (
	"context"
	"slices"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginstore"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

// OAuthLoginRoute binds a login flow to the instance that started it.
type OAuthLoginRoute struct {
	host     *Host
	record   capabilityRecord
	token    pluginOperationToken
	portal   string
	explicit bool
}

// BindOAuthLogin resolves an exact plugin when an ID is supplied, or the existing default route otherwise.
func (h *Host) BindOAuthLogin(pluginID, portal string) *OAuthLoginRoute {
	generation := h.currentApplyGeneration()
	pluginID = pluginstore.CanonicalPluginID(pluginID)
	portal = normalizeProviderID(portal)
	record := h.authProviderRouteFromSnapshot(h.Snapshot(), portal, true, pluginID)
	if record == nil {
		return nil
	}
	token, ok := h.capturePluginOperationToken(*record, generation)
	if !ok {
		return nil
	}
	return &OAuthLoginRoute{host: h, record: *record, token: token, portal: portal, explicit: pluginID != ""}
}

func (r *OAuthLoginRoute) Current() bool {
	return r.host.pluginOperationTokenCurrent(r.token)
}

func (r *OAuthLoginRoute) Start(
	ctx context.Context,
	callbackURL string,
	metadata map[string]any,
) (pluginapi.AuthLoginStartResponse, bool, error) {
	if !r.Current() {
		return pluginapi.AuthLoginStartResponse{}, false, nil
	}
	response, handled, err := r.host.callStartLogin(ctx, r.record, r.portal, callbackURL, metadata)
	if !r.Current() {
		return pluginapi.AuthLoginStartResponse{}, false, nil
	}
	return response, handled, err
}

func (r *OAuthLoginRoute) Poll(
	ctx context.Context,
	state string,
	metadata map[string]any,
) (pluginapi.AuthLoginPollResponse, bool, error) {
	if !r.Current() {
		return pluginapi.AuthLoginPollResponse{}, false, nil
	}
	response, handled, err := r.host.callPollLogin(ctx, r.record, r.portal, state, metadata)
	if !r.Current() {
		return pluginapi.AuthLoginPollResponse{}, false, nil
	}
	return response, handled, err
}

func (r *OAuthLoginRoute) AllowsCredentialProvider(provider string) bool {
	if !r.Current() {
		return false
	}
	if provider != r.portal && (r.record.plugin.SchemaVersion < pluginabi.SchemaVersionMultiAuthProviders ||
		!slices.Contains(r.host.credentialProviderIDs(r.record, r.record.plugin.Capabilities.AuthProvider), provider)) {
		return false
	}
	if r.explicit {
		// Credential loads still resolve by provider, so another plugin's current data type cannot be saved here.
		owner := r.host.authProviderRecord(provider)
		if owner == nil || owner.id != r.record.id {
			return false
		}
	}
	return r.Current()
}
