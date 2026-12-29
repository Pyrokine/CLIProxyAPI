package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// imageRoute belongs to one HTTP request. A stream can change providers until its first chunk.
type imageRoute struct {
	*APIHandler
	responseFormat string
	streamPrefix   string
	hasGemini      bool
	responses      atomic.Bool
}

func imageModelFormat(info *registry.ModelInfo, provider string) sdktranslator.Format {
	if info == nil {
		return ""
	}
	kind := strings.TrimSpace(info.Type)
	if kind == "" {
		kind = strings.TrimSpace(provider)
	}
	switch strings.ToLower(kind) {
	case registry.OpenAIImageModelType:
		return registry.OpenAIImageModelType
	case "meta":
		if isMetaImagesModel(info.ID) {
			return registry.OpenAIImageModelType
		}
	case "openai", "codex":
		if isCodexImagesToolModel(info.ID) {
			return registry.OpenAIImageModelType
		}
	case "gemini", "vertex", "gemini-cli", "aistudio", "antigravity":
		if isGeminiImagesModel(info) {
			return sdktranslator.FormatOpenAIResponse
		}
	}
	return ""
}

func isSupportedImagesModel(model string) bool {
	if isCodexImagesToolModel(model) || isXAIImagesModel(model) {
		return true
	}
	id := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	models := registry.GetGlobalRegistry()
	registered := models.ResolveModelIDCaseInsensitive(id)
	if registered == "" {
		return imageModelFormat(registry.LookupStaticModelInfo(id), "") != ""
	}
	for _, provider := range models.GetModelProviders(registered) {
		if imageModelFormat(registry.LookupModelInfo(registered, provider), provider) != "" {
			return true
		}
	}
	return false
}

func (h *imageRoute) FilterImageProviders(model string, providers []string) ([]string, *handlers.ErrorMessage) {
	id := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	eligible := providers[:0]
	for _, provider := range providers {
		if format := imageModelFormat(registry.LookupModelInfo(id, provider), provider); format != "" {
			eligible = append(eligible, provider)
			h.hasGemini = h.hasGemini || format == sdktranslator.FormatOpenAIResponse
		}
	}
	if len(eligible) == 0 {
		return nil, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest, Error: errors.New("model does not support image generation"),
		}
	}
	return eligible, nil
}

func (h *imageRoute) ImageRequestInterceptor(
	next coreexecutor.RequestAfterAuthInterceptor,
) coreexecutor.RequestAfterAuthInterceptor {
	// The manager clones uploads for an interceptor, so keep raw-only routes on their existing path.
	if !h.hasGemini {
		return next
	}
	return func(
		ctx context.Context, attempt coreexecutor.RequestAfterAuthInterceptRequest,
	) coreexecutor.RequestAfterAuthInterceptResponse {
		var result coreexecutor.RequestAfterAuthInterceptResponse
		if next != nil {
			result = next(ctx, attempt)
			if result.Terminate {
				return result
			}
		}
		id := strings.TrimSpace(thinking.ParseSuffix(attempt.RequestedModel).ModelName)
		info := registry.GetGlobalRegistry().GetModelInfoForClient(attempt.AuthID, id)
		if info == nil {
			info = registry.LookupModelInfo(thinking.ParseSuffix(attempt.Model).ModelName, attempt.AuthProvider)
		}
		format := imageModelFormat(info, attempt.AuthProvider)
		h.responses.Store(format == sdktranslator.FormatOpenAIResponse)
		if format == registry.OpenAIImageModelType {
			return result
		}
		if format == "" {
			return coreexecutor.RequestAfterAuthInterceptResponse{
				Terminate: true, CredentialOnly: true, StatusCode: http.StatusBadRequest,
				ResponseBody: handlers.BuildErrorResponseBody(
					http.StatusBadRequest,
					"model does not support image generation",
				),
			}
		}
		if !result.Handled {
			result.Request, result.Options, result.Handled = attempt.Request, attempt.Options, true
		}
		payload, err := geminiImagesRequest(result.Request, result.Options, h.streamPrefix == "image_edit")
		if err != nil {
			return coreexecutor.RequestAfterAuthInterceptResponse{
				Terminate: true, StatusCode: http.StatusBadRequest,
				ResponseBody: handlers.BuildErrorResponseBody(http.StatusBadRequest, "Invalid request: "+err.Error()),
			}
		}
		result.Request.Payload, result.Options.OriginalRequest = payload, payload
		result.Options.SourceFormat, result.Options.ResponseFormat = format, format
		result.Options.Headers = result.Options.Headers.Clone()
		if result.Options.Headers == nil {
			result.Options.Headers = make(http.Header)
		}
		result.Options.Headers.Set("Content-Type", "application/json")
		return result
	}
}

func geminiImagesRequest(req coreexecutor.Request, opts coreexecutor.Options, edit bool) ([]byte, error) {
	var form url.Values
	var images []string
	var mask, prompt string
	var err error
	payload := req.Payload
	if edit && strings.HasPrefix(strings.ToLower(opts.Headers.Get("Content-Type")), "multipart/") {
		_, params, errParse := mime.ParseMediaType(opts.Headers.Get("Content-Type"))
		if errParse != nil || params["boundary"] == "" {
			return nil, errors.New("invalid multipart image boundary")
		}
		reader := multipart.NewReader(bytes.NewReader(payload), params["boundary"])
		upload, errRead := reader.ReadForm(maxImagesEditMultipartMemoryBytes)
		if errRead != nil {
			return nil, errRead
		}
		defer func() {
			if errRemove := upload.RemoveAll(); errRemove != nil {
				log.Errorf("gemini images: remove uploaded files: %v", errRemove)
			}
		}()
		form, payload = upload.Value, nil
		prompt = form.Get("prompt")
		images, mask, err = multipartImageReferences(upload)
	} else {
		if !json.Valid(payload) {
			return nil, errors.New("body must be valid JSON")
		}
		prompt = gjson.GetBytes(payload, "prompt").String()
		if edit {
			images, mask, err = geminiEditReferences(payload)
		}
	}
	if err != nil {
		return nil, err
	}
	if prompt = strings.TrimSpace(prompt); prompt == "" {
		return nil, errors.New("prompt is required")
	}
	tool, err := geminiImageToolOptions(form, payload)
	if err != nil {
		return nil, err
	}
	tool["type"], tool["model"], tool["action"] = "image_generation", req.Model, "generate"
	if edit {
		tool["action"] = "edit"
	}
	if mask != "" {
		tool["input_image_mask"] = map[string]string{"image_url": mask}
	}
	content := []map[string]string{{"type": "input_text", "text": prompt}}
	for _, image := range images {
		content = append(content, map[string]string{"type": "input_image", "image_url": image})
	}
	return json.Marshal(
		map[string]any{
			"model": req.Model, "stream": opts.Stream, "store": false,
			"input": []map[string]any{{"type": "message", "role": "user", "content": content}},
			"tools": []map[string]any{tool}, "tool_choice": map[string]string{"type": "image_generation"},
		},
	)
}
