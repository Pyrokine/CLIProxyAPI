package registry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// DecodeCatalogSource restores strings from $text fragments in built-in catalog sources.
func DecodeCatalogSource(source []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(source))
	decoder.UseNumber()
	var catalog map[string]any
	if err := decoder.Decode(&catalog); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF || catalog == nil {
		return nil, fmt.Errorf("expected one catalog object")
	}
	data, err := expandCatalogText(catalog)
	if err != nil {
		return nil, err
	}
	return json.Marshal(data)
}

func expandCatalogText(data any) (any, error) {
	switch value := data.(type) {
	case map[string]any:
		if text, ok := value["$text"]; ok {
			parts, ok := text.([]any)
			if len(value) != 1 || !ok || len(parts) == 0 {
				return nil, fmt.Errorf("catalog $text must be a nonempty array of strings in a single-key object")
			}
			var joined strings.Builder
			for _, part := range parts {
				fragment, ok := part.(string)
				if !ok {
					return nil, fmt.Errorf("catalog $text fragment must be a string")
				}
				joined.WriteString(fragment)
			}
			return joined.String(), nil
		}
		for key, child := range value {
			result, err := expandCatalogText(child)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			value[key] = result
		}
	case []any:
		for i, child := range value {
			result, err := expandCatalogText(child)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			value[i] = result
		}
	}
	return data, nil
}
