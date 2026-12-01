package executor_test

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtime "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/openai"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type imageFixtureTransport func(*http.Request) (*http.Response, error)

func (f imageFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func (f imageFixtureTransport) RoundTripperFor(*auth.Auth) http.RoundTripper      { return f }

func TestXAIImageDefaultsUseOriginalFieldsAndDeliverSelectedFormat(t *testing.T) {
	const model = "grok-imagine-image"
	for _, tc := range []struct {
		name, endpoint, fields, override, wantFormat, wantAspect, wantResolution string
		stream, multipart, removeFormat                                          bool
	}{
		{
			name: "omitted generation", endpoint: "generations", wantFormat: "url", wantAspect: "4:3",
			wantResolution: "2k",
		},
		{
			name: "omitted generation SSE", endpoint: "generations", stream: true, wantFormat: "url", wantAspect: "4:3",
			wantResolution: "2k",
		},
		{
			name: "explicit generation", endpoint: "generations",
			fields: `,"response_format":"b64_json","aspect_ratio":"16:9","resolution":"1k"`, wantFormat: "b64_json",
			wantAspect: "16:9", wantResolution: "1k",
		},
		{
			name: "explicit size is preserved", endpoint: "generations", fields: `,"size":"2048x2048"`,
			wantFormat: "url", wantAspect: "1:1", wantResolution: "2k",
		},
		{name: "omitted JSON edit", endpoint: "edits", wantFormat: "url", wantAspect: "4:3", wantResolution: "2k"},
		{
			name: "override JSON edit SSE", endpoint: "edits", fields: `,"response_format":"b64_json"`, stream: true,
			override: "url", wantFormat: "url", wantAspect: "4:3", wantResolution: "2k",
		},
		{
			name: "multipart edits keep implicit format separate", endpoint: "edits", multipart: true,
			wantFormat: "url", wantAspect: "4:3", wantResolution: "2k",
		},
		{
			name: "filter clears explicit format", endpoint: "generations", fields: `,"response_format":"url"`,
			removeFormat: true, wantAspect: "4:3", wantResolution: "2k",
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				models := []config.PayloadModelRule{{Name: model, Protocol: "openai", FromProtocol: "openai-image"}}
				cfg := &config.Config{
					Payload: config.PayloadConfig{
						Default: []config.PayloadRule{
							{
								Models: models, Params: map[string]any{
									"response_format": "url", "aspect_ratio": "4:3",
								},
							},
						},
						DefaultRaw: []config.PayloadRule{
							{
								Models: models, Params: map[string]any{"resolution": `"2k"`},
							},
						},
					},
				}
				if tc.override != "" {
					cfg.Payload.Override = []config.PayloadRule{
						{
							Models: models, Params: map[string]any{"response_format": tc.override},
						},
					}
				}
				if tc.removeFormat {
					cfg.Payload.Filter = []config.PayloadFilterRule{
						{
							Models: models, Params: []string{"response_format"},
						},
					}
				}
				manager := auth.NewManager(nil, nil, nil)
				manager.SetHomeClientProvider(func() auth.HomeClient { return nil })
				manager.SetConfig(cfg)
				manager.RegisterExecutor(runtime.NewXAIAutoExecutor(cfg))
				outbound := make(chan []byte, 1)
				manager.SetRoundTripperProvider(
					imageFixtureTransport(
						func(r *http.Request) (*http.Response, error) {
							if got := r.URL.Path; !strings.HasSuffix(got, "/images/"+tc.endpoint) {
								t.Errorf("upstream path = %q", got)
							}
							payload, err := io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							select {
							case outbound <- payload:
							default:
								t.Error("repeated image dispatch")
							}
							w := httptest.NewRecorder()
							w.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(w, `{"created":1,"data":[{"b64_json":"AA=="}]}`)
							return w.Result(), nil
						},
					),
				)
				credential, err := manager.Register(
					t.Context(), &auth.Auth{
						ID: t.Name(), Provider: "xai", Status: auth.StatusActive,
						Attributes: map[string]string{
							"api_key": "synthetic-key", "base_url": "https://image-upstream.invalid",
						},
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(
					credential.ID, "xai",
					[]*registry.ModelInfo{{ID: model, SupportedOutputModalities: []string{"image"}}},
				)
				t.Cleanup(func() { reg.UnregisterClient(credential.ID) })
				manager.RefreshSchedulerEntry(credential.ID)
				base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
				artifacts := &auditImageArtifactStore{}
				base.SetImageArtifactStore(artifacts)
				base.SetImageArtifactURLBuilder(auditImageArtifactURLBuilder{})
				handler := openai.NewAPIHandler(base)
				path := "/v1/images/" + tc.endpoint
				body := `{"model":"` + model + `","prompt":"synthetic image"` + tc.fields
				if tc.endpoint == "edits" {
					body += `,"image":"data:image/png;base64,AA=="`
				}
				if tc.stream {
					body += `,"stream":true`
				}
				request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body+"}"))
				request.Header.Set("Content-Type", "application/json")
				if tc.multipart {
					var data bytes.Buffer
					writer := multipart.NewWriter(&data)
					for k, v := range map[string]string{"model": model, "prompt": "synthetic image"} {
						if err := writer.WriteField(k, v); err != nil {
							t.Fatal(err)
						}
					}
					file, err := writer.CreateFormFile("image", "synthetic.png")
					if err != nil {
						t.Fatal(err)
					}
					if _, err := io.WriteString(file, "\x89PNG\r\n\x1a\n"); err != nil {
						t.Fatal(err)
					}
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
					request = httptest.NewRequest(http.MethodPost, path, &data)
					request.Header.Set("Content-Type", writer.FormDataContentType())
				}
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = request
				if tc.endpoint == "generations" {
					handler.ImagesGenerations(c)
				} else {
					handler.ImagesEdits(c)
				}
				if recorder.Code != http.StatusOK || artifacts.puts.Load() != 1 || len(outbound) != 1 {
					t.Fatalf(
						"status=%d artifacts=%d dispatches=%d output=%s", recorder.Code, artifacts.puts.Load(),
						len(outbound), recorder.Body.String(),
					)
				}
				payload := <-outbound
				format := gjson.GetBytes(payload, "response_format")
				if format.String() != tc.wantFormat || format.Exists() == tc.removeFormat ||
					gjson.GetBytes(payload, "aspect_ratio").String() != tc.wantAspect ||
					gjson.GetBytes(payload, "resolution").String() != tc.wantResolution {
					t.Fatalf("unexpected effective request: %s", payload)
				}
				output := gjson.GetBytes(recorder.Body.Bytes(), "data.0")
				if tc.stream {
					for line := range strings.SplitSeq(recorder.Body.String(), "\n") {
						if json, ok := strings.CutPrefix(line, "data: "); ok {
							output = gjson.Parse(json)
						}
					}
					if !strings.HasSuffix(output.Get("type").String(), ".completed") {
						t.Fatalf("missing image terminal event: %s", recorder.Body.String())
					}
				}
				if tc.wantFormat == "url" {
					if !strings.HasPrefix(
						output.Get("url").String(), "https://artifacts.synthetic.invalid/",
					) || output.Get("b64_json").Exists() {
						t.Fatalf("effective URL format not delivered: %s", output.Raw)
					}
				} else if output.Get("b64_json").String() != "AA==" || output.Get("url").Exists() {
					t.Fatalf("effective base64 format not delivered: %s", output.Raw)
				}
			},
		)
	}
}
