package signature

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

const MaxDevinResponsesSignatureLen = maxSignatureLen

// DevinResponsesSignatureType identifies a Devin carrier shape, not its issuer.
func DevinResponsesSignatureType(raw string) string {
	if len(raw) == 0 || len(raw) > MaxDevinResponsesSignatureLen || !utf8.ValidString(raw) {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(trimmed, "["):
		if !gjson.Valid(raw) {
			return ""
		}
		items := gjson.Parse(raw).Array()
		if len(items) == 0 {
			return ""
		}
		for _, item := range items {
			if !item.IsObject() {
				return ""
			}
			var hasType, hasToken bool
			valid := true
			item.ForEach(
				func(key, value gjson.Result) bool {
					switch key.Str {
					case "type":
						valid = !hasType && value.Type == gjson.String && value.Str == "reasoning"
						hasType = true
					case "encrypted_content":
						valid = !hasToken && value.Type == gjson.String && isValidGPTReasoningSignature(value.Str)
						hasToken = true
					}
					return valid
				},
			)
			if !valid || !hasType || !hasToken {
				return ""
			}
		}
		return "openai"
	case isValidSWEThinkingSignature(raw) && strings.TrimSpace(strings.TrimPrefix(raw, "sealed.v1.")) != "":
		return "sealed"
	case strings.HasPrefix(raw, "AY89a1") && !strings.ContainsAny(raw, "\r\n"):
		decoded, err := decodeGeminiThoughtSignature(raw)
		// Vertex bare Tink has a type byte, an observed key ID, and an authentication tag.
		if err == nil && len(decoded) >= 1+4+16 && bytes.HasPrefix(decoded, []byte{1, 0x8f, 0x3d, 0x6b, 0x5f}) {
			return "gemini"
		}
	}
	return ""
}

// DevinResponsesEncryptedContent checks a carrier against the selected Devin model family.
func DevinResponsesEncryptedContent(raw, kind string, provider Provider) string {
	shape := DevinResponsesSignatureType(raw)
	switch provider {
	case ProviderGPT:
		if kind != "" && kind != "openai" {
			return ""
		}
		if shape == "openai" && kind == "openai" {
			return raw
		}
		if _, err := InspectGPTReasoningSignature(raw); err == nil {
			return raw
		}
	case providerSWE:
		if shape == "sealed" && (kind == "" || kind == "sealed") {
			return raw
		}
	case ProviderGemini:
		if kind != "" && kind != "gemini" {
			return ""
		}
		if shape == "gemini" {
			return raw
		}
		if !IsGeminiBypass(raw) {
			value, _ := CompatibleSignatureForProvider(provider, raw, BlockKindGeminiModelPart)
			return value
		}
	case ProviderClaude:
		if kind == "" || kind == "anthropic" {
			value, _ := CompatibleSignatureForProvider(provider, raw, BlockKindClaudeThinking)
			return value
		}
	}
	return ""
}
