package common

import (
	"bytes"
	"testing"

	"github.com/tidwall/gjson"
)

func TestInteractionsSchemaLocalReferences(t *testing.T) {
	for _, schema := range []string{
		`{ "type":"object", "$defs": {}, "examples":[{"$ref":"#missing"}],"properties":{"$ref":{"type":"number"}} }`,
		`{"$defs":{"x/y~z":{"$anchor":"anchor","type":"integer"}},"allOf":[{"$ref":"#"},` +
			`{"$ref":"#anchor"},{"$ref":"#%2F%24defs%2Fx~1y~0z"}]}`,
		`{"$schema":"http://json-schema.org/draft-07/schema#","definitions":{"x":{"type":"string"}},` +
			`"items":{"$id":"other","$ref":"#/definitions/x"}}`,
		`{"properties":{"a":{"$ref":"external.json#/foo"},"b":{"$ref":"https://example.test/value"}}}`,
	} {
		if result := NormalizeInteractionsSchema(gjson.Parse(schema), false); string(result) != schema {
			t.Fatalf("valid schema changed: %s", result)
		}
	}
	for _, tc := range []struct{ schema, want string }{
		{
			`{"type":"object","description":"a < b","oneOf":[{"\u0024ref":"#/$defs/missing",` +
				`"title":"bad"}],"$defs":{}}`,
			`{"type":"object","description":"a < b"}`,
		},
		{
			`{"oneOf":[{},{"allOf":[{"$ref":"#bad"}]},{"$ref":"#missing","type":"string"}],"not":{"$ref":"#bad"}}`,
			`{"oneOf":[{},{"type":"string"}]}`,
		},
		{
			`{"prefixItems":[{"$ref":"#bad"},{"type":"integer"}],"properties":{"$defs":{},` +
				`"x.y*":{"$ref":"#bad","example":{"$ref":"#keep"}}}}`,
			`{"prefixItems":[{},{"type":"integer"}],"properties":{"$defs":{},"x.y*":{"example":{"$ref":"#keep"}}}}`,
		},
		{
			`{"$defs":{},"properties":{"x":{"$ref":"#/$defs"},"y":{"$ref":"#/$defs/bad"}}}`,
			`{"$defs":{},"properties":{"x":{"$ref":"#/$defs"},"y":{}}}`,
		},
		{
			`{"$defs":{"A":{"$ref":"#bad"}},"items":{"$ref":"#/$defs/A"}}`,
			`{"$defs":{"A":{}},"items":{"$ref":"#/$defs/A"}}`,
		},
		{
			`{"$anchor":"outer","properties":{"sub":{"$id":"https://example.test/s","$anchor":"inner",` +
				`"allOf":[{"$ref":"#outer"},{"$ref":"#inner"}]}}}`,
			`{"$anchor":"outer","properties":{"sub":{"$id":"https://example.test/s","$anchor":"inner",` +
				`"allOf":[{"$ref":"#inner"}]}}}`,
		},
		{
			`{"$id":"https://example.test/s","oneOf":[{"$ref":"#bad"},{"type":"string"}],` +
				`"properties":{"ok":{"$ref":"https://example.test/s#/oneOf/%31"},"bad":{"$ref":"#/oneOf/0"}}}`,
			`{"$id":"https://example.test/s","oneOf":[{"type":"string"}],` +
				`"properties":{"ok":{"$ref":"https://example.test/s#/oneOf/0"},"bad":{}}}`,
		},
	} {
		result := NormalizeInteractionsSchema(gjson.Parse(tc.schema), false)
		if string(result) != tc.want {
			t.Errorf("%s: got %s, want %s", tc.schema, result, tc.want)
		}
		if again := NormalizeInteractionsSchema(gjson.ParseBytes(result), false); !bytes.Equal(again, result) {
			t.Errorf("second normalization changed %s to %s", result, again)
		}
	}
}
func TestInteractionsNativeSchemaSanitization(t *testing.T) {
	const good = `{ "properties": {"a":{"$ref":"#/$defs/t"}}, "$defs":{"t":{"type":"string"}} }`
	const bad = `{"oneOf":[{"$ref":"#missing"}],"type":"object"}`
	request := []byte(
		`{"tools":[{"parameters":` + good + `},` +
			`{"functionDeclarations":[{"parametersJsonSchema":` + bad + `}]},` +
			`{"function_declarations":[{"parameters_json_schema":` + bad + `}]}],` +
			`"input":[{"arguments":` + bad + `}]}`,
	)
	out, err := SanitizeInteractionsToolSchemas(request)
	if err != nil || gjson.GetBytes(out, "tools.0.parameters").Raw != good ||
		gjson.GetBytes(out, "input.0.arguments").Raw != bad {
		t.Fatalf("changed native data: %s, %v", out, err)
	}
	for _, path := range []string{
		"tools.1.functionDeclarations.0.parametersJsonSchema",
		"tools.2.function_declarations.0.parameters_json_schema",
	} {
		if gjson.GetBytes(out, path).Raw != `{"type":"object"}` {
			t.Errorf("%s: %s", path, out)
		}
	}
}
