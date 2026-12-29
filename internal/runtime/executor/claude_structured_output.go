package executor

import (
	"context"
	"strconv"
	"strings"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (e *ClaudeExecutor) claudeOutputFormatContext(
	ctx context.Context, from sdktranslator.Format, model, apiKey, baseURL string, auth *cliproxyauth.Auth, compat bool,
) (context.Context, *translatorcommon.ClaudeStructuredOutput) {
	if (from != sdktranslator.FormatOpenAI && from != sdktranslator.FormatOpenAIResponse) ||
		compat || auth == nil || strings.TrimSpace(apiKey) == "" || !isAnthropicUpstreamBase(baseURL) ||
		e.upstreamRequestLogProvider() != "claude" {
		return ctx, nil
	}
	if provider := strings.TrimSpace(auth.Provider); provider != "" && !strings.EqualFold(provider, "claude") {
		return ctx, nil
	}
	output := &translatorcommon.ClaudeStructuredOutput{Native: claudeSupportsNativeOutputFormat(model)}
	return translatorcommon.WithClaudeStructuredOutput(ctx, output), output
}

func claudeSupportsNativeOutputFormat(model string) bool {
	// Require a known Anthropic model ID; a new model or a gateway alias is not a capability declaration.
	switch model {
	case "claude-haiku-4-5", "claude-haiku-4-5-20251001", "claude-haiku-5-5",
		"claude-sonnet-4-5", "claude-sonnet-4-5-20250929", "claude-sonnet-4-6",
		"claude-sonnet-5", "claude-sonnet-5-5", "claude-sonnet-5-6",
		"claude-opus-4-5", "claude-opus-4-5-20251101", "claude-opus-4-6", "claude-opus-4-7", "claude-opus-4-8",
		"claude-opus-5", "claude-opus-5-5", "claude-opus-5-6", "claude-fable-5", "claude-fable-5-1", "claude-fable-5-2":
		return true
	default:
		return false
	}
}

func (e *ClaudeExecutor) reconcileClaudeOutputFormat(
	body []byte, output *translatorcommon.ClaudeStructuredOutput, touched map[string]bool,
	auth *cliproxyauth.Auth, apiKey string, cloaked, confirmedClaudeCode bool,
) ([]byte, error) {
	const formatPath = translatorcommon.ClaudeOutputFormatPath
	if output == nil || output.NativeFormat == "" || touched[formatPath] {
		return body, nil
	}
	native := claudeSupportsNativeOutputFormat(gjson.GetBytes(body, "model").String())
	if native == output.Native {
		return body, nil
	}
	current := gjson.GetBytes(body, formatPath)
	if (output.Native && current.Raw != output.NativeFormat) || (!output.Native && current.Exists()) {
		return body, nil
	}

	var strictCloak bool
	var matcher *sensitiveWordMatcher
	if cloaked {
		_, settings := resolveClaudeWirePolicy(e.cfg, auth, apiKey, confirmedClaudeCode)
		strictCloak = settings.strictMode
		matcher = buildSensitiveWordMatcher(settings.sensitiveWords)
	}
	previous, next := output.SchemaPrompt(), output.NativePrompt
	if !native {
		var err error
		body, err = sjson.DeleteBytes(body, formatPath)
		if err != nil {
			return nil, err
		}
		if config := gjson.GetBytes(body, "output_config"); config.IsObject() && len(config.Map()) == 0 {
			body, err = sjson.DeleteBytes(body, "output_config")
			if err != nil {
				return nil, err
			}
		}
		previous, next = next, previous
	}
	if !strictCloak {
		path, reminder := claudeOutputPromptPath(body, previous, matcher, cloaked)
		switch {
		case path != "":
			if touched[strings.SplitN(path, ".", 2)[0]] {
				return body, nil
			}
			var err error
			if next == "" {
				body, err = sjson.DeleteBytes(body, path)
			} else {
				if reminder {
					next = claudeCallerSystemReminder(next)
				}
				body, err = sjson.SetBytes(body, path+claudeOutputPromptSuffix(path), matcher.obfuscateText(next))
			}
			if err != nil {
				return nil, err
			}
		case native:
			// A plugin or rule owns the prompt if the translated instruction cannot be located.
			return body, nil
		case previous == "" && !touched["system"]:
			prompt := buildClaudeTextBlock(matcher.obfuscateText(next), nil)
			system := gjson.GetBytes(body, "system")
			switch {
			case system.Type == gjson.String:
				return sjson.SetRawBytes(
					body, "system", rawJSONArray([]string{buildClaudeTextBlock(system.String(), nil), prompt}),
				)
			case !system.Exists() || system.IsArray():
				return sjson.SetRawBytes(body, "system.-1", []byte(prompt))
			}
		}
	}
	if !native {
		return body, nil
	}
	return sjson.SetRawBytes(body, formatPath, []byte(output.NativeFormat))
}

func claudeOutputPromptSuffix(path string) string {
	if strings.HasPrefix(path, "messages.") && !strings.Contains(path, ".content.") {
		return ".content.0.text"
	}
	return ".text"
}

func claudeOutputPromptPath(body []byte, prompt string, matcher *sensitiveWordMatcher, cloaked bool) (
	path string,
	reminder bool,
) {
	if prompt == "" {
		return "", false
	}
	text := matcher.obfuscateText(prompt)
	for index, block := range gjson.GetBytes(body, "system").Array() {
		if block.Get("type").String() == "text" && block.Get("text").String() == text {
			path = "system." + strconv.Itoa(index)
		}
	}
	if path != "" || !cloaked {
		return path, false
	}
	messages := gjson.GetBytes(body, "messages").Array()
	if firstUser := firstClaudeUserMessageIndex(body); firstUser >= 0 {
		wrapped := matcher.obfuscateText(claudeCallerSystemReminder(prompt))
		for index, block := range messages[firstUser].Get("content").Array() {
			if block.Get("type").String() == "text" && block.Get("text").String() == wrapped {
				return "messages." + strconv.Itoa(firstUser) + ".content." + strconv.Itoa(index), true
			}
			if block.Get("type").String() != "tool_result" && !strings.HasPrefix(
				block.Get("text").String(), "<system-reminder>\n",
			) {
				break
			}
		}
	}
	for index, message := range messages {
		if message.Get("role").String() == "system" && message.Get("content.#").Int() == 1 &&
			message.Get("content.0.type").String() == "text" && message.Get("content.0.text").String() == text {
			path = "messages." + strconv.Itoa(index)
		}
	}
	return path, false
}
