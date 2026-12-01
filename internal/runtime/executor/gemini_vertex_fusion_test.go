package executor

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestVertexImagenPredictShapeAndOutputAcrossModes(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(
			fmt.Sprint(stream), func(t *testing.T) {
				ctx, usageRecords := xaiOutcomeContext(t)
				ctx = util.WithRoundTripper(
					ctx, xaiOutcomeTransport(
						func(r *http.Request) (*http.Response, error) {
							body, err := io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							if r.URL.Path != ("/proxy/v1beta1/publishers/google/models/"+
								"imagen-4.0-generate-001:predict") || r.URL.RawQuery != "" ||
								r.Header.Get("X-Goog-Api-Key") != "synthetic" ||
								gjson.GetBytes(
									body, "instances.0.prompt",
								).Str != "paint" ||
								gjson.GetBytes(body, "parameters.aspectRatio").Str != "16:9" ||
								gjson.GetBytes(
									body, "parameters.sampleCount",
								).Int() != 2 {
								t.Errorf("unexpected Imagen request: %s %s", r.URL, body)
							}
							response := xaiOutcomeHTTPResponse(
								r,
								("{\n  \"predictions\": [{\"bytesBase64Encoded\":\"aW1hZ2U=\"," +
									"\"mimeType\":\"image/png\"}]\n}"),
							)
							response.Header.Set("Content-Type", "application/json")
							return response, nil
						},
					),
				)
				auth := &cliproxyauth.Auth{
					ID: t.Name(), Provider: "vertex", Attributes: map[string]string{
						"api_key":  "synthetic",
						"base_url": "https://vertex.synthetic.invalid/proxy/v1beta1/publishers/google/models/",
					},
				}
				opts := cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini,
				}
				req := cliproxyexecutor.Request{
					Model: "imagen-4.0-generate-001",
					Payload: []byte(
						(`{"contents":[{"role":"user","parts":[{"text":"paint"}]}],"generationConfig":{` +
							`"imageConfig":{"aspectRatio":"16:9"}},"n":2}`),
					),
				}
				e := NewGeminiVertexExecutor(&config.Config{})
				var output []byte
				if stream {
					result, err := e.ExecuteStream(ctx, auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
						output = append(output, chunk.Payload...)
					}
				} else {
					result, err := e.Execute(ctx, auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					output = result.Payload
				}
				if !bytes.Contains(output, []byte(`"data":"aW1hZ2U="`)) {
					t.Fatalf("prediction was lost: %s", output)
				}
				if records := usageRecords(); len(records) != 1 || records[0].Failed ||
					records[0].Detail.TotalTokens != 0 {
					t.Fatalf("unexpected prediction usage: %+v", records)
				}
			},
		)
	}
}

func TestVertexAPIKeyRouteKeepsAnExplicitVersionAndPublisher(t *testing.T) {
	ctx := util.WithRoundTripper(
		t.Context(), xaiOutcomeTransport(
			func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/gateway/v1beta1/publishers/google/models/gemini-2.5-flash:countTokens" ||
					r.Header.Get("X-Goog-Api-Key") != "synthetic" {
					t.Errorf("unexpected count route: %s", r.URL)
				}
				return xaiOutcomeHTTPResponse(r, `{"totalTokens":0}`), nil
			},
		),
	)
	e := NewGeminiVertexExecutor(&config.Config{})
	_, err := e.CountTokens(
		ctx, &cliproxyauth.Auth{
			ID: t.Name(), Provider: "vertex", Attributes: map[string]string{
				"api_key": "synthetic", "base_url": "https://vertex.synthetic.invalid/gateway/v1beta1/",
			},
		}, cliproxyexecutor.Request{
			Model:   "publishers/google/models/gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini},
	)
	if err != nil {
		t.Fatal(err)
	}
}
