package registry_test

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
)

func TestRegisteredAutoAliasStaysBoundDuringCooldown(t *testing.T) {
	r := registry.GetGlobalRegistry()
	alias, other := t.Name()+"-alias", t.Name()+"-other"
	r.RegisterClient(other, "codex", []*registry.ModelInfo{{ID: "newer-model", Created: 42}})
	r.RegisterClient(alias, "openai-compatible-router", []*registry.ModelInfo{{ID: "auto", Created: 1}})
	t.Cleanup(
		func() {
			r.UnregisterClient(alias)
			r.UnregisterClient(other)
		},
	)
	if got := util.ResolveAutoModel("auto"); got != "auto" {
		t.Fatalf("registered alias resolved to %q", got)
	}
	r.SuspendClientModel(alias, "auto", "cooldown")
	if got := util.ResolveAutoModel("auto"); got != "auto" {
		t.Fatalf("suspended alias resolved to %q", got)
	}
	r.UnregisterClient(alias)
	if got := util.ResolveAutoModel("auto"); got != "newer-model" {
		t.Fatalf("fallback resolved to %q", got)
	}
}
