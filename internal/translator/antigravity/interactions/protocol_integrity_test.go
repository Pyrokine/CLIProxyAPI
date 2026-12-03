package interactions

import (
	"strings"
	"testing"

	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestAntigravityInteractionsContinuesOneToolStepAndKeepsTerminalUsage(t *testing.T) {
	var state any
	var args strings.Builder
	var starts, stops, terminal int
	var media string
	for _, frame := range []string{
		`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"lookup_id",` +
			`"name":"lookup","args":{"first":1},"willContinue":true}}]}}]}}`,
		`{"response":{"candidates":[{"content":{"parts":[{"function_call":{"id":"lookup_id",` +
			`"args":"{\"second\":2}","will_continue":false}},{"inline_data":{"mime_type":` +
			`"audio/wav","data":"AAAA"}}]},"finish_reason":"MAX_TOKENS"}],"cpaUsageMetadata":{"totalTokenCount":9}}}`,
		`{"response":{"usageMetadata":{"totalTokenCount":42}}}`,
		`[DONE]`,
	} {
		frames := convertAntigravityResponseToInteractions(t.Context(), "model", nil, nil, []byte(frame), &state)
		if err := sdktranslator.ResponseTranslationError(&state); err != nil {
			t.Fatal(err)
		}
		for _, output := range frames {
			_, data, _ := strings.Cut(string(output), "data: ")
			node := gjson.Parse(strings.TrimSpace(data))
			switch node.Get("event_type").Str {
			case "step.start":
				if node.Get("step.type").Str == "function_call" {
					starts++
					if node.Get("step.call_id").Str != "lookup_id" {
						t.Fatalf("unexpected tool ID: %s", output)
					}
				}
			case "step.delta":
				args.WriteString(node.Get("delta.arguments").Str)
				if node.Get("delta.type").Str == "audio" {
					media = node.Get("delta.mime_type").Str
				}
			case "step.stop":
				if node.Get("index").Int() == 0 {
					stops++
				}
			case "interaction.completed":
				terminal++
				if node.Get("interaction.status").Str != "incomplete" ||
					node.Get("interaction.usage.total_tokens").Int() != 42 {
					t.Fatalf("incomplete status or final usage lost: %s", output)
				}
			}
		}
	}
	if starts != 1 || stops != 1 || terminal != 1 || args.String() != `{"first":1,"second":2}` || media != "audio/wav" {
		t.Fatalf(
			"unexpected step sequence: starts=%d stops=%d completed=%d args=%q media=%q",
			starts,
			stops,
			terminal,
			args.String(),
			media,
		)
	}
}

func TestAntigravityInteractionsNativeToolArguments(t *testing.T) {
	var state any
	var got strings.Builder
	for _, frame := range []string{
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","id":` +
			`"lookup_id","partialArgs":[{"jsonPath":"$.q","stringValue":"north ",` +
			`"willContinue":true}],"willContinue":true}}]}}]}`,
		`{"candidates":[{"content":{"parts":[{"function_call":{"id":"lookup_id","partial_args":` +
			`[{"jsonPath":"$.q","stringValue":"gate"}],"will_continue":false}}]},"finishReason":"STOP"}]}`,
	} {
		for _, output := range convertAntigravityResponseToInteractions(
			t.Context(),
			"model", nil, nil, []byte(frame), &state,
		) {
			_, data, _ := strings.Cut(string(output), "data: ")
			got.WriteString(gjson.Get(data, "delta.arguments").Str)
		}
		if err := sdktranslator.ResponseTranslationError(&state); err != nil {
			t.Fatal(err)
		}
	}
	if got.String() != `{"q":"north gate"}` {
		t.Fatalf("native fragments reconstructed %q", got.String())
	}
}

func TestAntigravityInteractionsRejectsUnclosedToolStep(t *testing.T) {
	var state any
	convertAntigravityResponseToInteractions(
		t.Context(),
		"model",
		nil,
		nil,
		[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","willContinue":true}}]}}]}`),
		&state,
	)
	frames := convertAntigravityResponseToInteractions(t.Context(), "model", nil, nil, []byte(`[DONE]`), &state)
	if len(frames) != 0 || sdktranslator.ResponseTranslationError(&state) == nil {
		t.Fatalf("unclosed tool step was reported as successful: %q", frames)
	}
}

func TestAntigravityInteractionsNormalizesSystemArray(t *testing.T) {
	body := []byte(
		`{"system_instruction":["one",{"type":"text","text":"two"},{"type":"image","text":` +
			`"skip"},null],"input":"hello","generation_config":null,"generationConfig":{"temperature":0.5}}`,
	)
	out := convertInteractionsRequestToAntigravity("model", body, false)
	if gjson.GetBytes(out, "request.systemInstruction.parts.#").Int() != 2 ||
		gjson.GetBytes(out, "request.systemInstruction.parts.0.text").Str != "one" ||
		gjson.GetBytes(out, "request.systemInstruction.parts.1.text").Str != "two" ||
		gjson.GetBytes(out, "request.generationConfig.temperature").Float() != 0.5 {
		t.Fatalf("wrong Interactions instruction or generation config: %s", out)
	}
}
