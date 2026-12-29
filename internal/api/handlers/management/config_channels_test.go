package management

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"gopkg.in/yaml.v3"
)

func TestChannelAPIFormatRoundTrip(t *testing.T) {
	const path = "/openai-compatibility"
	h := newConfigListTestHandler(t, &config.Config{})
	body := `[{"name":"north","base-url":"https://fixture.invalid/v1","api-format":"responses",` +
		`"models":[{"name":"text","api-format":"chat"},{"name":"other"}]}]`
	if rec := runConfigListRequest(h.PutOpenAICompat, http.MethodPut, path, body); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	check := func(channel, model config.OpenAIAPIFormat) {
		t.Helper()
		rec := runConfigListRequest(h.GetOpenAICompat, http.MethodGet, path, "")
		var response config.Config
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		loaded, err := config.LoadConfig(h.configFilePath)
		if err != nil {
			t.Fatal(err)
		}
		stored := loaded.OpenAICompatibility
		if len(stored) != 1 || stored[0].APIFormat != channel || len(stored[0].Models) != 2 ||
			stored[0].Models[0].APIFormat != model || stored[0].Models[1].APIFormat != "" {
			t.Fatalf("stored protocol: want %s/%s", channel, model)
		}
		entries := response.OpenAICompatibility
		if len(entries) != 1 || entries[0].APIFormat != channel || len(entries[0].Models) != 2 ||
			entries[0].Models[0].APIFormat != model || entries[0].Models[1].APIFormat != "" {
			t.Fatalf("unexpected channel: %s", rec.Body.String())
		}
	}
	check("responses", "chat")
	patch := `{"index":0,"value":{"api-format":"chat","models":[{"name":"text","api-format":"responses"},` +
		`{"name":"other"}]}}`
	if rec := runConfigListRequest(h.PatchOpenAICompat, http.MethodPatch, path, patch); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	check("chat", "responses")
	for _, value := range []string{`"api-format":"invalid"`, `"models":[{"name":"text","api-format":"invalid"}]`} {
		invalid := `{"index":0,"value":{` + value + `}}`
		rec := runConfigListRequest(h.PatchOpenAICompat, http.MethodPatch, path, invalid)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid format: %d %s", rec.Code, rec.Body.String())
		}
		check("chat", "responses")
	}
	inherit := `{"index":0,"value":{"models":[{"name":"text"},{"name":"other"}]}}`
	if rec := runConfigListRequest(h.PatchOpenAICompat, http.MethodPatch, path, inherit); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	check("chat", "")
	var entry config.OpenAICompatibility
	if err := yaml.Unmarshal([]byte("models: [{name: text, api-format: invalid}]"), &entry); err == nil {
		t.Fatal("invalid YAML model protocol accepted")
	}
}

func TestChannelCodexTransportReadback(t *testing.T) {
	h := newConfigListTestHandler(
		t, &config.Config{
			CodexKey: []config.CodexKey{
				{
					APIKey: "fixture", BaseURL: "https://fixture.invalid/v1",
				},
			},
		},
	)
	for _, ws := range []bool{true, false} {
		for _, convert := range []bool{true, false} {
			body := fmt.Sprintf(`{"index":0,"value":{"websockets":%t,"http-to-websockets":%t}}`, ws, convert)
			if rec := runConfigListRequest(h.PatchCodexKey, http.MethodPatch, "/codex-api-key", body); rec.Code != 200 {
				t.Fatal(rec.Body.String())
			}
			loaded, err := config.LoadConfig(h.configFilePath)
			if err != nil || len(loaded.CodexKey) != 1 || loaded.CodexKey[0].Websockets != ws ||
				loaded.CodexKey[0].HTTPToWebsockets != convert {
				t.Fatalf("stored transport: want %v / %v, err=%v", ws, convert, err)
			}
			rec := runConfigListRequest(h.GetCodexKeys, http.MethodGet, "/codex-api-key", "")
			var response config.Config
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || len(response.CodexKey) != 1 ||
				response.CodexKey[0].Websockets != ws || response.CodexKey[0].HTTPToWebsockets != convert {
				t.Fatalf("transport %v / %v: %s, %v", ws, convert, rec.Body.String(), err)
			}
		}
	}
}
