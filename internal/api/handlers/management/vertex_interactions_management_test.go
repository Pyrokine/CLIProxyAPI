package management

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

func TestVertexConfigRequestScopedErrorsManagementPatch(t *testing.T) {
	h := newConfigListTestHandler(
		t, &config.Config{
			VertexCompatAPIKey: []config.VertexCompatKey{
				{APIKey: "vertex-fixture", BaseURL: "https://vertex-config.invalid"},
			},
		},
	)
	for _, tc := range []struct {
		patch string
		want  int
	}{
		{`{"request-scoped-errors":[{"status":400,"match":["fixture invalid input"],"action":"STOP"}]}`, 1},
		{`{"priority":3}`, 1},
		{`{"request-scoped-errors":[]}`, 0},
	} {
		res := runConfigListRequest(
			h.PatchVertexCompatKey,
			http.MethodPatch,
			"/vertex-api-key",
			`{"index":0,"value":`+tc.patch+`}`,
		)
		if res.Code != http.StatusOK {
			t.Fatalf("PATCH %s: status %d %s", tc.patch, res.Code, res.Body)
		}
		res = runConfigListRequest(h.GetVertexCompatKeys, http.MethodGet, "/vertex-api-key", "")
		var body struct {
			Keys []config.VertexCompatKey `json:"vertex-api-key"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || len(body.Keys) != 1 {
			t.Fatalf("GET entries = %d, error = %v", len(body.Keys), err)
		}
		rules := body.Keys[0].RequestScopedErrors
		if len(rules) != tc.want || len(rules) > 0 && rules[0].Action != "stop" {
			t.Fatalf("GET rules = %#v, want %d normalized rules", rules, tc.want)
		}
	}
}

func TestVertexConfigInteractionsManagementPatch(t *testing.T) {
	h := newConfigListTestHandler(
		t, &config.Config{
			VertexCompatAPIKey: []config.VertexCompatKey{
				{
					APIKey: "synthetic-key", BaseURL: "https://vertex-config.invalid",
				},
			},
		},
	)
	for _, tc := range []struct {
		name   string
		patch  string
		want   string
		status int
	}{
		{name: "enable", patch: `{"interactions":true}`, want: "true", status: http.StatusOK},
		{name: "unrelated edit", patch: `{"priority":7}`, want: "true", status: http.StatusOK},
		{name: "disable", patch: `{"interactions":false}`, want: "false", status: http.StatusOK},
		{name: "inherit", patch: `{"interactions":null}`, status: http.StatusOK},
		{name: "invalid boolean", patch: `{"interactions":"invalid"}`, status: http.StatusBadRequest},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				response := runConfigListRequest(
					h.PatchVertexCompatKey,
					http.MethodPatch,
					"/vertex-api-key",
					`{"index":0,"value":`+tc.patch+`}`,
				)
				if response.Code != tc.status {
					t.Fatalf("PATCH status = %d, want %d", response.Code, tc.status)
				}
				response = runConfigListRequest(h.GetVertexCompatKeys, http.MethodGet, "/vertex-api-key", "")
				if response.Code != http.StatusOK {
					t.Fatalf("GET status = %d", response.Code)
				}
				var body struct {
					Keys []map[string]json.RawMessage `json:"vertex-api-key"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || len(body.Keys) != 1 {
					t.Fatalf("GET entries = %d, error = %v", len(body.Keys), err)
				}
				if got := string(body.Keys[0]["interactions"]); got != tc.want {
					t.Fatalf("GET interactions = %q, want %q", got, tc.want)
				}
			},
		)
	}
}

func TestVertexConfigInteractionsManagementCreateReplace(t *testing.T) {
	for _, tc := range []struct {
		name string
		flag string
	}{
		{name: "enabled", flag: "true"},
		{name: "disabled", flag: "false"},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				h := newConfigListTestHandler(t, &config.Config{})
				entry := (`{"api-key":"synthetic-key","base-url":"https://vertex-config.invalid",` +
					`"interactions":`) +
					tc.flag +
					`}`
				response := runConfigListRequest(
					h.PostVertexCompatKey,
					http.MethodPost,
					"/vertex-api-key",
					entry,
				)
				if response.Code != http.StatusCreated {
					t.Fatalf("POST status = %d", response.Code)
				}
				response = runConfigListRequest(
					h.PutVertexCompatKeys,
					http.MethodPut,
					"/vertex-api-key",
					`[`+entry+`]`,
				)
				if response.Code != http.StatusOK {
					t.Fatalf("PUT status = %d", response.Code)
				}
				response = runConfigListRequest(h.GetVertexCompatKeys, http.MethodGet, "/vertex-api-key", "")
				var body struct {
					Keys []map[string]json.RawMessage `json:"vertex-api-key"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || len(body.Keys) != 1 {
					t.Fatalf("GET entries = %d, error = %v", len(body.Keys), err)
				}
				if got := string(body.Keys[0]["interactions"]); got != tc.flag {
					t.Fatalf("GET interactions = %q, want %q", got, tc.flag)
				}
			},
		)
	}
}

func TestVertexOpenAPIManagementPatchPreservesTriState(t *testing.T) {
	cfg := &config.Config{VertexCompatAPIKey: []config.VertexCompatKey{{APIKey: "synthetic-key"}}}
	h := newConfigListTestHandler(t, cfg)
	for _, sample := range []struct {
		json, wantFlag, wantLocation string
		code                         int
	}{
		{
			`{"openapi":true,"openapi-location":" GLOBAL ","models":[{"name":"fixture","openapi":false}]}`, "true",
			`"global"`, http.StatusOK,
		},
		{`{"priority":3}`, "true", `"global"`, http.StatusOK},
		{`{"openapi":false,"openapi-location":""}`, "false", "", http.StatusOK},
		{`{"openapi":null}`, "", "", http.StatusOK},
		{`{"openapi-location":"../invalid"}`, "", "", http.StatusBadRequest},
		{`{"openapi":"invalid"}`, "", "", http.StatusBadRequest},
	} {
		reply := runConfigListRequest(
			h.PatchVertexCompatKey, http.MethodPatch, "/vertex-api-key", `{"index":0,"value":`+sample.json+`}`,
		)
		if reply.Code != sample.code {
			t.Fatalf("Vertex PATCH = %d, want %d: %s", reply.Code, sample.code, reply.Body)
		}
		reply = runConfigListRequest(h.GetVertexCompatKeys, http.MethodGet, "/vertex-api-key", "")
		var result struct {
			Keys []map[string]json.RawMessage `json:"vertex-api-key"`
		}
		if err := json.Unmarshal(reply.Body.Bytes(), &result); err != nil || len(result.Keys) != 1 {
			t.Fatalf("Vertex GET response: %v", err)
		}
		key := result.Keys[0]
		if string(key["openapi"]) != sample.wantFlag || string(key["openapi-location"]) != sample.wantLocation {
			t.Fatalf("Vertex key mode = %s %s", key["openapi"], key["openapi-location"])
		}
		var models []map[string]json.RawMessage
		if err := json.Unmarshal(
			key["models"], &models,
		); err != nil || len(models) != 1 || string(models[0]["openapi"]) != "false" {
			t.Fatalf("Vertex model lost the explicit false override: %v", err)
		}
	}
}
