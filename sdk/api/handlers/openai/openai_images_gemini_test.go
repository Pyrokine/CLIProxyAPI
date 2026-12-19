package openai

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

const nanoBananaModel = "gemini-nano-banana-3"

func TestGeminiImagesModelCapabilities(t *testing.T) {
	for _, id := range []string{nanoBananaModel, nanoBananaModel + "(high)", "gemini-3.1-flash-image"} {
		if !isSupportedImagesModel(id) {
			t.Errorf("supported image model rejected: %s", id)
		}
	}
	r := registry.GetGlobalRegistry()
	r.RegisterClient(
		t.Name(), "vertex", []*registry.ModelInfo{
			{ID: "team/draw", Type: "vertex", SupportedOutputModalities: []string{"IMAGE"}},
			{ID: "team/text", Type: "vertex", SupportedOutputModalities: []string{"text"}},
			{ID: "team/imagen-only", Type: "vertex", SupportedOutputModalities: []string{"image"}},
			{
				ID: "team/predict", Type: "vertex", SupportedOutputModalities: []string{"image"},
				SupportedGenerationMethods: []string{"predict"},
			},
		},
	)
	t.Cleanup(func() { r.UnregisterClient(t.Name()) })
	if !isSupportedImagesModel("team/draw(high)") {
		t.Fatal("registered prefix rejected")
	}
	for _, id := range []string{"team/text", "team/imagen-only", "team/predict", "gemini-2.5-pro"} {
		if isSupportedImagesModel(id) {
			t.Errorf("unsupported model accepted: %s", id)
		}
	}
}

func TestGeminiImagesGenerationsAndEdits(t *testing.T) {
	const native = `{"responseId":"img-test","modelVersion":"gemini-nano-banana-3","candidates":[{` +
		`"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"QQ=="}},` +
		`{"inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `"}},` +
		`{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zz48L3N2Zz4="}}]},"finishReason":"STOP"}],` +
		`"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":40,"totalTokenCount":52}}`
	for _, provider := range []string{"gemini", "vertex"} {
		t.Run(
			provider, func(t *testing.T) {
				cfg := &config.Config{}
				cfg.DisableImageGeneration = config.DisableImageGenerationChat
				cfg.Payload.Default = []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: nanoBananaModel, Protocol: "gemini"}},
						Params: map[string]any{"generationConfig.imageConfig.imageSize": "2K"},
					},
				}
				var captured gjson.Result
				var path string
				executor := &mediaTransportExecutor{ProviderExecutor: runtimeexecutor.NewGeminiExecutor(cfg)}
				if provider == "vertex" {
					executor.ProviderExecutor = runtimeexecutor.NewGeminiVertexExecutor(cfg)
				}
				executor.transport = mediaRegressionTransport(
					func(r *http.Request) (*http.Response, error) {
						body, err := io.ReadAll(r.Body)
						if err != nil {
							return nil, err
						}
						path, captured = r.URL.Path, gjson.ParseBytes(body)
						wire, mime := native, "application/json"
						if strings.HasSuffix(path, ":streamGenerateContent") {
							wire, mime = "data: "+native+"\n\n", "text/event-stream"
						}
						return &http.Response{
							StatusCode: http.StatusOK, Request: r, Header: http.Header{"Content-Type": {mime}},
							Body: io.NopCloser(strings.NewReader(wire)),
						}, nil
					},
				)
				manager := coreauth.NewManager(nil, nil, nil)
				manager.SetConfig(cfg)
				manager.SetHomeClientProvider(func() coreauth.HomeClient { return nil })
				manager.RegisterExecutor(executor)
				info := registry.LookupStaticModelInfoByChannel(nanoBananaModel, provider)
				if info == nil {
					t.Fatalf("missing %s model in %s catalog", nanoBananaModel, provider)
				}
				registerImageTestAuth(
					t, manager, &coreauth.Auth{
						ID: t.Name(), Provider: provider, Status: coreauth.StatusActive,
						Attributes: map[string]string{"api_key": "synthetic", "base_url": "https://images.invalid"},
					}, info,
				)
				base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
				artifacts := setTestImageArtifactDeps(t, base)
				h := NewAPIHandler(base)
				generate := `{"model":"gemini-nano-banana-3","prompt":"badge","task":"svg_layering",` +
					`"background":"transparent","response_format":"url"}`
				resp := audit68OriginalPerformImagesEndpointRequest(
					t, imagesGenerationsPath, "application/json",
					strings.NewReader(generate), h.ImagesGenerations,
				)
				if resp.Code != http.StatusOK || !strings.HasSuffix(path, "/"+nanoBananaModel+":generateContent") {
					t.Fatalf("generation path=%s status=%d body=%s", path, resp.Code, resp.Body.String())
				}
				gen := captured.Get("generationConfig")
				if gen.Get("responseModalities.0").Str != "IMAGE" || gen.Get("imageConfig.imageSize").Str != "2K" ||
					gen.Get("imageConfig.background").Str != "TRANSPARENT" ||
					gen.Get("imageConfig.task").Str != "SVG_LAYERING" {
					t.Fatalf("generation settings: %s", gen.Raw)
				}
				out := gjson.ParseBytes(resp.Body.Bytes())
				items := out.Get("data").Array()
				if len(items) != 2 || len(artifacts.records) != 2 || out.Get("output_format").Exists() ||
					out.Get("usage.total_tokens").Int() != 52 {
					t.Fatalf("mixed images or usage lost: %s", out.Raw)
				}
				for i, format := range []string{"png", "svg"} {
					record := artifacts.records[i]
					if items[i].Get("output_format").Str != format ||
						items[i].Get("mime_type").Str != record.MIMEType ||
						items[i].Get("artifact_id").Str != record.ID || items[i].Get("sha256").Str != record.SHA256 ||
						items[i].Get("url").Str != "https://cpa.test/v1/artifacts/"+record.ID+"/content" {
						t.Fatalf("image %d=%s record=%+v", i, items[i].Raw, record)
					}
				}

				edit := `{"model":"gemini-nano-banana-3","prompt":"edit","stream":true,"size":"1920x1080",` +
					`"images":[{"image_url":{"url":"https://images.invalid/base.png"}}],` +
					`"mask":{"image_url":"https://images.invalid/mask.png"}}`
				resp = audit68OriginalPerformImagesEndpointRequest(
					t, imagesEditsPath, "application/json", strings.NewReader(edit), h.ImagesEdits,
				)
				stream := resp.Body.String()
				if resp.Code != http.StatusOK || !strings.HasSuffix(
					path, "/"+nanoBananaModel+":streamGenerateContent",
				) ||
					strings.Count(stream, "event: image_edit.completed") != 2 ||
					strings.Count(stream, `"content_url"`) != 2 ||
					!strings.Contains(stream, `"mime_type":"image/svg+xml"`) ||
					!strings.Contains(stream, `"total_tokens":52`) {
					t.Fatalf("stream path=%s status=%d body=%s", path, resp.Code, stream)
				}
				parts := captured.Get("contents.0.parts")
				if captured.Get("generationConfig.imageConfig.imageSize").Str != "1920x1080" ||
					parts.Get("1.imageMetadata.referenceType").Str != "BASE_IMAGE" ||
					parts.Get("2.imageMetadata.referenceType").Str != "MASK" ||
					!strings.Contains(parts.Raw, "https://images.invalid/mask.png") {
					t.Fatalf("edit: %s", captured.Raw)
				}

				var body bytes.Buffer
				writer := multipart.NewWriter(&body)
				for k, v := range map[string]string{
					"prompt": "edit", "model": nanoBananaModel, "image_size": "8K", "task": "upscale",
					"image_output_options": `{"mime_type":"image/webp","compression_quality":85}`,
				} {
					if err := writer.WriteField(k, v); err != nil {
						t.Fatal(err)
					}
				}
				for _, field := range []string{"image", "mask"} {
					part, err := writer.CreateFormFile(field, field+".png")
					if err != nil {
						t.Fatal(err)
					}
					png := base64.NewDecoder(base64.StdEncoding, strings.NewReader(testPNGBase64))
					if _, err = io.Copy(part, png); err != nil {
						t.Fatal(err)
					}
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
				resp = audit68OriginalPerformImagesEndpointRequest(
					t, imagesEditsPath, writer.FormDataContentType(), &body, h.ImagesEdits,
				)
				imageConfig := captured.Get("generationConfig.imageConfig")
				if resp.Code != http.StatusOK || imageConfig.Get("imageOutputOptions.mimeType").Str != "image/webp" ||
					imageConfig.Get("imageOutputOptions.compressionQuality").Int() != 85 ||
					imageConfig.Get("imageSize").Str != "8K" || imageConfig.Get("task").Str != "UPSCALE" ||
					captured.Get("contents.0.parts.2.imageMetadata.referenceType").Str != "MASK" ||
					gjson.GetBytes(resp.Body.Bytes(), "data.0.b64_json").Str != testPNGBase64 {
					t.Fatalf("multipart: %s response=%s", captured.Raw, resp.Body.String())
				}
			},
		)
	}
}

func TestGeminiImagesRejectInvalidInputs(t *testing.T) {
	h, executor := latestMediaHandler(t, "gemini", nanoBananaModel, nil)
	for _, fields := range []string{
		`"image":{"file_id":"file"}`, `"images":["data:image/png;base64,AA==",{"file_id":"file"}]`,
		`"image":"data:image/png;base64,AA==","mask":{}`,
		`"image":"data:image/png;base64,AA==","mask":{"file_id":"file"}`,
		`"image":"data:image/png;base64,AA==","mask":{"image_url":{"url":123}}`,
		`"image":"data:image/png;base64,AA==","image_config":[]`,
	} {
		body := strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"edit",` + fields + `}`)
		resp := audit68OriginalPerformImagesEndpointRequest(t, imagesEditsPath, "application/json", body, h.ImagesEdits)
		if resp.Code != http.StatusBadRequest || executor.authID != "" {
			t.Fatalf("fields=%s status=%d", fields, resp.Code)
		}
	}
	for _, value := range []string{"{", " ", "[]"} {
		request := newMultipartImageEditTestRequest(
			t, [][2]string{
				{"model", nanoBananaModel}, {"prompt", "edit"}, {"image_output_options", value},
			},
		)
		resp := audit68OriginalPerformImagesEndpointRequest(
			t, imagesEditsPath, request.Header.Get("Content-Type"), request.Body, h.ImagesEdits,
		)
		if resp.Code != http.StatusBadRequest || executor.authID != "" {
			t.Fatalf("options=%q status=%d", value, resp.Code)
		}
	}
}

func TestGeminiImagesRejectUnusableOutput(t *testing.T) {
	h, executor := latestMediaHandler(t, "gemini", nanoBananaModel, nil)
	for _, payload := range []string{
		`{"output":[]}`, `{"output":[{"type":"message"}]}`, `{"output":[`,
		`{"status":"failed","error":{"message":"upstream rejected output"},` +
			`"output":[{"type":"image_generation_call","result":"AA=="}]}`,
	} {
		executor.response = []byte(payload)
		resp := audit68OriginalPerformImagesEndpointRequest(
			t, imagesGenerationsPath, "application/json",
			strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"draw"}`), h.ImagesGenerations,
		)
		if resp.Code != http.StatusBadGateway || strings.Contains(resp.Body.String(), "artifact_id") {
			t.Fatalf("payload=%s status=%d body=%s", payload, resp.Code, resp.Body.String())
		}
	}
}
