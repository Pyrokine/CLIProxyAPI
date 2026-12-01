package interactions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	sigcompat "github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type streamState struct {
	Started         bool
	Finished        bool
	Completed       bool
	Done            bool
	ActiveStepOpen  bool
	Usage           gjson.Result
	ID              string
	StepID          string
	ActiveStepType  string
	ActiveStepIndex int
	StepIndex       int
}

func convertInteractionsRequestToGemini(modelName string, inputRawJSON []byte, stream bool) []byte {
	out, err := convertInteractionsRequestToGeminiChecked(modelName, inputRawJSON, stream)
	if err != nil {
		log.WithError(err).Warn("Interactions to Gemini request translation rejected")
		return nil
	}
	return out
}

func convertInteractionsRequestToGeminiChecked(modelName string, inputRawJSON []byte, _ bool) ([]byte, error) {
	root := gjson.ParseBytes(inputRawJSON)
	convertPart := func(part gjson.Result, native bool) []byte {
		if native {
			return interactionsNativeGeminiPart(part)
		}
		return interactionsContentPartToGeminiPart(part, false)
	}
	input, err := groupBareInteractionsContent(root.Get("input"), convertPart)
	if err != nil {
		return nil, err
	}
	out := []byte(`{"model":"","contents":[]}`)
	if modelName != "" && root.Get("model").Exists() {
		out, _ = sjson.SetBytes(out, "model", modelName)
	}
	out = copyInteractionsSystemInstruction(out, root)
	out = copyInteractionsGenerationConfig(out, root)
	out = copyInteractionsResponseModalities(out, root)
	out, err = copyInteractionsTools(out, root)
	if err != nil {
		return nil, err
	}
	out = copyInteractionsToolChoice(out, root)
	out = copyInteractionsServiceTier(out, root)
	out = appendInteractionsInput(out, input)
	return out, nil
}

func convertGeminiRequestToInteractions(modelName string, inputRawJSON []byte, stream bool) []byte {
	body, err := convertGeminiRequestToInteractionsChecked(modelName, inputRawJSON, stream)
	if err != nil {
		log.WithError(err).Warn("Gemini to Interactions request translation rejected")
		return nil
	}
	return body
}

func convertGeminiRequestToInteractionsChecked(
	modelName string,
	inputRawJSON []byte,
	stream bool,
) ([]byte, error) {
	var drops translatorcommon.UserTurnDrops
	root := gjson.ParseBytes(inputRawJSON)
	out := []byte(`{"model":"","input":[]}`)
	out, _ = sjson.SetBytes(out, "model", modelName)
	out = copyGeminiSystemInstructionToInteractions(out, root)
	if generation := firstExistingPath(root, []string{"generationConfig", "generation_config"}); generation.Exists() {
		converted := convertCamelCaseKeysToSnakeCase([]byte(generation.Raw))
		out, _ = sjson.SetRawBytes(out, "generation_config", converted)
		out = normalizeGeminiThinkingConfigForInteractions(out)
	}
	var err error
	out, err = copyGeminiToolsToInteractions(out, root)
	if err != nil {
		return nil, err
	}
	root.Get("contents").ForEach(
		func(_, content gjson.Result) bool {
			role := content.Get("role").String()
			stepType := "user_input"
			if role == "model" {
				stepType = "model_output"
			}
			sendable := 0
			content.Get("parts").ForEach(
				func(_, part gjson.Result) bool {
					if role == "model" || part.Get("functionCall").Exists() ||
						part.Get("functionResponse").Exists() {
						step := geminiPartToInteractionsStep(part)
						if len(step) > 0 {
							out, _ = sjson.SetRawBytes(out, "input.-1", step)
							sendable++
						}
						return true
					}
					item := geminiPartToInteractionsContent(part)
					if len(item) == 0 {
						if role != "model" &&
							(part.Get("fileData").Exists() || part.Get("file_data").Exists()) {
							drops.Drop("fileData")
						}
						return true
					}
					currentStepType := stepType
					if part.Get("thought").Bool() && role == "model" {
						currentStepType = "thought"
					}
					step := []byte(`{"type":"","content":[]}`)
					step, _ = sjson.SetBytes(step, "type", currentStepType)
					step, _ = sjson.SetRawBytes(step, "content.-1", item)
					out, _ = sjson.SetRawBytes(out, "input.-1", step)
					if text := part.Get("text"); !text.Exists() || strings.TrimSpace(text.String()) != "" {
						sendable++
					}
					return true
				},
			)
			if role != "model" {
				drops.EndTurn(sendable)
			}
			return true
		},
	)
	out, _ = sjson.SetBytes(out, "stream", stream)
	return out, drops.Err()
}

func copyGeminiSystemInstructionToInteractions(out []byte, root gjson.Result) []byte {
	sys := root.Get("systemInstruction")
	if !sys.Exists() {
		sys = root.Get("system_instruction")
	}
	text := geminiSystemInstructionText(sys)
	if text == "" {
		return out
	}
	out, _ = sjson.SetBytes(out, "system_instruction", text)
	return out
}

func geminiSystemInstructionText(sys gjson.Result) string {
	if !sys.Exists() {
		return ""
	}
	if sys.Type == gjson.String {
		return sys.String()
	}
	if text := sys.Get("text"); text.Exists() && text.Type == gjson.String {
		return text.String()
	}
	parts := sys.Get("parts")
	if !parts.Exists() || !parts.IsArray() {
		return ""
	}
	var builder strings.Builder
	parts.ForEach(
		func(_, part gjson.Result) bool {
			text := part.Get("text").String()
			if text == "" {
				return true
			}
			if builder.Len() > 0 {
				builder.WriteByte('\n')
			}
			builder.WriteString(text)
			return true
		},
	)
	return builder.String()
}

func normalizeGeminiThinkingConfigForInteractions(out []byte) []byte {
	if level := firstExistingPath(
		gjson.ParseBytes(out), []string{
			"generation_config.thinking_config.thinking_level",
			"generation_config.thinkingConfig.thinkingLevel",
			"generation_config.thinkingConfig.thinking_level",
		},
	); level.Exists() {
		out, _ = sjson.SetBytes(
			out, "generation_config.thinking_level", strings.ToLower(strings.TrimSpace(level.String())),
		)
	}
	if budget := firstExistingPath(
		gjson.ParseBytes(out), []string{
			"generation_config.thinking_config.thinking_budget",
			"generation_config.thinkingConfig.thinkingBudget",
			"generation_config.thinkingConfig.thinking_budget",
		},
	); budget.Exists() {
		out, _ = sjson.SetRawBytes(out, "generation_config.thinking_budget", []byte(budget.Raw))
	}
	summary := gjson.GetBytes(out, "generation_config.thinking_summaries")
	hasValidSummary := false
	if summary.Type == gjson.String {
		switch strings.ToLower(strings.TrimSpace(summary.String())) {
		case "auto", "none":
			hasValidSummary = true
		}
	}
	if !hasValidSummary {
		out, _ = sjson.DeleteBytes(out, "generation_config.thinking_summaries")
		if include := firstExistingPath(
			gjson.ParseBytes(out), []string{
				"generation_config.thinking_config.include_thoughts",
				"generation_config.thinking_config.includeThoughts",
				"generation_config.thinkingConfig.include_thoughts",
				"generation_config.thinkingConfig.includeThoughts",
			},
		); include.Exists() {
			// Only JSON booleans have meaning for includeThoughts.
			// noinspection GoSwitchMissingCasesForIotaConsts
			switch include.Type {
			case gjson.True:
				out, _ = sjson.SetBytes(out, "generation_config.thinking_summaries", "auto")
			case gjson.False:
				out, _ = sjson.SetBytes(out, "generation_config.thinking_summaries", "none")
			}
		}
	}
	for _, path := range []string{
		"generation_config.thinking_config.include_thoughts",
		"generation_config.thinking_config.includeThoughts",
		"generation_config.thinkingConfig.include_thoughts",
		"generation_config.thinkingConfig.includeThoughts",
	} {
		out, _ = sjson.DeleteBytes(out, path)
	}
	return out
}

func firstExistingPath(root gjson.Result, paths []string) gjson.Result {
	for _, path := range paths {
		if value := root.Get(path); value.Exists() {
			return value
		}
	}
	return gjson.Result{}
}

func copyGeminiToolsToInteractions(out []byte, root gjson.Result) ([]byte, error) {
	tools := root.Get("tools")
	if !tools.Exists() {
		return out, nil
	}
	if !tools.IsArray() {
		return sjson.SetRawBytes(out, "tools", []byte(tools.Raw))
	}
	normalized := make([]any, 0, len(tools.Array()))
	tools.ForEach(
		func(_, tool gjson.Result) bool {
			start := len(normalized)
			for _, mapping := range []struct{ typ, native string }{
				{"url_context", "urlContext"},
				{"code_execution", "codeExecution"},
				{"google_search", "googleSearch"},
			} {
				value := firstExistingPath(tool, []string{mapping.native, mapping.typ})
				if mapping.typ == "google_search" && !value.Exists() {
					value = tool.Get("web_search")
				}
				if value.Exists() {
					entry := map[string]any{"type": mapping.typ}
					if value.IsObject() && len(value.Map()) > 0 {
						entry[mapping.typ] = json.RawMessage(value.Raw)
					}
					normalized = append(normalized, entry)
				}
			}
			if name := tool.Get("name"); name.Exists() {
				entry := map[string]any{
					"type": "function",
					"name": name.String(),
				}
				if desc := tool.Get("description"); desc.Exists() {
					entry["description"] = desc.String()
				}
				if params := tool.Get("parameters"); params.Exists() {
					entry["parameters"] = json.RawMessage(translatorcommon.NormalizeGeminiSchema(params, false))
				} else if params := tool.Get("parametersJsonSchema"); params.Exists() {
					entry["parameters"] = json.RawMessage(translatorcommon.NormalizeGeminiSchema(params, false))
				}
				normalized = append(normalized, entry)
				return true
			}
			decls := tool.Get("functionDeclarations")
			if !decls.Exists() {
				decls = tool.Get("function_declarations")
			}
			decls.ForEach(
				func(_, decl gjson.Result) bool {
					if name := decl.Get("name"); name.Exists() {
						entry := map[string]any{
							"type": "function",
							"name": name.String(),
						}
						if desc := decl.Get("description"); desc.Exists() {
							entry["description"] = desc.String()
						}
						if params := decl.Get("parameters"); params.Exists() {
							entry["parameters"] = json.RawMessage(translatorcommon.NormalizeGeminiSchema(params, true))
						} else if params := decl.Get("parametersJsonSchema"); params.Exists() {
							entry["parameters"] = json.RawMessage(translatorcommon.NormalizeGeminiSchema(params, false))
						}
						normalized = append(normalized, entry)
					}
					return true
				},
			)
			if len(normalized) == start {
				normalized = append(normalized, json.RawMessage(tool.Raw))
			}
			return true
		},
	)
	raw, errMarshal := json.Marshal(normalized)
	if errMarshal != nil {
		return nil, fmt.Errorf("gemini: encode Interactions tools: %w", errMarshal)
	}
	return sjson.SetRawBytes(out, "tools", raw)
}

func geminiPartToInteractionsContent(part gjson.Result) []byte {
	if text := part.Get("text"); text.Exists() {
		item := []byte(`{"type":"text","text":""}`)
		item, _ = sjson.SetBytes(item, "text", text.String())
		return item
	}
	if inline := part.Get("inlineData"); inline.Exists() {
		mimeType := inline.Get("mimeType").String()
		if mimeType == "" {
			mimeType = inline.Get("mime_type").String()
		}
		return geminiInlineDataToInteractionsContent(mimeType, inline.Get("data").String())
	}
	if inline := part.Get("inline_data"); inline.Exists() {
		return geminiInlineDataToInteractionsContent(
			inline.Get("mime_type").String(),
			inline.Get("data").String(),
		)
	}
	if fileData := part.Get("fileData"); fileData.Exists() {
		return geminiFileDataToInteractionsContent(fileData)
	}
	if fileData := part.Get("file_data"); fileData.Exists() {
		return geminiFileDataToInteractionsContent(fileData)
	}
	return nil
}

func convertGeminiResponseToInteractionsStream(
	_ context.Context,
	modelName string,
	_, _, rawJSON []byte,
	param *any,
) [][]byte {
	if *param == nil {
		*param = &streamState{ID: fmt.Sprintf("interaction_%d", time.Now().UnixNano())}
	}
	st := (*param).(*streamState)
	if st.Done {
		return nil
	}
	rawJSON = bytes.TrimSpace(rawJSON)
	rawJSON = bytes.TrimSpace(bytes.TrimPrefix(rawJSON, []byte("data:")))
	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		var out [][]byte
		if !st.Completed {
			out = appendInteractionsStepStop(out, st)
			if st.Finished {
				out = appendInteractionsCompleted(out, st, modelName, st.Usage)
			}
		}
		return appendInteractionsDone(out, st)
	}
	if st.Completed {
		return nil
	}
	root := gjson.ParseBytes(rawJSON)
	if !root.IsObject() {
		return nil
	}
	var out [][]byte
	if !st.Started {
		out = appendInteractionsCreated(out, st, modelName)
		out = appendInteractionsStatusUpdate(out, st)
		st.Started = true
	}
	if errNode := root.Get("error"); errNode.IsObject() {
		out = appendInteractionsStepStop(out, st)
		st.Completed = true
		return append(out, translatorcommon.GeminiInteractionsError(errNode, st.ID))
	}
	root.Get("candidates.0.content.parts").ForEach(
		func(_, part gjson.Result) bool {
			out = appendGeminiPartToInteractionsStream(out, st, part)
			return true
		},
	)
	finish := root.Get("candidates.0.finishReason")
	hasFinish := finish.Type == gjson.String && strings.TrimSpace(finish.String()) != ""
	hasUsage := hasInteractionsGeminiStreamUsage(root)
	if hasUsage {
		usage := root.Get("usageMetadata")
		if !usage.Exists() {
			usage = root.Get("usage_metadata")
		}
		wire, _ := sjson.SetRawBytes([]byte(`{}`), "usageMetadata", []byte(usage.Raw))
		st.Usage = gjson.ParseBytes(wire)
	}
	if hasFinish && !st.Finished {
		out = appendInteractionsStepStop(out, st)
		st.Finished = true
	}
	if hasUsage && st.Finished && !st.Completed {
		out = appendInteractionsCompleted(out, st, modelName, st.Usage)
	}
	return out
}

func hasInteractionsGeminiStreamUsage(root gjson.Result) bool {
	usage := root.Get("usageMetadata")
	if !usage.Exists() {
		usage = root.Get("usage_metadata")
	}
	if !usage.Exists() {
		return false
	}
	for _, path := range []string{
		"promptTokenCount",
		"candidatesTokenCount",
		"totalTokenCount",
		"thoughtsTokenCount",
		"cachedContentTokenCount",
		"prompt_token_count",
		"candidates_token_count",
		"total_token_count",
		"thoughts_token_count",
		"cached_content_token_count",
	} {
		if usage.Get(path).Exists() {
			return true
		}
	}
	return false
}

func appendInteractionsCreated(out [][]byte, st *streamState, modelName string) [][]byte {
	created := []byte(
		(`{"interaction":{"id":"","status":"in_progress","object":"interaction",` +
			`"model":""},"event_type":` +
			`"interaction.created"}`),
	)
	created, _ = sjson.SetBytes(created, "interaction.id", st.ID)
	created, _ = sjson.SetBytes(created, "interaction.model", modelName)
	return append(out, translatorcommon.SSEEventData("interaction.created", created))
}

func appendInteractionsStatusUpdate(out [][]byte, st *streamState) [][]byte {
	statusUpdate := []byte(
		`{"interaction_id":"","status":"in_progress","event_type":"interaction.status_update"}`,
	)
	statusUpdate, _ = sjson.SetBytes(statusUpdate, "interaction_id", st.ID)
	return append(out, translatorcommon.SSEEventData("interaction.status_update", statusUpdate))
}

func appendInteractionsCompleted(out [][]byte, st *streamState, modelName string, root gjson.Result) [][]byte {
	now := time.Now().UTC().Format(time.RFC3339)
	completed := []byte((`{"interaction":{"id":"","status":"completed","usage":{},"created":"","` +
		`updated":"","service_tier":"standard","object":"interaction","model":"` +
		`"},"event_type":"interaction.completed"}`))
	completed, _ = sjson.SetBytes(completed, "interaction.id", st.ID)
	completed, _ = sjson.SetBytes(completed, "interaction.created", now)
	completed, _ = sjson.SetBytes(completed, "interaction.updated", now)
	completed, _ = sjson.SetBytes(completed, "interaction.model", modelName)
	if root.Exists() {
		completed = setInteractionsStreamUsageFromGemini(completed, "interaction.usage", root)
	}
	out = append(out, translatorcommon.SSEEventData("interaction.completed", completed))
	st.Completed = true
	return out
}

func appendInteractionsDone(out [][]byte, st *streamState) [][]byte {
	if st.Done {
		return out
	}
	out = append(out, translatorcommon.SSEEventData("done", []byte("[DONE]")))
	st.Done = true
	return out
}

func convertGeminiResponseToInteractionsNonStreamDirect(
	modelName string,
	_, _, rawJSON []byte,
) []byte {
	root := gjson.ParseBytes(rawJSON)
	out := []byte(`{"id":"","object":"interaction","status":"completed","model":"","steps":[]}`)
	id := root.Get("responseId").String()
	if id == "" {
		id = fmt.Sprintf("interaction_%d", time.Now().UnixNano())
	}
	out, _ = sjson.SetBytes(out, "id", id)
	out, _ = sjson.SetBytes(out, "model", modelName)
	root.Get("candidates.0.content.parts").ForEach(
		func(_, part gjson.Result) bool {
			if step := geminiPartToInteractionsStep(part); len(step) > 0 {
				out, _ = sjson.SetRawBytes(out, "steps.-1", step)
			}
			return true
		},
	)
	out = setInteractionsUsageFromGemini(out, "usage", root)
	return out
}

func copyInteractionsSystemInstruction(out []byte, root gjson.Result) []byte {
	sys := root.Get("system_instruction")
	if !sys.Exists() {
		return out
	}
	if sys.Type == gjson.String {
		instr := []byte(`{"parts":[{"text":""}]}`)
		instr, _ = sjson.SetBytes(instr, "parts.0.text", sys.String())
		out, _ = sjson.SetRawBytes(out, "systemInstruction", instr)
		return out
	}
	if text := sys.Get("text"); text.Exists() && !sys.Get("parts").Exists() {
		instr := []byte(`{"parts":[{"text":""}]}`)
		instr, _ = sjson.SetBytes(instr, "parts.0.text", text.String())
		out, _ = sjson.SetRawBytes(out, "systemInstruction", instr)
		return out
	}
	out, _ = sjson.SetRawBytes(out, "systemInstruction", []byte(sys.Raw))
	return out
}

func copyInteractionsGenerationConfig(out []byte, root gjson.Result) []byte {
	cfg := root.Get("generation_config")
	if !cfg.Exists() {
		cfg = root.Get("generationConfig")
		if !cfg.Exists() {
			return out
		}
		out, _ = sjson.SetRawBytes(out, "generationConfig", []byte(cfg.Raw))
		return normalizeInteractionsGenerationConfig(out)
	}
	converted := convertSnakeCaseKeysToCamelCase([]byte(cfg.Raw))
	out, _ = sjson.SetRawBytes(out, "generationConfig", converted)
	out = normalizeInteractionsGenerationConfig(out)
	return out
}

func normalizeInteractionsGenerationConfig(out []byte) []byte {
	if toolChoice := gjson.GetBytes(out, "generationConfig.toolChoice"); toolChoice.Exists() {
		out, _ = sjson.DeleteBytes(out, "generationConfig.toolChoice")
	}
	if thinkingLevel := gjson.GetBytes(out, "generationConfig.thinkingLevel"); thinkingLevel.Exists() {
		out, _ = sjson.SetRawBytes(
			out,
			"generationConfig.thinkingConfig.thinkingLevel",
			[]byte(thinkingLevel.Raw),
		)
		out, _ = sjson.DeleteBytes(out, "generationConfig.thinkingLevel")
	}
	if thinkingBudget := gjson.GetBytes(out, "generationConfig.thinkingBudget"); thinkingBudget.Exists() {
		out, _ = sjson.SetRawBytes(
			out,
			"generationConfig.thinkingConfig.thinkingBudget",
			[]byte(thinkingBudget.Raw),
		)
		out, _ = sjson.DeleteBytes(out, "generationConfig.thinkingBudget")
	}
	canonicalPath := "generationConfig.thinkingConfig.includeThoughts"
	nestedInclude := false
	hasNestedInclude := false
	for _, path := range []string{canonicalPath, "generationConfig.thinkingConfig.include_thoughts"} {
		// Only JSON booleans have meaning for includeThoughts.
		// noinspection GoSwitchMissingCasesForIotaConsts
		switch includeThoughts := gjson.GetBytes(out, path); includeThoughts.Type {
		case gjson.True:
			if !hasNestedInclude {
				nestedInclude = true
				hasNestedInclude = true
			}
		case gjson.False:
			if !hasNestedInclude {
				hasNestedInclude = true
			}
		}
		out, _ = sjson.DeleteBytes(out, path)
	}
	if hasNestedInclude {
		out, _ = sjson.SetBytes(out, canonicalPath, nestedInclude)
	}
	if includeThoughts := gjson.GetBytes(out, "generationConfig.includeThoughts"); includeThoughts.Exists() {
		// Only JSON booleans have meaning for includeThoughts.
		// noinspection GoSwitchMissingCasesForIotaConsts
		switch includeThoughts.Type {
		case gjson.True:
			out, _ = sjson.SetBytes(out, canonicalPath, true)
		case gjson.False:
			out, _ = sjson.SetBytes(out, canonicalPath, false)
		}
		out, _ = sjson.DeleteBytes(out, "generationConfig.includeThoughts")
	}
	if summaries := gjson.GetBytes(out, "generationConfig.thinkingSummaries"); summaries.Exists() {
		if includeThoughts, ok := interactionsThinkingSummariesIncludeThoughts(summaries); ok {
			out, _ = sjson.SetBytes(out, "generationConfig.thinkingConfig.includeThoughts", includeThoughts)
		}
		out, _ = sjson.DeleteBytes(out, "generationConfig.thinkingSummaries")
	}
	return out
}

func interactionsThinkingSummariesIncludeThoughts(summary gjson.Result) (bool, bool) {
	if summary.Type != gjson.String {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(summary.String())) {
	case "auto":
		return true, true
	case "none":
		return false, true
	default:
		return false, false
	}
}

func copyInteractionsResponseModalities(out []byte, root gjson.Result) []byte {
	mods := root.Get("response_modalities")
	if !mods.Exists() {
		mods = root.Get("responseModalities")
	}
	if !mods.Exists() || !mods.IsArray() {
		return out
	}
	var responseMods []string
	mods.ForEach(
		func(_, mod gjson.Result) bool {
			switch strings.ToLower(strings.TrimSpace(mod.String())) {
			case "text":
				responseMods = append(responseMods, "TEXT")
			case "image":
				responseMods = append(responseMods, "IMAGE")
			case "audio":
				responseMods = append(responseMods, "AUDIO")
			}
			return true
		},
	)
	if len(responseMods) > 0 {
		out, _ = sjson.SetBytes(out, "generationConfig.responseModalities", responseMods)
	}
	return out
}

func copyInteractionsToolChoice(out []byte, root gjson.Result) []byte {
	toolChoice := root.Get("tool_choice")
	if !toolChoice.Exists() {
		toolChoice = root.Get("generation_config.tool_choice")
	}
	if !toolChoice.Exists() {
		toolChoice = root.Get("generationConfig.toolChoice")
	}
	if !toolChoice.Exists() {
		return out
	}
	mode := ""
	var allowedNames []string
	if toolChoice.Type == gjson.String {
		switch strings.ToLower(strings.TrimSpace(toolChoice.String())) {
		case "none":
			mode = "NONE"
		case "auto":
			mode = "AUTO"
		case "required", "any":
			mode = "ANY"
		}
	} else if toolChoice.IsObject() {
		toolType := strings.ToLower(strings.TrimSpace(toolChoice.Get("type").String()))
		switch toolType {
		case "none":
			mode = "NONE"
		case "auto":
			mode = "AUTO"
		case "required", "any":
			mode = "ANY"
		case "function":
			mode = "ANY"
			if name := strings.TrimSpace(toolChoice.Get("function.name").String()); name != "" {
				allowedNames = append(allowedNames, name)
			}
		case "tool":
			mode = "ANY"
			if name := strings.TrimSpace(toolChoice.Get("name").String()); name != "" {
				allowedNames = append(allowedNames, name)
			}
		}
	}
	if mode == "" {
		return out
	}
	out, _ = sjson.SetBytes(out, "toolConfig.functionCallingConfig.mode", mode)
	if len(allowedNames) > 0 {
		out, _ = sjson.SetBytes(out, "toolConfig.functionCallingConfig.allowedFunctionNames", allowedNames)
	}
	return out
}

func copyInteractionsServiceTier(out []byte, root gjson.Result) []byte {
	serviceTier := root.Get("service_tier")
	if !serviceTier.Exists() || serviceTier.Type != gjson.String {
		return out
	}
	out, _ = sjson.SetBytes(out, "service_tier", serviceTier.String())
	return out
}

func convertSnakeCaseKeysToCamelCase(raw []byte) []byte {
	root := gjson.ParseBytes(raw)
	if !root.Exists() {
		return raw
	}
	out := []byte(`{}`)
	out = copySnakeCaseValueToCamelCase(out, "", root)
	return out
}

func copySnakeCaseValueToCamelCase(out []byte, path string, node gjson.Result) []byte {
	if node.IsObject() {
		node.ForEach(
			func(key, value gjson.Result) bool {
				childPath := joinJSONPath(path, toCamelCase(key.String()))
				switch key.String() {
				case "response_schema", "response_json_schema", "responseSchema", "responseJsonSchema":
					out, _ = sjson.SetRawBytes(out, childPath, []byte(value.Raw))
				default:
					out = copySnakeCaseValueToCamelCase(out, childPath, value)
				}
				return true
			},
		)
		return out
	}
	if node.IsArray() {
		node.ForEach(
			func(_, value gjson.Result) bool {
				childPath := path + ".-1"
				out = copySnakeCaseValueToCamelCase(out, childPath, value)
				return true
			},
		)
		return out
	}
	out, _ = sjson.SetRawBytes(out, path, []byte(node.Raw))
	return out
}

func joinJSONPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func toCamelCase(s string) string {
	parts := strings.Split(s, "_")
	if len(parts) == 0 {
		return s
	}
	var out strings.Builder
	out.WriteString(parts[0])
	for _, p := range parts[1:] {
		if p == "" {
			continue
		}
		out.WriteString(strings.ToUpper(p[:1]) + p[1:])
	}
	return out.String()
}

func convertCamelCaseKeysToSnakeCase(raw []byte) []byte {
	root := gjson.ParseBytes(raw)
	if !root.Exists() {
		return raw
	}
	out := []byte(`{}`)
	out = copyCamelCaseValueToSnakeCase(out, "", root)
	return out
}

func copyCamelCaseValueToSnakeCase(out []byte, path string, node gjson.Result) []byte {
	if node.IsObject() {
		node.ForEach(
			func(key, value gjson.Result) bool {
				childPath := joinJSONPath(path, toSnakeCase(key.String()))
				switch key.String() {
				case "response_schema", "response_json_schema", "responseSchema", "responseJsonSchema":
					out, _ = sjson.SetRawBytes(out, childPath, []byte(value.Raw))
				default:
					out = copyCamelCaseValueToSnakeCase(out, childPath, value)
				}
				return true
			},
		)
		return out
	}
	if node.IsArray() {
		node.ForEach(
			func(_, value gjson.Result) bool {
				childPath := path + ".-1"
				out = copyCamelCaseValueToSnakeCase(out, childPath, value)
				return true
			},
		)
		return out
	}
	out, _ = sjson.SetRawBytes(out, path, []byte(node.Raw))
	return out
}

func toSnakeCase(s string) string {
	var out strings.Builder
	for i, r := range s {
		if i > 0 && r >= 'A' && r <= 'Z' {
			out.WriteByte('_')
		}
		out.WriteRune(r)
	}
	return strings.ToLower(out.String())
}

func copyInteractionsTools(out []byte, root gjson.Result) ([]byte, error) {
	tools := root.Get("tools")
	if !tools.Exists() {
		return out, nil
	}
	if !tools.IsArray() {
		return sjson.SetRawBytes(out, "tools", []byte(tools.Raw))
	}
	normalized := make([]any, 0, len(tools.Array()))
	tools.ForEach(
		func(_, tool gjson.Result) bool {
			entry := translatorcommon.GeminiToolFromInteractions(tool)
			if entry == nil {
				normalized = append(normalized, json.RawMessage(tool.Raw))
				return true
			}
			if tool.Get("functionDeclarations").Exists() {
				delete(entry, "function_declarations")
			} else if decls := tool.Get("function_declarations"); decls.IsArray() {
				entry["functionDeclarations"] = json.RawMessage(decls.Raw)
				delete(entry, "function_declarations")
			} else if name := tool.Get("name"); name.Exists() &&
				(tool.Get("type").String() ==
					"function" ||
					tool.Get("type").String() ==
						"") {
				decl := map[string]any{"name": name.String()}
				if desc := tool.Get("description"); desc.Exists() {
					decl["description"] = desc.String()
				}
				if params := tool.Get("parameters"); params.Exists() {
					decl["parameters"] = json.RawMessage(params.Raw)
				}
				entry["functionDeclarations"] = []map[string]any{decl}
				for _, key := range []string{"type", "name", "description", "parameters"} {
					delete(entry, key)
				}
			}
			normalized = append(normalized, entry)
			return true
		},
	)
	raw, errMarshal := json.Marshal(normalized)
	if errMarshal != nil {
		return nil, fmt.Errorf("interactions: encode Gemini tools: %w", errMarshal)
	}
	return sjson.SetRawBytes(out, "tools", raw)
}

func groupBareInteractionsContent(input gjson.Result, convertPart func(gjson.Result, bool) []byte) (
	gjson.Result,
	error,
) {
	validate := func(input gjson.Result) error {
		return translatorcommon.RejectDroppedInteractionsUserAttachments(input, true, convertPart)
	}
	isBare := func(item gjson.Result) bool {
		switch strings.ToLower(strings.TrimSpace(item.Get("type").String())) {
		case "text", "image", "audio", "video", "document", "image_url", "input_audio", "file":
			return !item.Get("role").Exists() && !item.Get("content").Exists() && !item.Get("steps").Exists() &&
				!item.Get("parts").Exists()
		}
		return false
	}
	if !input.IsArray() {
		return input, validate(input)
	}
	items := input.Array()
	if !slices.ContainsFunc(items, isBare) {
		return input, validate(input)
	}
	steps := make([][]byte, 0, len(items))
	for i := 0; i < len(items); {
		bare := isBare(items[i])
		parts := [][]byte{[]byte(items[i].Raw)}
		for i++; i < len(items) && isBare(items[i]) == bare; i++ {
			parts = append(parts, []byte(items[i].Raw))
		}
		segment := translatorcommon.JoinRawArray(parts)
		if bare {
			segment, _ = sjson.SetRawBytes([]byte(`{"type":"user_input"}`), "content", segment)
			parts = [][]byte{segment}
		}
		// Validate bare turns apart from surrounding history so attachments cannot be silently dropped.
		if err := validate(gjson.ParseBytes(segment)); err != nil {
			return gjson.Result{}, err
		}
		steps = append(steps, parts...)
	}
	return gjson.ParseBytes(translatorcommon.JoinRawArray(steps)), nil
}

func appendInteractionsInput(out []byte, input gjson.Result) []byte {
	if !input.Exists() {
		return out
	}
	if input.Type == gjson.String {
		return appendGeminiTextContent(out, "user", input.String())
	}
	if input.IsArray() {
		steps, _ := sjson.SetRawBytes([]byte(`{"steps":[]}`), "steps", []byte(input.Raw))
		return appendInteractionsInputItem(out, gjson.ParseBytes(steps), "user")
	}
	if steps := input.Get("steps"); steps.Exists() && steps.IsArray() {
		return appendInteractionsInputItem(out, input, "user")
	}
	return appendInteractionsInputItem(out, input, "user")
}

func appendInteractionsInputItem(out []byte, item gjson.Result, defaultRole string) []byte {
	if item.Type == gjson.String {
		return appendGeminiTextContent(out, defaultRole, item.String())
	}
	defaultRole = interactionsGeminiContentRole(item.Get("role").String(), defaultRole)
	if steps := item.Get("steps"); steps.Exists() && steps.IsArray() {
		var contentItems [][]byte
		mergePrevious, previousToolResult := false, false
		children := steps.Array()
		for index, child := range children {
			if child.Get("type").String() == "thought" {
				if signature := interactionsThoughtSignature(child); signature != "" {
					next := index + 1
					for next <
						len(children) &&
						children[next].Get("type").String() ==
							"thought" &&
						interactionsThoughtSignature(children[next]) ==
							"" {
						next++
					}
					if next < len(children) && children[next].Get("type").String() == "function_call" {
						ownSignature := interactionsThoughtSignature(children[next])
						if ownSignature == "" || ownSignature == signature {
							call, _ := sjson.SetBytes([]byte(children[next].Raw), "signature", signature)
							children[next] = gjson.ParseBytes(call)
							if !child.Get("content").Exists() && !child.Get("summary").Exists() &&
								!child.Get("text").Exists() {
								continue
							}
						}
					}
				}
			}
			stepType := child.Get("type").String()
			toolResult := stepType == "function_result"
			standaloneTurn := child.Get("steps").IsArray() || child.Get("parts").Exists() ||
				stepType == "user_input" || stepType == "" || child.Type == gjson.String
			if standaloneTurn {
				mergePrevious = false
			}
			converted := appendInteractionsInputItem([]byte(`{"contents":[]}`), child, defaultRole)
			for _, content := range gjson.GetBytes(converted, "contents").Array() {
				last := len(contentItems) - 1
				if mergePrevious && !standaloneTurn && last >= 0 && previousToolResult == toolResult &&
					gjson.GetBytes(contentItems[last], "role").String() == content.Get("role").String() {
					var parts [][]byte
					for _, part := range gjson.GetBytes(contentItems[last], "parts").Array() {
						parts = append(parts, []byte(part.Raw))
					}
					for _, part := range content.Get("parts").Array() {
						parts = append(parts, []byte(part.Raw))
					}
					contentItems[last], _ = sjson.SetRawBytes(
						contentItems[last], "parts", translatorcommon.JoinRawArray(parts),
					)
				} else {
					contentItems = append(contentItems, []byte(content.Raw))
				}
				mergePrevious = !standaloneTurn
				previousToolResult = toolResult
			}
		}
		for _, content := range contentItems {
			out, _ = sjson.SetRawBytes(out, "contents.-1", content)
		}
		return out
	}
	stepType := item.Get("type").String()
	switch stepType {
	case "model_output", "thought":
		return appendInteractionsStepContent(out, "model", item, stepType == "thought")
	case "function_call":
		return appendInteractionsFunctionCall(out, item)
	case "function_result":
		return appendInteractionsFunctionResult(out, item)
	case "user_input", "":
		if item.Get("parts").Exists() {
			return appendInteractionsNativeContent(out, item, defaultRole)
		}
		return appendInteractionsContentList(out, defaultRole, item.Get("content"))
	default:
		if item.Get("parts").Exists() {
			return appendInteractionsNativeContent(out, item, defaultRole)
		}
		if item.Get("content").Exists() {
			return appendInteractionsContentList(out, defaultRole, item.Get("content"))
		}
		if text := item.Get("text"); text.Exists() {
			return appendGeminiTextContent(out, defaultRole, text.String())
		}
	}
	return out
}

func appendInteractionsNativeContent(out []byte, item gjson.Result, defaultRole string) []byte {
	parts := item.Get("parts")
	if !parts.Exists() || !parts.IsArray() {
		return out
	}
	role := interactionsGeminiContentRole(item.Get("role").String(), defaultRole)
	contentObj := []byte(`{"role":"","parts":[]}`)
	contentObj, _ = sjson.SetBytes(contentObj, "role", role)
	parts.ForEach(
		func(_, part gjson.Result) bool {
			partJSON := interactionsNativeGeminiPart(part)
			if len(partJSON) > 0 {
				contentObj, _ = sjson.SetRawBytes(contentObj, "parts.-1", partJSON)
			}
			return true
		},
	)
	if gjson.GetBytes(contentObj, "parts.#").Int() == 0 {
		return out
	}
	out, _ = sjson.SetRawBytes(out, "contents.-1", contentObj)
	return out
}

func interactionsGeminiContentRole(role, defaultRole string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "model", "assistant":
		return "model"
	case "user":
		return "user"
	}
	if defaultRole == "model" {
		return "model"
	}
	return "user"
}

func interactionsNativeGeminiPart(part gjson.Result) []byte {
	switch {
	case part.Get("text").Exists(), part.Get("functionCall").Exists(), part.Get("functionResponse").Exists():
		return []byte(part.Raw)
	case part.Get("inlineData").Exists():
		return geminiInlineDataPartJSON(part.Get("inlineData"))
	case part.Get("fileData").Exists():
		return geminiFileDataPartJSON(part.Get("fileData"))
	case part.Get("inline_data").Exists():
		return geminiInlineDataPartJSON(part.Get("inline_data"))
	case part.Get("file_data").Exists():
		return geminiFileDataPartJSON(part.Get("file_data"))
	}
	return nil
}

func interactionsContentPartToGeminiPart(part gjson.Result, thought bool) []byte {
	if text := part.Get("text"); text.Exists() {
		return geminiTextPartJSON(text.String(), thought)
	}
	if inline := part.Get("inline_data"); inline.Exists() {
		return geminiInlineDataPartJSON(inline)
	}
	if inline := part.Get("inlineData"); inline.Exists() {
		return geminiInlineDataPartJSON(inline)
	}
	partType := strings.ToLower(strings.TrimSpace(part.Get("type").String()))
	switch partType {
	case "text":
		if text := part.Get("text"); text.Exists() {
			return geminiTextPartJSON(text.String(), thought)
		}
	case "image", "audio", "video", "document":
		if mime := part.Get("mime_type"); mime.Exists() || part.Get("mimeType").Exists() {
			mimeType := mime.String()
			if mimeType == "" {
				mimeType = part.Get("mimeType").String()
			}
			data := part.Get("data").String()
			if data != "" {
				return geminiInlineDataPartJSON(
					gjson.Parse(fmt.Sprintf(`{"mime_type":%q,"data":%q}`, mimeType, data)),
				)
			}
		}
		for _, key := range []string{"file_uri", "fileUri", "uri"} {
			uri := part.Get(key)
			if uri.Type != gjson.String || strings.TrimSpace(uri.String()) == "" {
				continue
			}
			mimeType := part.Get("mime_type").String()
			if strings.TrimSpace(mimeType) == "" {
				mimeType = part.Get("mimeType").String()
			}
			return geminiFileDataPartJSON(
				gjson.Parse(
					fmt.Sprintf(
						`{"mimeType":%q,"fileUri":%q}`, mimeType, strings.TrimSpace(uri.String()),
					),
				),
			)
		}
		if url := part.Get("url"); url.Exists() {
			return geminiInlineDataPartFromDataURL(url.String())
		}
	case "image_url":
		return geminiInlineDataPartFromDataURL(part.Get("image_url.url").String())
	case "input_audio":
		mimeType := interactionsInputAudioMimeType(part.Get("input_audio.format").String())
		return geminiInlineDataPartJSON(
			gjson.Parse(
				fmt.Sprintf(
					`{"mime_type":%q,"data":%q}`, mimeType, part.Get("input_audio.data").String(),
				),
			),
		)
	case "file":
		filename := part.Get("file.filename").String()
		fileData := part.Get("file.file_data").String()
		if mimeType, data, ok := translatorcommon.NormalizeOpenAIFileData(filename, "", fileData); ok {
			return geminiInlineDataPartJSON(
				gjson.Parse(fmt.Sprintf(`{"mime_type":%q,"data":%q}`, mimeType, data)),
			)
		}
	}
	return nil
}

func geminiTextPartJSON(text string, thought bool) []byte {
	partJSON := []byte(`{"text":""}`)
	partJSON, _ = sjson.SetBytes(partJSON, "text", text)
	if thought {
		partJSON, _ = sjson.SetBytes(partJSON, "thought", true)
	}
	return partJSON
}

func geminiInlineDataPartJSON(inline gjson.Result) []byte {
	mimeType := inline.Get("mimeType").String()
	if mimeType == "" {
		mimeType = inline.Get("mime_type").String()
	}
	data := inline.Get("data").String()
	if mimeType == "" || data == "" {
		return nil
	}
	partJSON := []byte(`{"inlineData":{"mimeType":"","data":""}}`)
	partJSON, _ = sjson.SetBytes(partJSON, "inlineData.mimeType", mimeType)
	partJSON, _ = sjson.SetBytes(partJSON, "inlineData.data", data)
	return partJSON
}

func geminiFileDataPartJSON(fileData gjson.Result) []byte {
	mimeType := fileData.Get("mimeType").String()
	if mimeType == "" {
		mimeType = fileData.Get("mime_type").String()
	}
	fileURI := fileData.Get("fileUri").String()
	if fileURI == "" {
		fileURI = fileData.Get("file_uri").String()
	}
	if mimeType == "" || fileURI == "" {
		return nil
	}
	partJSON := []byte(`{"fileData":{"mimeType":"","fileUri":""}}`)
	partJSON, _ = sjson.SetBytes(partJSON, "fileData.mimeType", mimeType)
	partJSON, _ = sjson.SetBytes(partJSON, "fileData.fileUri", fileURI)
	return partJSON
}

func geminiInlineDataPartFromDataURL(dataURL string) []byte {
	if !strings.HasPrefix(dataURL, "data:") {
		return nil
	}
	payload := dataURL[5:]
	pieces := strings.SplitN(payload, ";", 2)
	if len(pieces) != 2 || !strings.HasPrefix(pieces[1], "base64,") {
		return nil
	}
	mimeType := pieces[0]
	data := pieces[1][7:]
	return geminiInlineDataPartJSON(gjson.Parse(fmt.Sprintf(`{"mime_type":%q,"data":%q}`, mimeType, data)))
}

func interactionsInputAudioMimeType(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav":
		return "audio/wav"
	case "mp3":
		return "audio/mpeg"
	case "flac":
		return "audio/flac"
	case "opus":
		return "audio/opus"
	case "pcm16":
		return "audio/pcm"
	default:
		return "audio/mpeg"
	}
}

func geminiInlineDataToInteractionsContent(mimeType, data string) []byte {
	item := []byte(`{"type":"","mime_type":"","data":""}`)
	item, _ = sjson.SetBytes(item, "type", geminiInteractionsMediaType(mimeType))
	item, _ = sjson.SetBytes(item, "mime_type", mimeType)
	item, _ = sjson.SetBytes(item, "data", data)
	return item
}

func geminiFileDataToInteractionsContent(fileData gjson.Result) []byte {
	uri := strings.TrimSpace(fileData.Get("fileUri").String())
	if uri == "" {
		uri = strings.TrimSpace(fileData.Get("file_uri").String())
	}
	if uri == "" {
		return nil
	}
	mimeType := fileData.Get("mimeType").String()
	if mimeType == "" {
		mimeType = fileData.Get("mime_type").String()
	}
	item := []byte(`{"type":"","uri":""}`)
	item, _ = sjson.SetBytes(item, "type", geminiInteractionsMediaType(mimeType))
	item, _ = sjson.SetBytes(item, "uri", uri)
	if mimeType != "" {
		item, _ = sjson.SetBytes(item, "mime_type", mimeType)
	}
	return item
}

func geminiInteractionsMediaType(mimeType string) string {
	lower := strings.ToLower(mimeType)
	switch {
	case strings.HasPrefix(lower, "image/"):
		return "image"
	case strings.HasPrefix(lower, "audio/"):
		return "audio"
	case strings.HasPrefix(lower, "video/"):
		return "video"
	default:
		return "document"
	}
}

func appendInteractionsContentList(out []byte, role string, content gjson.Result) []byte {
	parts := interactionsContentToGeminiParts(content, false)
	if len(parts) == 0 {
		return out
	}
	contentObj, _ := sjson.SetBytes([]byte(`{"role":"","parts":[]}`), "role", role)
	contentObj, _ = sjson.SetRawBytes(contentObj, "parts", translatorcommon.JoinRawArray(parts))
	out, _ = sjson.SetRawBytes(out, "contents.-1", contentObj)
	return out
}

func appendInteractionsStepContent(out []byte, role string, item gjson.Result, thought bool) []byte {
	content := item.Get("content")
	if !content.Exists() && thought {
		content = item.Get("summary")
	}
	if !content.Exists() {
		content = item.Get("text")
	}
	signature := interactionsThoughtSignature(item)
	if !content.Exists() && (!thought || signature == "") {
		return out
	}
	contentObj := []byte(`{"role":"","parts":[]}`)
	contentObj, _ = sjson.SetBytes(contentObj, "role", role)
	if content.IsArray() {
		content.ForEach(
			func(_, part gjson.Result) bool {
				if partJSON := interactionsContentPartToGeminiPart(part, thought); len(partJSON) > 0 {
					contentObj, _ = sjson.SetRawBytes(contentObj, "parts.-1", partJSON)
				}
				return true
			},
		)
	} else if content.IsObject() {
		if partJSON := interactionsContentPartToGeminiPart(content, thought); len(partJSON) > 0 {
			contentObj, _ = sjson.SetRawBytes(contentObj, "parts.-1", partJSON)
		}
	} else if content.Type == gjson.String {
		contentObj, _ = sjson.SetRawBytes(contentObj, "parts.-1", geminiTextPartJSON(content.String(), thought))
	}
	partCount := gjson.GetBytes(contentObj, "parts.#").Int()
	if signature != "" && role == "model" {
		if partCount == 0 && thought {
			part, _ := sjson.SetBytes([]byte(`{"thought":true}`), "thoughtSignature", signature)
			contentObj, _ = sjson.SetRawBytes(contentObj, "parts.-1", part)
		} else if partCount > 0 {
			contentObj, _ = sjson.SetBytes(contentObj, fmt.Sprintf("parts.%d.thoughtSignature", partCount-1), signature)
		}
	}
	if gjson.GetBytes(contentObj, "parts.#").Int() == 0 {
		return out
	}
	out, _ = sjson.SetRawBytes(out, "contents.-1", contentObj)
	return out
}

func appendInteractionsFunctionCall(out []byte, item gjson.Result) []byte {
	part := []byte(`{"functionCall":{"name":"","args":{}}}`)
	part, _ = sjson.SetBytes(part, "functionCall.name", item.Get("name").String())
	if callID := item.Get("call_id"); callID.Exists() {
		part, _ = sjson.SetBytes(part, "functionCall.id", callID.String())
	} else if id := item.Get("id"); id.Exists() {
		part, _ = sjson.SetBytes(part, "functionCall.id", id.String())
	}
	if args := item.Get("arguments"); args.Exists() {
		part, _ = sjson.SetRawBytes(part, "functionCall.args", []byte(args.Raw))
	}
	if signature := interactionsThoughtSignature(item); signature != "" {
		part, _ = sjson.SetBytes(part, "thoughtSignature", signature)
	}
	contentObj := []byte(`{"role":"model","parts":[]}`)
	contentObj, _ = sjson.SetRawBytes(contentObj, "parts.-1", part)
	out, _ = sjson.SetRawBytes(out, "contents.-1", contentObj)
	return out
}

func appendInteractionsFunctionResult(out []byte, item gjson.Result) []byte {
	part := []byte(`{"functionResponse":{"name":"","response":{}}}`)
	part, _ = sjson.SetBytes(part, "functionResponse.name", item.Get("name").String())
	if callID := item.Get("call_id"); callID.Exists() {
		part, _ = sjson.SetBytes(part, "functionResponse.id", callID.String())
	} else if id := item.Get("id"); id.Exists() {
		part, _ = sjson.SetBytes(part, "functionResponse.id", id.String())
	}
	if result := item.Get("result"); result.Exists() {
		part = translatorcommon.SetGeminiFunctionResponseResult(part, "functionResponse.response", result)
	}
	contentObj := []byte(`{"role":"user","parts":[]}`)
	contentObj, _ = sjson.SetRawBytes(contentObj, "parts.-1", part)
	out, _ = sjson.SetRawBytes(out, "contents.-1", contentObj)
	return out
}

func appendGeminiTextContent(out []byte, role, text string) []byte {
	contentObj := []byte(`{"role":"","parts":[{"text":""}]}`)
	contentObj, _ = sjson.SetBytes(contentObj, "role", role)
	contentObj, _ = sjson.SetBytes(contentObj, "parts.0.text", text)
	out, _ = sjson.SetRawBytes(out, "contents.-1", contentObj)
	return out
}

func firstInteractionsGeminiUsage(usage gjson.Result, paths ...string) gjson.Result {
	for _, path := range paths {
		if value := usage.Get(path); value.Exists() {
			return value
		}
	}
	return gjson.Result{}
}

func setInteractionsUsageFromGemini(out []byte, path string, root gjson.Result) []byte {
	usage := root.Get("usageMetadata")
	if !usage.Exists() {
		usage = root.Get("usage_metadata")
	}
	if !usage.Exists() {
		return out
	}
	out, _ = sjson.SetBytes(
		out,
		path+".input_tokens",
		firstInteractionsGeminiUsage(usage, "promptTokenCount", "prompt_token_count").Int(),
	)
	out, _ = sjson.SetBytes(
		out, path+".output_tokens",
		firstInteractionsGeminiUsage(usage, "candidatesTokenCount", "candidates_token_count").Int(),
	)
	if reasoning := firstInteractionsGeminiUsage(
		usage, "thoughtsTokenCount", "thoughts_token_count",
	); reasoning.Exists() {
		out, _ = sjson.SetBytes(out, path+".reasoning_tokens", reasoning.Int())
	}
	out, _ = sjson.SetBytes(
		out,
		path+".total_tokens",
		firstInteractionsGeminiUsage(usage, "totalTokenCount", "total_token_count").Int(),
	)
	if cached := firstInteractionsGeminiUsage(
		usage, "cachedContentTokenCount", "cached_content_token_count",
	); cached.Exists() {
		out, _ = sjson.SetBytes(out, path+".cached_tokens", cached.Int())
	}
	return out
}

func setInteractionsStreamUsageFromGemini(out []byte, path string, root gjson.Result) []byte {
	usage := root.Get("usageMetadata")
	if !usage.Exists() {
		usage = root.Get("usage_metadata")
	}
	if !usage.Exists() {
		return out
	}
	inputTokens := firstInteractionsGeminiUsage(usage, "promptTokenCount", "prompt_token_count").Int()
	outputTokens := firstInteractionsGeminiUsage(usage, "candidatesTokenCount", "candidates_token_count").Int()
	totalTokens := firstInteractionsGeminiUsage(usage, "totalTokenCount", "total_token_count").Int()
	thoughtTokens := firstInteractionsGeminiUsage(usage, "thoughtsTokenCount", "thoughts_token_count").Int()
	cachedTokens := firstInteractionsGeminiUsage(
		usage,
		"cachedContentTokenCount",
		"cached_content_token_count",
	).Int()
	out, _ = sjson.SetBytes(out, path+".total_tokens", totalTokens)
	out, _ = sjson.SetBytes(out, path+".total_input_tokens", inputTokens)
	out, _ = sjson.SetRawBytes(
		out,
		path+".input_tokens_by_modality",
		[]byte(fmt.Sprintf(`[{"modality":"text","tokens":%d}]`, inputTokens)),
	)
	out, _ = sjson.SetBytes(out, path+".total_cached_tokens", cachedTokens)
	out, _ = sjson.SetBytes(out, path+".total_output_tokens", outputTokens)
	out, _ = sjson.SetBytes(out, path+".total_tool_use_tokens", 0)
	out, _ = sjson.SetBytes(out, path+".total_thought_tokens", thoughtTokens)
	return out
}

func appendInteractionsStepStart(out [][]byte, st *streamState, stepType string, part gjson.Result) [][]byte {
	st.StepID = fmt.Sprintf("step_%d", time.Now().UnixNano())
	st.ActiveStepIndex = st.StepIndex
	st.StepIndex++
	st.ActiveStepType = stepType
	st.ActiveStepOpen = true
	stepStart := []byte(`{"index":0,"step":{"type":""},"event_type":"step.start"}`)
	stepStart, _ = sjson.SetBytes(stepStart, "index", st.ActiveStepIndex)
	stepStart, _ = sjson.SetBytes(stepStart, "step.type", stepType)
	if stepType == "function_call" {
		id := interactionsFunctionPartID(part)
		if id == "" {
			id = st.StepID
		}
		stepStart, _ = sjson.SetBytes(stepStart, "step.id", id)
		stepStart, _ = sjson.SetBytes(stepStart, "step.name", part.Get("name").String())
		stepStart, _ = sjson.SetRawBytes(stepStart, "step.arguments", []byte(`{}`))
	}
	return append(out, translatorcommon.SSEEventData("step.start", stepStart))
}

func appendInteractionsStepStop(out [][]byte, st *streamState) [][]byte {
	if !st.ActiveStepOpen {
		return out
	}
	stepStop := []byte(`{"index":0,"event_type":"step.stop"}`)
	stepStop, _ = sjson.SetBytes(stepStop, "index", st.ActiveStepIndex)
	out = append(out, translatorcommon.SSEEventData("step.stop", stepStop))
	st.ActiveStepOpen = false
	st.ActiveStepType = ""
	return out
}

func ensureInteractionsStep(out [][]byte, st *streamState, stepType string, part gjson.Result) [][]byte {
	if st.ActiveStepOpen && st.ActiveStepType == stepType {
		return out
	}
	out = appendInteractionsStepStop(out, st)
	return appendInteractionsStepStart(out, st, stepType, part)
}

//goland:noinspection DuplicatedCode
func appendGeminiPartToInteractionsStream(out [][]byte, st *streamState, part gjson.Result) [][]byte {
	if text := part.Get("text"); text.Exists() && text.String() != "" {
		if part.Get("thought").Bool() {
			out = ensureInteractionsStep(out, st, "thought", gjson.Result{})
			delta := []byte(
				(`{"index":0,"delta":{"content":{"text":"","type":"text"},"type":` +
					`"thought_summary"},"event_type":` +
					`"step.delta"}`),
			)
			delta, _ = sjson.SetBytes(delta, "index", st.ActiveStepIndex)
			delta, _ = sjson.SetBytes(delta, "delta.content.text", text.String())
			out = append(out, translatorcommon.SSEEventData("step.delta", delta))
			return appendInteractionsThoughtSignature(out, st, part)
		}
		out = ensureInteractionsStep(out, st, "model_output", gjson.Result{})
		delta := []byte(`{"index":0,"delta":{"text":"","type":"text"},"event_type":"step.delta"}`)
		delta, _ = sjson.SetBytes(delta, "index", st.ActiveStepIndex)
		delta, _ = sjson.SetBytes(delta, "delta.text", text.String())
		out = append(out, translatorcommon.SSEEventData("step.delta", delta))
		return appendInteractionsThoughtSignature(out, st, part)
	}
	if fc := part.Get("functionCall"); fc.Exists() {
		out = appendInteractionsThoughtSignature(out, st, part)
		out = ensureInteractionsStep(out, st, "function_call", fc)
		delta := []byte(
			`{"index":0,"delta":{"arguments":"","type":"arguments_delta"},"event_type":"step.delta"}`,
		)
		delta, _ = sjson.SetBytes(delta, "index", st.ActiveStepIndex)
		arguments := `{}`
		if args := fc.Get("args"); args.Exists() {
			arguments = args.Raw
		}
		delta, _ = sjson.SetBytes(delta, "delta.arguments", arguments)
		out = append(out, translatorcommon.SSEEventData("step.delta", delta))
		return appendInteractionsStepStop(out, st)
	}
	if fr := part.Get("functionResponse"); fr.Exists() {
		out = ensureInteractionsStep(out, st, "function_result", fr)
		delta := []byte(
			`{"index":0,"delta":{"type":"function_result","name":"","result":{}},"event_type":"step.delta"}`,
		)
		delta, _ = sjson.SetBytes(delta, "index", st.ActiveStepIndex)
		delta, _ = sjson.SetBytes(delta, "delta.name", fr.Get("name").String())
		if response := fr.Get("response"); response.Exists() {
			delta, _ = sjson.SetRawBytes(delta, "delta.result", []byte(response.Raw))
		}
		out = append(out, translatorcommon.SSEEventData("step.delta", delta))
		return appendInteractionsStepStop(out, st)
	}
	return appendInteractionsThoughtSignature(out, st, part)
}

func appendInteractionsThoughtSignature(out [][]byte, st *streamState, part gjson.Result) [][]byte {
	if signature := interactionsThoughtSignature(part); signature != "" {
		out = ensureInteractionsStep(out, st, "thought", gjson.Result{})
		signatureDelta := []byte(
			`{"index":0,"delta":{"signature":"","type":"thought_signature"},"event_type":"step.delta"}`,
		)
		signatureDelta, _ = sjson.SetBytes(signatureDelta, "index", st.ActiveStepIndex)
		signatureDelta, _ = sjson.SetBytes(signatureDelta, "delta.signature", signature)
		return append(out, translatorcommon.SSEEventData("step.delta", signatureDelta))
	}
	return out
}

func interactionsFunctionPartID(part gjson.Result) string {
	if id := part.Get("id"); id.Exists() {
		return id.String()
	}
	if callID := part.Get("call_id"); callID.Exists() {
		return callID.String()
	}
	return ""
}

func interactionsThoughtSignature(part gjson.Result) string {
	blockKind := sigcompat.BlockKindGeminiModelPart
	if part.Get("functionCall").Exists() {
		blockKind = sigcompat.BlockKindGeminiFunctionCall
	}
	for _, path := range []string{
		"thoughtSignature", "thought_signature", "extra_content.google.thought_signature", "signature",
	} {
		rawSignature := strings.TrimSpace(part.Get(path).String())
		if rawSignature == "" {
			continue
		}
		if signature, compatible := sigcompat.CompatibleSignatureForProvider(
			sigcompat.ProviderGemini,
			rawSignature,
			blockKind,
		); compatible {
			return signature
		}
	}
	return ""
}

func geminiPartToInteractionsStep(part gjson.Result) []byte {
	if fc := part.Get("functionCall"); fc.Exists() {
		step := []byte(`{"type":"function_call","name":"","arguments":{}}`)
		step, _ = sjson.SetBytes(step, "name", fc.Get("name").String())
		if id := fc.Get("id"); id.Exists() {
			step, _ = sjson.SetBytes(step, "call_id", id.String())
		} else if callID := fc.Get("call_id"); callID.Exists() {
			step, _ = sjson.SetBytes(step, "call_id", callID.String())
		}
		if args := fc.Get("args"); args.Exists() {
			step, _ = sjson.SetRawBytes(step, "arguments", []byte(args.Raw))
		}
		if signature := interactionsThoughtSignature(part); signature != "" {
			step, _ = sjson.SetBytes(step, "signature", signature)
		}
		return step
	}
	if fr := part.Get("functionResponse"); fr.Exists() {
		step := []byte(`{"type":"function_result","name":"","result":{}}`)
		step, _ = sjson.SetBytes(step, "name", fr.Get("name").String())
		if id := fr.Get("id"); id.Exists() {
			step, _ = sjson.SetBytes(step, "call_id", id.String())
		} else if callID := fr.Get("call_id"); callID.Exists() {
			step, _ = sjson.SetBytes(step, "call_id", callID.String())
		}
		if response := fr.Get("response"); response.Exists() {
			step, _ = sjson.SetRawBytes(step, "result", []byte(response.Raw))
		}
		return step
	}
	if text := part.Get("text"); text.Exists() {
		step := []byte(`{"type":"model_output","content":[]}`)
		if part.Get("thought").Bool() {
			step, _ = sjson.SetBytes(step, "type", "thought")
		}
		item := []byte(`{"text":""}`)
		item, _ = sjson.SetBytes(item, "text", text.String())
		step, _ = sjson.SetRawBytes(step, "content.-1", item)
		if signature := interactionsThoughtSignature(part); signature != "" {
			step, _ = sjson.SetBytes(step, "signature", signature)
		}
		return step
	}
	var step []byte
	if item := geminiPartToInteractionsContent(part); len(item) > 0 {
		step = []byte(`{"type":"model_output","content":[]}`)
		step, _ = sjson.SetRawBytes(step, "content.-1", item)
	}
	if signature := interactionsThoughtSignature(part); signature != "" {
		if len(step) == 0 {
			step = []byte(`{"type":"thought","content":[]}`)
		}
		step, _ = sjson.SetBytes(step, "signature", signature)
	}
	return step
}
