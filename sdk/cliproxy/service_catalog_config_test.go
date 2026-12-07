package cliproxy

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
)

type catalogConfigTransport func(*http.Request) (*http.Response, error)

func (f catalogConfigTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestServiceConfigPublicationPropagatesCatalogSnapshot(t *testing.T) {
	base := http.DefaultTransport
	http.DefaultTransport = catalogConfigTransport(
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
					t.Errorf("unexpected target: %s", r.URL)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			},
		),
	)
	defer proxy.Close()
	service := &Service{}
	previous := &config.Config{
		ModelsCatalogSource: "/missing/previous-models.json", CodexModelsCatalogSource: "/missing/previous-codex.json",
		DevinModelsCatalogSource: "/missing/previous-devin.json",
	}
	service.publishConfig(previous)
	next := &config.Config{
		ModelsCatalogSource: "http://8.8.8.8/service-models", CodexModelsCatalogSource: "http://8.8.8.8/service-codex",
		DevinModelsCatalogSource: "http://8.8.8.8/service-devin",
	}
	next.ProxyURL = proxy.URL
	service.publishConfig(next)
	_, statuses, err := registry.RefreshModelCatalogs(t.Context())
	if err == nil || requests.Load() != 3 {
		t.Fatalf("published proxy calls=%d error=%v", requests.Load(), err)
	}
	for name, source := range map[string]string{
		"catalog": next.ModelsCatalogSource, "codex-catalog": next.CodexModelsCatalogSource,
		"devin-catalog": next.DevinModelsCatalogSource,
	} {
		if statuses[name].Source != source || statuses[name].Refreshed {
			t.Fatalf("published source %s=%+v", name, statuses[name])
		}
	}
}
