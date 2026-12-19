package util

import (
	"encoding/json"
	"maps"
	"slices"
)

const emptyClaudeToolInputSchema = `{"type":"object","properties":{}}`

// NormalizeClaudeToolInputSchema makes a JSON Schema compatible with Claude's
// requirement that a tool input schema is an object without root-level unions.
func NormalizeClaudeToolInputSchema(schema []byte) []byte {
	var root map[string]json.RawMessage
	if len(schema) == 0 || json.Unmarshal(schema, &root) != nil || root == nil {
		return []byte(emptyClaudeToolInputSchema)
	}

	properties := claudeSchemaObject(root["properties"])
	for _, unionName := range []string{"anyOf", "oneOf", "allOf"} {
		unionRaw, exists := root[unionName]
		if !exists {
			continue
		}
		delete(root, unionName)

		var branches []json.RawMessage
		if json.Unmarshal(unionRaw, &branches) != nil {
			continue
		}
		alternatives := make(map[string][]json.RawMessage)
		valid := 0
		for _, branchRaw := range branches {
			var branch map[string]json.RawMessage
			if json.Unmarshal(branchRaw, &branch) != nil || !claudeSchemaCanBeObject(branch) {
				continue
			}
			valid++
			for name, property := range claudeSchemaObject(branch["properties"]) {
				alternatives[name] = append(alternatives[name], property)
			}
			if unionName == "allOf" {
				mergeClaudeSchemaRequired(root, branch["required"])
			}
		}
		for name, variants := range alternatives {
			original := properties[name]
			if len(original) > 0 && (unionName == "allOf" || len(variants) != valid) {
				continue
			}
			if unionName == "allOf" || len(variants) == 1 && len(original) == 0 {
				properties[name] = variants[0]
				continue
			}
			properties[name] = claudeUnionProperty(original, variants)
		}
	}

	root["type"] = json.RawMessage(`"object"`)
	propertiesRaw, errMarshalProperties := json.Marshal(properties)
	if errMarshalProperties != nil {
		return []byte(emptyClaudeToolInputSchema)
	}
	root["properties"] = propertiesRaw

	normalized, errMarshalRoot := json.Marshal(root)
	if errMarshalRoot != nil {
		return []byte(emptyClaudeToolInputSchema)
	}
	return NormalizeClaudeSchemaDialect(normalized)
}

// A constraint shared by alternatives applies to their union only when all branches supply it.
func claudeUnionProperty(original json.RawMessage, variants []json.RawMessage) json.RawMessage {
	if string(original) == "true" || string(original) == "false" {
		return original
	}
	var shared map[string]json.RawMessage
	var types []string
	var values []json.RawMessage
	seen := make(map[any][]any)
	allTyped, allDiscrete := true, true
	for _, variant := range variants {
		if string(variant) == "false" {
			continue
		}
		if string(variant) == "true" {
			if len(original) > 0 {
				return original
			}
			return variant
		}
		obj := claudeSchemaObject(variant)
		var kind string
		var kinds []string
		if json.Unmarshal(obj["type"], &kind) == nil && kind != "" {
			kinds = []string{kind}
		} else if json.Unmarshal(obj["type"], &kinds) != nil || len(kinds) == 0 {
			allTyped = false
		}
		types = mergeStringSlices(types, kinds)
		var allowed []json.RawMessage
		hasEnum := json.Unmarshal(obj["enum"], &allowed) == nil && allowed != nil
		if constant, exists := obj["const"]; exists {
			if hasEnum &&
				!slices.ContainsFunc(allowed, func(raw json.RawMessage) bool { return JSONEqual(raw, constant) }) {
				continue
			}
			allowed = []json.RawMessage{constant}
		} else if !hasEnum {
			allDiscrete = false
		}
		if allDiscrete {
			for _, value := range allowed {
				decoded, err := DecodeJSON(value)
				if err != nil {
					return original
				}
				key := decoded
				switch v := decoded.(type) {
				case json.Number:
					// Float64 narrows the search only; compare the original decimal values below.
					key, _ = v.Float64()
				case map[string]any, []any:
					key = nil
				}
				if !slices.ContainsFunc(seen[key], func(prior any) bool { return deepEqualJSON(prior, decoded) }) {
					seen[key] = append(seen[key], decoded)
					values = append(values, value)
				}
			}
		}
		delete(obj, "type")
		delete(obj, "enum")
		delete(obj, "const")
		if shared == nil {
			shared = obj
		} else {
			maps.DeleteFunc(shared, func(key string, raw json.RawMessage) bool { return !JSONEqual(raw, obj[key]) })
		}
	}
	if shared == nil {
		return json.RawMessage(`false`)
	}
	if allTyped && len(types) > 0 {
		if len(types) == 1 {
			shared["type"], _ = json.Marshal(types[0])
		} else {
			shared["type"], _ = json.Marshal(types)
		}
	}
	if allDiscrete && len(values) > 0 {
		shared["enum"], _ = json.Marshal(values)
	}
	root := claudeSchemaObject(original)
	if root["const"] != nil || root["enum"] != nil {
		delete(shared, "enum")
	}
	maps.Copy(shared, root)
	result, _ := json.Marshal(shared)
	return result
}

func claudeSchemaObject(raw json.RawMessage) map[string]json.RawMessage {
	object := make(map[string]json.RawMessage)
	if len(raw) == 0 {
		return object
	}
	if errUnmarshal := json.Unmarshal(raw, &object); errUnmarshal != nil || object == nil {
		return make(map[string]json.RawMessage)
	}
	return object
}

func claudeSchemaCanBeObject(schema map[string]json.RawMessage) bool {
	typeRaw, exists := schema["type"]
	if !exists {
		return true
	}

	var schemaType string
	if json.Unmarshal(typeRaw, &schemaType) == nil {
		return schemaType == "object"
	}

	var schemaTypes []string
	if json.Unmarshal(typeRaw, &schemaTypes) != nil {
		return false
	}
	return slices.Contains(schemaTypes, "object")
}

func mergeClaudeSchemaRequired(root map[string]json.RawMessage, branchRequired json.RawMessage) {
	var required []string
	if rootRequired, exists := root["required"]; exists {
		if errUnmarshal := json.Unmarshal(rootRequired, &required); errUnmarshal != nil {
			required = nil
		}
	}

	var branchNames []string
	if json.Unmarshal(branchRequired, &branchNames) != nil {
		return
	}

	seen := make(map[string]struct{}, len(required)+len(branchNames))
	for _, name := range required {
		seen[name] = struct{}{}
	}
	for _, name := range branchNames {
		if _, exists := seen[name]; exists {
			continue
		}
		required = append(required, name)
		seen[name] = struct{}{}
	}
	if len(required) == 0 {
		return
	}
	requiredRaw, errMarshal := json.Marshal(required)
	if errMarshal == nil {
		root["required"] = requiredRaw
	}
}

// NormalizeClaudeSchemaDialect removes unsupported dialect metadata and pattern
// escapes only from schema positions. User properties with matching names remain intact.
func NormalizeClaudeSchemaDialect(schema []byte) []byte {
	root, ok := decodeSchemaJSON(string(schema))
	if !ok || root == nil || !normalizeClaudeSchemaNode(root) {
		return schema
	}
	normalized, err := marshalJSONNoHTMLEscape(root)
	if err != nil {
		return schema
	}
	return normalized
}

func normalizeClaudeSchemaNode(value any) bool {
	changed := false
	switch schema := value.(type) {
	case map[string]any:
		for _, key := range []string{"$schema", "$id"} {
			if _, exists := schema[key]; exists {
				delete(schema, key)
				changed = true
			}
		}
		if pattern, ok := schema["pattern"].(string); ok && HasUnsupportedUnicodePropertyEscape(pattern) {
			delete(schema, "pattern")
			changed = true
		}

		if patternProperties, ok := schema["patternProperties"].(map[string]any); ok {
			for pattern, child := range patternProperties {
				if HasUnsupportedUnicodePropertyEscape(pattern) {
					delete(patternProperties, pattern)
					changed = true
					continue
				}
				if normalizeClaudeSchemaNode(child) {
					changed = true
				}
			}
		}
		for _, keyword := range SchemaMapKeywords {
			if keyword == "patternProperties" {
				continue
			}
			children, ok := schema[keyword].(map[string]any)
			if !ok {
				continue
			}
			for _, child := range children {
				if normalizeClaudeSchemaNode(child) {
					changed = true
				}
			}
		}
		for _, keyword := range SchemaValueKeywords {
			child, exists := schema[keyword]
			if !exists {
				continue
			}
			if normalizeClaudeSchemaNode(child) {
				changed = true
			}
		}
	case []any:
		for _, child := range schema {
			if normalizeClaudeSchemaNode(child) {
				changed = true
			}
		}
	}
	return changed
}

// ClaudeSchemaMissesRequired reports whether any object subschema has a declared
// property absent from its sibling required array.
func ClaudeSchemaMissesRequired(schema []byte) bool {
	root, ok := decodeSchemaJSON(string(schema))
	return ok && claudeSchemaMissesRequired(root)
}

func claudeSchemaMissesRequired(value any) bool {
	switch schema := value.(type) {
	case map[string]any:
		if properties, ok := schema["properties"].(map[string]any); ok && len(properties) > 0 {
			required := make(map[string]struct{})
			if requiredValues, ok := schema["required"].([]any); ok {
				for _, value := range requiredValues {
					if name, ok := value.(string); ok {
						required[name] = struct{}{}
					}
				}
			}
			for name := range properties {
				if _, exists := required[name]; !exists {
					return true
				}
			}
		}
		for _, keyword := range SchemaMapKeywords {
			children, ok := schema[keyword].(map[string]any)
			if !ok {
				continue
			}
			for _, child := range children {
				if claudeSchemaMissesRequired(child) {
					return true
				}
			}
		}
		for _, keyword := range SchemaValueKeywords {
			if child, exists := schema[keyword]; exists && claudeSchemaMissesRequired(child) {
				return true
			}
		}
	case []any:
		if slices.ContainsFunc(schema, claudeSchemaMissesRequired) {
			return true
		}
	}
	return false
}

// HasUnsupportedUnicodePropertyEscape reports whether a pattern contains an
// unescaped Unicode property escape (\p{...} or \P{...}) or an octal NUL escape (\0).
func HasUnsupportedUnicodePropertyEscape(pattern string) bool {
	for i := 0; i < len(pattern); i++ {
		if pattern[i] != '\\' {
			continue
		}
		if i+1 >= len(pattern) {
			break
		}
		if pattern[i+1] == '0' || (i+2 < len(pattern) &&
			(pattern[i+1] == 'p' || pattern[i+1] == 'P') && pattern[i+2] == '{') {
			return true
		}
		i++
	}
	return false
}

// SchemaMapKeywords lists JSON Schema keywords whose values are maps of subschemas.
var SchemaMapKeywords = [...]string{
	"properties",
	"$defs",
	"definitions",
	"patternProperties",
	"dependentSchemas",
	"dependencies",
}

// SchemaValueKeywords lists JSON Schema keywords with a single nested subschema or a slice of subschemas.
var SchemaValueKeywords = [...]string{
	"items",
	"prefixItems",
	"contains",
	"additionalProperties",
	"propertyNames",
	"unevaluatedProperties",
	"unevaluatedItems",
	"additionalItems",
	"contentSchema",
	"anyOf",
	"oneOf",
	"allOf",
	"not",
	"if",
	"then",
	"else",
}
