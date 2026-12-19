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
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestKimiUpstreamEventOnlyTerminalAcrossResponseFormats(t *testing.T) {
	for _, kind := range []string{"response.completed", "response.incomplete", "response.done"} {
		for _, format := range []translator.Format{
			translator.FormatOpenAIResponse, translator.FormatOpenAI, translator.FormatClaude,
		} {
			t.Run(
				kind+"/"+format.String(), func(t *testing.T) {
					plugin := &captureUsagePlugin{records: make(chan usage.Record, 2)}
					registerTestUsagePlugin(t, plugin)
					terminal := fmt.Sprintf(
						`data: {"response": {"id":"resp_fixture",`+"\n"+
							`data: "status":"completed","output":[],`+
							`"usage":{"input_tokens":5,"output_tokens":7,"total_tokens":12}}}`+"\nevent: %s",
						kind,
					)
					ctx := usage.WithRequestedModelAlias(t.Context(), t.Name())
					ctx = util.WithRoundTripper(
						ctx, kimiTokenRoundTripper(
							func(req *http.Request) (*http.Response, error) {
								return &http.Response{
									StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
									Body: io.NopCloser(strings.NewReader(terminal)), Request: req,
								}, nil
							},
						),
					)
					result, err := NewKimiExecutor(&config.Config{}).ExecuteStream(
						ctx, &cliproxyauth.Auth{
							Provider: "kimi", Metadata: map[string]any{"access_token": "synthetic-token"},
						}, cliproxyexecutor.Request{Model: "kimi-k3", Payload: []byte(`{"input":"hello"}`)},
						cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, ResponseFormat: format},
					)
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
					if output.Len() == 0 {
						t.Fatal("translated terminal not delivered")
					}
					record := waitForKimiUsageRecord(t, plugin.records, t.Name())
					if record.Failed || !record.Completed ||
						record.Detail.InputTokens != 5 || record.Detail.OutputTokens != 7 {
						t.Fatalf("usage=%+v", record)
					}
					if format == translator.FormatOpenAIResponse && !strings.Contains(output.String(), "event: "+kind) {
						t.Fatalf("native event header lost: %s", output.String())
					}
				},
			)
		}
	}
}
