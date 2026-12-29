package executor

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestPreparedClaudeRequestScopesGeminiCompatibility(t *testing.T) {
	const model = "fixture"
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"request"}]},
		{"role":"model","parts":[{"thought":true,"text":"history","thoughtSignature":"aGVsbG8="},{"text":"answer"}]},
		{"role":"user","parts":[{"text":"continue"}]}]}`)
	response := []byte(`{"type":"message","content":[{"type":"thinking","thinking":"part","signature":"aGVsbG8="}]}`)
	executor := NewClaudeExecutor(&config.Config{})
	endpoint := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://fixture.invalid"}}
	for _, tc := range []struct {
		format sdktranslator.Format
		compat bool
	}{
		{sdktranslator.FormatGemini, true},
		{sdktranslator.FormatGemini, false},
		{sdktranslator.FormatGeminiCLI, true},
	} {
		req := cliproxyexecutor.Request{
			Model: model, Payload: body, Metadata: map[string]any{
				"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{ID: model, IsCompat: tc.compat},
			},
		}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: tc.format}
		prepared, err := executor.prepareClaudeRequest(t.Context(), endpoint, req, opts, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := prepared.httpReq.Body.Close(); err != nil {
			t.Fatal(err)
		}
		ctx := prepared.httpReq.Context()
		if translatorcommon.ClaudeGeminiCompat(ctx) != (tc.compat && tc.format == sdktranslator.FormatGemini) ||
			(gjson.GetBytes(
				prepared.upstreamBody, `messages.#(role=="assistant").content.0.signature`,
			).Str == "aGVsbG8=") != tc.compat {
			t.Fatalf(
				"wrong request/response compatibility for %s, compat=%v: %s",
				tc.format,
				tc.compat,
				prepared.upstreamBody,
			)
		}
		if tc.format == sdktranslator.FormatGemini {
			out := sdktranslator.TranslateNonStream(
				ctx,
				prepared.to,
				prepared.responseFormat,
				model,
				body,
				prepared.bodyForTranslation,
				response,
				nil,
			)
			if (gjson.GetBytes(out, "candidates.0.content.parts.0.thoughtSignature").Str == "aGVsbG8=") != tc.compat {
				t.Fatalf("wrong response for compat=%v: %s", tc.compat, out)
			}
		}
	}
}
