package common

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// InteractionsToolChoice pairs a selection mode with an optional list of tool names.
// A nil Names slice means the caller set a mode without restricting the tools.
type InteractionsToolChoice struct {
	Mode  string
	Names []string
}

func interactionMode(raw string) string {
	switch mode := strings.ToLower(strings.TrimSpace(raw)); mode {
	case "required":
		return "any"
	case "none", "auto", "any", "validated":
		return mode
	}
	return ""
}

func IsInteractionsFunction(tool gjson.Result) bool {
	kind := strings.TrimSpace(tool.Get("type").Str)
	return kind == "" || strings.EqualFold(kind, "function")
}

func hostedTool(kind string) bool {
	switch kind {
	case "web_search", "file_search", "code_interpreter", "computer_use", "computer_use_preview",
		"image_generation", "mcp", "tool_search", "local_shell", "shell", "apply_patch":
		return true
	}
	return strings.HasPrefix(kind, "web_search_preview")
}

func IsInteractionsHostedTool(tool gjson.Result) bool {
	switch kind := strings.ToLower(strings.TrimSpace(tool.Get("type").Str)); kind {
	case "file_search":
		return !tool.Get("file_search_store_names").Exists() && tool.Get("vector_store_ids").IsArray()
	case "computer_use":
		return !tool.Get("excluded_predefined_functions").Exists()
	case "tool_search":
		return !tool.Get("name").Exists() && !strings.EqualFold(strings.TrimSpace(tool.Get("execution").Str), "client")
	default:
		return hostedTool(kind)
	}
}

func interactionsChoiceRef(tool gjson.Result) (kind, namespace, name string) {
	if tool.Type == gjson.String {
		return "", "", tool.Str
	}
	kind = strings.ToLower(strings.TrimSpace(tool.Get("type").Str))
	switch kind {
	case "", "function", "custom", "tool":
		name = firstNonBlankInteractionValue(
			tool.Get("function.name").Str,
			tool.Get("name").Str,
			tool.Get("custom.name").Str,
		)
		namespace = firstNonBlankInteractionValue(
			tool.Get("namespace").Str,
			tool.Get("function.namespace").Str,
			tool.Get("custom.namespace").Str,
		)
	default:
		if hostedTool(kind) || geminiInteractionBuiltin(kind) != "" {
			name = kind
		}
	}
	return kind, strings.TrimSpace(namespace), name
}

// ReadInteractionsToolChoice reads the official nested setting before legacy spellings.
// A provider can omit a stripped tool. An unknown identity instead disables an empty selection.
func ReadInteractionsToolChoice(
	root gjson.Result,
	resolve func(kind, namespace, name string) (wire string, omit bool),
) InteractionsToolChoice {
	choice := GeminiField(
		root, func(v gjson.Result) bool { return v.Type != gjson.Null },
		"generation_config.tool_choice", "generation_config.toolChoice", "generationConfig.tool_choice",
		"generationConfig.toolChoice", "tool_choice", "toolChoice",
	)
	if !choice.IsObject() {
		return InteractionsToolChoice{Mode: interactionMode(choice.Str)}
	}
	kind := strings.ToLower(strings.TrimSpace(choice.Get("type").Str))
	allowed := GeminiField(choice, gjson.Result.IsObject, "allowed_tools", "allowedTools")
	if !allowed.Exists() && kind == "allowed_tools" {
		allowed = choice
	}
	mode := "any"
	var refs []gjson.Result
	if allowed.Exists() {
		value := allowed.Get("mode")
		mode = interactionMode(value.Str)
		if mode == "" && value.Type != gjson.Null &&
			(value.Type != gjson.String || strings.TrimSpace(value.Str) != "") {
			return InteractionsToolChoice{}
		}
		tools := allowed.Get("tools")
		if mode == "none" || !tools.Exists() {
			return InteractionsToolChoice{Mode: mode}
		}
		if mode == "" {
			mode = "auto"
		}
		if tools.IsArray() {
			refs = tools.Array()
		}
	} else {
		if plain := interactionMode(kind); plain != "" {
			return InteractionsToolChoice{Mode: plain}
		}
		refs = []gjson.Result{choice}
	}
	seen := make(map[string]bool, len(refs))
	names := make([]string, 0, len(refs))
	omitted := 0
	for _, ref := range refs {
		kind, ns, name := interactionsChoiceRef(ref)
		if strings.TrimSpace(name) == "" {
			continue
		}
		if resolve != nil {
			var omit bool
			name, omit = resolve(kind, ns, name)
			if omit {
				omitted++
				continue
			}
		}
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	if omitted != 0 && omitted == len(refs) {
		return InteractionsToolChoice{}
	}
	if len(names) == 0 {
		mode = "none"
	}
	return InteractionsToolChoice{Mode: mode, Names: names}
}

func (c InteractionsToolChoice) SetInteractions(out []byte) []byte {
	const path = "generation_config.tool_choice"
	if c.Mode == "" {
		return out
	}
	if c.Mode == "none" || len(c.Names) == 0 {
		out, _ = sjson.SetBytes(out, path, c.Mode)
	} else {
		choice, _ := sjson.SetBytes([]byte(`{}`), "allowed_tools.mode", c.Mode)
		choice, _ = sjson.SetBytes(choice, "allowed_tools.tools", c.Names)
		out, _ = sjson.SetRawBytes(out, path, choice)
	}
	return out
}

// SetOpenAI selects only tools that survived conversion and uses the target's selector shape.
func (c InteractionsToolChoice) SetOpenAI(out []byte, hasTools, chat bool, mapName func(string) string) []byte {
	if c.Mode == "" {
		return out
	}
	mode := "auto"
	if c.Mode == "any" {
		mode = "required"
	} else if c.Mode == "none" {
		mode = "none"
	}
	tools := gjson.GetBytes(out, "tools").Array()
	if hasTools && len(tools) == 0 && mode == "required" {
		mode = "none"
	}
	if mode == "none" || len(c.Names) == 0 {
		out, _ = sjson.SetBytes(out, "tool_choice", mode)
		return out
	}
	functions, hosted := make(map[string]bool), make(map[string]bool)
	for _, tool := range tools {
		if tool.Get("type").Str == "function" {
			functions[firstNonBlankInteractionValue(tool.Get("function.name").Str, tool.Get("name").Str)] = true
		} else {
			hosted[tool.Get("type").Str] = true
		}
	}
	var items [][]byte
	for _, name := range c.Names {
		if mapName != nil {
			name = mapName(name)
		}
		var item []byte
		switch {
		case !functions[name] && !chat && (hosted[name] || !hasTools && hostedTool(name)):
			item, _ = sjson.SetBytes([]byte(`{}`), "type", name)
		case !functions[name] && (hasTools || geminiInteractionBuiltin(name) != ""):
			continue
		case chat:
			item, _ = sjson.SetBytes([]byte(`{"type":"function"}`), "function.name", name)
		default:
			item, _ = sjson.SetBytes([]byte(`{"type":"function"}`), "name", name)
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		out, _ = sjson.SetBytes(out, "tool_choice", "none")
	} else if len(items) == 1 && mode == "required" {
		out, _ = sjson.SetRawBytes(out, "tool_choice", items[0])
	} else {
		path := "tool_choice"
		out, _ = sjson.SetRawBytes(out, path, []byte(`{"type":"allowed_tools"}`))
		if chat {
			path += ".allowed_tools"
		}
		out, _ = sjson.SetBytes(out, path+".mode", mode)
		out = SetRawArrayItems(out, path+".tools", items)
	}
	return out
}
