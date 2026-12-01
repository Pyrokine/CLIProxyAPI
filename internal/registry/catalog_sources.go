package registry

import (
	"context"
	"errors"
	"sync"
)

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
func RefreshModelCatalogs(ctx context.Context) (CatalogMeta, map[string]CatalogSourceStatus, error) {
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
