package helps

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestGeminiClaudeThinkingRequiresSelectedModelCompatibility(t *testing.T) {
	const model = "test-model"
	payload := []byte(`{"is-compat":true,"contents":[{"role":"user","parts":[{"text":"request"}]},
		{"role":"model","parts":[{"thought":true,"text":"first"},
		{"functionCall":{"id":"a","name":"read","args":{}},"thought_signature":"provided"}]},
		{"role":"user","parts":[{"functionResponse":{"id":"a","name":"read","response":{"ok":true}}}]}]}`)
	for _, compat := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			req := cliproxyexecutor.Request{
				Model: model, Payload: payload, Metadata: map[string]any{
					"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{ID: model, IsCompat: compat},
				},
			}
			baseline, working, err := TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
				t.Context(), nil, &config.Config{}, sdktranslator.FormatGemini, sdktranslator.FormatClaude,
				model, payload, payload, stream, APIKeyModelIsCompat(req), &req,
			)
			if err != nil || string(baseline) != string(working) {
				t.Fatalf("translate pair: err=%v original=%s working=%s", err, baseline, working)
			}
			out, _ := signature.SanitizeClaudeMessagesForClaudeUpstream(working, model, compat)
			blocks := gjson.GetBytes(out, "messages.1.content")
			if (blocks.Get("0.type").Str == "thinking") != compat ||
				compat && (blocks.Get("0.thinking").Str != "first" || blocks.Get("0.signature").Str != "provided") ||
				blocks.Get(
					`#(type=="tool_use").id`,
				).Str != "a" || gjson.GetBytes(out, "messages.2.content.0.tool_use_id").Str != "a" {
				t.Fatalf("compat=%v stream=%v: %s", compat, stream, out)
			}
		}
	}
}
