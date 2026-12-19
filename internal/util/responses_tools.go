package util

import (
	"strings"

	"github.com/tidwall/gjson"
)

// ResponsesCustomToolDescription keeps the grammar when a custom tool becomes a JSON function.
func ResponsesCustomToolDescription(tool gjson.Result) string {
	description := tool.Get("description").String()
	if strings.TrimSpace(description) == "" {
		description = tool.Get("function.description").String()
	}
	format := tool.Get("format")
	if tool.Get("name").Str == "apply_patch" ||
		!strings.EqualFold(strings.TrimSpace(format.Get("type").Str), "grammar") {
		return description
	}
	definition, syntax := format.Get("definition").Str, strings.TrimSpace(format.Get("syntax").Str)
	if definition == "" {
		definition = format.Get("grammar.definition").Str
		if syntax == "" {
			syntax = strings.TrimSpace(format.Get("grammar.syntax").Str)
		}
	}
	if strings.TrimSpace(definition) == "" {
		return description
	}
	if syntax != "" {
		syntax = " (" + syntax + ")"
	}
	if description = strings.TrimRight(description, " \t\r\n"); description != "" {
		description += "\n\n"
	}
	return description + "Pass a JSON object with an input field matching this grammar.\n\n" +
		"Input grammar" + syntax + ":\n" + definition
}
