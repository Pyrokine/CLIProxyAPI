package registry

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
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

func TestCatalogSourcesFilesProxySnapshotsAndExplicitFailures(t *testing.T) {
	original := catalogSourcesSnapshot(t.Context())
	t.Cleanup(func() { SetCatalogSources(original) })
	general := []byte(
		`{"claude":[{"id":"synthetic-catalog-model","object":"model","owned_by":"anthropic",` +
			`"context_length":4096,"max_completion_tokens":1024}]}`,
	)
	codex := testCodexClientCatalog(t, testCodexClientModel("synthetic-catalog-model", 1))
	devin := []byte(`{"devin":[{"id":"synthetic-catalog-model","context_length":4096,"max_completion_tokens":1024}]}`)
	dir := t.TempDir()
	sources := CatalogSources{
		Models: filepath.Join(dir, "models.json"), Codex: filepath.Join(dir, "codex.json"),
		Devin: filepath.Join(dir, "devin.json"),
	}
	for path, body := range map[string][]byte{sources.Models: general, sources.Codex: codex, sources.Devin: devin} {
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	SetCatalogSources(sources)
	if data, source, _ := fetchModelsFromRemote(t.Context(), getModels()); data == nil || source != sources.Models {
		t.Fatalf("general file source = %s", source)
	}
	if data, source, err := fetchCodexClientModelsFromRemote(t.Context()); err != nil ||
		string(data) != string(codex) || source != sources.Codex {
		t.Fatalf("Codex file source = %s: %v", source, err)
	}
	if data, source, err := fetchDevinModelsFromRemote(t.Context()); err != nil ||
		string(data) != string(devin) || source != sources.Devin {
		t.Fatalf("Devin file source = %s: %v", source, err)
	}
	var requests atomic.Int32
	proxy := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Hostname() != "8.8.8.8" {
					t.Errorf("unexpected proxy destination %s", r.URL)
				}
				switch r.URL.Path {
				case "/models":
					_, _ = w.Write(general)
				case "/codex":
					_, _ = w.Write(codex)
				case "/devin":
					_, _ = w.Write(devin)
				default:
					t.Errorf("unexpected proxy path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			},
		),
	)
	defer proxy.Close()
	remote := CatalogSources{
		Models: "http://8.8.8.8/models", Codex: "http://8.8.8.8/codex", Devin: "http://8.8.8.8/devin",
		ProxyURL: proxy.URL,
	}
	SetCatalogSources(remote)
	ctx := context.WithValue(t.Context(), catalogSourcesKey{}, catalogSourcesSnapshot(t.Context()))
	SetCatalogSources(CatalogSources{ProxyURL: "invalid://synthetic-user:synthetic-pass@127.0.0.1"})
	if data, _, _ := fetchModelsFromRemote(ctx, getModels()); data == nil {
		t.Fatal("general did not use captured proxy")
	}
	if data, _, _ := fetchCodexClientModelsFromRemote(ctx); data == nil {
		t.Fatal("Codex did not use captured proxy")
	}
	if data, _, err := fetchDevinModelsFromRemote(ctx); err != nil || data == nil {
		t.Fatalf("Devin proxy: %v", err)
	}
	if requests.Load() != 3 {
		t.Fatalf("proxy calls=%d", requests.Load())
	}
	if _, err := readCatalogSource(
		t.Context(), remote.Models, "invalid://synthetic-user:synthetic-pass@127.0.0.1", 1024,
	); err == nil || strings.Contains(err.Error(), "synthetic-user") || strings.Contains(
		err.Error(), "synthetic-pass",
	) {
		t.Fatalf("proxy error: %v", err)
	}
	if requests.Load() != 3 {
		t.Fatal("invalid proxy sent a request")
	}
	direct, err := catalogHTTPClient("direct")
	if err != nil {
		t.Fatal(err)
	}
	base := direct.Transport.(interface{ BaseTransport() http.RoundTripper }).BaseTransport().(*http.Transport)
	if base.Proxy != nil {
		t.Fatal("direct catalog transport uses environment proxy")
	}
	configured, _, err := proxyutil.BuildHTTPTransport(proxy.URL)
	if err != nil || configured.Proxy == nil {
		t.Fatal("private proxy was rejected")
	}
	missing := sources
	missing.Models = filepath.Join(dir, "missing.json")
	missing.Codex = missing.Models
	missing.Devin = missing.Models
	SetCatalogSources(missing)
	if data, source, _ := fetchModelsFromRemote(t.Context(), getModels()); data != nil || source != missing.Models {
		t.Fatal("explicit source silently changed")
	}
	if data, source, _ := fetchCodexClientModelsFromRemote(t.Context()); data != nil || source != missing.Codex {
		t.Fatal("explicit Codex source silently changed")
	}
	if data, source, err := fetchDevinModelsFromRemote(t.Context()); err == nil ||
		data != nil || source != missing.Devin {
		t.Fatal("explicit Devin source silently changed")
	}
	if len(catalogSourceURLs("", []string{"builtin"})) != 1 || catalogSourceURLs(
		"", []string{"builtin"},
	)[0] != "builtin" {
		t.Fatal("clearing a source did not restore defaults")
	}
}

type catalogReadFunc func([]byte) (int, error)

func (f catalogReadFunc) Read(buffer []byte) (int, error) { return f(buffer) }

func TestCatalogSourceCancellationWhileReadingBody(t *testing.T) {
	original := http.DefaultTransport
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	http.DefaultTransport = catalogFixtureRoundTripper(
		func(request *http.Request) (*http.Response, error) {
			if deadline, ok := request.Context().Deadline(); !ok || time.Until(deadline) > modelsFetchTimeout {
				t.Error("catalog request has no bounded timeout")
			}
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header),
				Body: io.NopCloser(catalogReadFunc(func([]byte) (int, error) { cancel(); return 0, context.Canceled })),
			}, nil
		},
	)
	t.Cleanup(func() { http.DefaultTransport = original })
	if _, err := readCatalogSource(ctx, "http://8.8.8.8/catalog", "", 1024); !errors.Is(err, context.Canceled) {
		t.Fatalf("read cancellation was hidden: %v", err)
	}
}
