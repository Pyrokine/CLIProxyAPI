package redisqueue

import (
	"encoding/json"
	"strings"
	"testing"

	internallogging "github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

func TestUsageQueueObservedTransport(t *testing.T) {
	withEnabledQueue(
		t, func() {
			plugin := newUsagePlugin()
			const base = "https://private-user:private-pass@configured.invalid/v1?setting=private-setting"
			for _, tc := range []struct{ target, source, origin, path, transport string }{
				{
					"https://private-user:private-pass@[::1]:8443/test%2Fwest/messages" +
						"?extra=private-data#private-fragment",
					"http_response_request_url", "https://[::1]:8443", "/test%2Fwest/messages", "http",
				},
				{
					"wss://search.invalid/backend-api/codex/responses?token=private-token",
					"ws_handshake_request_url", "wss://search.invalid", "/backend-api/codex/responses", "websocket",
				},
				{
					"https://bridge.invalid/v1beta/models/demo:generateContent?alt=sse",
					"bridge_final_url", "https://bridge.invalid", "/v1beta/models/demo:generateContent",
					"websocket_relay",
				},
			} {
				plugin.HandleUsage(
					t.Context(), coreusage.Record{
						BaseURL: base, UpstreamURL: tc.target,
						ResponseURL:       "https://private-identity@final.invalid/response?region=private-query",
						ResponseURLSource: tc.source,
					},
				)
				payload := popSinglePayload(t)
				for field, want := range map[string]string{
					"base_url": "https://configured.invalid/v1", "upstream_origin": tc.origin,
					"upstream_endpoint":  tc.path,
					"upstream_transport": tc.transport, "upstream_url": tc.origin + tc.path,
					"response_url_source": tc.source,
					"response_url":        "https://final.invalid/response", "response_url_status": "observed",
				} {
					requireStringField(t, payload, field, want)
				}
			}
			for _, target := range []string{
				"", "ftp://example.invalid/data", "https://api.invalid/v1/%73k-private/messages",
				"https://api.invalid/token/private", "https://api.invalid/name%40example.invalid",
				"https://api.invalid/%253Fprivate",
			} {
				plugin.HandleUsage(t.Context(), coreusage.Record{BaseURL: base, UpstreamURL: target})
				payload := popSinglePayload(t)
				requireStringField(t, payload, "base_url", "https://configured.invalid/v1")
				for _, field := range []string{
					"upstream_origin", "upstream_url", "upstream_endpoint", "upstream_transport", "response_url",
				} {
					requireMissingField(t, payload, field)
				}
			}
		},
	)
}

func TestUsageQueueUsesOnlyObservedMethodAndTransport(t *testing.T) {
	withEnabledQueue(
		t, func() {
			plugin := newUsagePlugin()
			for _, tc := range []struct{ transport, url, method, endpoint string }{
				{"http", "https://example.invalid/test", "GET", "GET /test"},
				{"websocket_relay", "https://example.invalid/messages", "POST", "POST /messages"},
				{"websocket", "wss://example.invalid/search", "GET", "/search"},
				{"http", "https://example.invalid", "unknown", "/"},
			} {
				plugin.HandleUsage(
					t.Context(), coreusage.Record{
						Diagnosis: &coreusage.RequestDiagnosis{
							Attempts: []coreusage.RequestAttempt{
								{
									Transport: tc.transport, Method: tc.method, UpstreamURL: tc.url,
								},
							},
						},
					},
				)
				payload := popSinglePayload(t)
				requireStringField(t, payload, "upstream_endpoint", tc.endpoint)
				requireStringField(t, payload, "upstream_transport", tc.transport)
			}
			plugin.HandleUsage(
				t.Context(), coreusage.Record{
					UpstreamURL: "https://example.invalid/test",
					Diagnosis:   &coreusage.RequestDiagnosis{NotDispatched: true},
				},
			)
			payload := popSinglePayload(t)
			requireMissingField(t, payload, "upstream_url")
			requireMissingField(t, payload, "upstream_transport")
		},
	)
}

func TestUsageQueueUsesOpaqueSourceForAccountIdentity(t *testing.T) {
	withEnabledQueue(
		t, func() {
			ctx := internallogging.WithEndpoint(t.Context(), "POST /v1/responses?key=private-client")
			newUsagePlugin().HandleUsage(
				ctx, coreusage.Record{
					SourceKind: coreusage.CredentialSourceKindIdentity, Source: "private@example.invalid",
					AuthIndex:         "index-a",
					ResponseURLStatus: "no_response", UpstreamNextHopStatus: "not_reported",
				},
			)
			payload := popSinglePayload(t)
			requireStringField(t, payload, "source", "index-a")
			requireStringField(t, payload, "endpoint", "POST /v1/responses")
			requireStringField(t, payload, "response_url_status", "no_response")
			requireStringField(t, payload, "upstream_next_hop_status", "not_reported")
			requireMissingField(t, payload, "response_url")
			requireMissingField(t, payload, "auth_id")
			requireMissingField(t, payload, "account_id")
		},
	)
}

func TestUsageQueueKeepsEachObservedAttemptSeparate(t *testing.T) {
	withEnabledQueue(
		t, func() {
			diagnosis := &coreusage.RequestDiagnosis{
				Attempts: []coreusage.RequestAttempt{
					{
						UpstreamURL: "https://first.invalid/messages?prompt=private", Transport: "http",
						Outcome: "failed",
					},
					{
						UpstreamURL: "wss://last.invalid/responses?query=private", Transport: "websocket",
						Outcome: "completed",
					},
				},
			}
			plugin := newUsagePlugin()
			plugin.HandleUsage(t.Context(), coreusage.Record{Diagnosis: diagnosis})
			payload := popSinglePayload(t)
			requireStringField(t, payload, "upstream_transport", "websocket")
			requireStringField(t, payload, "upstream_url", "wss://last.invalid/responses")
			var got coreusage.RequestDiagnosis
			if err := json.Unmarshal(payload["diagnosis"], &got); err != nil || len(got.Attempts) != 2 ||
				got.Attempts[0].UpstreamURL != "https://first.invalid/messages" ||
				got.Attempts[1].UpstreamURL != "wss://last.invalid/responses" {
				t.Fatalf("wrong target in attempt sequence: %+v (%v)", got, err)
			}
			if !strings.Contains(diagnosis.Attempts[0].UpstreamURL, "?") {
				t.Fatal("queue modified the caller's record")
			}
			diagnosis.Attempts[1].UpstreamURL = "https://last.invalid/v1/api-keys/private"
			plugin.HandleUsage(t.Context(), coreusage.Record{Diagnosis: diagnosis})
			payload = popSinglePayload(t)
			requireMissingField(t, payload, "upstream_url")
			requireMissingField(t, payload, "upstream_transport")
			if strings.Contains(string(payload["diagnosis"]), "private") {
				t.Fatal("unsafe target in attempt details")
			}
		},
	)
}
