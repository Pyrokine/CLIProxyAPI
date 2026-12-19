package executor

import (
	"bytes"
	"slices"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func normalizeCodexMediaInput(body []byte, inlineAudio bool) ([]byte, error) {
	if !bytes.Contains(body, []byte("video")) && !(inlineAudio && bytes.Contains(body, []byte("input_audio"))) {
		return body, nil
	}
	var invalid error
	input, changed := helps.RewriteRawJSONArray(
		gjson.GetBytes(body, "input"), func(item gjson.Result) ([]byte, bool) {
			if invalid != nil {
				return nil, false
			}
			switch kind := item.Get("type").Str; kind {
			case "input_video", "video_url", "video":
				invalid = &translatorcommon.UnsupportedPartError{Type: kind}
				return nil, false
			}
			parts, modified := helps.RewriteRawJSONArray(
				item.Get("content"), func(part gjson.Result) ([]byte, bool) {
					switch kind := part.Get("type").Str; kind {
					case "video_url", "input_video", "video":
						invalid = &translatorcommon.UnsupportedPartError{Type: kind}
					case "input_audio":
						if inlineAudio && strings.TrimSpace(part.Get("audio_url").Str) == "" {
							if url := codexAudioDataURL(part); url != "" {
								out, err := sjson.SetBytes([]byte(`{"type":"input_audio"}`), "audio_url", url)
								if err != nil {
									invalid = err
								}
								return out, err == nil
							}
						}
					}
					return nil, false
				},
			)
			if !modified || invalid != nil {
				return nil, false
			}
			out, err := sjson.SetRawBytes([]byte(item.Raw), "content", parts)
			invalid = err
			return out, err == nil
		},
	)
	if invalid != nil {
		return nil, invalid
	}
	if !changed {
		return body, nil
	}
	return sjson.SetRawBytes(body, "input", input)
}

func codexAudioDataURL(part gjson.Result) string {
	data := strings.TrimSpace(part.Get("input_audio.data").Str)
	if data == "" {
		data = strings.TrimSpace(part.Get("data").Str)
	}
	if data == "" || len(data) >= 5 && strings.EqualFold(data[:5], "data:") {
		return data
	}
	format := "wav"
	for _, key := range []string{"input_audio.format", "input_audio.mime_type", "format", "mime_type"} {
		if value := strings.TrimSpace(part.Get(key).Str); value != "" {
			format = strings.TrimPrefix(strings.ToLower(value), "audio/")
			break
		}
	}
	switch format {
	case "mp3":
		format = "mpeg"
	case "m4a":
		format = "mp4"
	case "pcm16":
		format = "pcm"
	case "g711_ulaw", "g711_alaw":
		format = "basic"
	}
	return "data:audio/" + format + ";base64," + data
}

func stripCodexNestedImageTools(body []byte) []byte {
	if !bytes.Contains(body, []byte("image_generation")) {
		return body
	}
	strip := func(path string) {
		tools := path + ".tools"
		if !gjson.GetBytes(body, tools+`.#(type=="image_generation")`).Exists() {
			return
		}
		body = removeToolTypeFromToolsArray(body, tools, "image_generation")
		if gjson.GetBytes(body, tools+".#").Int() == 0 {
			body, _ = sjson.DeleteBytes(body, path)
		}
	}
	if gjson.GetBytes(body, "tool_choice.type").Str == "allowed_tools" {
		strip("tool_choice")
	}
	for i, item := range slices.Backward(gjson.GetBytes(body, "input").Array()) {
		if item.Get("type").Str == "additional_tools" {
			strip("input." + strconv.Itoa(i))
		}
	}
	return body
}
