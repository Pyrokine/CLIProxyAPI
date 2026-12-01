package common

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	claudeSystemReminderStart = "<system-reminder>"
	claudeSystemReminderEnd   = "</system-reminder>"
)

// ClaudeMessageSystemReminderText converts a Claude message-level system value
// into ordinary user-visible reminder text for non-Claude upstream formats.
func ClaudeMessageSystemReminderText(content gjson.Result) (string, bool) {
	parts := claudeSystemTextParts(content)
	if len(parts) == 0 {
		return "", false
	}
	text := strings.Join(parts, "\n")
	if strings.TrimSpace(text) == "" {
		return "", false
	}
	return claudeSystemReminderStart + "\n" + text + "\n" + claudeSystemReminderEnd, true
}

func claudeSystemTextParts(content gjson.Result) []string {
	if !content.Exists() {
		return nil
	}
	if content.Type == gjson.String {
		text := content.String()
		if text == "" || util.IsClaudeCodeAttributionSystemText(text) {
			return nil
		}
		return []string{text}
	}
	if !content.IsArray() {
		return nil
	}
	parts := make([]string, 0)
	content.ForEach(
		func(_, item gjson.Result) bool {
			if item.Get("type").String() != "text" {
				return true
			}
			text := item.Get("text").String()
			if text == "" || util.IsClaudeCodeAttributionSystemText(text) {
				return true
			}
			parts = append(parts, text)
			return true
		},
	)
	return parts
}

const ClaudeOutputFormatPath = "output_config.format"

// ClaudeStructuredOutput holds the two representations of an OpenAI output schema.
// The executor supplies Native for the selected route and owns this state for one translation pair.
type ClaudeStructuredOutput struct {
	Native       bool
	NativeFormat string
	NativePrompt string
}

func (output ClaudeStructuredOutput) SchemaPrompt() string {
	return claudeJSONSchemaPrompt(gjson.Get(output.NativeFormat, "schema").Raw, output.NativePrompt)
}

type claudeStructuredOutputKey struct{}

func WithClaudeStructuredOutput(ctx context.Context, output *ClaudeStructuredOutput) context.Context {
	return context.WithValue(ctx, claudeStructuredOutputKey{}, output)
}

// TranslateClaudeOutputFormat retains the system instruction unless this route supports native output.
func TranslateClaudeOutputFormat(ctx context.Context, body []byte, format gjson.Result) ([]byte, string, error) {
	output, _ := ctx.Value(claudeStructuredOutputKey{}).(*ClaudeStructuredOutput)
	if output != nil {
		*output = ClaudeStructuredOutput{Native: output.Native}
	}
	const jsonObjectInstruction = "You must format your entire response as a valid JSON object. Do not include any " +
		"explanations, markdown code blocks (such as ```json), or any text outside of the JSON object."
	switch strings.ToLower(strings.TrimSpace(format.Get("type").String())) {
	case "json_object":
		return body, jsonObjectInstruction, nil
	case "json_schema":
	default:
		return body, "", nil
	}

	source := format.Get("json_schema")
	schema := source.Get("schema")
	if !schema.Exists() {
		schema = format.Get("schema")
	}
	if !schema.Exists() {
		return body, jsonObjectInstruction, nil
	}

	var label strings.Builder
	for _, field := range []struct{ key, prefix string }{
		{"name", "Schema Name: "}, {"description", "Schema Description: "},
	} {
		value := strings.TrimSpace(source.Get(field.key).String())
		if value == "" {
			value = strings.TrimSpace(format.Get(field.key).String())
		}
		if value != "" {
			label.WriteString(field.prefix)
			label.WriteString(value)
			label.WriteByte('\n')
		}
	}
	promptLabel := strings.TrimSuffix(label.String(), "\n")
	strict := source.Get("strict")
	if !strict.Exists() {
		strict = format.Get("strict")
	}
	if output == nil || !schema.IsObject() || !gjson.Valid(schema.Raw) ||
		(strict.Exists() && strict.Type != gjson.True) {
		return body, claudeJSONSchemaPrompt(schema.Raw, promptLabel), nil
	}

	output.NativeFormat = `{"type":"json_schema","schema":` + schema.Raw + `}`
	output.NativePrompt = promptLabel
	if !output.Native {
		return body, claudeJSONSchemaPrompt(schema.Raw, promptLabel), nil
	}
	body, err := sjson.SetRawBytes(body, ClaudeOutputFormatPath, []byte(output.NativeFormat))
	return body, promptLabel, err
}

func claudeJSONSchemaPrompt(schema, label string) string {
	if label != "" {
		label += "\n"
	}
	return "You must format your entire response as valid JSON that conforms strictly to the following JSON schema:\n" +
		label + "JSON Schema:\n" + schema +
		("\nDo not include any explanations, markdown code blocks (such as ```json), or any text outside of the " +
			"JSON object.")
}

// ClaudeFallbackUserID hashes a request seed or derives one from the model and instructions.
func ClaudeFallbackUserID(root gjson.Result, modelName, seed string) string {
	if seed == "" {
		seed = "model\x00" + strings.TrimSpace(modelName)
		for _, path := range []string{"instructions", "system"} {
			if value := root.Get(path); value.Exists() {
				seed += "\x00" + path + "\x00" + value.Raw
			}
		}
	}
	if strings.Trim(seed, "\x00") == "model" {
		return "unknown"
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// ClaudeIdentityText collects the text fields used to seed a stable user ID.
func ClaudeIdentityText(content gjson.Result) string {
	if content.Type == gjson.String {
		return strings.TrimSpace(content.String())
	}
	if !content.IsArray() {
		return ""
	}
	var texts []string
	content.ForEach(
		func(_, part gjson.Result) bool {
			switch part.Get("type").String() {
			case "text", "input_text", "output_text":
				if text := strings.TrimSpace(part.Get("text").String()); text != "" {
					texts = append(texts, text)
				}
			}
			return true
		},
	)
	return strings.Join(texts, "\n")
}

// SetClaudeLegacyThinking translates an effort level for budget-based Claude models.
func SetClaudeLegacyThinking(out []byte, effort string) []byte {
	if budget, ok := thinking.ConvertLevelToBudget(effort); ok {
		switch {
		case budget == 0:
			out, _ = sjson.SetBytes(out, "thinking.type", "disabled")
		case budget == -1 || budget > 0:
			out, _ = sjson.SetBytes(out, "thinking.type", "enabled")
			if budget > 0 {
				out, _ = sjson.SetBytes(out, "thinking.budget_tokens", budget)
			}
		}
	}
	return out
}

// CopyGeminiClaudeSystemInstruction converts the top-level Claude system value.
func CopyGeminiClaudeSystemInstruction(out []byte, path string, system gjson.Result) []byte {
	switch {
	case system.Type == gjson.String:
		if !util.IsClaudeCodeAttributionSystemText(system.String()) {
			out, _ = sjson.SetBytes(out, path+".parts.-1.text", system.String())
		}
	case system.IsArray():
		var parts [][]byte
		for _, part := range system.Array() {
			text := part.Get("text")
			if part.Get("type").String() == "text" && text.Type == gjson.String &&
				!util.IsClaudeCodeAttributionSystemText(text.String()) {
				data, _ := sjson.SetBytes([]byte(`{"text":""}`), "text", text.String())
				parts = append(parts, data)
			}
		}
		if len(parts) > 0 {
			instruction, _ := sjson.SetRawBytes([]byte(`{"role":"user","parts":[]}`), "parts", JoinRawArray(parts))
			out, _ = sjson.SetRawBytes(out, path, instruction)
		}
	}
	return out
}
