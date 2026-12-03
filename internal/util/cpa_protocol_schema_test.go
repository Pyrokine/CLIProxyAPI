package util

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestCPAProtocolSchemaRequiredDedupePreservesLiteralValues(t *testing.T) {
	input := `{"type":"object","properties":{"":{"type":"string"},"nested":{"type":"object",` +
		`"properties":{"q.x":{"type":"integer"}},"required":["q.x","q.x"]}},"required":` +
		`["","nested",""],"default":{"required":["x","x"]}}`
	out := gjson.Parse(CleanJSONSchemaForGeminiJSONSchema(input))
	for path, want := range map[string]string{
		"required":                   `["","nested"]`,
		"properties.nested.required": `["q.x"]`, "default.required": `["x","x"]`,
	} {
		if got := out.Get(path).Raw; got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
}

func TestCPAProtocolLegacySchemaRejectsEmptyEnumValuesWithoutChangingNativeSchema(t *testing.T) {
	input := `{"type":"object","properties":{"mode":{"type":"string","enum":[""," ",null,"enabled"]}}}`
	legacy := gjson.Parse(CleanJSONSchemaForGemini(input)).Get("properties.mode")
	if legacy.Get("enum").Raw != `["enabled"]` || !legacy.Get("nullable").Bool() ||
		!strings.Contains(legacy.Get("description").String(), `Empty string "" allowed`) {
		t.Fatalf("unexpected projected enum: %s", legacy.Raw)
	}
	native := gjson.Parse(CleanJSONSchemaForGeminiJSONSchema(input)).Get("properties.mode")
	if native.Get("enum").Raw != `[""," ",null,"enabled"]` {
		t.Fatalf("native JSON Schema enum changed: %s", native.Raw)
	}
}
