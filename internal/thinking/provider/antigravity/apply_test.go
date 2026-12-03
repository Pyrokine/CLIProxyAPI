package antigravity

import (
	"testing"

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
