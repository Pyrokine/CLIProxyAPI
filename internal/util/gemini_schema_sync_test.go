package util

import (
	"reflect"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGeminiJSONSchemaCarrierPreservesSupportedConstraints(t *testing.T) {
	input := `{"type":"object","additionalProperties":{"type":"string","pattern":"^ok$"},"properties":{
		"code":{"type":"string","minLength":2,"maxLength":8,"pattern":"^[a-z]+$"},
		"labels":{"items":{"type":"string"}},
		"wrong":{"type":"object","items":{"type":"string"}},
		"upper":{"type":"ARRAY","items":true}
	}}`
	output := CleanJSONSchemaForGeminiJSONSchema(input)
	for path, want := range map[string]string{
		"additionalProperties.pattern": "^ok$",
		"properties.code.minLength":    "2",
		"properties.code.maxLength":    "8",
		"properties.code.pattern":      "^[a-z]+$",
		"properties.labels.type":       "array",
		"properties.upper.type":        "ARRAY",
	} {
		if got := gjson.Get(output, path).String(); got != want {
			t.Errorf("%s = %q, want %q; schema = %s", path, got, want, output)
		}
	}
	if gjson.Get(output, "properties.wrong.items").Exists() {
		t.Fatalf("non-array node retained items: %s", output)
	}
	if got := gjson.Get(output, "properties.upper.items"); !got.IsObject() {
		t.Fatalf("boolean true items were not normalized: %s", output)
	}
}

func TestGeminiJSONSchemaBooleanTrueIsEmptyObject(t *testing.T) {
	if got := CleanJSONSchemaForGeminiJSONSchema(`true`); got != `{}` {
		t.Fatalf("true schema = %s, want {}", got)
	}
}

func TestGeminiSchemaRepairsBooleanDefinitionsAndDependencies(t *testing.T) {
	input := `{"type":"object","properties":{"any":true,"blocked":false,"nested":{"o` +
		`neOf":[true,false]},"array":{"type":"array","items":[true,false]}},"$d` +
		`efs":{"any":true},"definitions":{"any":true},"dependentSchemas":{"any"` +
		`:true},"dependencies":{"any":true,"blocked":false,"required":["id"]},"` +
		`maximum":9007199254740993}`
	output := normalizeMalformedSchemaObjects(input, jsonSchemaCleanOptions{addMissingArrayItems: true})
	for _, path := range []string{
		"properties.any", "properties.nested.oneOf.0", "properties.array.items.0",
		"$defs.any", "definitions.any", "dependentSchemas.any", "dependencies.any",
	} {
		if got := gjson.Get(output, path); !got.IsObject() || len(got.Map()) != 0 {
			t.Errorf("%s = %s, want {}: %s", path, got.Raw, output)
		}
	}
	for _, path := range []string{
		"properties.blocked", "properties.nested.oneOf.1", "properties.array.items.1", "dependencies.blocked",
	} {
		if got := gjson.Get(output, path); got.Type != gjson.False {
			t.Errorf("%s = %s, want false: %s", path, got.Raw, output)
		}
	}
	if got := gjson.Get(output, "dependencies.required.0"); got.String() != "id" {
		t.Errorf("array dependency = %s, want id: %s", got.Raw, output)
	}
	if got := gjson.Get(output, "maximum"); got.Raw != "9007199254740993" {
		t.Errorf("maximum = %s, want exact integer: %s", got.Raw, output)
	}
}

func TestGeminiSchemaPreservesObjectPropertiesFromMixedUnions(t *testing.T) {
	cleaners := map[string]func(string) string{
		"gemini":               CleanJSONSchemaForGemini,
		"gemini-json-schema":   CleanJSONSchemaForGeminiJSONSchema,
		"antigravity-tool":     CleanJSONSchemaForAntigravity,
		"antigravity-response": CleanJSONSchemaForAntigravityResponse,
	}
	for _, test := range []struct {
		name  string
		input string
		other bool
	}{
		{
			name: "union type",
			input: `{"type":"object","properties":{"endpoint":{"type":["string","object"],` +
				`"properties":{"traces":{"type":"string"}},"required":["traces"]}}}`,
		},
		{
			name: "mixed branches",
			input: `{"type":"object","properties":{"endpoint":{"properties":{"traces":{"ty` +
				`pe":"string"}},"required":["traces"],"anyOf":[{"type":"string"},{"type` +
				`":"object","properties":{"other":{"type":"string"}}}]}}}`,
			other: true,
		},
		{
			name: "primitive type",
			input: `{"type":"object","properties":{"endpoint":{"type":"string","properties` +
				`":{"traces":{"type":"string"}},"required":["traces"]}}}`,
		},
		{
			name: "conflicting array items",
			input: `{"type":"object","properties":{"endpoint":{"type":"array","items":{"ty` +
				`pe":"string"},"properties":{"traces":{"type":"string"}}}}}`,
		},
	} {
		for name, clean := range cleaners {
			t.Run(
				test.name+"/"+name, func(t *testing.T) {
					output := clean(test.input)
					if name == "gemini-json-schema" {
						if output != test.input {
							t.Fatalf("native union schema changed: %s", output)
						}
						return
					}
					if got := gjson.Get(output, "properties.endpoint.type").String(); got != "object" {
						t.Fatalf("endpoint type = %q, want object: %s", got, output)
					}
					if !gjson.Get(output, "properties.endpoint.properties.traces").Exists() {
						t.Fatalf("endpoint traces missing: %s", output)
					}
					if test.other && !gjson.Get(output, "properties.endpoint.properties.other").Exists() {
						t.Fatalf("merged branch property missing: %s", output)
					}
					if test.name == "conflicting array items" && gjson.Get(
						output, "properties.endpoint.items",
					).Exists() {
						t.Fatalf("non-array node retained items: %s", output)
					}
				},
			)
		}
	}
}

func TestGeminiSchemaModeSelectsLegacyTupleAndPlaceholderProjection(t *testing.T) {
	const input = `{"type":"object","properties":{
		"choice":{"anyOf":[{"type":"string"},{"type":"object","properties":{"name":{"type":"string"}},` +
		`"required":["name"]}]},
		"exclusive":{"oneOf":[{"type":"string"},{"type":"integer"}]},
		"simultaneous":{"anyOf":[{"type":"string"},{"type":"integer"}],"oneOf":[{"type":"string",` +
		`"pattern":"^a"},{"type":"integer","minimum":2}]},
		"tuple":{"type":"array","items":[{"type":"integer"},{"type":"boolean"},{"type":"null"}]},
		"prefix":{"type":["string","array"],"prefixItems":[{"type":"integer"}],"items":false},
		"plain":{"type":"array"},
		"empty":{"type":"OBJECT"},
		"closed":{"type":"object","additionalProperties":false},
		"authored":{"type":"object","properties":{"_":{"type":"string"}}}
	}}`
	for _, tc := range []struct {
		name                      string
		clean                     func(string) string
		strict, tool, placeholder bool
	}{
		{"claude", CleanJSONSchemaForAntigravity, true, true, true},
		{
			"antigravity pro", func(raw string) string { return CleanJSONSchemaForAntigravityTool(raw, true) }, false,
			true, true,
		},
		{
			"antigravity ordinary", func(raw string) string { return CleanJSONSchemaForAntigravityTool(raw, false) },
			false, true, false,
		},
		{"gemini tool", CleanJSONSchemaForGemini, false, true, false},
		{"gemini response", CleanJSONSchemaForGeminiResponse, false, false, false},
		{"antigravity response", CleanJSONSchemaForAntigravityResponse, false, false, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				result := gjson.Parse(tc.clean(input))
				choice := result.Get("properties.choice")
				if tc.strict &&
					(choice.Get("anyOf").Exists() || choice.Get("properties.name.type").String() != "string") ||
					!tc.strict && len(choice.Get("anyOf").Array()) != 2 {
					t.Errorf("unexpected alternatives: %s", choice.Raw)
				}
				if !tc.strict && tc.name != "antigravity response" {
					if exclusive := result.Get("properties.exclusive"); exclusive.Get("oneOf").Exists() ||
						len(exclusive.Get("anyOf").Array()) != 2 {
						t.Errorf("exclusive branches did not project to the legacy union: %s", exclusive.Raw)
					}
					if simultaneous := result.Get("properties.simultaneous"); simultaneous.Get("oneOf").Exists() ||
						len(simultaneous.Get("anyOf").Array()) != 2 {
						t.Errorf("conjunctive unions were combined as alternatives: %s", simultaneous.Raw)
					}
				}
				tuple := result.Get("properties.tuple.items")
				if !tuple.IsObject() || !tuple.Get("nullable").Bool() ||
					tc.strict && tuple.Get("type").String() != "integer" ||
					!tc.strict && len(tuple.Get("anyOf").Array()) != 2 {
					t.Errorf("tuple did not project to supported items: %s", tuple.Raw)
				}
				if result.Get("properties.prefix.prefixItems").Exists() ||
					result.Get("properties.prefix.items.type").String() != "integer" {
					t.Errorf("prefix items did not project: %s", result.Get("properties.prefix").Raw)
				}
				if result.Get("properties.plain.items").Exists() != tc.tool ||
					result.Get("properties.empty.properties.reason").Exists() != tc.placeholder {
					t.Errorf("unexpected default or placeholder: %s", result.Raw)
				}
				if result.Get("properties.closed.properties.reason").Exists() ||
					result.Get("properties.closed.required").Exists() ||
					result.Get("properties.closed.additionalProperties").Type != gjson.False {
					t.Errorf("closed object changed: %s", result.Get("properties.closed").Raw)
				}
				if again := tc.clean(result.Raw); again != result.Raw {
					t.Errorf("second cleanup changed the projection: %s", again)
				}
				if result.Get("properties.authored.required").Exists() ||
					result.Get("properties.authored.properties._.type").String() != "string" {
					t.Errorf("authored underscore changed: %s", result.Get("properties.authored").Raw)
				}
			},
		)
	}
	if got := CleanJSONSchemaForGeminiJSONSchema(input); got != input {
		t.Errorf("native tuple and object contracts changed: %s", got)
	}
}

func TestGeminiSchemaConvertsOnlyProtoNumbersInSchemaPositions(t *testing.T) {
	const literal = (`{"$ref":"#/value","type":6,"minItems":"3","const":9007199254740993,` +
		`"x-meta":{"type":5,"items":false}}`)
	input := `{"type":6,"minProperties":"3","maxProperties":"9223372036854775807","example":` +
		literal + `,"properties":{
		"type":{"type":1,"minLength":"2","maxLength":"5.5"},
		"items":{"type":5,"minItems":"1","maxItems":"9223372036854775808","items":{"type":3,"const":9007199254740993}},
		"minItems":{"type":2,"minimum":0.1234567890123456789,"maximum":"5.125","enum":[1.234567890123456789e-10]},
		"name.with\\slash|part":{"type":3,"const":10,"x-meta":true},
		"x-meta":{"type":4}
	}}`
	wantLiteral, _ := decodeSchemaJSON(literal)
	for _, clean := range []func(string) string{CleanJSONSchemaForGemini, CleanJSONSchemaForGeminiResponse} {
		result := gjson.Parse(clean(input))
		gotLiteral, ok := decodeSchemaJSON(result.Get("example").Raw)
		if !ok || !reflect.DeepEqual(gotLiteral, wantLiteral) {
			t.Errorf("literal values changed: %s", result.Get("example").Raw)
		}
		for path, want := range map[string]string{
			"type": `"object"`, "minProperties": "3", "maxProperties": "9223372036854775807",
			"properties.type.type": `"string"`, "properties.type.minLength": "2", "properties.type.maxLength": `"5.5"`,
			"properties.items.minItems": "1", "properties.items.maxItems": `"9223372036854775808"`,
			"properties.items.items.enum.0": `"9007199254740993"`,
			"properties.minItems.minimum":   "0.1234567890123456789",
			"properties.minItems.maximum":   `"5.125"`, "properties.minItems.enum.0": `"1.234567890123456789e-10"`,
			`properties.name\.with\\slash\|part.enum.0`: `"10"`, "properties.x-meta.type": `"boolean"`,
		} {
			if got := result.Get(path).Raw; got != want {
				t.Errorf("%s = %s, want %s: %s", path, got, want, result.Raw)
			}
		}
		if result.Get(`properties.name\.with\\slash\|part.x-meta`).Exists() {
			t.Errorf("unsupported extension survived at a schema location: %s", result.Raw)
		}
	}
	const native = (`{"type":"object","properties":{"value":{"type":"number","const":0.1234567890123456789,` +
		`"minimum":0,"examples":[`) + literal + `]}}}`
	if got := CleanJSONSchemaForGeminiJSONSchema(native); got != native {
		t.Errorf("native numeric and literal values changed: %s", got)
	}
}

func TestGeminiSchemaRemovesUnsupportedKeywords(t *testing.T) {
	input := `{"type":"object","additionalItems":{"type":"string"},"unevaluatedProperties":true,"` +
		`unevaluatedItems":false,"contentSchema":{"type":"object"},"properties":{"item":{"type":"object","` +
		`additionalItems":true,"unevaluatedProperties":true,"unevaluatedItems":false,"contentSchema":true}}}`
	for _, cleaner := range []func(string) string{CleanJSONSchemaForGemini, CleanJSONSchemaForAntigravity} {
		output := cleaner(input)
		for _, key := range []string{"additionalItems", "unevaluatedProperties", "unevaluatedItems", "contentSchema"} {
			if gjson.Get(output, key).Exists() || gjson.Get(output, "properties.item."+key).Exists() {
				t.Fatalf("unsupported %s remained: %s", key, output)
			}
		}
	}
}
