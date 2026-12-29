package auth

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestPreviewRouteHonorsNativeCodexHintRestrictions(t *testing.T) {
	const model, alias = "gpt-6.2-sol", "preview-codex-hint"
	reg := registry.GetGlobalRegistry()
	credential := &Auth{
		ID: t.Name(), Provider: "codex",
		Attributes: map[string]string{"plan_type": "promax"},
		Metadata:   map[string]any{AttributeAuthKind: AuthKindOAuth},
	}
	t.Cleanup(func() { reg.UnregisterClient(credential.ID) })
	for _, tc := range []struct {
		name                      string
		userDefined, compat, home bool
	}{
		{name: "native"}, {name: "configured", userDefined: true},
		{name: "compatible", compat: true}, {name: "external target", home: true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				delete(credential.Attributes, homeUpstreamModelAttributeKey)
				if tc.home {
					credential.Attributes[homeUpstreamModelAttributeKey] = model
				}
				info := &registry.ModelInfo{
					ID: alias, CatalogName: model, ContextLength: 500_000, UserDefined: tc.userDefined,
					IsCompat: tc.compat,
				}
				reg.RegisterClient(credential.ID, credential.Provider, []*registry.ModelInfo{info})
				now := time.Now()
				route := reg.ModelRoutes(alias, now)[0]
				reason, _ := previewRouteBlock(credential, alias+"[1m]", route, now)
				if allowed := modelAcceptsContext1MTag(credential, info); (reason == "") != allowed {
					t.Fatalf("execution allowed=%v, preview reason=%q", allowed, reason)
				}
			},
		)
	}
}

func TestPreviewRouteDoesNotAdvanceSelectionOrExposeCredentials(t *testing.T) {
	const model = "preview-manager-alias"
	const provider = "openai-compatible-example"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	executor := &routeTraceTestExecutor{provider: provider}
	manager.RegisterExecutor(executor)
	reg := registry.GetGlobalRegistry()
	for i, id := range []string{"private-auth-a", "private-auth-b"} {
		reg.RegisterClient(
			id, provider, []*registry.ModelInfo{
				{
					ID: model, ContextLength: []int{32000, 1000000}[i], MaxCompletionTokens: 4096,
				},
			},
		)
		t.Cleanup(func() { reg.UnregisterClient(id) })
		_, err := manager.Register(
			WithSkipPersist(t.Context()), &Auth{
				ID: id, Provider: provider, Status: StatusActive,
				Attributes: map[string]string{
					"auth_kind": "apikey", "api_key": "private-provider-key", "priority": "7",
				},
				Metadata: map[string]any{"access_token": "private-token"},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	pick := func() string {
		t.Helper()
		selected, _, err := manager.PickNext(t.Context(), provider, model, coreexecutor.Options{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return selected.ID
	}
	snapshot := func() schedulerState {
		manager.scheduler.mu.Lock()
		defer manager.scheduler.mu.Unlock()
		return manager.scheduler.snapshotStateLocked()
	}
	first := pick()
	before := snapshot()
	now := time.Now()
	for _, route := range []string{model, model + "[1m]"} {
		preview := manager.PreviewRoute("", route, model, []string{provider}, now)
		got, err := json.Marshal(preview)
		if err != nil || strings.Contains(string(got), "private-") || preview.Capacity == nil ||
			len(preview.Candidates) != 2 || preview.Candidates[0].Priority != 7 {
			t.Fatalf("unexpected preview %s %v", got, err)
		}
		if route == model && preview.Capacity.ContextLength != 32000 ||
			route != model && (preview.Capacity.ContextLength != 1000000 ||
				preview.Candidates[0].Reason != "context_1m_unsupported") {
			t.Fatalf("capacity: %s", got)
		}
	}
	if !reflect.DeepEqual(before, snapshot()) || first == pick() || len(manager.modelPoolOffsets) > 0 ||
		len(executor.ExecuteCalls()) > 0 || len(executor.StreamCalls()) > 0 || len(executor.prepareCalls) > 0 {
		t.Fatal("preview changed selection or invoked an executor")
	}
	reg.SetModelQuotaExceeded("private-auth-a", model)
	preview := manager.PreviewRoute("", model, model, []string{provider}, now)
	if preview.Candidates[0].Reason != "quota" || !preview.Candidates[0].RetryAt.After(now) ||
		preview.Capacity == nil || preview.Capacity.ContextLength != 1000000 {
		t.Fatal(preview)
	}
}
