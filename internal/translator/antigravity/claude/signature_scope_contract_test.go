package claude

import (
	"context"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

type scopedSignatureKV struct {
	home.KVClient
	raw                     []byte
	key                     string
	reads, writes, expiries int
}

func (*scopedSignatureKV) Enabled() bool     { return true }
func (*scopedSignatureKV) HeartbeatOK() bool { return true }
func (c *scopedSignatureKV) KVGet(_ context.Context, key string) ([]byte, bool, error) {
	c.reads++
	return append([]byte(nil), c.raw...), key == c.key && c.raw != nil, nil
}

func (c *scopedSignatureKV) KVSet(
	_ context.Context,
	key string,
	value []byte,
	opts home.KVSetOptions,
) (bool, error) {
	c.writes++
	c.key, c.raw = key, append([]byte(nil), value...)
	return opts.EX == 3*time.Hour, nil
}
func (c *scopedSignatureKV) KVExpire(_ context.Context, key string, ttl time.Duration) (bool, error) {
	c.expiries++
	return key == c.key && ttl == 3*time.Hour, nil
}

func TestRegisteredAntigravityNonStreamCachesOnlyAdjacentThought(t *testing.T) {
	const model, earlier, later = "claude-sonnet-4-6", "first thought", "later thought"
	const grant = "synthetic-selected-grant"
	sig := validClaudeThinkingSignatureForAntigravityTest()
	client := &scopedSignatureKV{}
	base := home.WithClientScope(t.Context(), home.ClientScope{Client: client, ID: "fixture-scope", Enabled: true})
	ctx := cache.WithSignatureCacheScope(base, grant, false)
	frame := []byte(`{"response":{"candidates":[{"finishReason":"STOP","content":{"parts":[` +
		`{"thought":true,"text":"` + earlier + `"},{"thought":true,"thoughtSignature":"` + sig + `"},` +
		`{"thought":true,"text":"` + later + `"},{"text":"answer"}]}}]}}`)
	out := sdktranslator.TranslateNonStream(
		ctx, sdktranslator.FormatAntigravity, sdktranslator.FormatClaude, model, nil, nil, frame, nil,
	)
	if client.writes != 1 || string(client.raw) != sig || gjson.GetBytes(
		out, `content.#(type=="text").text`,
	).String() != "answer" {
		t.Fatalf("signed adjacent thought did not reach the selected cache: %s", out)
	}
	for _, tc := range []struct{ scope, text, want string }{
		{grant, earlier, sig}, {grant, later, ""}, {"different-grant", earlier, ""},
	} {
		got, err := cache.GetCachedSignatureRequired(
			cache.WithSignatureCacheScope(base, tc.scope, false), model, tc.text,
		)
		if err != nil || got != tc.want {
			t.Fatalf("cache lookup for %s/%s had match=%t, err=%v", tc.scope, tc.text, got != "", err)
		}
	}
}

func TestHomeSignatureResponseToCheckedRequestKeepsOriginalValue(t *testing.T) {
	const model = "claude-sonnet-4-5-thinking"
	const thinkingText = "My thinking process here"
	rawSignature := validClaudeThinkingSignatureForAntigravityTest()
	want, compatible := signature.CompatibleAntigravityClaudeThinkingSignature(rawSignature)
	if !compatible {
		t.Fatal("original signature fixture is incompatible")
	}
	for _, requestBody := range []string{`{"model":"` + model + `"}`, `{}`} {
		t.Run(
			requestBody, func(t *testing.T) {
				client := &scopedSignatureKV{}
				const service, credential = "signature-service", "synthetic-grant"
				ctx := home.WithClientScope(t.Context(), home.ClientScope{Client: client, ID: service, Enabled: true})
				ctx = cache.WithSignatureCacheScope(ctx, credential, false)
				var state any
				for _, chunk := range []string{
					(`{"response":{"candidates":[{"content":{"parts":[{"text":` +
						`"`) +
						thinkingText +
						(`","thought":` +
							`true}]}}]}}`),
					(`{"response":{"candidates":[{"content":{"parts":[{"text":"","thought":` +
						`true,"thoughtSignature":` +
						`"`) +
						rawSignature +
						`"}]}}]}}`,
				} {
					convertAntigravityResponseToClaude(
						ctx,
						model,
						nil,
						[]byte(requestBody),
						[]byte(chunk),
						&state,
					)
				}
				key := "cpa:signature-scope:" + home.HashKeyPart(
					service,
				) + ":" + home.HashKeyPart(
					credential,
				) + ":claude:" + home.HashKeyPart(
					thinkingText,
				)
				if client.writes != 1 || string(client.raw) != rawSignature || client.key != key {
					t.Fatalf("writes=%d key=%q cached=%q", client.writes, client.key, client.raw)
				}
				request := []byte(
					(`{"messages":[{"role":"assistant","content":[{"type":"thinking",` +
						`"thinking":` +
						`"`) +
						thinkingText +
						`"},{"type":"text","text":"answer"}]},{"role":"user","content":"next"}]}`,
				)
				body, err := convertClaudeRequestToAntigravityChecked(ctx, model, request, false)
				if err != nil || client.reads != 1 || client.expiries != 1 {
					t.Fatalf("error=%v reads=%d expiries=%d body=%s", err, client.reads, client.expiries, body)
				}
				found := false
				for _, content := range gjson.GetBytes(body, "request.contents").Array() {
					for _, part := range content.Get("parts").Array() {
						if part.Get("thought").Bool() && part.Get("text").String() == thinkingText {
							found = part.Get("thoughtSignature").String() == want
						}
					}
				}
				if !found {
					t.Fatalf("cached signature did not reach final thinking part: %s", body)
				}
			},
		)
	}
}
