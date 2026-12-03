package registry

import "testing"

func TestFirstAvailableModelUsesCanonicalIDAndStableOrder(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient(
		"fixture", "gemini", []*ModelInfo{
			{ID: "unknown-date"}, {ID: "latest-b", Created: 4}, {ID: "latest-a", Created: 4}, {ID: "older", Created: 2},
		},
	)
	for _, handler := range []string{"openai", "claude", "gemini"} {
		id, err := r.GetFirstAvailableModel(handler)
		if err != nil || id != "latest-a" {
			t.Fatalf("%s: model = %q, error = %v", handler, id, err)
		}
	}
}
