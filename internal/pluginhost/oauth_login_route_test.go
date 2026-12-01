package pluginhost

import (
	"context"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

type oauthCredentialProviderFixture struct {
	fakeAuthProvider
	credentials []string
}

func (p oauthCredentialProviderFixture) CredentialProviders() []string { return p.credentials }

func TestOAuthLoginCredentialOwnerAndRefresh(t *testing.T) {
	const portal = "shared-sso"
	var refreshed string
	fixture := func(id string, priority int, credentials ...string) capabilityRecord {
		return capabilityRecord{
			id: id, priority: priority,
			plugin: pluginapi.Plugin{
				SchemaVersion: pluginabi.SchemaVersionMultiAuthProviders,
				Capabilities: pluginapi.Capabilities{
					AuthProvider: oauthCredentialProviderFixture{
						credentials: credentials,
						fakeAuthProvider: fakeAuthProvider{
							identifier: portal,
							refreshAuth: func(
								_ context.Context,
								req pluginapi.AuthRefreshRequest,
							) (pluginapi.AuthRefreshResponse, error) {
								if req.OAuthProvider != portal || req.AuthProvider != "beta-data" {
									t.Fatalf("unexpected refresh identity: %s/%s", req.OAuthProvider, req.AuthProvider)
								}
								refreshed = id
								return pluginapi.AuthRefreshResponse{
									Auth: pluginapi.AuthData{Provider: req.AuthProvider},
								}, nil
							},
						},
					},
				},
			},
		}
	}
	host := newHostWithRecords(fixture("alpha", 20, "alpha-data"), fixture("beta", 10, "beta-data", "alpha-data"))
	host.applyGeneration = 1
	route := host.BindOAuthLogin("beta", portal)
	if route == nil || !route.AllowsCredentialProvider("beta-data") || route.AllowsCredentialProvider("alpha-data") {
		t.Fatal("the scoped login must reject a credential type currently owned by another plugin")
	}
	auth := host.AuthDataToCoreAuth(
		pluginapi.AuthData{
			Provider: "beta-data", ID: "fixture.json", Metadata: map[string]any{pluginOAuthPortalMetadataKey: portal},
		}, "", "fixture.json",
	)
	next, handled, err := host.refreshAuth(t.Context(), auth)
	if err != nil || !handled || next == nil || refreshed != "beta" ||
		next.Metadata[pluginOAuthPortalMetadataKey] != portal {
		t.Fatalf(
			"refresh did not retain the credential provider and portal: handled=%t plugin=%q error=%v", handled,
			refreshed, err,
		)
	}
}
