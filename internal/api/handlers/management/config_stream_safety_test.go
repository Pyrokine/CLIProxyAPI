package management

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/gin-gonic/gin"
)

const managementFixturePassword = "fixture-management-password"

func TestFusionConfigYAMLConditionalWritePreservesEncodingAndRejectedBytes(t *testing.T) {
	const bom = "\xef\xbb\xbf"
	original := []byte(bom + "# example\nlabel: &label 127.0.0.1\nhost: *label\nport: 8317\n")
	path := filepath.Join(t.TempDir(), "fixture.yaml")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(&config.Config{Port: 8317}, path, nil, withEnvSecret(""))
	h.SetLocalPassword(managementFixturePassword)
	t.Cleanup(func() { _ = h.Close() })
	router := gin.New()
	group := router.Group("/v0/management", h.middleware())
	group.GET("/config.yaml", h.GetConfigYAML)
	group.PUT("/config.yaml", h.PutConfigYAML)
	const route = "/v0/management/config.yaml"
	req := func(method, body string, ifMatch ...string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, route, strings.NewReader(body))
		request.RemoteAddr = "127.0.0.1:43117"
		request.Header.Set("Authorization", "Bearer "+managementFixturePassword)
		for _, value := range ifMatch {
			request.Header.Add("If-Match", value)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}
	current := req(http.MethodGet, "")
	etag := current.Header().Get("ETag")
	if current.Code != http.StatusOK || etag == "" || !strings.HasPrefix(current.Body.String(), bom) {
		t.Fatalf("readback did not retain BOM and strong revision: %d", current.Code)
	}
	for _, invalid := range []string{
		"port: 8318\n---\nport: 8319\n", "\xff\xfep\x00o\x00r\x00t\x00:\x00 8\x00",
		"port: 8318\nport: 8319\n",
		"port: 8318\nremote-management:\n  secret-key: 'fixture-malformed-hash'\n# fixture-malformed-hash\n",
	} {
		if rec := req(http.MethodPut, invalid, etag); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid YAML status=%d: %s", rec.Code, rec.Body)
		}
	}
	if saved, err := os.ReadFile(path); err != nil || !bytes.Equal(saved, original) {
		t.Fatalf("invalid YAML changed the original config: %v", err)
	}
	changed := strings.Replace(current.Body.String(), "8317", "8318", 1)
	if stale := req(http.MethodPut, changed, "W/"+etag); stale.Code != http.StatusPreconditionFailed {
		t.Fatalf("weak revision status=%d", stale.Code)
	}
	if saved := req(http.MethodPut, changed, `"other-first", "other-second"`, etag); saved.Code != http.StatusOK {
		t.Fatalf("conditional save status=%d: %s", saved.Code, saved.Body)
	}
	if data, err := os.ReadFile(path); err != nil || !strings.HasPrefix(string(data), bom) ||
		!bytes.Contains(data, []byte("*label")) || !bytes.Contains(data, []byte("port: 8318")) {
		t.Fatalf("successful conditional save lost encoding, aliases or the requested value: %v", err)
	}
}
