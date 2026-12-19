package util

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGeminiSchemaNullAndMixedRequired(t *testing.T) {
	const schema = `{"type":"object","properties":{"field":{"anyOf":[{"type":["null"]},` +
		`{"type":"string"},{"type":"null"}]},` +
		`"other":{"type":["null"]},"1":{"type":5,"items":{"type":3}}},"required":["field",1,"field",null]}`
	for _, clean := range []func(string) string{
		CleanJSONSchemaForAntigravity, CleanJSONSchemaForGemini, CleanJSONSchemaForGeminiJSONSchema,
	} {
		result := gjson.Parse(clean(schema))
		if result.Get("required").Raw != `["field"]` {
			t.Fatal(result.Raw)
		}
	}
	result := gjson.Parse(CleanJSONSchemaForAntigravity(schema))
	if result.Get("properties.field.type").Str != "string" || result.Get("properties.other.type").Str != "null" ||
		result.Get(
			"properties.1.items.type",
		).Str != "integer" ||
		!strings.Contains(result.Get("properties.field.description").Str, "Accepts: null | string") {
		t.Fatal(result.Raw)
	}
}

func TestClaudeSchemaUnionPreservesRootAndExactValues(t *testing.T) {
	const schema = `{"properties":{"action":{"type":"string"},"pin":{"enum":[1]}},"oneOf":[` +
		`{"properties":{"action":{"const":"read","enum":["read","other"]},` +
		`"pin":{"enum":[2]},"id":{"type":"integer","enum":[9007199254740992,1]},` +
		`"opt":{"type":"string","minLength":4}}},` +
		`{"properties":{"action":{"const":"write"},"pin":{},"id":{"type":"integer",` +
		`"enum":[1.0,9007199254740993]},"opt":{"type":"boolean"}}}]}`
	props := gjson.GetBytes(NormalizeClaudeToolInputSchema([]byte(schema)), "properties")
	if props.Get("action.enum").Raw != `["read","write"]` || props.Get("action.type").Str != "string" ||
		props.Get("pin.enum").Raw != `[1]` ||
		props.Get("id.enum").Raw != `[9007199254740992,1,9007199254740993]` ||
		props.Get("opt.type").Raw != `["string","boolean"]` ||
		props.Get("opt.minLength").Exists() {
		t.Fatal(props.Raw)
	}
}
