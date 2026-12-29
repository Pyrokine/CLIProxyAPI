package conformance_test

import (
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	sdk "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func interactionRequest(t *testing.T, from, to sdk.Format, model, input string) gjson.Result {
	t.Helper()
	out, err := sdk.TranslateRequestChecked(t.Context(), from, to, model, []byte(input), false)
	if err != nil || !gjson.ValidBytes(out) {
		t.Fatalf("%s to %s: %s, %v", from, to, out, err)
	}
	return gjson.ParseBytes(out)
}

func TestInteractionsToolChoicePrecedenceAndFiltering(t *testing.T) {
	const declarations = `"tools":[{"type":"function","name":"a"},{"type":"function","name":"b"},` +
		`{"type":"google_search"}]`
	const configPath = "toolConfig.functionCallingConfig."
	const choice = `{"allowed_tools":{"mode":"any","tools":["b","b"]}}`
	for _, target := range []struct {
		format            sdk.Format
		field, want, none string
	}{
		{sdk.FormatGemini, configPath + "allowedFunctionNames.0", "b", configPath + "mode"},
		{
			sdk.FormatAntigravity, "request." + configPath + "allowedFunctionNames.0", "b",
			"request." + configPath + "mode",
		},
		{sdk.FormatClaude, "tool_choice.name", "b", "tool_choice.type"},
		{sdk.FormatOpenAI, "tool_choice.function.name", "b", "tool_choice"},
		{sdk.FormatOpenAIResponse, "tool_choice.name", "b", "tool_choice"},
		{sdk.FormatCodex, "tool_choice.name", "b", "tool_choice"},
	} {
		t.Run(
			target.format.String(), func(t *testing.T) {
				for _, config := range []string{"generation_config", "generationConfig"} {
					for _, key := range []string{"tool_choice", "toolChoice"} {
						input := `{"input":"text",` + declarations + `,"tool_choice":"none","` +
							config + `":{"` + key + `":` + choice + `}}`
						out := interactionRequest(t, sdk.FormatInteractions, target.format, "test", input)
						if out.Get(target.field).Str != target.want ||
							out.Get("generationConfig.tool_choice").Exists() ||
							out.Get("request.generationConfig.tool_choice").Exists() {
							t.Errorf("nested %s.%s: %s", config, key, out.Raw)
						}
						if target.format == sdk.FormatClaude && out.Get("tools.#").Int() != 1 {
							t.Errorf("forced tool could be widened by client downgrade: %s", out.Raw)
						}
					}
				}
				for _, tools := range []string{`[]`, `["missing"]`} {
					out := interactionRequest(
						t,
						sdk.FormatInteractions,
						target.format,
						"test",
						`{`+declarations+`,"toolChoice":{"allowedTools":{"mode":"auto","tools":`+tools+`}}}`,
					)
					if !strings.EqualFold(out.Get(target.none).Str, "none") {
						t.Errorf("unmatched list became unrestricted: %s", out.Raw)
					}
				}
			},
		)
	}
}

func TestInteractionsGeminiToolSelection(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"1", "auto"}, {"2", "any"}, {"3", "none"}, {"4", "validated"},
		{`" VALIDATED "`, "validated"}, {`"MODE_UNSPECIFIED"`, "auto"}, {`1.5`, ""}, {`"other"`, ""},
	} {
		out := interactionRequest(
			t,
			sdk.FormatGemini,
			sdk.FormatInteractions,
			"test",
			`{"tool_config":{"functionCallingConfig":{"mode":`+tc.mode+
				`,"allowed_function_names":["b"]}},"generationConfig":{"temperature":0}}`,
		)
		choice := out.Get("generation_config.tool_choice")
		if tc.want == "none" || tc.want == "" {
			if choice.Str != tc.want || choice.IsObject() {
				t.Errorf("unexpected mode %s: %s", tc.mode, out.Raw)
			}
		} else if choice.Get("allowed_tools.mode").Str != tc.want ||
			choice.Get("allowed_tools.tools.0").Str != "b" || out.Get("generation_config.temperature").Raw != "0" {
			t.Errorf("mode %s: %s", tc.mode, out.Raw)
		}
	}
	const input = `{
		"tools":[{"function_declarations":[{"name":"a"},{"name":"b"}],
			"google_search":{},"url_context":{"limit":2}},{"type":"code_execution"}],
		"generation_config":{"tool_choice":{"allowed_tools":{"mode":"auto","tools":["b","url_context"]}}}}`
	for _, format := range []sdk.Format{sdk.FormatGemini, sdk.FormatAntigravity} {
		request := interactionRequest(t, sdk.FormatInteractions, format, "test", input)
		if format == sdk.FormatAntigravity {
			request = request.Get("request")
		}
		cfg := request.Get("toolConfig.functionCallingConfig")
		if cfg.Get("mode").Str != "AUTO" || cfg.Get("allowedFunctionNames").Exists() ||
			request.Get("tools.0.functionDeclarations.#").Int() != 1 ||
			request.Get("tools.0.functionDeclarations.0.name").Str != "b" ||
			!strings.Contains(request.Raw, `"urlContext":{"limit":2}`) ||
			strings.Contains(request.Raw, "googleSearch") ||
			strings.Contains(request.Raw, "codeExecution") {
			t.Errorf("%s AUTO selection: %s", format, request.Raw)
		}
		builtIn := interactionRequest(
			t,
			sdk.FormatInteractions,
			format,
			"test",
			strings.Replace(input, `"b","url_context"`, `"url_context"`, 1),
		)
		if strings.Contains(builtIn.Raw, "functionCallingConfig") ||
			strings.Contains(builtIn.Raw, "functionDeclarations") ||
			!strings.Contains(builtIn.Raw, "urlContext") {
			t.Errorf("%s built-in only: %s", format, builtIn.Raw)
		}
	}
}

func TestInteractionsToolNamesAndKinds(t *testing.T) {
	longName := "mcp__" + strings.Repeat("group_", 12) + "__read"
	request := `{"tools":[
		{"type":"mcp_server","name":"remote"},{"type":"tool_search","execution":"client","name":"find"},
		{"type":"tool_search","execution":"server"},{"type":"web_search"},
		{"type":"function","name":"` + longName + `"}],
		"tool_choice":{"allowed_tools":{"mode":"any",
			"tools":["remote","find","tool_search","web_search","` + longName + `"]}}}`
	for _, format := range []sdk.Format{sdk.FormatOpenAIResponse, sdk.FormatCodex} {
		out := interactionRequest(t, sdk.FormatInteractions, format, "test", request)
		choice := out.Get("tool_choice")
		if out.Get("tools.#").Int() != 3 || choice.Get("mode").Str != "required" || choice.Get("tools.#").Int() != 3 ||
			choice.Get("tools.0.type").Str != "tool_search" ||
			choice.Get("tools.1.type").Str != "web_search" ||
			choice.Get("tools.2.name").Str != out.Get("tools.2.name").Str {
			t.Errorf("%s hosted tools: %s", format, out.Raw)
		}
		if format == sdk.FormatCodex && len(out.Get("tools.2.name").Str) > 64 {
			t.Errorf("long Codex tool name: %s", out.Raw)
		}
		out = interactionRequest(
			t,
			sdk.FormatInteractions,
			format,
			"test",
			`{"tools":[{"name":"remote","type":"mcp_server"}],"tool_choice":"any"}`,
		)
		if out.Get("tools").Exists() || out.Get("tool_choice").Str != "none" {
			t.Errorf("unsupported tool forced: %s", out.Raw)
		}
	}
	for _, tc := range []struct {
		format      sdk.Format
		input, want string
	}{
		{
			sdk.FormatClaude,
			`{"tool_choice":{"type":"tool","name":"read"}}`,
			`{"allowed_tools":{"mode":"any","tools":["read"]}}`,
		},
		{
			sdk.FormatOpenAI,
			`{"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"required",` +
				`"tools":[{"type":"function","function":{"name":"read"}}]}}}`,
			`{"allowed_tools":{"mode":"any","tools":["read"]}}`,
		},
		{
			sdk.FormatOpenAIResponse,
			`{"tool_choice":{"type":"custom","name":"read","namespace":"ops"}}`,
			`{"allowed_tools":{"mode":"any","tools":["ops__read"]}}`,
		},
		{
			sdk.FormatOpenAIResponse,
			`{"tools":[{"type":"function","name":"ops__read"},` +
				`{"type":"namespace","name":"ops","tools":[{"type":"function","name":"read"}]}],` +
				`"tool_choice":{"type":"function","namespace":"ops","name":"read"}}`, `"none"`,
		},
		{
			sdk.FormatOpenAIResponse,
			`{"tools":[{"type":"custom","name":"read"}],` +
				`"tool_choice":{"type":"function","name":"read"}}`, `"none"`,
		},
		{sdk.FormatOpenAIResponse, `{"tools":[{"type":"web_search"}],"tool_choice":{"type":"web_search"}}`, `"none"`},
	} {
		out := interactionRequest(t, tc.format, sdk.FormatInteractions, "test", tc.input)
		if out.Get("generation_config.tool_choice").Raw != tc.want {
			t.Errorf("%s: %s, want %s", tc.input, out.Raw, tc.want)
		}
	}
}

func TestInteractionsDevinFilteringTracksExecutor(t *testing.T) {
	const tools = `[{"type":"function","name":"mcp__codex_app__automation_update"},` +
		`{"type":"function","name":"read"}]`
	const raw = `{"tools":` + tools + `,"tool_choice":{"type":"allowed_tools","mode":"required","tools":` + tools + `}}`
	for _, model := range []string{"gemini-fixture", "not-devin/custom"} {
		regular := interactionRequest(t, sdk.FormatOpenAIResponse, sdk.FormatInteractions, model, raw)
		if regular.Get("tools.#").Int() != 2 ||
			regular.Get("generation_config.tool_choice.allowed_tools.tools.#").Int() != 2 {
			t.Fatal(regular.Raw)
		}
	}
	ctx := common.WithDevinResponsesReasoning(
		t.Context(),
		common.DevinResponsesReasoning{ReplayType: func(string) string { return "" }},
	)
	body, err := sdk.TranslateRequestChecked(
		ctx,
		sdk.FormatOpenAIResponse,
		sdk.FormatInteractions,
		"unprefixed",
		[]byte(raw),
		false,
	)
	if err != nil || gjson.GetBytes(body, "tools.#").Int() != 1 ||
		gjson.GetBytes(body, "generation_config.tool_choice.allowed_tools.tools").Raw != `["read"]` {
		t.Fatalf("%s, %v", body, err)
	}
}
