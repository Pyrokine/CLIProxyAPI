package common

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
)

type codexCommentaryContextKey struct{}

var codexCommentaryKey = []byte(rand.Text())

// CodexCommentaryPolicy is supplied by the selected Codex transport, not the client payload.
type CodexCommentaryPolicy struct {
	Selected bool
	Visible  bool
	key      []byte
}

func WithCodexCommentary(ctx context.Context, visible bool, scope ...string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	policy := CodexCommentaryPolicy{Selected: true, Visible: visible}
	if len(scope) != 0 {
		mac := hmac.New(sha256.New, codexCommentaryKey)
		for _, field := range scope {
			_, _ = mac.Write([]byte(strconv.Itoa(len(field)) + ":" + field))
		}
		policy.key = mac.Sum(nil)
	}
	return context.WithValue(ctx, codexCommentaryContextKey{}, policy)
}

func CodexCommentaryFromContext(ctx context.Context) CodexCommentaryPolicy {
	if ctx != nil {
		if policy, ok := ctx.Value(codexCommentaryContextKey{}).(CodexCommentaryPolicy); ok {
			return policy
		}
	}
	return CodexCommentaryPolicy{}
}

func (p CodexCommentaryPolicy) CanReplay() bool { return len(p.key) != 0 }

// Carry authenticates each part boundary and whether this response emitted a visible copy.
func (p CodexCommentaryPolicy) Carry(parts []string) (text, carrier string) {
	text = strings.Join(parts, "")
	carrier = signature.CodexCommentaryMarker
	if len(p.key) == 0 {
		return text, carrier
	}
	var layout strings.Builder
	if p.Visible {
		layout.WriteByte('1')
	} else {
		layout.WriteByte('0')
	}
	for _, part := range parts[:len(parts)-1] {
		layout.WriteByte(',')
		layout.WriteString(strconv.Itoa(len(part)))
	}
	return text, carrier + ":" + layout.String() + ":" + hex.EncodeToString(p.proof(layout.String(), text))
}

// Restore accepts only commentary issued to the same selected route and conversation.
func (p CodexCommentaryPolicy) Restore(carrier, text string) (parts []string, mirrored bool) {
	if len(p.key) == 0 || text == "" {
		return nil, false
	}
	encoded, ok := strings.CutPrefix(carrier, signature.CodexCommentaryMarker+":")
	if !ok {
		return nil, false
	}
	layout, digest, ok := strings.Cut(encoded, ":")
	if !ok || len(digest) != hex.EncodedLen(sha256.Size) {
		return nil, false
	}
	mac, err := hex.DecodeString(digest)
	if err != nil || !hmac.Equal(mac, p.proof(layout, text)) {
		return nil, false
	}
	fields := strings.Split(layout, ",")
	for _, field := range fields[1:] {
		length, err := strconv.Atoi(field)
		if err != nil || length <= 0 || length >= len(text) {
			return nil, false
		}
		parts = append(parts, text[:length])
		text = text[length:]
	}
	return append(parts, text), fields[0] == "1"
}

func (p CodexCommentaryPolicy) proof(layout, text string) []byte {
	mac := hmac.New(sha256.New, p.key)
	_, _ = mac.Write([]byte(layout))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(text))
	return mac.Sum(nil)
}
