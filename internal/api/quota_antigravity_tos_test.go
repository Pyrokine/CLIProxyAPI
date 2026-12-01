package api

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestAntigravityTOSQuotaRegistrationPreservesObservation(t *testing.T) {
	const name = "antigravity-fixture.json"
	dir := t.TempDir()
	store := auth.NewFileTokenStore()
	store.SetBaseDir(dir)
	manager := coreauth.NewManager(store, nil, nil)
	t.Cleanup(func() { _ = manager.StopDeferredAuthRecreates(context.Background()) })
	credential, err := manager.Register(
		t.Context(), &coreauth.Auth{
			ID: name, FileName: name, Provider: "antigravity", Status: coreauth.StatusActive,
			Attributes: map[string]string{coreauth.AttributePath: filepath.Join(dir, name)},
			Metadata: map[string]any{
				"type": "antigravity", "access_token": "fixture-access", "refresh_token": "fixture-grant",
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := quota.NewScheduler(
		quota.DefaultConfig(), func(*quota.Entry) ([]byte, error) {
			return []byte(`{"remaining":5}`), nil
		},
	)
	registerAuthManagerForQuota(scheduler, manager)
	scheduler.RefreshNow([]string{name})
	key := quota.EntryKey(quota.TypeAntigravity, name)
	before := scheduler.GetStatus().Credentials[key]
	if before == nil || before.Disabled || len(before.Data) == 0 {
		t.Fatalf("missing active quota observation: %#v", before)
	}
	credential.ReportAntigravityTOSViolation(
		t.Context(), coreauth.NewAntigravityTOSViolation(
			&coreauth.Error{HTTPStatus: http.StatusForbidden, Message: "fixture TOS denial"}, 0,
		),
	)
	registerAuthManagerForQuota(scheduler, manager)
	after := scheduler.GetStatus().Credentials[key]
	if after == nil || !after.Disabled || after.Generation != before.Generation ||
		string(after.Data) != string(before.Data) {
		t.Fatalf("terminal status re-registration lost the existing observation: before=%#v after=%#v", before, after)
	}
	filesOnly := quota.NewScheduler(quota.DefaultConfig(), nil)
	registerAuthFilesForQuota(filesOnly, dir)
	if fromFile := filesOnly.GetStatus().Credentials[key]; fromFile == nil || !fromFile.Disabled {
		t.Fatalf("file-only registration did not recognize the stored terminal stop: %#v", fromFile)
	}
}
