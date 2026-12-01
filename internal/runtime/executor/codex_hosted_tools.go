package executor

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func reconcileCodexWebSearchHistory(body []byte, lite bool) ([]byte, error) {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() || !input.Get(`#(type=="web_search_call")`).Exists() {
		return body, nil
	}
	tools := gjson.GetBytes(body, "tools")
	for _, tool := range tools.Array() {
		switch tool.Get("type").Str {
		case "web_search", "web_search_preview", "web_search_preview_2025_03_11":
			return body, nil
		}
	}
	if !lite {
		if tools.Exists() && !tools.IsArray() {
			return body, nil
		}
		return ensureCodexWebSearchToolForHistory(body)
	}
	var remaining []string
	for _, item := range input.Array() {
		if item.Get("type").Str != "web_search_call" {
			remaining = append(remaining, item.Raw)
		}
	}
	return sjson.SetRawBytes(body, "input", []byte("["+strings.Join(remaining, ",")+"]"))
}
