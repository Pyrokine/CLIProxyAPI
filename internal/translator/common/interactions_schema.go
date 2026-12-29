package common

import (
	"bytes"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Visit schema positions only: examples, enum values and property names are user data.
func walkInteractionSchema(node gjson.Result, visit func(gjson.Result)) {
	if !node.IsObject() {
		return
	}
	visit(node)
	node.ForEach(
		func(key, value gjson.Result) bool {
			switch {
			case slices.Contains(util.SchemaMapKeywords[:], key.Str) && value.IsObject():
				value.ForEach(
					func(_, child gjson.Result) bool {
						walkInteractionSchema(child, visit)
						return true
					},
				)
			case slices.Contains(util.SchemaValueKeywords[:], key.Str) || key.Str == "any_of":
				for _, child := range value.Array() {
					walkInteractionSchema(child, visit)
				}
			}
			return true
		},
	)
}

// GeminiProtoParameters distinguishes native Schema fields from JSON Schema or hybrid declarations.
func GeminiProtoParameters(schema gjson.Result) bool {
	var proto, jsonOnly bool
	walkInteractionSchema(
		schema, func(node gjson.Result) {
			node.ForEach(
				func(key, value gjson.Result) bool {
					switch key.Str {
					case "type":
						switch value.Str {
						case "STRING", "NUMBER", "INTEGER", "BOOLEAN", "ARRAY", "OBJECT", "NULL":
							proto = true
						}
						jsonOnly = jsonOnly || value.IsArray()
					case "nullable", "any_of", "min_length", "max_length", "min_items", "max_items",
						"min_properties", "max_properties", "property_ordering":
						proto = true
					case "$ref", "$defs", "definitions", "oneOf", "allOf", "not", "additionalItems", "$schema", "$id",
						"$anchor", "$dynamicAnchor", "const", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
						"uniqueItems", "contains", "minContains", "maxContains", "dependentRequired",
						"patternProperties", "prefixItems", "dependentSchemas", "dependencies", "if", "then", "else",
						"propertyNames", "unevaluatedProperties", "unevaluatedItems", "contentSchema":
						jsonOnly = true
					}
					return !jsonOnly
				},
			)
		},
	)
	return proto && !jsonOnly
}

// NormalizeInteractionsSchema preserves numeric constraints and cleans only broken local references.
func NormalizeInteractionsSchema(schema gjson.Result, proto bool) []byte {
	raw := NormalizeGeminiSchema(schema, proto)
	if !bytes.Contains(raw, []byte(`"$ref"`)) && !bytes.Contains(raw, []byte(`\u`)) {
		return raw
	}
	return cleanInteractionRefs(gjson.ParseBytes(raw))
}

// SanitizeInteractionsToolSchemas also covers native requests and declarations supplied by payload rules.
func SanitizeInteractionsToolSchemas(body []byte) ([]byte, error) {
	if !bytes.Contains(body, []byte(`"$ref"`)) && !bytes.Contains(body, []byte(`\u`)) {
		return body, nil
	}
	clean := func(tool gjson.Result, path string) error {
		for _, field := range []string{"parameters", "parametersJsonSchema", "parameters_json_schema"} {
			params := tool.Get(field)
			if !params.IsObject() || !containsJSONRef(params) {
				continue
			}
			raw := cleanInteractionRefs(params)
			if string(raw) != params.Raw {
				var err error
				body, err = sjson.SetRawBytes(body, path+"."+field, raw)
				if err != nil {
					return err
				}
			}
		}
		return nil
	}
	for i, tool := range gjson.GetBytes(body, "tools").Array() {
		path := "tools." + strconv.Itoa(i)
		if err := clean(tool, path); err != nil {
			return nil, err
		}
		for _, field := range []string{"functionDeclarations", "function_declarations"} {
			for j, fn := range tool.Get(field).Array() {
				if err := clean(fn, path+"."+field+"."+strconv.Itoa(j)); err != nil {
					return nil, err
				}
			}
		}
	}
	return body, nil
}

// References are resolved against the original resource. Dropping a branch must not
// silently redirect a pointer to the branch that moves into the same array slot.
type interactionSchemaResource struct {
	root    gjson.Result
	base    *url.URL
	anchors map[string]int
	members map[int]map[string]gjson.Result
}

type interactionSchemaRef struct {
	value    gjson.Result
	resource *interactionSchemaResource
}

func collectInteractionRefs(schema gjson.Result) (refs []interactionSchemaRef, branches, emptyDefs []gjson.Result) {
	var scopes []*interactionSchemaResource
	version := schema.Get("$schema").Str
	legacyID := strings.Contains(version, "draft-04") || strings.Contains(version, "draft-03")
	ignoreSiblings := legacyID || strings.Contains(version, "draft-06") || strings.Contains(version, "draft-07")
	walkInteractionSchema(
		schema, func(node gjson.Result) {
			for len(scopes) > 0 {
				parent := scopes[len(scopes)-1].root
				if node.Index < parent.Index+len(parent.Raw) {
					break
				}
				scopes = scopes[:len(scopes)-1]
			}
			var scope *interactionSchemaResource
			base := &url.URL{}
			if len(scopes) > 0 {
				scope = scopes[len(scopes)-1]
				base = scope.base
			}
			id := node.Get("$id").Str
			if id == "" && legacyID {
				id = node.Get("id").Str
			}
			ref := node.Get("$ref")
			var anchor string
			if id != "" && !(ignoreSiblings && ref.Exists()) {
				if u, err := url.Parse(id); err == nil {
					anchor, u.Fragment = u.Fragment, ""
					if !strings.HasPrefix(id, "#") {
						base = base.ResolveReference(u)
					}
				}
			}
			if scope == nil || scope.base != base && scope.base.String() != base.String() {
				scope = &interactionSchemaResource{root: node, base: base, anchors: make(map[string]int)}
				scopes = append(scopes, scope)
			}
			for _, name := range []string{anchor, node.Get("$anchor").Str, node.Get("$dynamicAnchor").Str} {
				if name != "" {
					scope.anchors[name] = node.Index
				}
			}
			if ref.Type == gjson.String {
				refs = append(refs, interactionSchemaRef{ref, scope})
			}
			for _, key := range []string{"$defs", "definitions"} {
				if defs := node.Get(key); defs.IsObject() && len(defs.Map()) == 0 {
					emptyDefs = append(emptyDefs, defs)
				}
			}
			for _, key := range []string{"oneOf", "anyOf", "allOf", "not"} {
				if group := node.Get(key); group.IsArray() || key == "not" && group.IsObject() {
					branches = append(branches, group)
				}
			}
		},
	)
	return refs, branches, emptyDefs
}

func cleanInteractionRefs(schema gjson.Result) []byte {
	refs, branches, emptyDefs := collectInteractionRefs(schema)
	removed := make(map[int]bool)
	replacements := make(map[int]string)
	for {
		before := len(removed)
		targets := make(map[int]bool)
		for _, ref := range refs {
			if removed[ref.value.Index] {
				continue
			}
			target, updated, found := ref.resolve(removed)
			if !found {
				removed[ref.value.Index] = true
			} else {
				targets[target] = true
				if updated != "" {
					replacements[ref.value.Index] = updated
				}
			}
		}
		if len(removed) == 0 {
			return []byte(schema.Raw)
		}
		for _, defs := range emptyDefs {
			if !targets[defs.Index] {
				removed[defs.Index] = true
			}
		}
		for _, group := range slices.Backward(branches) {
			items := group.Array()
			allRemoved := len(items) > 0
			for _, item := range items {
				if interactionBranchEmptied(item, removed) {
					removed[item.Index] = true
				}
				allRemoved = allRemoved && removed[item.Index]
			}
			if allRemoved {
				removed[group.Index] = true
			}
		}
		if before == len(removed) {
			return appendInteractionSchema(nil, schema, removed, replacements)
		}
	}
}

func (r interactionSchemaRef) resolve(removed map[int]bool) (target int, updated string, found bool) {
	prefix, fragment, ok := strings.Cut(r.value.Str, "#")
	if !ok || fragment == "" {
		return 0, "", true
	}
	if prefix != "" {
		uri, err := url.Parse(prefix)
		if err != nil || r.resource.base.ResolveReference(uri).String() != r.resource.base.String() {
			return 0, "", true
		}
	}
	pointer, err := url.PathUnescape(fragment)
	if err != nil {
		return 0, "", false
	}
	if !strings.HasPrefix(pointer, "/") {
		index, exists := r.resource.anchors[pointer]
		return index, "", exists && !removed[index]
	}
	node := r.resource.root
	fields := strings.Split(pointer[1:], "/")
	shifted := false
	for i, field := range fields {
		if node.IsArray() {
			index, err := strconv.Atoi(field)
			items := node.Array()
			if err != nil || index < 0 || index >= len(items) || strconv.Itoa(index) != field {
				return 0, "", false
			}
			next := index
			for _, prior := range items[:index] {
				if removed[prior.Index] {
					next--
				}
			}
			if next != index {
				fields[i] = strconv.Itoa(next)
				shifted = true
			}
			node = items[index]
		} else {
			key := strings.ReplaceAll(strings.ReplaceAll(field, "~1", "/"), "~0", "~")
			// Reuse object indexes for siblings referring into the same large $defs object.
			if r.resource.members == nil {
				r.resource.members = make(map[int]map[string]gjson.Result)
			}
			members := r.resource.members[node.Index]
			if members == nil {
				members = node.Map()
				r.resource.members[node.Index] = members
			}
			node = members[key]
		}
		if !node.Exists() || removed[node.Index] {
			return 0, "", false
		}
	}
	if shifted {
		rewritten := &url.URL{Fragment: "/" + strings.Join(fields, "/")}
		updated = prefix + rewritten.String()
	}
	return node.Index, updated, true
}

func interactionBranchEmptied(item gjson.Result, removed map[int]bool) bool {
	if !item.IsObject() {
		return false
	}
	var changed, constraint bool
	item.ForEach(
		func(key, value gjson.Result) bool {
			if removed[value.Index] {
				changed = true
			} else {
				switch key.Str {
				case "title", "description", "$comment", "deprecated", "readOnly", "writeOnly",
					"default", "example", "examples":
				default:
					constraint = true
				}
			}
			return !constraint
		},
	)
	return changed && !constraint
}

func appendInteractionSchema(out []byte, node gjson.Result, removed map[int]bool, replacements map[int]string) []byte {
	if ref := replacements[node.Index]; ref != "" {
		encoded, _ := json.Marshal(ref)
		return append(out, encoded...)
	}
	if !node.IsArray() && !node.IsObject() {
		return append(out, node.Raw...)
	}
	open, closeByte := byte('['), byte(']')
	if node.IsObject() {
		open, closeByte = '{', '}'
	}
	out = append(out, open)
	start := len(out)
	node.ForEach(
		func(key, child gjson.Result) bool {
			if removed[child.Index] {
				return true
			}
			if len(out) != start {
				out = append(out, ',')
			}
			if open == '{' {
				out = append(out, key.Raw...)
				out = append(out, ':')
			}
			out = appendInteractionSchema(out, child, removed, replacements)
			return true
		},
	)
	return append(out, closeByte)
}
