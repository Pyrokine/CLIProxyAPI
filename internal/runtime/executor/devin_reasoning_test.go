package executor

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"google.golang.org/protobuf/encoding/protowire"
)

const devinFixtureToolA = "0:read/file"
const devinFixtureToolB = "other:tool"

func TestDevinRegisteredResponsesReasoningRoundTrip(t *testing.T) {
	gemini := append([]byte{1, 0x8f, 0x3d, 0x6b, 0x5f}, bytes.Repeat([]byte{0x74}, 40)...)
	for _, fixture := range []struct {
		model, kind, first, second string
	}{
		{"gpt-6-1-sol", "openai", testDevinReasoningList("one"), testDevinReasoningList("two")},
		{"swe-2", "sealed", "sealed.v1.first", "sealed.v1.second"},
		{
			"gemini-3-7-flash", "gemini", base64.StdEncoding.EncodeToString(gemini),
			base64.StdEncoding.EncodeToString(append(gemini, 0x75)),
		},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream=%t", fixture.kind, stream), func(t *testing.T) {
					middle := len(fixture.first) / 2
					usage := testDevinVarintField(nil, 2, 7)
					usage = testDevinVarintField(usage, 3, 2)
					usage = testDevinVarintField(usage, 4, 4)
					usage = testDevinVarintField(usage, 5, 3)
					frames := testDevinConnectStream(
						testDevinTextFrame(3, "before"),
						testDevinTextFrame(10, fixture.first[:middle]),
						testDevinReasoningToolFrame(devinFixtureToolA),
						testDevinTextFrame(10, fixture.first[middle:]),
						testDevinTextFrame(21, fixture.kind),
						testDevinTextFrame(3, "between"),
						testDevinTextFrame(9, "next thought"),
						testDevinTextFrame(21, fixture.kind),
						testDevinTextFrame(10, fixture.second),
						testDevinReasoningToolFrame(devinFixtureToolB),
						testDevinTextFrame(3, "after"),
						testDevinBytesField(nil, 7, usage),
					)
					var sent [][]byte
					ctx := util.WithRoundTripper(
						t.Context(), devinTestRoundTripper(
							func(req *http.Request) (*http.Response, error) {
								if req.URL.Host != "devin.invalid" || req.URL.Path != helps.DevinChatPath {
									return nil, fmt.Errorf("unexpected Devin URL: %s", req.URL)
								}
								_, wire, err := helps.ReadConnectFrame(req.Body)
								if err != nil {
									return nil, err
								}
								sent = append(sent, wire)
								data := frames
								if len(sent) > 1 {
									data = testDevinConnectStream(testDevinTextFrame(3, "settled"))
								}
								return devinReasoningTestResponse(req, data), nil
							},
						),
					)
					exec := NewDevinExecutor(&config.Config{})
					auth := devinReasoningTestAuth(t.Name())
					manager := cliproxyauth.NewManager(nil, nil, nil)
					manager.RegisterExecutor(exec)
					if _, err := manager.Register(ctx, auth); err != nil {
						t.Fatal(err)
					}
					models := registry.GetGlobalRegistry()
					models.RegisterClient(
						auth.ID, exec.Identifier(), []*registry.ModelInfo{{ID: fixture.model, Type: "devin"}},
					)
					t.Cleanup(func() { models.UnregisterClient(auth.ID) })
					manager.RefreshSchedulerEntry(auth.ID)
					opts := devinReasoningTestOptions(t.Name())
					opts.Stream = stream
					req := cliproxyexecutor.Request{
						Model: fixture.model, Payload: []byte(`{"model":"claude-payload-only","input":"start"}`),
					}
					var response gjson.Result
					done := make(map[int64]gjson.Result)
					if stream {
						result, err := manager.ExecuteStream(ctx, []string{"devin"}, req, opts)
						if err != nil {
							t.Fatal(err)
						}
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								t.Fatal(chunk.Err)
							}
							payload, _, _ := sseDataPayload(chunk.Payload)
							event := gjson.ParseBytes(payload)
							switch event.Get("type").String() {
							case "response.output_item.added":
								if event.Get("item.type").String() == "function_call" &&
									!done[event.Get("output_index").Int()-1].Exists() {
									t.Fatal("tool started before its signed thought closed")
								}
							case "response.output_item.done":
								done[event.Get("output_index").Int()] = event.Get("item")
							case "response.completed":
								response = event.Get("response")
							}
						}
					} else {
						result, err := manager.Execute(ctx, []string{"devin"}, req, opts)
						if err != nil {
							t.Fatal(err)
						}
						response = gjson.ParseBytes(result.Payload)
					}
					items := response.Get("output").Array()
					var types []string
					for i, item := range items {
						types = append(types, item.Get("type").String())
						if stream && item.Get("type").String() == "reasoning" && item.Raw != done[int64(i)].Raw {
							t.Fatalf("reasoning item %d differed at completion", i)
						}
					}
					if !slices.Equal(
						types, []string{
							"message", "reasoning", "function_call", "message", "reasoning", "function_call", "message",
						},
					) ||
						items[1].Get(
							"encrypted_content",
						).Str != fixture.first || items[4].Get("encrypted_content").Str != fixture.second ||
						items[4].Get(
							"summary.0.text",
						).Str != "next thought" || response.Get("usage.input_tokens").Int() != 10 ||
						response.Get("usage.output_tokens").
							Int() !=
							2 || response.Get("usage.total_tokens").Int() != 12 {
						t.Fatalf("unexpected signed Responses output: %s", response.Raw)
					}

					opts.Stream = false
					req.Payload = devinReasoningTestHistory(t, items[1], items[2], items[4], items[5])
					if _, err := manager.Execute(ctx, []string{"devin"}, req, opts); err != nil {
						t.Fatal(err)
					}
					if len(sent) != 2 {
						t.Fatalf("dispatches = %d, want two", len(sent))
					}
					prompts := allDevinBytesFields(t, sent[1], 3)
					if len(prompts) != 5 {
						t.Fatalf("wire has %d prompts; want user, two assistant/tool results", len(prompts))
					}
					for i, want := range []struct{ raw, callID string }{
						{fixture.first, devinFixtureToolA}, {fixture.second, devinFixtureToolB},
					} {
						assistant := prompts[i*2+1]
						if got := string(firstDevinBytesField(t, assistant, 12)); got != want.raw ||
							string(firstDevinBytesField(t, assistant, 18)) != fixture.kind {
							t.Fatalf("reasoning carrier %d changed: %q", i, got)
						}
						call := firstDevinBytesField(t, assistant, 6)
						if string(firstDevinBytesField(t, call, 1)) != want.callID ||
							string(firstDevinBytesField(t, prompts[i*2+2], 7)) != want.callID {
							t.Fatalf("original tool and result ID %d were not restored", i)
						}
					}
				},
			)
		}
	}
}

func TestDevinResponsesReasoningReplayRejectsOtherScopesAndPayloadRouting(t *testing.T) {
	const model = "devin/gpt-6-1-sol"
	const otherModel = "devin/gpt-6-sol"
	carrier := testDevinReasoningList("scoped")
	frames := testDevinConnectStream(
		testDevinTextFrame(9, "signed"), testDevinTextFrame(10, carrier),
		testDevinTextFrame(21, "openai"), testDevinReasoningToolFrame(devinFixtureToolA),
	)
	ctx := util.WithRoundTripper(
		t.Context(), devinTestRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				return devinReasoningTestResponse(req, frames), nil
			},
		),
	)
	auth := devinReasoningTestAuth(t.Name())
	opts := devinReasoningTestOptions(t.Name())
	exec := NewDevinExecutor(&config.Config{})
	req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"input":"start"}`)}
	result, err := exec.Execute(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	items := gjson.GetBytes(result.Payload, "output").Array()
	if len(items) != 2 || items[0].Get("encrypted_content").Str != carrier {
		t.Fatalf("fixture was not issued: %s", result.Payload)
	}
	req.Payload = devinReasoningTestHistory(t, items...)
	assertWire := func(
		t *testing.T,
		exec *DevinExecutor,
		auth *cliproxyauth.Auth,
		req cliproxyexecutor.Request,
		opts cliproxyexecutor.Options,
		want bool,
	) {
		t.Helper()
		prepared, err := exec.prepareDevinRequest(ctx, auth, req, opts, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, wire, err := helps.ReadConnectFrame(prepared.httpReq.Body)
		if err != nil {
			t.Fatal(err)
		}
		var hasCarrier bool
		for _, prompt := range allDevinBytesFields(t, wire, 3) {
			hasCarrier = hasCarrier || len(allDevinBytesFields(t, prompt, 12)) > 0
		}
		if hasCarrier != want {
			t.Fatalf("wire reasoning allowed = %t, want %t", hasCarrier, want)
		}
	}
	assertWire(t, exec, auth, req, opts, true)
	for _, tc := range []struct {
		name   string
		change func(*cliproxyauth.Auth, *cliproxyexecutor.Request, *cliproxyexecutor.Options)
	}{
		{
			"caller", func(_ *cliproxyauth.Auth, _ *cliproxyexecutor.Request, o *cliproxyexecutor.Options) {
				o.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = "another-caller"
			},
		},
		{
			"session", func(_ *cliproxyauth.Auth, _ *cliproxyexecutor.Request, o *cliproxyexecutor.Options) {
				o.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey] = "another-session"
			},
		},
		{
			"missing stable session",
			func(_ *cliproxyauth.Auth, _ *cliproxyexecutor.Request, o *cliproxyexecutor.Options) {
				delete(o.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
			},
		},
		{
			"credential", func(a *cliproxyauth.Auth, _ *cliproxyexecutor.Request, _ *cliproxyexecutor.Options) {
				a.ID = "other-credential"
			},
		},
		{
			"credential generation",
			func(a *cliproxyauth.Auth, _ *cliproxyexecutor.Request, _ *cliproxyexecutor.Options) { a.Generation++ },
		},
		{
			"token", func(a *cliproxyauth.Auth, _ *cliproxyexecutor.Request, _ *cliproxyexecutor.Options) {
				a.Attributes["api_key"] = "changed"
			},
		},
		{
			"issuer endpoint", func(a *cliproxyauth.Auth, _ *cliproxyexecutor.Request, _ *cliproxyexecutor.Options) {
				a.Attributes["base_url"] = "https://other.invalid"
			},
		},
		{
			"not Devin auth", func(a *cliproxyauth.Auth, _ *cliproxyexecutor.Request, _ *cliproxyexecutor.Options) {
				a.Provider = "gemini"
			},
		},
		{
			"different selected model",
			func(_ *cliproxyauth.Auth, r *cliproxyexecutor.Request, _ *cliproxyexecutor.Options) {
				r.Model = otherModel
			},
		},
		{
			"different selected UID",
			func(_ *cliproxyauth.Auth, r *cliproxyexecutor.Request, _ *cliproxyexecutor.Options) {
				r.Model += "(low)"
			},
		},
		{
			"valid unissued bytes",
			func(_ *cliproxyauth.Auth, r *cliproxyexecutor.Request, _ *cliproxyexecutor.Options) {
				r.Payload, _ = sjson.SetBytes(
					r.Payload, "input.1.encrypted_content", testDevinReasoningList("unissued"),
				)
			},
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				a, r, o := auth.Clone(), req, opts
				o.Metadata = maps.Clone(opts.Metadata)
				tc.change(a, &r, &o)
				assertWire(t, exec, a, r, o, false)
			},
		)
	}
	for path, value := range map[string]string{
		"model": "gemini-3-7-flash", "cascade_id": "different-cascade", "prompts.1.signature_type": "sealed",
	} {
		t.Run(
			"native-rule/"+path, func(t *testing.T) {
				configured := NewDevinExecutor(
					&config.Config{
						Payload: config.PayloadConfig{
							Override: []config.PayloadRule{
								{
									Models: []config.PayloadModelRule{{Name: "*", Protocol: "devin"}},
									Params: map[string]any{path: value},
								},
							},
						},
					},
				)
				assertWire(t, configured, auth, req, opts, false)
			},
		)
	}
	for _, target := range []string{"devin/gpt-6-1-sol", "gemini-3-7-flash", "devin/swe-2"} {
		t.Run(
			"shared-translator/"+target, func(t *testing.T) {
				body, err := sdktranslator.TranslateRequestChecked(
					ctx, sdktranslator.FormatOpenAIResponse,
					sdktranslator.FormatInteractions, target, req.Payload, false,
				)
				if err != nil || gjson.GetBytes(body, "input.1.type").Str != "function_call" ||
					gjson.GetBytes(body, "input.2.type").Str != "function_result" {
					t.Fatalf("unbound conversion changed the tool turn: %s (%v)", body, err)
				}
			},
		)
	}
	native := []byte(
		(`{"model":"devin/gpt-6-1-sol","input":[{"type":"thought","signature_type":"openai"},{` +
			`"type":"user_input","content":"go"}]}`),
	)
	native, _ = sjson.SetBytes(native, "input.0.signature", carrier)
	assertWire(
		t, exec, auth, cliproxyexecutor.Request{Model: model, Payload: native},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions}, false,
	)
}

func TestDevinResponsesReasoningOmitsIncompleteAndForeignCarriers(t *testing.T) {
	const gpt = "devin/gpt-6-1-sol"
	carrier := testDevinReasoningList("incomplete")
	for _, tc := range []struct {
		name, model, raw string
		types            []string
	}{
		{"missing type", gpt, carrier, nil},
		{"wrong type", gpt, carrier, []string{"gemini"}},
		{"conflicting type fragments", gpt, carrier, []string{"openai", "gemini"}},
		{"trailing partial carrier", gpt, carrier + "[", []string{"openai"}},
		{"incompatible selected family", "devin/swe-2", carrier, []string{"openai"}},
		{"unsealed", "devin/swe-2", "sealed.v1.", []string{"sealed"}},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
					frames := [][]byte{testDevinTextFrame(9, "summary stays"), testDevinTextFrame(3, "answer stays")}
					middle := len(tc.raw) / 2
					frames = append(frames, testDevinTextFrame(10, tc.raw[:middle]))
					for _, kind := range tc.types {
						frames = append(frames, testDevinTextFrame(21, kind))
					}
					frames = append(
						frames, testDevinTextFrame(10, tc.raw[middle:]), testDevinReasoningToolFrame(devinFixtureToolA),
					)
					body := testDevinConnectStream(frames...)
					ctx := util.WithRoundTripper(
						t.Context(), devinTestRoundTripper(
							func(req *http.Request) (*http.Response, error) {
								return devinReasoningTestResponse(req, body), nil
							},
						),
					)
					exec := NewDevinExecutor(&config.Config{})
					auth, opts := devinReasoningTestAuth(t.Name()), devinReasoningTestOptions(t.Name())
					req := cliproxyexecutor.Request{
						Model: tc.model, Payload: []byte(`{"model":"devin/gpt-6-1-sol","input":"start"}`),
					}
					var response gjson.Result
					if stream {
						result, err := exec.ExecuteStream(ctx, auth, req, opts)
						if err != nil {
							t.Fatal(err)
						}
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								t.Fatal(chunk.Err)
							}
							data, _, _ := sseDataPayload(chunk.Payload)
							event := gjson.ParseBytes(data)
							if event.Get("item.encrypted_content").Str != "" {
								t.Fatal("an incomplete or incompatible signature was emitted")
							}
							if event.Get("type").Str == "response.completed" {
								response = event.Get("response")
							}
						}
					} else {
						result, err := exec.Execute(ctx, auth, req, opts)
						if err != nil {
							t.Fatal(err)
						}
						response = gjson.ParseBytes(result.Payload)
					}
					if response.Get("output.0.encrypted_content").Str != "" ||
						response.Get("output.0.summary.0.text").Str != "summary stays" ||
						response.Get("output.1.content.0.text").Str != "answer stays" ||
						response.Get("output.2.call_id").Str != helps.EncodeDevinToolCallID(devinFixtureToolA) {
						t.Fatalf("unexpected visible response after omission: %s", response.Raw)
					}
				},
			)
		}
	}
}

func TestDevinResponsesReasoningFailedStreamDoesNotIssueReceipt(t *testing.T) {
	carrier := testDevinReasoningList("failed")
	var frames []byte
	for _, frame := range [][]byte{
		testDevinTextFrame(9, "first"), testDevinTextFrame(10, carrier),
		testDevinTextFrame(21, "openai"), testDevinReasoningToolFrame(devinFixtureToolA),
		testDevinTextFrame(9, "second"),
	} {
		frames = append(frames, helps.WrapConnectEnvelope(frame)...)
	}
	frames = append(
		frames, helps.WrapConnectEnvelopeWithFlag(
			helps.ConnectFlagEndStream,
			[]byte(`{"error":{"code":"permission_denied","message":"synthetic denial"}}`),
		)...,
	)
	ctx := util.WithRoundTripper(
		t.Context(), devinTestRoundTripper(
			func(req *http.Request) (*http.Response, error) {
				return devinReasoningTestResponse(req, frames), nil
			},
		),
	)
	exec := NewDevinExecutor(&config.Config{})
	auth := devinReasoningTestAuth(t.Name())
	opts := devinReasoningTestOptions(t.Name())
	req := cliproxyexecutor.Request{Model: "devin/gpt-6-1-sol", Payload: []byte(`{"input":"start"}`)}
	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	var observed string
	var fails, completed int
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			if testExecutorStatusCode(chunk.Err) != http.StatusForbidden {
				t.Fatalf("terminal status changed: %v", chunk.Err)
			}
			continue
		}
		payload, _, _ := sseDataPayload(chunk.Payload)
		event := gjson.ParseBytes(payload)
		switch event.Get("type").Str {
		case "response.output_item.done":
			if raw := event.Get("item.encrypted_content").Str; raw != "" {
				observed = raw
			}
		case "response.failed":
			fails++
		case "response.completed":
			completed++
		}
	}
	if observed != carrier || fails != 1 || completed != 0 {
		t.Fatalf(
			"partial stream had %d failures, %d completions, and reasoning=%t", fails, completed, observed == carrier,
		)
	}
	token, endpoint, _ := devinAuthCredentials(auth)
	if got := devinResponsesReasoningScope(ctx, auth, req, opts, token, endpoint).replayType(carrier); got != "" {
		t.Fatal("a failed response authorized later signed replay")
	}
}

func testDevinReasoningList(label string) string {
	token := make([]byte, 73)
	token[0] = 0x80
	return ` [{"type":"reasoning","id":"` + label + `","encrypted_content":"` + base64.RawURLEncoding.EncodeToString(
		token,
	) + `"}] `
}

func testDevinTextFrame(number protowire.Number, value string) []byte {
	return testDevinBytesField(nil, number, []byte(value))
}

func testDevinReasoningToolFrame(id string) []byte {
	tool := testDevinBytesField(nil, 1, []byte(id))
	tool = testDevinBytesField(tool, 2, []byte("lookup"))
	tool = testDevinBytesField(tool, 3, []byte(`{"q":1}`))
	return testDevinBytesField(nil, 6, tool)
}

func devinReasoningTestAuth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID: id, Provider: "devin", Generation: 1, Status: cliproxyauth.StatusActive,
		Attributes: map[string]string{
			"api_key": "synthetic-devin", "base_url": "https://devin.invalid", "device_seed": "fixture",
		},
	}
}

func devinReasoningTestOptions(session string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:      "synthetic-caller",
			cliproxyexecutor.ExecutionSessionMetadataKey: session,
		},
	}
}

func devinReasoningTestResponse(req *http.Request, frames []byte) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(bytes.NewReader(frames)),
		Header: http.Header{"Content-Type": {"application/connect+proto"}},
	}
}

func devinReasoningTestHistory(t *testing.T, items ...gjson.Result) []byte {
	t.Helper()
	input := []json.RawMessage{[]byte(`{"role":"user","content":"continue"}`)}
	for _, item := range items {
		input = append(input, []byte(item.Raw))
		if item.Get("type").Str == "function_call" {
			output, err := sjson.SetBytes(
				[]byte(`{"type":"function_call_output","output":"ok"}`), "call_id", item.Get("call_id").Str,
			)
			if err != nil {
				t.Fatal(err)
			}
			input = append(input, output)
		}
	}
	payload, err := json.Marshal(map[string]any{"model": "spoofed-devin/request-only", "input": input})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}
