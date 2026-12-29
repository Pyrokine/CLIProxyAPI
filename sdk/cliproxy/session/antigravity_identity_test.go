package session

import (
	"net/http"
	"strings"
	"testing"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestGoogleSessionInstructionAndLabels(t *testing.T) {
	const id = "1234abcd-1234-4bcd-1234-123456789abc"
	const parts = `{"parts":[{"text":"Artifact Directory Path: C:\\data\\Brain\\` + id + `\\"},
		{"text":"App Data Directory: C:\\data\r\nConversation\u0020ID: 1234ABCD-1234-4BCD-1234-123456789ABC"}]}`
	const system = `"systemInstruction":` + parts
	for _, tc := range []struct {
		name, body, expected string
		headers              http.Header
	}{
		{"direct", `{` + system + `}`, "agy:" + id, nil},
		{"nested", `{"request":{"system_instruction":` + parts + `}}`, "agy:" + id, nil},
		{"explicit header", `{` + system + `}`, "agy:direct", http.Header{"X-Http-Session-Id": {"direct"}}},
		{"body", `{"request":{` + system + `,"sessionId":"explicit"}}`, "session:explicit", nil},
		{"conversation", `{` + system + `,"conversation":{"id":"explicit"}}`, "conv:explicit", nil},
		{"nested conversation", `{"request":{` + system + `,"conversation_id":"explicit"}}`, "conv:explicit", nil},
		{"cache group", `{` + system + `,"prompt_cache_key":"shared"}`, "agy:" + id, nil},
		{"cascade", `{` + system + `,"labels":{"cascade_id":"cascade"}}`, "session:cascade", nil},
		{"vertex", `{"request":{"labels":{"conversation_id":"vertex"}}}`, "conv:vertex", nil},
		{
			"agent", `{"request":{"session_id":"explicit","metadata":{"agent_id":"a"},` + system + `}}`,
			"session:explicit:agent:a", nil,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				body := []byte(tc.body)
				info, ok := ExtractSessionInfo(tc.headers, body, nil)
				if !ok || info.SessionID != tc.expected {
					t.Fatalf("session = %+v, want %q", info, tc.expected)
				}
				req, opts := Enrich(
					cliproxyexecutor.Request{Payload: body}, cliproxyexecutor.Options{
						Headers:  tc.headers,
						Metadata: map[string]any{cliproxyexecutor.LCPAffinitySessionIDMetadataKey: "lcp:old"},
					},
				)
				for _, metadata := range []map[string]any{req.Metadata, opts.Metadata} {
					if metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] != tc.expected ||
						DerivedID(metadata) != "" {
						t.Fatalf("wrong canonical identity: %v", metadata)
					}
				}
			},
		)
	}
	fork, ok := ExtractSessionInfo(nil, []byte(`{"forkSource":{"sessionId":"parent"},`+system+`}`), nil)
	if !ok || !fork.IsFork || fork.IsSubagent || fork.ParentSessionID != "agy:parent" {
		t.Fatalf("lost body fork: %+v", fork)
	}
}

func TestAntigravityInstructionRequiresConsistentSystemFields(t *testing.T) {
	const id = "1234abcd-1234-4bcd-1234-123456789abc"
	const app = `App Data Directory: /sample\n`
	const conversation = `Conversation ID: ` + id + `\n`
	const path = `Artifact Directory Path: /sample/brain/` + id
	const block = app + conversation + path
	for _, text := range []string{
		`{"contents":[{"role":"user","parts":[{"text":"` + block + `"}]}]}`,
		`{"system":"` + conversation + path + `"}`,
		`{"instructions":"` + app + strings.Repeat(`gap\n`, 21) + conversation + path + `"}`,
		`{"system":"` + app + conversation + strings.Replace(path, "brain", "notbrain", 1) + `"}`,
		`{"system":"` + app + conversation + strings.Replace(path, "1234abcd", "abcd1234", 1) + `"}`,
		`{"system":"` + block + `","instructions":"` + strings.ReplaceAll(block, "1234abcd", "abcd1234") + `"}`,
		`{"systemInstruction":null,"systemInstruction":"` + block + `"}`,
		`{"request":{},"request":{"systemInstruction":"` + block + `"}}`,
		`{"systemInstruction":{"parts":[{"text":"x","text":"` + block + `"}]}}`,
		`{"labels":{"conversation_id":{"bad":"value"}}}`,
	} {
		body := []byte(text)
		if info, ok := ExtractSessionInfo(nil, body, nil); ok || hasExplicitSession(nil, body) {
			t.Errorf("unexpected identity %+v in %s", info, text)
		}
	}
}
