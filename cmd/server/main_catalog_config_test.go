package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
)

type catalogStartupTransport func(*http.Request) (*http.Response, error)

func (f catalogStartupTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCatalogStartupPublishesSourcesAndProxyWithoutStartingUpdater(t *testing.T) {
	base := http.DefaultTransport
	http.DefaultTransport = catalogStartupTransport(
		func(*http.Request) (*http.Response, error) {
			return nil, errors.New("direct network is disabled in this fixture")
		},
	)
	t.Cleanup(func() { http.DefaultTransport = base; registry.SetCatalogSources(registry.CatalogSources{}) })
	var requests atomic.Int32
	proxy := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Hostname() != "8.8.8.8" {
					t.Errorf("unexpected catalog target: %s", r.URL)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			},
		),
	)
	defer proxy.Close()
	cfg := &config.Config{
		ModelsCatalogSource: "http://8.8.8.8/startup-models", CodexModelsCatalogSource: "http://8.8.8.8/startup-codex",
		DevinModelsCatalogSource: "http://8.8.8.8/startup-devin",
	}
	cfg.ProxyURL = proxy.URL
	startModelCatalogUpdaters(false, false, 0, cfg)
	_, statuses, err := registry.RefreshModelCatalogs(t.Context())
	if err == nil || requests.Load() != 3 {
		t.Fatalf("startup snapshot requests=%d error=%v", requests.Load(), err)
	}
	for name, source := range map[string]string{
		"catalog": cfg.ModelsCatalogSource, "codex-catalog": cfg.CodexModelsCatalogSource,
		"devin-catalog": cfg.DevinModelsCatalogSource,
	} {
		if statuses[name].Source != source || statuses[name].Refreshed {
			t.Fatalf("startup source %s=%+v", name, statuses[name])
		}
	}
}
