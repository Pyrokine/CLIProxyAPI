package util

import "testing"

func TestEnsureClaudeModelIDPrefix(t *testing.T) {
	//goland:noinspection SpellCheckingInspection
	for _, tc := range []struct{ name, id, want string }{
		{"empty", "", ""},
		{"already has claude prefix", "claude-sonnet-4-6", "claude-sonnet-4-6"},
		{"contains claude mid-string is reversed", "my-claude-custom", "claude-fable-5-dd-motsuc-edualc-ym"},
		{"uppercase Claude prefix is reversed", "Claude-Opus-4", "claude-fable-5-dd-4-supO-edualC"},
		{"gpt model is reversed", "gpt-4o", "claude-fable-5-dd-o4-tpg"},
		{"gemini model is reversed", "gemini-2.5-pro", "claude-fable-5-dd-orp-5.2-inimeg"},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				if got := ensureClaudeModelIDPrefix(tc.id); got != tc.want {
					t.Fatalf("EnsureClaudeModelIDPrefix(%q) = %q, want %q", tc.id, got, tc.want)
				}
			},
		)
	}
}

func TestResolveClaudeModelIDPrefix(t *testing.T) {
	//goland:noinspection SpellCheckingInspection
	for _, tc := range []struct{ name, id, want string }{
		{"empty", "", ""},
		{"plain claude id unchanged", "claude-sonnet-4-6", "claude-sonnet-4-6"},
		{"non encoded id unchanged", "gpt-4o", "gpt-4o"},
		{"encoded gpt model", "claude-fable-5-dd-o4-tpg", "gpt-4o"},
		{"encoded gemini model", "claude-fable-5-dd-orp-5.2-inimeg", "gemini-2.5-pro"},
		{"empty encoded body unchanged", "claude-fable-5-dd-", "claude-fable-5-dd-"},
		{"preserves thinking suffix", "claude-fable-5-dd-o4-tpg(high)", "gpt-4o(high)"},
		{"round trip", ensureClaudeModelIDPrefix("custom-model-x"), "custom-model-x"},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				if got := resolveClaudeModelIDPrefix(tc.id); got != tc.want {
					t.Fatalf("ResolveClaudeModelIDPrefix(%q) = %q, want %q", tc.id, got, tc.want)
				}
			},
		)
	}
}

func TestIsClaudeThinkingModel(t *testing.T) {
	tests := []struct {
		name     string
		model    string
		expected bool
	}{
		// Claude thinking models - should return true
		{"claude-sonnet-4-5-thinking", "claude-sonnet-4-5-thinking", true},
		{"claude-opus-4-5-thinking", "claude-opus-4-5-thinking", true},
		{"claude-opus-4-6-thinking", "claude-opus-4-6-thinking", true},
		{"Claude-Sonnet-Thinking uppercase", "Claude-Sonnet-4-5-Thinking", true},
		{"claude thinking mixed case", "Claude-THINKING-Model", true},

		// Non-thinking Claude models - should return false
		{"claude-sonnet-4-5 (no thinking)", "claude-sonnet-4-5", false},
		{"claude-opus-4-5 (no thinking)", "claude-opus-4-5", false},
		{"claude-3-5-sonnet", "claude-3-5-sonnet-20240620", false},

		// Non-Claude models - should return false
		{"gemini-3-pro-preview", "gemini-3-pro-preview", false},
		{"gemini-thinking model", "gemini-3-pro-thinking", false}, // not Claude
		{"gpt-4o", "gpt-4o", false},
		{"empty string", "", false},

		// Edge cases
		{"thinking without claude", "thinking-model", false},
		{"claude without thinking", "claude-model", false},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := IsClaudeThinkingModel(tt.model)
				if result != tt.expected {
					t.Errorf("IsClaudeThinkingModel(%q) = %v, expected %v", tt.model, result, tt.expected)
				}
			},
		)
	}
}

func TestAnthropicProtocolModelAliases(t *testing.T) {
	for _, model := range []string{
		"fable-5", "opus-4-6", "sonnet-4-6-thinking", "haiku-4-5", "ANTHROPIC/opus-4-6(high)",
		"gateway/anthropic/alias", "provider/opus-4-6",
	} {
		if !IsClaudeModel(model) {
			t.Errorf("Anthropic alias not recognized: %q", model)
		}
	}
	for _, model := range []string{"provider:opus-4-6", "foo(claude)", "gpt-6(high)", "gemini-3-thinking", ""} {
		if IsClaudeModel(model) {
			t.Errorf("unrelated model classified as Claude: %q", model)
		}
	}
	if !IsClaudeThinkingModel("anthropic/sonnet-4-6-thinking(high)") {
		t.Fatal("thinking alias not recognized")
	}
}
