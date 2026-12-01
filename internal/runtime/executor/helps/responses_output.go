package helps

import (
	"strings"

	"github.com/tidwall/gjson"
)

// ResponsesOutputItemHasToken reports whether a completed item contains model output.
func ResponsesOutputItemHasToken(item gjson.Result) bool {
	switch item.Get("type").String() {
	case "function_call":
		return item.Get("arguments").String() != ""
	case "custom_tool_call":
		return item.Get("input").String() != ""
	case "reasoning":
		for _, field := range []string{"summary", "content"} {
			for _, part := range item.Get(field).Array() {
				if text := part.Get("text"); text.Type == gjson.String && strings.TrimSpace(text.String()) != "" {
					return true
				}
			}
		}
	case "message":
		for _, part := range item.Get("content").Array() {
			if part.Get("text").String() != "" || part.Get("refusal").String() != "" {
				return true
			}
		}
	}
	return false
}
