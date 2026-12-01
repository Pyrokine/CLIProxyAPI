package executor

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func validateCopilotToolMedia(body []byte, format translator.Format, info *registry.ModelInfo) error {
	pending := make(map[string]int)
	claim := func(id string, content gjson.Result) error {
		unique := id != "" && pending[id] == 1
		delete(pending, id)
		for _, part := range content.Array() {
			kind := part.Get("type").String()
			if kind != "image" && kind != "input_image" && kind != "image_url" {
				continue
			}
			if !unique || !slices.Contains(info.SupportedInputModalities, "IMAGE") || !copilotImageSourceValid(part) {
				return copilotRequestError(
					http.StatusBadRequest,
					"copilot: tool images require a unique preceding call, a valid image, and an image-capable model",
				)
			}
		}
		return nil
	}
	for _, item := range gjson.GetBytes(body, copilotConversationField(format)).Array() {
		switch format {
		case translator.FormatOpenAI:
			switch item.Get("role").String() {
			case "assistant":
				clear(pending)
				for _, call := range item.Get("tool_calls").Array() {
					pending[call.Get("id").String()]++
				}
			case "tool":
				if err := claim(item.Get("tool_call_id").String(), item.Get("content")); err != nil {
					return err
				}
			default:
				clear(pending)
			}
		case translator.FormatClaude:
			if item.Get("role").String() == "assistant" {
				clear(pending)
				for _, block := range item.Get("content").Array() {
					if block.Get("type").String() == "tool_use" {
						pending[block.Get("id").String()]++
					}
				}
				continue
			}
			for _, block := range item.Get("content").Array() {
				if block.Get("type").String() == "tool_result" {
					if err := claim(block.Get("tool_use_id").String(), block.Get("content")); err != nil {
						return err
					}
				}
			}
			clear(pending)
		case translator.FormatOpenAIResponse:
			switch item.Get("type").String() {
			case "function_call", "custom_tool_call":
				pending[item.Get("call_id").String()]++
			case "function_call_output", "custom_tool_call_output":
				if err := claim(item.Get("call_id").String(), item.Get("output")); err != nil {
					return err
				}
			case "reasoning":
			default:
				clear(pending)
			}
		}
	}
	return nil
}

func copilotImageSourceValid(part gjson.Result) bool {
	value := part.Get("image_url").String()
	if nested := part.Get("image_url.url").String(); nested != "" {
		value = nested
	}
	if part.Get("type").String() == "image" {
		source := part.Get("source")
		if source.Get("type").String() == "base64" {
			value = "data:" + source.Get("media_type").String() + ";base64," + source.Get("data").String()
		} else {
			value = source.Get("url").String()
		}
	}
	if dataURL, ok := strings.CutPrefix(value, "data:"); ok {
		mime, data, found := strings.Cut(dataURL, ";base64,")
		if !found || !slices.Contains([]string{"image/jpeg", "image/png", "image/gif", "image/webp"}, mime) {
			return false
		}
		decoded, err := base64.StdEncoding.DecodeString(data)
		return err == nil && len(decoded) > 0
	}
	u, err := url.ParseRequestURI(value)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

// relayCopilotChatToolImages keeps text attached to its call and places approved images after that tool batch.
func relayCopilotChatToolImages(body []byte) ([]byte, error) {
	messages := gjson.GetBytes(body, "messages").Array()
	var relays []json.RawMessage
	out := make([]json.RawMessage, 0, len(messages))
	changed := false
	for _, msg := range messages {
		if msg.Get("role").String() != "tool" {
			out = append(out, relays...)
			relays = nil
			out = append(out, json.RawMessage(msg.Raw))
			continue
		}
		var images, remaining []json.RawMessage
		var text []string
		for _, part := range msg.Get("content").Array() {
			switch part.Get("type").String() {
			case "image_url":
				images = append(images, json.RawMessage(part.Raw))
			case "text":
				text = append(text, part.Get("text").String())
				remaining = append(remaining, json.RawMessage(part.Raw))
			default:
				remaining = append(remaining, json.RawMessage(part.Raw))
			}
		}
		if len(images) == 0 {
			out = append(out, json.RawMessage(msg.Raw))
			continue
		}
		var content any = remaining
		if len(remaining) == len(text) {
			content = strings.Join(text, "\n")
		}
		updated, err := sjson.SetBytes([]byte(msg.Raw), "content", content)
		if err != nil {
			return nil, err
		}
		relay, err := sjson.SetBytes([]byte(`{"role":"user"}`), "content", images)
		if err != nil {
			return nil, err
		}
		out, relays, changed = append(out, updated), append(relays, relay), true
	}
	if !changed {
		return body, nil
	}
	return sjson.SetBytes(body, "messages", append(out, relays...))
}
