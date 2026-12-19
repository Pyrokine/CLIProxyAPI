package pluginhost

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func (h *Host) serveManagementHTTP(w http.ResponseWriter, r *http.Request) bool {
	if h == nil || w == nil || r == nil || r.URL == nil {
		return false
	}
	handler := h.ResolveManagementRoute(r.Method, r.URL.Path)
	if handler == nil {
		return false
	}
	handler(w, r)
	return true
}

func TestRegisterManagementRoutesSkipsReservedAndUsesPriority(t *testing.T) {
	high := &managementPluginDouble{
		routes: []pluginapi.ManagementRoute{
			{
				Method: http.MethodGet, Path: "/config", Handler: managementHandlerFunc(
					func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
						return pluginapi.ManagementResponse{Body: []byte("reserved")}, nil
					},
				),
			},
			{
				Method: http.MethodGet, Path: "/plugins/shared/status", Handler: managementHandlerFunc(
					func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
						return pluginapi.ManagementResponse{Body: []byte("high")}, nil
					},
				),
			},
		},
	}
	low := &managementPluginDouble{
		routes: []pluginapi.ManagementRoute{
			{
				Method: http.MethodGet, Path: "/plugins/shared/status", Handler: managementHandlerFunc(
					func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
						return pluginapi.ManagementResponse{Body: []byte("low")}, nil
					},
				),
			},
			{
				Method: http.MethodPost, Path: "plugins/low/run", Handler: managementHandlerFunc(
					func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
						return pluginapi.ManagementResponse{
							StatusCode: http.StatusAccepted,
							Body:       []byte("low-only"),
						}, nil
					},
				),
			},
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "low", priority: 1, plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{ManagementAPI: low}},
		},
		capabilityRecord{
			id: "high", priority: 10,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{ManagementAPI: high}},
		},
	)
	host.RegisterManagementRoutes(
		context.Background(), map[string]struct{}{
			"GET /v0/management/config": {},
		},
	)

	if host.ResolveManagementRoute(http.MethodGet, "/v0/management/plugins/shared/status") == nil {
		t.Fatal("registered management route did not resolve")
	}
	if host.ResolveManagementRoute(http.MethodGet, "/v0/management/config") != nil {
		t.Fatal("reserved management route resolved to a plugin")
	}

	req := httptest.NewRequest(http.MethodGet, "/v0/management/plugins/shared/status", nil)
	rec := httptest.NewRecorder()
	if !host.serveManagementHTTP(rec, req) {
		t.Fatal("serveManagementHTTP() = false, want true")
	}
	if rec.Body.String() != "high" {
		t.Fatalf("Body = %q, want high", rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v0/management/plugins/low/run", nil)
	rec = httptest.NewRecorder()
	if !host.serveManagementHTTP(rec, req) {
		t.Fatal("serveManagementHTTP() for low route = false, want true")
	}
	if rec.Code != http.StatusAccepted || rec.Body.String() != "low-only" {
		t.Fatalf("response = %d %q, want 202 low-only", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v0/management/config", nil)
	rec = httptest.NewRecorder()
	if host.serveManagementHTTP(rec, req) {
		t.Fatal("reserved route was served by plugin")
	}
}

func TestServeManagementPreservesRawJSONForLegacyAndSchemaSix(t *testing.T) {
	const rawJSON = `{"prompt":"Analyze <input> & preserve > output"}`
	for _, schemaVersion := range []uint32{0, pluginabi.SchemaVersionRawManagementResponse} {
		t.Run(
			fmt.Sprintf("schema-%d", schemaVersion), func(t *testing.T) {
				plugin := validTestPlugin("raw-json")
				plugin.Capabilities = pluginapi.Capabilities{ManagementAPI: &managementPluginDouble{}}
				lookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
				lookup.schemaVersion = schemaVersion
				lookup.schemaVersionSet = true
				lookup.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
					pluginabi.MethodManagementRegister: func(context.Context, []byte) ([]byte, error) {
						return marshalRPCResult(
							rpcManagementRegistrationResponse{
								Routes: []pluginapi.ManagementRoute{
									{
										Method: http.MethodGet,
										Path:   "/plugins/raw-json/config",
									},
								},
							},
						)
					},
					pluginabi.MethodManagementHandle: func(context.Context, []byte) ([]byte, error) {
						return marshalRPCResult(
							pluginapi.ManagementResponse{
								Headers: http.Header{"Content-Type": {"application/json"}},
								Body:    []byte(rawJSON),
							},
						)
					},
				}
				registered, errRegister := registerRPCPlugin(
					context.Background(), New(), "raw-json", lookup, pluginabi.MethodPluginRegister, nil,
				)
				if errRegister != nil {
					t.Fatalf("registerRPCPlugin() error = %v", errRegister)
				}
				host := newHostWithRecords(capabilityRecord{id: "raw-json", plugin: registered})
				host.RegisterManagementRoutes(context.Background(), nil)
				recorder := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodGet, "/v0/management/plugins/raw-json/config", nil)
				if !host.serveManagementHTTP(recorder, request) {
					t.Fatal("serveManagementHTTP() = false, want true")
				}
				if recorder.Body.String() != rawJSON {
					t.Fatalf("body = %q, want raw %q", recorder.Body.String(), rawJSON)
				}
			},
		)
	}
}

func TestRegisterManagementRoutesDropsResultsAfterRuntimeInvalidation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	host := newHostWithRecords(
		capabilityRecord{
			id: "stale-management",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ManagementAPI: &managementPluginDouble{
						register: func(
							context.Context,
							pluginapi.ManagementRegistrationRequest,
						) (pluginapi.ManagementRegistrationResponse, error) {
							close(started)
							<-release
							return pluginapi.ManagementRegistrationResponse{
								Routes: []pluginapi.ManagementRoute{
									{
										Method: http.MethodGet,
										Path:   "/plugins/stale/status",
										Handler: managementHandlerFunc(
											func(
												context.Context,
												pluginapi.ManagementRequest,
											) (pluginapi.ManagementResponse, error) {
												return pluginapi.ManagementResponse{}, nil
											},
										),
									},
								},
							}, nil
						},
					},
				},
			},
		},
	)

	done := make(chan struct{})
	go func() {
		host.RegisterManagementRoutes(context.Background(), nil)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("management registration did not start")
	}
	host.InvalidateRuntime()
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("management registration did not finish")
	}
	if host.ResolveManagementRoute(http.MethodGet, "/v0/management/plugins/stale/status") != nil {
		t.Fatal("stale management route was published after runtime invalidation")
	}
}

func TestManagementRouteRegistrationAndInvocationStayOnOneGeneration(t *testing.T) {
	const path = "/v0/management/fixture"
	var calls, builds atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	plugin := &managementPluginDouble{
		register: func(context.Context, pluginapi.ManagementRegistrationRequest) (
			pluginapi.ManagementRegistrationResponse, error,
		) {
			build := builds.Add(1)
			if build == 1 {
				close(started)
				<-release
			}
			return pluginapi.ManagementRegistrationResponse{
				Routes: []pluginapi.ManagementRoute{
					{
						Method: "POST", Path: path,
						Handler: managementHandlerFunc(
							func(_ context.Context, request pluginapi.ManagementRequest) (
								pluginapi.ManagementResponse, error,
							) {
								calls.Add(1)
								if request.Headers.Get("Authorization") != "" ||
									request.Headers.Get("X-Management-Key") != "" {
									t.Error("management authentication was forwarded to plugin")
								}
								return pluginapi.ManagementResponse{Body: []byte(fmt.Sprint(build))}, nil
							},
						),
					},
				},
			}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "fixture", plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{ManagementAPI: plugin},
			},
		},
	)
	done := make(chan struct{})
	go func() { defer close(done); host.RegisterManagementRoutes(t.Context(), nil) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first registration did not start")
	}
	host.RegisterManagementRoutes(t.Context(), nil)
	close(release)
	<-done
	saved := host.ResolveManagementRoute("POST", path)
	if saved == nil {
		t.Fatal("missing route")
	}
	request := httptest.NewRequest("POST", path, nil)
	request.Header.Set("Authorization", "Bearer fixture")
	request.Header.Set("X-Management-Key", "fixture")
	response := httptest.NewRecorder()
	saved(response, request)
	if response.Body.String() != "2" {
		t.Fatal("older registration replaced the newer one")
	}
	request = httptest.NewRequest("POST", path, nil)
	request.Body = &managementBodyReader{
		Reader: strings.NewReader("fixture"), onRead: func() {
			host.RegisterManagementRoutes(t.Context(), nil)
		},
	}
	response = httptest.NewRecorder()
	saved(response, request)
	if response.Code != http.StatusConflict || calls.Load() != 1 {
		t.Fatal("route changed during body read")
	}
	response = httptest.NewRecorder()
	saved(response, httptest.NewRequest("POST", path, nil))
	if response.Code != http.StatusConflict || calls.Load() != 1 {
		t.Fatal("retired route executed")
	}
}

type managementBodyReader struct {
	*strings.Reader
	onRead func()
}

func (r *managementBodyReader) Read(data []byte) (int, error) {
	if r.onRead != nil {
		r.onRead()
		r.onRead = nil
	}
	return r.Reader.Read(data)
}
func (*managementBodyReader) Close() error { return nil }

func TestManagementRouteRejectsInvalidAndReservedPaths(t *testing.T) {
	handler := managementHandlerFunc(
		func(context.Context, pluginapi.ManagementRequest) (
			pluginapi.ManagementResponse, error,
		) {
			return pluginapi.ManagementResponse{}, nil
		},
	)
	for _, path := range []string{"/a/./b", "/a//b", "/a/../b", "/a%2Fb", "/a?x", "/a#y", "/a\\b", "/a\x00b"} {
		if _, _, ok := normalizeManagementRoute(pluginapi.ManagementRoute{Path: path, Handler: handler}); ok {
			t.Fatalf("accepted path: %q", path)
		}
	}
	reserved := map[string]struct{}{"POST /v0/management/plugins/:id/run": {}, "GET /v0/management/files/*rest": {}}
	if !managementRouteReserved(reserved, "POST", "/v0/management/plugins/x/run") ||
		!managementRouteReserved(reserved, "GET", "/v0/management/files/a/b") ||
		managementRouteReserved(reserved, "GET", "/v0/management/plugins/x/run") ||
		managementRouteReserved(reserved, "POST", "/v0/management/plugins/x/run/child") {
		t.Fatal("reserved method or path matched incorrectly")
	}
}

func TestRetiredManagementHandlerPanicLeavesReplacementActive(t *testing.T) {
	host := New()
	plugin := &managementPluginDouble{}
	register := func(handler managementHandlerFunc) {
		plugin.routes = []pluginapi.ManagementRoute{{Method: "GET", Path: "/status", Handler: handler}}
		host.snapshot.Store(
			&Snapshot{
				enabled: true, records: []capabilityRecord{
					{
						id:     "fixture",
						plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{ManagementAPI: plugin}},
					},
				},
			},
		)
		host.RegisterManagementRoutes(t.Context(), nil)
	}
	register(
		func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
			host.InvalidateRuntime()
			register(
				func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
					return pluginapi.ManagementResponse{Body: []byte("active")}, nil
				},
			)
			panic("retired")
		},
	)
	for _, status := range []int{http.StatusBadGateway, http.StatusOK} {
		response := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/v0/management/status", nil)
		if !host.serveManagementHTTP(response, req) || response.Code != status || host.isPluginFused("fixture") {
			t.Fatalf("retired panic affected replacement: %d", response.Code)
		}
	}
}

func TestManagementHandlerPanicFusesPlugin(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "panic",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ManagementAPI: &managementPluginDouble{
						routes: []pluginapi.ManagementRoute{
							{
								Method: http.MethodGet,
								Path:   "/plugins/panic",
								Handler: managementHandlerFunc(
									func(context.Context, pluginapi.ManagementRequest) (
										pluginapi.ManagementResponse,
										error,
									) {
										panic("boom")
									},
								),
							},
						},
					},
				},
			},
		},
	)
	host.RegisterManagementRoutes(context.Background(), nil)

	req := httptest.NewRequest(http.MethodGet, "/v0/management/plugins/panic", nil)
	rec := httptest.NewRecorder()
	if !host.serveManagementHTTP(rec, req) {
		t.Fatal("serveManagementHTTP() = false, want true")
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if !host.isPluginFused("panic") {
		t.Fatal("plugin was not fused after panic")
	}
}

func TestServeResourceHTTPDispatchesPluginResource(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "resource",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ManagementAPI: &managementPluginDouble{
						resources: []pluginapi.ResourceRoute{
							{
								Path:        "/status",
								Menu:        "Status",
								Description: "Shows plugin status.",
								Handler: managementHandlerFunc(
									func(
										_ context.Context,
										req pluginapi.ManagementRequest,
									) (pluginapi.ManagementResponse, error) {
										if req.Path != "/v0/resource/plugins/resource/status" {
											t.Fatalf(
												"resource request path = %q, want normalized resource path", req.Path,
											)
										}
										if got := req.Headers.Get("Authorization"); got != "" {
											t.Fatalf("resource Authorization header = %q, want empty", got)
										}
										if got := req.Headers.Get("X-Management-Key"); got != "" {
											t.Fatalf("resource X-Management-Key header = %q, want empty", got)
										}
										if got := req.Headers.Get("Cookie"); got != "plugin_state=ok" {
											t.Fatalf("resource Cookie header = %q, want plugin_state=ok", got)
										}
										return pluginapi.ManagementResponse{
											Headers: http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
											Body:    []byte("<!doctype html><title>resource</title>"),
										}, nil
									},
								),
							},
						},
					},
				},
			},
		},
	)
	host.RegisterManagementRoutes(context.Background(), nil)

	if !host.HasResourceRoute(http.MethodGet, "/v0/resource/plugins/resource/status") {
		t.Fatal("HasResourceRoute() = false for registered resource route")
	}
	if host.HasResourceRoute(http.MethodPost, "/v0/resource/plugins/resource/status") {
		t.Fatal("HasResourceRoute() = true for non-GET resource route")
	}

	req := httptest.NewRequest(http.MethodGet, "/v0/resource/plugins/resource/status", nil)
	req.Header.Set("Authorization", "Bearer management-key")
	req.Header.Set("X-Management-Key", "management-key")
	req.AddCookie(&http.Cookie{Name: "cpa_plugin_resource_session", Value: "resource-session"})
	req.AddCookie(&http.Cookie{Name: "plugin_state", Value: "ok"})
	rec := httptest.NewRecorder()
	if !host.ServeResourceHTTP(rec, req) {
		t.Fatal("ServeResourceHTTP() = false, want true")
	}
	if rec.Code != http.StatusOK || rec.Body.String() != "<!doctype html><title>resource</title>" {
		t.Fatalf("response = %d %q, want 200 html", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want text/html; charset=utf-8", got)
	}
}

func TestLegacyGETManagementMenuRegistersAsResource(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "legacy",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ManagementAPI: &managementPluginDouble{
						routes: []pluginapi.ManagementRoute{
							{
								Method:      http.MethodGet,
								Path:        "/plugins/legacy/status",
								Menu:        "Legacy Status",
								Description: "Shows legacy plugin status.",
								Handler: managementHandlerFunc(
									func(context.Context, pluginapi.ManagementRequest) (
										pluginapi.ManagementResponse,
										error,
									) {
										return pluginapi.ManagementResponse{Body: []byte("legacy")}, nil
									},
								),
							},
						},
					},
				},
			},
		},
	)
	host.RegisterManagementRoutes(context.Background(), nil)

	managementReq := httptest.NewRequest(http.MethodGet, "/v0/management/plugins/legacy/status", nil)
	managementRec := httptest.NewRecorder()
	if host.serveManagementHTTP(managementRec, managementReq) {
		t.Fatal("legacy menu route was served as Management API route")
	}

	resourceReq := httptest.NewRequest(http.MethodGet, "/v0/resource/plugins/legacy/status", nil)
	resourceRec := httptest.NewRecorder()
	if !host.ServeResourceHTTP(resourceRec, resourceReq) {
		t.Fatal("legacy menu route was not served as resource route")
	}
	if resourceRec.Body.String() != "legacy" {
		t.Fatalf("resource body = %q, want legacy", resourceRec.Body.String())
	}
}

func TestRegisteredPluginsIncludesResourceMenus(t *testing.T) {
	plugin := &managementPluginDouble{
		routes: []pluginapi.ManagementRoute{
			{
				Method: http.MethodGet,
				Path:   "/plugins/menu/hidden",
				Handler: managementHandlerFunc(
					func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
						return pluginapi.ManagementResponse{}, nil
					},
				),
			},
		},
		resources: []pluginapi.ResourceRoute{
			{
				Path:        "/status",
				Menu:        "Status",
				Description: "Shows plugin status.",
				Handler: managementHandlerFunc(
					func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
						return pluginapi.ManagementResponse{}, nil
					},
				),
			},
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "menu",
			meta: pluginapi.Metadata{
				Name: "menu", Version: "1.0.0", Author: "test",
				GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
			},
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{ManagementAPI: plugin}},
		},
	)
	host.RegisterManagementRoutes(context.Background(), nil)

	plugins := host.RegisteredPlugins()
	if len(plugins) != 1 {
		t.Fatalf("RegisteredPlugins() len = %d, want 1", len(plugins))
	}
	if len(plugins[0].Menus) != 1 {
		t.Fatalf("RegisteredPlugins()[0].Menus = %#v, want one visible GET menu", plugins[0].Menus)
	}
	menu := plugins[0].Menus[0]
	if menu.Path != "/v0/resource/plugins/menu/status" || menu.Menu != "Status" ||
		menu.Description != "Shows plugin status." {
		t.Fatalf("menu = %#v, want normalized status menu", menu)
	}
}

type managementPluginDouble struct {
	routes    []pluginapi.ManagementRoute
	resources []pluginapi.ResourceRoute
	register  func(
		context.Context,
		pluginapi.ManagementRegistrationRequest,
	) (pluginapi.ManagementRegistrationResponse, error)
}

func (p *managementPluginDouble) RegisterManagement(
	ctx context.Context,
	req pluginapi.ManagementRegistrationRequest,
) (pluginapi.ManagementRegistrationResponse, error) {
	if p.register != nil {
		return p.register(ctx, req)
	}
	return pluginapi.ManagementRegistrationResponse{Routes: p.routes, Resources: p.resources}, nil
}

type managementHandlerFunc func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error)

func (f managementHandlerFunc) HandleManagement(
	ctx context.Context,
	req pluginapi.ManagementRequest,
) (pluginapi.ManagementResponse, error) {
	return f(ctx, req)
}
