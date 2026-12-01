package registry

import (
	"encoding/json"
	"testing"
)

func TestDecodeCatalogSource(t *testing.T) {
	source := []byte(`{
        "models": [{"prompt": {"$text": ["Leading ", "space\n", "{{placeholder}}", " trailing "]}}],
        "name": "literal",
        "rate": 0.01234567890123456789,
        "optional": null
    }`)
	result, err := DecodeCatalogSource(source)
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Models   []struct{ Prompt string }
		Name     string
		Rate     json.Number
		Optional json.RawMessage
	}
	if err = json.Unmarshal(result, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Models) != 1 || data.Models[0].Prompt != "Leading space\n{{placeholder}} trailing " {
		t.Fatalf("prompt changed: %s", result)
	}
	if data.Name != "literal" || data.Rate.String() != "0.01234567890123456789" || string(data.Optional) != "null" {
		t.Fatalf("original fields changed: %s", result)
	}
}

func TestDecodeCatalogSourceRejectsInvalidFragments(t *testing.T) {
	for _, source := range []string{
		`null`,
		`{} {}`,
		`{"field": {"$text": []}}`,
		`{"field": {"$text": "not an array"}}`,
		`{"field": {"$text": ["text", 3]}}`,
		`{"field": {"$text": ["text"], "other": true}}`,
	} {
		if _, err := DecodeCatalogSource([]byte(source)); err == nil {
			t.Errorf("accepted a malformed catalog source: %s", source)
		}
	}
}
