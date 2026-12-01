package executor

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const claudeAdvisorTestTools = `[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-4-8(high)"},
	{"type":"custom","name":"advisor","description":"ordinary tool","model":"custom(high)","input_schema":{` +
	`"type":"object"}}]`

func TestCompleteClaudeResponseContentRequiresTerminalMessage(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		complete   bool
	}{
		{"complete", `{"type":"message","id":"msg_1","stop_reason":"end_turn","content":[]}`, true},
		{"missing stop", `{"type":"message","id":"msg_1","content":[]}`, false},
		{"wrong content type", `{"type":"message","id":"msg_1","stop_reason":"end_turn","content":{}}`, false},
		{"truncated", `{"type":"message","id":"msg_1","stop_reason":"end_turn","content":[]`, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				if content := completeClaudeResponseContent([]byte(tc.data)); content.IsArray() != tc.complete {
					t.Fatalf("content = %q, want completed message: %t", content.Raw, tc.complete)
				}
			},
		)
	}
}

func TestClaudeAdvisorHistoryUsesSuccessfulNativeTurn(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		completed bool
	}{
		{name: "json", completed: true},
		{name: "stream", completed: true},
		{name: "truncated"},
		{name: "count"},
	} {
		t.Run(
			scenario.name, func(t *testing.T) {
				const id = "srvtoolu_advisor_fixture"
				const model = "claude-sonnet-4-6"
				const response = `{"type":"message","role":"assistant","id":"msg_advisor","model":"claude-sonnet-4-6",
				"content":[{"type":"server_tool_use","name":"advisor","id":"srvtoolu_advisor_fixture","input":{}}],
				"stop_reason":"end_turn","usage":{"input_tokens":4,"output_tokens":3}}`
				const frames = `event: message_start
 data: {"type":"message_start","message":{"type":"message","id":"msg_advisor","model":"claude-sonnet-4-6",` +
					`"usage":{"input_tokens":4}}}

 event: content_block_start
 data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","name":"advisor",` +
					`"id":"srvtoolu_advisor_fixture","input":{}}}

 event: content_block_stop
 data: {"type":"content_block_stop","index":0}

 event: message_delta
 data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}

`
				e := NewClaudeExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{
					ID: "advisor-auth", Generation: 3, Provider: "claude",
					Attributes: map[string]string{"api_key": "synthetic-native-key"},
				}
				other := auth.Clone()
				other.Generation = 4
				opts := cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatClaude, Metadata: map[string]any{
						cliproxyexecutor.CallerScopeMetadataKey:      "advisor-caller",
						cliproxyexecutor.ExecutionSessionMetadataKey: t.Name(),
					},
				}
				base := fmt.Sprintf(
					`{"model":%q,"max_tokens":32,"tools":%s,"messages":[{"role":"user","content":"First"}]}`, model,
					claudeAdvisorTestTools,
				)
				history := fmt.Sprintf(
					`{"model":%q,"max_tokens":32,"tools":%s,"messages":[
				{"role":"user","content":"First"},
				{"role":"assistant","content":[{"type":"server_tool_use","name":"advisor","id":%q,"input":{}},
				  {"type":"tool_use","name":"advisor","id":%q,"input":{"integer":9007199254740993}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":[
				  {"type":"advisor_redacted_result","data":"synthetic"},{"type":"text","text":"ordinary result"}]}]},
				{"role":"assistant","content":[{"type":"advisor_tool_result","tool_use_id":%q,"content":[]}]},
				{"role":"user","content":"Next"}]}`, model, claudeAdvisorTestTools, id, id, id, id,
				)
				var requestBody []byte
				capture := func(reply string, sse bool) http.RoundTripper {
					return claudeContractTransport(
						func(request *http.Request) (*http.Response, error) {
							var err error
							requestBody, err = io.ReadAll(request.Body)
							if err != nil {
								return nil, err
							}
							contentType := "application/json"
							if sse {
								contentType = "text/event-stream"
							}
							return &http.Response{
								Request: request, StatusCode: http.StatusOK,
								Header: http.Header{"Content-Type": {contentType}},
								Body:   io.NopCloser(strings.NewReader(reply)),
							}, nil
						},
					)
				}
				req := cliproxyexecutor.Request{Model: model, Payload: []byte(base)}
				switch scenario.name {
				case "json":
					if _, err := e.Execute(
						util.WithRoundTripper(t.Context(), capture(response, false)), auth, req, opts,
					); err != nil {
						t.Fatal(err)
					}
				case "stream", "truncated":
					stream := strings.ReplaceAll(frames, "\n ", "\n")
					if scenario.completed {
						stream += "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
					}
					result, err := e.ExecuteStream(
						util.WithRoundTripper(t.Context(), capture(stream, true)), auth, req, opts,
					)
					if err != nil {
						t.Fatal(err)
					}
					var streamErr error
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							streamErr = chunk.Err
						}
					}
					if (streamErr == nil) != scenario.completed {
						t.Fatalf("stream completion = %v: %v", scenario.completed, streamErr)
					}
				case "count":
					req.Payload = []byte(history)
					res, err := e.CountTokens(
						util.WithRoundTripper(t.Context(), capture(`{"input_tokens":7}`, false)), auth, req, opts,
					)
					if err != nil || gjson.GetBytes(res.Payload, "input_tokens").Int() != 7 {
						t.Fatalf("count = %s, err = %v", res.Payload, err)
					}
				}
				if gjson.GetBytes(requestBody, "tools.0.model").String() != "claude-opus-4-8" ||
					gjson.GetBytes(requestBody, "tools.1.model").String() != "custom(high)" {
					t.Fatalf("unexpected tool model rewrite: %s", requestBody)
				}

				req.Payload = []byte(history)
				for _, next := range []struct {
					name     string
					owner    *cliproxyauth.Auth
					filtered bool
				}{
					{name: "rebound", owner: other, filtered: scenario.completed},
					{name: "original", owner: auth},
					{name: "different-caller", owner: other},
				} {
					nextOpts := opts
					if next.name == "different-caller" {
						nextOpts.Metadata = map[string]any{
							cliproxyexecutor.CallerScopeMetadataKey:      "advisor-other-caller",
							cliproxyexecutor.ExecutionSessionMetadataKey: t.Name(),
						}
					}
					checkHistory := func() {
						t.Helper()
						wire := string(requestBody)
						if strings.Contains(wire, `"type":"server_tool_use"`) == next.filtered ||
							strings.Contains(wire, `"type":"advisor_redacted_result"`) == next.filtered ||
							strings.Contains(wire, `"type":"advisor_tool_result"`) == next.filtered ||
							!strings.Contains(wire, `"type":"tool_use"`) || !strings.Contains(
							wire, "ordinary result",
						) ||
							!strings.Contains(wire, "9007199254740993") {
							t.Fatalf("%s: filtered=%t body=%s", next.name, next.filtered, requestBody)
						}
					}
					res, err := e.CountTokens(
						util.WithRoundTripper(t.Context(), capture(`{"input_tokens":8}`, false)), next.owner, req,
						nextOpts,
					)
					if err != nil || gjson.GetBytes(res.Payload, "input_tokens").Int() != 8 {
						t.Fatalf("%s: count = %s, err = %v", next.name, res.Payload, err)
					}
					checkHistory()
					if next.filtered {
						if _, err := e.Execute(
							util.WithRoundTripper(t.Context(), capture(response, false)), next.owner, req, nextOpts,
						); err != nil {
							t.Fatal(err)
						}
						checkHistory()
					}
				}
			},
		)
	}
}

func TestClaudeAdvisorDeclarationKeepsSystemAboveMessages(t *testing.T) {
	for _, toolType := range []string{"advisor_20260301", "custom"} {
		t.Run(
			toolType, func(t *testing.T) {
				body := []byte(fmt.Sprintf(
					`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"Turn one"}],
				"system":[{"type":"text","text":"Caller rules","cache_control":{"type":"ephemeral","ttl":"1h"}}],
				"tools":[{"type":%q,"name":"advisor"}]}`, toolType,
				))
				for _, wire := range [][]byte{
					checkClaudeSystemInstructionsWithSigningModeAt(
						body, false, false, "fixture", "fixture", "", time.Time{}, true,
					),
					relocateClaudeSystemPromptForCountTokens(body, false, true),
				} {
					block := gjson.GetBytes(wire, `system.#(text=="Caller rules")`)
					if block.Exists() != (toolType != "custom") ||
						block.Exists() && block.Get("cache_control.ttl").String() != "1h" {
						t.Fatalf("caller system layout: %s", wire)
					}
				}
			},
		)
	}
}
