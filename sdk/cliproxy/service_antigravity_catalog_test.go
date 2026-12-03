package cliproxy

import (
	"bytes"
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
)

func TestAntigravityModelRefreshRestoresLocalCatalog(t *testing.T) {
	for _, empty := range []bool{false, true} {
		name := "models"
		if empty {
			name = "authoritative-empty"
		}
		t.Run(
			name, func(t *testing.T) {
				cfg := &config.Config{AuthDir: t.TempDir()}
				const grant = "synthetic-discovery-grant"
				auth := &coreauth.Auth{
					ID: "fixture-catalog-restart", FileName: "fixture.json", Provider: "antigravity",
					Status:   coreauth.StatusActive,
					Metadata: map[string]any{"refresh_token": grant, "project_id": "fixture-project"},
				}
				var calls atomic.Int32
				oldFetch := fetchAntigravityModels
				fetchAntigravityModels = func(
					context.Context,
					*coreauth.Auth,
					*config.Config,
				) executor.ModelDiscoveryResult {
					calls.Add(1)
					result := executor.ModelDiscoveryResult{Outcome: executor.ModelDiscoveryComplete}
					if !empty {
						unsupported := false
						result.Models = []*registry.ModelInfo{
							{
								ID:                 "saved-model",
								NativeCapabilities: &registry.NativeCapabilities{WebSearch: &unsupported},
							},
							{ID: "unknown-capability-model"},
						}
					}
					return result
				}
				t.Cleanup(func() { fetchAntigravityModels = oldFetch })
				first := newModelRefreshTestService(t, cfg, auth)
				first.registerModelsForAuth(auth)
				first.WaitAntigravityProbes()
				current, _ := first.coreManager.GetByID(auth.ID)
				identity, err := first.buildModelRefreshIdentity(current, cfg, false)
				if err != nil {
					t.Fatal(err)
				}
				path, _ := antigravityCatalogSnapshotTarget(cfg, current, identity)
				raw, err := os.ReadFile(path)
				if err != nil || bytes.Contains(raw, []byte(grant)) {
					t.Fatalf("saved catalog unavailable or contains credential material: %v", err)
				}
				if err := first.stopModelRefreshWorkers(t.Context()); err != nil {
					t.Fatal(err)
				}

				restarted := newModelRefreshTestService(t, cfg, auth)
				restarted.registerModelsForAuth(auth)
				restarted.WaitAntigravityProbes()
				if calls.Load() != 1 {
					t.Fatalf("fresh saved catalog caused %d supplier calls, want 1", calls.Load())
				}
				models := GlobalModelRegistry().GetModelsForClient(auth.ID)
				if empty {
					if len(models) != 0 {
						t.Fatal("authoritative empty snapshot registered models")
					}
				} else {
					byID := make(map[string]*ModelInfo)
					for _, model := range models {
						byID[model.ID] = model
					}
					known, unknown := byID["saved-model"], byID["unknown-capability-model"]
					if known == nil || known.NativeCapabilities == nil || known.NativeCapabilities.WebSearch == nil ||
						*known.NativeCapabilities.WebSearch || unknown == nil || unknown.NativeCapabilities != nil {
						t.Fatal("startup catalog changed the explicit false and unknown capability states")
					}
				}
				newGrant := current.Clone()
				newGrant.Metadata["refresh_token"] = "synthetic-different-grant"
				if _, ok := loadAntigravityCatalogEntry(cfg, newGrant, identity, time.Now()); ok {
					t.Fatal("a different grant restored the previous catalog")
				}
				otherProject := current.Clone()
				otherProject.Metadata["project_id"] = "fixture-other-project"
				otherIdentity, err := first.buildModelRefreshIdentity(otherProject, cfg, false)
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := loadAntigravityCatalogEntry(cfg, otherProject, otherIdentity, time.Now()); ok {
					t.Fatal("a different project restored the previous catalog")
				}
				otherClient := current.Clone()
				otherClient.Metadata["user_agent"] = "fixture-client/1.0"
				clientIdentity, err := first.buildModelRefreshIdentity(otherClient, cfg, false)
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := loadAntigravityCatalogEntry(cfg, otherClient, clientIdentity, time.Now()); ok {
					t.Fatal("a different client with the same catalog version restored the previous catalog")
				}
				if clientIdentity.catalogVersion != identity.catalogVersion || clientIdentity.sameSubject(identity) {
					t.Fatal("catalog identity failed to separate equal-version clients")
				}
				if _, ok := loadAntigravityCatalogEntry(
					cfg, current, identity, time.Now().Add(modelRefreshCacheTTL),
				); ok {
					t.Fatal("an expired catalog seeded the registry")
				}
			},
		)
	}
}
