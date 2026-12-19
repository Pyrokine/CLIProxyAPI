package models

import (
	"slices"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
)

func TestCodexClientDeclaredModesAndVersion(t *testing.T) {
	for _, tc := range []struct {
		version string
		budget  int
		want    []string
	}{
		{"0.143.0", 60, []string{"medium"}},
		{"0.176.1", 60, []string{"medium", "ultra"}},
		{"0.177.0", 0, []string{"medium", "ultra"}},
		{"0.177.0", 60, []string{"medium", "ultra", "persistent"}},
	} {
		entry := map[string]any{
			"model_messages": map[string]any{
				"persistent_instructions": "fixture",
				"persistent_turn_budget":  map[string]any{"budget_seconds": tc.budget},
			},
		}
		thinking := &registry.ThinkingSupport{
			Levels: []string{"medium"}, Modes: []string{"persistent", "ultra", "unknown"},
		}
		applyCodexClientThinkingMetadata(entry, thinking, tc.version)
		sanitizeCodexClientReasoningMetadata(entry, tc.version)
		var got []string
		for _, value := range entry["supported_reasoning_levels"].([]any) {
			got = append(got, value.(map[string]any)["effort"].(string))
		}
		if !slices.Equal(got, tc.want) || entry["default_reasoning_level"] != "medium" {
			t.Fatalf("client=%s budget=%d levels=%v entry=%v", tc.version, tc.budget, got, entry)
		}
	}
}

func TestCodexCatalogGrammarRequiresExactNativeRoute(t *testing.T) {
	for _, tc := range []struct {
		providers []string
		output    string
		want      bool
	}{
		{[]string{"codex"}, "text", true},
		{[]string{"codex", "openai"}, "text", false},
		{[]string{"codex"}, "image", false},
		{nil, "text", false},
	} {
		entry := map[string]any{"apply_patch_tool_type": "freeform", "input_modalities": []any{"text"}}
		model := map[string]any{"supportedOutputModalities": []string{tc.output}}
		applyCodexGrammarCapability(
			entry, model, "group/fixture", "pi", func(id string) []string {
				if id != "group/fixture" {
					t.Fatal("used unprefixed route")
				}
				return tc.providers
			},
		)
		if entry["supports_openai_grammar_tools"] != tc.want {
			t.Fatalf("routes=%v output=%s entry=%v", tc.providers, tc.output, entry)
		}
	}
}
