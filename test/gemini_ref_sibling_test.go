package test

import (
	"testing"

	geminicommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/common"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestGeminiToolDeclarationSchemaModes(t *testing.T) {
	const schema = `{"type":"object","$defs":{"count":{"type":"integer","maximum":9007199254740993}},"properties":{
		"count":{"$ref":"#/$defs/count","minimum":7},
		"choice":{"anyOf":[{"type":"string"},{"type":"boolean"}]}
	}}`
	const nativeChecksRoot = "tools.0.functionDeclarations.0.parametersJsonSchema"
	source := []byte(`{"input":"fixture","tools":[{"type":"function","name":"lookup","parameters":` + schema + `}]}`)
	out, err := sdktranslator.TranslateRequestChecked(
		t.Context(), sdktranslator.FormatOpenAIResponse,
		sdktranslator.FormatGemini, "gemini-test", source, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	nativeChecks := map[string]string{
		"$defs.count.maximum":            "9007199254740993",
		"properties.count.$ref":          `"#/$defs/count"`,
		"properties.count.minimum":       "7",
		"properties.choice.anyOf.0.type": `"string"`,
		"properties.choice.anyOf.1.type": `"boolean"`,
	}
	for path, want := range nativeChecks {
		if got := gjson.GetBytes(out, nativeChecksRoot+"."+path).Raw; got != want {
			t.Errorf("native %s = %s, want %s; request=%s", path, got, want, out)
		}
	}

	const legacyRoot = "tools.0.functionDeclarations.0.parameters"
	legacyInput := []byte(`{"tools":[{"functionDeclarations":[{"name":"lookup","parameters":` + schema + `}]}]}`)
	legacy := geminicommon.CleanToolSchemas(legacyInput)
	legacyChecks := map[string]string{
		"$defs":                    "",
		"properties.count.$ref":    "",
		"properties.count.type":    `"integer"`,
		"properties.count.minimum": "7",
		"properties.count.maximum": "9007199254740993",
	}
	for path, want := range legacyChecks {
		if got := gjson.GetBytes(legacy, legacyRoot+"."+path).Raw; got != want {
			t.Errorf("legacy %s = %s, want %s; request=%s", path, got, want, legacy)
		}
	}
}
