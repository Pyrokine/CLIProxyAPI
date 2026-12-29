package executor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestAntigravityOriginalCachedThinkingReachesEveryEntry(t *testing.T) {
	const model = "claude-sonnet-4-5-thinking"
	channel := protowire.AppendTag(nil, 1, protowire.VarintType)
	channel = protowire.AppendVarint(channel, 12)
	channel = protowire.AppendTag(channel, 6, protowire.BytesType)
	channel = protowire.AppendBytes(channel, []byte("claude-sonnet-4-5-thinking-test-signature-payload"))
	container := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), channel)
	sealed := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), container)
	cached := base64.StdEncoding.EncodeToString(sealed)
	want, compatible := signature.CompatibleAntigravityClaudeThinkingSignature(cached)
	if !compatible {
		t.Fatal("original cached signature fixture is incompatible")
	}
	for _, mode := range []string{"execute", "stream", "count"} {
		t.Run(
			mode, func(t *testing.T) {
				thinkingText := "original cached thinking for " + t.Name()
				ctx := antigravityCachedThinkingTestScope(t)
				if !cache.CacheSignatureBestEffort(ctx, model, thinkingText, cached) {
					t.Fatal("original fixed cache entry was not stored")
				}
				payload := []byte(
					`{"model":"` + model + `","max_tokens":4096,"messages":[{"role":"assistant",` +
						`"content":[{"type":"thinking","thinking":"` +
						thinkingText +
						`"},{"type":"text","text":"answer"}]},{"role":"user",` +
						`"content":"next"}]}`,
				)
				wire := antigravityCachedThinkingWire(t, model, payload, mode)
				if !hasAntigravityCachedThinking(wire, thinkingText, want) {
					t.Fatalf("cached thinking did not reach the final wire: %s", wire)
				}
			},
		)
	}
}

func antigravityCachedThinkingCredential(t *testing.T) *cliproxyauth.Auth {
	return antigravityCountTokensAuth("http://127.0.0.1:1", t.Name())
}

func antigravityCachedThinkingOptions(stream bool) core.Options {
	return core.Options{
		SourceFormat: translator.FormatClaude, ResponseFormat: translator.FormatClaude, Stream: stream,
		Metadata: map[string]any{core.CallerScopeMetadataKey: "synthetic-downstream-caller"},
	}
}

func antigravityCachedThinkingTestScope(t *testing.T) context.Context {
	execute := NewAntigravityExecutor(&config.Config{})
	scope := execute.antigravitySignatureScope(
		t.Context(), antigravityCachedThinkingCredential(t), core.Request{}, antigravityCachedThinkingOptions(false),
	)
	return cache.WithSignatureCacheScope(t.Context(), scope, false)
}

func antigravityCachedThinkingWire(t *testing.T, model string, payload []byte, mode string) []byte {
	t.Helper()
	before := bytes.Clone(payload)
	calls := 0
	var wire []byte
	ctx := util.WithRoundTripper(
		t.Context(), claudeContractTransport(
			func(request *http.Request) (*http.Response, error) {
				calls++
				var err error
				wire, err = io.ReadAll(request.Body)
				if err != nil {
					return nil, err
				}
				body := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},` +
					`"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,` +
					`"candidatesTokenCount":1,"totalTokenCount":2}}}`
				contentType := "application/json"
				if mode == "stream" {
					body, contentType = "data: "+body+"\n\n", "text/event-stream"
				} else if mode == "count" {
					body = `{"totalTokens":7}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {contentType}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    request,
				}, nil
			},
		),
	)
	request := core.Request{Model: model, Payload: payload}
	opts := antigravityCachedThinkingOptions(mode == "stream")
	execute := NewAntigravityExecutor(&config.Config{})
	credential := antigravityCachedThinkingCredential(t)
	var err error
	switch mode {
	case "execute":
		_, err = execute.Execute(ctx, credential, request, opts)
	case "count":
		_, err = execute.CountTokens(ctx, credential, request, opts)
	case "stream":
		var result *core.StreamResult
		result, err = execute.ExecuteStream(ctx, credential, request, opts)
		if err == nil {
			for chunk := range result.Chunks {
				if chunk.Acknowledge != nil {
					chunk.Acknowledge(nil)
				}
				if chunk.Err != nil {
					err = chunk.Err
				}
			}
		}
	}
	if err != nil || calls != 1 {
		t.Fatalf("cached-thinking entry error=%v calls=%d", err, calls)
	}
	if !bytes.Equal(request.Payload, before) {
		t.Fatal("source request was mutated")
	}
	return wire
}

func TestAntigravityCAQSCacheFinalConsumer(t *testing.T) {
	const model = "claude-opus-5-5-high"
	sig := syntheticAntigravityCAQS()
	for _, prefix := range []string{"", "claude#"} {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("prefix=%q/stream=%t", prefix, stream), func(t *testing.T) {
					cache.ClearSignatureCache(model)
					t.Cleanup(func() { cache.ClearSignatureCache(model) })
					text := "continuation164-cache-" + t.Name()
					if !cache.CacheSignatureBestEffort(antigravityCachedThinkingTestScope(t), model, text, prefix+sig) {
						t.Fatal("failed to seed scoped CAQS signature")
					}
					body := []byte(`{"max_tokens":4096,"thinking":{"type":"enabled","budget_tokens":1024},` +
						`"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":""},` +
						`{"type":"text","text":"previous answer"}]},{"role":"user",` +
						`"content":"continue"}]}`)
					body, err := sjson.SetBytes(body, "messages.0.content.0.thinking", text)
					if err != nil {
						t.Fatal(err)
					}
					mode := "execute"
					if stream {
						mode = "stream"
					}
					upstream := antigravityCachedThinkingWire(t, model, body, mode)
					if !hasAntigravityCachedThinking(upstream, text, sig) {
						t.Fatalf("cached CAQS was not recovered unchanged in actual request: %s", upstream)
					}
				},
			)
		}
	}
}

func TestAntigravityCAQSCachePrevalidation(t *testing.T) {
	const model = "claude-opus-5-5-high"
	const text = "continuation164-stage-cache-text"
	sig := syntheticAntigravityCAQS()
	cache.ClearSignatureCache(model)
	t.Cleanup(func() { cache.ClearSignatureCache(model) })
	ctx := antigravityCachedThinkingTestScope(t)
	if !cache.CacheSignatureBestEffort(ctx, model, text, "claude#"+sig) {
		t.Fatal("failed to seed scoped CAQS signature")
	}
	body := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking",` +
		`"thinking":"continuation164-stage-cache-text"},{"type":"text",` +
		`"text":"visible"}]},{"role":"user","content":"continue"}]}`)
	before, err := translator.TranslateRequestChecked(
		ctx,
		translator.FormatClaude,
		translator.FormatAntigravity,
		model,
		body,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(before, []byte(sig)) {
		t.Fatalf("direct registered converter did not recover cached signature: %s", before)
	}
	validated, err := validateAntigravityRequestSignatures(ctx, model, translator.FormatClaude, body)
	if err != nil {
		t.Fatal(err)
	}
	after, err := translator.TranslateRequestChecked(
		ctx,
		translator.FormatClaude,
		translator.FormatAntigravity,
		model,
		validated,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(after, []byte(sig)) {
		t.Fatalf("executor prevalidation removed supported cache recovery: %s", validated)
	}
}

func TestAntigravitySignatureScopeUsesGrantedIdentity(t *testing.T) {
	executor := NewAntigravityExecutor(&config.Config{})
	credential := antigravityCachedThinkingCredential(t)
	credential.CreatedAt = time.Unix(101, 0)
	credential.Metadata["refresh_token"] = "fixture-initial-grant"
	options := antigravityCachedThinkingOptions(false)
	req := core.Request{}
	initial := executor.antigravitySignatureScope(t.Context(), credential, req, options)
	if initial == "" {
		t.Fatal("selected credential did not bind a cache scope")
	}
	rotated := credential.Clone()
	rotated.Generation++
	rotated.Metadata["access_token"] = "fixture-new-access"
	if got := executor.antigravitySignatureScope(t.Context(), rotated, req, options); got != initial {
		t.Fatal("ordinary access token rotation changed scope")
	}
	for _, tc := range []struct {
		name     string
		mutate   func(*cliproxyauth.Auth, *core.Options)
		disabled bool
	}{
		{
			"grant", func(a *cliproxyauth.Auth, _ *core.Options) { a.Metadata["refresh_token"] = "fixture-new-grant" },
			false,
		},
		{"credential", func(a *cliproxyauth.Auth, _ *core.Options) { a.ID = "other-account" }, false},
		{
			"recreated", func(a *cliproxyauth.Auth, _ *core.Options) { a.CreatedAt = a.CreatedAt.Add(time.Second) },
			false,
		},
		{"project", func(a *cliproxyauth.Auth, _ *core.Options) { a.Metadata["project_id"] = "other-project" }, false},
		{
			"endpoint", func(a *cliproxyauth.Auth, _ *core.Options) {
				a.Attributes["base_url"] = "https://offline-endpoint.invalid"
			}, false,
		},
		{
			"proxy", func(a *cliproxyauth.Auth, _ *core.Options) { a.ProxyURL = "http://offline-proxy.invalid:8080" },
			false,
		},
		{
			"caller",
			func(_ *cliproxyauth.Auth, o *core.Options) { o.Metadata[core.CallerScopeMetadataKey] = "other-caller" },
			false,
		},
		{"unknown-provider", func(a *cliproxyauth.Auth, _ *core.Options) { a.Provider = "unknown" }, true},
		{"missing-caller", func(_ *cliproxyauth.Auth, o *core.Options) { o.Metadata = nil }, true},
		{"disabled", func(a *cliproxyauth.Auth, _ *core.Options) { a.Disabled = true }, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				auth, opts := credential.Clone(), antigravityCachedThinkingOptions(false)
				tc.mutate(auth, &opts)
				if got := executor.antigravitySignatureScope(
					t.Context(), auth, req, opts,
				); got == initial || (got == "") != tc.disabled {
					t.Fatal("changed credential boundary produced an unexpected scope")
				}
			},
		)
	}
}

func TestAntigravitySignatureScopeFollowsHomeRefreshSnapshot(t *testing.T) {
	const model = "claude-opus-5-5-high"
	const text = "known reasoning"
	const incoming = (`{"messages":[{"role":"user","content":"hello"},{` +
		`"role":"assistant","content":[{"type":"thinking",`) +
		`"thinking":"known reasoning"},{"type":"text","text":"previous answer"}]},{"role":"user","content":"next"}]}`
	sig := syntheticAntigravityCAQS()
	for _, change := range []string{"same-grant", "changed-grant", "changed-project", "changed-endpoint"} {
		t.Run(
			change, func(t *testing.T) {
				executor := NewAntigravityExecutor(&config.Config{Home: config.HomeConfig{Enabled: true}})
				auth := antigravityCachedThinkingCredential(t)
				auth.AssignIndex("fixture-index")
				auth.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
				auth.Metadata["refresh_token"] = "fixture-initial-grant"
				refreshed := auth.Clone()
				refreshed.Metadata["access_token"] = "fixture-new-access"
				switch change {
				case "changed-grant":
					refreshed.Metadata["refresh_token"] = "fixture-new-grant"
				case "changed-project":
					refreshed.Metadata["project_id"] = "fixture-new-project"
				case "changed-endpoint":
					refreshed.Attributes["base_url"] = "https://offline-endpoint.invalid"
				}
				payload, err := json.Marshal(homeRefreshAuthEnvelope{Auth: *refreshed})
				if err != nil {
					t.Fatal(err)
				}
				home := &testHomeRefreshClient{heartbeat: true, payload: payload}
				originalHome := currentHomeRefreshClient
				currentHomeRefreshClient = func() homeRefreshClient { return home }
				t.Cleanup(func() { currentHomeRefreshClient = originalHome })
				request := core.Request{Model: model, Payload: []byte(incoming)}
				opts := antigravityCachedThinkingOptions(false)
				ctx := t.Context()
				initialScope := executor.antigravitySignatureScope(ctx, auth, request, opts)
				if !cache.CacheSignatureBestEffort(
					cache.WithSignatureCacheScope(ctx, initialScope, false), model, text, sig,
				) {
					t.Fatal("failed to seed pre-refresh credential cache")
				}
				prepared, err := executor.prepareAntigravitySignedRequest(ctx, auth, &request, opts, model, false)
				if err != nil || prepared.token != "fixture-new-access" || home.index != "fixture-index" {
					t.Fatalf("credential refresh did not prepare the translated request: %v", err)
				}
				want := ""
				if change == "same-grant" {
					want = sig
				}
				if got := gjson.GetBytes(
					prepared.translated, "request.contents.1.parts.0.thoughtSignature",
				).String(); got != want {
					t.Fatal("wire request read the wrong credential's cache")
				}
				if got, err := cache.GetCachedSignatureRequired(prepared.ctx, model, text); err != nil || got != want {
					t.Fatalf("response context read the wrong credential's cache: %v", err)
				}
			},
		)
	}
}

func TestAntigravitySignatureSanitizeKeepsSafeRequestDiagnostics(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4-5-thinking", "gemini-2.5-pro"} {
		for _, mode := range []string{"invalid", "missing", "unchanged", "info-level", "other-source"} {
			t.Run(
				model+"/"+mode, func(t *testing.T) {
					output := captureSignatureDiagnostics(t, mode)
					signatureValue := "synthetic-private-signature"
					if mode == "missing" {
						signatureValue = ""
					}
					content := `{"type":"thinking","thinking":"private reasoning text",` +
						`"signature":"` + signatureValue + `"},`
					if mode == "unchanged" {
						content = ""
					}
					payload := []byte(
						`{"api_key":"synthetic-private-token",` +
							(`"messages":[{"role":"assistant","content":` +
								`[`) +
							content +
							(`{"type":"text","text":` +
								`"retained content"}]}]` +
								`}`),
					)
					before := bytes.Clone(payload)
					from := translator.FormatClaude
					if mode == "other-source" {
						from = translator.FormatOpenAI
					}
					ctx := logging.WithRequestID(t.Context(), "synthetic-antigravity-request-id")
					got, err := validateAntigravityRequestSignatures(ctx, model, from, payload)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(payload, before) || !bytes.Contains(got, []byte("retained content")) {
						t.Fatal("signature cleanup changed the caller payload or removed text")
					}
					cachedBypass := mode == "missing" && model == "gemini-2.5-pro"
					if cachedBypass &&
						gjson.GetBytes(
							got, "messages.0.content.0.signature",
						).String() != signature.GeminiSkipThoughtSignatureValidator {
						t.Fatalf("Gemini cache-miss signature changed: %s", got)
					}
					if mode != "other-source" && !cachedBypass &&
						bytes.Contains(got, []byte(`"type":"thinking"`)) {
						t.Fatalf("incompatible thinking remains: %s", got)
					}
					entries := signatureDiagnostics(t, output)
					if mode == "unchanged" || mode == "info-level" || mode == "other-source" || cachedBypass {
						if len(entries) != 0 {
							t.Fatalf("unexpected diagnostics: %s", output.Bytes())
						}
						return
					}
					if len(entries) != 1 {
						t.Fatalf("want one cleanup summary, got %d: %s", len(entries), output.Bytes())
					}
					target, stage, reason := "claude", "prefix_cleanup", "empty_or_non_claude_signature"
					if model == "gemini-2.5-pro" {
						target, stage, reason = "gemini", "provider_cleanup", "empty_or_non_gemini_signature"
					}
					for key, want := range map[string]any{
						"request_id": "synthetic-antigravity-request-id", "executor": "antigravity",
						"target_provider": target, "target_model": model, "stage": stage, "reason": reason,
						"action": "drop_thinking_blocks", "count": float64(1),
						"before_thinking_blocks": float64(1), "after_thinking_blocks": float64(0),
					} {
						if entries[0][key] != want {
							t.Fatalf("%s=%v, want %v: %s", key, entries[0][key], want, output.Bytes())
						}
					}
					for _, private := range []string{
						"synthetic-private-signature", "private reasoning text", "retained content",
						"synthetic-private-token",
					} {
						if strings.Contains(output.String(), private) {
							t.Fatalf("private request content appeared in diagnostics: %q", private)
						}
					}
				},
			)
		}
	}
}

func hasAntigravityCachedThinking(wire []byte, text, signature string) bool {
	for _, content := range gjson.GetBytes(wire, "request.contents").Array() {
		for _, part := range content.Get("parts").Array() {
			if part.Get("thought").Bool() && part.Get("text").String() == text &&
				part.Get("thoughtSignature").String() == signature {
				return true
			}
		}
	}
	return false
}

func captureSignatureDiagnostics(t *testing.T, mode string) *bytes.Buffer {
	t.Helper()
	logger := log.StandardLogger()
	oldOutput, oldFormatter, oldLevel := logger.Out, logger.Formatter, logger.GetLevel()
	var output bytes.Buffer
	logger.SetOutput(&output)
	logger.SetFormatter(&log.JSONFormatter{DisableTimestamp: true})
	logger.SetLevel(log.DebugLevel)
	if mode == "info-level" {
		logger.SetLevel(log.InfoLevel)
	}
	t.Cleanup(
		func() {
			logger.SetOutput(oldOutput)
			logger.SetFormatter(oldFormatter)
			logger.SetLevel(oldLevel)
		},
	)
	return &output
}

func signatureDiagnostics(t *testing.T, output *bytes.Buffer) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for line := range bytes.SplitSeq(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		if gjson.GetBytes(line, "component").String() != "signature_sanitizer" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
	return entries
}
