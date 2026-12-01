package thinking_test

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking/provider/antigravity"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking/provider/claude"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking/provider/gemini"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking/provider/openai"
	"github.com/tidwall/gjson"
)

func TestApplyThinkingWithModelInfoAndSummaryUsesProviderVisibility(t *testing.T) {
	modelInfo := &registry.ModelInfo{
		ID:       "private-openai",
		Type:     "openai-compatibility",
		Thinking: &registry.ThinkingSupport{Levels: []string{"high", "max"}},
	}
	sourceBody := []byte(`{"model":"private-openai","reasoning":{"summary":"auto"},"input":"hi"}`)

	tests := []struct {
		name        string
		provider    string
		wantExclude bool
	}{
		{name: "OpenAI has no visibility field", provider: "openai"},
		{name: "OpenRouter uses reasoning exclude", provider: "prod-openrouter", wantExclude: true},
	}
	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				out, err := thinking.ApplyThinkingWithModelInfoAndSummary(
					[]byte(`{"model":"private-openai","messages":[{"role":"user","content":"hi"}]}`),
					sourceBody,
					"private-openai",
					"openai-response",
					"openai",
					test.provider,
					modelInfo,
					thinking.SummaryConfig{Mode: thinking.SummaryEnabled, Detail: "auto"},
				)
				if err != nil {
					t.Fatalf("ApplyThinkingWithModelInfoAndSummary() error = %v; body=%s", err, out)
				}
				if gjson.GetBytes(out, "reasoning_effort").Exists() {
					t.Fatalf("summary visibility invented reasoning_effort: %s", out)
				}
				exclude := gjson.GetBytes(out, "reasoning.exclude")
				if exclude.Exists() != test.wantExclude {
					t.Fatalf(
						"reasoning.exclude exists = %v, want %v; body=%s",
						exclude.Exists(),
						test.wantExclude,
						out,
					)
				}
				if test.wantExclude && exclude.Bool() {
					t.Fatalf("OpenRouter summary visibility remained excluded: %s", out)
				}
			},
		)
	}
}

func TestApplyThinkingWithSummaryKeepsOpenAIChatSuffixNone(t *testing.T) {
	out, err := thinking.ApplyThinkingWithSummary(
		[]byte(`{"model":"private-openai","messages":[{"role":"user","content":"hi"}]}`),
		"private-openai(none)",
		"openai-response",
		"openai",
		"openai",
		thinking.SummaryConfig{Mode: thinking.SummaryEnabled, Detail: "auto"},
	)
	if err != nil {
		t.Fatalf("ApplyThinkingWithSummary() error = %v; body=%s", err, out)
	}
	if got := gjson.GetBytes(out, "reasoning_effort").String(); got != "none" {
		t.Fatalf("reasoning_effort = %q, want none; body=%s", got, out)
	}
}

func TestApplyThinkingWithModelInfoAndSummaryDropsRemovedClaudeSummaryActivation(t *testing.T) {
	modelInfo := &registry.ModelInfo{
		ID:       "private-manual-claude",
		Type:     "claude",
		Thinking: &registry.ThinkingSupport{Min: 1024, Max: 16000},
	}
	out, err := thinking.ApplyThinkingWithModelInfoAndSummary(
		[]byte(`{"model":"private-manual-claude","max_tokens":32000,"thinking":{"type":"adaptive"}}`),
		[]byte(`{"reasoning":{"summary":"auto"}}`),
		"private-manual-claude",
		"openai-response",
		"claude",
		"claude",
		modelInfo,
		thinking.SummaryConfig{},
	)
	if err != nil {
		t.Fatalf("ApplyThinkingWithModelInfoAndSummary() error = %v", err)
	}
	if gjson.GetBytes(out, "thinking").Exists() {
		t.Fatalf("removed summary retained globally inferred adaptive thinking: %s", out)
	}
}

func TestApplyThinkingWithModelInfoAndSummaryFullyDisabledGeminiStaysDisabled(t *testing.T) {
	modelInfo := &registry.ModelInfo{
		ID:   "private-gemini",
		Type: "gemini",
		Thinking: &registry.ThinkingSupport{
			Levels:      []string{"none", "low", "high"},
			ZeroAllowed: true,
		},
	}

	tests := []struct {
		name       string
		body       string
		toFormat   string
		provider   string
		configPath string
	}{
		{
			name:       "Gemini",
			body:       `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"high","includeThoughts":true}}}`,
			toFormat:   "gemini",
			provider:   "gemini",
			configPath: "generationConfig.thinkingConfig",
		},
		{
			name: "Antigravity",
			body: `{"request":{"generationConfig":{"thinkingConfig":{"thinkingLevel":` +
				`"high","includeThoughts":` +
				`true}}}}`,
			toFormat:   "antigravity",
			provider:   "antigravity",
			configPath: "request.generationConfig.thinkingConfig",
		},
	}
	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				out, err := thinking.ApplyThinkingWithModelInfoAndSummary(
					[]byte(test.body),
					[]byte(`{"reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`),
					"private-gemini",
					"openai",
					test.toFormat,
					test.provider,
					modelInfo,
					thinking.SummaryConfig{Mode: thinking.SummaryDisabled},
				)
				if err != nil {
					t.Fatalf("ApplyThinkingWithModelInfoAndSummary() error = %v; body=%s", err, out)
				}
				if gjson.GetBytes(out, test.configPath).Exists() {
					t.Fatalf("fully disabled thinking config was recreated: %s", out)
				}
			},
		)
	}
}

func TestClaudeCatalogDisableTypeKeepsPermittedEffort(t *testing.T) {
	info := registry.LookupModelInfo("claude-sonnet-5-5", "claude")
	if info == nil || info.Thinking == nil || info.Thinking.DisableType != "between_tools" {
		t.Fatal("Claude catalog lacks between_tools")
	}
	body := []byte(
		(`{"thinking":{"type":"disabled","display":"updates","block_binding":{"mode":"strict"}},"output_config":{` +
			`"effort":"high"}}`),
	)
	out, err := thinking.ApplyThinkingWithModelInfoAndSummary(
		body, body, info.ID, "claude", "claude", "claude", info, thinking.SummaryConfig{},
	)
	if err != nil || gjson.GetBytes(out, "thinking.type").String() != "between_tools" || gjson.GetBytes(
		out, "output_config.effort",
	).String() != "high" || gjson.GetBytes(out, "thinking.display").Exists() || gjson.GetBytes(
		out, "thinking.block_binding",
	).Exists() {
		t.Fatalf("invalid disabled thinking: %s, %v", out, err)
	}
}

func TestManualClaudeBudgetClosesThinkingWhenLimitCannotFit(t *testing.T) {
	info := registry.LookupModelInfo("claude-haiku-4-5-20251001", "claude")
	if info == nil {
		t.Fatal("Claude catalog lacks manual model")
	}
	body := []byte(`{"max_tokens":1024,"thinking":{"type":"enabled","budget_tokens":1024,"display":"updates"}}`)
	out, err := thinking.ApplyThinkingWithModelInfoAndSummary(
		body, body, info.ID, "claude", "claude", "claude", info, thinking.ExtractSummaryConfig(body, "claude"),
	)
	if err != nil || gjson.GetBytes(out, "thinking.type").String() != "disabled" || gjson.GetBytes(
		out, "thinking.budget_tokens",
	).Exists() || gjson.GetBytes(out, "thinking.display").Exists() {
		t.Fatalf("invalid low output budget: %s, %v", out, err)
	}
}

func TestAntigravityNormalizesThinkingAliasAndHonorsOutputLimit(t *testing.T) {
	flash := registry.LookupModelInfo("gemini-3.8-flash-high", "antigravity")
	manual := &registry.ModelInfo{
		ID: "claude-contract-model", Type: "antigravity",
		Thinking: &registry.ThinkingSupport{Min: 1024, Max: 8192, ZeroAllowed: true},
	}
	for _, tt := range []struct {
		name, config, level string
		info                *registry.ModelInfo
		include             bool
	}{
		{"snake only", `"thinking_config":{"thinking_level":"HIGH","includeThoughts":false}`, "high", flash, false},
		{
			"canonical effort",
			(`"thinkingConfig":{"thinkingLevel":"low"},"thinking_config":{"thinking_level":"HIGH",` +
				`"include_thoughts":true}`),
			"low", flash, true,
		},
		{
			"output cap", `"maxOutputTokens":1024,"thinking_config":{"thinking_budget":2048,"include_thoughts":true}`,
			"", manual, false,
		},
		{"explicit zero", `"thinking_config":{"thinking_budget":0,"include_thoughts":true}`, "", manual, false},
	} {
		t.Run(
			tt.name, func(t *testing.T) {
				if tt.info == nil {
					t.Fatal("missing known model")
				}
				body := []byte(`{"request":{"generationConfig":{` + tt.config + `}}}`)
				out, err := thinking.ApplyThinkingWithModelInfoAndSummary(
					body, body, tt.info.ID, "antigravity", "antigravity", "antigravity", tt.info,
					thinking.ExtractSummaryConfig(body, "antigravity"),
				)
				got := gjson.GetBytes(out, thinking.GeminiCLIPrefix)
				if err != nil || gjson.GetBytes(out, "request.generationConfig.thinking_config").Exists() ||
					(tt.level == "" &&
						got.Exists()) || (tt.level != "" && (got.Get("thinkingLevel").String() != tt.level ||
					!got.Get("includeThoughts").IsBool() || got.Get("includeThoughts").Bool() != tt.include)) {
					t.Fatalf("invalid thinking configuration: %s, err=%v", out, err)
				}
				limit := "request.generationConfig.maxOutputTokens"
				if gjson.GetBytes(out, limit).Raw != gjson.GetBytes(body, limit).Raw {
					t.Fatalf("changed explicit model output limit: %s", out)
				}
			},
		)
	}
}

func TestAntigravityFlashHighUsesExactCatalogLevels(t *testing.T) {
	for _, model := range []string{"gemini-3.7-flash-high", "gemini-3.8-flash-high"} {
		t.Run(
			model, func(t *testing.T) {
				info := registry.LookupModelInfo(model, "antigravity")
				if info == nil || info.Thinking == nil {
					t.Fatal("Antigravity catalog lacks selected model")
				}
				high := []byte(
					(`{"request":{"generationConfig":{"thinkingConfig":{"thinking_level":"HIGH",` +
						`"include_thoughts":true}}}}`),
				)
				out, err := thinking.ApplyThinkingWithModelInfoAndSummary(
					high, high, model, "antigravity", "antigravity", "antigravity", info,
					thinking.ExtractSummaryConfig(high, "antigravity"),
				)
				if err != nil || gjson.GetBytes(
					out, "request.generationConfig.thinkingConfig.thinkingLevel",
				).String() != "high" || !gjson.GetBytes(
					out, "request.generationConfig.thinkingConfig.includeThoughts",
				).Bool() {
					t.Fatalf("native level invalid: %s, %v", out, err)
				}
				minimal := []byte(`{"request":{"generationConfig":{"thinkingConfig":{"thinkingLevel":"minimal"}}}}`)
				if _, err := thinking.ApplyThinkingWithModelInfoAndSummary(
					minimal, minimal, model, "antigravity", "antigravity", "antigravity", info,
					thinking.SummaryConfig{},
				); err == nil {
					t.Fatal("accepted an unlisted level")
				}
			},
		)
	}
}
