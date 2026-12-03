package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestQuotaFetchHostHTTPUsesSelectedProxy(t *testing.T) {
	endpoint := func(route string) string {
		server := httptest.NewServer(
			http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("X-Synthetic-Route", route)
					w.WriteHeader(http.StatusNoContent)
				},
			),
		)
		t.Cleanup(server.Close)
		return server.URL
	}
	origin, globalProxy, credentialProxy := endpoint("direct"), endpoint("global"), endpoint("credential")
	const pluginID = "synthetic-quota"
	for _, mode := range []string{"native", "RPC"} {
		t.Run(
			mode, func(t *testing.T) {
				host := newHostWithRecords()
				host.runtimeConfig = &config.Config{SDKConfig: config.SDKConfig{ProxyURL: globalProxy}}
				plugin := validTestPlugin(pluginID)
				plugin.Capabilities.QuotaProvider = quotaProviderStub{
					identifier: pluginID,
					fetch: func(_ context.Context, req pluginapi.QuotaFetchRequest) (
						pluginapi.QuotaFetchResponse,
						error,
					) {
						ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
						defer cancel()
						result, err := req.HTTPClient.Do(ctx, pluginapi.HTTPRequest{URL: origin})
						if err != nil {
							return pluginapi.QuotaFetchResponse{}, err
						}
						return pluginapi.QuotaFetchResponse{
							Subscription: &pluginapi.QuotaSubscription{Plan: result.Headers.Get("X-Synthetic-Route")},
						}, nil
					},
					reset: func(context.Context, pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error) {
						t.Fatal("read-only quota fetch invoked reset")
						return pluginapi.QuotaResetResponse{}, nil
					},
				}
				if mode == "RPC" {
					lookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
					lookup.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
						pluginabi.MethodQuotaIdentifier: func(context.Context, []byte) ([]byte, error) {
							return marshalRPCResult(rpcIdentifierResponse{Identifier: pluginID})
						},
						pluginabi.MethodQuotaFetch: func(_ context.Context, raw []byte) ([]byte, error) {
							var req rpcQuotaFetchRequest
							if err := json.Unmarshal(raw, &req); err != nil {
								return nil, err
							}
							if req.HostCallbackID == "" || req.HTTPClient != nil || bytes.Contains(
								raw, []byte(credentialProxy),
							) {
								t.Fatal("RPC quota request lacks a callback or exposes host-local transport data")
							}
							ctx := withHostCallbackPluginID(context.Background(), pluginID)
							callback, err := json.Marshal(
								rpcHostHTTPRequest{
									HostCallbackID: req.HostCallbackID, URL: origin,
								},
							)
							if err != nil {
								return nil, err
							}
							normal, err := host.callFromPlugin(ctx, pluginabi.MethodHostHTTPDo, callback)
							if err != nil {
								return nil, err
							}
							plain, err := decodeRPCEnvelope[pluginapi.HTTPResponse](normal)
							if err != nil {
								return nil, err
							}
							stream, err := host.callFromPlugin(ctx, pluginabi.MethodHostHTTPDoStream, callback)
							if err != nil {
								return nil, err
							}
							streamed, err := decodeRPCEnvelope[rpcHostHTTPStreamResponse](stream)
							if err != nil {
								return nil, err
							}
							const routeHeader = "X-Synthetic-Route"
							route := plain.Headers.Get(routeHeader)
							if http.Header(streamed.Headers).Get(routeHeader) != route {
								t.Fatal("RPC HTTP and stream callbacks followed different routes")
							}
							return marshalRPCResult(
								pluginapi.QuotaFetchResponse{
									Subscription: &pluginapi.QuotaSubscription{Plan: route},
								},
							)
						},
					}
					var err error
					plugin, err = registerRPCPlugin(
						t.Context(), host, pluginID, lookup, pluginabi.MethodPluginRegister, nil,
					)
					if err != nil {
						t.Fatal(err)
					}
				}
				host.snapshot.Store(
					&Snapshot{
						enabled: true, records: []capabilityRecord{{id: pluginID, plugin: plugin}},
					},
				)
				for _, test := range []struct {
					name, proxy, want string
					explicitPlugin    bool
				}{
					{name: "credential over global", proxy: credentialProxy, want: "credential"},
					{name: "global inheritance", want: "global"},
					{name: "explicit direct", proxy: "direct", want: "direct", explicitPlugin: true},
					{name: "invalid credential does not fallback", proxy: "invalid", explicitPlugin: true},
				} {
					t.Run(
						test.name, func(t *testing.T) {
							ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
							defer cancel()
							ctx = WithQuotaFetchProxyURL(ctx, test.proxy)
							req := pluginapi.QuotaFetchRequest{Provider: pluginID, AuthID: "synthetic-credential"}
							var response pluginapi.QuotaFetchResponse
							var handled bool
							var err error
							if test.explicitPlugin {
								response, handled, err = host.FetchQuotaByPlugin(ctx, pluginID, req)
							} else {
								response, handled, err = host.FetchQuota(ctx, req)
							}
							if test.want == "" {
								if !handled || err == nil {
									t.Fatalf("invalid credential proxy: handled=%v error=%v", handled, err)
								}
								return
							}
							if err != nil || !handled {
								t.Fatalf("quota fetch: handled=%v error=%v", handled, err)
							}
							if sub := response.Subscription; sub == nil || sub.Plan != test.want {
								t.Fatalf("quota route = %+v, want %s", sub, test.want)
							}
						},
					)
				}
			},
		)
	}
}
