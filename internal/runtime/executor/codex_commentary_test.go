package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdk "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gorilla/websocket"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const fixtureCodexProgress = "  Checking generated fixture files.\n"
const fixtureCodexFinal = "Done."

var fixtureCodexCommentaryEvents = []string{
	`{"type":"response.created","response":{"id":"resp_commentary","model":"gpt-5.4"}}`,
	`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant",` +
		`"id":"m1","phase":"commentary"}}`,
	`{"type":"response.output_text.delta","item_id":"m1","content_index":0,"delta":"  Checking generated ` +
		`fixture files.\n"}`,
	`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","id":"m1",` +
		`"content":[{"type":"output_text","text":"  Checking generated fixture files.\n"}]}}`,
	`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","role":"assistant","id":"m2",` +
		`"phase":"final_answer","content":[{"type":"output_text","text":"Done."}]}}`,
	`{"type":"response.completed","response":{"id":"resp_commentary","status":"completed","model":"gpt-5.4",` +
		`"output":[],"usage":{"input_tokens":20,"input_tokens_details":{"cached_tokens":4},"output_tokens":3,` +
		`"total_tokens":23}}}`,
}

func closeWebsocketFixture(conn *websocket.Conn) {
	if err := conn.Close(); err != nil {
		log.Errorf("close WebSocket fixture: %v", err)
	}
}

func TestCodexCommentaryExecutors(t *testing.T) {
	for _, transport := range []string{"HTTP", "WebSocket"} {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream_%t", transport, stream), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					captured := make(chan []byte, 5)
					baseURL := "https://fixture.invalid"
					cfg := &config.Config{}
					cfg.DisableImageGeneration = config.DisableImageGenerationAll
					if transport == "WebSocket" {
						server := httptest.NewServer(
							http.HandlerFunc(
								func(w http.ResponseWriter, req *http.Request) {
									peer, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
									if err != nil {
										t.Error(err)
										return
									}
									defer closeWebsocketFixture(peer)
									_, payload, err := peer.ReadMessage()
									if err != nil {
										t.Error(err)
										return
									}
									captured <- payload
									for _, event := range fixtureCodexCommentaryEvents {
										if err := peer.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
											t.Error(err)
											return
										}
									}
								},
							),
						)
						t.Cleanup(server.Close)
						baseURL = server.URL
					} else {
						ctx = util.WithRoundTripper(
							ctx, xaiOutcomeTransport(
								func(req *http.Request) (*http.Response, error) {
									payload, err := io.ReadAll(req.Body)
									if err != nil {
										return nil, err
									}
									captured <- payload
									response := xaiOutcomeHTTPResponse(
										req, "data: "+strings.Join(fixtureCodexCommentaryEvents, "\n\ndata: ")+"\n\n",
									)
									response.Header.Set("Content-Type", "text/event-stream")
									return response, nil
								},
							),
						)
					}
					auth := runtimeCodexAuth(baseURL)
					options := core.Options{
						Stream: stream, SourceFormat: sdk.FormatClaude,
						Headers:  http.Header{"X-Claude-Code-Session-Id": []string{"fixture-session"}},
						Metadata: map[string]any{core.CallerScopeMetadataKey: "fixture-authenticated-caller"},
					}
					request := core.Request{
						Model: "gpt-5.4",
						Payload: []byte(
							(`{"model":"self-reported-name","max_tokens":64,"messages":[{"role":"user",` +
								`"content":"start"}]}`),
						),
					}
					for _, visible := range []bool{false, true} {
						candidate := *cfg
						candidate.Client.Claude.ShowCodexCommentary = visible
						var runner interface {
							Execute(context.Context, *cliproxyauth.Auth, core.Request, core.Options) (
								core.Response,
								error,
							)
							ExecuteStream(
								context.Context,
								*cliproxyauth.Auth,
								core.Request,
								core.Options,
							) (*core.StreamResult, error)
						}
						if transport == "WebSocket" {
							runner = newCodexWebsocketsExecutor(&candidate)
						} else {
							runner = newCodexExecutor(&candidate)
						}
						run := func(req core.Request) []byte {
							t.Helper()
							if stream {
								resp, err := runner.ExecuteStream(ctx, auth, req, options)
								if err != nil {
									t.Fatal(err)
								}
								var output bytes.Buffer
								for chunk := range resp.Chunks {
									if chunk.Err != nil {
										t.Fatal(chunk.Err)
									}
									output.Write(chunk.Payload)
								}
								return output.Bytes()
							}
							resp, err := runner.Execute(ctx, auth, req, options)
							if err != nil {
								t.Fatal(err)
							}
							return resp.Payload
						}
						response := run(request)
						initial := <-captured
						carrier, texts := codexCommentaryClientOutput(t, response, stream)
						want := []string{fixtureCodexFinal}
						if visible {
							want = []string{fixtureCodexProgress, fixtureCodexFinal}
						}
						if !slices.Equal(texts, want) || !strings.HasPrefix(
							carrier, signature.CodexCommentaryMarker+":",
						) {
							t.Fatalf("wrong texts %q or commentary carrier: %s", texts, response)
						}
						followUp := request
						followUp.Payload = codexCommentaryClientHistory(t, request.Payload, carrier, texts)
						run(followUp)
						replayed := <-captured
						if gjson.GetBytes(replayed, "input.0").Raw != gjson.GetBytes(initial, "input.0").Raw ||
							gjson.GetBytes(replayed, "input.1.phase").Str != "commentary" ||
							gjson.GetBytes(replayed, "input.1.content.0.text").Str != fixtureCodexProgress ||
							gjson.GetBytes(replayed, "input.2.content.0.text").Str != fixtureCodexFinal ||
							bytes.Contains(replayed, []byte(signature.CodexCommentaryMarker)) {
							t.Fatalf("upstream no longer has original prefix, phase, and ordinary final: %s", replayed)
						}
						if transport == "HTTP" && !stream {
							countExecutor := newCodexExecutor(&candidate)
							result, err := countExecutor.CountTokens(ctx, auth, followUp, options)
							if err != nil {
								t.Fatal(err)
							}
							enc, err := tokenizerForCodexModel(request.Model)
							if err != nil {
								t.Fatal(err)
							}
							wantCount, err := countCodexInputTokens(enc, replayed)
							if err != nil || gjson.GetBytes(
								result.Payload, "input_tokens",
							).Int() != wantCount || len(captured) != 0 {
								t.Fatalf(
									"local count is not based on the same history: %s want %d (%v)", result.Payload,
									wantCount, err,
								)
							}
						}
					}
				},
			)
		}
	}
}

func TestCodexCommentaryIsolation(t *testing.T) {
	cfg := &config.Config{}
	cfg.Client.Claude.ShowCodexCommentary = true
	cfg.DisableImageGeneration = config.DisableImageGenerationAll
	auth := runtimeCodexAuth("https://fixture.invalid")
	req := core.Request{
		Model:   "gpt-5.4",
		Payload: []byte(`{"model":"gpt-5.4","max_tokens":48,"messages":[{"role":"user","content":"start"}]}`),
	}
	opts := core.Options{
		SourceFormat: sdk.FormatClaude, Headers: http.Header{"X-Claude-Code-Session-Id": []string{"fixture-session"}},
		Metadata: map[string]any{core.CallerScopeMetadataKey: "fixture-authenticated-caller"},
	}
	ctx := t.Context()
	e := newCodexExecutor(cfg)
	policyCtx := e.withCodexCommentary(ctx, auth, req, opts, req.Model, auth.Attributes["base_url"])
	var param any
	terminal, _ := sjson.SetRaw(
		fixtureCodexCommentaryEvents[5], "response.output", "["+
			gjson.Get(fixtureCodexCommentaryEvents[3], "item").Raw+"]",
	)
	terminal, _ = sjson.Set(terminal, "response.output.0.phase", "commentary")
	converted := sdk.TranslateNonStream(
		policyCtx, sdk.FormatCodex, sdk.FormatClaude, req.Model, nil, nil, []byte(terminal), &param,
	)
	carrier := gjson.GetBytes(converted, "content.0.signature").Str
	req.Payload = codexCommentaryClientHistory(t, req.Payload, carrier, []string{fixtureCodexProgress})
	if !strings.HasPrefix(carrier, signature.CodexCommentaryMarker+":") {
		t.Fatalf("no replay fixture: %s", converted)
	}
	for _, changed := range []string{
		"credential", "endpoint", "caller", "session", "model", "missing-caller", "payload-model-override",
	} {
		t.Run(
			changed, func(t *testing.T) {
				attempt := req
				options := opts
				options.Headers = opts.Headers.Clone()
				options.Metadata = map[string]any{
					core.CallerScopeMetadataKey: opts.Metadata[core.CallerScopeMetadataKey],
				}
				credential := runtimeCodexAuth(auth.Attributes["base_url"])
				candidate := *cfg
				switch changed {
				case "credential":
					credential.ID = "another-credential"
				case "endpoint":
					credential.Attributes["base_url"] = "https://another.invalid"
				case "caller":
					options.Metadata[core.CallerScopeMetadataKey] = "another-caller"
				case "session":
					options.Headers.Set("X-Claude-Code-Session-Id", "another-session")
				case "model":
					attempt.Model = "gpt-5.4-mini"
				case "missing-caller":
					delete(options.Metadata, core.CallerScopeMetadataKey)
				case "payload-model-override":
					candidate.Payload.Override = []config.PayloadRule{
						{
							Models: []config.PayloadModelRule{{Name: req.Model}},
							Params: map[string]any{"model": "gpt-5.4-mini"},
						},
					}
				}
				var sent []byte
				attemptCtx := util.WithRoundTripper(
					ctx, xaiOutcomeTransport(
						func(httpReq *http.Request) (*http.Response, error) {
							var err error
							sent, err = io.ReadAll(httpReq.Body)
							return xaiOutcomeHTTPResponse(httpReq, "data: "+terminal+"\n\n"), err
						},
					),
				)
				response, err := newCodexExecutor(&candidate).Execute(attemptCtx, credential, attempt, options)
				if err != nil || gjson.GetBytes(sent, `input.#(phase=="commentary")`).Exists() ||
					gjson.GetBytes(sent, "input.1.content.0.text").Str != fixtureCodexProgress ||
					bytes.Contains(sent, []byte(signature.CodexCommentaryMarker)) {
					t.Fatalf("unrelated target restored commentary or lost visible history: %v %s", err, sent)
				}
				if changed == "payload-model-override" && (gjson.GetBytes(sent, "model").Str != "gpt-5.4-mini" ||
					gjson.GetBytes(response.Payload, "content.0.signature").Str != signature.CodexCommentaryMarker) {
					t.Fatalf("override result carried same-model proof: %s / %s", sent, response.Payload)
				}
			},
		)
	}

	// The xAI executor shares the Codex wire translator but has no Codex replay policy.
	var xaiSent []byte
	xaiCtx := util.WithRoundTripper(
		ctx, xaiOutcomeTransport(
			func(httpReq *http.Request) (*http.Response, error) {
				var err error
				xaiSent, err = io.ReadAll(httpReq.Body)
				return xaiOutcomeHTTPResponse(httpReq, "data: "+terminal+"\n\n"), err
			},
		),
	)
	xaiRequest := req
	xaiRequest.Model = "grok-4"
	xai, err := newXAIExecutor(cfg).Execute(
		xaiCtx, &cliproxyauth.Auth{
			ID: "xai-fixture", Provider: "xai",
			Attributes: map[string]string{"api_key": "fixture-key", "base_url": "https://fixture.invalid"},
		}, xaiRequest, opts,
	)
	if err != nil {
		t.Fatalf("execute xAI commentary fixture: %v; request=%s", err, xaiSent)
	}
	if gjson.GetBytes(xaiSent, `input.#(phase=="commentary")`).Exists() ||
		gjson.GetBytes(xaiSent, "input.1.content.0.text").Str != fixtureCodexProgress ||
		gjson.GetBytes(xai.Payload, "content.0.text").Str != fixtureCodexProgress ||
		bytes.Contains(xai.Payload, []byte(signature.CodexCommentaryMarker)) {
		t.Fatalf("xAI borrowed the Codex policy: request=%s response=%s", xaiSent, xai.Payload)
	}

	claudeReq := req
	claudeReq.Payload, _ = sjson.SetRawBytes(
		claudeReq.Payload, "messages.1.content.-1",
		[]byte(`{"type":"thinking","thinking":"legitimate provider history","signature":"native-compatible-shape"}`),
	)
	prepared, err := NewClaudeExecutor(cfg).prepareClaudeRequest(
		ctx,
		&cliproxyauth.Auth{
			ID: "claude-fixture", Provider: "claude",
			Attributes: map[string]string{"api_key": "fixture", "base_url": "https://fixture.invalid"},
		},
		claudeReq, opts, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	claudeBody, err := io.ReadAll(prepared.httpReq.Body)
	if err != nil || gjson.GetBytes(claudeBody, "messages.1.content.0.text").Str != fixtureCodexProgress ||
		gjson.GetBytes(claudeBody, "messages.1.content.1.signature").Str != "native-compatible-shape" ||
		bytes.Contains(claudeBody, []byte(signature.CodexCommentaryMarker)) {
		t.Fatalf("Claude-style transport changed non-carrier history: %v %s", err, claudeBody)
	}

	clean, err := sjson.DeleteBytes(claudeReq.Payload, "messages.1.content.0")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []sdk.Format{
		sdk.FormatOpenAI, sdk.FormatGemini, sdk.FormatAntigravity, sdk.FormatInteractions,
	} {
		if !sdk.Default().HasRequestTransformer(sdk.FormatClaude, target) {
			t.Errorf("target not registered: %s", target)
			continue
		}
		got, err := sdk.TranslateRequestChecked(
			ctx, sdk.FormatClaude, target, "fixture-model", claudeReq.Payload, false,
		)
		want, cleanErr := sdk.TranslateRequestChecked(ctx, sdk.FormatClaude, target, "fixture-model", clean, false)
		if err != nil || cleanErr != nil || !bytes.Equal(got, want) ||
			bytes.Contains(got, []byte(signature.CodexCommentaryMarker)) {
			t.Errorf(
				"%s: history differs after dropping the carrier: %v %v got=%s want=%s", target, err, cleanErr, got,
				want,
			)
		}
	}
}

func codexCommentaryClientHistory(t *testing.T, initial []byte, carrier string, texts []string) []byte {
	t.Helper()
	message, err := sjson.SetBytes(
		[]byte(`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":""}]}`),
		"content.0.thinking", fixtureCodexProgress,
	)
	if err != nil {
		t.Fatal(err)
	}
	message, _ = sjson.SetBytes(message, "content.0.signature", carrier)
	for _, text := range texts {
		part, _ := sjson.SetBytes([]byte(`{"type":"text"}`), "text", text)
		message, _ = sjson.SetRawBytes(message, "content.-1", part)
	}
	history, _ := sjson.SetRawBytes(initial, "messages.-1", message)
	history, _ = sjson.SetRawBytes(history, "messages.-1", []byte(`{"role":"user","content":"continue"}`))
	return history
}

func codexCommentaryClientOutput(t *testing.T, response []byte, stream bool) (carrier string, texts []string) {
	t.Helper()
	var stop string
	var usage int64
	if !stream {
		carrier = gjson.GetBytes(response, "content.0.signature").Str
		for _, block := range gjson.GetBytes(response, "content").Array() {
			if block.Get("type").Str == "text" {
				texts = append(texts, block.Get("text").Str)
			}
		}
		stop = gjson.GetBytes(response, "stop_reason").Str
		usage = gjson.GetBytes(response, "usage.output_tokens").Int()
	} else {
		for line := range strings.SplitSeq(string(response), "\n") {
			if raw, ok := strings.CutPrefix(line, "data: "); ok {
				event := gjson.Parse(raw)
				switch event.Get("delta.type").Str {
				case "signature_delta":
					carrier = event.Get("delta.signature").Str
				case "text_delta":
					texts = append(texts, event.Get("delta.text").Str)
				}
				if event.Get("type").Str == "message_delta" {
					stop = event.Get("delta.stop_reason").Str
					usage = event.Get("usage.output_tokens").Int()
				}
			}
		}
	}
	if stop != "end_turn" || usage != 3 {
		t.Fatalf("terminal status or usage changed (%s, %d): %s", stop, usage, response)
	}
	return carrier, texts
}
