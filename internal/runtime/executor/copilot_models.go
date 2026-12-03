package executor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

const CopilotCatalogMaxAge = 2 * time.Hour

func copilotGrant(a *cliproxyauth.Auth) (accountID int64, grant string, ok bool) {
	if a == nil || a.Disabled || a.Status == cliproxyauth.StatusDisabled || !strings.EqualFold(
		a.Provider, copilot.Provider,
	) ||
		a.AuthKind() != cliproxyauth.AuthKindOAuth || cliproxyauth.IsPluginVirtualAuth(a) {
		return 0, "", false
	}
	id, _ := a.Metadata["account_id"].(string)
	accountID, _ = strconv.ParseInt(id, 10, 64)
	grant, _ = a.Metadata["refresh_token"].(string)
	return accountID, grant, accountID > 0 && copilot.ValidCredential(grant)
}

func copilotInference(a *cliproxyauth.Auth, now time.Time) (base, token string, ok bool) {
	if a == nil || a.Disabled || a.Status == cliproxyauth.StatusDisabled || !strings.EqualFold(
		a.Provider, copilot.Provider,
	) ||
		a.AuthKind() != cliproxyauth.AuthKindOAuth || cliproxyauth.IsPluginVirtualAuth(a) {
		return "", "", false
	}
	base, _ = a.Metadata["base_url"].(string)
	token, _ = a.Metadata["access_token"].(string)
	grant, _ := a.Metadata["refresh_token"].(string)
	expires, hasExpiry := a.AccessTokenExpirationTime()
	return strings.TrimSuffix(base, "/"), token,
		token != grant && copilot.TrustedAPI(base) && copilot.ValidCredential(token) && hasExpiry && now.Before(expires)
}

func copilotCatalogBinding(a *cliproxyauth.Auth) [32]byte {
	id, grant, ok := copilotGrant(a)
	if !ok || a.ID == "" {
		return [32]byte{}
	}
	base, _ := a.Metadata["base_url"].(string)
	if !copilot.TrustedAPI(base) {
		return [32]byte{}
	}
	return sha256.Sum256(fmt.Appendf(nil, "%q:%d:%q:%q:%q", a.ID, id, strings.TrimSuffix(base, "/"), a.ProxyURL, grant))
}

func CopilotPresetModels(a *cliproxyauth.Auth) []*registry.ModelInfo {
	now := time.Now()
	if _, _, ok := copilotInference(a, now); !ok {
		return nil
	}
	binding := copilotCatalogBinding(a)
	if binding == [32]byte{} {
		return nil
	}
	expires, _ := a.AccessTokenExpirationTime()
	if maxExpiry := now.Add(CopilotCatalogMaxAge); maxExpiry.Before(expires) {
		expires = maxExpiry
	}
	models := registry.CopilotModelPresets()
	for _, model := range models {
		model.CopilotRoute.Binding, model.CopilotRoute.ExpiresAt = binding, expires
	}
	return models
}

// DiscoverCopilotModels reads account eligibility without modifying the credential or registry.
func DiscoverCopilotModels(ctx context.Context, cfg *config.Config, a *cliproxyauth.Auth) (
	[]*registry.ModelInfo,
	error,
) {
	now := time.Now()
	base, token, ok := copilotInference(a, now)
	binding := copilotCatalogBinding(a)
	if !ok || binding == [32]byte{} {
		return nil, copilot.HTTPError{Code: http.StatusUnauthorized}
	}
	client := newProxyAwareHTTPClient(ctx, cfg, a, 30*time.Second)
	models, err := copilot.FetchCatalog(ctx, client, base, token)
	if err != nil {
		return nil, err
	}
	out := make([]*registry.ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if _, exists := seen[model.ID]; exists {
			return nil, fmt.Errorf("copilot: duplicate model ID in account directory")
		}
		seen[model.ID] = struct{}{}
		if info := copilotAccountModel(model, binding, now.Add(CopilotCatalogMaxAge)); info != nil {
			out = append(out, info)
		}
	}
	return out, nil
}

func copilotAccountModel(model copilot.Model, binding [32]byte, expires time.Time) *registry.ModelInfo {
	if model.Picker != nil && !*model.Picker || model.Policy.State != "" && model.Policy.State != "enabled" ||
		model.Capabilities.Type != "" && model.Capabilities.Type != "chat" {
		return nil
	}
	info := registry.CopilotModelPreset(model.ID)
	if info == nil {
		parsed := thinking.ParseSuffix(model.ID)
		if !parsed.HasSuffix || len(model.Endpoints) == 0 {
			return nil
		}
		info = registry.CopilotModelPreset(parsed.ModelName)
		if info == nil {
			return nil
		}
		// The authenticated directory must offer the literal variant and its protocol.
		info.ID, info.CatalogName, info.CopilotRoute.ModelID = model.ID, model.ID, model.ID
	}
	route := info.CopilotRoute
	if model.Endpoints != nil && !slices.Contains(model.Endpoints, route.Endpoint) {
		var endpoint string
		for _, supported := range []string{copilot.ResponsesEndpoint, copilot.MessagesEndpoint, copilot.ChatEndpoint} {
			if slices.Contains(model.Endpoints, supported) {
				endpoint = supported
				break
			}
		}
		if endpoint == "" {
			return nil
		}
		route = &registry.CopilotRoute{ModelID: model.ID, Endpoint: endpoint}
		info.CopilotRoute, info.Thinking = route, nil
	}
	route.Binding, route.ExpiresAt = binding, expires
	limits, supports := model.Capabilities.Limits, model.Capabilities.Supports
	if limits.NonStreaming > 0 {
		route.NonStreamingLimit = limits.NonStreaming
	}
	route.NoTools = supports.Tools != nil && !*supports.Tools
	info.DisplayName = model.Name
	info.ContextLength, info.InputTokenLimit = max(0, limits.Context), max(0, limits.Input)
	info.OutputTokenLimit, info.MaxCompletionTokens = max(0, limits.Output), max(0, limits.Output)
	info.SupportedInputModalities = []string{"TEXT"}
	if supports.Vision != nil {
		info.ExplicitInputModalities = true
		if *supports.Vision {
			info.SupportedInputModalities = append(info.SupportedInputModalities, "IMAGE")
		}
	}
	info.Thinking = copilotAccountThinking(model, route, info.Thinking)
	if info.Thinking != nil {
		if slices.Contains(info.Thinking.Levels, model.DefaultEffort) {
			route.DefaultEffort = model.DefaultEffort
		} else if !slices.Contains(info.Thinking.Levels, route.DefaultEffort) {
			route.DefaultEffort = ""
		}
		if route.DefaultBudget > 0 && info.Thinking.Max > 0 {
			route.DefaultBudget = min(max(route.DefaultBudget, info.Thinking.Min), info.Thinking.Max)
		} else {
			route.DefaultBudget = 0
		}
	} else {
		route.DefaultEffort, route.DefaultBudget = "", 0
	}
	if info.MaxCompletionTokens > 0 && route.DefaultMaxTokens > info.MaxCompletionTokens {
		route.DefaultMaxTokens = info.MaxCompletionTokens
	}
	return info
}

func copilotAccountThinking(
	model copilot.Model,
	route *registry.CopilotRoute,
	preset *registry.ThinkingSupport,
) *registry.ThinkingSupport {
	supports := model.Capabilities.Supports
	if supports.Thinking != nil && !*supports.Thinking {
		route.Adaptive = ""
		return nil
	}
	var levels []string
	if preset != nil {
		levels = preset.Levels
	}
	if len(supports.Effort) > 0 {
		var explicit []string
		switch {
		case string(supports.Effort) == "false":
			levels = nil
		case json.Unmarshal(supports.Effort, &explicit) == nil && explicit != nil:
			levels = nil
			for _, level := range explicit {
				if slices.Contains([]string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, level) &&
					!slices.Contains(levels, level) {
					levels = append(levels, level)
				}
			}
		}
	}
	minBudget, maxBudget := 0, 0
	if route.Endpoint == copilot.MessagesEndpoint {
		switch string(supports.Adaptive) {
		case `false`, `"unsupported"`:
			route.Adaptive = ""
		case `true`:
			if route.Adaptive == "" {
				route.Adaptive = "optional"
			}
		case `"optional"`, `"required"`, `"adaptive_only"`:
			route.Adaptive = strings.Trim(string(supports.Adaptive), `"`)
		}
		if route.Adaptive == "" {
			levels = nil
		}
		if route.Adaptive != "adaptive_only" && route.Adaptive != "required" && supports.MaxBudget > 0 &&
			supports.MinBudget >= 0 &&
			supports.MinBudget <= supports.MaxBudget {
			minBudget, maxBudget = supports.MinBudget, supports.MaxBudget
		}
	}
	if len(levels) == 0 && maxBudget == 0 {
		return nil
	}
	return &registry.ThinkingSupport{
		Levels: levels, Min: minBudget, Max: maxBudget,
		ZeroAllowed: route.Endpoint == copilot.MessagesEndpoint && route.Adaptive != "adaptive_only" || slices.Contains(
			levels, "none",
		),
	}
}
