package registry

import "testing"

func TestLookupModelInfoDoesNotBorrowAnotherProviderRegistration(t *testing.T) {
	const modelID = "gemini-2.5-flash"
	static := LookupStaticModelInfoByChannel(modelID, "vertex")
	if static == nil {
		t.Fatal("Vertex fixture model is absent from the static catalog")
	}
	r := GetGlobalRegistry()
	const clientID = "test-model-provider-scope"
	r.RegisterClient(
		clientID, "fixture-provider", []*ModelInfo{{ID: modelID, DisplayName: "Fixture-private", UserDefined: true}},
	)
	t.Cleanup(func() { r.UnregisterClient(clientID) })
	if got := r.getModelInfo(modelID, "vertex"); got != nil {
		t.Fatalf("Vertex inherited an unrelated dynamic registration: %+v", got)
	}
	if got := LookupModelInfo(
		modelID, "vertex",
	); got == nil || got.DisplayName != static.DisplayName || got.UserDefined {
		t.Fatalf("Vertex static lookup: got %+v, static %+v", got, static)
	}
	for _, provider := range []string{"fixture-provider", ""} {
		if got := LookupModelInfo(modelID, provider); got == nil || got.DisplayName != "Fixture-private" {
			t.Fatalf("lookup for %q returned %+v", provider, got)
		}
	}
}
