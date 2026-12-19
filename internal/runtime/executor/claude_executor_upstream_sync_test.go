package executor

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestClaudeUpstreamFirstPartyHeadersAndFinalCacheTTL(t *testing.T) {
	for _, tc := range []struct {
		name, base, mode, ttl, callerTTL string
		firstParty                       bool
	}{
		{"default", "https://api.anthropic.com", "", "", "", true},
		{"configured-5m", "https://api.anthropic.com", "", "5m", "", true},
		{"explicit-5m", "https://api.anthropic.com", "", "1h", "5m", true},
		{"explicit-1h", "https://api.anthropic.com", "", "5m", "1h", true},
		{"custom", "https://claude.example.invalid", "always", "1h", "", false},
		{"never", "https://api.anthropic.com", "never", "1h", "", false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				cfg := &config.Config{}
				cfg.Claude.CloakCacheTTL = tc.ttl
				auth := fingerprintAuth("claude-code-cli", tc.base)
				auth.ID = t.Name()
				if tc.mode != "" {
					auth.Attributes["cloak_mode"] = tc.mode
				}
				payload := []byte(fingerprintPayload)
				if tc.callerTTL != "" {
					var err error
					payload, err = sjson.SetRawBytes(
						payload, "messages.0.content",
						[]byte(`[{"type":"text","text":"caller-cache",`+
							`"cache_control":{"type":"ephemeral","ttl":"`+tc.callerTTL+`"}}]`),
					)
					if err != nil {
						t.Fatal(err)
					}
				}
				opts := fingerprintOptions()
				opts.Headers.Set("X-Claude-Code-Prompt-Id", "untrusted")
				opts.Headers.Set("X-Claude-Code-Sandy-Plover", "untrusted")
				opts.Headers.Set("X-Claude-Code-Request-Class", "untrusted")
				p, err := NewClaudeExecutor(cfg).prepareClaudeRequest(
					t.Context(), auth, fingerprintRequest(string(payload)), opts, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(p.httpReq.Body)
				if err != nil {
					t.Fatal(err)
				}
				headers := p.httpReq.Header
				if tc.firstParty {
					if headers.Get("X-Claude-Code-Request-Class") != "main" ||
						headers.Get("X-Claude-Code-Sandy-Plover") != "[]" ||
						headers.Get("X-Claude-Code-Prompt-Id") == "" ||
						headers.Get("X-Claude-Code-Prompt-Id") == "untrusted" {
						t.Fatalf("first-party headers=%v", headers)
					}
					billing := gjson.GetBytes(body, "system.0.text").String()
					if !strings.Contains(billing, "cc_prompt_index=0;") || !strings.Contains(
						billing, "cc_turn_index=1;",
					) || !strings.Contains(billing, "cc_turn_origin=human;") {
						t.Fatalf("billing counters missing: %s", body)
					}
					beta := headers.Get("Anthropic-Beta")
					if strings.Contains(beta, claudeExtendedCacheTTLBeta) != helps.ClaudePayloadHas1hTTL(body) {
						t.Fatalf("extended TTL Beta mismatch: %s body=%s", beta, body)
					}
					if !strings.Contains(beta, claudeToolProvenanceBeta) {
						t.Fatalf("provenance Beta missing: %s", beta)
					}
				} else {
					for _, key := range []string{
						"X-Claude-Code-Request-Class", "X-Claude-Code-Prompt-Id", "X-Claude-Code-Sandy-Plover",
					} {
						if headers.Get(key) != "" {
							t.Fatalf("%s unexpectedly set: %v", key, headers)
						}
					}
				}
				if tc.callerTTL != "" {
					found := false
					forEachClaudeCacheControlBlock(
						body, func(_ string, block gjson.Result) {
							if block.Get("text").Str == "caller-cache" {
								found = true
								if block.Get("cache_control.ttl").Str != tc.callerTTL {
									t.Fatalf("caller TTL changed: %s", block.Raw)
								}
							}
						},
					)
					if !found {
						t.Fatal("caller marker lost")
					}
				}
				if tc.ttl == "5m" && tc.callerTTL != "1h" && helps.ClaudePayloadHas1hTTL(body) {
					t.Fatalf("configured 5m generated one-hour marker: %s", body)
				}
			},
		)
	}
}

func TestClaudeUpstreamCachePreservesExplicitMarkersBeforeBudget(t *testing.T) {
	original := []byte(`{"tools":[{"name":"caller","input_schema":{"type":"object"},` +
		`"cache_control":{"type":"ephemeral","ttl":"5m"}}],` +
		`"system":[{"type":"text","text":"generated","cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"last",` +
		`"cache_control":{"type":"ephemeral"}}]}]}`)
	source := []byte(`{"tools":[{"name":"caller","input_schema":{"type":"object"},` +
		`"cache_control":{"type":"ephemeral","ttl":"5m"}}]}`)
	result := upgradeClaudeCacheControlTTL(original, "1h", source)
	if gjson.GetBytes(result, "tools.0.cache_control.ttl").Str != "5m" || helps.ClaudePayloadHas1hTTL(result) {
		t.Fatalf("5m choice lost: %s", result)
	}
	source = []byte(`{"tools":[{"name":"evicted","input_schema":{"type":"object"},` +
		`"cache_control":{"type":"ephemeral","ttl":"5m"}}]}`)
	result = upgradeClaudeCacheControlTTL(
		[]byte(`{"system":[{"type":"text","text":"generated","cache_control":{"type":"ephemeral"}}]}`), "1h", source,
	)
	if helps.ClaudePayloadHas1hTTL(result) {
		t.Fatalf("evicted caller choice lost: %s", result)
	}
	mixed := []byte(`{"system":[{"type":"text","text":"generated","cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"explicit",` +
		`"cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`)
	result = upgradeClaudeCacheControlTTL(mixed, "5m", mixed)
	if gjson.GetBytes(result, "messages.0.content.0.cache_control.ttl").Str != "1h" {
		t.Fatalf("explicit 1h removed: %s", result)
	}
}

func TestClaudeUpstreamCountCustomMidConversationSystem(t *testing.T) {
	for _, content := range []string{`"system reminder"`, `[{"type":"text","text":"system reminder"}]`} {
		body := fmt.Sprintf(
			`{"messages":[{"role":"user","content":"hello"},{"role":"system","content":%s},`+
				`{"role":"assistant","content":"answer"}]}`,
			content,
		)
		auth := fingerprintAuth("native", "https://claude.example.invalid")
		result, err := NewClaudeExecutor(&config.Config{DisableClaudeCloakMode: true}).CountTokens(
			t.Context(), auth, cliproxyexecutor.Request{Model: "claude-opus-4-7", Payload: []byte(body)},
			cliproxyexecutor.Options{SourceFormat: translator.FormatClaude},
		)
		if err != nil {
			t.Fatal(err)
		}
		if gjson.GetBytes(result.Payload, "input_tokens").Int() <= 0 {
			t.Fatalf("local count=%s", result.Payload)
		}
	}
}

func TestClaudeUpstreamRateLimitHeadersAreSafeCopies(t *testing.T) {
	headers := http.Header{
		"anthropic-ratelimit-requests-limit": {"10", "20"}, "Anthropic-Ratelimit-Tokens-Remaining": {"0"},
		"Set-Cookie": {"private"}, "Authorization": {"private"}, "X-Request-Id": {"private"}, "Retry-After": {"30"},
	}
	err := classifyClaudeUpstreamError(
		429, []byte(`{"error":{"type":"rate_limit_error","message":"limited"}}`), false, headers,
	)
	var exposed interface{ Headers() http.Header }
	if !errors.As(err, &exposed) {
		t.Fatal("429 safe header interface missing")
	}
	first := exposed.Headers()
	if !slices.Equal(first.Values("Anthropic-Ratelimit-Requests-Limit"), []string{"10", "20"}) || len(first) != 2 {
		t.Fatalf("filtered headers=%v", first)
	}
	//lint:ignore SA1008 Mutate the original lowercase map entry to verify the exposed headers are isolated.
	headers["anthropic-ratelimit-requests-limit"][0] = "changed"
	first["Anthropic-Ratelimit-Requests-Limit"][0] = "changed again"
	if got := exposed.Headers().Get("Anthropic-Ratelimit-Requests-Limit"); got != "10" {
		t.Fatalf("header alias leaked: %q", got)
	}
}

func TestClaudeUpstreamStableBillingVersionKeepsUnknownFingerprint(t *testing.T) {
	original := []byte(`{"messages":[{"role":"user","content":"synthetic"}]}`)
	version := "2.1.281"
	billing := generateClaudeBillingHeader(true, version, claudeBillingFingerprintMessageText(original), "sdk-ts", "")
	body, err := sjson.SetRawBytes(original, "system", []byte(`[{}]`))
	if err != nil {
		t.Fatal(err)
	}
	body, err = sjson.SetBytes(body, "system.0.text", billing)
	if err != nil {
		t.Fatal(err)
	}
	profile := helps.ClaudeDeviceProfile{UserAgent: "claude-cli/2.1.280 (external, cli)"}
	result, err := stabilizeClaudeBillingVersion(body, original, profile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(
		gjson.GetBytes(result, "system.0.text").Str,
		"cc_version=2.1.280."+computeClaudeFingerprint("synthetic", "2.1.280"),
	) {
		t.Fatalf("billing version mismatch: %s", result)
	}
	unknown := []byte(strings.Replace(string(body), computeClaudeFingerprint("synthetic", version), "unknown", 1))
	result, err = stabilizeClaudeBillingVersion(unknown, original, profile)
	if err != nil || string(result) != string(unknown) {
		t.Fatalf("unknown fingerprint rewritten: %s err=%v", result, err)
	}
}
