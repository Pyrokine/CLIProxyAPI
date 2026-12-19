package openai

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

func TestResponsesClientProductSnapshotPreservesOriginalHeaders(t *testing.T) {
	for _, tc := range []struct {
		header, product string
		codex, tools    bool
	}{
		{"User-Agent", "Fixture_App/1.2", true, true},
		{"Originator", "fixture_app", true, false},
		{"Originator", "fixture_app/1.1", true, false},
		{"User-Agent", "fixture_app_other/1.2", false, false},
		{"Originator", "other_fixture_app", false, false},
	} {
		t.Run(
			tc.header+"/"+tc.product, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				c.Request.Header.Set(tc.header, tc.product)
				cfg := &config.SDKConfig{CodexOptimizeMultiAgentV2: true}
				cfg.Client.Codex.ExtraUserAgents = []string{"fixture_app"}
				h := NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(cfg, nil))
				body := []byte(`{"tools":[{"type":"function","name":"send_message",` +
					`"parameters":{"properties":{"message":{"encrypted":true}}}}]}`)
				got := h.prepareCodexMultiAgentV2Tools(c, body)
				if gjson.GetBytes(got, "tools.0.parameters.properties.message.encrypted").Exists() == tc.tools {
					t.Fatalf("tool compatibility = %s", got)
				}
				h.UpdateClients(&config.SDKConfig{})
				data := make(chan coreexecutor.StreamChunk, 2)
				data <- coreexecutor.StreamChunk{
					Payload: []byte("event: response.metadata\ndata: " +
						`{"type":"response.metadata","marker":"fixture-metadata"}` + "\n\n" +
						"event: error\ndata: " + `{"type":"error","sequence_number":17,` +
						`"error":{"code":"invalid_value","message":"invalid field"}}` + "\n\n"),
				}
				data <- coreexecutor.StreamChunk{Terminal: true}
				close(data)
				h.forwardResponsesStreamChunks(c, c.Writer, func(error) {}, nil, data, nil)
				wire := recorder.Body.String()
				if strings.Contains(wire, "event: response.failed") != tc.codex ||
					strings.Contains(wire, "event: error") == tc.codex ||
					strings.Contains(wire, "fixture-metadata") != tc.codex ||
					!strings.Contains(wire, `"sequence_number":17`) || !strings.Contains(wire, `"invalid_value"`) {
					t.Fatalf("unexpected SSE: %s", wire)
				}
				if len(c.Request.Header) != 1 || c.GetHeader(tc.header) != tc.product {
					t.Fatalf("request rewritten: %v", c.Request.Header)
				}
				h.UpdateClients(nil)
				if next := h.prepareCodexMultiAgentV2Tools(c, body); !bytes.Equal(next, body) ||
					isCodexResponsesClientRequest(c, h.BaseAPIHandler) {
					t.Fatal("the next turn retained the old product configuration")
				}
			},
		)
	}
}

func TestResponsesClientTerminalErrorsUseMappedStatus(t *testing.T) {
	h := handlers.NewBaseAPIHandlers(&config.SDKConfig{CooldownStatusCode: 529}, nil)
	for _, codex := range []bool{false, true} {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		if codex {
			ctx.Request.Header.Set("Originator", "codex-tui")
		}
		msg := &handlers.ErrorMessage{
			StatusCode: 429, Error: coreauth.NewModelCooldownError("fixture", "codex", time.Minute),
		}
		if err := writeResponsesStreamTerminalError(h, ctx, msg); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rec.Body.String(), `"code":"internal_server_error"`) ||
			strings.Contains(rec.Body.String(), "response.failed") != codex || msg.StatusCode != 429 {
			t.Fatalf("codex=%t body=%s", codex, rec.Body)
		}
	}
}

func TestResponsesClientTOSFrameKeepsOnlyPublicDiagnostics(t *testing.T) {
	for _, kind := range []string{"error", "response.failed"} {
		frame := []byte("event: " + kind + "\ndata: " + `{"type":"` + kind + `","sequence_number":11,` +
			`"status":403,"error":{"code":"tos_violation","message":"fixture-private",` +
			`"metadata":{"plt":"fixture-private"}}}` + "\n\n")
		acc := newResponsesSSEFrameAccumulator()
		var out bytes.Buffer
		writer := responsesStreamFrameWriter{writer: &out, codexClient: true}
		writer.writeFrames(acc.AddChunk(frame))
		payload, ok, valid := responsesSSEDataPayload(out.Bytes())
		if writer.err != nil || !ok || !valid || strings.Contains(out.String(), "fixture-private") ||
			gjson.GetBytes(payload, "sequence_number").Int() != 11 ||
			gjson.GetBytes(payload, "response.error.code").Str != "tos_violation" ||
			gjson.GetBytes(payload, "response.error.retryable").Type != gjson.False {
			t.Fatalf("%s: %s (%v)", kind, out.String(), writer.err)
		}
	}
}

func TestResponsesClientPromptPolicyFrameRedactsDiagnostics(t *testing.T) {
	frame := []byte("event: error\ndata: " + `{"type":"error","status":403,"error":{` +
		`"code":"permission_denied","message":"Your request was blocked by our content policy. ` +
		`See https://example.invalid/fixture-private"}}` + "\n\n")
	cleaned, err := sanitizeOpenAIUpstreamErrorFrame(frame)
	if err != nil || bytes.Contains(cleaned, []byte("fixture-private")) ||
		!bytes.Contains(cleaned, []byte(`"code":"unauthorized_client"`)) {
		t.Fatalf("prompt policy frame = %s (%v)", cleaned, err)
	}
}

func TestResponsesWebsocketAccountRejectionsAreTerminal(t *testing.T) {
	const details = `"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION",` +
		`"metadata":{"appeal_url":"https://example.invalid/private","plt":"fixture-private"}}]`
	for _, tc := range []struct {
		name, frame, code string
		status            int64
	}{
		{"typed TOS", `{"type":"error","status":403,"error":{"code":403,` + details + `}}`, "tos_violation", 403},
		{
			"nested TOS", `{"type":"response.failed","response":{"error":{"status_code":403,` + details + `}}}`,
			"tos_violation", 403,
		},
		{
			"coded TOS", `{"type":"response.failed","response":{"error":{"status":403,` +
				`"code":"tos_violation","message":"fixture-private"}}}`, "tos_violation", 403,
		},
		{
			"untyped 403", `{"type":"error","status":403,"error":{"message":"TOS_VIOLATION"}}`,
			"internal_server_error", 502,
		},
		{
			"shared quota", `{"type":"response.failed","response":{"error":{"status":400,` +
				`"code":"subscription_sharing_usage_limit_exceeded","message":"limit reached",` +
				`"headers":{"retry-after":"5","authorization":"fixture-private"}}}}`,
			"subscription_sharing_usage_limit_exceeded", 429,
		},
		{"typed quota", `{"type":"error","status":429,"error":{"type":"usage_limit_reached"}}`, "", 429},
		{
			"prompt policy", `{"type":"response.failed","response":{"error":{"status":403,` +
				`"code":"permission_denied","message":"Your request was blocked by our content policy."}}}`,
			"unauthorized_client", 403,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				frames, result, _ := runResponsesWebsocketForwardError(t, []byte(tc.frame), nil)
				if len(frames) != 1 || result.ackCount != 1 || result.ackErr != nil ||
					!errors.Is(result.forward, websocket.ErrCloseSent) {
					t.Fatalf("frames=%q result=%+v", frames, result)
				}
				got := gjson.ParseBytes(frames[0])
				if got.Get("type").Str != "error" || got.Get("status").Int() != tc.status ||
					got.Get("error.code").Str != tc.code ||
					got.Get("response").Exists() || got.Get("error.headers").Exists() ||
					bytes.Contains(frames[0], []byte("private")) {
					t.Fatalf("terminal frame=%s", frames[0])
				}
				if tc.code == "tos_violation" && got.Get("error.retryable").Type != gjson.False {
					t.Fatalf("TOS rejection was retryable: %s", frames[0])
				}
				if tc.name == "shared quota" && got.Get("headers.Retry-After").Str != "5" {
					t.Fatalf("missing retry header: %s", frames[0])
				}
			},
		)
	}
}

func TestResponsesWebsocketNestedRetryUsesTrustedPoolOnly(t *testing.T) {
	body := `{"response":{"error":{"code":"usage_limit_reached","message":"limit",` +
		`"headers":{"rEtRy-AfTeR":"999","retry-after-ms":"999000","Cookie":"fixture-secret"}}}}`
	failure := errors.Join(
		errors.New(body), coreauth.NewModelCooldownError("fixture", "codex", 1500*time.Millisecond),
	)
	msg := &handlers.ErrorMessage{StatusCode: 429, Error: failure}
	payload, err := buildResponsesWebsocketErrorPayload(msg)
	if err != nil || gjson.GetBytes(payload, "headers.Retry-After").Str != "2" ||
		bytes.Contains(payload, []byte("999")) || bytes.Contains(payload, []byte("fixture-secret")) {
		t.Fatalf("nested retry payload=%s err=%v", payload, err)
	}
}
