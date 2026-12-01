package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/modelcatalog"
	"github.com/gin-gonic/gin"
)

func TestVertexOAuthOpenAPIAuthoritativeYAMLRoundTrip(t *testing.T) {
	root := t.TempDir()
	t.Setenv("WRITABLE_PATH", root)
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Port: 8317}
	if err := modelcatalog.Save(path, modelcatalog.File{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { config.SetRuntimeModelCatalog(nil) })
	h := &Handler{cfg: cfg, configFilePath: path}
	const route = "/v0/management/config.yaml"
	engine := gin.New()
	engine.GET(route, h.GetConfigYAML)
	engine.PUT(route, h.PutConfigYAML)
	getYAML := func() *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("ETag") == "" {
			t.Fatalf("GET YAML = %d: %s", rec.Code, rec.Body.String())
		}
		return rec
	}
	const yaml = `port: 8317
oauth-model-alias:
  vertex:
    - {name: fixture, alias: public-a, openapi: true}
    - {name: fixture, alias: public-b, openapi: false}
    - {name: fixture, alias: public-c}
oauth-settings:
  vertex:
    - {name: fixture, alias: public-a, openapi: true}
    - {name: fixture, alias: public-b, openapi: false}
    - {name: fixture, alias: public-c}
`
	for _, body := range []string{yaml, strings.ReplaceAll(yaml, ", openapi: false", "")} {
		request := httptest.NewRequest(http.MethodPut, route, strings.NewReader(body))
		request.Header.Set("If-Match", getYAML().Header().Get("ETag"))
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("PUT YAML = %d: %s", response.Code, response.Body.String())
		}
		want, err := config.ParseConfigBytes([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		readback, err := config.ParseConfigBytes(getYAML().Body.Bytes())
		if err != nil || !reflect.DeepEqual(readback.OAuthModelAlias, want.OAuthModelAlias) ||
			!reflect.DeepEqual(readback.OAuthSettings, want.OAuthSettings) {
			t.Fatalf("authoritative YAML did not round-trip the optional flags: %+v, %v", readback, err)
		}
		stored, err := modelcatalog.LoadOrInit(path, readback)
		if err != nil || !reflect.DeepEqual(stored.ToOAuthModelAlias(), want.OAuthModelAlias) {
			t.Fatalf("models.json did not preserve alias OpenAPI values: %v", err)
		}
	}
}
