package management

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/gin-gonic/gin"
)

func TestModelsCatalogRefreshUsesHandlerSourceAndProxySnapshot(t *testing.T) {
	if os.Getenv("CPA_CATALOG_SOURCE_FIXTURE") != "1" {
		command := exec.CommandContext(
			t.Context(), os.Args[0], "-test.run=^TestModelsCatalogRefreshUsesHandlerSourceAndProxySnapshot$",
		)
		command.Env = append(os.Environ(), "CPA_CATALOG_SOURCE_FIXTURE=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("isolated catalog refresh: %v\n%s", err, output)
		}
		return
	}
	base := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(
		func(*http.Request) (*http.Response, error) {
			return nil, errors.New("direct network access is disabled in this fixture")
		},
	)
	t.Cleanup(func() { http.DefaultTransport = base; registry.SetCatalogSources(registry.CatalogSources{}) })
	var calls atomic.Int32
	proxy := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Hostname() != "8.8.8.8" {
					t.Errorf("catalog target=%s", r.URL)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			},
		),
	)
	defer proxy.Close()
	cfg := &config.Config{
		ModelsCatalogSource: "http://8.8.8.8/handler-models", CodexModelsCatalogSource: "http://8.8.8.8/handler-codex",
		DevinModelsCatalogSource: "http://8.8.8.8/handler-devin",
	}
	cfg.ProxyURL = proxy.URL
	registry.SetCatalogSources(
		registry.CatalogSources{
			Models: "/missing/runtime-models.json", Codex: "/missing/runtime-codex.json",
			Devin: "/missing/runtime-devin.json",
		},
	)
	h := NewHandlerWithoutConfigFilePath(cfg, nil)
	t.Cleanup(func() { _ = h.Close() })
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/models-catalog-refresh", nil)
	h.PostModelsCatalogRefresh(c)
	if response.Code != http.StatusBadGateway || calls.Load() != 3 {
		t.Fatalf("refresh=%d calls=%d body=%s", response.Code, calls.Load(), response.Body)
	}
	for _, source := range []string{
		cfg.ModelsCatalogSource, cfg.CodexModelsCatalogSource, cfg.DevinModelsCatalogSource,
	} {
		if !strings.Contains(response.Body.String(), source) {
			t.Fatalf("missing source %s: %s", source, response.Body)
		}
	}
}
