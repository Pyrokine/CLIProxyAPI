package gemini

import (
	"fmt"
	"testing"

	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestRegisteredGeminiClaudeToolResultRoles(t *testing.T) {
	const user = `{"role":"user","parts":[{"text":"check"}]},`
	const call = `{"functionCall":{"name":"lookup","id":"call-a","args":{"n":2}}}`
	const result = `{"function_response":{"name":"lookup","id":"call-a","response":{"result":"one"}}}`
	for _, tc := range []struct{ name, contents, wantID string }{
		{
			"model results",
			`{"role":"model","parts":[` + call + `]},{"role":"model","parts":[{"text":"continue"},` + result + `]}`,
			"call-a",
		},
		{
			"assistant result alias",
			`{"parts":[` + call + `]},{"role":"assistant","parts":[{"text":"continue"},` + result + `]}`, "call-a",
		},
		{
			"result follows separate user text",
			`{"role":"model","parts":[` +
				call + `]},{"role":"user","parts":[{"text":"continue"}]},{"parts":[` + result + `]}`,
			"call-a",
		},
		{"mixed model turn", `{"role":"model","parts":[` + call + `,` + result + `,{"text":"continue"}]}`, "call-a"},
		{
			"generated pair", `{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{"n":2}}}]},` +
				(`{"role":"model","parts":[{"functionResponse":{"name":"lookup","response":{"result":"one"}}},{` +
					`"text":"continue"}]}`),
			"toolu_gemini_0000000000000001",
		},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
					body := []byte(`{"contents":[` + user + tc.contents + `]}`)
					out, err := sdktranslator.TranslateRequestChecked(
						t.Context(), sdktranslator.FormatGemini, sdktranslator.FormatClaude, "claude-sonnet-4-6", body,
						stream,
					)
					if err != nil {
						t.Fatal(err)
					}
					messages := gjson.GetBytes(out, "messages")
					for path, want := range map[string]string{
						"#": "3", "0.role": "user", "0.content.0.text": "check", "1.role": "assistant",
						"1.content.#":      "1",
						"1.content.0.type": "tool_use", "1.content.0.id": tc.wantID, "1.content.0.input.n": "2",
						"2.role": "user", "2.content.#": "2", "2.content.0.type": "tool_result",
						"2.content.0.tool_use_id": tc.wantID, "2.content.0.content": "one",
						"2.content.1.text": "continue",
					} {
						if got := messages.Get(path).String(); got != want {
							t.Errorf("%s = %q, want %q: %s", path, got, want, messages.Raw)
						}
					}
				},
			)
		}
	}
}
