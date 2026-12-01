package auth

import (
	"slices"
	"testing"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestForceMappedClaudeFallbackModelInJSON(t *testing.T) {
	const alias = "public-model"
	const model = "claude-opus-4-8"
	const chat = `{"model":"claude-opus-4-8","choices":[{"message":{"fallback":{"to":{"model":"claude-opus-4-8"}}}}]}`
	for _, tc := range []struct {
		name, provider, payload, want string
		format                        sdktranslator.Format
	}{
		{"chat", "claude", chat, model, sdktranslator.FormatOpenAI},
		{
			"responses", "anthropic",
			(`{"model":"claude-opus-4-8","fallbacks":[{"to":{"model":"claude-opus-5"}},{"to":{` +
				`"model":"claude-opus-4-8"}}]}`),
			model, sdktranslator.FormatOpenAIResponse,
		},
		{"same model with no confirmation", "claude", `{"model":"claude-opus-4-8"}`, alias, sdktranslator.FormatOpenAI},
		{
			"different fallback target", "claude",
			`{"model":"claude-opus-4-8","fallback":{"to":{"model":"claude-opus-5"}}}`, alias,
			sdktranslator.FormatOpenAIResponse,
		},
		{
			"only an earlier hop matches", "claude",
			(`{"model":"claude-opus-4-8","fallbacks":[{"to":{"model":"claude-opus-4-8"}},{"to":{` +
				`"model":"claude-opus-5"}}]}`),
			alias, sdktranslator.FormatOpenAIResponse,
		},
		{"other provider", "codex", chat, alias, sdktranslator.FormatOpenAI},
		{"native response", "claude", chat, alias, sdktranslator.FormatClaude},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				resp := cliproxyexecutor.Response{Payload: []byte(tc.payload)}
				rewriteForceMappedResponse(
					&resp, OAuthModelAliasResult{ForceMapping: true, OriginalAlias: alias},
					keepsClaudeFallbackModel(tc.provider, cliproxyexecutor.Options{SourceFormat: tc.format}),
				)
				if got := gjson.GetBytes(resp.Payload, "model").String(); got != tc.want {
					t.Fatalf("response model = %q, want %q", got, tc.want)
				}
			},
		)
	}
}

func TestForceMappedManagerKeepsConfirmedClaudeFallbackThroughTerminal(t *testing.T) {
	const alias = "public-model"
	const confirmed = "claude-opus-4-8"
	frames := []string{
		`{"type":"response.created","response":{"model":"claude-opus-5-5"}}`,
		(`{"type":"response.in_progress","response":{"model":"claude-opus-4-8","fallback":{"to":{` +
			`"model":"claude-opus-4-8"}}}}`),
		`{"type":"response.in_progress","response":{"model":"claude-opus-4-8"}}`,
		`{"type":"response.completed","response":{"model":"claude-opus-4-8","output":[]}}`,
	}
	manager := NewManager(nil, nil, nil)
	manager.SetHomeClientProvider(func() HomeClient { return nil })
	project := func(payloads []string) []string {
		t.Helper()
		remaining := make(chan cliproxyexecutor.StreamChunk, len(payloads))
		for i, payload := range payloads {
			remaining <- cliproxyexecutor.StreamChunk{
				Payload: []byte("data: " + payload + "\n\n"), Terminal: i == len(payloads)-1,
			}
		}
		close(remaining)
		stream := manager.wrapStreamResultWithOptions(
			t.Context(), t.Context(), &Auth{ID: "fixture", Provider: "claude"},
			"claude", alias, cliproxyexecutor.Options{ResponseFormat: sdktranslator.FormatOpenAIResponse}, nil, nil,
			remaining,
			OAuthModelAliasResult{ForceMapping: true, OriginalAlias: alias},
		)
		var models []string
		var finished bool
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			models = append(models, gjson.GetBytes(extractLastDataPayload(chunk.Payload), "response.model").String())
			finished = finished || chunk.Terminal
		}
		if !finished {
			t.Fatal("stream lost its terminal delivery marker")
		}
		return models
	}
	if got, want := project(frames), []string{alias, confirmed, confirmed, confirmed}; !slices.Equal(got, want) {
		t.Fatalf("models across fallback = %v, want %v", got, want)
	}
	if got := project(frames[2:]); !slices.Equal(got, []string{alias, alias}) {
		t.Fatalf("another stream inherited fallback confirmation: %v", got)
	}
}
