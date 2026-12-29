package executor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func normalizeCopilotPayload(
	route *registry.CopilotRoute, from, to translator.Format,
	source, translated []byte, stream bool,
) ([]byte, error) {
	body := translated
	var err error
	set := func(path string, value any) {
		if err == nil {
			body, err = sjson.SetBytes(body, path, value)
		}
	}
	setDefault := func(path string, value any) {
		if !gjson.GetBytes(body, path).Exists() {
			set(path, value)
		}
	}
	set("model", route.ModelID)
	set("stream", stream)
	switch to {
	case translator.FormatOpenAI:
		if route.DefaultToolChoice != "" && gjson.GetBytes(body, "tools.0").Exists() {
			setDefault("tool_choice", route.DefaultToolChoice)
		}
		if stream {
			setDefault("stream_options.include_usage", true)
		}
		for i, message := range gjson.GetBytes(body, "messages").Array() {
			prefix := "messages." + strconv.Itoa(i)
			role := message.Get("role").String()
			if role == "developer" {
				set(prefix+".role", "system")
			}
			if role == "assistant" || role == "system" || role == "developer" {
				if text, ok := copilotFlatText(message.Get("content")); ok {
					set(prefix+".content", text)
				}
			}
		}
	case translator.FormatClaude:
		if route.AdaptiveBinding && gjson.GetBytes(body, "thinking.type").String() == "adaptive" &&
			!gjson.GetBytes(body, "thinking.block_binding").Exists() {
			set("thinking.block_binding.prefix_mismatch_behavior", "drop_block")
		}
		if err == nil {
			body, err = stripPromptCacheOptions(body)
		}
	case translator.FormatOpenAIResponse:
		if from != to {
			if tier := gjson.GetBytes(body, "service_tier"); tier.Type == gjson.String &&
				strings.EqualFold(strings.TrimSpace(tier.String()), "ultrafast") {
				body, err = sjson.DeleteBytes(body, "service_tier")
			}
			for _, path := range []string{"temperature", "top_p", "max_output_tokens", "store", "parallel_tool_calls"} {
				if value := gjson.GetBytes(source, path); value.Exists() {
					set(path, value.Value())
				}
			}
			if !gjson.GetBytes(source, "max_output_tokens").Exists() {
				for _, path := range []string{"max_completion_tokens", "max_tokens"} {
					if limit := gjson.GetBytes(source, path); limit.Exists() {
						set("max_output_tokens", limit.Value())
						break
					}
				}
			}
		}
		setDefault("store", false)
		if !gjson.GetBytes(body, "previous_response_id").Exists() && !gjson.GetBytes(body, "conversation").Exists() {
			setDefault("tools", []any{})
		}
		if route.DefaultVerbosity != "" {
			setDefault("text.verbosity", route.DefaultVerbosity)
		}
		for i, tool := range gjson.GetBytes(body, "tools").Array() {
			if tool.Get("type").String() == "function" {
				setDefault("tools."+strconv.Itoa(i)+".strict", false)
			}
		}
	}
	if err != nil {
		return nil, copilotRequestError(http.StatusBadRequest, "copilot: failed to normalize request payload")
	}
	return body, nil
}

// Claude translators can supply max_tokens even when the caller omitted a limit.
func copilotSourceHasLimit(from translator.Format, source []byte) bool {
	switch from {
	case translator.FormatOpenAI:
		return common.CodexOutputTokenLimit(
			gjson.GetBytes(source, "max_tokens"), gjson.GetBytes(source, "max_completion_tokens"),
		) != ""
	case translator.FormatOpenAIResponse:
		return gjson.GetBytes(source, "max_output_tokens").Type == gjson.Number
	case translator.FormatGemini, translator.FormatInteractions:
		first, second := "generationConfig", "generation_config"
		if from == translator.FormatInteractions {
			first, second = second, first
		}
		cfg := common.GeminiField(gjson.ParseBytes(source), gjson.Result.IsObject, first, second)
		return cfg.Get("maxOutputTokens").Exists() || cfg.Get("max_output_tokens").Exists()
	default:
		return gjson.GetBytes(source, "max_tokens").Exists()
	}
}

func seedCopilotThinking(
	info *registry.ModelInfo, from, to translator.Format,
	source, payload []byte, stream, explicitSuffix bool,
) ([]byte, error) {
	route := info.CopilotRoute
	set := func(path string, value any) error {
		var err error
		payload, err = sjson.SetBytes(payload, path, value)
		return err
	}
	if to == translator.FormatClaude && (!gjson.GetBytes(payload, "max_tokens").Exists() ||
		from != to && !copilotSourceHasLimit(from, source)) {
		limit := route.DefaultMaxTokens
		if limit <= 0 {
			limit = int(gjson.GetBytes(payload, "max_tokens").Int())
		}
		if limit <= 0 {
			limit = 4096
		}
		if info.MaxCompletionTokens > 0 {
			limit = min(limit, info.MaxCompletionTokens)
		}
		if !stream && route.NonStreamingLimit > 0 {
			limit = min(limit, route.NonStreamingLimit)
		}
		if err := set("max_tokens", limit); err != nil {
			return nil, err
		}
	}
	if explicitSuffix || info.Thinking == nil {
		return payload, nil
	}
	switch to {
	case translator.FormatOpenAI:
		if route.DefaultEffort != "" && !gjson.GetBytes(payload, "reasoning_effort").Exists() {
			return sjson.SetBytes(payload, "reasoning_effort", route.DefaultEffort)
		}
	case translator.FormatOpenAIResponse:
		if route.DefaultEffort != "" && !gjson.GetBytes(payload, "reasoning.effort").Exists() {
			return sjson.SetBytes(payload, "reasoning.effort", route.DefaultEffort)
		}
	case translator.FormatClaude:
		if gjson.GetBytes(payload, "thinking").Exists() || gjson.GetBytes(payload, "output_config.effort").Exists() {
			return payload, nil
		}
		if route.DefaultEffort != "" {
			if err := set("thinking.type", "adaptive"); err != nil {
				return nil, err
			}
			return sjson.SetBytes(payload, "output_config.effort", route.DefaultEffort)
		}
		if route.DefaultBudget > 0 && int64(route.DefaultBudget) < gjson.GetBytes(payload, "max_tokens").Int() {
			return sjson.SetBytes(
				payload, "thinking", map[string]any{"type": "enabled", "budget_tokens": route.DefaultBudget},
			)
		}
	}
	return payload, nil
}

func copilotFlatText(content gjson.Result) (string, bool) {
	if !content.IsArray() || len(content.Array()) == 0 {
		return "", false
	}
	var out strings.Builder
	for i, part := range content.Array() {
		if part.Get("type").String() != "text" || part.Get("text").Type != gjson.String {
			return "", false
		}
		if i != 0 {
			out.WriteByte('\n')
		}
		out.WriteString(part.Get("text").String())
	}
	return out.String(), true
}

func validateCopilotPayload(body []byte, info *registry.ModelInfo, stream, countOnly bool) error {
	route := info.CopilotRoute
	if !copilotJSONObject(body) || gjson.GetBytes(body, "model").String() != route.ModelID {
		return copilotRequestError(http.StatusBadRequest, "copilot: final model must match the selected account route")
	}
	flag := gjson.GetBytes(body, "stream")
	if !countOnly && (flag.Exists() && flag.Type != gjson.False && flag.Type != gjson.True || flag.Bool() != stream) {
		return copilotRequestError(
			http.StatusBadRequest, "copilot: payload stream mode does not match the requested response mode",
		)
	}
	if route.NoTools && gjson.GetBytes(body, "tools.0").Exists() {
		return copilotRequestError(http.StatusBadRequest, "copilot: selected model does not support tools")
	}
	if route.Endpoint == copilot.MessagesEndpoint {
		if info.Thinking != nil && route.Adaptive == "adaptive_only" && gjson.GetBytes(
			body, "thinking.type",
		).String() == "enabled" {
			return copilotRequestError(http.StatusBadRequest, "copilot: selected model supports adaptive thinking only")
		}
		if !countOnly && !stream && route.NonStreamingLimit > 0 && gjson.GetBytes(
			body, "max_tokens",
		).Int() > int64(route.NonStreamingLimit) {
			return copilotRequestError(
				http.StatusBadRequest, fmt.Sprintf(
					"copilot: max_tokens exceeds the non-streaming limit of %d; use streaming or a smaller limit",
					route.NonStreamingLimit,
				),
			)
		}
	}
	if info.ExplicitInputModalities && !slices.Contains(
		info.SupportedInputModalities, "IMAGE",
	) && copilotHasImages(body, route.Endpoint) {
		return copilotRequestError(http.StatusBadRequest, "copilot: selected model does not support image input")
	}
	return nil
}

func copilotHasImages(body []byte, endpoint string) bool {
	field := "messages"
	if endpoint == copilot.ResponsesEndpoint {
		field = "input"
	}
	for _, item := range gjson.GetBytes(body, field).Array() {
		for _, part := range item.Get("content").Array() {
			kind := part.Get("type").String()
			if kind == "image" || kind == "image_url" || kind == "input_image" {
				return true
			}
			if kind == "tool_result" {
				for _, nested := range part.Get("content").Array() {
					if nested.Get("type").String() == "image" {
						return true
					}
				}
			}
		}
	}
	return false
}

func copilotRewriteArray(body []byte, path string, keep func(gjson.Result) bool) ([]byte, error) {
	array := gjson.GetBytes(body, path)
	if !array.IsArray() {
		return body, nil
	}
	items := array.Array()
	filtered := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		if keep(item) {
			filtered = append(filtered, json.RawMessage(item.Raw))
		}
	}
	if len(filtered) == len(items) {
		return body, nil
	}
	return sjson.SetBytes(body, path, filtered)
}
