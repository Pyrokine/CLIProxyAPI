package cache

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	log "github.com/sirupsen/logrus"
)

func TestSignatureRequiredHomeKeepsOriginalKeyAndSlidingTTL(t *testing.T) {
	client := newFakeCodexReasoningReplayKVClient()
	ctx := home.WithClientScope(t.Context(), home.ClientScope{Client: client, ID: "signature-service", Enabled: true})
	const text = "secret-value"
	signature := strings.Repeat("signature", 8)
	if !CacheSignatureBestEffort(ctx, testModelName, text, signature) {
		t.Fatal("Home signature write failed")
	}
	key := "cpa:signature:claude:" + home.HashKeyPart(text)
	if string(client.values[key]) != signature || client.lastSetTTL != signatureCacheTTL {
		t.Fatalf("value=%q TTL=%s", client.values[key], client.lastSetTTL)
	}
	got, err := GetCachedSignatureRequired(ctx, testModelName, text)
	if err != nil || got != signature || client.expireCount != 1 || client.lastExpireTTL != signatureCacheTTL {
		t.Fatalf("signature=%q error=%v expiry count=%d TTL=%s", got, err, client.expireCount, client.lastExpireTTL)
	}
	if err := DeleteCachedSignatureRequired(ctx, testModelName, text); err != nil || client.delCount != 1 {
		t.Fatalf("delete error=%v calls=%d", err, client.delCount)
	}
	if got, err := GetCachedSignatureRequired(ctx, testModelName, text); got != "" || err != nil {
		t.Fatalf("deleted signature=%q error=%v", got, err)
	}
	if got, err := GetCachedSignatureRequired(
		ctx, "gemini-3-pro-preview", text,
	); got != "skip_thought_signature_validator" || err != nil {
		t.Fatalf("Gemini miss=%q error=%v", got, err)
	}
}

func TestSignatureRequiredHomeErrorsRemainVisibleAndLogsHideValues(t *testing.T) {
	var output bytes.Buffer
	previous := log.StandardLogger().Out
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	sentinel := errors.New("ERR home kv unavailable")
	const text = "cpa:test:secret-key"
	signature := strings.Repeat("secret-value", 8)
	for _, operation := range []string{"get", "expire", "delete", "set"} {
		t.Run(
			operation, func(t *testing.T) {
				client := newFakeCodexReasoningReplayKVClient()
				client.values["cpa:signature:claude:"+home.HashKeyPart(text)] = []byte(signature)
				ctx := home.WithClientScope(t.Context(), home.ClientScope{Client: client, Enabled: true})
				var err error
				switch operation {
				case "get":
					client.getErr = sentinel
					_, err = GetCachedSignatureRequired(ctx, testModelName, text)
				case "expire":
					client.expireErr = sentinel
					_, err = GetCachedSignatureRequired(ctx, testModelName, text)
				case "delete":
					client.delErr = sentinel
					err = DeleteCachedSignatureRequired(ctx, testModelName, text)
				case "set":
					client.setErr = sentinel
					if CacheSignatureBestEffort(ctx, testModelName, text, signature) {
						t.Fatal("failed Home write reported success")
					}
					return
				}
				if !errors.Is(err, sentinel) {
					t.Fatalf("%s error=%v, want original error", operation, err)
				}
			},
		)
	}
	if got := output.String(); !strings.Contains(got, "prefix=cpa:signature:*") ||
		strings.Contains(got, text) || strings.Contains(got, "secret-value") {
		t.Fatalf("signature failure log exposed input or omitted prefix: %s", got)
	}
}

func TestSignatureHomeMissAndWriteFailureKeepLocalStateSeparate(t *testing.T) {
	ClearSignatureCache("")
	t.Cleanup(func() { ClearSignatureCache("") })
	const scopeID = "signature-no-fallback"
	local := home.WithClientScope(t.Context(), home.ClientScope{ID: scopeID})
	signature := strings.Repeat("local-signature", 5)
	if !CacheSignatureBestEffort(local, testModelName, "same-text", signature) {
		t.Fatal("local precondition failed")
	}
	client := newFakeCodexReasoningReplayKVClient()
	remote := home.WithClientScope(t.Context(), home.ClientScope{ID: scopeID, Client: client, Enabled: true})
	if got, err := GetCachedSignatureRequired(remote, testModelName, "same-text"); got != "" || err != nil {
		t.Fatalf("Home miss read local signature: %q, %v", got, err)
	}
	client.setErr = errors.New("ERR home kv unavailable")
	if CacheSignatureBestEffort(remote, testModelName, "same-text", strings.Repeat("replacement", 6)) {
		t.Fatal("failed Home write reported success")
	}
	if got, err := GetCachedSignatureRequired(local, testModelName, "same-text"); got != signature || err != nil {
		t.Fatalf("failed Home write changed local state: %q, %v", got, err)
	}
	ClearSignatureCache(testModelName)
	if client.delCount != 0 {
		t.Fatal("local group clear issued a remote prefix delete")
	}
}

func TestSignatureRequiredLocalScopesRemainIndependent(t *testing.T) {
	ClearSignatureCache("")
	t.Cleanup(func() { ClearSignatureCache("") })
	var contexts = []home.ClientScope{{ID: "service-a"}, {ID: "service-b"}}
	for index, scope := range contexts {
		ctx := home.WithClientScope(t.Context(), scope)
		signature := strings.Repeat(string(rune('a'+index)), 64)
		if !CacheSignatureBestEffort(ctx, testModelName, "same-text", signature) {
			t.Fatal("local write failed")
		}
		if got, err := GetCachedSignatureRequired(ctx, testModelName, "same-text"); err != nil || got != signature {
			t.Fatalf("scope=%s signature=%q error=%v", scope.ID, got, err)
		}
	}
	first := home.WithClientScope(t.Context(), contexts[0])
	if got, err := GetCachedSignatureRequired(
		first, testModelName, "same-text",
	); err != nil || got != strings.Repeat("a", 64) {
		t.Fatalf("second service replaced first signature: %q, %v", got, err)
	}
	if err := DeleteCachedSignatureRequired(first, testModelName, "same-text"); err != nil {
		t.Fatal(err)
	}
	second := home.WithClientScope(t.Context(), contexts[1])
	if got, err := GetCachedSignatureRequired(
		second, testModelName, "same-text",
	); err != nil || got != strings.Repeat("b", 64) {
		t.Fatalf("first delete changed second service: %q, %v", got, err)
	}
	ClearSignatureCache(testModelName)
	if got, err := GetCachedSignatureRequired(second, testModelName, "same-text"); err != nil || got != "" {
		t.Fatalf("group clear left scoped signature: %q, %v", got, err)
	}
}

func TestSignatureCacheCredentialAndServiceIsolation(t *testing.T) {
	const text = "same thinking on two grants"
	first, second, legacy := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("l", 64)
	for _, useHome := range []bool{false, true} {
		name := "local"
		if useHome {
			name = "home"
		}
		t.Run(
			name, func(t *testing.T) {
				client := newFakeCodexReasoningReplayKVClient()
				service := home.WithClientScope(
					t.Context(), home.ClientScope{ID: t.Name(), Client: client, Enabled: useHome},
				)
				otherService := home.WithClientScope(
					t.Context(), home.ClientScope{ID: "other-" + t.Name(), Client: client, Enabled: useHome},
				)
				ctxA := WithSignatureCacheScope(service, "grant-a", false)
				ctxB := WithSignatureCacheScope(service, "grant-b", false)
				for _, entry := range []struct {
					ctx   context.Context
					value string
				}{{ctxA, first}, {ctxB, second}, {service, legacy}} {
					if !CacheSignatureBestEffort(entry.ctx, testModelName, text, entry.value) {
						t.Fatal("failed to write signature")
					}
				}
				check := func(ctx context.Context, model, want string) {
					t.Helper()
					if got, err := GetCachedSignatureRequired(ctx, model, text); err != nil || got != want {
						t.Fatalf("model %q signature=%q, err=%v, want %q", model, got, err, want)
					}
				}
				check(ctxA, "  Claude-Opus-4-6  ", first)
				check(ctxB, testModelName, second)
				check(WithSignatureCacheScope(otherService, "grant-a", false), testModelName, "")
				check(service, testModelName, legacy)
				check(RequireSignatureCacheScope(service), testModelName, "")
				check(ctxA, "custom-claude", "")
				if err := DeleteCachedSignatureRequired(ctxA, testModelName, text); err != nil {
					t.Fatal(err)
				}
				check(ctxA, testModelName, "")
				check(ctxB, testModelName, second)
				check(service, testModelName, legacy)
			},
		)
	}
}

func TestSignatureCacheEmptyScopeAndHomeErrors(t *testing.T) {
	const text = "synthetic thought"
	const gemini = "  Gemini-2.5-Pro "
	const sentinel = "skip_thought_signature_validator"
	client := newFakeCodexReasoningReplayKVClient()
	client.getErr = errors.New("fixture Home unavailable")
	service := home.WithClientScope(t.Context(), home.ClientScope{Client: client, ID: t.Name(), Enabled: true})
	for _, ctx := range []context.Context{
		RequireSignatureCacheScope(service), WithSignatureCacheScope(service, "", false),
	} {
		for _, thinking := range []string{"", text} {
			if got, err := GetCachedSignatureRequired(ctx, gemini, thinking); err != nil || got != sentinel {
				t.Fatalf("Gemini empty-scope signature=%q, error=%v", got, err)
			}
		}
		if got, err := GetCachedSignatureRequired(ctx, "custom-gemini", text); err != nil || got != "" {
			t.Fatalf("unrecognized family signature=%q, error=%v", got, err)
		}
		if CacheSignatureBestEffort(ctx, gemini, text, strings.Repeat("s", 64)) {
			t.Fatal("missing credential scope accepted a write")
		}
		if err := DeleteCachedSignatureRequired(ctx, gemini, text); err != nil {
			t.Fatal(err)
		}
	}
	if client.getCount != 0 || client.setCount != 0 || client.delCount != 0 {
		t.Fatal("empty scope issued a KV operation")
	}
	local := home.WithClientScope(t.Context(), home.ClientScope{ID: t.Name()})
	if !CacheSignatureBestEffort(
		WithSignatureCacheScope(local, "grant-a", false), gemini, text, strings.Repeat("s", 64),
	) {
		t.Fatal("failed to seed local cache")
	}
	ctx := WithSignatureCacheScope(service, "grant-a", false)
	got, err := GetCachedSignatureRequired(ctx, gemini, text)
	var requestErr signatureKVError
	if got != "" || !errors.Is(err, client.getErr) || !errors.As(err, &requestErr) ||
		requestErr.StatusCode() != http.StatusServiceUnavailable || !requestErr.IsRequestScoped() {
		t.Fatalf("scoped Home failure returned signature=%q, error=%v", got, err)
	}
}

func TestSignatureCacheReadOnlyLeavesTTLAndValueUnchanged(t *testing.T) {
	const text = "synthetic read-only thought"
	const grant = "current-grant"
	value := strings.Repeat("s", 64)
	t.Run(
		"home", func(t *testing.T) {
			client := newFakeCodexReasoningReplayKVClient()
			service := home.WithClientScope(t.Context(), home.ClientScope{Client: client, ID: t.Name(), Enabled: true})
			ctx := WithSignatureCacheScope(service, grant, false)
			if !CacheSignatureBestEffort(ctx, testModelName, text, value) {
				t.Fatal("failed to seed Home cache")
			}
			readOnly := WithSignatureCacheScope(service, grant, true)
			if got, err := GetCachedSignatureRequired(readOnly, testModelName, text); err != nil || got != value {
				t.Fatalf("read-only value=%q, error=%v", got, err)
			}
			if CacheSignatureBestEffort(readOnly, testModelName, text, strings.Repeat("x", 64)) {
				t.Fatal("read-only cache accepted a write")
			}
			if err := DeleteCachedSignatureRequired(readOnly, testModelName, text); err != nil {
				t.Fatal(err)
			}
			if client.expireCount != 0 || client.setCount != 1 || client.delCount != 0 {
				t.Fatal("read-only scope mutated Home")
			}
		},
	)
	t.Run(
		"local", func(t *testing.T) {
			ctx := WithSignatureCacheScope(t.Context(), grant, false)
			if !CacheSignatureBestEffort(ctx, testModelName, text, value) {
				t.Fatal("failed to seed local cache")
			}
			group, _, _ := signatureCacheKey(ctx, testModelName)
			stored, _ := signatureCache.Load(group)
			bucket := stored.(*groupCache)
			key := home.HashKeyPart(text)
			bucket.mu.Lock()
			timestamp := time.Now().Add(-time.Hour)
			bucket.entries[key] = signatureEntry{Signature: value, Timestamp: timestamp}
			bucket.mu.Unlock()
			readOnly := WithSignatureCacheScope(t.Context(), grant, true)
			if got, err := GetCachedSignatureRequired(readOnly, testModelName, text); err != nil || got != value {
				t.Fatalf("read-only value=%q, error=%v", got, err)
			}
			bucket.mu.RLock()
			got := bucket.entries[key].Timestamp
			bucket.mu.RUnlock()
			if got != timestamp {
				t.Fatal("read-only lookup extended local expiry")
			}
		},
	)
}
