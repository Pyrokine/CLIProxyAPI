package gemini

import (
	"bytes"
	"encoding/base64"
	"strings"
	"unicode/utf8"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const claudeSignaturePrefix = "cpa-claude-gemini-sig-v1:"

func compatibleClaudeSignature(raw string) bool {
	if len(raw) > signature.MaxGeminiThoughtSignatureLen || !utf8.ValidString(raw) ||
		signature.IsCodexCommentaryMarker(raw) {
		return false
	}
	_, ok := signature.CompatibleSignatureForProviderWithOptions(
		signature.ProviderClaude, raw, signature.BlockKindClaudeThinking,
		signature.SignatureCompatibilityOptions{PreserveUnknownNonEmpty: true},
	)
	return ok
}

// Gemini's bytes field needs padded base64; wrap only opaque values and prefix collisions.
func encodeCompatSignature(raw string) string {
	if !compatibleClaudeSignature(raw) {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err == nil && !bytes.HasPrefix(decoded, []byte(claudeSignaturePrefix)) &&
		base64.StdEncoding.EncodeToString(decoded) == raw {
		return raw
	}
	return base64.StdEncoding.EncodeToString([]byte(claudeSignaturePrefix + raw))
}

func compatPartSignature(part gjson.Result) string {
	for _, field := range []string{"thoughtSignature", "thought_signature"} {
		raw := part.Get(field).Str
		if raw == "" ||
			len(
				raw,
			) > base64.StdEncoding.EncodedLen(
				signature.MaxGeminiThoughtSignatureLen+len(claudeSignaturePrefix),
			) {
			continue
		}
		if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil &&
			bytes.HasPrefix(decoded, []byte(claudeSignaturePrefix)) {
			raw = string(decoded[len(claudeSignaturePrefix):])
		}
		if compatibleClaudeSignature(raw) {
			return raw
		}
	}
	return ""
}

type assistantThoughts struct {
	text strings.Builder
	sig  string
	seen map[string]bool
}

func (s *assistantThoughts) appendPart(message []byte, part gjson.Result, thought bool) []byte {
	sig := compatPartSignature(part)
	if s.sig != "" && s.sig != sig {
		message = s.flush(message)
	}
	if thought {
		s.text.WriteString(part.Get("text").Str)
	}
	if sig != "" && !s.seen[sig] {
		s.sig = sig
	}
	if !thought {
		return s.flush(message)
	}
	return message
}

func (s *assistantThoughts) flush(message []byte) []byte {
	if s.text.Len() == 0 && s.sig == "" {
		return message
	}
	block, _ := sjson.SetBytes([]byte(`{"type":"thinking"}`), "thinking", s.text.String())
	if s.sig != "" {
		block, _ = sjson.SetBytes(block, "signature", s.sig)
		if s.seen == nil {
			s.seen = make(map[string]bool)
		}
		s.seen[s.sig] = true
	}
	s.text.Reset()
	s.sig = ""
	message, _ = sjson.SetRawBytes(message, "content.-1", block)
	return message
}
