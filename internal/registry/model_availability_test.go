package registry

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestModelAvailabilitySnapshotUsesActualClientState(t *testing.T) {
	t.Parallel()

	r := newTestModelRegistry()
	model := &ModelInfo{ID: "runtime-model", DisplayName: "Runtime Model"}
	r.RegisterClient("available", "codex", []*ModelInfo{model, model})
	r.RegisterClient("cooldown", "openai", []*ModelInfo{model})
	r.RegisterClient("suspended", "codex", []*ModelInfo{model})
	r.SetModelQuotaExceeded("cooldown", model.ID)
	r.SuspendClientModel("suspended", model.ID, "maintenance")

	snapshot := r.GetModelAvailabilitySnapshot()
	if len(snapshot) != 1 {
		t.Fatalf("snapshot = %#v, want one model", snapshot)
	}
	got := snapshot[0]
	if got.ModelID != model.ID || got.ConfiguredClients != 3 || got.AvailableClients != 1 ||
		got.QuotaCooldownClients != 1 || got.SuspendedClients != 1 {
		t.Fatalf("availability = %#v", got)
	}
	if got.PreferredProvider != "codex" {
		t.Fatalf("PreferredProvider = %q, want codex", got.PreferredProvider)
	}
	if len(got.ConfiguredProviders) != 2 || got.ConfiguredProviders[0] != "codex" ||
		got.ConfiguredProviders[1] != "openai" {
		t.Fatalf("ConfiguredProviders = %#v", got.ConfiguredProviders)
	}
	if len(got.AvailableProviders) != 1 || got.AvailableProviders[0] != "codex" {
		t.Fatalf("AvailableProviders = %#v", got.AvailableProviders)
	}
	if got.Info == nil || got.Info.DisplayName != model.DisplayName {
		t.Fatalf("Info = %#v", got.Info)
	}
}

func TestModelAvailabilitySnapshotMergesNormalizedRegistrations(t *testing.T) {
	t.Parallel()

	const canonical, prefixed = "runtime-model", "models/RUNTIME-MODEL"
	r := newTestModelRegistry()
	r.RegisterClient(
		"preferred", "codex", []*ModelInfo{
			{ID: prefixed, DisplayName: "Preferred provider", ContextLength: 200}, {ID: canonical},
		},
	)
	r.RegisterClient(
		"cooldown", "claude", []*ModelInfo{
			{ID: canonical, DisplayName: "Other provider", ContextLength: 100}, {ID: prefixed},
		},
	)
	r.RegisterClient("suspended", "claude", []*ModelInfo{{ID: canonical}, {ID: prefixed}})
	r.SuspendClientModel("preferred", prefixed, "maintenance")
	r.SuspendClientModel("cooldown", canonical, "maintenance")
	r.SetModelQuotaExceeded("cooldown", prefixed)
	r.SuspendClientModel("suspended", canonical, "maintenance")
	r.SuspendClientModel("suspended", prefixed, "maintenance")

	for range 20 {
		snapshot := r.GetModelAvailabilitySnapshot()
		if len(snapshot) != 1 {
			t.Fatalf("snapshot = %#v, want one merged model", snapshot)
		}
		got := snapshot[0]
		if got.ModelID != canonical || got.ConfiguredClients != 3 || got.AvailableClients != 1 ||
			got.QuotaCooldownClients != 1 || got.SuspendedClients != 1 || len(got.Clients) != 3 {
			t.Fatalf("merged availability = %#v", got)
		}
		providers := got.AvailableProviders
		if got.PreferredProvider != "codex" || len(providers) != 1 || providers[0] != "codex" {
			t.Fatalf("merged provider availability = %#v", got)
		}
	}

	// The stable catalog name is kept even if a different registration provides the preferred provider metadata.
	r.UnregisterClient("preferred")
	r.RegisterClient(
		"preferred", "codex", []*ModelInfo{{ID: prefixed, DisplayName: "Preferred provider", ContextLength: 200}},
	)
	for range 20 {
		snapshot := r.GetModelAvailabilitySnapshot()
		if len(snapshot) != 1 {
			t.Fatalf("snapshot = %#v, want one merged model", snapshot)
		}
		got := snapshot[0]
		info := got.Info
		if got.ModelID != canonical {
			t.Fatalf("merged model identity = %q, want %q", got.ModelID, canonical)
		}
		if info == nil || info.DisplayName != "Preferred provider" || info.ContextLength != 200 {
			t.Fatalf("merged model metadata = %+v", info)
		}
	}
}

func TestCredentialQuotaOverlapKeepsHealthyModelAvailable(t *testing.T) {
	r := newTestModelRegistry()
	model := &ModelInfo{ID: "shared-model", OwnedBy: "openai", Type: "openai"}
	r.RegisterClient("healthy-key", "codex", []*ModelInfo{model})
	r.RegisterClient("exhausted-oauth", "codex", []*ModelInfo{model})
	_, epoch := r.GetModelsAndEpochForClient("exhausted-oauth")
	if !r.ApplyClientModelProjections(
		"exhausted-oauth", epoch, 1, []ClientModelProjection{
			{
				ModelID: model.ID, Suspended: true, SuspendReason: "credential_quota", QuotaExceeded: true,
			},
		},
	) {
		t.Fatal("credential quota projection was rejected")
	}
	if got := len(r.GetAvailableModels("openai")); got != 1 {
		t.Fatalf("public model count = %d, want 1 healthy route", got)
	}
	if got := len(r.GetAvailableModelsByProvider("codex")); got != 1 {
		t.Fatalf("Codex model count = %d, want 1 healthy route", got)
	}
	if got := r.getModelCount(model.ID); got != 1 {
		t.Fatalf("healthy route count = %d, want 1", got)
	}
	r.SuspendClientModel("healthy-key", model.ID, "maintenance")
	if got := len(r.GetAvailableModels("openai")); got != 0 {
		t.Fatalf("public model count after maintenance = %d, want 0", got)
	}
	if got := len(r.GetAvailableModelsByProvider("codex")); got != 0 {
		t.Fatalf("Codex model count after maintenance = %d, want 0", got)
	}
	if got := r.getModelCount(model.ID); got != 0 {
		t.Fatalf("route count after maintenance = %d, want 0", got)
	}
}

func TestCredentialQuotaRefreshKeepsHealthyModelAvailable(t *testing.T) {
	r := newTestModelRegistry()
	model := &ModelInfo{ID: "shared-refresh-model", OwnedBy: "openai", Type: "openai"}
	r.RegisterClient("healthy-key", "codex", []*ModelInfo{model})
	r.RegisterClient("exhausted-oauth", "codex", []*ModelInfo{model})
	projection := []ClientModelProjection{
		{
			ModelID: model.ID, Suspended: true, SuspendReason: "credential_quota", QuotaExceeded: true,
		},
	}
	checkAvailable := func(phase string) {
		t.Helper()
		if got := len(r.GetAvailableModels("openai")); got != 1 {
			t.Fatalf("%s: public model count = %d, want 1", phase, got)
		}
		if got := len(r.GetAvailableModelsByProvider("codex")); got != 1 {
			t.Fatalf("%s: provider model count = %d, want 1", phase, got)
		}
		if got := r.getModelCount(model.ID); got != 1 {
			t.Fatalf("%s: healthy route count = %d, want 1", phase, got)
		}
	}
	_, epoch := r.GetModelsAndEpochForClient("exhausted-oauth")
	if !r.ApplyClientModelProjections("exhausted-oauth", epoch, 1, projection) {
		t.Fatal("initial credential quota projection was rejected")
	}
	checkAvailable("initial")

	r.mutex.Lock()
	old := time.Now().Add(-6 * time.Minute)
	r.models[model.ID].QuotaExceededClients["exhausted-oauth"] = old
	r.mutex.Unlock()
	checkAvailable("quota window expired")

	r.RegisterClient("exhausted-oauth", "codex", []*ModelInfo{model})
	_, epoch = r.GetModelsAndEpochForClient("exhausted-oauth")
	if !r.ApplyClientModelProjections("exhausted-oauth", epoch, 2, projection) {
		t.Fatal("refreshed credential quota projection was rejected")
	}
	checkAvailable("projection refreshed")
}

func TestModelAvailabilitySnapshotTreatsQuotaSuspensionAsCooldown(t *testing.T) {
	t.Parallel()

	r := newTestModelRegistry()
	r.RegisterClient("cooldown", "kimi", []*ModelInfo{{ID: "models/kimi-k3"}})
	r.SuspendClientModel("cooldown", "models/kimi-k3", "quota")

	snapshot := r.GetModelAvailabilitySnapshot()
	if len(snapshot) != 1 {
		t.Fatalf("snapshot = %#v, want one model", snapshot)
	}
	got := snapshot[0]
	if modelAvailabilityKey(got.ModelID) != "kimi-k3" || got.AvailableClients != 0 ||
		got.QuotaCooldownClients != 1 || got.SuspendedClients != 0 || len(got.AvailableProviders) != 0 {
		t.Fatalf("availability = %#v", got)
	}
}

func TestModelCatalogRestoresOnlyEligibleRoutesAtDeadline(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			r := newTestModelRegistry()
			const clientID, provider = "client", "claude"
			const quota, sibling, transient, disabled = "quota", "sibling", "transient", "disabled"
			r.RegisterClient(
				clientID, provider, []*ModelInfo{
					{ID: quota}, {ID: sibling}, {ID: transient}, {ID: transient}, {ID: disabled},
				},
			)
			_, epoch := r.GetModelsAndEpochForClient(clientID)
			deadline := time.Now().Add(30 * time.Second)
			if !r.ApplyClientModelProjections(
				clientID, epoch, 2, []ClientModelProjection{
					{
						ModelID: quota, Suspended: true, SuspendReason: "quota", SuspendUntil: deadline,
						QuotaExceeded: true,
					},
					{ModelID: sibling, Suspended: true, SuspendReason: "credential_quota"},
					{ModelID: transient, Suspended: true, SuspendReason: "temporary failure", SuspendUntil: deadline},
					{ModelID: disabled, Suspended: true, SuspendReason: "disabled"},
				},
			) {
				t.Fatal("model projection was rejected")
			}
			assertViews := func(want map[string]modelClientState, hidden ...string) {
				t.Helper()
				public := make(map[string]bool)
				for _, model := range r.GetAvailableModels("claude") {
					id, _ := model["id"].(string)
					public[id] = true
				}
				byProvider := make(map[string]bool)
				for _, model := range r.GetAvailableModelsByProvider(provider) {
					byProvider[model.ID] = true
				}
				for model := range want {
					if !public[model] || !byProvider[model] {
						t.Errorf("model %s missing from public or provider catalog", model)
					}
				}
				for _, model := range hidden {
					if public[model] || byProvider[model] {
						t.Errorf("model %s listed during a non-quota suspension", model)
					}
				}
				for _, item := range r.GetModelAvailabilitySnapshot() {
					expected := ModelClientSuspended
					if state, ok := want[item.ModelID]; ok {
						expected = state
					}
					if len(item.Clients) != 1 || item.Clients[0].State != expected {
						t.Errorf("model %s: clients = %#v, want state %v", item.ModelID, item.Clients, expected)
					}
				}
			}
			during := map[string]modelClientState{quota: ModelClientQuotaCooldown, sibling: ModelClientQuotaCooldown}
			time.Sleep(time.Until(deadline) - time.Nanosecond)
			assertViews(during, transient, disabled)
			if r.getModelCount(quota) != 0 || r.getModelCount(transient) != 0 {
				t.Fatal("a cooldown or duplicate registration counted as a usable route")
			}
			time.Sleep(time.Nanosecond)
			assertViews(
				map[string]modelClientState{
					quota: ModelClientAvailable, sibling: ModelClientQuotaCooldown, transient: ModelClientAvailable,
				}, disabled,
			)
			if r.IsModelSuspendedForClient(clientID, quota) || r.IsModelQuotaExceededForClient(clientID, quota) {
				t.Fatal("the expired quota projection still blocks the route")
			}
			if r.ApplyClientModelProjections(
				clientID, epoch, 1, []ClientModelProjection{
					{ModelID: transient, Suspended: true, SuspendReason: "old failure"},
				},
			) {
				t.Fatal("older generation reapplied a suspension after recovery")
			}
			r.RegisterClient("backup", provider, []*ModelInfo{{ID: sibling}})
			r.SuspendClientModel("backup", sibling, "manual")
			if got := len(r.GetAvailableModelsByProvider(provider)); got != 2 {
				t.Fatalf("mixed quota and manual suspension lists %d models, want 2", got)
			}
		},
	)
}
