// Package util provides utility functions for the CLI Proxy API server.
// It includes helper functions for JSON manipulation, proxy configuration,
// and other common operations used across the application.
package util

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Walk recursively traverses a JSON structure to find all occurrences of a specific field.
// It builds paths to each occurrence and adds them to the provided paths slice.
//
// Parameters:
//   - value: The gjson.Result object to traverse
//   - path: The current path in the JSON structure (empty string for root)
//   - field: The field name to search for
//   - paths: Pointer to a slice where found paths will be stored
//
// The function works recursively, building dot-notation paths to each occurrence
// of the specified field throughout the JSON structure.
func Walk(value gjson.Result, path, field string, paths *[]string) {
	switch value.Type {
	case gjson.JSON:
		// For JSON objects and arrays, iterate through each child
		value.ForEach(
			func(key, val gjson.Result) bool {
				var childPath string
				// Escape special characters for gjson/sjson path syntax
				// . -> \.
				// * -> \*
				// ? -> \?
				keyStr := key.String()
				safeKey := escapeGJSONPathKey(keyStr)

				if path == "" {
					childPath = safeKey
				} else {
					childPath = path + "." + safeKey
				}
				if keyStr == field {
					*paths = append(*paths, childPath)
				}
				Walk(val, childPath, field, paths)
				return true
			},
		)
	case gjson.String, gjson.Number, gjson.True, gjson.False, gjson.Null:
		// Terminal types - no further traversal needed
	}
}

// walkSchema visits only schema objects, leaving names and literal values uninterpreted.
func walkSchema(value gjson.Result, path string, visit func(gjson.Result, string)) {
	if !value.IsObject() {
		return
	}
	visit(value, path)
	forEachSchemaChild(
		value, func(child gjson.Result, relative string) {
			walkSchema(child, joinPath(path, relative), visit)
		},
	)
}

func forEachSchemaChild(value gjson.Result, visit func(gjson.Result, string)) {
	value.ForEach(
		func(key, child gjson.Result) bool {
			keyword := key.String()
			switch {
			case slices.Contains(SchemaMapKeywords[:], keyword) && child.IsObject():
				child.ForEach(
					func(name, schema gjson.Result) bool {
						visit(schema, joinPath(keyword, escapeGJSONPathKey(name.String())))
						return true
					},
				)
			case slices.Contains(SchemaValueKeywords[:], keyword):
				if child.IsArray() {
					child.ForEach(
						func(index, schema gjson.Result) bool {
							visit(schema, joinPath(keyword, strconv.FormatInt(index.Int(), 10)))
							return true
						},
					)
				} else {
					visit(child, keyword)
				}
			}
			return true
		},
	)
}

// RenameKey renames a key in a JSON string by moving its value to a new key path
// and then deleting the old key path.
//
// Parameters:
//   - jsonStr: The JSON string to modify
//   - oldKeyPath: The dot-notation path to the key that should be renamed
//   - newKeyPath: The dot-notation path where the value should be moved to
//
// Returns:
//   - string: The modified JSON string with the key renamed
//   - error: An error if the operation fails
//
// The function performs the rename in two steps:
// 1. Sets the value at the new key path
// 2. Deletes the old key path
func RenameKey(jsonStr, oldKeyPath, newKeyPath string) (string, error) {
	value := gjson.Get(jsonStr, oldKeyPath)

	if !value.Exists() {
		return "", fmt.Errorf("old key '%s' does not exist", oldKeyPath)
	}

	interimJSON, errSet := sjson.SetRawBytes([]byte(jsonStr), newKeyPath, []byte(value.Raw))
	if errSet != nil {
		return "", fmt.Errorf("failed to set new key '%s': %w", newKeyPath, errSet)
	}

	finalJSON, errDelete := sjson.DeleteBytes(interimJSON, oldKeyPath)
	if errDelete != nil {
		return "", fmt.Errorf("failed to delete old key '%s': %w", oldKeyPath, errDelete)
	}

	return string(finalJSON), nil
}

// FixJSON converts non-standard JSON that uses single quotes for strings into
// RFC 8259-compliant JSON by converting those single-quoted strings to
// double-quoted strings with proper escaping.
//
// Examples:
//
//	{'a': 1, 'b': '2'}      => {"a": 1, "b": "2"}
//	{"t": 'He said "hi"'} => {"t": "He said \"hi\""}
//
// Rules:
//   - Existing double-quoted JSON strings are preserved as-is.
//   - Single-quoted strings are converted to double-quoted strings.
//   - Inside converted strings, any double quote is escaped (\").
//   - Common backslash escapes (\n, \r, \t, \b, \f, \\) are preserved.
//   - \' inside single-quoted strings becomes a literal ' in the output (no
//     escaping needed inside double quotes).
//   - Unicode escapes (\uXXXX) inside single-quoted strings are forwarded.
//   - The function does not attempt to fix other non-JSON features beyond quotes.
func FixJSON(input string) string {
	var out bytes.Buffer

	inDouble := false
	inSingle := false
	escaped := false // applies within the current string state

	// Helper to write a rune, escaping double quotes when inside a converted
	// single-quoted string (which becomes a double-quoted string in output).
	writeConverted := func(r rune) {
		if r == '"' {
			out.WriteByte('\\')
			out.WriteByte('"')
			return
		}
		out.WriteRune(r)
	}

	runes := []rune(input)
	for i := 0; i < len(runes); i++ {
		r := runes[i]

		if inDouble {
			out.WriteRune(r)
			if escaped {
				// end of escape sequence in a standard JSON string
				escaped = false
				continue
			}
			if r == '\\' {
				escaped = true
				continue
			}
			if r == '"' {
				inDouble = false
			}
			continue
		}

		if inSingle {
			if escaped {
				// Handle common escape sequences after a backslash within a
				// single-quoted string
				escaped = false
				switch r {
				case 'n', 'r', 't', 'b', 'f', '/', '"':
					// Preserve the escape prefix for supported characters.
					// Escaped double quotes must remain valid after conversion.
					out.WriteByte('\\')
					out.WriteRune(r)
				case '\\':
					out.WriteByte('\\')
					out.WriteByte('\\')
				case '\'':
					// \' inside single-quoted becomes a literal '
					out.WriteRune('\'')
				case 'u':
					// Forward \uXXXX if possible
					out.WriteByte('\\')
					out.WriteByte('u')
					// Copy up to next 4 hex digits if present
					for k := 0; k < 4 && i+1 < len(runes); k++ {
						peek := runes[i+1]
						// simple hex check
						if (peek >= '0' && peek <= '9') || (peek >= 'a' && peek <= 'f') ||
							(peek >= 'A' && peek <= 'F') {
							out.WriteRune(peek)
							i++
						} else {
							break
						}
					}
				default:
					// Unknown escape: preserve the backslash and the char
					out.WriteByte('\\')
					out.WriteRune(r)
				}
				continue
			}

			if r == '\\' { // start escape sequence
				escaped = true
				continue
			}
			if r == '\'' { // end of single-quoted string
				out.WriteByte('"')
				inSingle = false
				continue
			}
			// regular char inside converted string; escape double quotes
			writeConverted(r)
			continue
		}

		// Outside any string
		if r == '"' {
			inDouble = true
			out.WriteRune(r)
			continue
		}
		if r == '\'' { // start of non-standard single-quoted string
			inSingle = true
			out.WriteByte('"')
			continue
		}
		out.WriteRune(r)
	}

	// If input ended while still inside a single-quoted string, close it to
	// produce the best-effort valid JSON.
	if inSingle {
		out.WriteByte('"')
	}

	return out.String()
}

func canonicalToolName(name string) string {
	return strings.ToLower(strings.TrimLeft(strings.TrimSpace(name), "_"))
}

func jsonArray(value gjson.Result) []gjson.Result {
	if value.IsArray() {
		return value.Array()
	}
	return nil
}

// ClaudeToolDeclarations returns the final client-tool table and known names for
// providers with one declaration list. History calls do not declare tools.
func ClaudeToolDeclarations(rawJSON []byte) ([]gjson.Result, []string) {
	type toolState struct {
		definition gjson.Result
		active     bool
	}
	var order []string
	var tools map[string]toolState
	store := func(tool gjson.Result, active bool) {
		name := tool.Get("name")
		if name.Type != gjson.String || strings.TrimSpace(name.String()) == "" {
			return
		}
		switch kind := strings.ToLower(strings.TrimSpace(tool.Get("type").String())); {
		case kind == "web_search", strings.HasPrefix(kind, "web_search_"), strings.HasPrefix(kind, "tool_search_tool_"):
			return // Provider-operated search cannot be sent as a client function.
		}
		if tools == nil {
			tools = make(map[string]toolState)
		}
		key := name.String()
		if _, exists := tools[key]; !exists {
			order = append(order, key)
		}
		tools[key] = toolState{tool, active}
	}
	for _, tool := range jsonArray(gjson.GetBytes(rawJSON, "tools")) {
		if tool.IsObject() {
			store(tool, tool.Get("defer_loading").Type != gjson.True)
		}
	}
	if bytes.Contains(rawJSON, []byte("tool_addition")) || bytes.Contains(
		rawJSON, []byte("tool_removal"),
	) || bytes.Contains(rawJSON, []byte(`\u`)) {
		for _, message := range jsonArray(gjson.GetBytes(rawJSON, "messages")) {
			if message.Get("role").String() != "system" {
				continue
			}
			for _, block := range jsonArray(message.Get("content")) {
				change := block.Get("type").String()
				if change != "tool_addition" && change != "tool_removal" {
					continue
				}
				tool := block.Get("tool")
				switch tool.Get("type").String() {
				case "tool_reference":
					name := tool.Get("name")
					if !name.Exists() {
						name = tool.Get("tool_name")
					}
					if key := name.String(); name.Type == gjson.String {
						if current, exists := tools[key]; exists {
							current.active = change == "tool_addition"
							tools[key] = current
						}
					}
				case "tool_definition", "":
					if definition := tool.Get("definition"); change == "tool_addition" && definition.IsObject() {
						store(definition, true)
					}
				}
			}
		}
	}
	active := make([]gjson.Result, 0, len(order))
	for _, name := range order {
		if tool := tools[name]; tool.active {
			active = append(active, tool.definition)
		}
	}
	return active, order
}

// ToolNameMapFromClaudeRequest indexes the active Claude client declarations.
func ToolNameMapFromClaudeRequest(rawJSON []byte) map[string]string {
	if !gjson.ValidBytes(rawJSON) {
		return nil
	}
	var names map[string]string
	tools, _ := ClaudeToolDeclarations(rawJSON)
	for _, tool := range tools {
		addClaudeToolName(&names, tool.Get("name").String())
	}
	return names
}

// ClaudeChatToolNames resolves sent Chat functions without aliasing a known, unsent symbol.
type ClaudeChatToolNames struct {
	canonical map[string]string
	omitted   map[string]struct{}
}

func NewClaudeChatToolNames(original, request []byte) ClaudeChatToolNames {
	var names ClaudeChatToolNames
	for _, tool := range jsonArray(gjson.GetBytes(request, "tools")) {
		if name := tool.Get("function.name"); tool.Get("type").String() == "function" && name.Type == gjson.String {
			addClaudeToolName(&names.canonical, name.String())
		}
	}
	if len(names.canonical) > 0 {
		_, known := ClaudeToolDeclarations(original)
		for _, name := range known {
			if MapToolName(names.canonical, name) != name {
				if names.omitted == nil {
					names.omitted = make(map[string]struct{})
				}
				names.omitted[strings.Clone(name)] = struct{}{}
			}
		}
	}
	return names
}

func (names ClaudeChatToolNames) Resolve(wireName string) string {
	if _, omitted := names.omitted[wireName]; omitted {
		return wireName
	}
	return MapToolName(names.canonical, wireName)
}

func addClaudeToolName(names *map[string]string, name string) {
	name = strings.Clone(name)
	key := canonicalToolName(name)
	if key == "" {
		return
	}
	if *names == nil {
		*names = make(map[string]string)
	}
	if previous, exists := (*names)[key]; !exists {
		(*names)[key] = name
	} else if previous != name {
		// Empty values preserve the upstream spelling for case/underscore collisions.
		(*names)[key] = ""
	}
}

func MapToolName(toolNameMap map[string]string, name string) string {
	if len(toolNameMap) == 0 {
		return name
	}
	if declared := toolNameMap[canonicalToolName(name)]; declared != "" {
		return declared
	}
	return name
}

// ClaudeToolProjection pairs one caller declaration with its actual Google wire schema.
// A zero projection leaves the incoming argument JSON unchanged.
type ClaudeToolProjection struct {
	Name     string
	original gjson.Result
	wire     gjson.Result
}

// ClaudeGoogleToolProjections indexes the final request's declarations and their unique source tools.
type ClaudeGoogleToolProjections struct {
	byWire    map[string]ClaudeToolProjection
	canonical map[string]string
}

func NewClaudeGoogleToolProjections(
	original []gjson.Result,
	knownNames []string,
	sentTools gjson.Result,
	wireName func(string) string,
) ClaudeGoogleToolProjections {
	var tools ClaudeGoogleToolProjections
	if !sentTools.IsArray() {
		return tools
	}
	byWire := make(map[string]ClaudeToolProjection, len(original))
	for _, tool := range original {
		name := tool.Get("name")
		if name.Type != gjson.String || name.String() == "" {
			continue
		}
		wire := wireName(name.String())
		if _, exists := byWire[wire]; exists {
			byWire[wire] = ClaudeToolProjection{} // Ambiguous caller identity.
		} else {
			byWire[wire] = ClaudeToolProjection{Name: name.String(), original: tool.Get("input_schema")}
		}
	}
	tools.byWire = make(map[string]ClaudeToolProjection)
	for _, group := range sentTools.Array() {
		for _, key := range []string{"functionDeclarations", "function_declarations"} {
			for _, declaration := range jsonArray(group.Get(key)) {
				name := declaration.Get("name")
				if name.Type != gjson.String || name.String() == "" {
					continue
				}
				wire := name.String()
				addClaudeToolName(&tools.canonical, wire)
				p := byWire[wire]
				if p.Name == "" {
					p.Name = wire
				}
				for _, key := range []string{"parametersJsonSchema", "parameters_json_schema", "parameters"} {
					if schema := declaration.Get(key); schema.Exists() {
						if p.wire.Exists() || !schema.IsObject() {
							p.wire = gjson.Result{}
							break
						}
						p.wire = schema
					}
				}
				if _, duplicate := tools.byWire[wire]; duplicate {
					p = ClaudeToolProjection{Name: wire}
				}
				tools.byWire[wire] = p
			}
		}
	}
	for _, name := range knownNames {
		for _, key := range [2]string{name, wireName(name)} {
			if _, exists := tools.byWire[key]; !exists && MapToolName(tools.canonical, key) != key {
				// Keep a known unsent spelling from being claimed by a similarly named active tool.
				tools.byWire[key] = ClaudeToolProjection{Name: key}
			}
		}
	}
	return tools
}

// Exact looks up a wire declaration without canonical spelling recovery.
func (tools ClaudeGoogleToolProjections) Exact(name string) ClaudeToolProjection {
	return tools.byWire[name]
}

// Resolve prefers an exact wire symbol; canonical spelling is usable only when unique.
func (tools ClaudeGoogleToolProjections) Resolve(name string) ClaudeToolProjection {
	if projection, exists := tools.byWire[name]; exists {
		return projection
	}
	return tools.byWire[MapToolName(tools.canonical, name)]
}

// Clean removes only fields explicitly ruled out by the source and marked as generated on the wire.
func (tool ClaudeToolProjection) Clean(rawArgs string) string {
	if !tool.original.IsObject() || !tool.wire.IsObject() ||
		(!strings.Contains(rawArgs, `"_"`) && !strings.Contains(rawArgs, `"reason"`) && !strings.Contains(
			rawArgs, `\u`,
		)) || !gjson.Valid(rawArgs) {
		return rawArgs
	}
	out := rawArgs
	var visit func(arg gjson.Result, original, wire []gjson.Result, path string, depth int)
	visit = func(arg gjson.Result, original, wire []gjson.Result, path string, depth int) {
		if depth >= maxLegacyRefDepth || len(original) == 0 || len(wire) == 0 {
			return
		}
		isObject := arg.IsObject()
		if !isObject && !arg.IsArray() {
			return
		}
		kind := "array"
		if isObject {
			kind = "object"
		}
		original = claudeSchemaConjuncts(original, tool.original, kind)
		wire = claudeSchemaConjuncts(wire, tool.wire, kind)
		if len(original) == 0 || len(wire) == 0 {
			return
		}
		if !isObject {
			originalItems := claudeSchemaChildren(original, "items")
			wireItems := claudeSchemaChildren(wire, "items")
			arg.ForEach(
				func(index, value gjson.Result) bool {
					visit(value, originalItems, wireItems, joinPath(path, strconv.FormatInt(index.Int(), 10)), depth+1)
					return true
				},
			)
			return
		}
		closed := slices.ContainsFunc(
			original, func(schema gjson.Result) bool {
				return schema.Get("additionalProperties").Type == gjson.False
			},
		)
		arg.ForEach(
			func(key, value gjson.Result) bool {
				name := key.String()
				escaped := escapeGJSONPathKey(name)
				childPath := joinPath(path, escaped)
				propertyPath := joinPath("properties", escaped)
				declared := claudeSchemaChildren(original, propertyPath)
				if len(declared) != 0 {
					visit(value, declared, claudeSchemaChildren(wire, propertyPath), childPath, depth+1)
				} else if closed && (name == "_" || name == "reason") && claudeProjectedPlaceholder(
					name, propertyPath, value, original, wire,
				) {
					if next, err := sjson.Delete(out, childPath); err == nil {
						out = next
					}
				}
				return true
			},
		)
	}
	visit(gjson.Parse(rawArgs), []gjson.Result{tool.original}, []gjson.Result{tool.wire}, "", 0)
	return out
}

// Resolve only paths whose schema has a deterministic structural interpretation.
func claudeSchemaConjuncts(nodes []gjson.Result, root gjson.Result, kind string) []gjson.Result {
	var out []gjson.Result
	for _, node := range nodes {
		if !node.IsObject() || len(out) >= maxLegacyRefDepth {
			return nil
		}
		out = append(out, node)
	}
	for i := 0; i < len(out); i++ {
		node := out[i]
		for key, value := range node.Map() {
			switch key {
			case "type":
				if !strings.EqualFold(value.String(), kind) && !slices.ContainsFunc(
					jsonArray(value), func(entry gjson.Result) bool {
						return strings.EqualFold(entry.String(), kind)
					},
				) {
					return nil
				}
			case "$ref", "allOf", "anyOf", "oneOf":
				var branches []gjson.Result
				if key == "$ref" {
					// Older drafts ignore siblings of $ref; don't infer closure from such siblings.
					for _, field := range []string{
						"type", "properties", "items", "required", "additionalProperties", "allOf", "anyOf", "oneOf",
					} {
						if node.Get(field).Exists() {
							return nil
						}
					}
					branches = []gjson.Result{resolveLegacySchemaPointer(root, value.String())}
				} else {
					branches = jsonArray(value)
					if len(branches) == 0 || key != "allOf" && len(branches) != 1 {
						return nil
					}
				}
				for _, branch := range branches {
					if !branch.IsObject() || len(out) >= maxLegacyRefDepth {
						return nil
					}
					out = append(out, branch)
				}
			case "properties", "$defs", "definitions":
				if !value.IsObject() {
					return nil
				}
			case "required":
				if !value.IsArray() || slices.ContainsFunc(
					value.Array(), func(entry gjson.Result) bool { return entry.Type != gjson.String },
				) {
					return nil
				}
			case "items", "additionalProperties":
				if !value.IsObject() && value.Type != gjson.True && value.Type != gjson.False {
					return nil
				}
			case "$schema",
				"$comment",
				"title",
				"description",
				"default",
				"examples",
				"readOnly",
				"writeOnly",
				"nullable",
				"format",
				"minProperties",
				"maxProperties",
				"minItems",
				"maxItems",
				"uniqueItems",
				"minLength",
				"maxLength",
				"pattern",
				"minimum",
				"maximum",
				"exclusiveMinimum",
				"exclusiveMaximum",
				"multipleOf":
			default:
				return nil
			}
		}
	}
	return out
}

func claudeSchemaChildren(nodes []gjson.Result, path string) []gjson.Result {
	var children []gjson.Result
	for _, node := range nodes {
		if child := node.Get(path); child.Exists() {
			children = append(children, child)
		}
	}
	return children
}

func claudeProjectedPlaceholder(name, propertyPath string, value gjson.Result, original, wire []gjson.Result) bool {
	requires := func(result gjson.Result) bool { return result.Type == gjson.String && result.String() == name }
	for _, node := range original {
		if slices.ContainsFunc(jsonArray(node.Get("required")), requires) {
			return false
		}
	}
	matched := false
	for _, node := range wire {
		property := node.Get(propertyPath)
		if !property.Exists() {
			continue
		}
		required := jsonArray(node.Get("required"))
		if !property.IsObject() || len(required) != 1 || !requires(required[0]) {
			return false
		}
		kind := property.Get("type").String()
		switch name {
		case "_":
			if (value.Type != gjson.True && value.Type != gjson.False) || !strings.EqualFold(
				kind, "boolean",
			) || len(property.Map()) != 1 {
				return false
			}
		case "reason":
			if value.Type != gjson.String || !strings.EqualFold(kind, "string") || len(property.Map()) != 2 ||
				property.Get("description").String() != placeholderReasonDescription {
				return false
			}
		}
		matched = true
	}
	return matched
}

// JoinClaudeToolArgumentChunks joins successive Gemini object fragments without decoding numbers.
func JoinClaudeToolArgumentChunks(chunks []string) string {
	if len(chunks) <= 1 {
		return strings.Join(chunks, "")
	}
	var members []string
	for _, chunk := range chunks {
		if !gjson.Valid(chunk) || !gjson.Parse(chunk).IsObject() {
			return strings.Join(chunks, "")
		}
		trimmed := strings.TrimSpace(chunk)
		if contents := strings.TrimSpace(trimmed[1 : len(trimmed)-1]); contents != "" {
			members = append(members, contents)
		}
	}
	return "{" + strings.Join(members, ",") + "}"
}

// SanitizedFunctionNameMap builds an original-name → sanitized-name map from request tools.
// Exact duplicate names share a mapping. Distinct names that sanitize to the same value receive
// deterministic hash suffixes so every declaration remains addressable within the 64-byte limit.
func SanitizedFunctionNameMap(rawJSON []byte) map[string]string {
	return sanitizedFunctionNameMap(functionNamesFromRequest(rawJSON), SanitizeFunctionName, nil)
}

// ClaudeFunctionNameMap 为请求中的工具分配互不冲突的 Claude 名称
func ClaudeFunctionNameMap(rawJSON []byte) map[string]string {
	return sanitizedFunctionNameMap(functionNamesFromRequest(rawJSON), SanitizeClaudeFunctionName, nil)
}

// ChatFunctionNameMap 将完整工具身份映射为 Chat 可接受的名称，历史名称不改变已分配的声明
func ChatFunctionNameMap(names []string, historyNames ...string) map[string]string {
	declared := sanitizedFunctionNameMap(names, SanitizeClaudeFunctionName, nil)
	return sanitizedFunctionNameMap(historyNames, SanitizeClaudeFunctionName, declared)
}

func sanitizedFunctionNameMap(names []string, sanitize func(string) string, out map[string]string) map[string]string {
	if len(names) == 0 {
		return out
	}

	uniqueNames := make(map[string]struct{}, len(names))
	baseCounts := make(map[string]int, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, exists := out[name]; exists {
			continue
		}
		if _, exists := uniqueNames[name]; exists {
			continue
		}
		uniqueNames[name] = struct{}{}
		baseCounts[sanitize(name)]++
	}

	sortedNames := make([]string, 0, len(uniqueNames))
	for name := range uniqueNames {
		sortedNames = append(sortedNames, name)
	}
	sort.Strings(sortedNames)

	if out == nil {
		out = make(map[string]string, len(sortedNames))
	}
	used := make(map[string]string, len(out)+len(sortedNames))
	for original, mapped := range out {
		used[mapped] = original
	}
	for _, name := range sortedNames {
		base := sanitize(name)
		mapped := base
		_, baseUsed := used[base]
		if baseCounts[base] > 1 || baseUsed {
			mapped = disambiguateSanitizedFunctionName(base, name, used)
		}
		out[name] = mapped
		used[mapped] = name
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// MapSanitizedFunctionName returns the request-specific sanitized name when available.
func MapSanitizedFunctionName(nameMap map[string]string, name string) string {
	if mapped := nameMap[name]; mapped != "" {
		return mapped
	}
	return SanitizeFunctionName(name)
}

// DisambiguatedToolNameMap builds a sanitized-name → original-name map using the
// same collision-aware mapping as SanitizedFunctionNameMap.
func DisambiguatedToolNameMap(rawJSON []byte) map[string]string {
	return ReverseToolNameMap(SanitizedFunctionNameMap(rawJSON))
}

// ReverseToolNameMap 还原经过名称映射的工具身份，原样保留的名称不重复记录
func ReverseToolNameMap(forward map[string]string) map[string]string {
	if len(forward) == 0 {
		return nil
	}

	out := make(map[string]string, len(forward))
	for original, sanitized := range forward {
		if sanitized != original {
			out[sanitized] = original
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func functionNamesFromRequest(rawJSON []byte) []string {
	if len(rawJSON) == 0 || !gjson.ValidBytes(rawJSON) {
		return nil
	}
	tools := gjson.GetBytes(rawJSON, "tools")
	if !tools.IsArray() {
		return nil
	}

	names := make([]string, 0, len(tools.Array()))
	var collectTool func(gjson.Result)
	collectDeclarations := func(declarations gjson.Result) {
		if !declarations.IsArray() {
			return
		}
		declarations.ForEach(
			func(_, declaration gjson.Result) bool {
				if name := declaration.Get("name").String(); name != "" {
					names = append(names, name)
				}
				return true
			},
		)
	}
	collectTool = func(tool gjson.Result) {
		if nestedTools := tool.Get("tools"); nestedTools.IsArray() {
			nestedTools.ForEach(
				func(_, nestedTool gjson.Result) bool {
					collectTool(nestedTool)
					return true
				},
			)
			return
		}
		hasDeclarations := false
		if declarations := tool.Get("functionDeclarations"); declarations.IsArray() {
			collectDeclarations(declarations)
			hasDeclarations = true
		}
		if declarations := tool.Get("function_declarations"); declarations.IsArray() {
			collectDeclarations(declarations)
			hasDeclarations = true
		}
		if hasDeclarations {
			return
		}
		if name := tool.Get("function.name").String(); name != "" {
			names = append(names, name)
			return
		}
		if name := tool.Get("name").String(); name != "" {
			names = append(names, name)
		}
	}
	tools.ForEach(
		func(_, tool gjson.Result) bool {
			collectTool(tool)
			return true
		},
	)
	return names
}

func disambiguateSanitizedFunctionName(base, original string, used map[string]string) string {
	for attempt := 0; ; attempt++ {
		digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", original, attempt)))
		suffix := "_" + hex.EncodeToString(digest[:6])
		prefix := base
		if maxPrefix := 64 - len(suffix); len(prefix) > maxPrefix {
			prefix = prefix[:maxPrefix]
		}
		candidate := prefix + suffix
		if _, exists := used[candidate]; !exists {
			return candidate
		}
	}
}

// DeduplicateFunctionDeclarations removes duplicate named declarations while preserving order.
func DeduplicateFunctionDeclarations(raw []byte) []byte {
	result := gjson.ParseBytes(raw)
	if !result.IsArray() {
		return raw
	}

	seen := make(map[string]struct{}, len(result.Array()))
	parts := make([]string, 0, len(result.Array()))
	for _, declaration := range result.Array() {
		name := declaration.Get("name").String()
		if name != "" {
			if _, exists := seen[name]; exists {
				continue
			}
			seen[name] = struct{}{}
		}
		parts = append(parts, declaration.Raw)
	}
	return []byte("[" + strings.Join(parts, ",") + "]")
}

// RestoreSanitizedToolName looks up a sanitized function name in the provided map
// and returns the original client-facing name. If no mapping exists, it returns
// the sanitized name unchanged.
func RestoreSanitizedToolName(toolNameMap map[string]string, sanitizedName string) string {
	if sanitizedName == "" || toolNameMap == nil {
		return sanitizedName
	}
	if original, ok := toolNameMap[sanitizedName]; ok {
		return original
	}
	return sanitizedName
}
