package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/tidwall/gjson"
)

func TestResponsesWebsocketErrorCodeNormalization(t *testing.T) {
	for _, test := range []struct {
		name, body, code string
		absent           bool
	}{
		{
			"google status", `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"limited"}}`,
			"RESOURCE_EXHAUSTED", false,
		},
		{"google array", `[{"error":{"code":503,"status":"UNAVAILABLE"}}]`, "UNAVAILABLE", false},
		{"inner array", `{"error":[{"code":429}]}`, "429", false},
		{"large number", `{"error":{"code":9007199254740993,"other":9007199254740995}}`, "9007199254740993", false},
		{"fraction", `{"error":{"code":0.10000000000000000001}}`, "0.10000000000000000001", false},
		{"bool", `{"error":{"code":false}}`, "false", false},
		{"string", `{"error":{"code":"quota"}}`, "quota", false},
		{"null", `{"error":{"code":null}}`, "", false},
		{"object", `{"error":{"code":{"value":429}}}`, "", true},
		{"array", `{"error":{"code":[429]}}`, "", true},
		{"flat", `{"message":"limited","code":429}`, "429", false},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				original := []byte(test.body)
				before := bytes.Clone(original)
				payload, err := buildResponsesWebsocketErrorPayload(
					&handlers.ErrorMessage{
						StatusCode: 429, Error: errors.New(test.body),
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				var strict struct {
					Error struct {
						Code *string `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal(payload, &strict); err != nil {
					t.Fatalf("strict client decode: %v: %s", err, payload)
				}
				if test.code != "" && (strict.Error.Code == nil || *strict.Error.Code != test.code) {
					t.Fatalf("code = %v, payload = %s", strict.Error.Code, payload)
				}
				if test.absent && gjson.GetBytes(payload, "error.code").Exists() {
					t.Fatalf("non-scalar code retained: %s", payload)
				}
				if test.name == "large number" && gjson.GetBytes(payload, "error.other").Raw != "9007199254740995" {
					t.Fatalf("extension precision: %s", payload)
				}
				frame, err := sanitizeOpenAIWebsocketErrorFrame(original)
				if err != nil || !bytes.Equal(original, before) {
					t.Fatalf("source changed or sanitizer failed: %v", err)
				}
				if err := json.Unmarshal(frame, &strict); err != nil {
					t.Fatal(err)
				}
			},
		)
	}
}

func TestResponsesWebsocketErrorNormalizesMalformedNodes(t *testing.T) {
	for _, body := range []string{`{"error":null}`, `{"error":false}`, `{"error":"failed"}`, `{"error":[1,2]}`} {
		payload, err := sanitizeOpenAIWebsocketErrorFrame([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if !gjson.GetBytes(payload, "error").IsObject() || gjson.GetBytes(payload, "error.message").String() != body {
			t.Fatalf("normalized = %s", payload)
		}
	}
	payload, err := sanitizeOpenAIWebsocketErrorFrame(
		[]byte(`{"type":"error","error":{"code":503,"status":"UNAVAILABLE",` +
			`"api_key":"synthetic-secret","message":"https://internal.example.invalid/private"}}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(payload, []byte("synthetic-secret")) || bytes.Contains(
		payload, []byte("internal.example.invalid"),
	) || gjson.GetBytes(payload, "error.code").String() != "UNAVAILABLE" {
		t.Fatalf("sanitized = %s", payload)
	}
}
