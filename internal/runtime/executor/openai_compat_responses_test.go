package executor

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestChannelPayloadProviderScope(t *testing.T) {
	models := []config.PayloadModelRule{
		{
			Name: "shared", Provider: " North ", FromProtocol: "responses",
			Protocol: "openai", Headers: map[string]string{"X-App": "client-*"}, Exist: []string{"text"},
		},
	}
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Default: []config.PayloadRule{
				{Models: models, Params: map[string]any{"a": true}},
				{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"legacy": true}},
			},
			DefaultRaw:  []config.PayloadRule{{Models: models, Params: map[string]any{"b": `true`}}},
			Override:    []config.PayloadRule{{Models: models, Params: map[string]any{"c": true}}},
			OverrideRaw: []config.PayloadRule{{Models: models, Params: map[string]any{"d": `true`}}},
			Replace: []config.PayloadReplaceRule{
				{
					Models: models, Target: config.PayloadReplaceTarget{Paths: []string{"text"}},
					Replacements: []config.PayloadReplacement{{"before": "after"}},
				},
			},
			Filter: []config.PayloadFilterRule{{Models: models, Params: []string{"remove"}}},
		},
	}
	original := []byte(`{"text":"before","remove":true}`)
	for _, tc := range []struct {
		provider, app string
		match         bool
	}{
		{"openai-compatible-north", "client-one", true}, {"NORTH", "client-two", true},
		{"openai-compatible-south", "client-one", false}, {"", "client-one", false},
		{"openai-compatible-north", "different", false},
	} {
		body := applyPayloadConfigWithRequest(
			cfg, "physical", "openai", "openai-response", "", original,
			original, "shared", "/v1/responses", http.Header{"X-App": {tc.app}}, tc.provider,
		)
		for _, key := range []string{"a", "b", "c", "d"} {
			if gjson.GetBytes(body, key).Bool() != tc.match {
				t.Fatalf("%+v: %s", tc, body)
			}
		}
		if !gjson.GetBytes(body, "legacy").Bool() || (gjson.GetBytes(body, "text").String() == "after") != tc.match ||
			gjson.GetBytes(body, "remove").Exists() == tc.match {
			t.Fatalf("%+v: %s", tc, body)
		}
	}
}

func TestChannelEndpointResolution(t *testing.T) {
	channel := config.OpenAICompatibility{
		Name: "north", APIFormat: "responses", Models: []config.OpenAICompatibilityModel{
			{Name: "legacy", Alias: "shared", APIFormat: "chat"}, {Name: "new", Alias: "shared"},
		},
	}
	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{
			channel,
			{Name: "south", Models: []config.OpenAICompatibilityModel{{Name: "new", APIFormat: "responses"}}},
		},
	}
	for _, tc := range []struct{ provider, model, alt, path string }{
		{"north", "new", "", "/responses"}, {"north", "other", "", "/responses"},
		{"north", "legacy", "", "/chat/completions"}, {"south", "new", "", "/responses"},
		{"south", "other", "", "/chat/completions"}, {"south", "other", "responses/compact", "/responses/compact"},
		{"north", "legacy", "responses/compact", "/responses/compact"},
	} {
		e := NewOpenAICompatExecutor(util.OpenAICompatibleProviderKey(tc.provider), cfg)
		credential := &auth.Auth{Attributes: map[string]string{"compat_name": tc.provider}}
		opts := executor.Options{Alt: tc.alt}
		if tc.model == "new" || tc.model == "legacy" {
			opts.Metadata = map[string]any{executor.RequestedModelMetadataKey: "shared"}
		}
		if _, path := e.textEndpoint(credential, executor.Request{Model: tc.model}, opts, tc.model); path != tc.path {
			t.Fatalf("%+v: %s", tc, path)
		}
	}
}

func TestChannelImageAndCompactEndpoints(t *testing.T) {
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{Name: "north", APIFormat: "responses"}}}
	e := NewOpenAICompatExecutor("openai-compatible-north", cfg)
	credential := &auth.Auth{
		Attributes: map[string]string{
			"compat_name": "north", "base_url": "https://fixture.invalid",
		},
	}
	for _, tc := range []struct {
		path, alt, input, output string
		source                   translator.Format
	}{
		{
			"/responses/compact", "responses/compact", `{"model":"test","input":[],"stream":true}`,
			`{"object":"response.compaction","output":[]}`, translator.FormatOpenAIResponse,
		},
		{
			"/images/generations", "", `{"model":"test","prompt":"hi"}`,
			`{"data":[{"url":"https://fixture.invalid/image"}]}`, openAICompatImageHandlerType,
		},
	} {
		roundTrip := func(r *http.Request) (*http.Response, error) {
			payload, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if r.URL.Path != tc.path || gjson.GetBytes(payload, "stream").Exists() {
				return nil, fmt.Errorf("unexpected wire %s: %s", r.URL.Path, payload)
			}
			return &http.Response{StatusCode: 200, Request: r, Body: io.NopCloser(strings.NewReader(tc.output))}, nil
		}
		ctx := util.WithRoundTripper(t.Context(), openAICompatRoundTripFunc(roundTrip))
		_, err := e.Execute(
			ctx, credential, executor.Request{Model: "test", Payload: []byte(tc.input)},
			executor.Options{SourceFormat: tc.source, Alt: tc.alt},
		)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestChannelResponsesWire(t *testing.T) {
	const output = `{"id":"resp_1","object":"response","model":"served","service_tier":"default",` +
		`"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10},"status":"completed",` +
		`"output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed",` +
		`"content":[{"type":"output_text","text":"answer"}]}]}`
	const delta = "id: part-1\nevent: response.output_text.delta\ndata: " +
		`{"type":"response.output_text.delta","output_index":0,"item_id":"msg_1",` +
		`"content_index":0,"delta":"answer"}` + "\n\n"
	const terminal = `data: {"type":"response.completed","response":` + output + "}\n\n"
	const used = `"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}`
	const failure = `{"status":"failed","error":{"message":"fixture denied"},` + used + `}`
	const failedStream = delta + `data: {"type":"response.failed","response":` + failure + "}\n\n"
	const interrupted = `data: {"type":"response.created","response":{` + used + "}}\n\ndata: [DONE]\n\n"
	const tool = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{}"}`
	const toolReply = `{"status":"completed","model":"served","service_tier":"default",` + used +
		`,"output":[` + tool + `]}`
	const toolStream = `data: {"type":"response.completed","response":` + toolReply + "}\n\n"
	for _, tc := range []struct {
		name    string
		from    translator.Format
		stream  bool
		wire    string
		outcome executor.ExecutionOutcome
	}{
		{"native", translator.FormatOpenAIResponse, false, output, ""},
		{"chat", translator.FormatOpenAI, false, output, ""},
		{
			"native stream", translator.FormatOpenAIResponse, true,
			delta + "event: response.created\n" + terminal + terminal, "",
		},
		{"chat stream", translator.FormatOpenAI, true, delta + terminal, ""},
		{"failed", translator.FormatOpenAIResponse, false, failure, executor.ExecutionOutcomeFailed},
		{"failed stream", translator.FormatOpenAI, true, failedStream, executor.ExecutionOutcomeFailed},
		{"JSON stream error", translator.FormatOpenAI, true, failure, executor.ExecutionOutcomeFailed},
		{"interrupted", translator.FormatOpenAIResponse, true, interrupted, executor.ExecutionOutcomeUnknown},
		{"tool", translator.FormatOpenAI, false, toolReply, ""},
		{"tool stream", translator.FormatOpenAI, true, toolStream, ""},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				capture := &captureUsagePlugin{records: make(chan usage.Record, 2)}
				registerTestUsagePlugin(t, capture)
				cfg := &config.Config{
					OpenAICompatibility: []config.OpenAICompatibility{
						{Name: "north", APIFormat: "responses"},
					},
				}
				cfg.Payload.Default = []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "*", Provider: "north"}},
						Params: map[string]any{"temperature": 0.9},
					},
				}
				cfg.Payload.Override = []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{
							{
								Name: "upstream", Provider: "north", Protocol: "openai-response",
							},
						},
						Params: map[string]any{"service_tier": "priority"},
					},
				}
				e := NewOpenAICompatExecutor("openai-compatible-north", cfg)
				credential := &auth.Auth{
					Provider: "openai-compatible-north", Attributes: map[string]string{
						"base_url": "https://fixture.invalid/v1",
					},
				}
				roundTrip := func(r *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					root := gjson.ParseBytes(body)
					if r.URL.Path != "/v1/responses" || root.Get("model").String() != "upstream" ||
						root.Get("stream").Bool() != tc.stream || root.Get("stream_options").Exists() ||
						root.Get("messages").Exists() || !root.Get("input").Exists() ||
						root.Get("max_output_tokens").Int() != 42 || root.Get("temperature").Float() != 0.2 ||
						root.Get("tools.0.name").String() != "lookup" ||
						root.Get("service_tier").String() != "priority" {
						return nil, fmt.Errorf("unexpected upstream request %s %s", r.URL.Path, body)
					}
					return &http.Response{
						StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.wire)), Request: r,
					}, nil
				}
				ctx := util.WithRoundTripper(t.Context(), openAICompatRoundTripFunc(roundTrip))
				payload := `{"model":"different","input":"hi","max_output_tokens":42,"temperature":0.2,` +
					`"tools":[{"type":"function","name":"lookup"}]}`
				if tc.from == translator.FormatOpenAI {
					payload = `{"messages":[{"role":"user","content":"hi"}],` +
						`"max_completion_tokens":42,"temperature":0.2,` +
						`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`
				}
				req := executor.Request{Model: "upstream", Payload: []byte(payload)}
				opts := executor.Options{SourceFormat: tc.from, Stream: tc.stream}
				var got string
				var err error
				if tc.stream {
					res, sendErr := e.ExecuteStream(ctx, credential, req, opts)
					if sendErr != nil {
						t.Fatal(sendErr)
					}
					got, err = collectOpenAICompatFusionStream(t, res)
				} else {
					var res executor.Response
					res, err = e.Execute(ctx, credential, req, opts)
					got = string(res.Payload)
				}
				if tc.outcome != "" {
					assertOpenAICompatAcceptedError(t, err, tc.outcome)
				} else if tc.wire == toolReply || tc.wire == toolStream {
					if err != nil || !strings.Contains(got, `"finish_reason":"tool_calls"`) ||
						!strings.Contains(got, `"name":"lookup"`) || !strings.Contains(got, `"id":"call_1"`) ||
						!strings.Contains(got, `"arguments":"{}"`) {
						t.Fatalf("tool response: %s, %v", got, err)
					}
				} else {
					if err != nil || !strings.Contains(got, "answer") {
						t.Fatalf("response: %s, %v", got, err)
					}
					if tc.from == translator.FormatOpenAI && !strings.Contains(got, `"finish_reason":"stop"`) {
						t.Fatalf("chat terminal: %s", got)
					}
					if tc.stream && tc.from == translator.FormatOpenAIResponse &&
						(!strings.Contains(got, "id: part-1\n") || strings.Contains(got, "event: response.created") ||
							strings.Count(got, `"type":"response.completed"`) != 1) {
						t.Fatalf("terminal: %s", got)
					}
				}
				record := awaitOpenAICompatUsage(t, capture)
				if record.Failed != (tc.outcome != "") || record.Detail.TotalTokens != 10 ||
					len(capture.records) != 0 ||
					tc.outcome == "" && (record.ResponseModel != "served" || record.SentServiceTier != "priority" ||
						record.ResponseServiceTier != "default") {
					t.Fatalf("record: %+v", record)
				}
			},
		)
	}
}
