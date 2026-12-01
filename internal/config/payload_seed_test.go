package config

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestPayloadReplaceEmptyValueAndConfigSnapshot(t *testing.T) {
	input := []byte(`port: 8317
codex-siwc-client-id: " oaiapp_fixture "
payload:
  replace:
    - models: [{name: "fixture-*"}]
      target: {role: user, positions: [1]}
      replacements:
        - fixture-text: ""
        - pattern: "[fixture-invalid"
          replacement: "fixture-private"
    - target: {paths: ["messages.0.content"]}
      replacements: [{pattern: "fixture.+", replacement: ""}]
`)
	parsed, err := ParseConfigBytes(input)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.CodexSIWCClientID != "oaiapp_fixture" {
		t.Fatalf("SIWC client ID = %q", parsed.CodexSIWCClientID)
	}
	warnings := strings.Join(ValidateConfig(parsed), "\n")
	if !strings.Contains(warnings, "payload.replace[0].replacements[1]") || strings.Contains(warnings, "fixture-") {
		t.Fatalf("regex warning = %q", warnings)
	}
	cloned, err := Clone(parsed)
	if err != nil {
		t.Fatal(err)
	}
	cloned.Payload.Replace[0].Replacements[0]["fixture-text"] = "mutated"
	if got := parsed.Payload.Replace[0].Replacements[0]["fixture-text"]; got != "" {
		t.Fatalf("snapshot replacement mutated to %q", got)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, input, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfigPreserveComments(path, parsed); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.CodexSIWCClientID != parsed.CodexSIWCClientID || len(loaded.Payload.Replace) != 2 {
		t.Fatal("YAML save changed the configuration contract")
	}
	first, last := loaded.Payload.Replace[0], loaded.Payload.Replace[1]
	from, to, regex, err := first.Replacements[0].Resolve()
	if err != nil || from != "fixture-text" || to != "" || regex || !slices.Equal(first.Target.Positions, []int{1}) {
		t.Fatalf("literal replacement = %q %q %v %v", from, to, regex, err)
	}
	from, to, regex, err = last.Replacements[0].Resolve()
	if err != nil || from != "fixture.+" || to != "" || !regex || !slices.Equal(
		last.Target.Paths, []string{"messages.0.content"},
	) {
		t.Fatalf("regex replacement = %q %q %v %v", from, to, regex, err)
	}
	empty, err := ParseConfigBytes([]byte("{}\n"))
	if err != nil || empty.CodexSIWCClientID != "" {
		t.Fatalf("missing SIWC ID: %v", err)
	}
}

func TestPayloadReplaceRejectsAmbiguousOrImplicitTargets(t *testing.T) {
	for _, target := range []string{
		`{role: user}`, `{role: user, all: true, positions: [1]}`, `{role: user, positions: [1.2]}`,
		`{role: user, positions: [0]}`, `{role: unknown, all: true}`, `{paths: []}`, `{paths: [10]}`,
		`{paths: [content], role: user}`, `{paths: [""]}`, `null`,
	} {
		input := "payload:\n  replace:\n    - target: " + target + "\n      replacements: [{fixture: \"\"}]\n"
		if _, err := ParseConfigBytes([]byte(input)); err == nil {
			t.Errorf("accepted target %s", target)
		}
	}
	for _, replacement := range []string{
		`{fixture: null}`, `{fixture: 123}`, `{fixture: true}`, `{"": ""}`, `{pattern: "x", to: ""}`,
	} {
		input := "payload:\n  replace:\n    - target: {paths: [content]}\n      replacements: [" + replacement + "]\n"
		if _, err := ParseConfigBytes([]byte(input)); err == nil {
			t.Errorf("accepted replacement %s", replacement)
		}
	}
}

func TestPrepareRemoteConfigProtectsScalarAndPreservesComments(t *testing.T) {
	const plain = "fixture-bootstrap-password"
	input := []byte(
		"# retained fixture\nport: 8317\nremote-management:\n  secret-key: '" + plain + "' # retained note\n",
	)
	prepared, cfg, err := PrepareRemoteConfig(input, false)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(input, []byte(plain)) || bytes.Contains(prepared, []byte(plain)) ||
		!bytes.Contains(prepared, []byte("# retained fixture")) || !bytes.Contains(
		prepared, []byte("# retained note"),
	) {
		t.Fatal("seed lost comments or retained the plaintext management secret")
	}
	if cfg.Port != 8317 || bcrypt.CompareHashAndPassword([]byte(cfg.RemoteManagement.SecretKey), []byte(plain)) != nil {
		t.Fatal("seed returned an invalid config or management key hash")
	}
	reused, loaded, err := PrepareRemoteConfig(prepared, false)
	if err != nil || !bytes.Equal(
		prepared, reused,
	) || loaded.RemoteManagement.SecretKey != cfg.RemoteManagement.SecretKey {
		t.Fatalf("existing hash changed: %v", err)
	}
	if _, empty, err := PrepareRemoteConfig(nil, true); err != nil || empty.Port != 0 {
		t.Fatalf("cloud standby config: %v", err)
	}
	for _, invalid := range [][]byte{
		[]byte("port: 8317\n---\nbreak: secret\n"),
		[]byte("config-version: 8\n"),
		[]byte("port: 100000\n"),
		[]byte("remote-management: {secret-key: \"$2b$invalid\"}\n"),
		[]byte("remote-management: {secret-key: &x " + plain + "}\ncopy: *x\n"),
		[]byte("remote-management: {secret-key: " + plain + "}\ncopy: 'prefix " + plain + "'\n"),
		[]byte("api-keys: [" + RedactedConfigValuePrefix + "fixture__]\n"),
		[]byte("api-keys: [\"\\u005f" + RedactedConfigValuePrefix[1:] + "fixture__\"]\n"),
		{0xff, 0xfe, 0x00},
	} {
		if prepared, _, err := PrepareRemoteConfig(
			invalid, false,
		); err == nil || prepared != nil || strings.Contains(err.Error(), plain) {
			t.Fatalf("unsafe seed accepted or disclosed contents: %v", err)
		}
	}
}
