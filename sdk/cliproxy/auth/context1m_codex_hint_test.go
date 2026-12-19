package auth

import (
	"fmt"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestCodexOAuthModelContextRetainsSelectedSnapshot(t *testing.T) {
	const model = "gpt-6.2-sol"
	for _, tagged := range []bool{false, true} {
		for _, scenario := range []struct {
			name      string
			limit     int
			alias     bool
			intercept bool
		}{
			{name: "native catalog"},
			{name: "explicit million", limit: 1_000_000},
			{name: "prefixed alias", limit: 1_000_000, alias: true},
			{name: "explicit low", limit: 128_000},
			{name: "intercepted explicit million", limit: 1_000_000, intercept: true},
			{name: "intercepted explicit low", limit: 128_000, intercept: true},
		} {
			t.Run(
				fmt.Sprintf("%s/tagged=%t", scenario.name, tagged), func(t *testing.T) {
					credential := &Auth{
						ID: t.Name(), Provider: "codex", Prefix: "tenant",
						Attributes: map[string]string{"auth_kind": "oauth", "plan_type": "promax"},
					}
					route, upstream := model, model
					if scenario.alias {
						route = "tenant/public-sol"
					}
					if scenario.intercept {
						upstream = "gpt-6.1-sol"
					}
					models := registry.GetCodexModelsForPlan("promax", false)
					for _, info := range models {
						if info.ID == upstream && scenario.limit > 0 {
							info.ContextLength, info.MaxContextLength = scenario.limit, scenario.limit
							if scenario.alias {
								clone := *info
								clone.ID, clone.CatalogName = route, upstream
								models = append(models, &clone)
								info.ContextLength, info.MaxContextLength = 128_000, 128_000
							}
						}
					}
					reg := registry.GetGlobalRegistry()
					reg.RegisterClient(credential.ID, credential.Provider, models)
					t.Cleanup(func() { reg.UnregisterClient(credential.ID) })
					if tagged {
						route += "[1m](high)"
						upstream += "[1m](high)"
					}
					original := core.Request{Model: upstream, Metadata: map[string]any{"caller": "retained"}}
					bound, err := attachResolvedAPIKeyModelInfo(original, credential, route, upstream)
					if tagged && scenario.limit > 0 && scenario.limit < context1MMinimumTokens {
						requireContext1MModelSupportError(t, err)
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					selected, ok := ResolvedModelInfo(bound)
					wantContext := scenario.limit
					if wantContext == 0 {
						wantContext = 500_000
					}
					if !ok || selected.ID != thinking.ParseSuffix(upstream).ModelName ||
						selected.ContextLength != wantContext || selected.MaxContextLength != scenario.limit {
						t.Fatalf(
							"selected snapshot=%+v want context=%d maximum=%d", selected, wantContext, scenario.limit,
						)
					}
					if bound.Metadata["caller"] != "retained" || len(original.Metadata) != 1 {
						t.Fatalf("metadata isolation lost: bound=%v caller=%v", bound.Metadata, original.Metadata)
					}
					if scenario.alias {
						published := reg.GetModelInfoForClient(credential.ID, "tenant/public-sol")
						if published.ID != "tenant/public-sol" || published.MaxContextLength != scenario.limit {
							t.Fatalf("published alias changed: %+v", published)
						}
					}
				},
			)
		}
	}
}

func TestCodexOAuthContext1MFinalTargetRetainsConfiguredSnapshot(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		limit       int
		alias       bool
		userDefined bool
		compat      bool
	}{
		{name: "explicit low", limit: 128_000},
		{name: "explicit million", limit: 1_000_000},
		{name: "prefixed target alias low", limit: 128_000, alias: true},
		{name: "prefixed target alias million", limit: 1_000_000, alias: true},
		{name: "user defined target", userDefined: true},
		{name: "compatibility target", compat: true},
		{name: "native catalog"},
	} {
		t.Run(
			scenario.name, func(t *testing.T) {
				const source, target = "gpt-6.2-sol", "gpt-6.1-sol"
				credential := &Auth{
					ID: t.Name(), Provider: "codex", Prefix: "tenant",
					Attributes: map[string]string{"auth_kind": "oauth", "plan_type": "promax"},
				}
				models := registry.GetCodexModelsForPlan("promax", false)
				for _, info := range models {
					if info.ID == target {
						info.UserDefined, info.IsCompat = scenario.userDefined, scenario.compat
						if scenario.limit > 0 {
							info.ContextLength, info.MaxContextLength = scenario.limit, scenario.limit
						}
						if scenario.alias {
							info.ID, info.CatalogName = "tenant/target-sol", target
						}
					}
				}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(credential.ID, credential.Provider, models)
				t.Cleanup(func() { reg.UnregisterClient(credential.ID) })
				original, err := attachResolvedAPIKeyModelInfo(
					core.Request{Model: source + "[1m]"}, credential, source+"[1m]", source,
				)
				if err != nil {
					t.Fatal(err)
				}
				bound, err := BindFinalModelContext(original, credential, source+"[1m]", target)
				if scenario.limit > 0 && scenario.limit < context1MMinimumTokens ||
					scenario.userDefined || scenario.compat {
					requireContext1MModelSupportError(t, err)
					return
				}
				selected, ok := ResolvedModelInfo(bound)
				wantContext := scenario.limit
				if wantContext == 0 {
					wantContext = 500_000
				}
				if err != nil || !ok || selected.ID != target ||
					selected.ContextLength != wantContext || selected.MaxContextLength != scenario.limit {
					t.Fatalf(
						"final snapshot=%+v error=%v want context=%d maximum=%d", selected, err, wantContext,
						scenario.limit,
					)
				}
				previous, _ := ResolvedModelInfo(original)
				if previous.ID != source || previous.ContextLength != 500_000 || previous.MaxContextLength != 0 {
					t.Fatalf("original snapshot changed: %+v", previous)
				}
			},
		)
	}
}

func TestContext1MNativeCodexHintPreservesExplicitCapabilityChecks(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		provider   string
		kind       string
		endpoint   string
		model      string
		context    int
		maxContext int
		userModel  bool
		compat     bool
		home       bool
		allowed    bool
	}{
		{name: "native catalog", allowed: true},
		{name: "explicit native endpoint", endpoint: "https://chatgpt.com/backend-api/codex/", allowed: true},
		{name: "unknown native model", model: "unknown-context-target"},
		{name: "custom endpoint", endpoint: "https://codex.synthetic.invalid/v1"},
		{name: "api key credential", kind: "api_key"},
		{name: "native Claude", provider: "claude"},
		{name: "Home selected model", home: true},
		{name: "explicit low maximum", maxContext: 128_000},
		{name: "user defined model", userModel: true},
		{name: "compatibility model", compat: true},
		{name: "explicit one million", maxContext: 1_000_000, userModel: true, allowed: true},
		{name: "native one million", provider: "claude", context: 1_000_000, allowed: true},
	} {
		t.Run(
			scenario.name, func(t *testing.T) {
				provider, kind, model, limit := scenario.provider, scenario.kind, scenario.model, scenario.context
				if provider == "" {
					provider = "codex"
				}
				if kind == "" {
					kind = "oauth"
				}
				if model == "" {
					model = "gpt-6.2-sol"
				}
				if limit == 0 {
					limit = 500_000
				}
				credential := &Auth{
					Provider: provider, Attributes: map[string]string{
						"auth_kind": kind, "plan_type": "promax", "base_url": scenario.endpoint,
					},
				}
				if scenario.home {
					credential.Attributes[homeUpstreamModelAttributeKey] = model
				}
				info := &registry.ModelInfo{
					ID: model, ContextLength: limit, MaxContextLength: scenario.maxContext,
					UserDefined: scenario.userModel, IsCompat: scenario.compat,
				}
				if got := modelAcceptsContext1MTag(credential, info); got != scenario.allowed {
					t.Fatalf("accepted=%t want=%t", got, scenario.allowed)
				}
				request := attachResolvedModelInfo(
					core.Request{Model: model + "[1m]"}, resolvedCodexOAuthModelInfoMetadataKey, info,
				)
				bound, err := BindFinalModelContext(request, credential, request.Model, model)
				if (err == nil) != scenario.allowed {
					t.Fatalf("final target error=%v allowed=%t", err, scenario.allowed)
				}
				if err == nil {
					selected, ok := ResolvedModelInfo(bound)
					if !ok || selected.ContextLength != limit || selected.MaxContextLength != scenario.maxContext {
						t.Fatalf("context hint changed limits: %+v", selected)
					}
				}
			},
		)
	}
	credential := &Auth{Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth", "plan_type": "promax"}}
	for _, info := range []*registry.ModelInfo{nil, {ID: "gpt-6.2-sol"}} {
		if modelAcceptsContext1MTag(credential, info) {
			t.Fatalf("missing capability metadata accepted: %+v", info)
		}
	}
}
