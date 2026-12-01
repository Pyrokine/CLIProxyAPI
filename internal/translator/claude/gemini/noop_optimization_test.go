package gemini

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestNormalizeClaudeToolSchemaPreservesCanonicalSchema(t *testing.T) {
	input := []byte((`{"type":"object","properties":{"value":{"type":"string"}},"additionalProperties":false,"` +
		`$schema":"http://json-schema.org/draft-07/schema#"}`))

	output := normalizeClaudeToolSchema(gjson.ParseBytes(input), false)

	if string(output) != string(input) {
		t.Fatalf("canonical schema changed:\n got: %s\nwant: %s", output, input)
	}
}

func TestNormalizeClaudeToolSchemaCorrectsWrongTypes(t *testing.T) {
	input := []byte(`{"type":"object","additionalProperties":"false","$schema":123}`)

	output := normalizeClaudeToolSchema(gjson.ParseBytes(input), false)

	if additionalProperties := gjson.GetBytes(
		output, "additionalProperties",
	); additionalProperties.Type != gjson.False {
		t.Fatalf("additionalProperties = %s, want false", additionalProperties.Raw)
	}
	if schema := gjson.GetBytes(
		output, "$schema",
	); schema.Type != gjson.String || schema.String() != "http://json-schema.org/draft-07/schema#" {
		t.Fatalf("$schema = %s, want canonical string", schema.Raw)
	}
}
