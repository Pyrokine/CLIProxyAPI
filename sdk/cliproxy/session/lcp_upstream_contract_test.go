package session

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestCanonicalGeminiToolsIgnoreCarrierSignatures(t *testing.T) {
	for _, field := range []string{"functionCall", "functionResponse", "function_call", "function_response"} {
		base := `{"` + field + `":{"name":"tool","args":{"thoughtSignature":"argument","number":9007199254740993}}}`
		fingerprint := func(part string) string {
			turns := ExtractCanonicalTurns(
				translator.FormatGemini, []byte(`{"contents":[{"role":"model","parts":[`+part+`]}]}`),
			)
			if len(turns) != 1 || len(turns[0].Parts) != 1 || !strings.HasPrefix(turns[0].Parts[0].Kind, "tool:") {
				t.Fatalf("tool hidden by carrier: %+v", turns)
			}
			return FastTurnFingerprint(turns[0])
		}
		want := fingerprint(base)
		for _, carrier := range []string{
			`"text":"","thoughtSignature":"one","thoughtSignature":"two"`,
			`"text":"","thought_signature":"three"`,
			`"extra_content":{"google":{"thoughtSignature":"four","thought_signature":"five"}}`,
		} {
			if got := fingerprint(strings.TrimSuffix(base, "}") + "," + carrier + "}"); got != want {
				t.Fatalf("%s signature changed fingerprint", field)
			}
		}
		if got := fingerprint(strings.TrimSuffix(base, "}") + `,"extra_content":{"other":"meaning"}}`); got == want {
			t.Fatal("ordinary metadata was discarded")
		}
	}
}

func TestCanonicalGeminiToolAndTextBothSurvive(t *testing.T) {
	turns := ExtractCanonicalTurns(
		translator.FormatGemini,
		[]byte(`{"contents":[{"role":"model","parts":[{"text":"visible","functionCall":{"name":"tool","args":{}}}]}]}`),
	)
	if len(turns) != 1 || len(turns[0].Parts) != 2 || turns[0].Parts[0].Value != "visible" || turns[0].Parts[1].Kind != "tool:function_call" {
		t.Fatalf("text/tool = %+v", turns)
	}
}

func TestCanonicalLargeSystemMasksBeforeSampling(t *testing.T) {
	for _, format := range []translator.Format{
		translator.FormatOpenAI, translator.FormatClaude, translator.FormatOpenAIResponse, translator.FormatGemini,
		translator.FormatInteractions,
	} {
		fingerprint := func(stamp string) (string, int) {
			text := stamp + " " + strings.Repeat("system instruction ", 2000) + " " + stamp
			var body map[string]any
			switch format {
			case translator.FormatOpenAI:
				body = map[string]any{"messages": []any{map[string]any{"role": "system", "content": text}}}
			case translator.FormatClaude:
				body = map[string]any{"system": text}
			case translator.FormatOpenAIResponse:
				body = map[string]any{"instructions": text}
			default:
				body = map[string]any{"system_instruction": map[string]any{"parts": []any{map[string]any{"text": text}}}}
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			turns := ExtractCanonicalTurns(format, raw)
			if len(turns) != 1 || !turns[0].Parts[0].Sampled {
				t.Fatalf("large system = %+v", turns)
			}
			return FastTurnFingerprint(turns[0]), turns[0].Parts[0].OriginalSize
		}
		first, firstSize := fingerprint("2026-01-02T03:04:05Z")
		second, secondSize := fingerprint("2026-01-02T03:04:05.123456+08:00")
		if first != second || firstSize != secondSize {
			t.Fatalf("%s dynamic system identity changed: %d/%d", format, firstSize, secondSize)
		}
	}
}
