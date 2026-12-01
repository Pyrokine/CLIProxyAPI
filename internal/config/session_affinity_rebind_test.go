package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSessionAffinityRebindConfigRoundTrip(t *testing.T) {
	for _, policy := range []string{"", "any", "quota", "never"} {
		t.Run(
			"policy="+policy, func(t *testing.T) {
				source := []byte("routing:\n  claude-code-session-affinity: true # retained\n")
				if policy != "" {
					source = append(source, "  session-affinity-rebind-on: "+policy+"\n"...)
				}
				cfg, err := ParseConfigBytes(source)
				if err != nil || !cfg.Routing.SessionAffinity || cfg.Routing.SessionAffinityRebindOn != policy {
					t.Fatalf("parse policy %q: %v", policy, err)
				}
				encoded, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				var decoded Config
				if err := json.Unmarshal(
					encoded, &decoded,
				); err != nil || decoded.Routing.SessionAffinityRebindOn != policy {
					t.Fatalf("JSON policy %q: %v", decoded.Routing.SessionAffinityRebindOn, err)
				}
				file := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(file, source, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := SaveConfigPreserveComments(file, cfg); err != nil {
					t.Fatal(err)
				}
				loaded, err := LoadConfig(file)
				if err != nil || !loaded.Routing.SessionAffinity || loaded.Routing.SessionAffinityRebindOn != policy {
					t.Fatalf("load saved policy %q: %v", policy, err)
				}
				written, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(
					string(written), "claude-code-session-affinity",
				) || !strings.Contains(string(written), "# retained") {
					t.Fatalf("save lost routing migration or comment:\n%s", written)
				}
			},
		)
	}
}

func TestSessionAffinityRebindConfigRejectsMalformedPolicy(t *testing.T) {
	const yamlKey = "routing:\n  session-affinity-rebind-on: "
	for _, value := range []string{
		"typo", "ANY", `" quota "`, `""`, "null", "true", "42", `["never"]`, `{"mode":"any"}`,
	} {
		t.Run(
			"yaml="+value, func(t *testing.T) {
				_, err := ParseConfigBytes([]byte(yamlKey + value + "\n"))
				if err == nil || !strings.Contains(err.Error(), "session-affinity-rebind-on") {
					t.Fatalf("ParseConfigBytes error = %v", err)
				}
			},
		)
	}
	for _, value := range []string{`"other"`, `"NEVER"`, `""`, "null", "false", "9", `[]`, `{}`} {
		t.Run(
			"json="+value, func(t *testing.T) {
				var cfg Config
				err := json.Unmarshal([]byte(`{"routing":{"session-affinity-rebind-on":`+value+`}}`), &cfg)
				if err == nil || !strings.Contains(err.Error(), "session-affinity-rebind-on") {
					t.Fatalf("JSON config error = %v", err)
				}
			},
		)
	}
}

func TestSessionAffinityRebindSaveResetsInheritedPolicy(t *testing.T) {
	const source = (("defaults: &defaults\n  session-affinity-rebind-on: quota\n\nrouting:\n  " +
		"<<: *defaults\n  session-affinity: ") +
		"true\n")
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil || cfg.Routing.SessionAffinityRebindOn != "quota" {
		t.Fatalf("load inherited policy: %v", err)
	}
	cfg.Routing.SessionAffinityRebindOn = ""
	if err := SaveConfigPreserveComments(file, cfg); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var policy configRoutingPolicyFixture
	if err := yaml.Unmarshal(updated, &policy); err != nil || policy.Defaults.RebindOn != "quota" ||
		policy.Routing.RebindOn != "any" {
		t.Fatalf("save did not reset routing policy without changing the shared default: %v\n%s", err, updated)
	}
	cfg.Routing.SessionAffinityRebindOn = "invalid"
	if err := SaveConfigPreserveComments(file, cfg); err == nil {
		t.Fatal("saved an invalid policy")
	}
	after, err := os.ReadFile(file)
	if err != nil || string(after) != string(updated) {
		t.Fatalf("invalid save changed the file: %v", err)
	}
}

type configRoutingPolicyFixture struct {
	Defaults struct {
		RebindOn string `yaml:"session-affinity-rebind-on"`
	} `yaml:"defaults"`
	Routing struct {
		RebindOn string `yaml:"session-affinity-rebind-on"`
	} `yaml:"routing"`
}
