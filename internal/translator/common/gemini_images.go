package common

import (
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"slices"
	"strconv"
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

// CopyGeminiImageOptions keeps caller-supplied configuration ahead of tool defaults.
func CopyGeminiImageOptions(out []byte, request gjson.Result, path, model string, tool gjson.Result) []byte {
	var modes []string
	for _, field := range request.Get("modalities").Array() {
		if mode := strings.ToUpper(strings.TrimSpace(field.Str)); (mode == "TEXT" || mode == "IMAGE") &&
			!slices.Contains(modes, mode) {
			modes = append(modes, mode)
		}
	}
	if tool.IsObject() {
		if len(modes) == 0 && !gjson.GetBytes(out, path+".responseModalities").Exists() {
			modes = []string{"IMAGE"}
			if !strings.EqualFold(strings.TrimSpace(request.Get("tool_choice.type").Str), "image_generation") {
				modes = []string{"TEXT", "IMAGE"}
			}
		}
		out = copyGeminiImageConfig(out, path+".imageConfig", model, tool, false)
		for _, key := range []string{"image_config", "imageConfig"} {
			out = copyGeminiImageConfig(out, path+".imageConfig", model, tool.Get(key), true)
		}
	}
	if len(modes) > 0 {
		out, _ = sjson.SetBytes(out, path+".responseModalities", modes)
	}
	var count gjson.Result
	if tool.IsObject() {
		count = tool.Get("n")
	} else if request.Get("messages").IsArray() {
		count = request.Get("n")
	}
	if count.Type == gjson.Number && count.Int() > 1 && float64(count.Int()) == count.Float() {
		out, _ = sjson.SetBytes(out, path+".candidateCount", count.Int())
	}
	config := GeminiField(request, gjson.Result.IsObject, "image_config", "imageConfig")
	return copyGeminiImageConfig(out, path+".imageConfig", model, config, true)
}

func copyGeminiImageConfig(out []byte, path, model string, config gjson.Result, extras bool) []byte {
	if !config.IsObject() {
		return out
	}
	text := func(keys ...string) string {
		return strings.TrimSpace(
			GeminiField(
				config,
				func(v gjson.Result) bool { return v.Type == gjson.String && strings.TrimSpace(v.Str) != "" },
				keys...,
			).Str,
		)
	}
	set := func(key string, value string) {
		if value != "" {
			out, _ = sjson.SetBytes(out, path+"."+key, value)
		}
	}
	set("aspectRatio", text("aspect_ratio", "aspectRatio"))
	size := text("image_size", "imageSize", "resolution")
	width, height := config.Get("width").String(), config.Get("height").String()
	fromSize := false
	if size == "" {
		if w, h := imageDimensions(width, height); w > 0 && h > 0 {
			size = fmt.Sprintf("%dx%d", w, h)
		} else {
			size = text("size")
			fromSize = true
		}
	}
	switch strings.ToUpper(size) {
	case "AUTO":
		size = ""
	case "1K", "2K", "4K", "8K":
		size = strings.ToUpper(size)
	default:
		if a, b, ok := strings.Cut(strings.ToLower(size), "x"); ok {
			if w, h := imageDimensions(a, b); w > 0 && h > 0 {
				size = fmt.Sprintf("%dx%d", w, h)
				if fromSize &&
					!strings.HasSuffix(strings.ToLower(strings.SplitN(model, "(", 2)[0]), "gemini-nano-banana-3") {
					size = ""
					if !gjson.GetBytes(out, path+".aspectRatio").Exists() {
						set("aspectRatio", imageAspectRatio(w, h))
					}
				}
			}
		}
	}
	set("imageSize", size)
	background := text("background")
	switch strings.ToLower(background) {
	case "auto", "transparent", "opaque":
		background = strings.ToUpper(background)
	}
	set("background", background)
	task := text("task")
	switch strings.ToLower(task) {
	case "svg-layering", "svg_layering":
		task = "SVG_LAYERING"
	case "upscale":
		task = "UPSCALE"
	}
	set("task", task)
	writeExtra := func(prefix string, key, value gjson.Result) {
		name := InteractionsCamelCaseKey(strings.TrimSpace(key.Str))
		if name != "" && !strings.ContainsAny(name, ".\\:#@*?") {
			out, _ = sjson.SetRawBytes(out, path+prefix+name, []byte(value.Raw))
		}
	}
	mimeType := text("output_mime_type", "mime_type", "mimeType", "output_format", "outputFormat")
	options := GeminiField(config, gjson.Result.IsObject, "image_output_options", "imageOutputOptions")
	options.ForEach(
		func(key, value gjson.Result) bool {
			if key.Str == "mime_type" || key.Str == "mimeType" {
				if mimeType == "" {
					mimeType = value.Str
				}
			} else {
				writeExtra(".imageOutputOptions.", key, value)
			}
			return true
		},
	)
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	switch mimeType {
	case "svg", "image/svg+xml":
		mimeType = ""
	case "jpeg", "jpg":
		mimeType = "image/jpeg"
	case "png", "webp", "gif":
		mimeType = "image/" + mimeType
	}
	if strings.HasPrefix(mimeType, "image/") {
		set("imageOutputOptions.mimeType", mimeType)
	}
	compression := GeminiField(
		config,
		func(v gjson.Result) bool { return v.Type == gjson.Number },
		"output_compression",
		"compression_quality",
		"compressionQuality",
	)
	if compression.Exists() {
		out, _ = sjson.SetRawBytes(out, path+".imageOutputOptions.compressionQuality", []byte(compression.Raw))
	}
	if extras {
		config.ForEach(
			func(key, value gjson.Result) bool {
				switch InteractionsCamelCaseKey(key.Str) {
				case "aspectRatio",
					"imageSize",
					"resolution",
					"size",
					"width",
					"height",
					"background",
					"task",
					"imageOutputOptions",
					"outputMimeType",
					"mimeType",
					"outputFormat",
					"outputCompression",
					"compressionQuality":
				default:
					writeExtra(".", key, value)
				}
				return true
			},
		)
	}
	return out
}

func imageDimensions(width, height string) (int, int) {
	w, errW := strconv.Atoi(strings.TrimSpace(width))
	h, errH := strconv.Atoi(strings.TrimSpace(height))
	if errW != nil || errH != nil {
		return 0, 0
	}
	return w, h
}

func imageAspectRatio(w, h int) string {
	if w == 1792 && h == 1024 {
		return "16:9"
	}
	if w == 1024 && h == 1792 {
		return "9:16"
	}
	a, b := w, h
	for b > 0 {
		a, b = b, a%b
	}
	ratio := fmt.Sprintf("%d:%d", w/a, h/a)
	switch ratio {
	case "1:1", "3:2", "2:3", "4:3", "3:4", "16:9", "9:16", "4:5", "5:4", "21:9":
		return ratio
	}
	return ""
}

func validGeminiMIME(contentType string) bool {
	mimeType, _, err := mime.ParseMediaType(contentType)
	kind, subtype, ok := strings.Cut(mimeType, "/")
	return err == nil && ok && kind != "*" && subtype != "*" && mimeType != "application/octet-stream" &&
		mimeType != "binary/octet-stream"
}

func ValidGeminiAttachment(contentType, data string) bool {
	if !validGeminiMIME(contentType) {
		return false
	}
	data = strings.TrimRight(data, "\r\n")
	encoding := base64.RawStdEncoding
	if strings.HasSuffix(data, "=") {
		encoding = base64.StdEncoding
	}
	n, err := io.Copy(io.Discard, base64.NewDecoder(encoding, strings.NewReader(data)))
	return err == nil && n > 0
}

func geminiToolMediaFields(item gjson.Result) (string, string, string) {
	if !item.IsObject() {
		return "", "", ""
	}
	kind := strings.ToLower(strings.TrimSpace(item.Get("type").Str))
	allowed := func(key string) bool {
		switch kind {
		case "":
			return key == "inlineData" || key == "inline_data"
		case "file", "input_audio", "image_url":
			return key == kind || key == "type"
		case "image", "video", "audio", "document":
			switch key {
			case "type", "mimeType", "mime_type", "data", "url", "uri", "display_name", "displayName":
				return true
			case "resolution":
				return kind == "image" || kind == "video"
			case "fps":
				return kind == "video"
			case "sample_rate", "sampleRate", "channels", "rate":
				return kind == "audio"
			}
		}
		return false
	}
	valid := true
	item.ForEach(
		func(key, _ gjson.Result) bool {
			valid = allowed(key.Str)
			return valid
		},
	)
	if !valid {
		return "", "", ""
	}
	var filename, contentType, data string
	switch kind {
	case "file":
		filename = item.Get("file.filename").Str
		data = item.Get("file.file_data").Str
	case "input_audio":
		data = item.Get("input_audio.data").Str
		switch format := strings.ToLower(item.Get("input_audio.format").Str); format {
		case "wav", "flac", "opus":
			contentType = "audio/" + format
		case "pcm16":
			contentType = "audio/pcm"
		default:
			contentType = "audio/mpeg"
		}
	case "image_url":
		data = item.Get("image_url.url").Str
	default:
		if kind == "" {
			item = GeminiField(item, gjson.Result.IsObject, "inlineData", "inline_data")
			item.ForEach(
				func(key, _ gjson.Result) bool {
					switch key.Str {
					case "data", "mimeType", "mime_type", "displayName", "display_name":
					default:
						valid = false
					}
					return valid
				},
			)
			if !valid {
				return "", "", ""
			}
		}
		contentType = GeminiField(item, func(v gjson.Result) bool { return v.Str != "" }, "mimeType", "mime_type").Str
		data = item.Get("data").Str
		if data == "" {
			data = GeminiField(item, func(v gjson.Result) bool { return v.Str != "" }, "url", "uri").Str
			contentType = ""
		}
	}
	data = strings.TrimSpace(data)
	mimeType, value, ok := NormalizeOpenAIFileData(filename, contentType, data)
	if !ok {
		if data == "" || kind == "image_url" && !strings.HasPrefix(strings.ToLower(data), "data:") ||
			strings.HasPrefix(strings.ToLower(data), "data:") && !strings.Contains(strings.ToLower(data), ";base64,") ||
			strings.Contains(data, "://") {
			return "", "", ""
		}
		return "", data, ""
	}
	switch kind {
	case "image_url", "image", "audio", "video", "input_audio":
		prefix := strings.TrimPrefix(strings.TrimSuffix(kind, "_url"), "input_")
		if !strings.HasPrefix(strings.ToLower(mimeType), prefix+"/") {
			return "", value, ""
		}
	}
	name := GeminiField(item, func(v gjson.Result) bool { return v.Str != "" }, "displayName", "display_name").Str
	return mimeType, value, name
}

// InlineGeminiToolMedia only promotes complete inline attachments, leaving ordinary JSON intact.
func InlineGeminiToolMedia(item gjson.Result) []byte {
	contentType, data, name := geminiToolMediaFields(item)
	if data == "" || !ValidGeminiAttachment(contentType, data) {
		return nil
	}
	out, _ := sjson.SetBytes([]byte(`{}`), "inlineData.mimeType", contentType)
	out, _ = sjson.SetBytes(out, "inlineData.data", data)
	if name != "" {
		out, _ = sjson.SetBytes(out, "inlineData.displayName", name)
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
