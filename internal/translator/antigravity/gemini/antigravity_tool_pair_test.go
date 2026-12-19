package gemini

import (
	"bytes"
	"testing"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/tidwall/gjson"
)

func TestAntigravityClaudeMissingToolIDs(t *testing.T) {
	body := []byte(
		`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","id":"toolu_cpa_1"}},` +
			`{"function_call":{"name":"g"}},{"functionCall":{"name":"f"}}]},` +
			`{"role":"user","parts":[{"functionResponse":{"name":"g","id":"known"}},` +
			`{"function_response":{"name":"f"}},{"functionResponse":{"name":"f","id":"toolu_cpa_1"}}]}]}}`,
	)
	if out := translatorcommon.EnsureClaudeToolIDs("gemini-3", body); !bytes.Equal(out, body) {
		t.Fatal("Gemini IDs must remain native")
	}
	out := translatorcommon.EnsureClaudeToolIDs("claude-opus-4-6", body)
	turns := gjson.GetBytes(out, "request.contents")
	generated := turns.Get("0.parts.2.functionCall.id").Str
	if generated == "" || generated == "toolu_cpa_1" || generated != turns.Get("1.parts.1.function_response.id").Str ||
		turns.Get("0.parts.1.function_call.id").Str != "known" ||
		!bytes.Equal(out, translatorcommon.EnsureClaudeToolIDs("claude-opus-4-6", out)) {
		t.Fatal(string(out))
	}
}
