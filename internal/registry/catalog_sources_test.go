package registry

import (
	"context"
	"errors"
	"testing"
)

func TestCatalogSourceRefreshKeepsSuccessfulAndFailedResultsSeparate(t *testing.T) {
	rejected := errors.New("fixture detail reserved for server logs")
	results, err := refreshCatalogSources(
		t.Context(), map[string]func(context.Context) (string, error){
			"catalog":       func(context.Context) (string, error) { return "fixture-general", nil },
			"codex-catalog": func(context.Context) (string, error) { return "", rejected },
			"devin-catalog": func(context.Context) (string, error) { return "", context.Canceled },
		},
	)
	if !errors.Is(err, rejected) || !errors.Is(err, context.Canceled) || len(results) != 3 {
		t.Fatalf("unexpected refresh result: %v, %v", results, err)
	}
	if got := results["catalog"]; got.Source != "fixture-general" || !got.Refreshed || got.Error != "" {
		t.Fatalf("successful catalog result: %+v", got)
	}
	if got := results["codex-catalog"]; got.Refreshed || got.Error != "refresh_failed" {
		t.Fatalf("invalid catalog result: %+v", got)
	}
	if got := results["devin-catalog"]; got.Refreshed || got.Error != context.Canceled.Error() {
		t.Fatalf("cancelled catalog result: %+v", got)
	}
}

func TestCatalogRefreshGateRejectsCancelledWaitAndAllowsNextRequest(t *testing.T) {
	gate := make(catalogRefreshGate, 1)
	unlock, err := gate.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if next, err := gate.lock(ctx); !errors.Is(err, context.Canceled) || next != nil {
		t.Fatalf("cancelled waiter received lock: %v", err)
	}
	unlock()
	next, err := gate.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next()
}
