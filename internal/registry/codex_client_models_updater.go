package registry

import (
	"context"
	"errors"
	"strings"

	log "github.com/sirupsen/logrus"
)

const maxCodexClientModelsSize = 8 << 20

var codexClientModelsURLs = []string{
	"https://raw.githubusercontent.com/router-for-me/models/refs/heads/main/codex_client_models.json",
	"https://models.router-for.me/codex_client_models.json",
}

var codexClientModelsUpdater catalogUpdater

// StartCodexClientModelsUpdater configures the Codex client model catalog refresh. Nonpositive hours stop it.
func StartCodexClientModelsUpdater(ctx context.Context, refreshHours int) {
	codexClientModelsUpdater.start(ctx, refreshHours, "Codex client model", tryRefreshCodexClientModels)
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
