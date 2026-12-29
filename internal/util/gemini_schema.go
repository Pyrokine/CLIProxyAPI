// Package util provides utility functions for the CLI Proxy API server.
package util

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var gjsonPathKeyReplacer = strings.NewReplacer(
	`\`, `\\`, `.`, `\.`, `*`, `\*`, `?`, `\?`, `|`, `\|`, `@`, `\@`, `#`, `\#`, `!`, `\!`, `:`, `\:`,
)

const placeholderReasonDescription = "Brief explanation of why you are calling this tool"

// The cleaners accept a single schema or its internal {"schema": ...} carrier.

type jsonSchemaCleanOptions struct {
	addPlaceholder              bool
	addMissingArrayItems        bool
	removeGeminiMetadata        bool
	flattenUnions               bool
	projectOneOf                bool
	inferEnumStringType         bool
	preserveStandardConstraints bool
	preserveProtoCounts         bool
}

// CleanJSONSchemaForAntigravity transforms a tool schema to be compatible with Antigravity API.
// It handles unsupported keywords, type flattening, and schema simplification while preserving
// semantic information as description hints and adding placeholders required by VALIDATED mode.
func CleanJSONSchemaForAntigravity(jsonStr string) string {
	return cleanJSONSchema(
		jsonStr, jsonSchemaCleanOptions{
			addPlaceholder:       true,
			addMissingArrayItems: true,
			flattenUnions:        true,
			inferEnumStringType:  true,
		},
	)
}

// CleanJSONSchemaForAntigravityTool projects legacy parameters while preserving usable alternatives.
func CleanJSONSchemaForAntigravityTool(jsonStr string, requirePlaceholder bool) string {
	return cleanJSONSchema(
		jsonStr, jsonSchemaCleanOptions{
			addPlaceholder:       requirePlaceholder,
			addMissingArrayItems: true,
			projectOneOf:         true,
			inferEnumStringType:  true,
		},
	)
}

// CleanJSONSchemaForAntigravityJSONSchema preserves constraints in the parametersJsonSchema carrier.
func CleanJSONSchemaForAntigravityJSONSchema(jsonStr string) string {
	return cleanJSONSchema(
		jsonStr, jsonSchemaCleanOptions{
			addPlaceholder:              true,
			addMissingArrayItems:        true,
			preserveStandardConstraints: true,
		},
	)
}

// CleanJSONSchemaForAntigravityResponse transforms a response schema without applying tool-only
// compatibility rewrites that would alter the client's structured output contract.
func CleanJSONSchemaForAntigravityResponse(jsonStr string) string {
	return cleanJSONSchema(jsonStr, jsonSchemaCleanOptions{})
}

// CleanJSONSchemaForGemini transforms a JSON schema to be compatible with Gemini tool calling.
// It removes unsupported keywords and simplifies schemas, without adding empty-schema placeholders.
func CleanJSONSchemaForGemini(jsonStr string) string {
	return cleanJSONSchema(
		jsonStr, jsonSchemaCleanOptions{
			addMissingArrayItems: true,
			removeGeminiMetadata: true,
			projectOneOf:         true,
			inferEnumStringType:  true,
			preserveProtoCounts:  true,
		},
	)
}

// CleanJSONSchemaForGeminiResponse projects a legacy responseSchema without tool-only defaults.
func CleanJSONSchemaForGeminiResponse(jsonStr string) string {
	return cleanJSONSchema(
		jsonStr, jsonSchemaCleanOptions{
			removeGeminiMetadata: true,
			projectOneOf:         true,
			preserveProtoCounts:  true,
		},
	)
}

// CleanJSONSchemaForGeminiJSONSchema preserves standard constraints in JSON Schema carriers.
func CleanJSONSchemaForGeminiJSONSchema(jsonStr string) string {
	return cleanJSONSchema(
		jsonStr, jsonSchemaCleanOptions{
			addMissingArrayItems:        true,
			removeGeminiMetadata:        true,
			preserveStandardConstraints: true,
		},
	)
}

// cleanJSONSchema performs the core cleaning operations on the JSON schema.
func cleanJSONSchema(jsonStr string, options jsonSchemaCleanOptions) string {
	jsonStr = normalizeMalformedSchemaObjects(jsonStr, options)
	if options.preserveStandardConstraints || !gjson.Parse(jsonStr).IsObject() {
		return jsonStr
	}

	// Resolve asserted properties and real items before adding any compatibility defaults.
	jsonStr = convertRefsToHints(jsonStr)
	jsonStr = mergeConditionals(jsonStr)
	jsonStr = mergeAllOf(jsonStr)
	jsonStr = mergeObjectUnions(jsonStr, options.flattenUnions)
	jsonStr = flattenAnyOfOneOf(jsonStr, options)
	jsonStr = flattenTypeArrays(jsonStr)

	jsonStr = convertConstToEnum(jsonStr)
	jsonStr = convertEnumValuesToStrings(jsonStr, options.inferEnumStringType)
	jsonStr = addEnumHints(jsonStr)
	if options.flattenUnions {
		jsonStr = addAdditionalPropertiesHints(jsonStr)
	}
	jsonStr = moveConstraintsToDescription(jsonStr, options)
	if options.removeGeminiMetadata {
		// nullable 保留必填字段允许 null 的语义
		jsonStr = removeKeywords(jsonStr, []string{"title"})
		if options.addMissingArrayItems {
			jsonStr = removePlaceholderFields(jsonStr)
		}
	}
	jsonStr = cleanupRequiredFields(jsonStr)
	jsonStr = sanitizeObjectProperties(jsonStr)
	jsonStr = sanitizeArrayItems(jsonStr, options)
	if options.addPlaceholder {
		jsonStr = addEmptySchemaPlaceholder(jsonStr)
	}
	return removeUnsupportedKeywords(jsonStr, options)
}

// sanitizeArrayItems projects tuple and boolean items to the legacy Schema object field.
func sanitizeArrayItems(jsonStr string, options jsonSchemaCleanOptions) string {
	root, path := schemaRoot(jsonStr)
	var paths []string
	walkSchema(
		root, path, func(node gjson.Result, path string) {
			if node.Get("items").Exists() || node.Get("prefixItems").Exists() ||
				(options.addMissingArrayItems && strings.EqualFold(node.Get("type").String(), "array")) {
				paths = append(paths, path)
			}
		},
	)
	sortByDepth(paths)
	for _, path := range paths {
		node := schemaAt(jsonStr, path)
		items := node.Get("items")
		itemPath := joinPath(path, "items")
		kind := node.Get("type").String()
		if kind == "" {
			jsonStr, _ = sjson.Set(jsonStr, joinPath(path, "type"), "array")
		} else if !strings.EqualFold(kind, "array") {
			if items.Exists() {
				jsonStr, _ = sjson.Delete(jsonStr, itemPath)
			}
			continue
		}
		if items.IsObject() {
			continue
		}
		tuple := items.Array()
		if !items.IsArray() {
			tuple = node.Get("prefixItems").Array()
		}
		if projected := legacyTupleItems(tuple, options.flattenUnions); projected != "" {
			jsonStr = setRawAt(jsonStr, itemPath, projected)
			if items.Type == gjson.False {
				jsonStr = appendHint(jsonStr, path, "No additional items allowed")
			}
			continue
		}
		if items.Type == gjson.False {
			jsonStr = appendHint(jsonStr, path, "No items allowed")
		}
		if items.Exists() || options.addMissingArrayItems {
			fallback := `{}`
			if options.addMissingArrayItems {
				fallback = `{"type":"string"}`
			}
			jsonStr = setRawAt(jsonStr, itemPath, fallback)
		}
	}
	return jsonStr
}

func legacyTupleItems(tuple []gjson.Result, strict bool) string {
	var raw []json.RawMessage
	var candidates []gjson.Result
	seen := make(map[string]struct{}, len(tuple))
	nullable := false
	for _, candidate := range tuple {
		if !candidate.IsObject() {
			continue
		}
		if candidate.Get("type").String() == "null" {
			nullable = true
			continue
		}
		if _, exists := seen[candidate.Raw]; !exists {
			seen[candidate.Raw] = struct{}{}
			candidates = append(candidates, candidate)
			raw = append(raw, json.RawMessage(candidate.Raw))
		}
	}
	projected := `{}`
	switch {
	case len(candidates) == 0 && !nullable:
		return ""
	case len(candidates) > 1 && !strict:
		branches, _ := marshalJSONNoHTMLEscape(raw)
		projected = `{"anyOf":` + string(branches) + `}`
	case len(candidates) > 0:
		best, types := selectBest(candidates)
		projected = candidates[best].Raw
		if len(types) > 1 {
			projected = appendHintRaw(projected, "Accepts: "+strings.Join(types, " | "))
		}
	}
	if nullable {
		projected, _ = sjson.Set(projected, "nullable", true)
	}
	return projected
}

// sanitizeObjectProperties keeps properties on object nodes accepted by Gemini's schema validator.
func sanitizeObjectProperties(jsonStr string) string {
	paths := findPaths(jsonStr, "properties")
	sortByDepth(paths)
	for _, path := range paths {
		parent := trimSuffix(path, ".properties")
		if isPropertyDefinition(parent) || !gjson.Get(jsonStr, path).IsObject() {
			continue
		}
		typePath := joinPath(parent, "type")
		if !strings.EqualFold(gjson.Get(jsonStr, typePath).String(), "object") {
			updated, _ := sjson.SetBytes([]byte(jsonStr), typePath, "object")
			jsonStr = string(updated)
		}
	}
	return jsonStr
}

// removeKeywords removes all occurrences of specified keywords from the JSON schema.
func removeKeywords(jsonStr string, keywords []string) string {
	deletePaths := make([]string, 0)
	pathsByField := findPathsByFields(jsonStr, keywords)
	for _, key := range keywords {
		for _, p := range pathsByField[key] {
			if isPropertyDefinition(trimSuffix(p, "."+key)) {
				continue
			}
			deletePaths = append(deletePaths, p)
		}
	}
	sortByDepth(deletePaths)
	for _, p := range deletePaths {
		jsonStr, _ = sjson.Delete(jsonStr, p)
	}
	return jsonStr
}

// removePlaceholderFields removes the marked reason field generated for an empty tool schema.
func removePlaceholderFields(jsonStr string) string {
	root, path := schemaRoot(jsonStr)
	walkSchema(
		root, path, func(node gjson.Result, path string) {
			props := node.Get("properties")
			reason := props.Get("reason")
			if reason.Get("description").String() == placeholderReasonDescription &&
				reason.Get("type").String() == "string" && len(reason.Map()) == 2 && len(props.Map()) == 1 {
				jsonStr, _ = sjson.Delete(jsonStr, joinPath(path, "properties.reason"))
			}
		},
	)
	return jsonStr
}

// normalizeMalformedSchemaObjects repairs malformed schema shapes emitted by
// tool providers while leaving complete API request documents untouched.
func normalizeMalformedSchemaObjects(jsonStr string, options jsonSchemaCleanOptions) string {
	trimmed := strings.TrimSpace(jsonStr)
	if trimmed == "" || trimmed == "null" {
		return emptyClaudeToolInputSchema
	}

	root, ok := decodeSchemaJSON(trimmed)
	if !ok {
		return jsonStr
	}
	if rootBool, ok := root.(bool); ok && rootBool {
		return "{}"
	}
	rootMap, rootWasStringified := schemaMapFromValue(root)
	if rootMap == nil || isAPIRequestDocument(rootMap) {
		return jsonStr
	}

	if options.preserveStandardConstraints {
		if rootWasStringified {
			trimmed = root.(string)
		}
		if wrapped, ok := rootMap["schema"].(string); ok && len(rootMap) == 1 {
			trimmed = wrapped
		}
		parsed, path := schemaRoot(trimmed)
		walkSchema(
			parsed, path, func(node gjson.Result, _ string) {
				if node.Get("$ref").Exists() || node.Get("allOf").IsArray() {
					options.addMissingArrayItems = false
					options.addPlaceholder = false
				}
			},
		)
	}
	if len(rootMap) == 1 {
		if inner, innerWasStringified := schemaMapFromValue(rootMap["schema"]); inner != nil {
			repairedInner, modified := repairSchemaNode(inner, options, true)
			if !modified && !innerWasStringified && !rootWasStringified {
				return jsonStr
			}
			out, err := marshalJSONNoHTMLEscape(map[string]any{"schema": repairedInner})
			if err != nil {
				return jsonStr
			}
			return string(out)
		} else if inner, ok := rootMap["schema"].(bool); ok && inner {
			out, err := marshalJSONNoHTMLEscape(map[string]any{"schema": map[string]any{}})
			if err != nil {
				return jsonStr
			}
			return string(out)
		}
	}

	repaired, modified := repairSchemaNode(rootMap, options, false)
	if !modified && !rootWasStringified {
		return jsonStr
	}
	out, err := marshalJSONNoHTMLEscape(repaired)
	if err != nil {
		return jsonStr
	}
	return string(out)
}

func decodeSchemaJSON(raw string) (any, bool) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return value, true
}

func schemaMapFromValue(value any) (map[string]any, bool) {
	switch typed := value.(type) {
	case map[string]any:
		return typed, false
	case string:
		decoded, ok := decodeSchemaJSON(strings.TrimSpace(typed))
		if !ok {
			return nil, false
		}
		if schema, ok := decoded.(map[string]any); ok {
			return schema, true
		}
	}
	return nil, false
}

func marshalJSONNoHTMLEscape(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte{'\n'}), nil
}

func isKnownSchemaKeywordOrExtension(key string) bool {
	if strings.HasPrefix(key, "x-") {
		return true
	}
	switch key {
	case "properties", "patternProperties", "additionalProperties", "items", "prefixItems",
		"anyOf", "oneOf", "allOf", "$ref", "$dynamicRef", "title", "description",
		"$defs", "definitions", "dependentSchemas", "dependentRequired", "dependencies",
		"if", "then", "else", "not", "contains", "propertyNames",
		"unevaluatedProperties", "unevaluatedItems", "contentSchema", "additionalItems",
		"default", "const", "example", "examples", "discriminator", "xml", "externalDocs",
		"enumDescriptions", "enumTitles":
		return true
	default:
		return false
	}
}

func isNonObjectDeclaredType(value any) bool {
	switch typed := value.(type) {
	case string:
		return typed != "" && !strings.EqualFold(typed, "object")
	case []any:
		for _, item := range typed {
			if itemType, ok := item.(string); ok && strings.EqualFold(itemType, "object") {
				return false
			}
		}
		return len(typed) > 0
	default:
		return false
	}
}

func isArrayDeclaredType(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.EqualFold(typed, "array")
	case []any:
		for _, item := range typed {
			if itemType, ok := item.(string); ok && strings.EqualFold(itemType, "array") {
				return true
			}
		}
	}
	return false
}

func isAPIRequestDocument(value map[string]any) bool {
	for _, key := range []string{"tools", "contents", "messages", "functionDeclarations", "function_declarations"} {
		if _, ok := value[key].([]any); ok {
			return true
		}
	}
	if request, ok := value["request"].(map[string]any); ok {
		return isAPIRequestDocument(request)
	}
	return false
}

var protoSchemaCountKeywords = [...]string{
	"minLength", "maxLength", "minItems", "maxItems", "minProperties", "maxProperties",
}

// NormalizeGeminiSchemaFields converts scalar fields on a single schema node.
// Only protobuf schema fields define numeric type codes.
func NormalizeGeminiSchemaFields(node map[string]any, proto bool) (changed bool) {
	types := [...]string{"", "string", "number", "integer", "boolean", "array", "object", "null"}
	switch kind := node["type"].(type) {
	case string:
		if lower := strings.ToLower(kind); lower != kind && slices.Contains(types[1:], lower) {
			node["type"] = lower
			changed = true
		}
	case json.Number:
		if index, err := strconv.Atoi(string(kind)); proto && err == nil && index > 0 && index < len(types) {
			node["type"] = types[index]
			changed = true
		}
	}
	for _, keyword := range protoSchemaCountKeywords {
		if raw, ok := node[keyword].(string); ok {
			if count, err := strconv.ParseInt(raw, 10, 64); err == nil && count >= 0 && strconv.FormatInt(
				count, 10,
			) == raw {
				node[keyword] = json.Number(raw)
				changed = true
			}
		}
	}
	return changed
}

func repairSchemaNode(node map[string]any, options jsonSchemaCleanOptions, nested bool) (map[string]any, bool) {
	if node == nil {
		return nil, false
	}

	clone := make(map[string]any, len(node))
	maps.Copy(clone, node)
	modified := false
	if options.preserveStandardConstraints {
		for key := range clone {
			remove := strings.HasPrefix(key, "x-")
			switch key {
			case "$schema", "$id", "id", "$comment", "encrypted", "prefill", "deprecated",
				"enumDescriptions", "enumTitles", "propertyNames", "patternProperties":
				remove = true
			case "title":
				remove = options.removeGeminiMetadata
			}
			if remove {
				delete(clone, key)
				modified = true
			}
		}
		if nullable, ok := clone["nullable"].(bool); ok {
			delete(clone, "nullable")
			modified = true
			if nullable {
				switch declared := clone["type"].(type) {
				case string:
					if declared != "null" {
						clone["type"] = []any{declared, "null"}
					}
				case []any:
					if !slices.Contains(declared, "null") {
						clone["type"] = append(slices.Clone(declared), "null")
					}
				}
			}
		}
	} else {
		modified = NormalizeGeminiSchemaFields(clone, true)
	}

	if required, ok := clone["required"].([]any); ok {
		seen := make(map[string]bool, len(required))
		names := make([]string, 0, len(required))
		for _, item := range required {
			if name, ok := item.(string); ok && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
		if len(names) != len(required) {
			clone["required"] = names
			modified = true
		}
	}

	if !isNonObjectDeclaredType(clone["type"]) {
		bareProperties := make(map[string]any)
		for key, value := range clone {
			if isKnownSchemaKeywordOrExtension(key) {
				continue
			}
			if child, ok := value.(map[string]any); ok {
				bareProperties[key] = child
			}
		}
		if len(bareProperties) > 0 {
			repairedProperties, promotedRequired, _ := repairPropertyMap(bareProperties, options)
			for key := range bareProperties {
				delete(clone, key)
			}
			if existing, ok := clone["properties"].(map[string]any); ok {
				merged := make(map[string]any, len(existing)+len(repairedProperties))
				maps.Copy(merged, existing)
				maps.Copy(merged, repairedProperties)
				clone["properties"] = merged
			} else {
				clone["properties"] = repairedProperties
				if _, hasType := clone["type"]; !hasType {
					clone["type"] = "object"
				}
			}
			if len(promotedRequired) > 0 {
				clone["required"] = mergeStringSlices(extractStringArray(clone["required"]), promotedRequired)
			}
			modified = true
		}
	}

	if properties, ok := clone["properties"].(map[string]any); ok {
		repairedProperties, promotedRequired, propertiesModified := repairPropertyMap(
			properties,
			options,
		)
		if propertiesModified {
			clone["properties"] = repairedProperties
			modified = true
		}
		if len(promotedRequired) > 0 {
			clone["required"] = mergeStringSlices(extractStringArray(clone["required"]), promotedRequired)
			modified = true
		}
	}

	if _, hasItems := clone["items"]; options.preserveStandardConstraints && options.addMissingArrayItems &&
		hasItems && !isArrayDeclaredType(clone["type"]) {
		if clone["type"] == nil || clone["type"] == "" {
			clone["type"] = "array"
		} else {
			delete(clone, "items")
		}
		modified = true
	}

	if items, stringified := schemaMapFromValue(clone["items"]); items != nil {
		repairedItems, itemsModified := repairSchemaNode(items, options, true)
		if itemsModified || stringified {
			clone["items"] = repairedItems
			modified = true
		}
	} else if itemsList, ok := clone["items"].([]any); ok {
		repairedList, listModified := repairSchemaList(itemsList, options)
		if listModified {
			clone["items"] = repairedList
			modified = true
		}
	} else if itemsBool, ok := clone["items"].(bool); ok && itemsBool {
		clone["items"] = map[string]any{}
		modified = true
	}

	if additionalProperties, stringified := schemaMapFromValue(clone["additionalProperties"]); additionalProperties !=
		nil {
		repaired, childModified := repairSchemaNode(additionalProperties, options, true)
		if childModified || stringified {
			clone["additionalProperties"] = repaired
			modified = true
		}
	}
	if patternProperties, ok := clone["patternProperties"].(map[string]any); ok {
		repaired, _, childModified := repairPropertyMap(patternProperties, options)
		if childModified {
			clone["patternProperties"] = repaired
			modified = true
		}
	}

	for _, key := range []string{
		"if", "then", "else", "not", "contains", "propertyNames", "unevaluatedProperties",
		"unevaluatedItems", "contentSchema", "additionalItems",
	} {
		if child, stringified := schemaMapFromValue(clone[key]); child != nil {
			repaired, childModified := repairSchemaNode(child, options, true)
			if childModified || stringified {
				clone[key] = repaired
				modified = true
			}
		} else if childBool, ok := clone[key].(bool); ok && childBool {
			clone[key] = map[string]any{}
			modified = true
		}
	}
	for _, key := range []string{"anyOf", "any_of", "oneOf", "allOf", "prefixItems"} {
		if list, ok := clone[key].([]any); ok {
			repaired, listModified := repairSchemaList(list, options)
			if listModified {
				clone[key] = repaired
				modified = true
			}
		}
	}
	for _, key := range []string{"$defs", "definitions", "dependentSchemas", "dependencies"} {
		definitions, ok := clone[key].(map[string]any)
		if !ok {
			continue
		}
		repairedDefinitions := make(map[string]any, len(definitions))
		definitionsModified := false
		for name, value := range definitions {
			if child, stringified := schemaMapFromValue(value); child != nil {
				repaired, childModified := repairSchemaNode(child, options, true)
				repairedDefinitions[name] = repaired
				definitionsModified = definitionsModified || childModified || stringified
				continue
			}
			if enabled, ok := value.(bool); ok && enabled {
				repairedDefinitions[name] = map[string]any{}
				definitionsModified = true
				modified = true
			} else {
				repairedDefinitions[name] = value
			}
		}
		if definitionsModified {
			clone[key] = repairedDefinitions
			modified = true
		}
	}
	// const 和 enum 中的对象是数据，占位字段只添加到开放的 schema 节点
	kind, _ := clone["type"].(string)
	closed, hasClosure := clone["additionalProperties"].(bool)
	if options.preserveStandardConstraints && options.addPlaceholder && strings.EqualFold(kind, "object") &&
		(!hasClosure || closed) {
		properties, _ := clone["properties"].(map[string]any)
		if len(properties) == 0 && len(extractStringArray(clone["required"])) == 0 {
			clone["properties"] = map[string]any{
				"reason": map[string]any{"type": "string", "description": placeholderReasonDescription},
			}
			clone["required"] = []string{"reason"}
			modified = true
		} else if _, exists := properties["_"]; !exists && nested && len(extractStringArray(clone["required"])) == 0 {
			properties = maps.Clone(properties)
			properties["_"] = map[string]any{"type": "boolean"}
			clone["properties"] = properties
			clone["required"] = []string{"_"}
			modified = true
		}
	}
	return clone, modified
}

func repairSchemaList(list []any, options jsonSchemaCleanOptions) ([]any, bool) {
	repaired := make([]any, 0, len(list))
	modified := false
	for _, value := range list {
		if child, stringified := schemaMapFromValue(value); child != nil {
			repairedChild, childModified := repairSchemaNode(child, options, true)
			repaired = append(repaired, repairedChild)
			modified = modified || childModified || stringified
			continue
		}
		if enabled, ok := value.(bool); ok && enabled {
			repaired = append(repaired, map[string]any{})
			modified = true
		} else {
			repaired = append(repaired, value)
		}
	}
	return repaired, modified
}

func repairPropertyMap(
	properties map[string]any,
	options jsonSchemaCleanOptions,
) (map[string]any, []string, bool) {
	repaired := make(map[string]any, len(properties))
	promotedRequired := make([]string, 0)
	modified := false
	for name, value := range properties {
		if enabled, ok := value.(bool); ok && enabled {
			repaired[name] = map[string]any{}
			modified = true
			continue
		}
		child, stringified := schemaMapFromValue(value)
		if child == nil {
			repaired[name] = value
			continue
		}
		childClone := make(map[string]any, len(child))
		maps.Copy(childClone, child)
		if required, ok := childClone["required"].(bool); ok {
			delete(childClone, "required")
			modified = true
			if required {
				promotedRequired = append(promotedRequired, name)
			}
		}
		repairedChild, childModified := repairSchemaNode(childClone, options, true)
		repaired[name] = repairedChild
		modified = modified || childModified || stringified
	}
	sort.Strings(promotedRequired)
	return repaired, promotedRequired, modified
}

func extractStringArray(value any) []string {
	items, ok := value.([]any)
	if !ok {
		if stringsValue, ok := value.([]string); ok {
			return stringsValue
		}
		return nil
	}
	result := make([]string, 0, len(items))
	for _, item := range items {
		if stringValue, ok := item.(string); ok {
			result = append(result, stringValue)
		}
	}
	return result
}

func mergeStringSlices(existing, additional []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(additional))
	merged := make([]string, 0, len(existing)+len(additional))
	for _, values := range [][]string{existing, additional} {
		for _, value := range values {
			if value == "" {
				continue
			}
			if _, exists := seen[value]; exists {
				continue
			}
			seen[value] = struct{}{}
			merged = append(merged, value)
		}
	}
	return merged
}

const (
	maxLegacyRefBytes = 256 * 1024
	maxLegacyRefDepth = 64
)

// convertRefsToHints expands local references in legacy schemas within a shared copy budget.
func convertRefsToHints(jsonStr string) string {
	if !strings.Contains(jsonStr, `"$ref"`) && !strings.Contains(jsonStr, `\u`) {
		return jsonStr
	}
	root, path := schemaRoot(jsonStr)
	active := make(map[string]bool)
	targets := make(map[string]gjson.Result)
	remaining := maxLegacyRefBytes
	var visit func(gjson.Result) string
	visit = func(node gjson.Result) string {
		if !node.IsObject() {
			return node.Raw
		}
		out := node.Raw
		forEachSchemaChild(
			node, func(child gjson.Result, relative string) {
				if strings.HasPrefix(relative, "$defs.") || strings.HasPrefix(relative, "definitions.") {
					return // Definitions are visited on demand and removed from the wire schema.
				}
				if next := visit(child); next != child.Raw {
					out = setRawAt(out, relative, next)
				}
			},
		)
		if ref := node.Get("$ref"); ref.Type == gjson.String {
			refValue := ref.String()
			out, _ = sjson.Delete(out, "$ref")
			target, known := targets[refValue]
			if !known {
				target = resolveLegacySchemaPointer(root, refValue)
				targets[refValue] = target
			}
			switch {
			case target.IsObject() &&
				!active[refValue] && len(active) < maxLegacyRefDepth && len(target.Raw) <= remaining:
				remaining -= len(target.Raw)
				active[refValue] = true
				out = mergeLegacySchema(out, gjson.Parse(visit(target)))
				delete(active, refValue)
			case target.Type == gjson.True:
				// A true schema imposes no additional constraints.
			default:
				if !gjson.Get(out, "type").Exists() && !gjson.Get(out, "properties").Exists() && !gjson.Get(
					out, "items",
				).Exists() {
					if kind := target.Get("type"); kind.Type == gjson.String {
						out = setRawAt(out, "type", kind.Raw)
					} else {
						out, _ = sjson.Set(out, "type", "object")
					}
				}
			}
			out = appendHintRaw(out, "See: "+refValue[strings.LastIndex(refValue, "/")+1:])
		}
		return out
	}
	if cleaned := visit(root); cleaned != root.Raw {
		return setRawAt(jsonStr, path, cleaned)
	}
	return jsonStr
}

func resolveLegacySchemaPointer(root gjson.Result, ref string) gjson.Result {
	fragment, local := strings.CutPrefix(ref, "#")
	if !local || fragment == "" {
		if local {
			return root
		}
		return gjson.Result{}
	}
	pointer, err := url.PathUnescape(fragment)
	if err != nil || !strings.HasPrefix(pointer, "/") {
		return gjson.Result{}
	}
	for part := range strings.SplitSeq(pointer[1:], "/") {
		key := strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		switch {
		case root.IsObject():
			root = root.Map()[key]
		case root.IsArray():
			index, err := strconv.Atoi(key)
			if err != nil || index < 0 || strconv.Itoa(index) != key {
				return gjson.Result{}
			}
			root = root.Get(key)
		default:
			return gjson.Result{}
		}
	}
	return root
}

func convertConstToEnum(jsonStr string) string {
	for _, p := range findPaths(jsonStr, "const") {
		val := gjson.Get(jsonStr, p)
		if !val.Exists() {
			continue
		}
		enumPath := joinPath(trimSuffix(p, ".const"), "enum")
		if !gjson.Get(jsonStr, enumPath).Exists() {
			jsonStr = setRawAt(jsonStr, enumPath, "["+val.Raw+"]")
		}
	}
	return jsonStr
}

// convertEnumValuesToStrings 按 Proto Schema 格式编码枚举，保留显式类型
// 未声明类型的工具枚举使用 string
func convertEnumValuesToStrings(jsonStr string, inferStringType bool) string {
	for _, p := range findPaths(jsonStr, "enum") {
		arr := gjson.Get(jsonStr, p)
		if !arr.IsArray() {
			continue
		}

		items := arr.Array()
		if len(items) == 0 {
			continue
		}
		parentPath := trimSuffix(p, ".enum")
		var empty, nullable bool
		stringVals := make([]string, 0, len(items))
		for _, item := range items {
			if item.Type == gjson.Null {
				nullable = true
				continue
			}
			value := item.String()
			if item.Type == gjson.Number {
				value = item.Raw
			}
			if strings.TrimSpace(value) == "" {
				empty = true
				continue
			}
			stringVals = append(stringVals, value)
		}
		if typePath := joinPath(parentPath, "type"); inferStringType && !gjson.Get(jsonStr, typePath).Exists() &&
			(len(stringVals) > 0 || empty) {
			jsonStr, _ = sjson.Set(jsonStr, typePath, "string")
		}
		if len(stringVals) == 0 {
			jsonStr, _ = sjson.Delete(jsonStr, p)
		} else {
			jsonStr, _ = sjson.Set(jsonStr, p, stringVals)
		}
		if empty {
			hint := `Empty string "" allowed`
			if len(stringVals) == 0 {
				hint = `Allowed: ""`
			}
			jsonStr = appendHint(jsonStr, parentPath, hint)
		}
		if nullable {
			jsonStr, _ = sjson.Set(jsonStr, joinPath(parentPath, "nullable"), true)
			jsonStr = appendHint(jsonStr, parentPath, "(nullable)")
		}
	}
	return jsonStr
}

func addEnumHints(jsonStr string) string {
	for _, p := range findPaths(jsonStr, "enum") {
		arr := gjson.Get(jsonStr, p)
		if !arr.IsArray() {
			continue
		}
		items := arr.Array()
		if len(items) <= 1 || len(items) > 10 {
			continue
		}

		var vals []string
		for _, item := range items {
			vals = append(vals, item.String())
		}
		jsonStr = appendHint(jsonStr, trimSuffix(p, ".enum"), "Allowed: "+strings.Join(vals, ", "))
	}
	return jsonStr
}

func addAdditionalPropertiesHints(jsonStr string) string {
	for _, p := range findPaths(jsonStr, "additionalProperties") {
		if gjson.Get(jsonStr, p).Type == gjson.False {
			jsonStr = appendHint(jsonStr, trimSuffix(p, ".additionalProperties"), "No extra properties allowed")
		}
	}
	return jsonStr
}

var unsupportedConstraints = []string{
	"minLength", "maxLength", "exclusiveMinimum", "exclusiveMaximum",
	"pattern", "minItems", "maxItems", "uniqueItems", "contains", "format",
	"default", "examples", // Claude rejects these in VALIDATED mode
}

func legacyConstraintKeywords(options jsonSchemaCleanOptions) []string {
	keywords := slices.Clone(unsupportedConstraints)
	if options.preserveProtoCounts {
		keywords = slices.DeleteFunc(
			keywords, func(keyword string) bool {
				return slices.Contains(protoSchemaCountKeywords[:], keyword)
			},
		)
	}
	return keywords
}

func moveConstraintsToDescription(jsonStr string, options jsonSchemaCleanOptions) string {
	keywords := legacyConstraintKeywords(options)
	pathsByField := findPathsByFields(jsonStr, keywords)
	for _, key := range keywords {
		for _, p := range pathsByField[key] {
			val := gjson.Get(jsonStr, p)
			if !val.Exists() {
				continue
			}
			parentPath := trimSuffix(p, "."+key)
			if isPropertyDefinition(parentPath) {
				continue
			}
			value := val.Raw
			if val.Type == gjson.String {
				value = val.String()
			}
			jsonStr = appendHint(jsonStr, parentPath, fmt.Sprintf("%s: %s", key, value))
		}
	}
	return jsonStr
}

func mergeConditionals(jsonStr string) string {
	pathsByField := findPathsByFields(jsonStr, []string{"then", "else"})
	paths := make([]string, 0, len(pathsByField["then"])+len(pathsByField["else"]))
	for _, key := range []string{"then", "else"} {
		for _, path := range pathsByField[key] {
			if !isPropertyDefinition(trimSuffix(path, "."+key)) {
				paths = append(paths, path)
			}
		}
	}
	sortByDepth(paths)

	for _, path := range paths {
		properties := gjson.Get(jsonStr, joinPath(path, "properties"))
		if !properties.IsObject() {
			continue
		}
		var parentPath string
		switch {
		case path == "then" || path == "else":
			parentPath = ""
		case strings.HasSuffix(path, ".then"):
			parentPath = trimSuffix(path, ".then")
		case strings.HasSuffix(path, ".else"):
			parentPath = trimSuffix(path, ".else")
		default:
			continue
		}
		properties.ForEach(
			func(key, value gjson.Result) bool {
				destination := joinPath(parentPath, "properties."+escapeGJSONPathKey(key.String()))
				if !gjson.Get(jsonStr, destination).Exists() {
					updated, _ := sjson.SetRawBytes([]byte(jsonStr), destination, []byte(value.Raw))
					jsonStr = string(updated)
				}
				return true
			},
		)
	}
	return jsonStr
}

// mergeObjectUnions retains an existing object schema and projects only missing
// branch properties into it. Alternative required lists are intentionally not
// promoted because no branch is unconditionally required.
func mergeObjectUnions(jsonStr string, flattenAll bool) string {
	for _, key := range []string{"anyOf", "oneOf"} {
		paths := findPaths(jsonStr, key)
		sortByDepth(paths)
		for _, path := range paths {
			parentPath := trimSuffix(path, "."+key)
			if isPropertyDefinition(parentPath) {
				continue
			}
			parent := schemaAt(jsonStr, parentPath)
			if !parent.Get("properties").IsObject() {
				continue
			}
			union := parent.Get(key)
			if !union.IsArray() {
				continue
			}
			branches := union.Array()
			if len(branches) == 0 {
				continue
			}
			hasNull, requiredOnly := false, true
			for _, branch := range branches {
				requiredOnly = requiredOnly && branch.Get("required").IsArray() && len(branch.Map()) == 1
			}
			if !flattenAll && !requiredOnly && parent.Get("additionalProperties").Type == gjson.False {
				continue
			}
			for _, branch := range branches {
				if schemaNullOnly(branch.Get("type")) {
					hasNull = true
				}
				properties := branch.Get("properties")
				if !properties.IsObject() {
					continue
				}
				properties.ForEach(
					func(propertyName, propertySchema gjson.Result) bool {
						destination := joinPath(
							parentPath,
							"properties."+escapeGJSONPathKey(propertyName.String()),
						)
						if !gjson.Get(jsonStr, destination).Exists() {
							updated, _ := sjson.SetRawBytes(
								[]byte(jsonStr),
								destination,
								[]byte(propertySchema.Raw),
							)
							jsonStr = string(updated)
						}
						return true
					},
				)
			}
			if flattenAll || requiredOnly {
				if hasNull {
					jsonStr, _ = sjson.Set(jsonStr, joinPath(parentPath, "nullable"), true)
				}
				jsonStr, _ = sjson.Delete(jsonStr, path)
			}
		}
	}
	return jsonStr
}

func mergeAllOf(jsonStr string) string {
	paths := findPaths(jsonStr, "allOf")
	sortByDepth(paths)
	for _, path := range paths {
		parentPath := trimSuffix(path, ".allOf")
		parent := schemaAt(jsonStr, parentPath)
		if branches := parent.Get("allOf"); branches.IsArray() {
			projected, _ := sjson.Delete(parent.Raw, "allOf")
			for _, branch := range branches.Array() {
				projected = mergeLegacySchema(projected, branch)
			}
			jsonStr = setRawAt(jsonStr, parentPath, projected)
		}
	}
	return jsonStr
}

// mergeLegacySchema combines fields representable by the old Schema carrier.
// A conflicting scalar assertion keeps the explicit local value.
func mergeLegacySchema(out string, incoming gjson.Result) string {
	if !incoming.IsObject() {
		return out
	}
	incoming.ForEach(
		func(key, value gjson.Result) bool {
			field := key.String()
			if field == "$defs" || field == "definitions" {
				return true
			}
			path := escapeGJSONPathKey(field)
			current := gjson.Get(out, path)
			switch {
			case !current.Exists():
				out = setRawAt(out, path, value.Raw)
			case field == "required" && current.IsArray() && value.IsArray():
				out, _ = sjson.Set(out, path, mergeStringSlices(getStrings(out, path), getStrings(incoming.Raw, path)))
			case field == "properties" && current.IsObject() && value.IsObject():
				properties := make(map[string]json.RawMessage)
				current.ForEach(
					func(name, property gjson.Result) bool {
						properties[name.String()] = json.RawMessage(property.Raw)
						return true
					},
				)
				value.ForEach(
					func(name, property gjson.Result) bool {
						key := name.String()
						if previous, exists := properties[key]; !exists {
							properties[key] = json.RawMessage(property.Raw)
						} else if gjson.ParseBytes(previous).IsObject() && property.IsObject() {
							properties[key] = json.RawMessage(mergeLegacySchema(string(previous), property))
						}
						return true
					},
				)
				if encoded, err := marshalJSONNoHTMLEscape(properties); err == nil {
					out = setRawAt(out, path, string(encoded))
				}
			case field == "items" && current.IsObject() && value.IsObject():
				out = setRawAt(out, path, mergeLegacySchema(current.Raw, value))
			case field == "allOf" && current.IsArray() && value.IsArray():
				var parts []json.RawMessage
				for _, list := range []gjson.Result{current, value} {
					for _, item := range list.Array() {
						parts = append(parts, json.RawMessage(item.Raw))
					}
				}
				if encoded, err := marshalJSONNoHTMLEscape(parts); err == nil && len(parts) > 0 {
					out = setRawAt(out, path, string(encoded))
				}
			case field == "additionalProperties" && value.Type == gjson.False:
				out = setRawAt(out, path, value.Raw)
			}
			return true
		},
	)
	return out
}

func flattenAnyOfOneOf(jsonStr string, options jsonSchemaCleanOptions) string {
	flattenAll := options.flattenUnions
	for _, key := range []string{"anyOf", "oneOf"} {
		paths := findPaths(jsonStr, key)
		sortByDepth(paths)

		for _, p := range paths {
			arr := gjson.Get(jsonStr, p)
			if !arr.IsArray() || len(arr.Array()) == 0 {
				continue
			}

			parentPath := trimSuffix(p, "."+key)
			parent := schemaAt(jsonStr, parentPath)
			parentDesc := parent.Get("description").String()
			projectOneOf := options.projectOneOf && key == "oneOf"
			if projectOneOf && parent.Get("anyOf").IsArray() {
				jsonStr = appendHint(jsonStr, parentPath, "oneOf: "+arr.Raw)
				jsonStr, _ = sjson.Delete(jsonStr, p)
				continue
			}

			items := arr.Array()
			if flattenAll {
				items = slices.DeleteFunc(items, func(item gjson.Result) bool { return !item.IsObject() })
				if len(items) == 0 {
					continue
				}
			}
			hasNull, nonNullCount, nonNullIndex := false, 0, -1
			for index, item := range items {
				if schemaNullOnly(item.Get("type")) {
					hasNull = true
				} else {
					nonNullCount++
					nonNullIndex = index
				}
			}
			if !flattenAll && (key == "oneOf" && len(items) != 2 || !hasNull || nonNullCount != 1 ||
				items[nonNullIndex].Get("type").Type != gjson.String || items[nonNullIndex].Get("nullable").Bool()) {
				if projectOneOf {
					jsonStr = setRawAt(jsonStr, joinPath(parentPath, "anyOf"), arr.Raw)
					jsonStr, _ = sjson.Delete(jsonStr, p)
				}
				continue
			}
			bestIdx, allTypes := selectBest(items)
			if !flattenAll {
				bestIdx = nonNullIndex
			}
			selected := items[bestIdx].Raw
			projected, _ := sjson.Delete(parent.Raw, key)
			if parentDesc != "" {
				selected = mergeDescriptionRaw(selected, parentDesc)
				projected, _ = sjson.Delete(projected, "description")
			}
			projected = mergeLegacySchema(projected, gjson.Parse(selected))
			if hasNull {
				projected, _ = sjson.Set(projected, "nullable", true)
			}
			if len(allTypes) > 1 {
				projected = appendHintRaw(projected, "Accepts: "+strings.Join(allTypes, " | "))
			}
			jsonStr = setRawAt(jsonStr, parentPath, projected)
		}
	}
	return jsonStr
}

func schemaNullOnly(kind gjson.Result) bool {
	if kind.IsArray() {
		if kind.Get("#").Int() == 0 {
			return false
		}
		for _, item := range kind.Array() {
			if item.Str != "null" {
				return false
			}
		}
		return true
	}
	return kind.Str == "null"
}

func selectBest(items []gjson.Result) (bestIdx int, types []string) {
	bestScore := -1
	for i, item := range items {
		var kinds []string
		for _, kind := range item.Get("type").Array() {
			if kind.Str != "" {
				kinds = append(kinds, kind.Str)
			}
		}
		if len(kinds) == 0 {
			switch {
			case item.Get("properties").IsObject():
				kinds = []string{"object"}
			case item.Get("items").Exists():
				kinds = []string{"array"}
			default:
				kinds = []string{"null"}
			}
		}
		types = mergeStringSlices(types, kinds)
		projected := projectedSchemaType(kinds, item)
		score := 1
		switch projected {
		case "object":
			score = 3
		case "array":
			score = 2
		case "null":
			score = 0
		}
		if score > bestScore {
			bestScore, bestIdx = score, i
		}
	}
	return
}

func projectedSchemaType(kinds []string, node gjson.Result) string {
	if slices.Contains(kinds, "array") && (node.Get("items").Exists() || node.Get("prefixItems").Exists()) {
		return "array"
	}
	if slices.Contains(kinds, "object") && node.Get("properties").IsObject() {
		return "object"
	}
	for _, kind := range kinds {
		if kind != "null" {
			return kind
		}
	}
	return "null"
}

func flattenTypeArrays(jsonStr string) string {
	paths := findPaths(jsonStr, "type")
	sortByDepth(paths)

	for _, p := range paths {
		res := gjson.Get(jsonStr, p)
		if !res.IsArray() || len(res.Array()) == 0 {
			continue
		}

		hasNull := false
		var nonNullTypes []string
		for _, item := range res.Array() {
			s := item.String()
			if s == "null" {
				hasNull = true
			} else if s != "" {
				nonNullTypes = append(nonNullTypes, s)
			}
		}

		parentPath := trimSuffix(p, ".type")
		firstType := projectedSchemaType(nonNullTypes, schemaAt(jsonStr, parentPath))
		if !hasNull && len(nonNullTypes) == 0 {
			firstType = "string"
		}

		updated, _ := sjson.SetBytes([]byte(jsonStr), p, firstType)
		jsonStr = string(updated)
		if firstType != "array" && gjson.Get(jsonStr, joinPath(parentPath, "items")).Exists() {
			jsonStr, _ = sjson.Delete(jsonStr, joinPath(parentPath, "items"))
		}
		if len(nonNullTypes) > 1 {
			hint := "Accepts: " + strings.Join(nonNullTypes, " | ")
			jsonStr = appendHint(jsonStr, parentPath, hint)
		}

		if hasNull {
			updated, _ := sjson.SetBytes([]byte(jsonStr), joinPath(parentPath, "nullable"), true)
			jsonStr = string(updated)
			jsonStr = appendHint(jsonStr, parentPath, "(nullable)")
		}
	}

	return jsonStr
}

func removeUnsupportedKeywords(jsonStr string, options jsonSchemaCleanOptions) string {
	keywords := append(
		legacyConstraintKeywords(options),
		"$schema", "$defs", "definitions", "const", "$ref", "$id", "id", "additionalProperties",
		"$anchor", "$vocabulary", "$dynamicRef", "$dynamicAnchor",
		"propertyNames", "patternProperties", "additionalItems", "prefixItems", "unevaluatedProperties",
		"unevaluatedItems",
		"dependentRequired", "dependentSchemas", "dependencies", "contentSchema", "contentMediaType", "contentEncoding",
		"if", "then", "else",
		"$comment", "enumDescriptions", "enumTitles", "prefill", "encrypted",
		"deprecated", "discriminator", "readOnly", "writeOnly",
	)

	deletePaths := make([]string, 0)
	pathsByField := findPathsByFields(jsonStr, keywords)
	for _, key := range keywords {
		for _, p := range pathsByField[key] {
			if isPropertyDefinition(trimSuffix(p, "."+key)) {
				continue
			}
			if key == "additionalProperties" && gjson.Get(jsonStr, p).Type == gjson.False {
				continue
			}
			deletePaths = append(deletePaths, p)
		}
	}
	sortByDepth(deletePaths)
	for _, p := range deletePaths {
		jsonStr, _ = sjson.Delete(jsonStr, p)
	}
	// Remove x-* extension fields (e.g., x-google-enum-descriptions) that are not supported by Gemini API
	jsonStr = removeExtensionFields(jsonStr)
	return jsonStr
}

// removeExtensionFields removes all x-* extension fields from the JSON schema.
// These are OpenAPI/JSON Schema extension fields that Google APIs don't recognize.
func removeExtensionFields(jsonStr string) string {
	root, path := schemaRoot(jsonStr)
	walkSchema(
		root, path, func(node gjson.Result, path string) {
			node.ForEach(
				func(key, _ gjson.Result) bool {
					if name := key.String(); strings.HasPrefix(name, "x-") {
						jsonStr, _ = sjson.Delete(jsonStr, joinPath(path, escapeGJSONPathKey(name)))
					}
					return true
				},
			)
		},
	)
	return jsonStr
}

func cleanupRequiredFields(jsonStr string) string {
	for _, p := range findPaths(jsonStr, "required") {
		parentPath := trimSuffix(p, ".required")
		propsPath := joinPath(parentPath, "properties")

		req := gjson.Get(jsonStr, p)
		props := gjson.Get(jsonStr, propsPath)
		if !req.IsArray() {
			continue
		}
		if !props.IsObject() {
			jsonStr, _ = sjson.Delete(jsonStr, p)
			continue
		}

		var valid []string
		for _, r := range req.Array() {
			key := r.String()
			if r.Type == gjson.String && props.Get(escapeGJSONPathKey(key)).Exists() && !slices.Contains(valid, key) {
				valid = append(valid, key)
			}
		}

		if len(valid) != len(req.Array()) {
			if len(valid) == 0 {
				jsonStr, _ = sjson.Delete(jsonStr, p)
			} else {
				updated, _ := sjson.SetBytes([]byte(jsonStr), p, valid)
				jsonStr = string(updated)
			}
		}
	}
	return jsonStr
}

// addEmptySchemaPlaceholder adds a placeholder "reason" property to empty object schemas.
// Claude VALIDATED mode requires at least one required property in tool schemas.
func addEmptySchemaPlaceholder(jsonStr string) string {
	// Find all "type" fields
	paths := findPaths(jsonStr, "type")

	// Process from deepest to shallowest (to handle nested objects properly)
	sortByDepth(paths)

	for _, p := range paths {
		typeVal := gjson.Get(jsonStr, p)
		if !strings.EqualFold(typeVal.String(), "object") {
			continue
		}

		parentPath := trimSuffix(p, ".type")
		if schemaAt(jsonStr, parentPath).Get("additionalProperties").Type == gjson.False {
			continue
		}

		// Check if properties exists and is empty or missing
		propsPath := joinPath(parentPath, "properties")
		propsVal := gjson.Get(jsonStr, propsPath)
		reqPath := joinPath(parentPath, "required")
		reqVal := gjson.Get(jsonStr, reqPath)
		hasRequiredProperties := reqVal.IsArray() && len(reqVal.Array()) > 0

		needsPlaceholder := false
		if !propsVal.Exists() {
			// No properties field at all
			needsPlaceholder = true
		} else if propsVal.IsObject() && len(propsVal.Map()) == 0 {
			// Empty properties object
			needsPlaceholder = true
		}

		if needsPlaceholder {
			// Add placeholder "reason" property
			reasonPath := joinPath(propsPath, "reason")
			updated, _ := sjson.SetBytes([]byte(jsonStr), reasonPath+".type", "string")
			jsonStr = string(updated)
			updated, _ = sjson.SetBytes(
				[]byte(jsonStr),
				reasonPath+".description",
				placeholderReasonDescription,
			)
			jsonStr = string(updated)

			// Add to required array
			updated, _ = sjson.SetBytes([]byte(jsonStr), reqPath, []string{"reason"})
			jsonStr = string(updated)
			continue
		}

		// If schema has properties but none are required, add a minimal placeholder.
		if propsVal.IsObject() && !hasRequiredProperties {
			placeholderPath := joinPath(propsPath, "_")
			if parentPath == "" || gjson.Get(jsonStr, placeholderPath).Exists() {
				continue
			}
			jsonStr, _ = sjson.Set(jsonStr, placeholderPath+".type", "boolean")
			jsonStr, _ = sjson.Set(jsonStr, reqPath, []string{"_"})
		}
	}

	return jsonStr
}

// --- Helpers ---

func schemaRoot(jsonStr string) (gjson.Result, string) {
	root := gjson.Parse(jsonStr)
	if inner := root.Get("schema"); inner.IsObject() && len(root.Map()) == 1 {
		return inner, "schema"
	}
	return root, ""
}

func schemaAt(jsonStr, path string) gjson.Result {
	if path == "" {
		return gjson.Parse(jsonStr)
	}
	return gjson.Get(jsonStr, path)
}

func findPaths(jsonStr, field string) []string {
	return findPathsByFields(jsonStr, []string{field})[field]
}

func findPathsByFields(jsonStr string, fields []string) map[string][]string {
	paths := make(map[string][]string, len(fields))
	for _, field := range fields {
		paths[field] = nil
	}
	root, path := schemaRoot(jsonStr)
	walkSchema(
		root, path, func(node gjson.Result, path string) {
			node.ForEach(
				func(key, _ gjson.Result) bool {
					field := key.String()
					if previous, ok := paths[field]; ok {
						paths[field] = append(previous, joinPath(path, escapeGJSONPathKey(field)))
					}
					return true
				},
			)
		},
	)
	return paths
}

func sortByDepth(paths []string) {
	sort.Slice(paths, func(i, j int) bool { return len(paths[i]) > len(paths[j]) })
}

func trimSuffix(path, suffix string) string {
	if path == strings.TrimPrefix(suffix, ".") {
		return ""
	}
	return strings.TrimSuffix(path, suffix)
}

func joinPath(base, suffix string) string {
	if base == "" {
		return suffix
	}
	return base + "." + suffix
}

func setRawAt(jsonStr, path, value string) string {
	if path == "" {
		return value
	}
	result, _ := sjson.SetRawBytes([]byte(jsonStr), path, []byte(value))
	return string(result)
}

// schemaNameMapKeywords map author-chosen names to subschemas.
var schemaNameMapKeywords = map[string]struct{}{
	"properties":        {},
	"patternProperties": {},
	"dependentSchemas":  {},
	"$defs":             {},
	"definitions":       {},
}

// isPropertyDefinition uses the trailing name-map run parity so a property named
// "properties" is classified as a schema node rather than another name map.
func isPropertyDefinition(path string) bool {
	segments := splitGJSONPath(path)
	trailing := 0
	for _, segment := range slices.Backward(segments) {
		if _, ok := schemaNameMapKeywords[unescapeGJSONPathKey(segment)]; !ok {
			break
		}
		trailing++
	}
	return trailing%2 == 1
}

func descriptionPath(parentPath string) string {
	if parentPath == "" || parentPath == "@this" {
		return "description"
	}
	return parentPath + ".description"
}

// mergeHint combines an existing description with a hint without duplicating an earlier pass.
func mergeHint(existing, hint string) string {
	if existing == "" {
		return hint
	}
	if existing == hint ||
		strings.HasPrefix(existing, hint+" (") ||
		strings.Contains(existing, fmt.Sprintf("(%s)", hint)) {
		return existing
	}
	return fmt.Sprintf("%s (%s)", existing, hint)
}

func appendHint(jsonStr, parentPath, hint string) string {
	descPath := descriptionPath(parentPath)
	merged := mergeHint(gjson.Get(jsonStr, descPath).String(), hint)
	updated, _ := sjson.SetBytes([]byte(jsonStr), descPath, merged)
	jsonStr = string(updated)
	return jsonStr
}

func appendHintRaw(jsonRaw, hint string) string {
	merged := mergeHint(gjson.Get(jsonRaw, "description").String(), hint)
	updated, _ := sjson.SetBytes([]byte(jsonRaw), "description", merged)
	jsonRaw = string(updated)
	return jsonRaw
}

func getStrings(jsonStr, path string) []string {
	var result []string
	if arr := gjson.Get(jsonStr, path); arr.IsArray() {
		for _, r := range arr.Array() {
			result = append(result, r.String())
		}
	}
	return result
}

func escapeGJSONPathKey(key string) string {
	if !strings.ContainsAny(key, `\.*?|@#!:`) {
		return key
	}
	return gjsonPathKeyReplacer.Replace(key)
}

func unescapeGJSONPathKey(key string) string {
	if !strings.Contains(key, "\\") {
		return key
	}
	var b strings.Builder
	b.Grow(len(key))
	for i := 0; i < len(key); i++ {
		if key[i] == '\\' && i+1 < len(key) {
			i++
			b.WriteByte(key[i])
			continue
		}
		b.WriteByte(key[i])
	}
	return b.String()
}

func splitGJSONPath(path string) []string {
	if path == "" {
		return nil
	}

	parts := make([]string, 0, strings.Count(path, ".")+1)
	var b strings.Builder
	b.Grow(len(path))

	for i := 0; i < len(path); i++ {
		c := path[i]
		if c == '\\' && i+1 < len(path) {
			b.WriteByte('\\')
			i++
			b.WriteByte(path[i])
			continue
		}
		if c == '.' {
			parts = append(parts, b.String())
			b.Reset()
			continue
		}
		b.WriteByte(c)
	}
	parts = append(parts, b.String())
	return parts
}

func mergeDescriptionRaw(schemaRaw, parentDesc string) string {
	childDesc := gjson.Get(schemaRaw, "description").String()
	switch {
	case childDesc == "":
		updated, _ := sjson.SetBytes([]byte(schemaRaw), "description", parentDesc)
		return string(updated)
	case childDesc == parentDesc:
		return schemaRaw
	default:
		combined := fmt.Sprintf("%s (%s)", parentDesc, childDesc)
		updated, _ := sjson.SetBytes([]byte(schemaRaw), "description", combined)
		return string(updated)
	}
}
