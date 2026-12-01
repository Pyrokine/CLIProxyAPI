package executor

import (
	"context"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func codexNativeResponsesRoute(ctx context.Context, auth *cliproxyauth.Auth, baseURL string) bool {
	return !codexSIWCSelected(ctx) && auth.AuthKind() == cliproxyauth.AuthKindOAuth &&
		strings.TrimRight(baseURL, "/") == codexDefaultBaseURL
}

func codexModelUsesResponsesLite(model string) bool {
	name := strings.ToLower(strings.TrimSpace(thinking.ParseSuffix(model).ModelName))
	for _, entry := range gjson.GetBytes(registry.GetCodexClientModelsJSON(), "models").Array() {
		if entry.Get("slug").Str == name {
			return entry.Get("use_responses_lite").Type == gjson.True
		}
	}
	return false
}

func codexNativeFeatureHeaders(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	model string,
	incoming http.Header,
) http.Header {
	request := (&http.Request{Header: make(http.Header)}).WithContext(ctx)
	for name, values := range incoming {
		if strings.EqualFold(name, codexResponsesLiteHeader) {
			request.Header[http.CanonicalHeaderKey(name)] = values
		}
	}
	util.ApplyCustomHeadersFromAttrs(request, auth.Attributes, incoming)
	applyModelHeaderOverrides(request.Header, model, "codex")
	return request.Header
}

func codexRequestHasHostedImageReasoning(body []byte, model string) bool {
	if thinking.ParseSuffix(model).HasSuffix || strings.TrimSpace(gjson.GetBytes(body, "reasoning.effort").Str) != "" {
		return true
	}
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").Str == "configuration_update" && strings.TrimSpace(item.Get("reasoning.effort").Str) != "" {
			return true
		}
	}
	return false
}

func validateCodexHostedImages(body []byte, finalHeaders http.Header, model string, cfg *config.Config) error {
	if cfg != nil && cfg.DisableImageGeneration == config.DisableImageGenerationPassthrough {
		return nil
	}
	choice := gjson.GetBytes(body, "tool_choice")
	if !(choice.Str == "required" || choice.Get("type").Str == "image_generation" ||
		choice.Get("type").Str == "allowed_tools" && choice.Get("mode").Str == "required") {
		return nil
	}
	if !isCodexResponsesLiteRequest(body, finalHeaders) && !codexModelUsesResponsesLite(model) {
		return nil
	}
	var image, other bool
	observe := func(tools gjson.Result) {
		for _, tool := range tools.Array() {
			if tool.Get("type").Str == "image_generation" {
				image = true
			} else {
				other = true
			}
		}
	}
	observe(gjson.GetBytes(body, "tools"))
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").Str == "additional_tools" {
			observe(item.Get("tools"))
		}
	}
	if !image {
		return nil
	}
	switch choice.Get("type").Str {
	case "allowed_tools":
		allowed := choice.Get("tools").Array()
		if len(allowed) == 0 {
			return nil
		}
		for _, tool := range allowed {
			if tool.Get("type").Str != "image_generation" {
				return nil
			}
		}
	case "image_generation":
	default:
		if other {
			return nil
		}
	}
	return statusErr{
		code: http.StatusBadRequest, requestScoped: true, dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
		msg: ("Hosted image_generation cannot be forced on this Codex Responses Lite route; use /v1/images/" +
			"generations or /v1/images/edits"),
	}
}

func ensureCodexWebSearchToolForHistory(body []byte) ([]byte, error) {
	if !gjson.GetBytes(body, `input.#(type=="web_search_call")`).Exists() {
		return body, nil
	}
	tools := gjson.GetBytes(body, "tools")
	for _, tool := range tools.Array() {
		switch tool.Get("type").Str {
		case "web_search", "web_search_preview", "web_search_preview_2025_03_11":
			return body, nil
		}
	}
	if !tools.IsArray() {
		return sjson.SetRawBytes(body, "tools", []byte(`[{"type":"web_search"}]`))
	}
	return sjson.SetRawBytes(body, "tools.-1", []byte(`{"type":"web_search"}`))
}
