package management

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/gin-gonic/gin"
)

func TestManagementYAMLStreamEncodingRedactionAndFullFileETag(t *testing.T) {
	text := []byte("# 中文 😀\r\nport: 8317\rclaude-api-key:\n" +
		"  - api-key: 'synthetic-active-secret'\r\n...\r\n# archive\r---\r\n" +
		"claude-api-key:\r\n  - api-key: 'synthetic-archived-secret'\r\nport: 8318\r\n")
	for _, prefix := range [][]byte{nil, {0xef, 0xbb, 0xbf}, {0xff, 0xfe}, {0xfe, 0xff}} {
		h := newConfigBasicTestHandler(t, &config.Config{Port: 8317})
		original := config.PreserveConfigYAMLBOM(prefix, text)
		if err := os.WriteFile(h.configFilePath, original, 0o600); err != nil {
			t.Fatal(err)
		}
		request := func(action gin.HandlerFunc, method string, body []byte, etag string) *httptest.ResponseRecorder {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(method, "/v0/management/config.yaml", bytes.NewReader(body))
			if etag != "" {
				c.Request.Header.Set("If-Match", etag)
			}
			action(c)
			return recorder
		}
		current := request(h.GetConfigYAML, http.MethodGet, nil, "")
		decoded, err := config.YAMLText(current.Body.Bytes())
		if current.Code != http.StatusOK || err != nil || bytes.Contains(
			decoded, []byte("synthetic-active-secret"),
		) || bytes.Contains(decoded, []byte("synthetic-archived-secret")) {
			t.Fatalf("stream redaction failed: %d %v %s", current.Code, err, current.Body)
		}
		etag := current.Header().Get("ETag")
		view := bytes.Replace(decoded, []byte("port: 8317"), []byte("port: 8319"), 1)
		draft := config.PreserveConfigYAMLBOM(prefix, view)
		validation := request(h.ValidateConfigYAML, http.MethodPost, draft, "")
		if validation.Code != http.StatusOK || !strings.Contains(validation.Body.String(), `"valid":true`) {
			t.Fatalf("stream validation: %d %s", validation.Code, validation.Body)
		}
		archiveChanged := append(append([]byte(nil), text...), []byte("# concurrent archive change\r\n")...)
		if err := os.WriteFile(
			h.configFilePath, config.PreserveConfigYAMLBOM(prefix, archiveChanged), 0o600,
		); err != nil {
			t.Fatal(err)
		}
		conflict := request(h.PutConfigYAML, http.MethodPut, draft, etag)
		if conflict.Code != http.StatusPreconditionFailed {
			t.Fatalf("archive-only edit bypassed ETag: %d %s", conflict.Code, conflict.Body)
		}
		current = request(h.GetConfigYAML, http.MethodGet, nil, "")
		decoded, err = config.YAMLText(current.Body.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		draft = config.PreserveConfigYAMLBOM(
			prefix, bytes.Replace(decoded, []byte("port: 8317"), []byte("port: 8319"), 1),
		)
		saved := request(h.PutConfigYAML, http.MethodPut, draft, current.Header().Get("ETag"))
		if saved.Code != http.StatusOK {
			t.Fatalf("save stream: %d %s", saved.Code, saved.Body)
		}
		got, err := os.ReadFile(h.configFilePath)
		if err != nil {
			t.Fatal(err)
		}
		want := config.PreserveConfigYAMLBOM(
			prefix, bytes.Replace(archiveChanged, []byte("port: 8317"), []byte("port: 8319"), 1),
		)
		if !bytes.Equal(got, want) {
			t.Fatalf("save changed untouched raw bytes for %x\ngot=%q\nwant=%q", prefix, got, want)
		}
		loaded, err := config.LoadConfig(h.configFilePath)
		if err != nil || loaded.Port != 8319 {
			t.Fatalf("active document after save: %v", err)
		}
	}
}

func TestConfigYAMLRestoresOriginalScalarSpelling(t *testing.T) {
	for _, secret := range []string{
		"api-keys:\r\n  - >\r\n    synthetic first\r    synthetic second\r\n",
		"api-keys:\n  - !!str\n    'synthetic '' multiline\n    key'\r\n",
		"api-keys:\n  - !<tag:example.invalid,2026:fixture> 'synthetic key'\r\n",
		"plugins:\r\n  configs:\n    sample:\r      access-token: |+ # retained comment\r\n" +
			"        synthetic first\r        synthetic second\n\n",
	} {
		text := []byte("# 中文 😀\r\nport: 8317\r" + secret)
		for _, prefix := range [][]byte{nil, {0xef, 0xbb, 0xbf}, {0xff, 0xfe}, {0xfe, 0xff}} {
			source := config.PreserveConfigYAMLBOM(prefix, text)
			redacted, err := redactConfigYAML(source)
			if err != nil {
				t.Fatalf("redact scalar spelling: %v", err)
			}
			view, err := config.YAMLText(redacted)
			if err != nil || bytes.Contains(view, []byte("synthetic")) {
				t.Fatalf("secret was not redacted: %v", err)
			}
			draft := config.PreserveConfigYAMLBOM(
				prefix, bytes.Replace(view, []byte("port: 8317"), []byte("port: 8319"), 1),
			)
			restored, err := restoreConfigYAMLPlaceholders(draft, source)
			want := config.PreserveConfigYAMLBOM(
				prefix, bytes.Replace(text, []byte("port: 8317"), []byte("port: 8319"), 1),
			)
			if err != nil || !bytes.Equal(restored, want) {
				t.Fatalf("scalar spelling changed for %x: %v\ngot=%q\nwant=%q", prefix, err, restored, want)
			}
		}
	}
}

func TestClaudeCloakTTLLeafPatchPreservesHiddenFields(t *testing.T) {
	h := newConfigListTestHandler(
		t, &config.Config{
			ClaudeKey: []config.ClaudeKey{
				{
					APIKey: "synthetic-key",
					Cloak:  &config.CloakConfig{Mode: "always", CacheTTL: "1h", SensitiveWords: []string{"word"}},
				},
			},
		},
	)
	for _, step := range []struct {
		body   string
		status int
		ttl    string
	}{
		{`{"index":0,"value":{"cloak":{"strict-mode":true}}}`, http.StatusOK, "1h"},
		{`{"index":0,"value":{"cloak":{"cache-ttl":" 5M "}}}`, http.StatusOK, "5m"},
		{`{"index":0,"value":{"cloak":{"cache-ttl":"30m"}}}`, http.StatusBadRequest, "5m"},
		{`{"index":0,"value":{"cloak":{"cache-ttl":""}}}`, http.StatusOK, ""},
	} {
		response := runConfigListRequest(h.PatchClaudeKey, http.MethodPatch, "/claude-api-key", step.body)
		if response.Code != step.status {
			t.Fatalf("TTL patch status=%d %s", response.Code, response.Body)
		}
		data, err := os.ReadFile(h.configFilePath)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := config.ParseConfigBytes(data)
		if err != nil {
			t.Fatal(err)
		}
		for _, cfg := range []*config.Config{h.configSnapshot(), loaded} {
			cloak := cfg.ClaudeKey[0].Cloak
			if cloak == nil || cloak.CacheTTL != step.ttl || cloak.Mode != "always" || len(cloak.SensitiveWords) != 1 {
				t.Fatalf("TTL patch lost hidden settings: %+v", cloak)
			}
		}
	}
}
