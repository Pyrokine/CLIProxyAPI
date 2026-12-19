package executor

import (
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/tidwall/gjson"
)

func TestPayloadCodexToolNumbersByRoute(t *testing.T) {
	cfg := &config.Config{}
	cfg.Client.Codex.ExtraUserAgents = []string{"test-editor"}
	const body = `{"tools":[{"type":"function","name":"exec_command",` +
		`"parameters":{"properties":{"timeout_ms":{"type":"number"}}}}]}`
	for _, tc := range []struct{ target, model, format, product, want string }{
		{"copilot", "gpt-6-astra", "openai-response", "test-editor/1.0", "number"},
		{"copilot", "copilot/o3-mini(high)", "openai-response", "test-editor/1.0", "number"},
		{"copilot", "grok-4.7", "openai-response", "test-editor/1.0", "integer"},
		{"copilot", "mai-code-2", "openai-response", "test-editor/1.0", "integer"},
		{"copilot", "gpt-6-astra", "openai", "test-editor/1.0", "integer"},
		{"codex", "gpt-6-astra", "openai-response", "test-editor/1.0", "number"},
		{"other", "gpt-6-astra", "openai-response", "other-editor/1.0", "number"},
	} {
		headers := http.Header{"User-Agent": {tc.product}}
		out := applyPayloadConfigWithRequest(
			cfg, tc.model, tc.format, "openai-response", "", []byte(body), nil, "", "", headers, tc.target,
		)
		if got := gjson.GetBytes(out, "tools.0.parameters.properties.timeout_ms.type").String(); got != tc.want {
			t.Errorf("%+v: type = %q", tc, got)
		}
	}
}
