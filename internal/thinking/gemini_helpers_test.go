package thinking

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestApplyGeminiFormatsDoNotInventSummaryVisibility(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		config Config
		apply  func([]byte, Config) ([]byte, error)
		path   string
	}{
		{
			name:   "level",
			body:   `{}`,
			config: Config{Mode: ModeLevel, Level: LevelHigh},
			apply: func(body []byte, config Config) ([]byte, error) {
				return ApplyGeminiLevelFormat(body, config, GeminiDirectPrefix)
			},
			path: GeminiDirectPrefix + ".includeThoughts",
		},
		{
			name:   "budget",
			body:   `{}`,
			config: Config{Mode: ModeBudget, Budget: 2048},
			apply: func(body []byte, config Config) ([]byte, error) {
				return ApplyGeminiBudgetFormat(body, config, config.Budget, GeminiCLIPrefix)
			},
			path: GeminiCLIPrefix + ".includeThoughts",
		},
	}

	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				out, err := test.apply([]byte(test.body), test.config)
				if err != nil {
					t.Fatalf("apply error = %v", err)
				}
				if gjson.GetBytes(out, test.path).Exists() {
					t.Fatalf("thinking amount invented summary visibility: %s", out)
				}
			},
		)
	}
}

func TestApplyGeminiFormatsOnlyPreserveBooleanSummary(t *testing.T) {
	for _, value := range []string{`"true"`, `1`, `null`} {
		body := []byte(`{"generationConfig":{"thinkingConfig":{"includeThoughts":` + value + `}}}`)
		out, err := ApplyGeminiLevelFormat(body, Config{Mode: ModeLevel, Level: LevelHigh}, GeminiDirectPrefix)
		if err != nil {
			t.Fatalf("ApplyGeminiLevelFormat() error = %v", err)
		}
		if gjson.GetBytes(out, GeminiDirectPrefix+".includeThoughts").Exists() {
			t.Fatalf("non-boolean includeThoughts %s survived normalization: %s", value, out)
		}
	}
}

func TestApplyGeminiLevelFormatModeNoneZeroDeletesThinkingConfig(t *testing.T) {
	body := []byte(
		`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"high","includeThoughts":true},"temperature":0.2}}`,
	)
	out, err := ApplyGeminiLevelFormat(body, Config{Mode: ModeNone}, GeminiDirectPrefix)
	if err != nil {
		t.Fatalf("ApplyGeminiLevelFormat() error = %v", err)
	}
	if gjson.GetBytes(out, GeminiDirectPrefix).Exists() {
		t.Fatalf("thinkingConfig should be removed: %s", string(out))
	}
	if got := gjson.GetBytes(out, "generationConfig.temperature").Float(); got != 0.2 {
		t.Fatalf("temperature = %v, want 0.2", got)
	}
}

func TestApplyGeminiBudgetFormatModeNoneZeroDeletesThinkingConfig(t *testing.T) {
	body := []byte(
		(`{"request":{"generationConfig":{"thinkingConfig":{"thinkingBudget":` +
			`1024,"includeThoughts":true},"temperature":` +
			`0.2}}}`),
	)
	out, err := ApplyGeminiBudgetFormat(body, Config{Mode: ModeNone}, 0, GeminiCLIPrefix)
	if err != nil {
		t.Fatalf("ApplyGeminiBudgetFormat() error = %v", err)
	}
	if gjson.GetBytes(out, GeminiCLIPrefix).Exists() {
		t.Fatalf("thinkingConfig should be removed: %s", string(out))
	}
	if got := gjson.GetBytes(out, "request.generationConfig.temperature").Float(); got != 0.2 {
		t.Fatalf("temperature = %v, want 0.2", got)
	}
}

func TestGeminiThinkingAliasesKeepExplicitFalseAndSampling(t *testing.T) {
	out, err := ApplyGeminiLevelFormat(
		[]byte(
			`{"request":{"generation_config":{"thinking_config":{"include_thoughts":false,`+
				`"thinking_budget":5},"temperature":0.2},"generationConfig":{"thinking_config":`+
				`{"thinking_level":"low"}}}}`,
		),
		Config{Mode: ModeLevel, Level: LevelHigh},
		GeminiCLIPrefix,
	)
	root := gjson.ParseBytes(out)
	if err != nil || root.Get(GeminiCLIPrefix+".includeThoughts").Type != gjson.False ||
		root.Get(GeminiCLIPrefix+".thinkingLevel").Str != "high" ||
		root.Get("request.generationConfig.temperature").Float() != 0.2 ||
		root.Get("request.generation_config.thinking_config").Exists() ||
		root.Get("request.generationConfig.thinking_config").Exists() {
		t.Fatalf("thinking aliases not normalized: %s, error=%v", out, err)
	}
}

func TestGoogleChatThinkingNullDoesNotHideNumericAlias(t *testing.T) {
	out := ApplyGoogleChatThinkingFallback(
		[]byte(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":null}}}`),
		[]byte(`{"generation_config":{"thinking_config":{"thinking_level":100,"include_thoughts":false}}}`),
		GeminiDirectPrefix,
	)
	if gjson.GetBytes(out, GeminiDirectPrefix+".thinkingLevel").Str != "xhigh" || gjson.GetBytes(
		out, GeminiDirectPrefix+".includeThoughts",
	).Type != gjson.False {
		t.Fatalf("null thinking field hid valid source alias: %s", out)
	}
}
