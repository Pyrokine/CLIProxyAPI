package executor

import (
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexAudioTransportTargetsAndVideoRejection(t *testing.T) {
	const payload = `{"model":"gpt-5.4","input":[{"role":"user","content":[{"type":"input_text","text":"listen"},
		{"type":"input_audio","input_audio":{"data":"eA==","format":"mp3"}},
		{"type":"input_audio","audio_url":"data:audio/wav;base64,eA=="}]}]}`
	for _, tc := range []struct {
		name, kind, url string
		rewrite         bool
	}{
		{"oauth", "oauth", "", true}, {"proxy", "oauth", "https://example.invalid/", true},
		{"api key", "apikey", "https://example.invalid/", false}, {"native", "apikey", codexDefaultBaseURL, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				auth := &cliproxyauth.Auth{
					Provider: "codex", Attributes: map[string]string{"auth_kind": tc.kind, "base_url": tc.url},
				}
				for _, alt := range []string{"", "responses/compact"} {
					prepared := codexResponsesBodyResult{auth: auth, Body: []byte(payload), baseModel: "gpt-5.4"}
					err := prepared.finalize(
						t.Context(), nil, core.Request{Model: "gpt-5.4"}, core.Options{Alt: alt}, "codex",
					)
					if err != nil {
						t.Fatal(err)
					}
					parts := gjson.GetBytes(prepared.Body, "input.0.content")
					if parts.Get("0.text").Str != "listen" ||
						parts.Get("2.audio_url").Str != "data:audio/wav;base64,eA==" ||
						(parts.Get("1.audio_url").Str == "data:audio/mpeg;base64,eA==") != tc.rewrite ||
						parts.Get("1.input_audio").Exists() == tc.rewrite {
						t.Fatalf("alt=%s parts=%s", alt, parts.Raw)
					}
				}
			},
		)
	}
	video := []byte(`{"input":[{"role":"user","content":[{"type":"input_video","video_url":"synthetic"}]}]}`)
	if _, err := normalizeCodexMediaInput(video, true); err == nil || statusErrCode(err) != 400 {
		t.Fatalf("unsupported video: %v", err)
	}
}

func TestCodexImagePolicySnapshots(t *testing.T) {
	const input = `{"model":"gpt-5.4","tools":[{"type":"image_generation"}],
		"input":[{"type":"additional_tools","tools":[{"type":"image_generation"}]},{"role":"user","content":"sample"}],
		"tool_choice":{"type":"allowed_tools","tools":[
			{"type":"image_generation"},{"type":"function","name":"inspect"}]}}`
	cfg := &config.Config{}
	cfg.DisableImageGeneration = config.DisableImageGenerationChat
	mode := config.DisableImageGenerationOff
	cfg.CodexKey = []config.CodexKey{
		{APIKey: "fixture", BaseURL: "https://example.invalid/v1", DisableImageGeneration: &mode},
	}
	for _, tc := range []struct {
		kind, key, override string
		strip               bool
	}{
		{"apikey", "fixture", "", false}, {"apikey", "Fixture", "", true}, {"apikey", "fixture", "all", true},
		{"oauth", "fixture", "", true}, {"oauth", "fixture", "passthrough", false}, {"oauth", "", "false", false},
	} {
		auth := &cliproxyauth.Auth{
			Provider: "codex", Attributes: map[string]string{
				"auth_kind": tc.kind, "api_key": tc.key, "base_url": "https://example.invalid/v1",
			},
		}
		if tc.kind == "oauth" {
			auth.Metadata = map[string]any{"disable_image_generation": tc.override}
		} else {
			auth.Attributes["disable_image_generation"] = tc.override
		}
		prepared := codexResponsesBodyResult{
			auth: auth, Body: []byte(input), baseModel: "gpt-5.4", imageGenerationEnabled: true,
		}
		err := prepared.finalize(t.Context(), cfg, core.Request{Model: "gpt-5.4"}, core.Options{}, "codex")
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{
			`tools.#(type=="image_generation")`, `input.#(type=="additional_tools")`,
			`tool_choice.tools.#(type=="image_generation")`,
		} {
			if gjson.GetBytes(prepared.Body, path).Exists() == tc.strip {
				t.Fatalf("kind=%s override=%q path=%s body=%s", tc.kind, tc.override, path, prepared.Body)
			}
		}
		if cfg.DisableImageGeneration != config.DisableImageGenerationChat ||
			!gjson.GetBytes(prepared.Body, `tool_choice.tools.#(name=="inspect")`).Exists() {
			t.Fatal("shared policy or unrelated function changed")
		}
	}
	for _, model := range []string{"muse-ember-1.1-free", "meta/muse-spark-1.2(high)"} {
		if out := ensureImageGenerationTool([]byte(`{}`), model, nil, nil); gjson.GetBytes(out, "tools").Exists() {
			t.Fatalf("injected hosted tools for %s", model)
		}
	}
	auth := &cliproxyauth.Auth{Provider: "codex", Metadata: map[string]any{"disable_image_generation": true}}
	opts := core.Options{
		SourceFormat: translator.FromString("openai-image"),
		Metadata:     map[string]any{core.RequestPathMetadataKey: codexImagesGenerationsPath},
	}
	_, err := NewCodexAutoExecutor(cfg).Execute(t.Context(), auth, core.Request{}, opts)
	if statusErrCode(err) != http.StatusNotFound {
		t.Fatalf("image endpoint rejection: %v", err)
	}
}

func TestCodexExtraClientOnlyAffectsToolSchema(t *testing.T) {
	cfg := &config.Config{}
	cfg.Client.Codex.ExtraUserAgents = []string{"Example"}
	body := []byte(`{"tools":[{"type":"function","name":"sleep","parameters":{"type":"object",
		"properties":{"duration_ms":{"type":"number"}}}}]}`)
	for ua, want := range map[string]string{
		"EXAMPLE/2.0": "integer", "Example client": "integer", "ExampleOther": "number",
	} {
		h := http.Header{"User-Agent": {ua}}
		updated := normalizeCodexToolIntegerTypes(body, h, cfg)
		if got := gjson.GetBytes(updated, "tools.0.parameters.properties.duration_ms.type").Str; got != want ||
			trustedCodexClientHeaders(h, false) != nil {
			t.Fatalf("ua=%q type=%q", ua, got)
		}
	}
}
