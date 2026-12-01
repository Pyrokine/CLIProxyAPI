package executor

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const claudeWebSearchReplayFrames = `event: message_start
data: {"type":"message_start","message":{"type":"message","id":"msg_search_replay","model":"claude-sonnet-4-6",` +
	`"usage":{"input_tokens":9}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use",` +
	`"id":"srvtoolu_search_replay","name":"web_search","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{` +
	`\"query\":\"fixture\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result",` +
	`"tool_use_id":"srvtoolu_search_replay","content":[{"type":"web_search_result","url":"https://example.invalid/` +
	`one","title":"Fixture","encrypted_content":"fixture-opaque-result"}]}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}

`

func TestClaudeWebSearchReplayUsesSelectedCredentialAndCompletedResponse(t *testing.T) {
	const model = "claude-sonnet-4-6"
	for _, mode := range []string{"buffered", "stream", "truncated", "disabled"} {
		t.Run(
			mode, func(t *testing.T) {
				cfg := &config.Config{}
				cfg.Client.Codex.WebSearchResultCache = config.CodexWebSearchResultCacheConfig{
					Enabled: mode != "disabled", Limit: 2, TTL: "30s",
				}
				executor := NewClaudeExecutor(cfg)
				auth := &cliproxyauth.Auth{
					Provider: "claude", ID: "search-owner", Generation: 1,
					Attributes: map[string]string{"api_key": "synthetic-web-search-key"},
				}
				metadata := func(caller, session string) map[string]any {
					return map[string]any{
						cliproxyexecutor.CallerScopeMetadataKey:      caller,
						cliproxyexecutor.ExecutionSessionMetadataKey: session,
					}
				}
				opts := cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: metadata("caller-a", "search-session"),
				}
				var wire []byte
				transport := func(contentType, reply string) http.RoundTripper {
					return claudeContractTransport(
						func(r *http.Request) (*http.Response, error) {
							var err error
							wire, err = io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							return &http.Response{
								Request: r, StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply)),
								Header: http.Header{"Content-Type": {contentType}},
							}, nil
						},
					)
				}
				request := cliproxyexecutor.Request{
					Model:   model,
					Payload: []byte(`{"model":"claude-sonnet-4-6","input":"search","tools":[{"type":"web_search"}]}`),
				}
				frames := claudeWebSearchReplayFrames
				if mode != "truncated" {
					frames += "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
				}
				callCtx := util.WithRoundTripper(t.Context(), transport("text/event-stream", frames))
				if mode == "buffered" {
					if _, err := executor.Execute(callCtx, auth, request, opts); err != nil {
						t.Fatal(err)
					}
				} else {
					result, err := executor.ExecuteStream(callCtx, auth, request, opts)
					if err != nil {
						t.Fatal(err)
					}
					var receivedError bool
					for chunk := range result.Chunks {
						receivedError = receivedError || chunk.Err != nil
					}
					if receivedError != (mode == "truncated") {
						t.Fatalf("unexpected stream outcome: error=%t", receivedError)
					}
				}

				request.Payload = []byte(fmt.Sprintf(
					`{"model":%q,"tools":[{"type":"web_search"}],"input":[
				{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]},
				{"type":"web_search_call","id":"ws_srvtoolu_search_replay",`+
						`"status":"completed","action":{"type":"search","query":"fixture"}},
				{"type":"message","role":"assistant","content":[{"type":"output_text",`+
						`"text":"Keep the answer", "annotations":[
					{"type":"web_search_result_location","encrypted_index":"fixture-index",`+
						`"cited_text":"citation text"},
					{"type":"char_location","encrypted_index":"other-index","cited_text":"document citation"}]}]},
				{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`, model,
				))
				other := auth.Clone()
				other.Generation++
				for _, next := range []struct {
					auth       *cliproxyauth.Auth
					metadata   map[string]any
					wantResult bool
				}{
					{auth, opts.Metadata, mode == "buffered" || mode == "stream"},
					{other, opts.Metadata, false},
					{auth, metadata("caller-b", "search-session"), false},
					{auth, metadata("caller-a", "another-session"), false},
					{auth, metadata("", "search-session"), false},
				} {
					countOpts := opts
					countOpts.ResponseFormat = sdktranslator.FormatClaude
					countOpts.Metadata = next.metadata
					countCtx := util.WithRoundTripper(t.Context(), transport("application/json", `{"input_tokens":22}`))
					response, err := executor.CountTokens(countCtx, next.auth, request, countOpts)
					if err != nil || gjson.GetBytes(response.Payload, "input_tokens").Int() != 22 {
						t.Fatalf("count=%s err=%v", response.Payload, err)
					}
					body := string(wire)
					if strings.Contains(body, "fixture-opaque-result") != next.wantResult ||
						strings.Contains(body, "fixture-index") != next.wantResult ||
						!strings.Contains(body, "other-index") || !strings.Contains(body, "Keep the answer") {
						t.Fatalf("want stored result=%t, request=%s", next.wantResult, body)
					}
				}
			},
		)
	}
}
