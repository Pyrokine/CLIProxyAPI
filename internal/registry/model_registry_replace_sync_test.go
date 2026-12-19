package registry

import "testing"

func TestReplaceClientModelsPreservesSchedulingStateAndGeneration(t *testing.T) {
	r := newTestModelRegistry()
	const client = "replacement-client"
	r.RegisterClient(client, "antigravity", []*ModelInfo{{ID: "keep"}, {ID: "keep"}, {ID: "remove"}})
	epoch := r.ClientRegistrationEpoch(client)
	if reg := r.models["keep"]; reg.Count != 1 || reg.Providers["antigravity"] != 1 ||
		len(r.clientModels[client]) != 2 {
		t.Fatalf("duplicate registration inflated the client count: %+v", reg)
	}
	if !r.ApplyClientModelProjections(
		client, epoch, 11, []ClientModelProjection{
			{
				ModelID: "keep", QuotaExceeded: true, Suspended: true, SuspendReason: "rate_limit",
			},
		},
	) {
		t.Fatal("initial scheduling state was rejected")
	}
	currentEpoch, applied := r.ReplaceClientModels(
		client, "antigravity", epoch, []*ModelInfo{{ID: "keep"}, {ID: "add"}, {ID: "keep"}, {ID: "add"}},
	)
	if !applied || currentEpoch <= epoch {
		t.Fatalf("replacement = (%d, %t), want newer epoch", currentEpoch, applied)
	}
	if !r.IsModelQuotaExceededForClient(client, "keep") || !r.IsModelSuspendedForClient(client, "keep") {
		t.Fatal("replacement lost scheduling state for a retained model")
	}
	if r.ClientSupportsModel(client, "remove") || !r.ClientSupportsModel(client, "add") ||
		r.models["add"].Count != 1 || r.models["keep"].Count != 1 || r.getModelCount("keep") != 0 {
		t.Fatal("replacement published the wrong model set or route counts")
	}
	if r.ApplyClientModelProjections(client, currentEpoch, 10, []ClientModelProjection{{ModelID: "keep"}}) {
		t.Fatal("older auth projection was accepted after a catalog refresh")
	}
	if !r.ApplyClientModelProjections(client, currentEpoch, 12, []ClientModelProjection{{ModelID: "keep"}}) {
		t.Fatal("newer auth projection was rejected")
	}
	if r.IsModelQuotaExceededForClient(client, "keep") || r.IsModelSuspendedForClient(client, "keep") {
		t.Fatal("newer auth projection did not clear scheduling state")
	}
	if _, applied := r.ReplaceClientModels(client, "antigravity", epoch, []*ModelInfo{{ID: "remove"}}); applied {
		t.Fatal("stale catalog refresh replaced current models")
	}
}

func TestDuplicateIDsCountEachClientOnce(t *testing.T) {
	r := newTestModelRegistry()
	models := []*ModelInfo{{ID: "shared", DisplayName: "first"}, nil, {ID: "shared", DisplayName: "second"}}
	r.RegisterClient("one", "codex", models)
	r.RegisterClient("two", "codex", models)
	r.RegisterClient("two", "codex", models)
	if n := r.getModelCount("shared"); n != 2 || r.models["shared"].Info.DisplayName != "first" {
		t.Fatalf("duplicate registration: %+v", r.models["shared"])
	}
	r.SuspendClientModel("one", "shared", "manual")
	if r.getModelCount("shared") != 1 {
		t.Fatal("one suspension should leave one route")
	}
	r.RegisterClient("two", "gemini", models)
	reg := r.models["shared"]
	if reg.Count != 2 || reg.Providers["codex"] != 1 || reg.Providers["gemini"] != 1 {
		t.Fatalf("provider change corrupted counts: %+v", reg)
	}
	r.UnregisterClient("two")
	if r.getModelCount("shared") != 0 || len(r.GetAvailableModelsByProvider("codex")) != 0 ||
		len(r.GetAvailableModels("openai")) != 0 {
		t.Fatal("suspended route remained available after the other client left")
	}
	r.UnregisterClient("one")
	if r.models["shared"] != nil {
		t.Fatal("duplicate registration survived client removal")
	}
}

func TestNewlyAddedRouteIgnoresStaleClientQuota(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("a", "codex", []*ModelInfo{{ID: "first"}})
	r.RegisterClient("b", "codex", []*ModelInfo{{ID: "next"}})
	r.SetModelQuotaExceeded("a", "next")
	if _, ok := r.ReplaceClientModels(
		"a", "codex", r.ClientRegistrationEpoch("a"), []*ModelInfo{
			{ID: "first"}, {ID: "next"}, {ID: "next"},
		},
	); !ok || r.getModelCount("next") != 2 || r.IsModelQuotaExceededForClient("a", "next") {
		t.Fatal("fresh model registration retained an old cooldown")
	}
}

func TestDiscoveryCandidatesTrackRegistrationEpochWithoutRoutes(t *testing.T) {
	r := newTestModelRegistry()
	native := &ModelInfo{ID: " native ", DisplayName: "first", Thinking: &ThinkingSupport{Modes: []string{"ultra"}}}
	epoch, ok := r.ReplaceClientModelsWithCandidates("a", "AG", 0, nil, []*ModelInfo{nil, native, {ID: " "}})
	if !ok || epoch == 0 || len(r.GetModelProviders("native")) != 0 || len(r.GetModelsForClient("a")) != 0 {
		t.Fatal("an excluded candidate became routable or failed to advance the epoch")
	}
	native.Thinking.Modes[0] = "changed"
	if _, ok = r.ReplaceClientModelsWithCandidates("a", "ag", 0, nil, nil); ok {
		t.Fatal("stale replacement was accepted")
	}
	if _, ok = r.ReplaceClientModelsWithCandidates(
		"b", "ag", 0, []*ModelInfo{{ID: "prefix/alias"}},
		[]*ModelInfo{{ID: "NATIVE", SupportsWebSearch: true}, {ID: "B"}, {ID: "B"}},
	); !ok {
		t.Fatal("second client rejected")
	}
	got := r.GetModelCandidatesByProvider(" AG ")
	if len(got) != 2 || got[0].ID != "B" || got[1].ID != "native" || got[1].DisplayName != "first" ||
		!got[1].SupportsWebSearch || got[1].Thinking.Modes[0] != "ultra" {
		t.Fatalf("aggregated candidates = %+v", got)
	}
	got[1].Thinking.Modes[0] = "modified"
	r.RegisterClient("b", "other", []*ModelInfo{{ID: "other"}})
	if got = r.GetModelCandidatesByProvider("ag"); len(got) != 1 || got[0].Thinking.Modes[0] != "ultra" ||
		got[0].SupportsWebSearch || len(r.GetModelCandidatesByProvider("other")) != 0 {
		t.Fatal("candidate state leaked across snapshots or providers")
	}
	if epoch, ok = r.ReplaceClientModels("a", "ag", epoch, nil); !ok || len(r.GetModelCandidatesByProvider("ag")) != 0 {
		t.Fatal("ordinary replacement retained stale discovery data")
	}
	if _, ok = r.ReplaceClientModelsWithCandidates("a", "ag", epoch, nil, []*ModelInfo{native}); !ok {
		t.Fatal("current replacement rejected")
	}
	r.UnregisterClient("a")
	if len(r.GetModelCandidatesByProvider("ag")) != 0 {
		t.Fatal("unregister left candidates behind for a fully excluded client")
	}
}

func TestReplaceClientModelsEmptyAndProviderChange(t *testing.T) {
	r := newTestModelRegistry()
	const client = "replacement-provider-client"
	r.RegisterClient(client, "antigravity", []*ModelInfo{{ID: "keep"}})
	epoch := r.ClientRegistrationEpoch(client)
	r.SuspendClientModel(client, "keep", "rate_limit")
	r.SetModelQuotaExceeded(client, "keep")
	if _, applied := r.ReplaceClientModels(client, "gemini", epoch, []*ModelInfo{{ID: "keep"}}); !applied {
		t.Fatal("provider change was rejected")
	}
	if r.IsModelSuspendedForClient(client, "keep") || r.IsModelQuotaExceededForClient(client, "keep") {
		t.Fatal("new provider retained old provider state")
	}
	epoch = r.ClientRegistrationEpoch(client)
	if _, applied := r.ReplaceClientModels(client, "gemini", epoch, nil); !applied {
		t.Fatal("authoritative empty catalog was rejected")
	}
	if r.ClientSupportsModel(client, "keep") {
		t.Fatal("empty catalog did not remove model")
	}
	if _, applied := r.ReplaceClientModels(client, "gemini", epoch, []*ModelInfo{{ID: "keep"}}); applied {
		t.Fatal("stale catalog resurrected a removed model")
	}
	epoch = r.ClientRegistrationEpoch(client)
	if _, applied := r.ReplaceClientModels(client, "gemini", epoch, []*ModelInfo{{ID: "keep"}}); !applied {
		t.Fatal("fresh catalog could not restore a model")
	}
}
