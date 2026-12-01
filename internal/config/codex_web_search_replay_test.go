package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestCodexWebSearchReplayConfigBounds(t *testing.T) {
	var config SDKConfig
	if err := yaml.Unmarshal(
		[]byte(`client: {codex: {web-search-result-cache: {enabled: true, ttl: 30, limit: 7}}}`), &config,
	); err != nil {
		t.Fatal(err)
	}
	option := config.Client.Codex.WebSearchResultCache
	ttl, limit, err := option.Bounds()
	if !option.Enabled || ttl != 30*time.Second || limit != 7 || err != nil {
		t.Fatalf("YAML bounds = %t, %s, %d, %v", option.Enabled, ttl, limit, err)
	}
	if err := json.Unmarshal([]byte(`{"enabled":true,"ttl":"2m"}`), &option); err != nil {
		t.Fatal(err)
	}
	ttl, limit, err = option.Bounds()
	if !option.Enabled || ttl != 2*time.Minute || limit != 1024 || err != nil {
		t.Fatalf("JSON bounds = %t, %s, %d, %v", option.Enabled, ttl, limit, err)
	}
	for _, text := range []string{
		`{enabled: "true"}`, `{ttl: "25h"}`, `{ttl: -1}`, `{limit: 1025}`, `{limit: -1}`, `{other: null}`,
		`{limit: 1, limit: 2}`,
	} {
		if err := yaml.Unmarshal([]byte(text), &option); err == nil {
			t.Errorf("accepted invalid YAML %s", text)
		}
	}
	for _, text := range []string{`{"ttl":-1}`, `{"ttl":0.5}`, `{"limit":1025}`, `{"other":null}`} {
		if err := json.Unmarshal([]byte(text), &option); err == nil {
			t.Errorf("accepted invalid JSON %s", text)
		}
	}
	encoded, err := json.Marshal(CodexClientConfig{})
	if err != nil || strings.Contains(string(encoded), "web-search-result-cache") {
		t.Fatalf("default serialized an explicit cache: %s, %v", encoded, err)
	}
}
