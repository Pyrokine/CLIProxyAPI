package executor

import (
	"bytes"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/tidwall/gjson"
)

func BenchmarkPayloadReplaceSelector(b *testing.B) {
	input := []byte(`{"messages":[{"role":"user","content":"target target"},{"role":"assistant","content":"target"}]}`)
	for _, to := range []string{"target", "updated"} {
		b.Run(
			to, func(b *testing.B) {
				cfg := &config.Config{}
				cfg.Payload.Replace = []config.PayloadReplaceRule{
					{
						Models:       []config.PayloadModelRule{{Name: "model"}},
						Target:       config.PayloadReplaceTarget{Paths: []string{`messages.#(role=="user")#.content`}},
						Replacements: []config.PayloadReplacement{{"target": to}},
					},
				}
				b.ReportAllocs()
				for b.Loop() {
					applyPayloadConfigWithRequest(
						cfg, "model", "openai", "openai", "", input, nil, "", "", nil, "openai",
					)
				}
			},
		)
	}
}

func TestPayloadReplaceRunsBetweenOverridesAndFilter(t *testing.T) {
	cfg := &config.Config{}
	models := []config.PayloadModelRule{{Name: "model"}}
	cfg.Payload.OverrideRaw = []config.PayloadRule{
		{
			Models: models, Params: map[string]any{
				"messages.1.content": `"tag-123 delete"`,
			},
		},
	}
	cfg.Payload.Replace = []config.PayloadReplaceRule{
		{
			Models: models,
			Target: config.PayloadReplaceTarget{Role: "user", Positions: []int{2}},
			Replacements: []config.PayloadReplacement{
				{"pattern": `tag-(\d+)`, "replacement": `item:$1`}, {" delete": ""},
			},
		},
	}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: models, Params: []string{"discard"}}}
	input := []byte(`{"messages":[{"role":"user","content":"tag-123"},{"role":"user","content":"old"}],` +
		`"discard":true,"integer":9007199254740993123}`)
	got, touched := applyPayloadConfigWithRequestTracked(
		cfg, "model", "openai", "openai", "", input, nil, "", "", nil, "openai", "messages.1", "discard",
	)
	if !touched["messages.1"] || !touched["discard"] || gjson.GetBytes(got, "discard").Exists() ||
		gjson.GetBytes(got, "messages.0.content").String() != "tag-123" ||
		gjson.GetBytes(got, "messages.1.content").String() != "item:123" ||
		gjson.GetBytes(got, "integer").Raw != "9007199254740993123" {
		t.Fatalf("unexpected payload or touched paths: %s, %v", got, touched)
	}
	unmatched := applyPayloadConfigWithRequest(
		cfg, "another", "openai", "openai", "", input, nil, "", "", nil, "openai",
	)
	if !bytes.Equal(unmatched, input) {
		t.Fatalf("model guard did not preserve the request: %s", unmatched)
	}
}

func TestPayloadReplaceUsesConcretePathsAndStableRuleSnapshot(t *testing.T) {
	cfg := &config.Config{}
	cfg.Payload.Replace = []config.PayloadReplaceRule{
		{
			Models: []config.PayloadModelRule{{Name: "model"}},
			Target: config.PayloadReplaceTarget{
				Paths: []string{
					`t*.#(name=="hero" && enabled==true)#.description`, "tools.1.description", `"missing"`,
					`tools|@keys.0`, `extra.a\.b.0`, "extra.count", "extra",
				},
			},
			Replacements: []config.PayloadReplacement{{"hero": "hero!"}},
		},
	}
	input := []byte(`{"tags":[],"tools":[{"name":"hero","enabled":false,"description":"hero"},` +
		`{"name":"hero","enabled":true,"description":"hero"},{"name":"hero","enabled":true,"description":"hero"}],` +
		`"extra":{"a.b":{"0":"hero"},"count":123}}`)
	got, touched := applyPayloadConfigWithRequestTracked(
		cfg, "model", "openai", "openai", "", input, nil, "", "", nil, "openai", "tools.1.description",
	)
	for path, want := range map[string]string{
		"tools.0.description": "hero", "tools.1.description": "hero!", "tools.2.description": "hero!",
		`extra.a\.b.0`: "hero!", "extra.count": "123",
	} {
		if value := gjson.GetBytes(got, path).String(); value != want {
			t.Fatalf("%s = %q, want %q: %s", path, value, want, got)
		}
	}
	if !touched["tools.1.description"] || gjson.GetBytes(got, `"missing"`).Exists() {
		t.Fatalf("unexpected touched paths or target created: %s, %v", got, touched)
	}
	cfg.Payload.Replace[0].Replacements = []config.PayloadReplacement{{"absent": "anything"}}
	out, touched := applyPayloadConfigWithRequestTracked(
		cfg, "model", "openai", "openai", "", input, nil, "", "", nil, "openai", "tools",
	)
	if !bytes.Equal(out, input) || len(touched) != 0 {
		t.Fatalf("no-op replacement changed bytes or tracking: %s, %v", out, touched)
	}
}

func TestPayloadReplacePreservesProtocolIdentityAndClaudeBilling(t *testing.T) {
	cfg := &config.Config{}
	cfg.Payload.Replace = []config.PayloadReplaceRule{
		{
			Models: []config.PayloadModelRule{{Name: "model"}},
			Target: config.PayloadReplaceTarget{
				Paths: []string{
					"model", "Authorization", "metadata.user_id", "diagnostics.previous_message_id",
					"messages.0.role", "messages.0.content.0.signature", "messages.0.content.1.*", "system.#.text",
				},
			},
			Replacements: []config.PayloadReplacement{{"original": ""}},
		},
	}
	input := []byte(`{"model":"original","Authorization":"original","metadata":{"user_id":"original"},` +
		`"diagnostics":{"previous_message_id":"original"},"messages":[{"role":"original","content":[` +
		`{"type":"thinking","signature":"original"},{"type":"text","text":"original"}]}],"system":[` +
		`{"type":"text","text":"x-anthropic-billing-header: cch=original;"},{"type":"text","text":"original"}]}`)
	out := applyPayloadConfigWithRequest(cfg, "model", "claude", "claude", "", input, nil, "", "", nil, "claude")
	for path, want := range map[string]string{
		"model": "original", "Authorization": "original", "metadata.user_id": "original",
		"diagnostics.previous_message_id": "original", "messages.0.role": "original",
		"messages.0.content.0.signature": "original", "messages.0.content.1.type": "text",
		"messages.0.content.1.text": "",
		"system.0.text":             "x-anthropic-billing-header: cch=original;", "system.1.text": "",
	} {
		if got := gjson.GetBytes(out, path); got.Type != gjson.String || got.String() != want {
			t.Errorf("%s=%s, want %q", path, got.Raw, want)
		}
	}
}

func TestPayloadReplaceGeminiSystemTextLeavesThoughtAndTools(t *testing.T) {
	cfg := &config.Config{}
	cfg.Payload.Replace = []config.PayloadReplaceRule{
		{
			Models:       []config.PayloadModelRule{{Name: "model"}},
			Target:       config.PayloadReplaceTarget{Role: "system", Positions: []int{1}},
			Replacements: []config.PayloadReplacement{{"hero": ""}},
		},
	}
	input := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"hero"},` +
		`{"text":"hero","thought":true},{"text":"hero","functionCall":{"name":"hero"}}]},` +
		`"contents":[{"role":"system","parts":[{"text":"hero"}]}]}}`)
	out := applyPayloadConfigWithRequest(
		cfg, "model", "antigravity", "gemini", "request", input, nil, "", "", nil, "antigravity",
	)
	for path, want := range map[string]string{
		"systemInstruction.parts.0.text": "", "systemInstruction.parts.1.text": "hero",
		"systemInstruction.parts.2.text": "hero", "contents.0.parts.0.text": "hero",
	} {
		if value := gjson.GetBytes(out, "request."+path); value.Type != gjson.String || value.String() != want {
			t.Fatalf("%s = %s, want %q: %s", path, value.Raw, want, out)
		}
	}
}
