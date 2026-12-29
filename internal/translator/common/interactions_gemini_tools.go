package common

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func geminiInteractionBuiltin(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "google_search", "googlesearch", "web_search":
		return "googleSearch"
	case "url_context", "urlcontext":
		return "urlContext"
	case "code_execution", "codeexecution":
		return "codeExecution"
	case "file_search", "filesearch":
		return "fileSearch"
	case "computer_use", "computeruse":
		return "computerUse"
	case "google_maps", "googlemaps":
		return "googleMaps"
	case "mcp_server", "mcpserver":
		return "mcpServer"
	}
	return ""
}

// SetGemini keeps hosted tools separate from allowedFunctionNames. AUTO has no native name filter.
func (c InteractionsToolChoice) SetGemini(out []byte, prefix string, nameMap map[string]string) []byte {
	if c.Mode == "" {
		return out
	}
	config := prefix + "toolConfig.functionCallingConfig."
	path := prefix + "tools"
	mode := strings.ToUpper(c.Mode)
	if len(c.Names) > 0 {
		tools := gjson.GetBytes(out, path).Array()
		declared := make(map[string]bool)
		for _, tool := range tools {
			for _, fn := range tool.Get("functionDeclarations").Array() {
				declared[fn.Get("name").Str] = true
			}
		}
		var names []string
		functions, builtins := make(map[string]bool), make(map[string]bool)
		for _, name := range c.Names {
			mapped := firstNonBlankInteractionValue(nameMap[name], name)
			if key := geminiInteractionBuiltin(name); key != "" && !declared[mapped] {
				builtins[key] = true
			} else if declared[mapped] || len(tools) == 0 && mode != "AUTO" {
				functions[mapped] = true
				names = append(names, name)
			}
		}
		var filtered [][]byte
		for _, tool := range tools {
			if item := filterInteractionGeminiTool(tool, functions, builtins, mode == "AUTO"); len(item) > 0 {
				filtered = append(filtered, item)
			}
		}
		if len(filtered) > 0 {
			out = SetRawArrayItems(out, path, filtered)
			if len(names) == 0 {
				return out
			}
		} else if len(names) == 0 {
			mode = "NONE"
		}
		if mode == "ANY" || mode == "VALIDATED" {
			out, _ = sjson.SetBytes(out, config+"allowedFunctionNames", names)
		}
	}
	if mode == "NONE" && (prefix != "" || c.Names != nil) {
		out, _ = sjson.DeleteBytes(out, path)
	}
	out, _ = sjson.SetBytes(out, config+"mode", mode)
	return out
}

func filterInteractionGeminiTool(tool gjson.Result, functions, builtins map[string]bool, auto bool) []byte {
	if kind := tool.Get("type").Str; kind != "" {
		if builtins[geminiInteractionBuiltin(kind)] {
			return []byte(tool.Raw)
		}
		return nil
	}
	var out []byte
	tool.ForEach(
		func(key, value gjson.Result) bool {
			if key.Str == "functionDeclarations" && len(functions) != 0 {
				if !auto {
					out, _ = sjson.SetRawBytes(out, key.Str, []byte(value.Raw))
					return true
				}
				var selected [][]byte
				for _, fn := range value.Array() {
					if functions[fn.Get("name").Str] {
						selected = append(selected, []byte(fn.Raw))
					}
				}
				if len(selected) > 0 {
					out = SetRawArrayItems(out, key.Str, selected)
				}
			} else if builtins[geminiInteractionBuiltin(key.Str)] {
				out, _ = sjson.SetRawBytes(out, key.Str, []byte(value.Raw))
			}
			return true
		},
	)
	return out
}
