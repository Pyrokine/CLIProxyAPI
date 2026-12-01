package test

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking/provider/antigravity"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestSummaryIntentTranslation(t *testing.T) {
	tests := []struct {
		name       string
		from       sdktranslator.Format
		to         sdktranslator.Format
		body       string
		path       string
		want       string
		wantExists bool
	}{
		{
			name: "Chat effort enables Gemini summary",
			from: sdktranslator.FormatOpenAI,
			to:   sdktranslator.FormatGemini,
			body: `{"model":"gemini-mixed-model","reasoning_effort":"high","messages":` +
				`[{"role":"user","content":` +
				`"hi"}]}`,
			path:       "generationConfig.thinkingConfig.includeThoughts",
			want:       "true",
			wantExists: true,
		},
		{
			name: "Chat effort leaves Claude display unspecified",
			from: sdktranslator.FormatOpenAI,
			to:   sdktranslator.FormatClaude,
			body: `{"model":"claude-sonnet-5","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`,
			path: "thinking.display",
		},
		{
			name: "Chat explicit summary enables Claude display",
			from: sdktranslator.FormatOpenAI,
			to:   sdktranslator.FormatClaude,
			body: `{"model":"claude-sonnet-5","reasoning_effort":"high","reasoning":{"summary":"auto"},"` +
				`messages":[{"role":"user","content":"hi"}]}`,
			path:       "thinking.display",
			want:       "summarized",
			wantExists: true,
		},
		{
			name: "Responses effort leaves Gemini summary absent",
			from: sdktranslator.FormatOpenAIResponse,
			to:   sdktranslator.FormatGemini,
			body: `{"model":"gemini-mixed-model","reasoning":{"effort":"high"},"input":"hi"}`,
			path: "generationConfig.thinkingConfig.includeThoughts",
		},
		{
			name: "Responses summary enables Gemini summary",
			from: sdktranslator.FormatOpenAIResponse,
			to:   sdktranslator.FormatGemini,
			body: `{"model":"gemini-mixed-model","reasoning":{"effort":"high","summary":` +
				`"detailed"},"input":` +
				`"hi"}`,
			path:       "generationConfig.thinkingConfig.includeThoughts",
			want:       "true",
			wantExists: true,
		},
		{
			name: "Claude omitted display disables Gemini summary",
			from: sdktranslator.FormatClaude,
			to:   sdktranslator.FormatGemini,
			body: `{"model":"gemini-mixed-model","thinking":{"type":"adaptive","display":` +
				`"omitted"},"output_config":{"effort":"high"},"messages":[{"role":"user` +
				`","content":"hi"}]}`,
			path:       "generationConfig.thinkingConfig.includeThoughts",
			want:       "false",
			wantExists: true,
		},
		{
			name: "Interactions effort leaves Antigravity summary absent",
			from: sdktranslator.FormatInteractions,
			to:   sdktranslator.FormatAntigravity,
			body: `{"model":"antigravity-budget-model","reasoning":{"effort":"high"},"input":"hi"}`,
			path: "request.generationConfig.thinkingConfig.includeThoughts",
		},
		{
			name: "Interactions summary enables Antigravity summary",
			from: sdktranslator.FormatInteractions,
			to:   sdktranslator.FormatAntigravity,
			body: `{"model":"antigravity-budget-model","reasoning":{"effort":"high",` +
				`"summary":"auto"},"input":` +
				`"hi"}`,
			path:       "request.generationConfig.thinkingConfig.includeThoughts",
			want:       "true",
			wantExists: true,
		},
		{
			name: "Gemini effort leaves Codex summary absent",
			from: sdktranslator.FormatGemini,
			to:   sdktranslator.FormatCodex,
			body: `{"model":"level-model","generationConfig":{"thinkingConfig":{"thinking` +
				`Level":"high"}},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			path: "reasoning.summary",
		},
		{
			name: "Gemini summary enables Codex summary",
			from: sdktranslator.FormatGemini,
			to:   sdktranslator.FormatCodex,
			body: `{"model":"level-model","generationConfig":{"thinkingConfig":{"thinking` +
				`Level":"high","includeThoughts":true}},"contents":[{"role":"user","par` +
				`ts":[{"text":"hi"}]}]}`,
			path:       "reasoning.summary",
			want:       "auto",
			wantExists: true,
		},
	}

	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				out := sdktranslator.TranslateRequest(test.from, test.to, "", []byte(test.body), true)
				result := gjson.GetBytes(out, test.path)
				if result.Exists() != test.wantExists {
					t.Fatalf(
						"%s exists = %v, want %v; body=%s",
						test.path,
						result.Exists(),
						test.wantExists,
						out,
					)
				}
				if test.wantExists && result.String() != test.want {
					t.Fatalf("%s = %q, want %q; body=%s", test.path, result.String(), test.want, out)
				}
			},
		)
	}
}

func TestInvalidInteractionsSummaryDoesNotWriteTargetControl(t *testing.T) {
	body := []byte(`{"model":"model","generation_config":{"thinking_summaries":"banana"},"input":"hi"}`)
	for _, test := range []struct {
		name string
		to   sdktranslator.Format
		path string
	}{
		{name: "Gemini", to: sdktranslator.FormatGemini, path: "generationConfig.thinkingConfig.includeThoughts"},
		{
			name: "Antigravity", to: sdktranslator.FormatAntigravity,
			path: "request.generationConfig.thinkingConfig.includeThoughts",
		},
		{name: "Codex", to: sdktranslator.FormatCodex, path: "reasoning.summary"},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				out := sdktranslator.TranslateRequest(
					sdktranslator.FormatInteractions,
					test.to,
					"model",
					body,
					false,
				)
				if result := gjson.GetBytes(out, test.path); result.Exists() {
					t.Fatalf("invalid Interactions summary wrote %s=%s; body=%s", test.path, result.Raw, out)
				}
			},
		)
	}
}

func TestSummaryIntentAtExecutorPreparation(t *testing.T) {
	const model = "summary-capability-fixture"
	reg := registry.GetGlobalRegistry()
	for provider, modelInfo := range map[string]*registry.ModelInfo{
		"claude": {ID: model, Type: "claude", Thinking: &registry.ThinkingSupport{Min: 1024, Max: 16384}},
		"gemini": {
			ID: model, Type: "gemini",
			Thinking: &registry.ThinkingSupport{Levels: []string{"low", "high"}},
		},
		"antigravity": {ID: model, Type: "antigravity", Thinking: &registry.ThinkingSupport{Min: 128, Max: 16384}},
	} {
		id := t.Name() + "/" + provider
		reg.RegisterClient(id, provider, []*registry.ModelInfo{modelInfo})
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}
	const nativeHistory = `[{"role":"assistant","content":[{"type":"thinking",` +
		`"thinking":"","signature":"opaque-fixture"}]},{"role":"user","content":"continue"}]`
	const summaryDisabled = `{"input":"fixture","reasoning":{"summary":null}}`
	const antigravityThinking = "request.generationConfig.thinkingConfig."
	for _, tc := range []struct {
		name, from, to, source string
		fields                 map[string]string
	}{
		{
			"Claude summary without effort", "openai-response", "claude",
			`{"input":"fixture","reasoning":{"summary":"auto"}}`,
			map[string]string{
				"thinking.type": `"enabled"`, "thinking.budget_tokens": "1024",
				"thinking.display": `"summarized"`,
			},
		},
		{
			"Claude disabled summary leaves thinking absent", "openai-response", "claude", summaryDisabled,
			map[string]string{"thinking": ""},
		},
		{
			"Gemini summary can be explicitly disabled", "openai-response", "gemini", summaryDisabled,
			map[string]string{"generationConfig.thinkingConfig.includeThoughts": "false"},
		},
		{
			"Antigravity native budget keeps summary absent", "antigravity", "antigravity",
			`{"request":{"generationConfig":{"thinkingConfig":{"thinkingBudget":8192}},` +
				`"contents":[{"role":"user","parts":[{"text":"fixture"}]}]}}`,
			map[string]string{
				antigravityThinking + "thinkingBudget": "8192", antigravityThinking + "includeThoughts": "",
			},
		},
		{
			"Claude omission preserves original signature history", "claude", "claude",
			`{"model":"` +
				model + `","thinking":{"type":"enabled","budget_tokens":1024},"messages":` + nativeHistory + `}`,
			map[string]string{"thinking.display": "", "messages": nativeHistory},
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				source := []byte(tc.source)
				out, err := sdktranslator.TranslateRequestChecked(
					t.Context(), sdktranslator.FromString(tc.from),
					sdktranslator.FromString(tc.to), model, source, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				out, err = helps.ApplyThinkingWithSourcePayload(out, source, source, model, tc.from, tc.to, tc.to)
				if err != nil {
					t.Fatal(err)
				}
				for path, want := range tc.fields {
					if got := gjson.GetBytes(out, path).Raw; got != want {
						t.Errorf("%s = %s, want %s; request=%s", path, got, want, out)
					}
				}
			},
		)
	}
}
