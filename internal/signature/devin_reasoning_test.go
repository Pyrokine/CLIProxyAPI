package signature

import (
	"bytes"
	"encoding/base64"
	"testing"
)

func TestDevinResponsesReasoningCarrierValidationIsTargetSpecific(t *testing.T) {
	token := make([]byte, 73)
	token[0] = 0x80
	gpt := base64.RawURLEncoding.EncodeToString(token)
	item := `{"type":"reasoning","encrypted_content":"` + gpt + `"}`
	array := " [" + item + "," + item + "] "
	gemini := base64.StdEncoding.EncodeToString(
		append(
			[]byte{1, 0x8f, 0x3d, 0x6b, 0x5f}, bytes.Repeat([]byte{0x57}, 32)...,
		),
	)
	for _, tt := range []struct {
		name, raw, kind string
		provider        Provider
		want            string
	}{
		{"typed list", array, "openai", ProviderGPT, array},
		{"native token", gpt, "", ProviderGPT, gpt},
		{"missing type", array, "", ProviderGPT, ""},
		{"wrong type", array, "gemini", ProviderGPT, ""},
		{"wrong destination", array, "openai", providerSWE, ""},
		{"truncated", array[:len(array)-3], "openai", ProviderGPT, ""},
		{"trailing garbage", array + "x", "openai", ProviderGPT, ""},
		{
			"mixed invalid token", "[" + item + `,{"type":"reasoning","encrypted_content":"gAAAAfragment"}]`, "openai",
			ProviderGPT, "",
		},
		{
			"wrong list item", "[" + item + `,{"type":"message","encrypted_content":"` + gpt + `"}]`, "openai",
			ProviderGPT, "",
		},
		{"empty list", "[]", "openai", ProviderGPT, ""},
		{
			"ambiguous nested token",
			`[{"type":"reasoning","encrypted_content":"` + gpt + `","encrypted_content":"other"}]`, "openai",
			ProviderGPT, "",
		},
		{"sealed", "sealed.v1.content", "", providerSWE, "sealed.v1.content"},
		{"empty sealed", "sealed.v1.", "sealed", providerSWE, ""},
		{"foreign sealed", "sealed.v1.content", "sealed", ProviderGemini, ""},
		{"trusted native Gemini", gemini, "gemini", ProviderGemini, gemini},
		{"prefixed Gemini", "gemini#" + gemini, "gemini", ProviderGemini, ""},
		{"Gemini bypass", GeminiSkipThoughtSignatureValidator, "gemini", ProviderGemini, ""},
	} {
		t.Run(
			tt.name, func(t *testing.T) {
				if got := DevinResponsesEncryptedContent(tt.raw, tt.kind, tt.provider); got != tt.want {
					t.Fatalf("encrypted content = %q, want %q", got, tt.want)
				}
			},
		)
	}
	if _, err := InspectGPTReasoningSignature(array); err == nil || DetectProvider(array) == ProviderGPT ||
		DetectProvider(gemini) == ProviderGemini {
		t.Fatal("a Devin carrier was allowed by a shared/native validator")
	}
}
