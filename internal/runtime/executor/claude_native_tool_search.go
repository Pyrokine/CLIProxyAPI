package executor

import (
	"context"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	responsesclaude "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/claude/openai/responses"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

var _ cliproxyauth.NativeToolSearchSupport = (*ClaudeExecutor)(nil)

// SupportsNativeToolSearch resolves an eligible local credential and its wire model.
func (e *ClaudeExecutor) SupportsNativeToolSearch(auth *cliproxyauth.Auth, upstreamModel string) bool {
	if !e.nativeToolSearchEligible(auth, upstreamModel) || e.cfg.Home.Enabled {
		return false
	}
	_, baseURL := claudeCreds(auth)
	if auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		if key := resolveClaudeKeyConfig(e.cfg, auth); key != nil && key.NativeToolSearch != nil {
			return *key.NativeToolSearch
		}
	}
	return strings.TrimSpace(baseURL) == "" || isAnthropicUpstreamBase(baseURL)
}

func (e *ClaudeExecutor) nativeToolSearchEligible(auth *cliproxyauth.Auth, model string) bool {
	if e == nil || e.cfg == nil || !e.cfg.Claude.ToolSearch || e.upstreamRequestLogProvider() != "claude" ||
		auth == nil || auth.Disabled || auth.Status == cliproxyauth.StatusDisabled ||
		!strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") ||
		strings.EqualFold(strings.TrimSpace(auth.Attributes["native_tool_search"]), "false") ||
		!registry.ClaudeSupportsNativeToolSearch(thinking.ParseSuffix(model).ModelName) {
		return false
	}
	apiKey, _ := claudeCreds(auth)
	return strings.TrimSpace(apiKey) != ""
}

func (e *ClaudeExecutor) withNativeToolSearch(
	ctx context.Context, auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
) context.Context {
	if opts.SourceFormat != sdktranslator.FormatOpenAIResponse || helps.APIKeyModelIsCompat(req) {
		return ctx
	}
	if e.SupportsNativeToolSearch(auth, req.Model) {
		return responsesclaude.WithNativeToolSearch(ctx)
	}
	if !e.nativeToolSearchEligible(auth, req.Model) || !e.cfg.Home.Enabled {
		return ctx
	}
	info, ok := cliproxyauth.ResolvedHomeModelInfo(req)
	if ok && thinking.ParseSuffix(info.ID).ModelName == thinking.ParseSuffix(req.Model).ModelName &&
		info.NativeCapabilities != nil &&
		info.NativeCapabilities.ToolSearch != nil && *info.NativeCapabilities.ToolSearch {
		return responsesclaude.WithNativeToolSearch(ctx)
	}
	return ctx
}

func (e *ClaudeExecutor) validateNativeToolSearchModel(
	ctx context.Context,
	selectedModel string,
	req cliproxyexecutor.Request,
	body []byte,
) error {
	if !responsesclaude.NativeToolSearchActive(ctx) {
		return nil
	}
	wireModel := gjson.GetBytes(body, "model").String()
	if helps.APIKeyModelIsCompat(req) || !registry.ClaudeSupportsNativeToolSearch(wireModel) ||
		(e.cfg.Home.Enabled && selectedModel != wireModel) {
		return statusErr{
			code: http.StatusBadRequest, msg: "the final Claude model does not support tool search on this route",
			requestScoped: true, dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
		}
	}
	responsesclaude.ReconcileNativeToolSearch(ctx, body)
	return nil
}
