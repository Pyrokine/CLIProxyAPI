package interactions

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestInteractionsCodexTierAliasPriority(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{`"service_tier":"FAST","generation_config":{"service_tier":"ultrafast"}`, "priority"},
		{`"service_tier":null,"generationConfig":{"serviceTier":" ULTRAFAST "}`, "ultrafast"},
		{`"service_tier":3,"generation_config":{"service_tier":false,"serviceTier":"fast"}`, "priority"},
		{
			`"service_tier":"default","generation_config":{"service_tier":"bad"},` +
				`"generationConfig":{"service_tier":"priority"}`,
			"priority",
		},
		{`"generation_config":{"service_tier":7}`, ""},
	} {
		out, err := convertInteractionsRequestToCodexChecked(
			"fixture", []byte(`{"input":"hello",`+tc.fields+`}`), false,
		)
		value := gjson.GetBytes(out, "service_tier")
		if err != nil || value.Str != tc.want || tc.want == "" && value.Exists() {
			t.Fatalf("%s -> %s,%v", tc.fields, out, err)
		}
	}
}
