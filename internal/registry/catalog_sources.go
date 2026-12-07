package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
)

// CatalogSources binds a refresh to one configuration snapshot.
type CatalogSources struct {
	Models   string
	Codex    string
	Devin    string
	ProxyURL string
}

type catalogSourcesKey struct{}

var catalogSourceConfig struct {
	sync.RWMutex
	value CatalogSources
}

func SetCatalogSources(sources CatalogSources) {
	catalogSourceConfig.Lock()
	catalogSourceConfig.value = sources
	catalogSourceConfig.Unlock()
}

func catalogSourcesSnapshot(ctx context.Context) CatalogSources {
	if sources, ok := ctx.Value(catalogSourcesKey{}).(CatalogSources); ok {
		return sources
	}
	catalogSourceConfig.RLock()
	defer catalogSourceConfig.RUnlock()
	return catalogSourceConfig.value
}

func catalogSourceURLs(source string, defaults []string) []string {
	if source = strings.TrimSpace(source); source != "" {
		return []string{source}
	}
	return defaults
}

// ValidateCatalogSource validates syntax without accessing the configured resource.
func ValidateCatalogSource(source string) error {
	source = strings.TrimSpace(source)
	if source == "" || filepath.IsAbs(source) {
		return nil
	}
	parsed, err := url.Parse(source)
	if err != nil || parsed.User != nil || parsed.Fragment != "" {
		return errors.New("catalog source must be an HTTP(S) URL or an absolute file path")
	}
	if err := proxyutil.ValidateHTTPURL(source); err != nil {
		return errors.New("catalog source must be an HTTP(S) URL or an absolute file path")
	}
	return nil
}

func readCatalogSource(ctx context.Context, source, proxyURL string, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateCatalogSource(source); err != nil {
		return nil, err
	}
	var reader io.ReadCloser
	readContext := ctx
	if filepath.IsAbs(source) {
		if info, err := os.Stat(source); err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("catalog source must be a readable regular file")
		}
		file, err := os.Open(source)
		if err != nil {
			return nil, errors.New("cannot open catalog source file")
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = file.Close()
			return nil, errors.New("catalog source must be a regular file")
		}
		reader = file
	} else {
		client, err := catalogHTTPClient(proxyURL)
		if err != nil {
			return nil, err
		}
		requestCtx, cancel := context.WithTimeout(ctx, modelsFetchTimeout)
		defer cancel()
		readContext = requestCtx
		request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, source, nil)
		if err != nil {
			return nil, errors.New("cannot create catalog request")
		}
		response, err := client.Do(request)
		if err != nil {
			if requestCtx.Err() != nil {
				return nil, requestCtx.Err()
			}
			return nil, errors.New("catalog request failed")
		}
		if response.StatusCode != http.StatusOK {
			_ = response.Body.Close()
			return nil, fmt.Errorf("catalog source returned status %d", response.StatusCode)
		}
		if response.ContentLength > limit {
			_ = response.Body.Close()
			return nil, fmt.Errorf("catalog source payload exceeds %d bytes", limit)
		}
		reader = response.Body
	}
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	closeErr := reader.Close()
	if err != nil || closeErr != nil {
		if readContext.Err() != nil {
			return nil, readContext.Err()
		}
		return nil, errors.New("cannot read catalog source")
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("catalog source payload exceeds %d bytes", limit)
	}
	return data, readContext.Err()
}

// CatalogSourceStatus 记录一次单独的目录刷新结果。
type CatalogSourceStatus struct {
	Source    string `json:"source,omitempty"`
	Refreshed bool   `json:"refreshed"`
	Skipped   bool   `json:"skipped,omitempty"`
	Error     string `json:"error,omitempty"`
}

type catalogRefreshGate chan struct{}

var (
	generalCatalogRefreshGate = make(catalogRefreshGate, 1)
	codexCatalogRefreshGate   = make(catalogRefreshGate, 1)
	devinCatalogRefreshGate   = make(catalogRefreshGate, 1)
)

func (g catalogRefreshGate) lock(ctx context.Context) (func(), error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case g <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-g
			return nil, err
		}
		return func() { <-g }, nil
	}
}

// RefreshModelCatalogs 使用现有发布入口分别刷新主目录、Codex 客户端目录和 Devin 目录。
func RefreshModelCatalogs(ctx context.Context, configured ...CatalogSources) (
	CatalogMeta,
	map[string]CatalogSourceStatus,
	error,
) {
	sources := catalogSourcesSnapshot(ctx)
	if len(configured) > 0 {
		sources = configured[0]
	}
	ctx = context.WithValue(ctx, catalogSourcesKey{}, sources)
	catalogs, err := refreshCatalogSources(
		ctx, map[string]func(context.Context) (string, error){
			"catalog": func(ctx context.Context) (string, error) {
				return tryRefreshModels(ctx, "manual model refresh")
			},
			"codex-catalog": func(ctx context.Context) (string, error) {
				return tryRefreshCodexClientModels(ctx, "manual Codex client model refresh")
			},
			"devin-catalog": func(ctx context.Context) (string, error) {
				return tryRefreshDevinModels(ctx, "manual Devin model refresh")
			},
		},
	)
	return GetCatalogMeta(), catalogs, err
}

func refreshCatalogSources(
	ctx context.Context,
	sources map[string]func(context.Context) (string, error),
) (map[string]CatalogSourceStatus, error) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	results := make(map[string]CatalogSourceStatus, len(sources))
	var failures []error
	for name, refresh := range sources {
		wg.Go(
			func() {
				source, err := refresh(ctx)
				status := CatalogSourceStatus{Source: source, Refreshed: err == nil}
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					status.Error = "refresh_failed"
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						status.Error = err.Error()
					}
					failures = append(failures, err)
				}
				results[name] = status
			},
		)
	}
	wg.Wait()
	return results, errors.Join(failures...)
}
