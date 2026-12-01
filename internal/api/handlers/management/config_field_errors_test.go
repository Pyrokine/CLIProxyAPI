package management

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

func TestCredentialPartValidationIdentifiesActualField(t *testing.T) {
	for _, test := range []struct{ field, value string }{{"max-part-bytes", "512"}, {"max-part-count", "65"}} {
		t.Run(
			test.field, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				const original = "port: 8317\n"
				if err := os.WriteFile(path, []byte(original), 0600); err != nil {
					t.Fatal(err)
				}
				h := NewHandler(&config.Config{Port: 8317}, path, nil, withEnvSecret(""))
				t.Cleanup(func() { _ = h.Close() })
				body := original + "credential-in-flight:\n  " + test.field + ": " + test.value + "\n"
				want := "credential-in-flight." + test.field
				validation := runConfigListRequest(h.ValidateConfigYAML, http.MethodPost, "/config/validate", body)
				var result struct {
					Valid  bool                    `json:"valid"`
					Errors []configValidationError `json:"errors"`
				}
				if err := json.Unmarshal(validation.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if validation.Code != http.StatusOK || result.Valid || len(result.Errors) != 1 ||
					result.Errors[0].Field != want {
					t.Fatalf("validation status=%d body=%s", validation.Code, validation.Body.String())
				}
				saved := runConfigListRequest(h.PutConfigYAML, http.MethodPut, "/config.yaml", body)
				var failure struct {
					Field string `json:"field"`
				}
				if err := json.Unmarshal(saved.Body.Bytes(), &failure); err != nil {
					t.Fatal(err)
				}
				if saved.Code != http.StatusUnprocessableEntity || failure.Field != want {
					t.Fatalf("save status=%d body=%s", saved.Code, saved.Body.String())
				}
				data, err := os.ReadFile(path)
				if err != nil || string(data) != original {
					t.Fatalf("config=%q error=%v", data, err)
				}
			},
		)
	}
}

func TestInvalidPayloadReplacementRegexRejectedByValidateAndSave(t *testing.T) {
	const original = "port: 8317\n"
	const regexField = "payload.replace[0].replacements[1].pattern"
	const pattern = "[fixture-private-pattern"
	const replacement = "fixture-private-replacement"
	const validRule = (("payload:\n  replace:\n    - target: {role: user, all: true}\n      " +
		"replacements:\n        - fixture-text: ") +
		"\"\"\n")
	body := original + validRule + "        - {pattern: '" + pattern + "', replacement: '" + replacement + "'}\n"
	h := newConfigBasicTestHandler(t, &config.Config{Port: 8317})
	if err := os.WriteFile(h.configFilePath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	validate := runConfigListRequest(h.ValidateConfigYAML, http.MethodPost, "/config.yaml/validate", body)
	var result struct {
		Valid  bool                    `json:"valid"`
		Errors []configValidationError `json:"errors"`
	}
	if err := json.Unmarshal(validate.Body.Bytes(), &result); err != nil || validate.Code != http.StatusOK ||
		result.Valid || len(result.Errors) != 1 || result.Errors[0].Field != regexField {
		t.Fatalf("invalid regex validation = %d %s, %v", validate.Code, validate.Body, err)
	}
	save := runConfigListRequest(h.PutConfigYAML, http.MethodPut, "/config.yaml", body)
	if save.Code != http.StatusUnprocessableEntity || !strings.Contains(save.Body.String(), regexField) {
		t.Fatalf("invalid regex save = %d %s", save.Code, save.Body)
	}
	for _, response := range []string{validate.Body.String(), save.Body.String()} {
		if strings.Contains(response, pattern) || strings.Contains(response, replacement) {
			t.Fatal("regex error response disclosed rule text")
		}
	}
	data, err := os.ReadFile(h.configFilePath)
	if err != nil || string(data) != original {
		t.Fatalf("invalid regex changed config: %v", err)
	}
	good := runConfigListRequest(h.PutConfigYAML, http.MethodPut, "/config.yaml", original+validRule)
	if good.Code != http.StatusOK || len(h.configSnapshot().Payload.Replace) != 1 {
		t.Fatalf("valid literal deletion rejected: %d %s", good.Code, good.Body)
	}
	if value, ok := h.configSnapshot().Payload.Replace[0].Replacements[0]["fixture-text"]; !ok || value != "" {
		t.Fatal("save lost the explicitly empty replacement")
	}
}
