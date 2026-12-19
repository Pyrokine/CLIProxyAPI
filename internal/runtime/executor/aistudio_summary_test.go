package executor

import (
	"context"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestAIStudioImageToolBeforeTranslation(t *testing.T) {
	const input = `{"input":[{"role":"user","content":[
		{"type":"input_image","image_url":"data:image/png;base64,YQ=="}]}],
		"tools":[{"type":"image_generation","size":"8K",
		"input_image_mask":{"image_url":"data:image/png;base64,Yg=="}}]}`
	req := cliproxyexecutor.Request{Model: "gemini-nano-banana-3", Payload: []byte(input)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: req.Payload}
	for _, mode := range []config.DisableImageGenerationMode{
		config.DisableImageGenerationOff, config.DisableImageGenerationAll,
	} {
		cfg := &config.Config{}
		cfg.DisableImageGeneration = mode
		out, _, err := NewAIStudioExecutor(cfg, "aistudio", nil).translateRequest(t.Context(), req, opts, true)
		allowed := mode == config.DisableImageGenerationOff
		if err != nil || (gjson.GetBytes(out, "generationConfig.imageConfig.imageSize").Str == "8K") != allowed ||
			(gjson.GetBytes(out, "contents.0.parts.1.imageMetadata.referenceType").Str == "MASK") != allowed {
			t.Fatalf("mode=%s, wire=%s, err=%v", mode, out, err)
		}
	}
}

func TestAIStudioTranslateRequestPreservesSummaryFromOriginalRequest(t *testing.T) {
	executor := NewAIStudioExecutor(&config.Config{}, "aistudio", nil)
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.6-flash",
		Payload: []byte(`{"model":"gemini-3.6-flash","input":"hi"}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: []byte(`{"model":"gemini-3.6-flash","reasoning":{"summary":"auto"},"input":"hi"}`),
	}

	payload, _, errTranslate := executor.translateRequest(context.Background(), req, opts, false)
	if errTranslate != nil {
		t.Fatalf("translateRequest() error = %v", errTranslate)
	}
	if !gjson.GetBytes(payload, "generationConfig.thinkingConfig.includeThoughts").Bool() {
		t.Fatalf("original request summary intent was lost: %s", payload)
	}
}
