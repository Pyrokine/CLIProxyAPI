package thinking_test

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking/provider/codex"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking/provider/gemini"
	"github.com/tidwall/gjson"
)

func TestCPAProtocolThinkingNullAndAliases(t *testing.T) {
	for _, tc := range []struct {
		provider, payload, expected string
	}{
		{"codex", `{"reasoning":{"effort":null}}`, ""},
		{"codex", `{"reasoning":{"effort":" AUTO "}}`, "auto"},
		{"claude", `{"thinking":{"type":"enabled","budget_tokens":null},"output_config":{"effort":"high"}}`, "high"},
		{
			"gemini", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":null,` +
				`"thinkingBudget":4096}},"generation_config":{"thinkingConfig":{"thinking_level":"NONE"}}}`, "none",
		},
		{"antigravity", `{"request":{"generation_config":{"thinking_config":{"thinking_level":"AUTO"}}}}`, "auto"},
		{
			"interactions", `{"generation_config":{"thinking_level":null},"generationConfig":` +
				`{"thinkingConfig":{"thinking_budget":"0"}}}`, "none",
		},
	} {
		if got := thinking.ExtractTranslatedReasoningEffort([]byte(tc.payload), tc.provider); got != tc.expected {
			t.Errorf("%s %s: effort = %q, want %q", tc.provider, tc.payload, got, tc.expected)
		}
	}
}

func TestCPAProtocolNoThinkingKeepsOtherSettings(t *testing.T) {
	for _, tc := range []struct {
		format, body, want string
	}{
		{"codex", `{"reasoning":{"effort":null,"summary":"auto"}}`, `{"reasoning":{"summary":"auto"}}`},
		{
			"gemini", `{"generation_config":{"thinkingConfig":null,"temperature":0.2},` +
				`"generationConfig":{"thinking_config":null,"topP":0.5}}`, `{"generation_config":` +
				`{"temperature":0.2},"generationConfig":{"topP":0.5}}`,
		},
	} {
		model := &registry.ModelInfo{ID: "fixture", Type: tc.format}
		out, err := thinking.ApplyThinkingWithModelInfoAndSummary(
			[]byte(tc.body),
			nil,
			"fixture",
			tc.format,
			tc.format,
			tc.format,
			model,
			thinking.SummaryConfig{},
		)
		if err != nil || string(out) != tc.want {
			t.Errorf("%s: got %s, error %v, want %s", tc.format, out, err, tc.want)
		}
	}
}

func TestCPAProtocolGeminiSummaryAliasNormalizesOnlySummaryField(t *testing.T) {
	body := []byte(`{"request":{"generation_config":{"topP":0.5,"thinkingConfig":{"include_thoughts":false}}}}`)
	config := thinking.ExtractSummaryConfig(body, "antigravity")
	if config.Mode != thinking.SummaryDisabled {
		t.Fatalf("summary mode = %v", config.Mode)
	}
	out := gjson.ParseBytes(thinking.ApplySummaryConfig(body, "antigravity", config))
	if out.Get("request.generationConfig.thinkingConfig.includeThoughts").Type != gjson.False ||
		out.Get("request.generation_config.thinkingConfig").
			Exists() ||
		out.Get("request.generation_config.topP").Float() != 0.5 {
		t.Fatalf("unexpected summary fields: %s", out.Raw)
	}
}
