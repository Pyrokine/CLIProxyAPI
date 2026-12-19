package antigravity

import (
	"fmt"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/tidwall/gjson"
)

func TestAntigravityGenerationAliasesKeepStricterLimitAndSiblings(t *testing.T) {
	body := []byte(
		`{"request":{"generationConfig":{"maxOutputTokens":4096,"temperature":0.2,` +
			`"thinkingConfig":{"thinkingBudget":2000}},"generation_config":{"max_output_tokens":` +
			`1500,"temperature":0.9,"top_p":0.5,"thinking_config":{"include_thoughts":true}}}}`,
	)
	out := NormalizeRequestGenerationConfig(body)
	cfg := gjson.GetBytes(out, "request.generationConfig")
	if cfg.Get("maxOutputTokens").Int() != 1500 || cfg.Get("temperature").Float() != 0.2 ||
		cfg.Get("top_p").Float() != 0.5 ||
		cfg.Get("thinkingConfig.thinkingBudget").Int() != 2000 || !cfg.Get("thinkingConfig.includeThoughts").Bool() ||
		cfg.Get("max_output_tokens").Exists() ||
		cfg.Get("thinking_config").Exists() ||
		gjson.GetBytes(out, "request.generation_config").Exists() {
		t.Fatalf("generation alias normalization changed the effective limit or siblings: %s", out)
	}
}

func TestAntigravityModelAliasesPreserveRemovedThinking(t *testing.T) {
	for _, model := range []string{"claude-opus-4-6", "opus-4-6", "anthropic/opus-4-6"} {
		t.Run(
			model, func(t *testing.T) {
				for _, maximum := range []int{512, 4096} {
					body := []byte(`{"request":{"generationConfig":{"maxOutputTokens":` +
						fmt.Sprint(maximum) + `,"temperature":0.2,` +
						`"thinkingConfig":{"thinkingBudget":2048,"includeThoughts":true}}}}`)
					info := &registry.ModelInfo{
						ID: model, MaxCompletionTokens: 8192,
						Thinking: &registry.ThinkingSupport{Min: 1024, Max: 32768},
					}
					out, err := thinking.ApplyThinkingWithModelInfoAndSummary(
						body, body, model, "antigravity", "antigravity", "antigravity", info,
						thinking.SummaryConfig{Mode: thinking.SummaryEnabled},
					)
					config := gjson.GetBytes(out, "request.generationConfig.thinkingConfig")
					if err != nil || config.Exists() != (maximum == 4096) ||
						gjson.GetBytes(out, "request.generationConfig.maxOutputTokens").Int() != int64(maximum) ||
						gjson.GetBytes(out, "request.generationConfig.temperature").Raw != "0.2" {
						t.Fatalf("maximum=%d, output=%s, err=%v", maximum, out, err)
					}
					if maximum == 4096 &&
						(config.Get("thinkingBudget").Int() != 2048 || !config.Get("includeThoughts").Bool()) {
						t.Fatalf("supported budget or summary changed: %s", out)
					}
				}
			},
		)
	}
}

func TestAntigravityGenerationConfigRequiresObject(t *testing.T) {
	for _, raw := range []string{"null", "[]", "123", `"bad"`} {
		out := NormalizeRequestGenerationConfig([]byte(`{"request":{"generationConfig":` + raw + `}}`))
		if !gjson.GetBytes(out, "request.generationConfig").IsObject() {
			t.Fatalf("non-object generation config retained: %s", out)
		}
	}
	body := []byte(`{"request":{"generationConfig":{"01":9007199254740993,"responseSchema":{"type":"object"}},` +
		`"generation_config":{"1":"keep","top_p":0.8}}}`)
	out := NormalizeRequestGenerationConfig(body)
	if gjson.GetBytes(out, "request.generationConfig.01").Raw != "9007199254740993" || gjson.GetBytes(
		out, "request.generationConfig.1",
	).Str != "keep" || !gjson.GetBytes(out, "request.generationConfig.responseSchema").IsObject() {
		t.Fatalf("config fields lost: %s", out)
	}
}
