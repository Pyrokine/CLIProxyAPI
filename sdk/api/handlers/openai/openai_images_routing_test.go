package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	sharedImageTarget = "studio/draw"
	sharedImageURL    = "data:image/png;base64," + testPNGBase64
)

type sharedImageCase struct {
	name, first, second, chatOnly string
	edit, multipart, stream       bool
	failure                       int
}

func TestImagesBridgePreservesAttemptContext(t *testing.T) {
	const alias = "team/shared-image"
	models := registry.GetGlobalRegistry()
	models.RegisterClient(
		t.Name(), "gemini", []*registry.ModelInfo{
			{ID: alias, Type: "gemini", CatalogName: nanoBananaModel},
		},
	)
	t.Cleanup(func() { models.UnregisterClient(t.Name()) })
	route := &imageRoute{streamPrefix: "image_generation"}
	if _, err := route.FilterImageProviders(alias+"(high)", []string{"gemini"}); err != nil {
		t.Fatal(err)
	}
	const original = `{"prompt":"original"}`
	opts := coreexecutor.Options{
		Headers: http.Header{"Content-Type": {"application/json; charset=utf-8"}, "X-Request-Id": {"test-id"}},
		Metadata: map[string]any{
			coreexecutor.ServiceTierMetadataKey: "flex", coreexecutor.RequestPathMetadataKey: imagesGenerationsPath,
		},
		SourceFormat: registry.OpenAIImageModelType, OriginalRequest: []byte(original),
	}
	attempt := coreexecutor.RequestAfterAuthInterceptRequest{
		AuthID: t.Name(), AuthProvider: "gemini", RequestedModel: alias + "(high)", Model: nanoBananaModel,
		Request: coreexecutor.Request{Model: nanoBananaModel, Payload: []byte(original)}, Options: opts,
	}
	adapt := route.ImageRequestInterceptor(
		func(
			_ context.Context, in coreexecutor.RequestAfterAuthInterceptRequest,
		) coreexecutor.RequestAfterAuthInterceptResponse {
			in.Request.Payload = []byte(`{"prompt":"rewritten"}`)
			return coreexecutor.RequestAfterAuthInterceptResponse{
				Handled: true, Request: in.Request, Options: in.Options,
			}
		},
	)
	result := adapt(t.Context(), attempt)
	if !result.Handled || result.Terminate || !route.responses.Load() ||
		result.Options.SourceFormat != sdktranslator.FormatOpenAIResponse ||
		result.Options.ResponseFormat != sdktranslator.FormatOpenAIResponse ||
		result.Options.Headers.Get("Content-Type") != "application/json" ||
		result.Options.Headers.Get("X-Request-Id") != "test-id" ||
		result.Options.Metadata[coreexecutor.ServiceTierMetadataKey] != "flex" ||
		result.Options.Metadata[coreexecutor.RequestPathMetadataKey] != imagesGenerationsPath ||
		gjson.GetBytes(result.Request.Payload, "input.0.content.0.text").Str != "rewritten" ||
		gjson.GetBytes(result.Request.Payload, "tools.0.model").Str != nanoBananaModel ||
		!bytes.Equal(result.Options.OriginalRequest, result.Request.Payload) {
		t.Fatalf("invalid adapted request: %+v", result)
	}
	if opts.Headers.Get("Content-Type") != "application/json; charset=utf-8" ||
		string(opts.OriginalRequest) != original || string(attempt.Request.Payload) != original {
		t.Fatalf("retry inputs changed: %+v", attempt)
	}
}

func TestImagesEditsKeepConfiguredGrokFileReference(t *testing.T) {
	handler, executor := newImageCaptureTestHandler(t, t.Name(), xaiImages20Model)
	body := `{"model":"` + xaiImages20Model + `","prompt":"edit","images":[{"file_id":"upload"}]}`
	resp := audit68OriginalPerformImagesEndpointRequest(
		t, imagesEditsPath, "application/json", strings.NewReader(body), handler.ImagesEdits,
	)
	if resp.Code != http.StatusOK || gjson.GetBytes(executor.payload, "images.0.file_id").Str != "upload" {
		t.Fatalf("compatible edit: status=%d request=%s response=%s", resp.Code, executor.payload, resp.Body.String())
	}
}

func TestImagesSharedModelProtocolPerAttempt(t *testing.T) {
	compat := util.OpenAICompatibleProviderKey("studio")
	for _, tc := range []sharedImageCase{
		{name: "pin gemini", first: "gemini"},
		{name: "pin compatible", first: compat, stream: true},
		{name: "pin gemini edit", first: "gemini", edit: true, stream: true},
		{name: "pin compatible edit", first: compat, edit: true},
		{name: "retry compatible", first: "gemini", second: compat, failure: http.StatusTooManyRequests},
		{name: "retry gemini", first: compat, second: "gemini", failure: http.StatusTooManyRequests, stream: true},
		{
			name: "retry compatible upload", first: "gemini", second: compat,
			failure: http.StatusTooManyRequests, edit: true, multipart: true, stream: true,
		},
		{
			name: "retry gemini upload", first: compat, second: "gemini",
			failure: http.StatusTooManyRequests, edit: true, multipart: true,
		},
		{name: "exclude chat compatible", first: "gemini", chatOnly: compat},
		{name: "exclude text gemini", first: compat, chatOnly: "gemini", edit: true, stream: true},
		{name: "unknown outcome", first: "gemini", failure: http.StatusServiceUnavailable},
		{name: "truncated stream", first: "gemini", failure: http.StatusOK, stream: true},
	} {
		for _, reverse := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/reverse=%t", tc.name, reverse), func(t *testing.T) {
					tc.run(t, compat, reverse)
				},
			)
		}
	}
}

func (tc sharedImageCase) run(t *testing.T, compat string, reverse bool) {
	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name: "studio", BaseURL: "https://studio.invalid",
				Models: []config.OpenAICompatibilityModel{
					{
						Name: sharedImageTarget, Alias: nanoBananaModel, Image: tc.chatOnly != compat,
					},
				},
			},
		},
	}
	cfg.DisableImageGeneration = config.DisableImageGenerationChat
	cfg.Payload.Default = []config.PayloadRule{
		{
			Models: []config.PayloadModelRule{{Name: nanoBananaModel, Protocol: "gemini"}},
			Params: map[string]any{"generationConfig.imageConfig.imageSize": "2K"},
		},
		{
			Models: []config.PayloadModelRule{{Name: nanoBananaModel, Protocol: "openai"}},
			Params: map[string]any{"quality": "high"},
		},
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetHomeClientProvider(func() coreauth.HomeClient { return nil })
	path, event := imagesGenerationsPath, "image_generation.completed"
	if tc.edit {
		path, event = imagesEditsPath, "image_edit.completed"
	}
	providers := []string{"gemini", compat}
	if reverse {
		slices.Reverse(providers)
	}
	pinned := tc.failure == 0 && tc.chatOnly == ""
	var attempts []string
	for _, provider := range providers {
		var info *registry.ModelInfo
		attrs := map[string]string{"base_url": "https://gemini.invalid", "auth_kind": "apikey"}
		var executor coreauth.ProviderExecutor
		if provider == compat {
			executor = runtimeexecutor.NewOpenAICompatExecutor(provider, cfg)
			info = &registry.ModelInfo{
				ID:          nanoBananaModel,
				Type:        registry.OpenAIImageModelType,
				CatalogName: sharedImageTarget,
			}
			attrs["base_url"], attrs["provider_key"], attrs["compat_name"] =
				"https://studio.invalid", provider, "studio"
		} else {
			info = registry.LookupStaticModelInfoByChannel(nanoBananaModel, "gemini")
			if info == nil {
				t.Fatalf("missing Gemini image model %q", nanoBananaModel)
			}
			executor = runtimeexecutor.NewGeminiExecutor(cfg)
		}
		if pinned && provider != tc.first || !pinned && provider == tc.first {
			attrs["priority"] = "10"
		}
		if provider == tc.chatOnly {
			attrs["priority"] = "20"
			info.Type, info.SupportedOutputModalities = provider, []string{"text"}
		}
		transport := mediaRegressionTransport(
			func(r *http.Request) (*http.Response, error) {
				attempts = append(attempts, provider)
				tc.checkRequest(t, r, provider, path)
				return tc.reply(r, provider, event, len(attempts)), nil
			},
		)
		manager.RegisterExecutor(&mediaTransportExecutor{ProviderExecutor: executor, transport: transport})
		registerImageTestAuth(
			t, manager, &coreauth.Auth{
				ID: t.Name() + provider, Provider: provider, Status: coreauth.StatusActive, Attributes: attrs,
			}, info,
		)
	}
	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	store := setTestImageArtifactDeps(t, base)
	handler := NewAPIHandler(base)
	router := gin.New()
	router.POST(imagesGenerationsPath, handler.ImagesGenerations)
	router.POST(imagesEditsPath, handler.ImagesEdits)
	var req *http.Request
	if tc.multipart {
		req = newMultipartImageEditTestRequest(
			t, [][2]string{
				{"model", nanoBananaModel}, {"prompt", "draw"}, {"stream", strconv.FormatBool(tc.stream)},
			},
		)
	} else {
		body := fmt.Sprintf(`{"model":%q,"prompt":"draw","stream":%t`, nanoBananaModel, tc.stream)
		if tc.edit {
			body += `,"images":[{"image_url":"` + sharedImageURL + `"}],"mask":{"image_url":"` + sharedImageURL + `"}`
		}
		req = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body+"}"))
		req.Header.Set("Content-Type", "application/json")
	}
	if pinned {
		req = req.WithContext(handlers.WithPinnedAuthID(t.Context(), t.Name()+tc.first))
	}
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	want := []string{tc.first}
	if tc.second != "" {
		want = append(want, tc.second)
	}
	if !slices.Equal(attempts, want) {
		t.Fatalf("attempts: %v, want %v, body: %s", attempts, want, resp.Body.String())
	}
	body := resp.Body.Bytes()
	if tc.failure != 0 && tc.second == "" {
		if len(store.records) != 0 || bytes.Contains(body, []byte(event)) ||
			resp.Code == http.StatusOK && !bytes.Contains(body, []byte("event: error")) {
			t.Fatalf("unexpected success: %d %s", resp.Code, body)
		}
		return
	}
	if resp.Code != http.StatusOK || len(store.records) != 1 || !bytes.Contains(body, []byte(store.records[0].ID)) ||
		!bytes.Contains(body, []byte(testPNGBase64)) || tc.stream && !bytes.Contains(body, []byte(event)) {
		t.Fatalf("invalid image result: %d %s", resp.Code, body)
	}
}

func (tc sharedImageCase) checkRequest(t *testing.T, r *http.Request, provider, path string) {
	t.Helper()
	if provider != "gemini" && r.URL.Path != strings.TrimPrefix(path, "/v1") {
		t.Errorf("unexpected compatible path: %s", r.URL.Path)
	}
	if provider != "gemini" && tc.multipart {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("multipart request: %v", err)
			return
		}
		defer func() {
			if err := r.MultipartForm.RemoveAll(); err != nil {
				t.Errorf("remove image upload: %v", err)
			}
		}()
		file, header, err := r.FormFile("image")
		if err != nil {
			t.Error(err)
			return
		}
		defer func() {
			if err := file.Close(); err != nil {
				t.Errorf("close image upload: %v", err)
			}
		}()
		content, err := io.ReadAll(file)
		if err != nil || header.Filename != "input.png" ||
			base64.StdEncoding.EncodeToString(content) != testPNGBase64 ||
			r.PostFormValue("model") != sharedImageTarget || r.PostFormValue("quality") != "high" ||
			r.PostFormValue("prompt") != "draw" || (r.PostFormValue("stream") == "true") != tc.stream {
			t.Errorf("upload: %v, fields: %v, error: %v", header, r.PostForm, err)
		}
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || r.Header.Get("Content-Type") != "application/json" || !gjson.ValidBytes(body) {
		t.Errorf("%s invalid JSON request: %s (%v)", provider, body, err)
		return
	}
	root := gjson.ParseBytes(body)
	if provider == "gemini" {
		action := ":generateContent"
		if tc.stream {
			action = ":streamGenerateContent"
		}
		parts := root.Get("contents.0.parts")
		if !strings.HasSuffix(r.URL.Path, "/"+nanoBananaModel+action) || parts.Get("0.text").Str != "draw" ||
			root.Get("generationConfig.responseModalities.0").Str != "IMAGE" ||
			root.Get("generationConfig.imageConfig.imageSize").Str != "2K" ||
			root.Get("quality").Exists() || tc.edit && !strings.Contains(parts.Raw, testPNGBase64) ||
			tc.edit && !tc.multipart && parts.Get("2.imageMetadata.referenceType").Str != "MASK" {
			t.Errorf("Gemini request: %s %s", r.URL.Path, body)
		}
	} else if root.Get("model").Str != sharedImageTarget || root.Get("prompt").Str != "draw" ||
		root.Get("stream").Bool() != tc.stream || root.Get("quality").Str != "high" ||
		root.Get("generationConfig").Exists() || tc.edit && root.Get("mask.image_url").Str != sharedImageURL {
		t.Errorf("compatible request: %s", body)
	}
}

func (tc sharedImageCase) reply(r *http.Request, provider, event string, attempt int) *http.Response {
	status, mime := http.StatusOK, "application/json"
	wire := `{"created":1,"data":[{"b64_json":"` + testPNGBase64 + `"}]}`
	if provider == "gemini" {
		wire = `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"` +
			testPNGBase64 + `"}}]},"finishReason":"STOP"}]}`
	} else if tc.stream {
		wire = `{"type":"` + event + `","b64_json":"` + testPNGBase64 + `"}`
	}
	if tc.stream {
		mime, wire = "text/event-stream", "data: "+wire+"\n\n"
	}
	if tc.failure != 0 && attempt == 1 {
		status = tc.failure
		if status == http.StatusOK {
			wire = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"waiting"}]}}]}` + "\n\n"
		} else {
			mime, wire = "application/json", `{"error":{"message":"unavailable"}}`
		}
	}
	return &http.Response{
		StatusCode: status, Request: r, Header: http.Header{"Content-Type": {mime}},
		Body: io.NopCloser(strings.NewReader(wire)),
	}
}
