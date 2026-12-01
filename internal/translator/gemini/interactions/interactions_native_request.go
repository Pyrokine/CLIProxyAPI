package interactions

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ApplyNativeRequestFormat converts legacy output and tool fields for the current Gemini Interactions revision.
func ApplyNativeRequestFormat(body []byte) ([]byte, error) {
	root := gjson.ParseBytes(body)
	generation := root.Get("generation_config")
	var err error
	if generation.IsObject() {
		formats := nativeResponseFormats(generation)
		if len(formats) > 0 && !root.Get("response_format").Exists() {
			var format any = formats
			if len(formats) == 1 {
				format = formats[0]
			}
			if body, err = sjson.SetBytes(body, "response_format", format); err != nil {
				return nil, err
			}
		}
		for _, field := range []string{
			"response_modalities", "image_config", "response_mime_type", "response_schema", "response_json_schema",
		} {
			if generation.Get(field).Exists() {
				if body, err = sjson.DeleteBytes(body, "generation_config."+field); err != nil {
					return nil, err
				}
			}
		}
		if len(gjson.GetBytes(body, "generation_config").Map()) == 0 {
			if body, err = sjson.DeleteBytes(body, "generation_config"); err != nil {
				return nil, err
			}
		}
	}
	tools := root.Get("tools")
	if !tools.IsArray() {
		return body, nil
	}
	for i, tool := range tools.Array() {
		kind := tool.Get("type").String()
		if kind != "google_search" && kind != "url_context" && kind != "code_execution" {
			continue
		}
		options := tool.Get(kind)
		if !options.IsObject() {
			continue
		}
		entry := make(map[string]any)
		for key, value := range tool.Map() {
			if key != kind {
				entry[key] = json.RawMessage(value.Raw)
			}
		}
		options.ForEach(
			func(key, value gjson.Result) bool {
				name := toSnakeCase(strings.TrimSpace(key.String()))
				if _, explicit := entry[name]; explicit || name == "" {
					return true
				}
				if kind == "google_search" && name == "search_types" {
					if types := nativeSearchTypes(value); len(types) > 0 {
						entry[name] = types
					}
				} else if value.IsObject() {
					entry[name] = json.RawMessage(convertCamelCaseKeysToSnakeCase([]byte(value.Raw)))
				} else {
					entry[name] = json.RawMessage(value.Raw)
				}
				return true
			},
		)
		if body, err = sjson.SetBytes(body, "tools."+strconv.Itoa(i), entry); err != nil {
			return nil, err
		}
	}
	return body, nil
}

func nativeSearchTypes(value gjson.Result) []string {
	array := value.IsArray()
	if !array && !value.IsObject() {
		return nil
	}
	var types []string
	value.ForEach(
		func(key, item gjson.Result) bool {
			name := key.Str
			if array {
				name = item.Str
			}
			if name = strings.TrimSpace(name); name != "" && item.Type != gjson.Null {
				types = append(types, toSnakeCase(name))
			}
			return true
		},
	)
	return types
}

func nativeResponseFormats(generation gjson.Result) []map[string]any {
	image := generation.Get("image_config")
	mime := strings.TrimSpace(generation.Get("response_mime_type").Str)
	schema := firstExistingPath(generation, []string{"response_json_schema", "response_schema"})
	seen := make(map[string]bool)
	var formats []map[string]any
	add := func(kind string) {
		if kind == "" || seen[kind] {
			return
		}
		seen[kind] = true
		entry := map[string]any{"type": kind}
		switch kind {
		case "image":
			if image.IsObject() {
				image.ForEach(
					func(key, value gjson.Result) bool {
						if name := toSnakeCase(key.String()); name != "" && name != "type" {
							entry[name] = json.RawMessage(value.Raw)
						}
						return true
					},
				)
			}
		case "text":
			if mime != "" {
				entry["mime_type"] = mime
			}
			if schema.Exists() {
				entry["schema"] = json.RawMessage(schema.Raw)
			}
		}
		formats = append(formats, entry)
	}
	if modalities := generation.Get("response_modalities"); modalities.IsArray() {
		for _, item := range modalities.Array() {
			if item.Type == gjson.String {
				add(strings.ToLower(strings.TrimSpace(item.Str)))
			}
		}
	}
	if mime != "" || schema.Exists() {
		add("text")
	}
	if image.IsObject() {
		add("image")
	}
	return formats
}
