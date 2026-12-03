package config

import (
	"slices"
	"testing"
)

func TestNormalizeOAuthChannelCollisions(t *testing.T) {
	cfg := &Config{
		OAuthModelAlias: map[string][]OAuthModelAlias{
			" VERTEX ": {{Name: "model-a", Alias: "first"}, {Name: "model-b", Alias: "second"}},
			"vertex":   {{Name: "duplicate", Alias: "FIRST"}, {Name: "model-c", Alias: "third"}},
		},
		OAuthSettings: map[string][]OAuthModelSetting{
			" VERTEX ": {{Name: "model-a", OpenAPI: new(false)}, {Name: "model-b"}},
			"vertex":   {{Name: "model-a", OpenAPI: new(true)}},
		},
		OAuthRequestScopedErrors: map[string][]RequestScopedErrorRule{
			" VERTEX ": {{Status: 400, Match: []string{" request-a "}, Action: " STOP "}},
			"vertex":   {{Status: 400, Match: []string{"request-b"}, Action: "continue"}},
		},
	}
	cfg.SanitizeOAuthModelAlias()
	cfg.SanitizeOAuthSettings()
	cfg.SanitizeOAuthRequestScopedErrors()
	aliases := cfg.OAuthModelAlias["vertex"]
	if len(aliases) != 3 || aliases[0].Name != "model-a" || aliases[1].Alias != "second" ||
		aliases[2].Alias != "third" {
		t.Fatalf("normalized aliases = %#v", aliases)
	}
	settings := cfg.OAuthSettings["vertex"]
	if len(settings) != 2 || settings[0].Name != "model-b" || settings[1].Name != "model-a" ||
		settings[1].OpenAPI == nil ||
		!*settings[1].OpenAPI {
		t.Fatalf("normalized settings = %#v", settings)
	}
	rules := cfg.OAuthRequestScopedErrors["vertex"]
	if len(rules) != 2 || rules[0].Action != "stop" || !slices.Equal(rules[0].Match, []string{"request-a"}) ||
		rules[1].Action != "continue" {
		t.Fatalf("normalized request errors = %#v", rules)
	}
	excluded := NormalizeOAuthExcludedModels(
		map[string][]string{
			" VERTEX ": {"Alpha", "Beta"},
			"vertex":   {"alpha", "Gamma"},
		},
	)
	if len(excluded) != 1 || !slices.Equal(excluded["vertex"], []string{"Alpha", "Beta", "Gamma"}) {
		t.Fatalf("normalized exclusions = %#v", excluded)
	}
}
