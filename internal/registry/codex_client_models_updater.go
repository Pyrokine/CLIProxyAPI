package registry

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const maxCodexClientModelsSize = 8 << 20

var codexClientModelsURLs = []string{
	"https://raw.githubusercontent.com/router-for-me/models/refs/heads/main/codex_client_models.json",
	"https://models.router-for.me/codex_client_models.json",
}

var codexClientModelsUpdaterOnce sync.Once

// StartCodexClientModelsUpdater starts a background updater that fetches the
// Codex client model catalog immediately and then uses the configured refresh interval.
// Safe to call multiple times; only one updater will run.
func StartCodexClientModelsUpdater(ctx context.Context, refreshHours int) {
	interval, enabled := modelRefreshInterval(refreshHours)
	if !enabled {
		return
	}
	codexClientModelsUpdaterOnce.Do(
		func() {
			go runCodexClientModelsUpdater(ctx, interval)
		},
	)
}

func runCodexClientModelsUpdater(ctx context.Context, interval time.Duration) {
	if _, err := tryRefreshCodexClientModels(
		ctx, "startup Codex client model refresh",
	); err != nil && ctx.Err() != nil {
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	log.Infof("periodic Codex client model refresh started (interval=%s)", interval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := tryRefreshCodexClientModels(
				ctx, "periodic Codex client model refresh",
			); err != nil && ctx.Err() != nil {
				return
			}
		}
	}
}

func tryRefreshCodexClientModels(ctx context.Context, label string) (string, error) {
	unlock, err := codexCatalogRefreshGate.lock(ctx)
	if err != nil {
		return "", err
	}
	var effortChanged bool
	defer func() {
		unlock()
		if effortChanged {
			notifyModelRefresh([]string{"codex"})
		}
	}()
	data, sourceURL, errFetch := fetchCodexClientModelsFromRemote(ctx)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if errFetch != nil {
		log.Warnf("%s: %v; keeping current data", label, errFetch)
		return sourceURL, errFetch
	}

	effortChanged, err = loadCodexClientModelsFromBytes(data, sourceURL)
	if err != nil {
		log.Warnf("%s: fetched catalog rejected, keeping current data: %v", label, err)
		return "", err
	}
	log.Infof("%s completed, Codex plan capabilities changed: %t", label, effortChanged)
	return sourceURL, nil
}

func fetchCodexClientModelsFromRemote(ctx context.Context) ([]byte, string, error) {
	sources := catalogSourcesSnapshot(ctx)
	var lastErr error
	for _, source := range catalogSourceURLs(sources.Codex, codexClientModelsURLs) {
		data, err := readCatalogSource(ctx, source, sources.ProxyURL, maxCodexClientModelsSize)
		if err != nil {
			lastErr = err
			continue
		}
		if err := ValidateCodexClientModelsJSON(data); err != nil {
			lastErr = errors.New("invalid Codex client models catalog")
			continue
		}
		return data, source, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no Codex client model catalog sources configured")
	}
	return nil, strings.TrimSpace(sources.Codex), lastErr
}
