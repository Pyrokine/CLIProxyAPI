package pluginhost

import (
	"context"
	"fmt"
	"testing"

	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestFusionExecutorUsesCountOnlyTranslator(t *testing.T) {
	const requested, native = sdktranslator.Format("fusion-count-client"), sdktranslator.Format("fusion-count-plugin")
	sdktranslator.Register(
		requested, native, nil, sdktranslator.ResponseTransform{
			TokenCount: func(_ context.Context, count int64) []byte {
				return fmt.Appendf(nil, `{"count":%d}`, count)
			},
		},
	)
	req := coreexecutor.Request{Model: "fixture-model", Payload: []byte(`{}`)}
	opts := coreexecutor.Options{SourceFormat: requested, ResponseFormat: requested}
	for _, test := range []struct{ payload, want string }{
		{`{"input_tokens":0}`, `{"count":0}`},
		{`{"input_tokens":71}`, `{"count":71}`},
		{`{"input_tokens":"8"}`, ""},
		{`{"input_tokens":-1}`, ""},
		{`{"input_tokens":null}`, ""},
		{`{"fixture":true}`, ""},
	} {
		t.Run(
			test.payload, func(t *testing.T) {
				adapter := &executorAdapter{
					host: newHostWithRecords(), provider: "fusion-count-fixture",
					inputFormats: []sdktranslator.Format{requested}, outputFormats: []sdktranslator.Format{native},
					executor: &fakeExecutor{
						countTokens: func(
							_ context.Context,
							call pluginapi.ExecutorRequest,
						) (pluginapi.ExecutorResponse, error) {
							if call.Format != string(native) {
								t.Fatalf("executor format %q, want %q", call.Format, native)
							}
							return pluginapi.ExecutorResponse{Payload: []byte(test.payload)}, nil
						},
					},
				}
				response, err := adapter.CountTokens(t.Context(), nil, req, opts)
				if (err == nil) != (test.want != "") || string(response.Payload) != test.want {
					t.Fatalf("count returned %q, %v; want %q", response.Payload, err, test.want)
				}
				if _, err := adapter.prepareExecutorCall(t.Context(), nil, req, opts, false); err == nil {
					t.Fatal("generation accepted a count-only response transformer")
				}
			},
		)
	}
}

func TestExecutorOutputFormatRequiresMatchingResponseTransformer(t *testing.T) {
	streamTransform := func(context.Context, string, []byte, []byte, []byte, *any) [][]byte { return nil }
	nonStreamTransform := func(context.Context, string, []byte, []byte, []byte, *any) []byte { return nil }
	for _, test := range []struct {
		name     string
		response sdktranslator.ResponseTransform
	}{
		{name: "empty"},
		{
			name:     "token-count",
			response: sdktranslator.ResponseTransform{TokenCount: func(context.Context, int64) []byte { return nil }},
		},
		{name: "stream-only", response: sdktranslator.ResponseTransform{Stream: streamTransform}},
		{name: "non-stream-only", response: sdktranslator.ResponseTransform{NonStream: nonStreamTransform}},
		{
			name:     "both",
			response: sdktranslator.ResponseTransform{Stream: streamTransform, NonStream: nonStreamTransform},
		},
	} {
		for _, stream := range []bool{false, true} {
			for _, alternative := range []bool{false, true} {
				t.Run(
					fmt.Sprintf("%s/stream=%t/alternative=%t", test.name, stream, alternative), func(t *testing.T) {
						requested := sdktranslator.Format(t.Name() + "-requested")
						output := sdktranslator.Format(t.Name() + "-output")
						fallback := sdktranslator.Format(t.Name() + "-alternative")
						sdktranslator.Register(
							requested,
							output,
							func(_ string, body []byte, _ bool) []byte { return body },
							test.response,
						)
						formats := []sdktranslator.Format{output}
						if alternative {
							sdktranslator.Register(
								requested, fallback, nil, sdktranslator.ResponseTransform{
									Stream: streamTransform, NonStream: nonStreamTransform,
								},
							)
							formats = append(formats, fallback)
						}
						adapter := &executorAdapter{
							host: newHostWithRecords(), provider: "response-capability",
							inputFormats: []sdktranslator.Format{requested}, outputFormats: formats,
						}
						prepared, err := adapter.prepareExecutorCall(
							context.Background(), nil, coreexecutor.Request{
								Model: "model", Payload: []byte(`{}`),
							}, coreexecutor.Options{SourceFormat: requested, ResponseFormat: requested, Stream: stream},
							false,
						)
						supported := (!stream && test.response.NonStream != nil) ||
							(stream && test.response.Stream != nil)
						if !supported && !alternative {
							if err == nil {
								t.Fatalf("unsupported response format was selected: %q", prepared.outputFormat)
							}
							return
						}
						want := output
						if !supported {
							want = fallback
						}
						if err != nil {
							t.Fatal(err)
						}
						if prepared.outputFormat != want {
							t.Fatalf("selected response format = %q, want %q", prepared.outputFormat, want)
						}
					},
				)
			}
		}
	}
}
