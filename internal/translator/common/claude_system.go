package common

import (
	"context"
	"strings"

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
