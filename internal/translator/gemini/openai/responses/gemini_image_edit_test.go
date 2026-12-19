package responses

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGeminiImageToolAndMask(t *testing.T) {
	const model = "gemini-nano-banana-3"
	const input = `{"input":[{"role":"user","content":[{"type":"input_image",` +
		`"image_url":"data:image/png;base64,YQ=="}]}],` +
		`"tool_choice":{"type":"image_generation"},"tools":[{"type":"image_generation",` +
		`"input_image_mask":{"image_url":"data:image/png;base64,Yg=="},` +
		`"size":"1440X1280","background":"transparent","output_format":"png","n":2,` +
		`"output_compression":80}],"image_config":{"task":"svg-layering"}}`
	out, err := ConvertOpenAIResponsesRequestToGeminiChecked(model, []byte(input), false)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"generationConfig.responseModalities.0":                              "IMAGE",
		"generationConfig.candidateCount":                                    "2",
		"generationConfig.imageConfig.imageSize":                             "1440x1280",
		"generationConfig.imageConfig.task":                                  "SVG_LAYERING",
		"generationConfig.imageConfig.background":                            "TRANSPARENT",
		"generationConfig.imageConfig.imageOutputOptions.mimeType":           "image/png",
		"generationConfig.imageConfig.imageOutputOptions.compressionQuality": "80",
		"contents.0.parts.0.imageMetadata.referenceType":                     "BASE_IMAGE",
		"contents.0.parts.1.imageMetadata.referenceType":                     "MASK",
	} {
		if got := gjson.GetBytes(out, path).String(); got != want {
			t.Fatalf("%s: %q != %q; %s", path, got, want, out)
		}
	}
	for _, mask := range []string{`{"file_id":"unsupported"}`, `"broken!"`, `{}`} {
		raw := fmt.Sprintf(`{"input":"edit","tools":[{"type":"image_generation","input_image_mask":%s}]}`, mask)
		if _, err := ConvertOpenAIResponsesRequestToGeminiChecked(model, []byte(raw), false); err == nil {
			t.Fatal(raw)
		}
	}
	for _, choice := range []string{`"none"`, `{"type":"allowed_tools","tools":[{"type":"function","name":"test"}]}`} {
		raw := fmt.Sprintf(`{"input":"x","tool_choice":%s,"tools":[{"type":"image_generation","size":"8K"}]}`, choice)
		if out, err := ConvertOpenAIResponsesRequestToGeminiChecked(model, []byte(raw), false); err != nil ||
			gjson.GetBytes(out, "generationConfig.imageConfig").Exists() {
			t.Fatalf("%s %v", out, err)
		}
	}
}

func TestGeminiTwoImageCandidatesCompleteOnce(t *testing.T) {
	request := []byte(`{"request":{"generationConfig":{"candidateCount":2}}}`)
	var state any
	var events []byte
	for _, index := range []int{1, 0} {
		reason := "STOP"
		if index == 1 {
			reason = "MAX_TOKENS"
		}
		frame := fmt.Sprintf(
			`{"candidates":[{"index":%d,"content":{"parts":[{"inlineData":{"mimeType":`+
				`"image/png","data":"YQ=="}}]},"finishReason":%q}],`+
				`"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`,
			index,
			reason,
		)
		out := ConvertGeminiResponseToOpenAIResponses(
			t.Context(),
			"gemini-nano-banana-3",
			nil,
			request,
			[]byte(frame),
			&state,
		)
		events = append(events, bytes.Join(out, nil)...)
		if index == 1 && bytes.Contains(events, []byte(`"response.incomplete"`)) {
			t.Fatal(string(events))
		}
	}
	if bytes.Count(events, []byte(`"type":"response.completed"`)) != 1 ||
		bytes.Count(events, []byte(`"type":"image_generation_call"`)) < 4 {
		t.Fatal(string(events))
	}
}
