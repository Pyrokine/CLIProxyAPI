package common_test

import (
	"fmt"
	"testing"

	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/codex/claude"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/codex/gemini"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/codex/interactions"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/codex/openai/chat-completions"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/codex/openai/responses"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/openai/openai/responses"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexServiceTierRegisteredInputs(t *testing.T) {
	for _, source := range []struct {
		format sdktranslator.Format
		body   string
	}{
		{sdktranslator.FormatClaude, `"messages":[{"role":"user","content":"hello"}]`},
		{sdktranslator.FormatGemini, `"contents":[{"role":"user","parts":[{"text":"hello"}]}]`},
		{sdktranslator.FormatInteractions, `"input":"hello"`},
		{sdktranslator.FormatOpenAI, `"messages":[{"role":"user","content":"hello"}]`},
		{sdktranslator.FormatOpenAIResponse, `"input":"hello"`},
	} {
		for _, tc := range []struct{ raw, want string }{
			{`" FAST "`, "priority"}, {`"PRIORITY"`, "priority"}, {`" ULTRAFAST "`, "ultrafast"},
			{`null`, ""}, {`true`, ""}, {`3`, ""}, {`"default"`, ""}, {`"flex"`, ""}, {`"scale"`, ""},
		} {
			t.Run(
				source.format.String()+tc.raw, func(t *testing.T) {
					body := []byte(fmt.Sprintf(`{%s,"service_tier":%s}`, source.body, tc.raw))
					out, err := sdktranslator.TranslateRequestChecked(
						t.Context(), source.format, sdktranslator.FormatCodex, "fixture", body, false,
					)
					if err != nil {
						t.Fatal(err)
					}
					value := gjson.GetBytes(out, "service_tier")
					if value.Str != tc.want || tc.want == "" && value.Exists() {
						t.Fatalf("tier=%s,want %q: %s", value.Raw, tc.want, out)
					}
				},
			)
		}
	}
	for _, tier := range []string{"flex", "scale", "default"} {
		body := []byte(fmt.Sprintf(`{"input":"hello","service_tier":%q}`, tier))
		out, err := sdktranslator.TranslateRequestChecked(
			t.Context(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, "fixture", body, false,
		)
		if err != nil || gjson.GetBytes(out, "service_tier").Str != tier {
			t.Fatalf("standard OpenAI tier changed: %s,%v", out, err)
		}
	}
}
