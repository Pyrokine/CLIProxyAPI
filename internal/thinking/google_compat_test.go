package thinking

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/tidwall/gjson"
)

func TestGeminiThinkingFallbackAndCodexUsageUpdate(t *testing.T) {
	if text := GetThinkingText(gjson.Parse(`{"text":"  ","thinking":{"text":"","thinking":"kept"}}`)); text != "kept" {
		t.Fatal(text)
	}
	if level := GeminiThinkingLevel(gjson.Parse(`"THINKING_LEVEL_EXTRA_HIGH"`)); level.Level != "xhigh" {
		t.Fatal(level)
	}
	info := &registry.ModelInfo{
		ID:       "test",
		Type:     "codex",
		Thinking: &registry.ThinkingSupport{Modes: []string{"persistent"}, Levels: []string{"low", "high"}},
	}
	config, err := validateConfig(Config{Mode: ModeLevel, Level: "disabled"}, info, "openai-response", "codex", false)
	if err != nil || config == nil || config.Level != "disabled" {
		t.Fatalf("%+v %v", config, err)
	}
	if effort, updated := ExtractCodexUsageEffort(
		[]byte(`{"reasoning":{"effort":"low"},` +
			`"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`),
	); effort != "disabled" ||
		!updated {
		t.Fatalf("%s %v", effort, updated)
	}
	if effort, updated := ExtractCodexUsageEffort([]byte(`{"reasoning":{"effort":"low"}}`)); effort != "low" ||
		updated {
		t.Fatalf("%s %v", effort, updated)
	}
}
