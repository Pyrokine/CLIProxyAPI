package executor

import (
	"context"
	"errors"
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

const nativeClaudeSearchModel = "claude-sonnet-5-5"
const nativeClaudeSearchInput = `{"model":"search-alias","instructions":"Return matching orders.","input":"Find orders",
  "reasoning":{"effort":"none"},"tools":[{"type":"tool_search","execution":"client"}]}`

func TestClaudeNativeToolSearchExecutorEntries(t *testing.T) {
	for _, route := range []struct {
		name, model, base string
		enabled, home     bool
		optIn             *bool
		want              bool
	}{
		{name: "default-off", model: nativeClaudeSearchModel},
		{name: "first-party", model: nativeClaudeSearchModel, enabled: true, want: true},
		{name: "opus-5.6", model: "claude-opus-5-6", enabled: true, want: true},
		{name: "sonnet-5.6", model: "claude-sonnet-5-6", enabled: true, want: true},
		{name: "lookalike", model: "claude-opus-5-6-custom", enabled: true},
		{name: "first-party-explicit-off", model: nativeClaudeSearchModel, enabled: true, optIn: new(false)},
		{name: "legacy", model: "claude-sonnet-4-20250514", enabled: true},
		{name: "unknown", model: "claude-sonnet-5-5-custom", enabled: true},
		{name: "gateway", model: nativeClaudeSearchModel, enabled: true, base: "https://claude-gateway.invalid"},
		{
			name: "configured-gateway", model: nativeClaudeSearchModel, enabled: true,
			base: "https://claude-gateway.invalid", optIn: new(true), want: true,
		},
		{name: "home-unknown", model: nativeClaudeSearchModel, enabled: true, home: true},
	} {
		t.Run(
			route.name, func(t *testing.T) {
				for _, operation := range []string{"messages", "stream", "count"} {
					if operation == "count" && route.base != "" {
						continue // Custom routes use the existing local estimator.
					}
					t.Run(
						operation, func(t *testing.T) {
							cfg := &config.Config{Claude: config.ClaudeConfig{ToolSearch: route.enabled}}
							cfg.Home.Enabled = route.home
							cfg.ClaudeKey = []config.ClaudeKey{
								{
									APIKey: "synthetic-key", BaseURL: route.base, NativeToolSearch: route.optIn,
								},
							}
							auth := &cliproxyauth.Auth{
								Provider:   "claude",
								Attributes: map[string]string{"api_key": "synthetic-key", "base_url": route.base},
							}
							e := NewClaudeExecutor(cfg)
							var calls int
							ctx := util.WithRoundTripper(
								t.Context(), claudeContractTransport(
									func(req *http.Request) (*http.Response, error) {
										calls++
										body, err := io.ReadAll(req.Body)
										if err != nil {
											return nil, err
										}
										wire := gjson.ParseBytes(body)
										if got := wire.Get(`tools.#(defer_loading==true)`).Exists(); got != route.want {
											t.Errorf("deferred search = %t, want %t: %s", got, route.want, body)
										}
										if route.want && !strings.Contains(
											headerValueCaseInsensitive(
												req.Header, "Anthropic-Beta",
											), claudeAdvancedToolUseBeta,
										) {
											t.Error("native tool search beta was not included")
										}
										if (route.model == "claude-opus-5-6" || route.model == "claude-sonnet-5-6") &&
											(wire.Get("thinking.type").Str != "adaptive" ||
												wire.Get("output_config.effort").Str != "low") {
											t.Errorf("5.6 minimum effort = %s", body)
										}
										if route.model == nativeClaudeSearchModel &&
											wire.Get("thinking.type").String() != "between_tools" {
											t.Errorf("Sonnet thinking-off = %s", wire.Get("thinking").Raw)
										}
										if operation == "count" {
											return claudeContractResponse(req, body), nil
										}
										// Keep the response classification
										// from before the config reload.
										e.cfg = &config.Config{}
										return nativeClaudeSearchStream(req), nil
									},
								),
							)
							req := cliproxyexecutor.Request{
								Model: route.model, Payload: []byte(nativeClaudeSearchInput),
							}
							opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
							var output string
							switch operation {
							case "count":
								opts.ResponseFormat = sdktranslator.FormatClaude
								resp, err := e.CountTokens(ctx, auth, req, opts)
								if err != nil || gjson.GetBytes(resp.Payload, "input_tokens").Int() != 7 {
									t.Fatalf("count = %s, err = %v", resp.Payload, err)
								}
							case "messages":
								resp, err := e.Execute(ctx, auth, req, opts)
								if err != nil {
									t.Fatal(err)
								}
								output = string(resp.Payload)
							case "stream":
								result, err := e.ExecuteStream(ctx, auth, req, opts)
								if err != nil {
									t.Fatal(err)
								}
								var events strings.Builder
								for chunk := range result.Chunks {
									if chunk.Err != nil {
										t.Fatal(chunk.Err)
									}
									events.Write(chunk.Payload)
								}
								output = events.String()
							}
							if calls != 1 || operation != "count" && (strings.Contains(
								output, `"type":"tool_search_call"`,
							) != route.want ||
								!strings.Contains(output, `"status":"completed"`)) {
								t.Fatalf("calls = %d, output = %s", calls, output)
							}
						},
					)
				}
			},
		)
	}
}

type nativeToolSearchHomeFixture string

func (nativeToolSearchHomeFixture) HeartbeatOK() bool { return true }

func (fixture nativeToolSearchHomeFixture) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	return []byte(fixture), nil
}

func (nativeToolSearchHomeFixture) GetRefreshAuth(context.Context, string, string) ([]byte, error) {
	return nil, errors.New("unexpected refresh in Home tool search test")
}

func TestClaudeNativeToolSearchHomeDispatch(t *testing.T) {
	const dispatch = `{"provider":"claude","model":"claude-sonnet-5-5","auth_index":"synthetic-index",
		"auth":{"id":"native-search-home","provider":"claude","status":"active","attributes":{` +
		`"api_key":"synthetic-home-key"}},
		"model_info":{"id":"claude-sonnet-5-5","type":"claude"`
	for _, tc := range []struct {
		name, capability string
		want             bool
	}{
		{name: "unnegotiated"},
		{name: "explicit off", capability: `,"native_capabilities":{"tool_search":false}`},
		{name: "explicit on", capability: `,"native_capabilities":{"tool_search":true}`, want: true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				cfg := &config.Config{
					Claude: config.ClaudeConfig{ToolSearch: true}, Home: config.HomeConfig{Enabled: true},
				}
				manager := cliproxyauth.NewManager(nil, nil, nil)
				manager.SetConfig(cfg)
				manager.RegisterExecutor(NewClaudeExecutor(cfg))
				manager.SetHomeClientProvider(
					func() cliproxyauth.HomeClient {
						return nativeToolSearchHomeFixture(dispatch + tc.capability + `}}`)
					},
				)
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), claudeContractTransport(
						func(req *http.Request) (*http.Response, error) {
							calls++
							body, err := io.ReadAll(req.Body)
							if err != nil {
								return nil, err
							}
							wire := gjson.ParseBytes(body)
							if deferred := wire.Get(`tools.#(defer_loading==true)`).Exists(); deferred != tc.want ||
								wire.Get("model").String() != nativeClaudeSearchModel {
								t.Errorf("Home selected wire request = %s", body)
							}
							return nativeClaudeSearchStream(req), nil
						},
					),
				)
				req := cliproxyexecutor.Request{Model: "search-alias", Payload: []byte(nativeClaudeSearchInput)}
				output, err := manager.Execute(
					ctx, []string{"claude"}, req,
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
				)
				if err != nil || calls != 1 || strings.Contains(
					string(output.Payload), `"type":"tool_search_call"`,
				) != tc.want {
					t.Fatalf("Home calls=%d output=%s err=%v", calls, output.Payload, err)
				}
			},
		)
	}
}

func nativeClaudeSearchStream(req *http.Request) *http.Response {
	const frames = `event: message_start
data: {"type":"message_start","message":{"type":"message","id":"msg_search","model":"claude-sonnet-5-5",` +
		`"usage":{"input_tokens":4}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_search",` +
		`"name":"tool_search","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{` +
		`\"query\":\"orders\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}

event: message_stop
data: {"type":"message_stop"}

`
	return &http.Response{
		Request: req, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(frames)),
	}
}
