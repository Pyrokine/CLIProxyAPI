package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdk "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const vertexToolFixtureModel = "gemini-3.7-flash"

const vertexToolFixtureUsage = ((`"usageMetadata":{"promptTokenCount":0,` +
	`"candidatesTokenCount":0,"thoughtsTokenCount":0,`) +
	`"cachedContentTokenCount":0,"totalTokenCount":0}`)

func vertexToolFixtureWire(frames ...string) string {
	return "data: " + strings.Join(frames, "\n\ndata: ") + "\n\n"
}

func runVertexToolFixture(
	t *testing.T,
	ctx context.Context,
	cfg *config.Config,
	format sdk.Format,
	request string,
	body func([]byte, context.Context) io.ReadCloser,
) <-chan core.StreamChunk {
	t.Helper()
	ctx = util.WithRoundTripper(
		ctx, vertexUsageRoundTripFunc(
			func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "vertex.fixture.invalid" || !strings.HasSuffix(
					req.URL.Path, ":streamGenerateContent",
				) || req.URL.Query().Get("alt") != "sse" {
					return nil, fmt.Errorf("unexpected Vertex fixture target %s", req.URL)
				}
				if req.Header.Get("X-Goog-Api-Key") != "fixture-key" {
					return nil, fmt.Errorf("synthetic Vertex credential is missing")
				}
				sent, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: body(sent, req.Context()), Request: req,
				}, nil
			},
		),
	)
	stream, err := NewGeminiVertexExecutor(cfg).ExecuteStream(
		ctx, &cliproxyauth.Auth{
			ID: t.Name(), Provider: "vertex",
			Attributes: map[string]string{"api_key": "fixture-key", "base_url": "https://vertex.fixture.invalid"},
		}, core.Request{Model: vertexToolFixtureModel, Payload: []byte(request)},
		core.Options{SourceFormat: format, ResponseFormat: format, OriginalRequest: []byte(request), Stream: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	return stream.Chunks
}

func vertexToolFixtureEvents(t *testing.T, payload []byte) []gjson.Result {
	t.Helper()
	var events []gjson.Result
	for line := range strings.SplitSeq(string(payload), "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if !strings.HasPrefix(line, "{") {
			continue
		}
		if !gjson.Valid(line) {
			t.Fatalf("invalid JSON: %s", line)
		}
		events = append(events, gjson.Parse(line))
	}
	return events
}

func TestVertexPartialToolArgumentsThroughRegisteredFormats(t *testing.T) {
	for _, tc := range []struct {
		format  sdk.Format
		request string
	}{
		{
			sdk.FormatClaude,
			(`{"model":"gemini-3.7-flash","max_tokens":128,"messages":[{"role":"user","content":"example"}],` +
				`"tools":[{"name":"lookup","input_schema":{"type":"object","additionalProperties":false,` +
				`"properties":{"city":{"type":"string"}}}}]}`),
		},
		{
			sdk.FormatOpenAI,
			(`{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"example"}],"tools":[{` +
				`"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"stream":true}`),
		},
		{
			sdk.FormatOpenAIResponse,
			(`{"model":"gemini-3.7-flash","input":"example","tools":[{"type":"function","name":"lookup",` +
				`"parameters":{"type":"object"}}],"stream":true}`),
		},
	} {
		t.Run(
			tc.format.String(), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				cfg := &config.Config{}
				if tc.format == sdk.FormatClaude {
					const toolSchema = `{"type":"object","properties":{"city":{"type":"string"},` +
						`"_":{"type":"boolean"}},"required":["_"]}`
					cfg.Payload.OverrideRaw = []config.PayloadRule{
						{
							Models: []config.PayloadModelRule{{Name: vertexToolFixtureModel}},
							Params: map[string]any{
								"tools.0.functionDeclarations.0.parametersJsonSchema": toolSchema,
							},
						},
					}
				}
				start := `{"responseId":"vertex-fixture","candidates":[{"index":0,"content":{"parts":[` +
					`{"thoughtSignature":"` + validGeminiExecutorThoughtSignature() +
					(`","functionCall":{"id":"native-a","name":"lookup","partialArgs":[{"jsonPath":"$.city",` +
						`"stringValue":"New ","willContinue":true}],"willContinue":true}},{"functionCall":{` +
						`"id":"native-b","name":"lookup","partialArgs":[{"jsonPath":"$.region","stringValue":"South ` +
						`","willContinue":true}],"willContinue":true}}]}},{"index":4,"content":{"parts":[{` +
						`"functionCall":{"id":"native-other","name":"lookup","partialArgs":[{"jsonPath":"$.city",` +
						`"stringValue":"Lis","willContinue":true}],"willContinue":true}}]}}]}`)
				const other = (`{"candidates":[{"index":4,"content":{"parts":[{"functionCall":{"id":"native-other",` +
					`"partialArgs":[{"jsonPath":"$.city","stringValue":"bon"}],"willContinue":false}}]},` +
					`"finishReason":"STOP"}]}`)
				const finish = (`{"candidates":[{"index":0,"content":{"parts":[{"functionCall":{` +
					`"partialArgs":[{"jsonPath":"$.region","stringValue":"Bay"}]}},{` +
					`"functionCall":{"id":"native-a","partialArgs":[{` +
					`"jsonPath":"$.city","stringValue":"York"},{"jsonPath":"$._",` +
					`"boolValue":true}],"willContinue":false}},{"functionCall":{` +
					`"id":"native-whole","name":"lookup","args":{"whole":0},` +
					`"partialArgs":[]}}]},"finishReason":"STOP"}],`) + vertexToolFixtureUsage + `}`
				stream := runVertexToolFixture(
					t, ctx, cfg, tc.format, tc.request, func(sent []byte, _ context.Context) io.ReadCloser {
						if gjson.GetBytes(sent, "tools.0.functionDeclarations.0.name").String() != "lookup" {
							t.Errorf("declared tool missing from Vertex request: %s", sent)
						}
						return io.NopCloser(strings.NewReader(vertexToolFixtureWire(start, other, finish)))
					},
				)

				byIndex, args, doneArgs := map[string]string{}, map[string]string{}, map[string]string{}
				starts, stops := map[string]int{}, map[string]int{}
				var wire strings.Builder
				var final gjson.Result
				var signature, firstProgress bool
				for chunk := range stream {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					wire.Write(chunk.Payload)
					if strings.Contains(string(chunk.Payload), "New ") && !strings.Contains(
						string(chunk.Payload), "York",
					) {
						firstProgress = true
					}
					for _, event := range vertexToolFixtureEvents(t, chunk.Payload) {
						index := event.Get("index").String()
						kind := event.Get("type").String()
						switch tc.format {
						case sdk.FormatClaude:
							switch kind {
							case "content_block_start":
								if event.Get("content_block.type").String() == "tool_use" {
									id := event.Get("content_block.id").String()
									byIndex[index] = id
									starts[id]++
									signature = signature ||
										id == "native-a" && event.Get("content_block.signature").String() != ""
								}
							case "content_block_delta":
								args[byIndex[index]] += event.Get("delta.partial_json").String()
							case "content_block_stop":
								stops[byIndex[index]]++
							case "message_delta":
								final = event
							}
						case sdk.FormatOpenAI:
							choice := event.Get("choices.0")
							for _, item := range choice.Get("delta.tool_calls").Array() {
								index = choice.Get("index").String() + ":" + item.Get("index").String()
								if id := item.Get("id").String(); id != "" {
									byIndex[index] = id
									starts[id]++
								}
								args[byIndex[index]] += item.Get("function.arguments").String()
							}
							if choice.Get("finish_reason").String() == "tool_calls" {
								stops[choice.Get("index").String()]++
								final = event
							}
						case sdk.FormatOpenAIResponse:
							index = event.Get("output_index").String()
							switch kind {
							case "response.output_item.added":
								if id := event.Get("item.call_id").String(); id != "" {
									byIndex[index] = id
									starts[id]++
								}
							case "response.function_call_arguments.delta":
								args[byIndex[index]] += event.Get("delta").String()
							case "response.function_call_arguments.done":
								doneArgs[byIndex[index]] = event.Get("arguments").String()
								stops[byIndex[index]]++
							case "response.completed":
								final = event
							}
						}
					}
				}
				want := map[string]string{
					"native-a": `{"city":"New York","_":true}`, "native-b": `{"region":"South Bay"}`,
					"native-whole": `{"whole":0}`,
				}
				usagePath := "usage.total_tokens"
				switch tc.format {
				case sdk.FormatClaude:
					want["native-a"] = `{"city":"New York"}`
					usagePath = "usage.output_tokens"
					if !signature || final.Get("delta.stop_reason").String() != "tool_use" || strings.Count(
						wire.String(), "event: message_stop",
					) != 1 {
						t.Fatalf("Claude finish/signature mismatch: %s", wire.String())
					}
				case sdk.FormatOpenAI:
					want["native-other"] = `{"city":"Lisbon"}`
					if stops["0"] != 1 || stops["4"] != 1 {
						t.Fatalf("Chat candidate finishes: %v", stops)
					}
				case sdk.FormatOpenAIResponse:
					want["native-other"] = `{"city":"Lisbon"}`
					usagePath = "response.usage.total_tokens"
					for _, item := range final.Get("response.output").Array() {
						if id := item.Get("call_id").String(); id != "" && item.Get("arguments").String() != want[id] {
							t.Fatalf("terminal tool %s has incorrect arguments: %s", id, item.Raw)
						}
					}
				}
				if !firstProgress || final.Get(usagePath).Type != gjson.Number || final.Get(usagePath).Int() != 0 ||
					len(starts) != len(want) {
					t.Fatalf(
						"progress=%t, starts=%v, zero usage=%q\n%s", firstProgress, starts, final.Get(usagePath).Raw,
						wire.String(),
					)
				}
				for id, value := range want {
					if starts[id] != 1 || args[id] != value || tc.format != sdk.FormatOpenAI && stops[id] != 1 ||
						tc.format == sdk.FormatOpenAIResponse && doneArgs[id] != value {
						t.Fatalf(
							"%s: count=%d, stop=%d, arguments=%q, done=%q; want %q\n%s", id, starts[id], stops[id],
							args[id], doneArgs[id], value, wire.String(),
						)
					}
				}
			},
		)
	}
}

func TestVertexPartialToolArgumentsFailureAndCancellation(t *testing.T) {
	const part = ((`{"candidates":[{"index":0,"content":{"parts":[{"functionCall":{` +
		`"id":"native-pending","name":"lookup",`) +
		`"partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}]}`)
	for _, f := range []sdk.Format{sdk.FormatClaude, sdk.FormatOpenAI, sdk.FormatOpenAIResponse} {
		for _, tc := range []struct{ name, finish string }{
			{"incomplete", `{"candidates":[{"index":0,"finishReason":"STOP"}],` + vertexToolFixtureUsage + `}`},
			{"upstream-error", `{"error":{"code":503,"status":"UNAVAILABLE","message":"fixture upstream error"}}`},
			{"explicit-end", `[DONE]`},
			{"truncated", ""},
			{"cancel", ""},
		} {
			t.Run(
				f.String()+"/"+tc.name, func(t *testing.T) {
					capture := &captureUsagePlugin{records: make(chan usage.Record, 2)}
					registerTestUsagePlugin(t, capture)
					ctx, cancel := context.WithTimeout(
						usage.WithRequestedModelAlias(t.Context(), t.Name()), 5*time.Second,
					)
					defer cancel()
					const request = ((`{"model":"gemini-3.7-flash","max_tokens":64,` +
						`"input":"example","messages":[{"role":"user",`) +
						`"content":"example"}],"stream":true}`)
					stream := runVertexToolFixture(
						t, ctx, &config.Config{}, f, request, func(_ []byte, reqCtx context.Context) io.ReadCloser {
							if tc.name != "cancel" {
								frames := []string{part}
								if tc.finish != "" {
									frames = append(frames, tc.finish)
								}
								return io.NopCloser(strings.NewReader(vertexToolFixtureWire(frames...)))
							}
							reader, writer := io.Pipe()
							go func() {
								_, _ = io.WriteString(writer, vertexToolFixtureWire(part))
								<-reqCtx.Done()
								_ = writer.CloseWithError(reqCtx.Err())
							}()
							return reader
						},
					)
					var streamErr error
					var observed bool
					for chunk := range stream {
						if chunk.Err != nil {
							streamErr = chunk.Err
							continue
						}
						if strings.Contains(string(chunk.Payload), "New ") {
							observed = true
							if tc.name == "cancel" {
								cancel()
							}
						}
						for _, event := range vertexToolFixtureEvents(t, chunk.Payload) {
							switch event.Get("type").String() {
							case "message_stop",
								"response.completed",
								"response.output_item.done",
								"response.function_call_arguments.done":
								t.Errorf("incomplete call emitted a success terminal: %s", event.Raw)
							}
							if reason := event.Get("choices.0.finish_reason"); reason.Exists() &&
								reason.Type != gjson.Null {
								t.Errorf("incomplete call emitted a finish reason: %s", event.Raw)
							}
						}
					}
					if !observed {
						t.Fatal("initial argument delta was not delivered")
					}
					record := testWaitForDevinUsageRecord(t, capture.records)
					if !record.Failed || record.Alias != t.Name() {
						t.Fatalf("usage outcome: %+v", record)
					}
					if tc.name == "cancel" {
						if record.Fail.StatusCode != 499 {
							t.Fatalf("cancellation outcome: %+v", record.Fail)
						}
						return
					}
					var disposition core.ExecutionDispositionError
					if !errors.As(
						streamErr, &disposition,
					) || disposition.ExecutionDisposition().DispatchPhase != core.DispatchPhaseResponseStarted ||
						disposition.ExecutionDisposition().RetryDirective != core.RetryDirectiveNoRetry {
						t.Fatalf("stream error does not carry response_started/no_retry: %v", streamErr)
					}
				},
			)
		}
	}
}

func TestVertexPartialToolArgumentsResponsesRepeatedCandidateID(t *testing.T) {
	const first = (`{"candidates":[{"index":0,"content":{"parts":[{"functionCall":{"id":"native-id","name":"lookup",` +
		`"partialArgs":[{"jsonPath":"$.name","stringValue":"north ","willContinue":true}],"willContinue":true}}]}},{` +
		`"index":1,"content":{"parts":[{"functionCall":{"id":"native-id","name":"lookup","partialArgs":[{` +
		`"jsonPath":"$.name","stringValue":"south ","willContinue":true}],"willContinue":true}}]}}]}`)
	const last = (`{"candidates":[{"index":1,"content":{"parts":[{"functionCall":{` +
		`"id":"native-id","partialArgs":[{"jsonPath":"$.name","stringValue":"pier"}]}}]` +
		`},"finishReason":"STOP"},{"index":0,"content":{"parts":[{"functionCall":{` +
		`"id":"native-id","partialArgs":[{"jsonPath":"$.name","stringValue":"gate"}]}}]` +
		`},"finishReason":"STOP"}],`) + vertexToolFixtureUsage + `}`
	stream := runVertexToolFixture(
		t, t.Context(), &config.Config{}, sdk.FormatOpenAIResponse, `{"input":"example"}`,
		func([]byte, context.Context) io.ReadCloser {
			return io.NopCloser(strings.NewReader(vertexToolFixtureWire(first, last)))
		},
	)
	var output gjson.Result
	for chunk := range stream {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		for _, event := range vertexToolFixtureEvents(t, chunk.Payload) {
			if event.Get("type").String() == "response.completed" {
				output = event.Get("response.output")
			}
		}
	}
	a, b := output.Get("0"), output.Get("1")
	if a.Get("call_id").String() != "native-id" || b.Get("call_id").String() != "native-id" ||
		a.Get("id").String() == b.Get("id").String() || a.Get("arguments").String() != `{"name":"north gate"}` ||
		b.Get("arguments").String() != `{"name":"south pier"}` {
		t.Fatalf("candidate tools lost their identity or arguments: %s", output.Raw)
	}
}

func TestVertexPartialToolArgumentsResponsesSearchAndApplyPatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const req = ((`{"model":"gemini-3.7-flash","input":"example","tools":[{` +
		`"type":"tool_search","execution":"client"},{`) +
		`"type":"custom","name":"apply_patch"}],"stream":true}`)
	const first = (`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"tool_search","id":"native-search",` +
		`"partialArgs":[{"jsonPath":"$.query","stringValue":"side ","willContinue":true}],"willContinue":true}},{` +
		`"functionCall":{"name":"apply_patch","id":"native-patch","partialArgs":[{"jsonPath":"$.input",` +
		`"stringValue":"*** Begin Patch\n","willContinue":true}],"willContinue":true}}]}}]}`)
	const last = (`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"native-patch",` +
		`"partialArgs":[{"jsonPath":"$.input","stringValue":"*** End Patch"}]}},{` +
		`"functionCall":{"id":"native-search","partialArgs":[{"jsonPath":"$.query",` +
		`"stringValue":"door"}]}}]},"finishReason":"STOP"}],`) + vertexToolFixtureUsage + `}`
	stream := runVertexToolFixture(
		t, ctx, &config.Config{}, sdk.FormatOpenAIResponse, req, func(sent []byte, _ context.Context) io.ReadCloser {
			if !strings.Contains(string(sent), `"name":"tool_search"`) || !strings.Contains(
				string(sent), `"name":"apply_patch"`,
			) {
				t.Errorf("native tool declarations missing from request: %s", sent)
			}
			return io.NopCloser(strings.NewReader(vertexToolFixtureWire(first, last)))
		},
	)
	var search, patch, final gjson.Result
	var searchAdded, patchDeltas string
	for chunk := range stream {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		for _, event := range vertexToolFixtureEvents(t, chunk.Payload) {
			item := event.Get("item")
			switch event.Get("type").String() {
			case "response.output_item.added":
				if item.Get("type").String() == "tool_search_call" {
					searchAdded = item.Get("id").String()
				}
			case "response.output_item.done":
				switch item.Get("type").String() {
				case "tool_search_call":
					search = item
				case "custom_tool_call":
					patch = item
				}
			case "response.custom_tool_call_input.delta":
				patchDeltas += event.Get("delta").String()
			case "response.completed":
				final = event.Get("response")
			}
		}
	}
	if searchAdded != "tsc_native-search" || search.Get("id").String() != searchAdded ||
		search.Get("call_id").String() != "native-search" ||
		search.Get("arguments.query").String() != "side door" ||
		final.Get("output.0").Raw != search.Raw {
		t.Fatalf("search added=%q done=%s final=%s", searchAdded, search.Raw, final.Raw)
	}
	const input = "*** Begin Patch\n*** End Patch"
	if patchDeltas != input || patch.Get("input").String() != input ||
		patch.Get("call_id").String() != "native-patch" ||
		final.Get("output.1").Raw != patch.Raw {
		t.Fatalf("patch deltas=%q done=%s final=%s", patchDeltas, patch.Raw, final.Raw)
	}
}
