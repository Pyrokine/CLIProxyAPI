package management

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

// FetchCopilotQuota reads quota for the scheduler's selected credential version.
func (h *Handler) FetchCopilotQuota(ctx context.Context, entry *quota.Entry) (quota.FetchResult, error) {
	if entry == nil || entry.Type != quota.TypeCopilot || entry.AuthIndex == "" || entry.Disabled ||
		h.authManager == nil {
		return quota.FetchResult{}, errors.New("copilot: quota credential is unavailable")
	}
	auth := h.authByIndex(entry.AuthIndex)
	if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || auth.FileName != entry.FileName ||
		!strings.EqualFold(auth.Provider, copilot.Provider) || auth.AuthKind() != coreauth.AuthKindOAuth ||
		coreauth.IsPluginVirtualAuth(auth) {
		return quota.FetchResult{}, errors.New("copilot: quota credential is unavailable")
	}
	if host := h.quotaPluginHost(); host != nil && host.HasQuotaProviderContext(ctx, copilot.Provider) {
		return quota.FetchResult{}, errors.New("copilot: quota is managed by a plugin")
	}
	revision, _, err := coreauth.QuotaCredentialRevisions(auth)
	if err != nil || !h.quotaScheduler.CopilotBindingMatches(entry, revision) {
		return quota.FetchResult{}, errors.New("copilot: quota credential changed")
	}
	grant, _ := auth.Metadata["refresh_token"].(string)
	client := executor.NewProxyAwareHTTPClient(ctx, h.configSnapshot(), auth, 30*time.Second)
	body, err := copilot.FetchAccountQuota(ctx, client, grant)
	if err != nil {
		return quota.FetchResult{}, err
	}
	current, ok := h.authManager.GetByID(auth.ID)
	if !ok || current.Disabled || current.Status == coreauth.StatusDisabled || current.Generation != auth.Generation ||
		!h.quotaScheduler.CopilotBindingMatches(entry, revision) {
		return quota.FetchResult{}, errors.New("copilot: quota credential changed")
	}
	if err := ctx.Err(); err != nil {
		return quota.FetchResult{}, err
	}
	return quota.CopilotQuotaResult(body, time.Now().UTC())
}
