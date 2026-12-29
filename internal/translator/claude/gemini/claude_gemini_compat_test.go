package gemini

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestClaudeGeminiCompatRoundTrip(t *testing.T) {
	ctx := translatorcommon.WithClaudeGeminiCompat(t.Context(), true)
	raw := []byte(`{"type":"message","id":"m","content":[
		{"type":"thinking","thinking":"first","signature":"aGVsbG8="},
		{"type":"thinking","thinking":"second","signature":"opaque.value"},
		{"type":"tool_use","id":"a","name":"one","input":{"signature":"nested","count":9007199254740993}},
		{"type":"tool_use","id":"b","name":"two","input":{}}],"stop_reason":"tool_use"}`)
	out := sdktranslator.TranslateNonStream(
		ctx,
		sdktranslator.FormatClaude,
		sdktranslator.FormatGemini,
		"fixture",
		nil,
		nil,
		raw,
		nil,
	)
	content := gjson.GetBytes(out, "candidates.0.content")
	parts := content.Get("parts")
	encoded := parts.Get("1.thoughtSignature").Str
	if parts.Get("#").Int() != 4 || parts.Get("0.text").Str != "first" || parts.Get("1.text").Str != "second" ||
		parts.Get(
			"0.thoughtSignature",
		).Str != "aGVsbG8=" || encoded == "" || parts.Get("2.thoughtSignature").Str != encoded ||
		parts.Get("3.thoughtSignature").Exists() {
		t.Fatalf("thinking boundaries or tool attachment: %s", out)
	}
	if _, err := base64.StdEncoding.DecodeString(encoded); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"contents":[` + content.Raw + `]}`)
	replayed, err := ConvertGeminiRequestToClaudeWithCompat("fixture", body, false)
	if err != nil {
		t.Fatal(err)
	}
	blocks := gjson.GetBytes(replayed, "messages.0.content")
	if blocks.Get("#").Int() != 4 || blocks.Get("0.thinking").Str != "first" ||
		blocks.Get("0.signature").Str != "aGVsbG8=" ||
		blocks.Get("1.thinking").Str != "second" || blocks.Get("1.signature").Str != "opaque.value" ||
		blocks.Get("2.input.signature").Str != "nested" || blocks.Get("2.input.count").Raw != "9007199254740993" ||
		blocks.Get("2.signature").Exists() ||
		blocks.Get("3.id").Str != "b" {
		t.Fatalf("incorrect round trip: %s", replayed)
	}
	plain, err := ConvertGeminiRequestToClaudeChecked("fixture", body, false)
	if err != nil || gjson.GetBytes(plain, "messages.0.content.#").Int() != 2 ||
		strings.Contains(string(plain), encoded) {
		t.Fatalf("unconfigured model retained a thought: err=%v body=%s", err, plain)
	}
	plain = ConvertClaudeResponseToGeminiNonStream(
		translatorcommon.WithClaudeGeminiCompat(ctx, false),
		"fixture",
		nil,
		nil,
		raw,
		nil,
	)
	if gjson.GetBytes(plain, "candidates.0.content.parts.#.thoughtSignature").Raw != `[]` {
		t.Fatalf("compat response state leaked: %s", plain)
	}
}

func TestClaudeGeminiCompatStreamingFragments(t *testing.T) {
	ctx := translatorcommon.WithClaudeGeminiCompat(t.Context(), true)
	events := []string{
		`data: {"type":"content_block_start","index":0,` +
			`"content_block":{"type":"thinking","thinking":"early ","signature":"part."}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"late"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"end"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"one","id":"a"}}`,
		`data: {"type":"content_block_stop","index":1}`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","name":"two","id":"b"}}`,
		`data: {"type":"content_block_stop","index":2}`,
	}
	var state any
	var parts []string
	for _, event := range events {
		for _, frame := range sdktranslator.Default().TranslateStream(
			ctx, sdktranslator.FormatClaude,
			sdktranslator.FormatGemini, "fixture", nil, nil, []byte(event), &state,
		) {
			for _, part := range gjson.GetBytes(frame, "candidates.0.content.parts").Array() {
				parts = append(parts, part.Raw)
			}
		}
	}
	if len(parts) != 5 || compatPartSignature(gjson.Parse(parts[2])) != "part.end" ||
		compatPartSignature(gjson.Parse(parts[3])) != "part.end" || compatPartSignature(gjson.Parse(parts[4])) != "" {
		t.Fatalf("unexpected output parts: %v", parts)
	}
	body := []byte(`{"contents":[{"role":"model","parts":[` + strings.Join(parts, ",") + `]}]}`)
	out, err := ConvertGeminiRequestToClaudeWithCompat("fixture", body, true)
	blocks := gjson.GetBytes(out, "messages.0.content")
	if err != nil || blocks.Get("#").Int() != 3 || blocks.Get("0.thinking").Str != "early late" ||
		blocks.Get("0.signature").Str != "part.end" {
		t.Fatalf("incorrect streamed round trip: err=%v out=%s", err, out)
	}
}

func TestClaudeGeminiCompatRejectsUnrelatedSignatureDelta(t *testing.T) {
	ctx := translatorcommon.WithClaudeGeminiCompat(t.Context(), true)
	var state any
	for _, event := range []string{
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"not-a-thought"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"thinking","signature":"old"}}`,
		`data: {"type":"message_start","message":{"id":"new"}}`,
		`data: {"type":"content_block_stop","index":1}`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","name":"read"}}`,
		`data: {"type":"content_block_stop","index":2}`,
	} {
		for _, frame := range ConvertClaudeResponseToGemini(ctx, "fixture", nil, nil, []byte(event), &state) {
			if gjson.GetBytes(frame, "candidates.0.content.parts.0.thoughtSignature").Exists() {
				t.Fatalf("unrelated signature in %s", frame)
			}
		}
	}
}

func TestGeminiClaudeCompatRoleAndTurnBoundaries(t *testing.T) {
	input := []byte(`{"systemInstruction":{"parts":[{"thought":true,"text":"private instruction"}]},"contents":[
		{"role":"user","parts":[
			{"thought":true,"text":"private input"},
			{"text":"hi","thoughtSignature":"private user"}
		]},
		{"role":"model","parts":[
			{"thought":true,"text":"one"},
			{"thought_signature":"opaque","function_call":{"id":"a","name":"read"}}
		]},
		{"role":"user","parts":[
			{"functionResponse":{"id":"a","name":"read","response":{"ok":true}},"thoughtSignature":"private result"}
		]},
		{"role":"model","parts":[{"thoughtSignature":"opaque"},{"text":"done","thoughtSignature":"opaque"}]}]}`)
	out, err := ConvertGeminiRequestToClaudeWithCompat("fixture", input, true)
	if err != nil || strings.Contains(string(out), "private") ||
		gjson.GetBytes(out, "messages.1.content.0.thinking").Str != "one" ||
		gjson.GetBytes(out, "messages.1.content.0.signature").Str != "opaque" ||
		gjson.GetBytes(out, "messages.3.content.0.signature").Str != "opaque" ||
		gjson.GetBytes(out, "messages.3.content.#").Int() != 2 {
		t.Fatalf("wrong turn or role: err=%v out=%s", err, out)
	}
	for _, raw := range []string{
		signature.CodexCommentaryMarker, signature.GeminiSkipThoughtSignatureValidator,
		"gemini#" + geminiResponseSignatureA, "",
	} {
		if encodeCompatSignature(raw) != "" ||
			compatPartSignature(gjson.Parse(`{"thoughtSignature":"`+raw+`"}`)) != "" {
			t.Fatalf("incompatible source retained: %q", raw)
		}
	}
}
