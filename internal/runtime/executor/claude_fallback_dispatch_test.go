package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestClaudeFallbackThroughForceMappedDispatch(t *testing.T) {
	const primary = "claude-opus-5-5"
	const served = "claude-opus-4-8"
	const alias = "fixture-claude-alias"
	const fallback = `{"type":"fallback","from":{"model":"` +
		primary + `"},"to":{"model":"` + served + `"},"trigger":{"type":"refusal"}}`
	const text = `{"type":"text","text":"fixture text"}`
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, mode := range []struct {
			name                 string
			confirmed, streaming bool
		}{
			{"normal", false, false},
			{"confirmed", true, false},
			{"stream-normal", false, true},
			{"stream-confirmed", true, true},
		} {
			t.Run(
				format.String()+"/"+mode.name, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					cfg := &config.Config{}
					manager := cliproxyauth.NewManager(nil, nil, nil)
					manager.SetHomeClientProvider(func() cliproxyauth.HomeClient { return nil })
					manager.SetConfig(cfg)
					manager.RegisterExecutor(NewClaudeExecutor(cfg))
					manager.SetOAuthModelAlias(
						map[string][]config.OAuthModelAlias{
							"claude": {{Name: primary, Alias: alias, Fork: true, ForceMapping: true}},
						},
					)
					auth, err := manager.Register(
						cliproxyauth.WithSkipPersist(ctx), &cliproxyauth.Auth{
							ID: t.Name(), Provider: "claude", Status: cliproxyauth.StatusActive,
							Attributes: map[string]string{"auth_kind": "oauth"},
							Metadata:   map[string]any{"access_token": "synthetic-access-token"},
						},
					)
					if err != nil {
						t.Fatal(err)
					}
					reg := registry.GetGlobalRegistry()
					reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: alias}, {ID: primary}})
					t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
					manager.RefreshSchedulerEntry(auth.ID)

					manager.SetRoundTripperProvider(
						codexReplayTransportProvider{
							transport: protectedUtlsRoundTripFunc(
								func(req *http.Request) (*http.Response, error) {
									payload, readErr := io.ReadAll(req.Body)
									if readErr != nil {
										return nil, readErr
									}
									if model := gjson.GetBytes(payload, "model").Str; model != primary {
										t.Errorf("upstream request model = %q, want %q", model, primary)
									}
									const head = `"id":"msg_fixture","model":"` +
										primary + `","type":"message","role":"assistant"`
									const usage = `"usage":{"input_tokens":3,"output_tokens":2}`
									var wire, contentType string
									if gjson.GetBytes(payload, "stream").Bool() {
										contentType = "text/event-stream"
										events := []string{
											`{"type":"message_start","message":{` +
												head + `,"usage":{"input_tokens":3}}}`,
										}
										index := "0"
										if mode.confirmed {
											events = append(
												events,
												`{"type":"content_block_start","index":0,"content_block":`+fallback+`}`,
												`{"type":"content_block_stop","index":0}`,
											)
											index = "1"
										}
										events = append(
											events,
											`{"type":"content_block_start","index":`+
												index+`,"content_block":{"type":"text","text":""}}`,
											`{"type":"content_block_delta","index":`+
												index+`,"delta":{"type":"text_delta","text":"fixture text"}}`,
											`{"type":"content_block_stop","index":`+index+`}`,
											(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},` +
												`"usage":{"output_tokens":2}}`),
											`{"type":"message_stop"}`,
										)
										wire = "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"
									} else {
										contentType = "application/json"
										content := text
										if mode.confirmed {
											content = fallback + "," + text
										}
										wire = `{` + head +
											`,"content":[` + content + `],"stop_reason":"end_turn",` + usage + `}`
									}
									return &http.Response{
										StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
										Body: io.NopCloser(strings.NewReader(wire)), Request: req,
									}, nil
								},
							),
						},
					)

					req := cliproxyexecutor.Request{
						Model: alias,
						Payload: []byte(
							`{"model":"` +
								alias + `","max_tokens":64,"messages":[{"role":"user","content":"fixture"}]}`,
						),
					}
					opts := cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatClaude, ResponseFormat: format, Stream: mode.streaming,
					}
					var model string
					consume := func(payload []byte) {
						for line := range bytes.SplitSeq(payload, []byte{'\n'}) {
							body := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
							if found := gjson.GetBytes(body, "response.model").Str; found != "" {
								model = found
							} else if found := gjson.GetBytes(body, "model").Str; found != "" {
								model = found
							}
						}
					}
					if mode.streaming {
						streamCtx := cliproxyexecutor.WithStreamDeliveryAcknowledgement(ctx)
						result, err := manager.ExecuteStream(streamCtx, []string{"claude"}, req, opts)
						if err != nil {
							t.Fatal(err)
						}
						var terminal bool
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								t.Fatal(chunk.Err)
							}
							consume(chunk.Payload)
							terminal = terminal || chunk.Terminal
							if chunk.Acknowledge == nil {
								t.Fatal("missing delivery acknowledgement")
							}
							chunk.Acknowledge(nil)
						}
						if !terminal {
							t.Fatal("missing terminal chunk")
						}
					} else {
						result, err := manager.Execute(ctx, []string{"claude"}, req, opts)
						if err != nil {
							t.Fatal(err)
						}
						consume(result.Payload)
					}
					want := alias
					if mode.confirmed {
						want = served
					}
					if model != want {
						t.Fatalf("client model = %q, want %q", model, want)
					}
				},
			)
		}
	}
}
