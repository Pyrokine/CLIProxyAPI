package management

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestAuthFilesAntigravityTOSShowsDisabledAndExplicitEnablePersists(t *testing.T) {
	const name = "fixture-antigravity.json"
	const base = "/v0/management/auth-files"
	dir := t.TempDir()
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	manager := coreauth.NewManager(store, nil, nil)
	cfg := &config.Config{AuthDir: dir}
	manager.SetConfig(cfg)
	h := &Handler{cfg: cfg, authManager: manager, tokenStore: store}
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
	credential.ReportAntigravityTOSViolation(
		t.Context(), coreauth.NewAntigravityTOSViolation(
			&coreauth.Error{HTTPStatus: http.StatusForbidden, Message: "TOS_VIOLATION"}, 0,
		),
	)
	list := func() (bool, coreauth.Status, string) {
		t.Helper()
		response := runConfigListRequest(h.ListAuthFiles, http.MethodGet, base, "")
		var body struct {
			Files []struct {
				Name         string                `json:"name"`
				Disabled     bool                  `json:"disabled"`
				Status       coreauth.Status       `json:"status"`
				RuntimeError *authFileRuntimeError `json:"runtime_error"`
			} `json:"files"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil ||
			len(body.Files) != 1 || body.Files[0].Name != name {
			t.Fatalf("expected one listed credential: status=%d body=%s", response.Code, response.Body)
		}
		file := body.Files[0]
		code := ""
		if file.RuntimeError != nil {
			code = file.RuntimeError.Code
		}
		return file.Disabled, file.Status, code
	}
	if disabled, status, code := list(); !disabled || status != coreauth.StatusDisabled ||
		code != "antigravity_tos_violation" {
		t.Fatalf("terminal credential: disabled=%t status=%s reason=%s", disabled, status, code)
	}

	response := runConfigListRequest(
		h.PatchAuthFileStatus, http.MethodPatch, base+"/status", `{"name":"`+name+`","disabled":false}`,
	)
	if response.Code != http.StatusOK {
		t.Fatalf("enable credential: status=%d body=%s", response.Code, response.Body)
	}
	if disabled, status, code := list(); disabled || status != coreauth.StatusActive || code != "" {
		t.Fatalf("restored credential: disabled=%t status=%s reason=%s", disabled, status, code)
	}
	restarted := coreauth.NewManager(store, nil, nil)
	if err := restarted.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	auth, ok := restarted.GetByID(name)
	if !ok || auth.Disabled || auth.Status != coreauth.StatusActive || coreauth.HasAntigravityTOSViolation(auth) {
		t.Fatal("restored credential was not saved")
	}
}
