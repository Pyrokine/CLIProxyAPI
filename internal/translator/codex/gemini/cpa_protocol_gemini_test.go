package gemini

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestCPAProtocolGeminiCodexRestrictsToolsAndIgnoresNullBudget(t *testing.T) {
	in := []byte(
		`{"generationConfig":null,"generation_config":{"thinking_config":{"thinking_budget":` +
			`null}},"tool_config":{"function_calling_config":{"mode":"ANY","allowed_function_names":` +
			`["lookup","search","search","unknown"]}},"tools":[{"function_declarations":` +
			`[{"name":"lookup"},{"name":"search"},{"name":"blocked"}]}],"contents":[{"role":` +
			`"user","parts":[{"text":"fixture"}]}]}`,
	)
	out := gjson.ParseBytes(ConvertGeminiRequestToCodex("gpt-fixture", in, true))
	choice := out.Get("tool_choice")
	if out.Get("reasoning.effort").String() != "medium" || choice.Get("type").String() != "allowed_tools" ||
		choice.Get("tools.#").
			Int() !=
			2 || choice.Get("tools.0.name").String() != "lookup" || choice.Get("tools.1.name").String() != "search" {
		t.Fatalf("unexpected converted request: %s", out.Raw)
	}
}

func TestCPAProtocolCodexGeminiToolCallsDoNotTerminateStream(t *testing.T) {
	var state any
	for index, arguments := range []string{`"{\"id\":9007199254740993}"`, `"{\"bad\":}"`} {
		name := []string{"lookup", "search"}[index]
		raw := `data: {"type":"response.output_item.done","item":{"type":"function_call",` +
			`"name":"` + name + `","arguments":` + arguments + `}}`
		if out := ConvertCodexResponseToGemini(t.Context(), "gpt-fixture", nil, nil, []byte(raw), &state); len(
			out,
		) != 0 {
			t.Fatalf("unexpected output before the buffered tool calls are released: %q", out)
		}
	}
	terminal := []byte(
		`data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`,
	)
	out := ConvertCodexResponseToGemini(t.Context(), "gpt-fixture", nil, nil, terminal, &state)
	if len(out) != 3 || gjson.GetBytes(out[0], "candidates.0.finishReason").Exists() ||
		gjson.GetBytes(out[1], "candidates.0.finishReason").Exists() ||
		gjson.GetBytes(out[2], "candidates.0.finishReason").String() != "MAX_TOKENS" ||
		!strings.Contains(string(out[0]), "9007199254740993") ||
		gjson.GetBytes(out[1], "candidates.0.content.parts.0.functionCall.args").Raw != `{}` {
		t.Fatalf("unexpected tool/terminal sequence: %q", out)
	}
}
