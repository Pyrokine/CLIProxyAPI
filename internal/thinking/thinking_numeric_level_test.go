package thinking

import (
	"fmt"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGeminiNumericThinkingLevels(t *testing.T) {
	for _, provider := range []string{"gemini", "gemini-cli", "antigravity"} {
		for _, tc := range []struct {
			raw  string
			want Level
		}{
			{`1`, "low"}, {`2`, "medium"}, {`3`, "high"}, {`4`, "minimal"},
			{`5`, "xhigh"}, {`6`, "max"}, {`7`, "xhigh"}, {`100`, "xhigh"},
			{`"3"`, "high"}, {`3.0`, "high"}, {`"1e2"`, "xhigh"},
			{`0`, ""}, {`"0"`, ""}, {`999`, ""}, {`3.00000000000000001`, ""}, {`9223372036854775808`, ""},
		} {
			t.Run(
				provider+tc.raw, func(t *testing.T) {
					body := []byte(fmt.Sprintf(
						`{"generationConfig":{"thinkingConfig":{"thinkingLevel":%s,"thinkingBudget":4096}}}`, tc.raw,
					))
					if provider != "gemini" {
						body = append(append([]byte(`{"request":`), body...), '}')
					}
					got := extractGeminiConfig(body, provider)
					if tc.want == "" {
						if got.Mode != ModeBudget || got.Budget != 4096 {
							t.Fatalf("fallback = %+v", got)
						}
						return
					}
					if got.Mode != ModeLevel || got.Level != tc.want {
						t.Fatalf("level = %+v, want %s", got, tc.want)
					}
				},
			)
		}
	}
	for _, raw := range []string{`3`, `"3"`, `"100"`} {
		got := extractOpenAIConfig([]byte(`{"reasoning_effort":` + raw + `}`))
		if raw == `3` && hasConfig(got) || raw != `3` && string(got.Level) != gjson.Parse(raw).Str {
			t.Fatalf("OpenAI string contract changed: %s -> %+v", raw, got)
		}
	}
}

func TestGeminiThinkingNumericAliasPriority(t *testing.T) {
	for _, tc := range []struct {
		body string
		want Level
	}{
		{`{"generationConfig":{"thinkingConfig":{"thinkingLevel":0,"thinking_level":"3"}}}`, "high"},
		{`{"generationConfig":{"thinkingConfig":{"thinkingLevel":null,"thinking_level":100}}}`, "xhigh"},
		{`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"low","thinking_level":100}}}`, "low"},
		{
			`{"generationConfig":{"thinkingConfig":{"thinkingLevel":99}},` +
				`"generation_config":{"thinking_config":{"thinking_level":2}}}`,
			"medium",
		},
	} {
		if got := extractGeminiConfig([]byte(tc.body), "gemini"); got.Level != tc.want {
			t.Fatalf("%s -> %+v, want %s", tc.body, got, tc.want)
		}
	}
	body := []byte(`{"generationConfig":{"temperature":0.1234567890123456789,` +
		`"thinkingConfig":{"includeThoughts":false}},` +
		`"generation_config":{"top_p":0.8,"temperature":0.9,"thinking_config":{"include_thoughts":true}}}`)
	out, err := ApplyGeminiLevelFormat(body, Config{Mode: ModeLevel, Level: "high"}, GeminiDirectPrefix)
	if err != nil || gjson.GetBytes(out, "generation_config").Exists() || gjson.GetBytes(
		out, "generationConfig.temperature",
	).Raw != "0.1234567890123456789" || gjson.GetBytes(
		out, "generationConfig.top_p",
	).Float() != 0.8 || gjson.GetBytes(out, GeminiDirectPrefix+".includeThoughts").Type != gjson.False {
		t.Fatalf("configuration aliases: %s, %v", out, err)
	}
}

func TestGeminiThinkingKeepsWrappedNativeSchemaPosition(t *testing.T) {
	body := []byte(`{"request":{"generation_config":{"response_schema":{"type":"object"},` +
		`"temperature":0.2,"thinking_config":{"include_thoughts":false}}}}`)
	out, err := ApplyGeminiLevelFormat(body, Config{Mode: ModeLevel, Level: "high"}, GeminiCLIPrefix)
	if err != nil || !gjson.GetBytes(out, "request.generation_config.response_schema").IsObject() || gjson.GetBytes(
		out, "request.generationConfig.response_schema",
	).Exists() || gjson.GetBytes(out, "request.generation_config.temperature").Exists() || gjson.GetBytes(
		out, "request.generationConfig.temperature",
	).Float() != 0.2 {
		t.Fatalf("native schema moved: %s,%v", out, err)
	}
}
