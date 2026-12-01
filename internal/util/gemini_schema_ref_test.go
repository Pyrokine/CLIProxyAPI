package util

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGeminiLegacySchemaConjunctionResolvesWrappedReferences(t *testing.T) {
	const input = `{"schema":{"type":"object","$defs":{
		"row/~ data":{"type":"object","properties":{"base":{"type":"string"},"shared":{"type":"number",` +
		`"maximum":9876543210987654.125}},"required":["base"]},
		"itemList":{"type":"array","items":{"type":"integer"}},
		"tuple":{"prefixItems":[{"type":"boolean"}]}
	},"properties":{
		"$ref":{"type":"string"},
		"record":{"$ref":"#/$defs/row~1~0%20data",
			"properties":{"local":{"type":"integer"},"shared":{"type":"number","minimum":0.125}},` +
		`"required":["local","shared"],
			"allOf":[{"allOf":[{"properties":{"branch":{"type":"boolean"}},"required":["branch"]}]}]},
		"throughArray":{"$ref":"#/$defs/tuple/prefixItems/0"},
		"unresolved":{"$ref":"#/$defs/missing","properties":{"kept":{"type":"number"}}},
		"values":{"type":"array","allOf":[{"$ref":"#/$defs/itemList"}]}
	}}}`
	result := gjson.Parse(CleanJSONSchemaForGeminiResponse(input)).Get("schema")
	for path, want := range map[string]string{
		`properties.$ref.type`:                        `"string"`,
		"properties.record.properties.base.type":      `"string"`,
		"properties.record.properties.branch.type":    `"boolean"`,
		"properties.record.properties.shared.minimum": "0.125",
		"properties.record.properties.shared.maximum": "9876543210987654.125",
		"properties.throughArray.type":                `"boolean"`,
		"properties.unresolved.properties.kept.type":  `"number"`,
		"properties.values.items.type":                `"integer"`,
	} {
		if got := result.Get(path).Raw; got != want {
			t.Errorf("%s = %s, want %s: %s", path, got, want, result.Raw)
		}
	}
	if got := result.Get("properties.record.required").Array(); len(got) != 4 ||
		got[0].String() != "local" ||
		got[1].String() != "shared" || got[2].String() != "base" || got[3].String() != "branch" {
		t.Errorf("missing conjunctive requirements: %s", result.Raw)
	}
	if result.Get("$defs").Exists() || result.Get("properties.record.$ref").Exists() ||
		result.Get("properties.record.allOf").Exists() ||
		!strings.Contains(result.Get("properties.unresolved.description").String(), "missing") {
		t.Errorf("legacy reference metadata or missing reference hint: %s", result.Raw)
	}
}

func TestGeminiNativeSchemaKeepsReferencesAndConjunctions(t *testing.T) {
	const input = `{"$defs":{"entry":{"type":"integer","minimum":0,"maximum":9007199254740993}},
		"allOf":[{"type":"array"},{"items":{"$ref":"#/$defs/entry"}},{"items":{"minimum":7}}],
		"prefixItems":[{"oneOf":[{"const":9007199254740993},{"const":null}]}]}`
	for name, clean := range map[string]func(string) string{
		"gemini":      CleanJSONSchemaForGeminiJSONSchema,
		"antigravity": CleanJSONSchemaForAntigravityJSONSchema,
	} {
		t.Run(
			name, func(t *testing.T) {
				if got := clean(input); got != input {
					t.Errorf("native schema changed: %s", got)
				}
			},
		)
	}
}

func TestGeminiLegacyReferenceLimits(t *testing.T) {
	t.Run(
		"recursive", func(t *testing.T) {
			const input = ((`{"$ref":"#/$defs/node","$defs":{"node":{"type":"object",` +
				`"properties":{"kind":{"type":"string"},`) +
				`"next":{"$ref":"#/$defs/node"}}}}}`)
			result := gjson.Parse(CleanJSONSchemaForGeminiResponse(input))
			if result.Get("properties.kind.type").String() != "string" ||
				result.Get("properties.next.type").String() != "object" ||
				result.Get("properties.next.properties").Exists() ||
				!strings.Contains(
					result.Get("properties.next.description").String(), "node",
				) {
				t.Fatalf("recursive reference lost the outer shape or expanded the recursive edge: %s", result.Raw)
			}
		},
	)
	t.Run(
		"depth", func(t *testing.T) {
			var schema strings.Builder
			schema.WriteString(`{"$ref":"#/$defs/link0","$defs":{`)
			for i := range maxLegacyRefDepth {
				schema.WriteString(fmt.Sprintf(`"link%d":{"$ref":"#/$defs/link%d"},`, i, i+1))
			}
			schema.WriteString(fmt.Sprintf(`"link%d":{"type":"string","pattern":"^a$"}}}`, maxLegacyRefDepth))
			result := gjson.Parse(CleanJSONSchemaForGeminiResponse(schema.String()))
			if result.Get("type").String() != "string" || strings.Contains(result.Get("description").String(), "^a$") ||
				!strings.Contains(result.Get("description").String(), fmt.Sprint(maxLegacyRefDepth)) {
				t.Fatalf(
					"depth limit did not retain the target type and replace the expansion with a hint: %s", result.Raw,
				)
			}
		},
	)
	t.Run(
		"byte budget", func(t *testing.T) {
			const prefix = ((`{"type":"object","properties":{"value":{"$ref":"#/$defs/large"}},` +
				`"$defs":{"large":{"type":"string",`) +
				`"description":"`)
			input := prefix + strings.Repeat("x", maxLegacyRefBytes) + `"}}}`
			result := gjson.Parse(CleanJSONSchemaForGeminiResponse(input)).Get("properties.value")
			if result.Get("type").String() != "string" || result.Get("description").String() != "See: large" {
				t.Fatalf(
					"over-budget reference lost the target type or copied its annotation; result length = %d",
					len(result.Raw),
				)
			}
		},
	)
}
