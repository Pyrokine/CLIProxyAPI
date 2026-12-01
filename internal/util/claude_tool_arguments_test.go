package util_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestClaudeToolArgumentsPreserveUnconstrainedValues(t *testing.T) {
	const model = "gemini-3-flash-preview"
	const maximum = "9007199254740993"
	input := []byte(`{
		"messages":[{"role":"user","content":"lookup"}],
		"tools":[{"name":"Lookup_Item","input_schema":{
			"type":"object","properties":{"items":{"type":"array","items":{
				"type":"object","properties":{"limit":{"type":"integer","maximum":` + maximum + `}}
			}}}
		}}]
	}`)
	const providerResult = `{"candidates":[{"content":{"role":"model","parts":[
		{"functionCall":{"id":"synthetic-call","name":"Lookup_Item","args":{"items":[
			{"limit":` + maximum + `,"reason":"caller data","_":true}
		]}}}
	]},"finishReason":"STOP"}]}`
	ctx := sdktranslator.WithPluginHooks(t.Context(), nil)
	for _, tc := range []struct {
		format   sdktranslator.Format
		toolPath string
		response string
	}{
		{sdktranslator.FormatGemini, "tools.0.functionDeclarations.0", providerResult},
		{
			sdktranslator.FormatAntigravity, "request.tools.0.functionDeclarations.0",
			`{"response":` + providerResult + `}`,
		},
	} {
		t.Run(
			string(tc.format), func(t *testing.T) {
				request, err := sdktranslator.TranslateRequestChecked(
					ctx, sdktranslator.FormatClaude, tc.format, model, input, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				tool := gjson.GetBytes(request, tc.toolPath)
				if tool.Get("name").String() != "Lookup_Item" ||
					tool.Get("parametersJsonSchema.properties.items.items.properties.limit.maximum").Raw != maximum {
					t.Fatalf("tool declaration changed: %s", tool.Raw)
				}

				var state any
				result := sdktranslator.TranslateNonStream(
					ctx, tc.format, sdktranslator.FormatClaude, model, input, request, []byte(tc.response), &state,
				)
				if err := sdktranslator.ResponseTranslationError(&state); err != nil {
					t.Fatal(err)
				}
				toolUse := gjson.GetBytes(result, "content.0")
				item := toolUse.Get("input.items.0")
				if gjson.GetBytes(result, "stop_reason").String() != "tool_use" ||
					toolUse.Get("name").String() != "Lookup_Item" || item.Get("limit").Raw != maximum ||
					item.Get("reason").String() != "caller data" || item.Get("_").Type != gjson.True {
					t.Fatalf("unknown argument, tool identity or numeric precision changed: %s", result)
				}
			},
		)
	}
}

type toolProjectionTransport func(*http.Request) (*http.Response, error)

func (f toolProjectionTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestClaudeToolProjectionUsesActualWireSchema(t *testing.T) {
	const schema = `{
		"type":"object","properties":{
			"batch.groups":{"type":"array","items":{"type":"object","properties":{"count":{"type":"integer"}},
				"allOf":[{"type":"object","properties":{"count":{"type":"integer"}},"additionalProperties":false}]}},
			"quiet":{"$ref":"#/$defs/quiet"},
			"open":{"type":"object","properties":{"label":{"type":"string"}}},
			"literal":{"type":"object","additionalProperties":false,"properties":{"reason":{` +
		`"type":"string"},"_":{"type":"boolean"}}},
			"ambiguous":{"type":"object","anyOf":[{"type":"object","additionalProperties":false},{"type":"object"}]}
		},"$defs":{"quiet":{"type":"object","allOf":[{"type":"object","additionalProperties":false}]}}
	}`
	const first = `{"batch.groups":[{"count":9007199254740993,"_":true,` +
		`"unknown":"preserve"}],"open":{"label":"x","_":false}}`
	const second = `{"quiet":{"reason":"generated"},"literal":{"reason":"caller value","_":true},"ambiguous":{` +
		`"reason":"preserve"},"extra":{"reason":"preserve"}}`
	const schemaPath = "tools.0.functionDeclarations.0.parametersJsonSchema"
	for _, route := range []struct {
		name, model, prefix string
	}{
		{"gemini", "gemini-2.5-pro", ""},
		{"antigravity", "claude-sonnet-4-6", "request."},
	} {
		for _, projected := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(
					fmt.Sprintf("%s/projected=%t/stream=%t", route.name, projected, stream), func(t *testing.T) {
						ctx, cancel := context.WithTimeout(
							sdktranslator.WithPluginHooks(t.Context(), nil), 8*time.Second,
						)
						defer cancel()
						cfg := &config.Config{}
						var overrideSchema string
						if projected {
							// Model a compatibility override that expands references and cannot send closure keywords.
							legacy := util.CleanJSONSchemaForGemini(schema)
							for _, field := range []string{
								`properties.batch\.groups.items.additionalProperties`,
								"properties.quiet.additionalProperties",
							} {
								var err error
								legacy, err = sjson.Delete(legacy, field)
								if err != nil {
									t.Fatal(err)
								}
							}
							overrideSchema = util.CleanJSONSchemaForAntigravityJSONSchema(legacy)
						} else if route.name == "antigravity" {
							overrideSchema = schema
						}
						if overrideSchema != "" {
							cfg.Payload.OverrideRaw = []config.PayloadRule{
								{
									Models: []config.PayloadModelRule{{Name: route.model, Protocol: route.name}},
									Params: map[string]any{schemaPath: overrideSchema},
								},
							}
						}
						input := []byte(fmt.Sprintf(
							`{"model":%q,"max_tokens":128,"stream":%t,"messages":[{"role":"user",`+
								`"content":"example"}],"tools":[{"name":"read_file","input_schema":%s}]}`,
							route.model,
							stream,
							schema,
						))
						var sent []byte
						ctx = util.WithRoundTripper(
							ctx, toolProjectionTransport(
								func(req *http.Request) (*http.Response, error) {
									if req.URL.Host != "fixture.invalid" {
										return nil, fmt.Errorf("unexpected fixture host %q", req.URL.Host)
									}
									var err error
									sent, err = io.ReadAll(req.Body)
									if err != nil {
										return nil, err
									}
									wireName := gjson.GetBytes(
										sent, route.prefix+"tools.0.functionDeclarations.0.name",
									).String()
									if wireName == "" {
										return nil, fmt.Errorf("fixture tool declaration is missing: %s", sent)
									}
									wrap := func(frame string) string {
										if route.name == "antigravity" {
											return `{"response":` + frame + `}`
										}
										return frame
									}
									start := fmt.Sprintf(
										`{"functionCall":{"name":%q,"id":"fixture-call","args":%s}}`, wireName, first,
									)
									const usage = `],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`
									const frame = `{"candidates":[{"content":{"role":"model","parts":[`
									frameEnd := `]},"finishReason":"STOP"}` + usage
									body, contentType := "", "application/json"
									if stream {
										signature := `,"thoughtSignature":"EgYKBAECAwQ="`
										body = "data: " + wrap(frame+start+`]}}]}`) + "\n\n" +
											"data: " + wrap(
											frame+
												`{"functionCall":{"args":`+second+`}`+signature+`}`+frameEnd,
										) + "\n\n"
										contentType = "text/event-stream"
									} else {
										args := first[:len(first)-1] + "," + second[1:]
										body = wrap(
											frame + fmt.Sprintf(
												`{"functionCall":{"name":%q,"id":"fixture-call","args":%s}}`, wireName,
												args,
											) + frameEnd,
										)
									}
									return &http.Response{
										StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
										Body: io.NopCloser(strings.NewReader(body)), Request: req,
									}, nil
								},
							),
						)
						type protocolExecutor interface {
							Execute(
								context.Context,
								*cliproxyauth.Auth,
								cliproxyexecutor.Request,
								cliproxyexecutor.Options,
							) (cliproxyexecutor.Response, error)
							ExecuteStream(
								context.Context,
								*cliproxyauth.Auth,
								cliproxyexecutor.Request,
								cliproxyexecutor.Options,
							) (*cliproxyexecutor.StreamResult, error)
						}
						var ex protocolExecutor = runtimeexecutor.NewGeminiExecutor(cfg)
						if route.name == "antigravity" {
							ex = runtimeexecutor.NewAntigravityExecutor(cfg)
						}
						auth := &cliproxyauth.Auth{
							ID: "fixture-tool-projection", Provider: route.name,
							Attributes: map[string]string{
								"base_url": "https://fixture.invalid", "api_key": "fixture-key",
							},
							Metadata: map[string]any{
								"access_token": "fixture-token", "project_id": "fixture-project",
								"expired": time.Now().Add(time.Hour).Format(time.RFC3339),
							},
						}
						req := cliproxyexecutor.Request{Model: route.model, Payload: input}
						opts := cliproxyexecutor.Options{
							SourceFormat: sdktranslator.FormatClaude, OriginalRequest: input,
						}
						var args gjson.Result
						if stream {
							result, err := ex.ExecuteStream(ctx, auth, req, opts)
							if err != nil {
								t.Fatal(err)
							}
							var output strings.Builder
							for chunk := range result.Chunks {
								if chunk.Err != nil {
									t.Fatal(chunk.Err)
								}
								output.Write(chunk.Payload)
							}
							var arguments strings.Builder
							name, signature, stop := "", "", ""
							starts := 0
							for _, event := range claudeProjectionEvents(output.String()) {
								if event.Get("content_block.type").String() == "tool_use" {
									starts++
									name = event.Get("content_block.name").String()
									if direct := event.Get("content_block.signature").String(); direct != "" {
										signature = direct
									}
								}
								if delta := event.Get("delta.signature").String(); delta != "" {
									signature = delta
								}
								if outcome := event.Get("delta.stop_reason").String(); outcome != "" {
									stop = outcome
								}
								arguments.WriteString(event.Get("delta.partial_json").String())
							}
							wantSignature := "EgYKBAECAwQ="
							if route.name == "antigravity" {
								wantSignature = "claude#" + wantSignature
							}
							if starts != 1 || name != "read_file" || signature != wantSignature || stop != "tool_use" ||
								!gjson.Valid(arguments.String()) {
								t.Fatalf("invalid signed continuation: %s", output.String())
							}
							args = gjson.Parse(arguments.String())
						} else {
							result, err := ex.Execute(ctx, auth, req, opts)
							if err != nil {
								t.Fatal(err)
							}
							tool := gjson.GetBytes(result.Payload, "content.0")
							if tool.Get("name").String() != "read_file" || gjson.GetBytes(
								result.Payload, "stop_reason",
							).String() != "tool_use" {
								t.Fatalf("invalid tool result: %s", result.Payload)
							}
							args = tool.Get("input")
						}
						wire := gjson.GetBytes(sent, route.prefix+schemaPath)
						const batchPath = `batch\.groups.0`
						if wire.Get(`properties.batch\.groups.items.properties._`).Exists() != projected ||
							wire.Get("properties.quiet.properties.reason").Exists() != projected {
							t.Fatalf("fixture projection missing or unexpectedly sent: %s", wire.Raw)
						}
						if args.Get(
							batchPath+"._",
						).Exists() == projected || args.Get("quiet.reason").Exists() == projected ||
							args.Get(batchPath+".count").Raw != "9007199254740993" ||
							args.Get(batchPath+".unknown").String() != "preserve" ||
							args.Get("open._").Type != gjson.False ||
							args.Get("literal._").Type != gjson.True ||
							args.Get("literal.reason").String() != "caller value" ||
							args.Get("ambiguous.reason").String() != "preserve" ||
							args.Get("extra.reason").String() != "preserve" {
							t.Fatalf("projected argument mismatch: %s", args.Raw)
						}
					},
				)
			}
		}
	}
}

func TestClaudeToolArgumentsPreserveOpaqueShapes(t *testing.T) {
	ctx := sdktranslator.WithPluginHooks(t.Context(), nil)
	for _, format := range []sdktranslator.Format{sdktranslator.FormatGemini, sdktranslator.FormatAntigravity} {
		for _, args := range []string{
			`[9007199254740993,{"reason":"caller data","_":true}]`, `null`, `{"_":true,"reason":"undeclared"}`,
		} {
			body := `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"unknown","args":` +
				args + `}}]},"finishReason":"STOP"}]}`
			if format == sdktranslator.FormatAntigravity {
				body = `{"response":` + body + `}`
			}
			result := sdktranslator.TranslateNonStream(
				ctx, format, sdktranslator.FormatClaude, "gemini-2.5-pro", nil, nil, []byte(body), nil,
			)
			if got := gjson.GetBytes(result, "content.0.input").Raw; got != args {
				t.Errorf("%s opaque input = %s, want %s", format, got, args)
			}
		}
	}
}

func TestAntigravityClaudeSignedToolContinuationReplays(t *testing.T) {
	const model = "gemini-3.6-flash-high"
	const signature = "EgYKBAECAwQ="
	ctx := sdktranslator.WithPluginHooks(t.Context(), nil)
	const tool = `{"name":"lookup","input_schema":{"type":"object","properties":{"label":{"type":"string"}}}}`
	original := []byte(`{"messages":[{"role":"user","content":"lookup"}],"tools":[` + tool + `]}`)
	sent, err := sdktranslator.TranslateRequestChecked(
		ctx, sdktranslator.FormatClaude, sdktranslator.FormatAntigravity, model, original, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	var state any
	var output strings.Builder
	for _, raw := range []string{
		`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","id":"fixture-call",` +
			`"args":{}}}]}}]}}`,
		(`{"response":{"candidates":[{"content":{"parts":[{` +
			`"functionCall":{"args":{"label":"example"}},` +
			`"thought_signature":"`) + signature + `"}]},"finishReason":"STOP"}]}}`,
		"[DONE]",
	} {
		for _, chunk := range sdktranslator.TranslateStream(
			ctx, sdktranslator.FormatAntigravity, sdktranslator.FormatClaude, model, original, sent, []byte(raw),
			&state,
		) {
			output.Write(chunk)
		}
	}
	var block gjson.Result
	var input strings.Builder
	carrier := ""
	starts := 0
	for _, event := range claudeProjectionEvents(output.String()) {
		if content := event.Get("content_block"); content.Get("type").String() == "tool_use" {
			block = content
			starts++
		}
		input.WriteString(event.Get("delta.partial_json").String())
		if raw := event.Get("delta.signature").String(); raw != "" {
			carrier = raw
		}
	}
	toolID := util.GeminiClaudeToolUseID("fixture-call", "lookup", `{}`)
	if starts != 1 || block.Get("id").String() != toolID || input.String() != `{"label":"example"}` || carrier == "" {
		t.Fatalf("incorrect tool continuation: %s", output.String())
	}
	blockRaw, err := sjson.SetRaw(block.Raw, "input", input.String())
	if err != nil {
		t.Fatal(err)
	}
	replay := []byte(fmt.Sprintf(
		`{"messages":[{"role":"user","content":"lookup"},
		{"role":"assistant","content":[%s,{"type":"thinking","thinking":"","signature":%q}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"found"}]}],"tools":[%s]}`,
		blockRaw, carrier, toolID, tool,
	))
	request, err := sdktranslator.TranslateRequestChecked(
		ctx, sdktranslator.FormatClaude, sdktranslator.FormatAntigravity, model, replay, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	part := gjson.GetBytes(request, "request.contents.1.parts.0")
	if part.Get("functionCall.name").String() != "lookup" ||
		part.Get("functionCall.args.label").String() != "example" ||
		part.Get("thoughtSignature").String() != signature {
		t.Fatalf("continuation signature did not return with its tool: %s", request)
	}
}

func TestAntigravityClaudeMalformedCallAfterVisibleOutput(t *testing.T) {
	const model = "claude-sonnet-4-6"
	ctx := sdktranslator.WithPluginHooks(t.Context(), nil)
	original := []byte(`{"model":"` + model + `","stream":true,"messages":[{"role":"user","content":"example"}]}`)
	sent, err := sdktranslator.TranslateRequestChecked(
		ctx, sdktranslator.FormatClaude, sdktranslator.FormatAntigravity, model, original, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	const text = `"content":{"parts":[{"text":"available result"}]},`
	const usage = `,"usageMetadata":{"promptTokenCount":13,"cachedContentTokenCount":3,"candidatesTokenCount":2}`
	const finish = `"finishReason":"MALFORMED_FUNCTION_CALL"`
	const start = `{"response":{"candidates":[{`
	for _, sameFrame := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("same_frame=%t", sameFrame), func(t *testing.T) {
				var state any
				var output strings.Builder
				appendFrame := func(raw string) {
					for _, event := range sdktranslator.TranslateStream(
						ctx, sdktranslator.FormatAntigravity, sdktranslator.FormatClaude, model, original, sent,
						[]byte(raw), &state,
					) {
						output.Write(event)
					}
				}
				if sameFrame {
					appendFrame(start + text + finish + `}]` + usage + `}}`)
				} else {
					appendFrame(start + strings.TrimSuffix(text, ",") + `}]}}`)
					appendFrame(start + finish + `}]` + usage + `}}`)
				}
				appendFrame("[DONE]")
				var visible, accounted bool
				var kinds []string
				for _, event := range claudeProjectionEvents(output.String()) {
					kind := event.Get("type").String()
					kinds = append(kinds, kind)
					switch kind {
					case "content_block_delta":
						visible = visible || event.Get("delta.text").String() == "available result"
					case "message_delta":
						accounted = event.Get("usage.input_tokens").Int() == 10 &&
							event.Get("usage.output_tokens").Int() == 2 &&
							event.Get("usage.cache_read_input_tokens").Int() == 3 &&
							!event.Get("delta.stop_reason").Exists()
					case "error":
						if event.Get("error.type").String() != "api_error" ||
							event.Get("error.message").
								String() !=
								"Upstream Gemini returned a malformed function call" {
							t.Fatalf("unexpected error: %s", event.Raw)
						}
					}
				}
				if !visible || !accounted || strings.Join(
					kinds, ",",
				) != "message_start,content_block_start,content_block_delta,content_block_stop,message_delta,error" {
					t.Fatalf("incorrect malformed-call event sequence: %s", output.String())
				}
			},
		)
	}
	result := sdktranslator.TranslateNonStream(
		ctx, sdktranslator.FormatAntigravity, sdktranslator.FormatClaude, model, original, sent,
		[]byte(start+text+finish+`}]`+usage+`}}`), nil,
	)
	if gjson.GetBytes(result, "content.0.text").String() != "available result" || gjson.GetBytes(
		result, "stop_reason",
	).String() != "end_turn" {
		t.Fatalf("non-stream visible output compatibility changed: %s", result)
	}
}

func claudeProjectionEvents(stream string) []gjson.Result {
	var events []gjson.Result
	for line := range strings.SplitSeq(stream, "\n") {
		if payload, ok := strings.CutPrefix(line, "data: "); ok {
			events = append(events, gjson.Parse(payload))
		}
	}
	return events
}
