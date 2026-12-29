package registry

import (
	"testing"
	"time"
)

func TestModelRoutesIntersectAvailableClientsWithoutChangingExecutionMetadata(t *testing.T) {
	r := newTestModelRegistry()
	const model = "shared-preview"
	register := func(id, provider string, context, output int) {
		r.RegisterClient(
			id, provider, []*ModelInfo{
				{
					ID: model, ContextLength: context, MaxCompletionTokens: output, OwnedBy: provider,
					Thinking: &ThinkingSupport{Levels: []string{"high"}}, SupportedParameters: []string{"temperature"},
				},
			},
		)
	}
	register("small", "openai-compatible-first", 32000, 8192)
	register("large", "openai-compatible-other", 128000, 4096)
	check := func(context, output any) {
		t.Helper()
		models := r.GetAvailableModels("openai")
		if len(models) != 1 || models[0]["context_length"] != context || models[0]["max_completion_tokens"] != output ||
			models[0]["thinking"] == nil || models[0]["supported_parameters"] == nil {
			t.Fatalf("expected %v/%v, got %+v", context, output, models)
		}
	}
	check(32000, 4096)
	if info := r.GetModelInfoForClient("large", model); info == nil || info.ContextLength != 128000 {
		t.Fatalf("execution metadata altered: %v", info)
	}
	r.SetModelQuotaExceeded("small", model)
	check(128000, 4096)
	r.ClearModelQuotaExceeded("small", model)
	r.SuspendClientModel("large", model, "disabled")
	check(32000, 8192)
	if entry := r.ModelForProviders(model, "openai", []string{"openai-compatible-other"}, 0); entry != nil {
		t.Fatal("suspended channel exposed another channel's metadata")
	}
	r.ResumeClientModel("large", model)
	register("large", "openai-compatible-first", 128000, 0)
	check(32000, nil)
	r.UnregisterClient("large")
	check(32000, 8192)
	if routes := r.ModelRoutes(model, time.Now()); len(routes) != 1 || routes[0].ID != "small" {
		t.Fatal(routes)
	}
}
