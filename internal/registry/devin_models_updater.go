package registry

import (
	"context"
	"fmt"
	"strings"

	log "github.com/sirupsen/logrus"
)

const maxDevinModelsSize = 8 << 20

var devinModelsURLs = []string{
	"https://raw.githubusercontent.com/router-for-me/models/refs/heads/main/devin_models.json",
	"https://models.router-for.me/devin_models.json",
}

var devinModelsUpdater catalogUpdater

// StartDevinModelsUpdater configures the Devin model catalog refresh. Nonpositive hours stop it.
func StartDevinModelsUpdater(ctx context.Context, refreshHours int) {
	devinModelsUpdater.start(ctx, refreshHours, "Devin model", tryRefreshDevinModels)
}

func tryRefreshDevinModels(ctx context.Context, label string) (string, error) {
	unlock, err := devinCatalogRefreshGate.lock(ctx)
	if err != nil {
		return "", err
	}
	var changed bool
	defer func() {
		unlock()
		if changed {
			notifyModelRefresh([]string{"devin"})
		}
	}()
	data, sourceURL, err := fetchDevinModelsFromRemote(ctx)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		log.Warnf("%s: %v, keeping current data", label, err)
		return sourceURL, err
	}
	changed, err = loadDevinModelsFromBytes(data, sourceURL)
	if err != nil {
		log.Warnf("%s: fetched catalog rejected, keeping current data: %v", label, err)
		return "", err
	}
	if !changed {
		log.Infof("%s completed, no changes detected", label)
		return sourceURL, nil
	}
	log.Infof("%s completed, catalog updated", label)
	return sourceURL, nil
}

func fetchDevinModelsFromRemote(ctx context.Context) ([]byte, string, error) {
	sources := catalogSourcesSnapshot(ctx)
	var lastErr error
	for _, source := range catalogSourceURLs(sources.Devin, devinModelsURLs) {
		body, err := readCatalogSource(ctx, source, sources.ProxyURL, maxDevinModelsSize)
		if err != nil {
			lastErr = err
			continue
		}
		if err := ValidateDevinModelsJSON(body); err != nil {
			lastErr = fmt.Errorf("validate Devin catalog: %w", err)
			continue
		}
		return body, source, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no Devin model catalog sources configured")
	}
	return nil, strings.TrimSpace(sources.Devin), lastErr
}
