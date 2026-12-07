package common

import (
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// OpenAIMessageContentWithImages includes generated image parts when replaying an assistant message.
func OpenAIMessageContentWithImages(message gjson.Result) gjson.Result {
	content := message.Get("content")
	images := message.Get("images")
	if message.Get("role").String() != "assistant" || !images.IsArray() || len(images.Array()) == 0 {
		return content
	}
	var parts [][]byte
	if content.IsArray() {
		for _, part := range content.Array() {
			parts = append(parts, []byte(part.Raw))
		}
	} else if content.Type == gjson.String && content.String() != "" {
		part, _ := sjson.SetBytes([]byte(`{"type":"text","text":""}`), "text", content.String())
		parts = append(parts, part)
	}
	for _, image := range images.Array() {
		parts = append(parts, []byte(image.Raw))
	}
	return gjson.ParseBytes(JoinRawArray(parts))
}

// CopyWrappedOpenAIChatImageOptions preserves candidate count and OpenRouter image settings.
func CopyWrappedOpenAIChatImageOptions(out, request []byte) []byte {
	const path = "request.generationConfig"
	if candidates := gjson.GetBytes(request, "n"); candidates.Type == gjson.Number && candidates.Int() > 1 {
		out, _ = sjson.SetBytes(out, path+".candidateCount", candidates.Int())
	}
	if modalities := gjson.GetBytes(request, "modalities"); modalities.IsArray() {
		var values []string
		for _, value := range modalities.Array() {
			switch strings.ToLower(value.String()) {
			case "text":
				values = append(values, "TEXT")
			case "image":
				values = append(values, "IMAGE")
			}
		}
		if len(values) > 0 {
			out, _ = sjson.SetBytes(out, path+".responseModalities", values)
		}
	}
	if config := gjson.GetBytes(request, "image_config"); config.IsObject() {
		if ratio := config.Get("aspect_ratio"); ratio.Type == gjson.String {
			out, _ = sjson.SetBytes(out, path+".imageConfig.aspectRatio", ratio.Str)
		}
		if size := config.Get("image_size"); size.Type == gjson.String {
			out, _ = sjson.SetBytes(out, path+".imageConfig.imageSize", size.Str)
		}
	}
	return out
}

// GeminiInlineImageURL converts inline data to a Chat image URL.
func GeminiInlineImageURL(inline gjson.Result) string {
	data := inline.Get("data").String()
	if data == "" {
		return ""
	}
	mimeType := inline.Get("mimeType").String()
	if mimeType == "" {
		mimeType = inline.Get("mime_type").String()
	}
	if mimeType == "" {
		mimeType = "image/png"
	}
	return fmt.Sprintf("data:%s;base64,%s", mimeType, data)
}

// GeminiChatImage attaches a caller-selected index and any thought signature to a Chat image.
func GeminiChatImage(part gjson.Result, url string, index int) []byte {
	out := []byte(`{"type":"image_url","image_url":{"url":""}}`)
	out, _ = sjson.SetBytes(out, "index", index)
	out, _ = sjson.SetBytes(out, "image_url.url", url)
	signature := part.Get("thoughtSignature").String()
	if signature == "" {
		signature = part.Get("thought_signature").String()
	}
	if signature != "" {
		out, _ = sjson.SetBytes(out, "extra_content.google.thought_signature", signature)
	}
	return out
}

// GeminiInteractionsNativePart passes native tool and text parts through and normalizes attachments.
func GeminiInteractionsNativePart(part gjson.Result) []byte {
	if !part.IsObject() {
		return nil
	}
	if response := GeminiFunctionResponse(part); response.IsObject() {
		out, _ := sjson.DeleteBytes([]byte(part.Raw), "function_response")
		out, _ = sjson.SetRawBytes(out, "functionResponse", []byte(response.Raw))
		return SetGeminiFunctionResponseResult(out, "functionResponse.response", response.Get("response"))
	}
	if call := GeminiFunctionCall(part); call.IsObject() {
		out, _ := sjson.DeleteBytes([]byte(part.Raw), "function_call")
		out, _ = sjson.SetRawBytes(out, "functionCall", []byte(call.Raw))
		return out
	}
	if part.Get("text").Type == gjson.String {
		return []byte(part.Raw)
	}
	for _, fields := range [][2]string{{"inlineData", "inline_data"}, {"fileData", "file_data"}} {
		media := GeminiField(part, gjson.Result.IsObject, fields[:]...)
		var normalized []byte
		if fields[0] == "inlineData" {
			normalized = GeminiInteractionsInlineDataPart(media)
		} else {
			normalized = GeminiInteractionsFileDataPart(media)
		}
		if len(normalized) == 0 {
			continue
		}
		out, _ := sjson.DeleteBytes([]byte(part.Raw), fields[1])
		out, _ = sjson.SetRawBytes(out, fields[0], []byte(gjson.GetBytes(normalized, fields[0]).Raw))
		return out
	}
	return nil
}

// GeminiInteractionsInlineDataPart normalizes a native inline attachment.
func GeminiInteractionsInlineDataPart(inline gjson.Result) []byte {
	mimeType := inline.Get("mimeType").String()
	if mimeType == "" {
		mimeType = inline.Get("mime_type").String()
	}
	data := inline.Get("data").String()
	if mimeType == "" || data == "" {
		return nil
	}
	partJSON, _ := sjson.SetRawBytes([]byte(`{}`), "inlineData", []byte(inline.Raw))
	partJSON, _ = sjson.DeleteBytes(partJSON, "inlineData.mime_type")
	partJSON, _ = sjson.SetBytes(partJSON, "inlineData.mimeType", mimeType)
	partJSON, _ = sjson.SetBytes(partJSON, "inlineData.data", data)
	return partJSON
}

// GeminiInteractionsFileDataPart normalizes a native file reference.
func GeminiInteractionsFileDataPart(fileData gjson.Result) []byte {
	mimeType := fileData.Get("mimeType").String()
	if mimeType == "" {
		mimeType = fileData.Get("mime_type").String()
	}
	fileURI := fileData.Get("fileUri").String()
	if fileURI == "" {
		fileURI = fileData.Get("file_uri").String()
	}
	if mimeType == "" || fileURI == "" {
		return nil
	}
	partJSON, _ := sjson.SetRawBytes([]byte(`{}`), "fileData", []byte(fileData.Raw))
	partJSON, _ = sjson.DeleteBytes(partJSON, "fileData.mime_type")
	partJSON, _ = sjson.DeleteBytes(partJSON, "fileData.file_uri")
	partJSON, _ = sjson.SetBytes(partJSON, "fileData.mimeType", mimeType)
	partJSON, _ = sjson.SetBytes(partJSON, "fileData.fileUri", fileURI)
	return partJSON
}

// AppendGeminiChatStreamImage adds an indexed image to an assistant delta.
func AppendGeminiChatStreamImage(out []byte, part gjson.Result, url string, index int) []byte {
	images := gjson.GetBytes(out, "choices.0.delta.images")
	if !images.Exists() || !images.IsArray() {
		out, _ = sjson.SetRawBytes(out, "choices.0.delta.images", []byte(`[]`))
	}
	out, _ = sjson.SetBytes(out, "choices.0.delta.role", "assistant")
	out, _ = sjson.SetRawBytes(out, "choices.0.delta.images.-1", GeminiChatImage(part, url, index))
	return out
}
