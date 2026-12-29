package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	"github.com/gin-gonic/gin"
)

type alphaScopeObserver struct {
	e8AlphaSearchRouter
	selection, after map[string]any
}

func (o *alphaScopeObserver) Pick(
	_ context.Context,
	_, _ string,
	opts coreexecutor.Options,
	candidates []*auth.Auth,
) (*auth.Auth, error) {
	o.selection = opts.Metadata
	return candidates[0], nil
}

func (o *alphaScopeObserver) InterceptRequestAfterAuth(
	_ context.Context,
	req pluginapi.RequestInterceptRequest,
) pluginapi.RequestInterceptResponse {
	o.after = req.Metadata
	return pluginapi.RequestInterceptResponse{}
}

func runAlphaSearchForCaller(t *testing.T, server *Server, router codexAlphaSearchRequestRouter, path, caller string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"id":"shared","model":"search-model"}`))
	if caller != "" {
		c.Set("apiKey", caller)
	}
	server.codexAlphaSearchWithRouter(c, router)
	if recorder.Code != http.StatusOK {
		t.Fatalf("search returned %d, want 200", recorder.Code)
	}
}

func TestCodexAlphaSearchSeparatesCallerBindings(t *testing.T) {
	server := newTestServer(t)
	t.Cleanup(server.quotaScheduler.Stop)
	executor := &c02SearchExecutor{}
	selector := auth.NewSessionAffinitySelector(&auth.RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	server.handlers.AuthManager.SetSelector(selector)
	server.handlers.AuthManager.RegisterExecutor(executor)
	for _, id := range []string{"search-a", "search-b"} {
		registerC02Credential(
			t, server, &auth.Auth{
				ID: id, Provider: "codex", Status: auth.StatusActive,
				Metadata: map[string]any{"access_token": "fixture-" + id},
			}, "search-model",
		)
	}
	for _, caller := range []string{"caller-a", "caller-b", "caller-b", "caller-a"} {
		runAlphaSearchForCaller(t, server, nil, "/backend-api/codex/alpha/search", caller)
	}
	ids := executor.selectedAuthIDs()
	if len(ids) != 4 || ids[0] == ids[1] || ids[1] != ids[2] || ids[0] != ids[3] {
		t.Fatalf("shared session did not keep separate caller bindings: %v", ids)
	}
}

func TestCodexAlphaSearchUsesCallerScopeThroughoutRouting(t *testing.T) {
	server := newTestServer(t)
	t.Cleanup(server.quotaScheduler.Stop)
	executor := &c02SearchExecutor{}
	server.handlers.AuthManager.RegisterExecutor(executor)
	registerC02Credential(
		t, server, &auth.Auth{
			ID: "search-scope", Provider: "codex", Status: auth.StatusActive,
			Metadata: map[string]any{"access_token": "fixture-token"},
		}, "search-model",
	)
	for _, caller := range []string{"caller-a", "caller-b", ""} {
		observer := &alphaScopeObserver{}
		server.handlers.AuthManager.SetSelector(observer)
		runAlphaSearchForCaller(t, server, observer, "/v1/alpha/search?filter=private", caller)
		if len(observer.requests) != 1 {
			t.Fatalf("intercepted=%d, want 1", len(observer.requests))
		}
		for stage, metadata := range map[string]map[string]any{
			"before": observer.requests[0].Metadata, "selection": observer.selection, "after": observer.after,
		} {
			value, ok := metadata[coreexecutor.CallerScopeMetadataKey]
			if ok != (caller != "") || ok && value != session.CallerScope(caller) {
				t.Errorf("incorrect caller scope at %s", stage)
			}
			if metadata[coreexecutor.RequestPathMetadataKey] != "/v1/alpha/search" {
				t.Errorf("incorrect request path at %s", stage)
			}
		}
		request, body := executor.snapshot()
		if request == nil || request.Header.Get("X-Session-ID") != "" || request.Header.Get("Caller-Scope") != "" ||
			strings.Contains(string(body), "caller_scope") {
			t.Fatal("selection metadata was forwarded to upstream")
		}
	}
}
