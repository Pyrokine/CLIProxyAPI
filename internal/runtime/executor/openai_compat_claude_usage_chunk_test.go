package executor

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestOpenAICompatClaudeUpstreamMidstreamUsageDoesNotStopContent(t *testing.T) {
	for _, finished := range []bool{false, true} {
		t.Run(
			map[bool]string{false: "truncated", true: "complete"}[finished], func(t *testing.T) {
				ctx, drainUsage := xaiOutcomeContext(t)
				wire := `data: {"id":"synthetic","choices":[{"index":0,` +
					`"delta":{"role":"assistant","content":"first"},"finish_reason":null}]}` + "\n\n" +
					`data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}` + "\n\n" +
					`data: {"choices":[{"index":0,"delta":{"content":"after usage"},"finish_reason":null}]}` + "\n\n"
				if finished {
					wire += `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],` +
						`"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}` + "\n\ndata: [DONE]\n\n"
				}
				ctx = usage.WithRequestedModelAlias(ctx, t.Name())
				ctx = util.WithRoundTripper(
					ctx, devinTestRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
								Body: io.NopCloser(strings.NewReader(wire)), Request: req,
							}, nil
						},
					),
				)
				result, err := NewOpenAICompatExecutor("synthetic-compat", &config.Config{}).ExecuteStream(
					ctx, &cliproxyauth.Auth{
						Provider: "synthetic-compat", Attributes: map[string]string{
							"api_key": "synthetic-token", "base_url": "https://compat.example.invalid/v1",
						},
					}, cliproxyexecutor.Request{
						Model: "synthetic-model",
						Payload: []byte(`{"model":"synthetic-model","max_tokens":100,` +
							`"messages":[{"role":"user","content":"hello"}]}`),
					}, cliproxyexecutor.Options{
						SourceFormat: translator.FormatClaude, ResponseFormat: translator.FormatClaude,
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				var output strings.Builder
				var failure error
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						failure = chunk.Err
					}
					output.Write(chunk.Payload)
				}
				if (failure == nil) != finished || !strings.Contains(
					output.String(), "first",
				) || !strings.Contains(output.String(), "after usage") {
					t.Fatalf("finished=%v err=%v output=%s", finished, failure, output.String())
				}
				records := drainUsage()
				if len(records) != 1 {
					t.Fatalf("expected one usage record, got %d", len(records))
				}
				record := records[0]
				want := int64(2)
				if finished {
					want = 3
				}
				if record.Failed == finished || record.Detail.InputTokens != 5 || record.Detail.OutputTokens != want {
					t.Fatalf("usage=%+v", record)
				}
			},
		)
	}
}
