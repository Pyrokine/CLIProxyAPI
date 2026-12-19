package management

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestGoogleUltraManagementQuotaBinding(t *testing.T) {
	q := quota.NewScheduler(quota.DefaultConfig(), nil)
	h := &Handler{quotaScheduler: q}
	a := &coreauth.Auth{
		ID: "ultra-test", FileName: "ultra-test.json", Provider: "google-ultra",
		Metadata: map[string]any{"type": "google-ultra", "auth_kind": "oauth", "sub": "fixture"},
	}
	for _, disabled := range []bool{false, true, false} {
		a.Disabled = disabled
		h.syncQuotaSchedulerForAuth(a)
		entries := q.GetStatus().Credentials
		if len(entries) != 1 {
			t.Fatalf("got %d Google Ultra quota bindings, want one", len(entries))
		}
		for _, e := range entries {
			if e.Type != quota.TypeGoogleUltra || e.AuthIndex == "" || e.AuthIndex != a.Index ||
				e.Disabled != disabled {
				t.Fatalf("incorrect binding for Google Ultra, disabled=%v", disabled)
			}
		}
	}
	h.syncQuotaSchedulerRemoval(a.FileName)
	if len(q.GetStatus().Credentials) != 0 {
		t.Fatal("removed credential kept a quota binding")
	}
}

func TestGoogleUltraConfigProjection(t *testing.T) {
	raw := []byte("google-ultra:\n  client-id: app-sample\n  client-secret: private-sample\n  client-version: '1.0'\n")
	redacted, err := redactConfigYAML(raw)
	if err != nil || bytes.Contains(redacted, []byte("private-sample")) {
		t.Fatal("client secret was not protected in the YAML editor")
	}
	restored, err := restoreConfigYAMLPlaceholders(bytes.Replace(redacted, []byte("1.0"), []byte("2.0"), 1), raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseConfigBytes(restored)
	if err != nil || cfg.GoogleUltra.ClientSecret != "private-sample" || cfg.GoogleUltra.ClientVersion != "2.0" {
		t.Fatal("editing the version must preserve the protected secret")
	}
	cfg.AuthDir = t.TempDir()
	check := func(configured, available bool) {
		t.Helper()
		h := NewHandler(cfg, "", nil, withEnvSecret(""))
		for path, fn := range map[string]gin.HandlerFunc{"/config": h.GetConfig, "/version": h.GetVersion} {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, path, nil)
			fn(c)
			data := w.Body.Bytes()
			if w.Code != http.StatusOK || bytes.Contains(data, []byte("private-sample")) ||
				bytes.Contains(data, []byte("app-sample")) {
				t.Fatalf("%s must expose only the configuration status and version", path)
			}
			if path == "/config" {
				if flag := gjson.GetBytes(data, "google-ultra.configured"); !flag.Exists() ||
					flag.Bool() != configured ||
					gjson.GetBytes(data, "google-ultra.client-version").String() != "2.0" {
					t.Errorf("expected configured=%t and version 2.0", configured)
				}
			} else if !gjson.GetBytes(data, "features.vertex_max_context_length").Bool() {
				t.Error("missing Vertex context length support")
			} else if flag := gjson.GetBytes(data, "features.google_ultra_oauth"); !flag.Exists() ||
				flag.Bool() != available {
				t.Errorf("expected OAuth availability=%t", available)
			}
		}
	}
	check(true, true)
	cfg.Home.Enabled = true
	check(false, false)
	cfg.Home.Enabled = false
	cfg.GoogleUltra.ClientSecret = ""
	check(false, false)
}

func TestCodexPatchImageInheritanceAndTransport(t *testing.T) {
	key := config.CodexKey{Websockets: true}
	original := key
	if err := patchCodexKey(&key, []byte(`{"http-to-websockets":true,"disable-image-generation":false}`)); err != nil {
		t.Fatal(err)
	}
	if !key.Websockets || !key.HTTPToWebsockets || key.DisableImageGeneration == nil ||
		*key.DisableImageGeneration != config.DisableImageGenerationOff || codexKeyRouteEqual(&key, &original) {
		t.Fatal("per-key image or transport override lost")
	}
	if err := patchCodexKey(&key, []byte(`{"http-to-websockets":false}`)); err != nil ||
		key.DisableImageGeneration == nil {
		t.Fatal("unrelated patch must leave the override intact")
	}
	if err := patchCodexKey(&key, []byte(`{"disable-image-generation":null}`)); err != nil ||
		!codexKeyRouteEqual(&key, &original) {
		t.Fatal("null must restore inheritance")
	}
	if err := patchCodexKey(&key, []byte(`{"disable-image-generation":"invalid"}`)); err == nil {
		t.Fatal("unknown image policy accepted")
	}
}
