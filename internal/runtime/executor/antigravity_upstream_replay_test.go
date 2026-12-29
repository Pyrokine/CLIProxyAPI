package executor

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGoogleRuntimeReplayNullToolsAndSignatureAliases(t *testing.T) {
	for _, tool := range []string{
		`"functionCall":null`, `"function_call":null`, `"functionResponse":false`, `"function_response":null`,
	} {
		part := gjson.Parse(`{"text":"kept",` + tool + `}`)
		kind, fingerprint := antigravityReplayPartFingerprint(part)
		if kind != "text" || fingerprint == "" {
			t.Fatalf("pseudo-tool masked the text fingerprint: %s", part.Raw)
		}
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[` + part.Raw + `]}]}}`)
		item := buildAntigravityThoughtSignatureItem(0, 0, "cached-signature", kind, fingerprint)
		batch, _ := applyAntigravityReasoningReplayItems(payload, [][]byte{item}, nil)
		sequential, _ := applyAntigravityReasoningReplayItemsSequential(
			newAntigravityReplayRequestIndex(payload), payload, [][]byte{item}, nil,
		)
		if !bytes.Equal(batch, sequential) || gjson.GetBytes(
			batch, "request.contents.0.parts.0.thoughtSignature",
		).Str != "cached-signature" {
			t.Fatalf("batch/sequential null-tool behavior diverged: %s / %s", batch, sequential)
		}
	}
	for _, field := range []string{
		"thoughtSignature", "thought_signature", "extra_content.google.thoughtSignature",
		"extra_content.google.thought_signature",
	} {
		part := []byte(`{"text":"kept"}`)
		part = setJSONField(part, field, "native-signature")
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[` + string(part) + `]}]}}`)
		kind, fingerprint := antigravityReplayPartFingerprint(gjson.ParseBytes(part))
		item := buildAntigravityThoughtSignatureItem(0, 0, "cached-signature", kind, fingerprint)
		batch, _ := applyAntigravityReasoningReplayItems(payload, [][]byte{item}, nil)
		sequential, _ := applyAntigravityReasoningReplayItemsSequential(
			newAntigravityReplayRequestIndex(payload), payload, [][]byte{item}, nil,
		)
		if !bytes.Equal(batch, payload) || !bytes.Equal(sequential, payload) {
			t.Fatalf("native %s carrier overwritten: %s / %s", field, batch, sequential)
		}
	}
}

func TestGoogleRuntimeReplayClearsOnlyPartSignatureCarriers(t *testing.T) {
	payload := []byte(`{"thoughtSignature":null,"thoughtSignature":"old","thought_signature":"old",` +
		`"extra_content":{"google":{"thoughtSignature":"old","thought_signature":"old","retained":true}},` +
		`"function_call":{"name":"tool","args":{"thoughtSignature":"argument-data"}}}`)
	got := antigravityRemovePartSignatures(payload, "")
	if gjson.GetBytes(got, "thoughtSignature").Exists() || gjson.GetBytes(got, "thought_signature").Exists() ||
		gjson.GetBytes(got, "extra_content.google.thoughtSignature").Exists() || gjson.GetBytes(
		got, "extra_content.google.thought_signature",
	).Exists() ||
		!gjson.GetBytes(got, "extra_content.google.retained").Bool() || gjson.GetBytes(
		got, "function_call.args.thoughtSignature",
	).Str != "argument-data" {
		t.Fatalf("carrier cleanup crossed into sibling/tool data: %s", got)
	}
	for _, field := range []string{
		"thoughtSignature", "thought_signature", "extra_content.google.thoughtSignature",
		"extra_content.google.thought_signature",
	} {
		part := setJSONField([]byte(`{"text":"kept"}`), field, "native")
		body := []byte(`{"request":{"contents":[{"role":"model","parts":[` + string(part) + `]}]}}`)
		plain := []byte(`{"request":{"contents":[{"role":"model","parts":[{"text":"kept"}]}]}}`)
		if antigravityReplayContextFingerprint(body, 1) != antigravityReplayContextFingerprint(plain, 1) {
			t.Fatalf("signature carrier %s changed context identity", field)
		}
	}
}

func newGoogleRuntimeReplayAccumulator(t *testing.T) *antigravityReasoningReplayAccumulator {
	t.Helper()
	acc := newAntigravityReasoningReplayAccumulator(
		antigravityReasoningReplayScope{modelName: "gemini-runtime-test", sessionKey: t.Name()}, nil,
	)
	if acc == nil {
		t.Fatal("missing replay accumulator for a valid model and session")
	}
	return acc
}

func TestGoogleRuntimeReplayToolResultIsNotDetachedSignature(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"text":"before"},` +
		`{"functionResponse":null,"function_response":{"id":"call","name":"tool","response":{"result":"value"}},` +
		`"thought_signature":"result-signature"}]}]}}`)
	if items := antigravityReasoningReplayItemsFromRequest(payload); len(items) != 0 {
		t.Fatalf("tool result donated a text signature: %q", items)
	}
	acc := newGoogleRuntimeReplayAccumulator(t)
	acc.observeResponsePayload(
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"before"},` +
			`{"function_response":{"name":"tool","response":{}},` +
			`"thought_signature":"result-signature"}]},"finish_reason":"STOP"}]}}`),
	)
	if !acc.terminal || len(acc.pendingSignatures) != 0 || acc.seenSignatures["result-signature"] {
		t.Fatalf("response tool result became a text signature: %+v", acc.pendingSignatures)
	}
	for _, tc := range []struct {
		part string
		want int
	}{
		{`{"text":"kept","functionResponse":null}`, 0},
		{`{"text":"kept","functionResponse":false}`, 0},
		{`{"functionResponse":null,"function_response":{}}`, 1},
	} {
		body := []byte(`{"request":{"contents":[{"role":"model","parts":[` + tc.part + `]}]}}`)
		index, _ := newAntigravityReplayRequestIndex(body).pendingModelContentIndex()
		if index != tc.want {
			t.Fatalf("pending model index=%d, want %d for %s", index, tc.want, tc.part)
		}
	}
}

func TestGoogleRuntimeReplayOnlyRecordsRealTerminal(t *testing.T) {
	for _, tc := range []struct {
		candidates string
		terminal   bool
	}{
		{`[{"finishReason":"0"}]`, false},
		{`[{"finish_reason":"FINISH_REASON_UNSPECIFIED"}]`, false},
		{`[{"finish_reason":"CONTINUATION"}]`, false},
		{`[{}, {"finish_reason":"STOP"}]`, true},
	} {
		acc := newGoogleRuntimeReplayAccumulator(t)
		acc.observeResponsePayload([]byte(`{"candidates":` + tc.candidates + `}`))
		if acc.terminal != tc.terminal {
			t.Fatalf("replay terminal=%t, want %t for %s", acc.terminal, tc.terminal, tc.candidates)
		}
	}
}

func TestGoogleRuntimeHistoryObjectAliasesAndExactArguments(t *testing.T) {
	const payload = `{"request":{"contents":[{"role":"model","parts":[{"functionCall":null,` +
		`"function_call":{"id":"call","name":"actual","args":{"exact":9007199254740993}}}]},` +
		`{"role":"user","parts":[{"functionResponse":null,` +
		`"function_response":{"id":"call","name":"unknown","response":{"value":9007199254740993}}}]}]}}`
	got := normalizeAntigravityGeminiFunctionResponseRoles([]byte(payload))
	if gjson.GetBytes(got, "request.contents.1.role").Str != "model" ||
		gjson.GetBytes(got, "request.contents.1.parts.0.function_response.name").Str != "actual" ||
		strings.Count(string(got), "9007199254740993") != 2 {
		t.Fatalf("history aliases or numeric payload changed: %s", got)
	}
	for _, part := range []string{`{"text":"plain","functionResponse":null}`, `{"text":"plain","functionCall":false}`} {
		body := []byte(fmt.Sprintf(`{"request":{"contents":[{"role":"user","parts":[%s]}]}}`, part))
		if got := normalizeAntigravityGeminiFunctionResponseRoles(body); !bytes.Equal(got, body) {
			t.Fatalf("pseudo-tool changed a plain user turn: %s", got)
		}
	}
}

func TestGoogleRuntimeReplaySnakePartialArguments(t *testing.T) {
	acc := newGoogleRuntimeReplayAccumulator(t)
	acc.observeResponsePayload(
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":null,` +
			`"function_call":{"id":"call","name":"lookup","partial_args":[` +
			`{"json_path":"$.query","string_value":"north ","will_continue":true}],"will_continue":true}}]}}]}}`),
	)
	if len(acc.items) != 0 || len(acc.pendingCalls) != 1 {
		t.Fatalf(
			"snake partial arguments bypassed accumulation: items=%d pending=%d", len(acc.items), len(acc.pendingCalls),
		)
	}
	acc.observeResponsePayload(
		[]byte(`{"response":{"candidates":[{"content":{"parts":[` +
			`{"function_call":{"partial_args":[{"json_path":"$.query","string_value":"gate"}]}}]},` +
			`"finish_reason":"STOP"}]}}`),
	)
	if acc.invalidToolArguments || len(acc.items) != 1 || gjson.GetBytes(
		acc.items[0], "args.query",
	).Str != "north gate" {
		t.Fatalf("snake partial replay result=%q invalid=%t", acc.items, acc.invalidToolArguments)
	}
}

func TestGoogleRuntimeNativeSignatureOutranksBypassAlias(t *testing.T) {
	part := gjson.Parse(
		`{"thoughtSignature":"skip_thought_signature_validator",` +
			`"thought_signature":"native-signature"}`,
	)
	if got := antigravityNativePartThoughtSignature(part); got != "native-signature" {
		t.Fatalf("bypass masked native alias: %q", got)
	}
}
