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

func TestAntigravityInteractionsContinuationFollowsDeliveredSelectedTurn(t *testing.T) {
	const model = "antigravity-preview-05-2026"
	const history = `{"type":"user_input","content":[{"type":"text","text":"question"}]}`
	const results = ((`{"type":"function_result","name":"lookup","call_id":"call-2",` +
		`"result":{}},{"type":"function_result",`) +
		`"name":"lookup","call_id":"call-1","result":{}}`)
	const action = ((`{"id":"interaction-fixture","environment_id":"environment-fixture",` +
		`"status":"requires_action","steps":[{`) +
		`"type":"function_call","name":"lookup","id":"call-1"},{"type":"function_call","name":"lookup",` +
		`"id":"call-2"}]}`)
	const completed = `{"id":"another-fixture","status":"completed","steps":[]}`
	for _, mode := range []string{"ordinary", "SSE", "SSE truncated"} {
		t.Run(
			mode, func(t *testing.T) {
				calls := 0
				var outbound []byte
				ctx := util.WithRoundTripper(
					t.Context(), xaiOutcomeTransport(
						func(r *http.Request) (*http.Response, error) {
							if r.URL.Path != "/v1beta/interactions" {
								t.Errorf("unexpected route: %s", r.URL)
							}
							var err error
							outbound, err = io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							calls++
							response := completed
							if calls == 1 {
								switch mode {
								case "ordinary":
									response = action
								case "SSE":
									response = `data: {"event_type":"interaction.completed","interaction":` +
										action + "}\n\n" +
										"data: {\"usage\":{\"total_input_tokens\":7}}\n\ndata: [DONE]\n\n"
								case "SSE truncated":
									response = (`data: {"event_type":"interaction.created","interaction":{` +
										`"id":"interaction-fixture","status":"requires_action"}}`) + "\n\n"
								}
							}
							return xaiOutcomeHTTPResponse(r, response), nil
						},
					),
				)
				e := NewGeminiInteractionsExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{
					ID: t.Name(), Provider: "gemini-interactions", Generation: 1, Attributes: map[string]string{
						"api_key": "fixture-key", "base_url": "https://gemini.synthetic.invalid",
					},
				}
				opts := cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatInteractions, Metadata: map[string]any{
						cliproxyexecutor.CallerScopeMetadataKey:      "synthetic-caller",
						cliproxyexecutor.ExecutionSessionMetadataKey: "synthetic-session",
					},
				}
				req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"input":[` + history + `]}`)}
				if mode == "ordinary" {
					if _, err := e.Execute(ctx, auth, req, opts); err != nil {
						t.Fatal(err)
					}
				} else {
					stream, err := e.ExecuteStream(ctx, auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					for chunk := range stream.Chunks {
						if chunk.Err != nil {
							err = chunk.Err
						}
					}
					if (err != nil) != strings.Contains(mode, "truncated") {
						t.Fatalf("unexpected SSE result: %v", err)
					}
				}
				for _, tc := range []struct {
					feature, payload string
					newGeneration    bool
					count            int64
				}{
					{"matched suffix", `{"input":[` + history + `,` + results + `]}`, false, 2},
					{
						"explicit continuation",
						`{"previous_interaction_id":"","input":[` + history + `,` + results + `]}`, false, 3,
					},
					{"replaced authorization", `{"input":[` + history + `,` + results + `]}`, true, 3},
				} {
					req.Payload = []byte(tc.payload)
					selected := auth.Clone()
					if tc.newGeneration {
						selected.Generation++
					}
					if _, err := e.Execute(ctx, selected, req, opts); err != nil {
						t.Fatal(err)
					}
					body := gjson.ParseBytes(outbound)
					want := tc.count
					if mode == "SSE truncated" {
						want = 3
					}
					if body.Get("input.#").Int() != want ||
						(want == 2 && (body.Get("previous_interaction_id").Str != "interaction-fixture" ||
							body.Get("environment_id").Str != "environment-fixture" ||
							body.Get("input.0.call_id").Str != "call-2")) ||
						(want == 3 && body.Get("previous_interaction_id").Str != "") {
						t.Fatalf("%s: %s", fmt.Sprintf("%s/%s", mode, tc.feature), outbound)
					}
				}
			},
		)
	}
}
