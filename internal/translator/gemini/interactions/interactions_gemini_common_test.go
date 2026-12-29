package interactions

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestGeminiInteractionsStartWithoutState(t *testing.T) {
	frames := sdktranslator.TranslateStream(
		t.Context(), sdktranslator.FormatGemini, sdktranslator.FormatInteractions, "fixture",
		nil, nil, []byte(`{"responseId":" ","response_id":"source"}`), nil,
	)
	if len(frames) != 2 || !bytes.Contains(frames[0], []byte(`"id":"source"`)) ||
		!bytes.Contains(frames[1], []byte(`"interaction_id":"source"`)) {
		t.Fatalf("unexpected initial events: %q", frames)
	}
}

func TestGeminiInteractionsResponseIdentityAndStatus(t *testing.T) {
	for _, tc := range []struct{ reason, parts, status string }{
		{"STOP", `[{"text":"answer"}]`, "completed"},
		{
			"STOP", `[{"functionCall":null,"function_call":{"name":"lookup","args":{"n":9007199254740993}}}]`,
			"requires_action",
		},
		{"MAX_TOKENS", `[{"functionCall":{"name":"lookup","args":{}}}]`, "incomplete"},
		{"IMAGE_PROHIBITED_CONTENT", `[{"functionCall":{"name":"lookup","args":{}}}]`, "failed"},
		{"STOP", `[{"functionCall":{"args":{"n":1}}}]`, "completed"},
	} {
		for _, wrapped := range []bool{false, true} {
			t.Run(
				tc.reason+tc.status+fmt.Sprint(wrapped), func(t *testing.T) {
					body := fmt.Sprintf(
						`{"response_id":"upstream-owned",`+
							`"candidates":[{"content":{"parts":%s}},{"finish_reason":%q}],`+
							`"usageMetadata":null,"usage_metadata":{"prompt_token_count":3,`+
							`"candidates_token_count":2,"total_token_count":5}}`,
						tc.parts, tc.reason,
					)
					if wrapped {
						body = `{"response":` + body + `}`
					}
					out := convertGeminiResponseToInteractionsNonStreamDirect("fixture", nil, nil, []byte(body))
					if gjson.GetBytes(out, "id").Str != "upstream-owned" || gjson.GetBytes(
						out, "status",
					).Str != tc.status {
						t.Fatalf("nonstream: %s", out)
					}
					var state any
					frames := convertGeminiResponseToInteractionsStream(
						t.Context(), "fixture", nil, nil, []byte(body), &state,
					)
					stream := string(bytes.Join(frames, nil))
					if !strings.Contains(stream, `"id":"upstream-owned"`) || !strings.Contains(
						stream, `"status":"`+tc.status+`"`,
					) || !strings.Contains(stream, `"total_tokens":5`) {
						t.Fatalf("stream: %s", stream)
					}
					if again := convertGeminiResponseToInteractionsStream(
						t.Context(), "fixture", nil, nil, []byte(body), &state,
					); len(again) != 0 {
						t.Fatalf("duplicate completion: %q", again)
					}
				},
			)
		}
	}
}

func TestGeminiInteractionsUsageTypedAliases(t *testing.T) {
	for _, tc := range []struct {
		name, counts         string
		input, output, total int64
	}{
		{
			"null-canonical",
			`"promptTokenCount":null,"prompt_token_count":7,` +
				`"candidatesTokenCount":null,"candidates_token_count":3,` +
				`"totalTokenCount":null,"total_token_count":10`,
			7, 3, 10,
		},
		{
			"canonical-zero",
			`"promptTokenCount":0,"prompt_token_count":7,` +
				`"candidatesTokenCount":3,"candidates_token_count":9,` +
				`"totalTokenCount":3,"total_token_count":10`,
			0, 3, 3,
		},
		{
			"exact-exponent",
			`"promptTokenCount":null,"prompt_token_count":9007199254740993e0,` +
				`"candidatesTokenCount":null,"candidates_token_count":3,` +
				`"totalTokenCount":null,"total_token_count":9007199254740996e0`,
			9007199254740993, 3, 9007199254740996,
		},
	} {
		for _, wrapped := range []bool{false, true} {
			t.Run(
				tc.name+fmt.Sprint(wrapped), func(t *testing.T) {
					body := `{"response_id":"fixture","candidates":[{"finish_reason":"STOP",` +
						`"content":{"parts":[{"text":"ok"}]}}],"usage_metadata":{` + tc.counts +
						`,"thoughtsTokenCount":null,"thoughts_token_count":2,` +
						`"cachedContentTokenCount":null,"cached_content_token_count":4,` +
						`"vendor":{"keep":9007199254740993}}}`
					if wrapped {
						body = `{"response":` + body + `}`
					}
					out := sdktranslator.TranslateNonStream(
						t.Context(), sdktranslator.FormatGemini, sdktranslator.FormatInteractions, "fixture", nil, nil,
						[]byte(body), nil,
					)
					for key, want := range map[string]int64{
						"input_tokens": tc.input, "output_tokens": tc.output, "total_tokens": tc.total,
						"reasoning_tokens": 2, "cached_tokens": 4,
					} {
						if got := gjson.GetBytes(out, "usage."+key).Raw; got != fmt.Sprint(want) {
							t.Errorf("nonstream usage.%s=%s, want %d; output=%s", key, got, want, out)
						}
					}
					var state any
					frames := sdktranslator.TranslateStream(
						t.Context(), sdktranslator.FormatGemini, sdktranslator.FormatInteractions, "fixture", nil, nil,
						[]byte(body), &state,
					)
					stream := bytes.Join(frames, nil)
					for key, want := range map[string]int64{
						"total_input_tokens": tc.input, "total_output_tokens": tc.output, "total_tokens": tc.total,
						"total_thought_tokens": 2, "total_cached_tokens": 4,
					} {
						if !bytes.Contains(stream, []byte(fmt.Sprintf(`"%s":%d`, key, want))) {
							t.Errorf("stream usage.%s missing value %d; output=%s", key, want, stream)
						}
					}
				},
			)
		}
	}
}

func TestGeminiInteractionsUsageAndDoneCannotCompletePlaceholder(t *testing.T) {
	for _, reason := range []string{`0`, `null`, `{}`, `"CONTINUATION"`, `"FINISH_REASON_UNSPECIFIED"`} {
		var state any
		body := []byte(`{"candidates":[{"finishReason":` + reason + `,"content":{"parts":[{"text":"partial"}]}}],` +
			`"usage_metadata":{"candidates_token_count":3}}`)
		frames := convertGeminiResponseToInteractionsStream(t.Context(), "fixture", nil, nil, body, &state)
		frames = append(
			frames,
			convertGeminiResponseToInteractionsStream(t.Context(), "fixture", nil, nil, []byte("[DONE]"), &state)...,
		)
		if bytes.Contains(bytes.Join(frames, nil), []byte("event: interaction.completed")) {
			t.Fatalf("placeholder completed: %q", frames)
		}
	}
}

func TestGeminiInteractionsStringifiedResultsKeepScalarText(t *testing.T) {
	for _, raw := range []string{`"[1]"`, `"true"`, `"null"`, `"42"`} {
		out := interactionsFunctionResponseStepToGeminiPart(gjson.Parse(`{"result":` + raw + `}`))
		if gjson.GetBytes(out, "functionResponse.response.result").Str != gjson.Parse(raw).Str {
			t.Fatalf("stringified value changed: %s", out)
		}
	}
	out := interactionsFunctionResponseStepToGeminiPart(gjson.Parse(`{"result":"{\"n\":9007199254740993}"}`))
	if gjson.GetBytes(out, "functionResponse.response.n").Raw != "9007199254740993" {
		t.Fatalf("stringified object lost: %s", out)
	}
}
