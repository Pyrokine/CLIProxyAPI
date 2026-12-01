package responses

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const nanoBananaImageResponse = ((`{"responseId":"banana","modelVersion":"gemini-nano-banana-2.1",` +
	`"candidates":[{"index":0,"content":{`) +
	`"role":"model","parts":[{"text":"before"},{"inlineData":{"mimeType":"image/webp","data":"QUFB"},` +
	`"thoughtSignature":"EgYKBAECAwQ="},{"text":"after"},{"inline_data":{"mime_type":"image/png","data":"QkJC"},` +
	`"thought_signature":"EgYKBAEGBwg="}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,` +
	`"candidatesTokenCount":5,"totalTokenCount":8}}`)

func TestNanoBanana21ResponsesImagesAndReplay(t *testing.T) {
	request := []byte(`{"model":"gemini-nano-banana-2.1","input":"draw"}`)
	response := ConvertGeminiResponseToOpenAIResponsesNonStream(
		t.Context(), "gemini-nano-banana-2.1", request, request, []byte(nanoBananaImageResponse), nil,
	)
	if gjson.GetBytes(response, "status").String() != "completed" {
		t.Fatalf("image response status: %s", response)
	}
	var images []gjson.Result
	for _, item := range gjson.GetBytes(response, "output").Array() {
		if item.Get("type").String() == "image_generation_call" {
			images = append(images, item)
		}
	}
	if len(images) != 2 || images[0].Get("result").String() != "QUFB" || images[1].Get("result").String() != "QkJC" ||
		images[0].Get("output_format").String() != "webp" ||
		images[1].Get("thought_signature").String() != "EgYKBAEGBwg=" {
		t.Fatalf("image output lost: %s", response)
	}
	replay := []byte(fmt.Sprintf(
		(`{"model":"gemini-nano-banana-2.1","input":[%s,%s,{"role":"user","content":[{"type":"input_text",` +
			`"text":"edit"}]}]}`),
		images[0].Raw,
		images[1].Raw,
	))
	translated, err := ConvertOpenAIResponsesRequestToGeminiChecked("gemini-nano-banana-2.1", replay, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"QUFB", "QkJC", "EgYKBAECAwQ=", "EgYKBAEGBwg=", "image/webp"} {
		if !bytes.Contains(translated, []byte(value)) {
			t.Fatalf("replay lost %s: %s", value, translated)
		}
	}
}

func TestNanoBanana21StreamingImagesReachTerminalOutput(t *testing.T) {
	request := []byte(`{"model":"gemini-nano-banana-2.1","input":"draw"}`)
	var state any
	frames := translateGeminiFrameWithEOF(
		t.Context(), "gemini-nano-banana-2.1", request, request, []byte(nanoBananaImageResponse), &state,
	)
	images := 0
	var completed gjson.Result
	for _, frame := range frames {
		for line := range strings.SplitSeq(string(frame), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			item := gjson.Parse(strings.TrimPrefix(line, "data: "))
			if item.Get("type").String() == "response.output_item.done" &&
				item.Get("item.type").String() == "image_generation_call" {
				images++
			}
			if item.Get("type").String() == "response.completed" {
				completed = item.Get("response")
			}
		}
	}
	if images != 2 || completed.Get("status").String() != "completed" ||
		completed.Get("usage.total_tokens").Int() != 8 {
		t.Fatalf("images=%d completed=%s", images, completed.Raw)
	}
	terminalImages := 0
	for _, item := range completed.Get("output").Array() {
		if item.Get("type").String() == "image_generation_call" {
			terminalImages++
			if item.Get("result").String() == "" {
				t.Fatal("terminal image lost bytes")
			}
		}
	}
	if terminalImages != 2 {
		t.Fatalf("terminal lost image items: %s", completed.Raw)
	}
}

func TestRegisteredGeminiResponsesDeduplicatesImageSnapshots(t *testing.T) {
	const first = `{"partIndex":0,"inlineData":{"mimeType":"image/jpeg","data":"YQ=="}}`
	const second = `{"partIndex":1,"inline_data":{"mime_type":"image/jpg","data":"YQ=="}}`
	const thought = `{"partIndex":2,"thought":true,"inlineData":{"mimeType":"image/png","data":"Yg=="}}`
	const label = `{"partIndex":3,"text":"after images"}`
	frame := func(parts, tail string) string {
		return `{"responseId":"test-images","candidates":[{"index":0,"content":{"parts":[` + parts + `]}` + tail + `}]}`
	}
	assertOutput := func(response gjson.Result) {
		t.Helper()
		output := response.Get("output").Array()
		if response.Get("status").String() != "completed" || len(output) != 3 ||
			output[0].Get("output_format").String() != "jpeg" || output[1].Get("output_format").String() != "jpeg" ||
			output[0].Get("result").String() != "YQ==" || output[1].Get("result").String() != "YQ==" ||
			output[0].Get("id").String() == output[1].Get("id").String() ||
			output[2].Get("content.0.text").String() != "after images" {
			t.Fatalf("image snapshots changed output: %s", response.Raw)
		}
	}
	var state any
	nonStream := sdktranslator.TranslateNonStream(
		t.Context(), sdktranslator.FormatGemini, sdktranslator.FormatOpenAIResponse,
		"gemini-image-test", nil, nil,
		[]byte(frame(strings.Join([]string{first, first, second, thought, label}, ","), `,"finishReason":"STOP"`)),
		&state,
	)
	assertOutput(gjson.ParseBytes(nonStream))

	state = nil
	var terminalCount, imageCount int
	for _, input := range []string{
		frame(first, ""), frame(first, ""), frame(second+","+thought+","+label, `,"finishReason":"STOP"`), "[DONE]",
		"[DONE]",
	} {
		for _, event := range sdktranslator.Default().TranslateStream(
			t.Context(), sdktranslator.FormatGemini,
			sdktranslator.FormatOpenAIResponse, "gemini-image-test", nil, nil, []byte(input), &state,
		) {
			_, data, ok := strings.Cut(string(event), "\ndata: ")
			if !ok {
				continue
			}
			payload := gjson.Parse(data)
			if payload.Get("type").String() == "response.output_item.done" &&
				payload.Get("item.type").String() == "image_generation_call" {
				imageCount++
			}
			if payload.Get("type").String() == "response.completed" {
				terminalCount++
				assertOutput(payload.Get("response"))
			}
		}
	}
	if imageCount != 2 || terminalCount != 1 {
		t.Fatalf("image and terminal events = %d, %d", imageCount, terminalCount)
	}
}

func TestNanoBanana21ImageOnlyResponseIsSuccessful(t *testing.T) {
	body := []byte(
		(`{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"QUFB"}}]},` +
			`"finishReason":"STOP"}]}`),
	)
	result := ConvertGeminiResponseToOpenAIResponsesNonStream(
		t.Context(), "gemini-nano-banana-2.1", nil, nil, body, nil,
	)
	if gjson.GetBytes(result, "status").String() != "completed" || gjson.GetBytes(
		result, "output.0.result",
	).String() != "QUFB" {
		t.Fatalf("image-only response: %s", result)
	}
}

func TestNanoBanana21ImageConfigurationSurvivesOutputBudget(t *testing.T) {
	request := []byte(
		(`{"input":"draw","generationConfig":{"imageConfig":{"imageSize":"4K","aspectRatio":"16:9"},` +
			`"responseModalities":["IMAGE"],"thinkingConfig":{"thinkingLevel":"medium"}},"max_output_tokens":4096}`),
	)
	result, err := ConvertOpenAIResponsesRequestToGeminiChecked("gemini-nano-banana-2.1", request, false)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(result, "generationConfig.imageConfig.imageSize").String() != "4K" || gjson.GetBytes(
		result, "generationConfig.imageConfig.aspectRatio",
	).String() != "16:9" || gjson.GetBytes(
		result, "generationConfig.responseModalities.0",
	).String() != "IMAGE" || gjson.GetBytes(
		result, "generationConfig.maxOutputTokens",
	).Int() != 4096 || gjson.GetBytes(result, "generationConfig.thinkingConfig.thinkingLevel").String() != "medium" {
		t.Fatalf("generation settings lost: %s", result)
	}
}
