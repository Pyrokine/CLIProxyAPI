package common

import (
	"encoding/json"
	"strings"

	sigcompat "github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// GeminiToolFromInteractions 保留工具配置，将 Interactions 内置工具名称转换为 Gemini 字段
func GeminiToolFromInteractions(tool gjson.Result) map[string]any {
	if !tool.IsObject() {
		return nil
	}
	values := make(map[string]any)
	for key, value := range tool.Map() {
		values[key] = json.RawMessage(value.Raw)
	}
	for _, mapping := range []struct{ typ, native string }{
		{"url_context", "urlContext"},
		{"code_execution", "codeExecution"},
		{"google_search", "googleSearch"},
		{"web_search", "googleSearch"},
	} {
		if tool.Get("type").String() == mapping.typ {
			config := tool.Get(mapping.typ)
			if !config.IsObject() && mapping.typ == "web_search" {
				config = tool.Get("google_search")
			}
			if !config.IsObject() {
				config = tool.Get(mapping.native)
			}
			value := json.RawMessage(`{}`)
			if config.IsObject() {
				value = json.RawMessage(config.Raw)
			}
			return map[string]any{mapping.native: value}
		}
		if tool.Get("type").String() == "" {
			if value, exists := values[mapping.typ]; exists {
				if _, nativeExists := values[mapping.native]; !nativeExists {
					values[mapping.native] = value
				}
				delete(values, mapping.typ)
			}
		}
	}
	return values
}

// CompatibleInteractionsSignature checks a response signature against its model and content kind.
func CompatibleInteractionsSignature(modelName, rawSignature string, functionCall bool) string {
	rawSignature = strings.TrimSpace(rawSignature)
	if rawSignature == "" {
		return ""
	}
	provider := sigcompat.ProviderFromModelName(modelName)
	switch provider {
	case sigcompat.ProviderClaude, sigcompat.ProviderGemini, sigcompat.ProviderGPT:
	default:
		provider = sigcompat.DetectProvider(rawSignature)
	}
	blockKind := sigcompat.BlockKindGPTReasoning
	switch provider {
	case sigcompat.ProviderClaude:
		blockKind = sigcompat.BlockKindClaudeThinking
	case sigcompat.ProviderGemini:
		blockKind = sigcompat.BlockKindGeminiModelPart
		if functionCall {
			blockKind = sigcompat.BlockKindGeminiFunctionCall
		}
	}
	normalized, compatible := sigcompat.CompatibleSignatureForProvider(provider, rawSignature, blockKind)
	if !compatible {
		return ""
	}
	return normalized
}

// InteractionsContentTexts reads text-only content without altering its whitespace.
func InteractionsContentTexts(content gjson.Result) []string {
	if !content.Exists() {
		return nil
	}
	if content.Type == gjson.String {
		return []string{content.String()}
	}
	var out []string
	content.ForEach(
		func(_, part gjson.Result) bool {
			if text := firstNonBlankInteractionValue(
				part.Get("text").String(), part.Get("content.text").String(),
			); text != "" {
				out = append(out, text)
			}
			return true
		},
	)
	return out
}

func firstNonBlankInteractionValue(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// InteractionsErrorDetails reads the first error and supplies the missing-message default.
func InteractionsErrorDetails(root gjson.Result) (gjson.Result, string) {
	errNode := root.Get("error")
	if !errNode.Exists() {
		errNode = root.Get("interaction.error")
	}
	if !errNode.Exists() {
		errNode = root.Get("response.error")
	}
	message := errNode.Get("message").String()
	if message == "" {
		message = "upstream execution failed"
	}
	return errNode, message
}

// CopyInteractionsContext copies the previous ID, environment, and raw agent configuration.
func CopyInteractionsContext(out []byte, root gjson.Result, previousIDKey, sourceIDKey string) []byte {
	if id := firstNonBlankInteractionValue(root.Get(sourceIDKey).String(), root.Get(previousIDKey).String()); id != "" {
		out, _ = sjson.SetBytes(out, previousIDKey, id)
	}
	if id := firstNonBlankInteractionValue(
		root.Get("environment_id").String(), root.Get("environment.id").String(),
	); id != "" {
		out, _ = sjson.SetBytes(out, "environment_id", id)
	}
	if config := root.Get("agent_config"); config.Exists() {
		out, _ = sjson.SetRawBytes(out, "agent_config", []byte(config.Raw))
	}
	return out
}

// CopyInteractionsResponseModalities maps Interactions modality names to Gemini values.
func CopyInteractionsResponseModalities(out []byte, root gjson.Result, path string) []byte {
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
		out, _ = sjson.SetBytes(out, path, responseMods)
	}
	return out
}

// GeminiInteractionsThoughtSignature chooses the first compatible Gemini signature alias.
func GeminiInteractionsThoughtSignature(part gjson.Result) string {
	blockKind := sigcompat.BlockKindGeminiModelPart
	if GeminiFunctionCall(part).IsObject() {
		blockKind = sigcompat.BlockKindGeminiFunctionCall
	}
	for _, path := range []string{
		"thoughtSignature", "thought_signature", "extra_content.google.thought_signature",
		"extra_content.google.thoughtSignature", "signature",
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

// AttachInteractionsThoughtToGeminiCall attaches a compatible thought to its following call.
// It returns true when the thought contained only the signature and is now represented by the call.
func AttachInteractionsThoughtToGeminiCall(steps []gjson.Result, index int) bool {
	thought := steps[index]
	if thought.Get("type").String() != "thought" {
		return false
	}
	signature := GeminiInteractionsThoughtSignature(thought)
	if signature == "" {
		return false
	}
	next := index + 1
	for next < len(steps) && steps[next].Get("type").String() == "thought" &&
		GeminiInteractionsThoughtSignature(steps[next]) == "" {
		next++
	}
	if next == len(steps) || steps[next].Get("type").String() != "function_call" {
		return false
	}
	if own := GeminiInteractionsThoughtSignature(steps[next]); own != "" && own != signature {
		return false
	}
	call, _ := sjson.SetBytes([]byte(steps[next].Raw), "signature", signature)
	steps[next] = gjson.ParseBytes(call)
	return !thought.Get("content").Exists() && !thought.Get("summary").Exists() && !thought.Get("text").Exists()
}

// InteractionsCamelCaseKey converts one snake-case key to the Gemini wire spelling.
func InteractionsCamelCaseKey(key string) string {
	parts := strings.Split(key, "_")
	var out strings.Builder
	out.WriteString(parts[0])
	for _, part := range parts[1:] {
		if part != "" {
			out.WriteString(strings.ToUpper(part[:1]))
			out.WriteString(part[1:])
		}
	}
	return out.String()
}

// GeminiContentFromInteractionsCall builds a Gemini model turn for the Interactions tool call.
func GeminiContentFromInteractionsCall(item gjson.Result) []byte {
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
	if signature := GeminiInteractionsThoughtSignature(item); signature != "" {
		part, _ = sjson.SetBytes(part, "thoughtSignature", signature)
	}
	contentObj := []byte(`{"role":"model","parts":[]}`)
	contentObj, _ = sjson.SetRawBytes(contentObj, "parts.-1", part)
	return contentObj
}

// GeminiContentFromInteractionsResult builds a Gemini user turn for the Interactions tool result.
func GeminiContentFromInteractionsResult(item gjson.Result) []byte {
	part := []byte(`{"functionResponse":{"name":"","response":{}}}`)
	part, _ = sjson.SetBytes(part, "functionResponse.name", item.Get("name").String())
	if callID := item.Get("call_id"); callID.Exists() {
		part, _ = sjson.SetBytes(part, "functionResponse.id", callID.String())
	} else if id := item.Get("id"); id.Exists() {
		part, _ = sjson.SetBytes(part, "functionResponse.id", id.String())
	}
	result := item.Get("result")
	if result.Type == gjson.String && gjson.Valid(result.Str) && gjson.Parse(result.Str).IsObject() {
		result = gjson.Parse(result.Str)
	}
	part = SetGeminiFunctionResponseResult(part, "functionResponse.response", result)
	contentObj := []byte(`{"role":"user","parts":[]}`)
	contentObj, _ = sjson.SetRawBytes(contentObj, "parts.-1", part)
	return contentObj
}

// GeminiInteractionsToolStep converts tool parts while preserving explicit wire IDs and raw values.
func GeminiInteractionsToolStep(part gjson.Result) []byte {
	if fc := GeminiFunctionCall(part); fc.IsObject() && strings.TrimSpace(fc.Get("name").Str) != "" {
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
		if signature := GeminiInteractionsThoughtSignature(part); signature != "" {
			step, _ = sjson.SetBytes(step, "signature", signature)
		}
		return step
	}
	if fr := GeminiFunctionResponse(part); fr.IsObject() {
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
	return nil
}
