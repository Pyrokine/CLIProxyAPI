package api

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/googleultra"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func fetchGoogleUltraQuotaResultContext(
	ctx context.Context, cfg *config.Config, manager *coreauth.Manager, index string,
) (quota.FetchResult, error) {
	if !googleultra.ExecutionConfigured(cfg) {
		return quota.FetchResult{}, googleultra.ErrNotConfigured
	}
	auth := quotaAuthByIndex(manager, index)
	if auth == nil || auth.Provider != constant.GoogleUltra || auth.Disabled ||
		auth.Status == coreauth.StatusDisabled || coreauth.IsPluginVirtualAuth(auth) {
		return quota.FetchResult{}, errors.New("google-ultra: credential unavailable")
	}
	registered, _ := manager.Executor(constant.GoogleUltra)
	provider, ok := coreauth.ExecutorCapability[*executor.GoogleUltraExecutor](registered)
	if !ok {
		provider = executor.NewGoogleUltraExecutor(cfg)
	}
	prepared, err := manager.PrepareRequestAuth(ctx, provider, auth)
	if err != nil {
		return quota.FetchResult{}, err
	}
	accountID, _ := auth.Metadata["account_id"].(string)
	if prepared == nil || prepared.ID != auth.ID || prepared.Provider != auth.Provider ||
		accountID == "" || prepared.Metadata["account_id"] != accountID {
		return quota.FetchResult{}, errors.New("google-ultra: quota credential changed")
	}
	monthly, err := provider.FetchQuota(ctx, prepared)
	if err != nil {
		return quota.FetchResult{}, err
	}
	data, err := json.Marshal(monthly)
	if err != nil {
		return quota.FetchResult{}, err
	}
	return newQuotaFetchResult(data, "google_ultra_quota", time.Now().UTC(), ""), nil
}
