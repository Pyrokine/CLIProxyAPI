package executor

import (
	"context"
	"encoding/json"
	"io"
	"regexp"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestAntigravityBuildRequest_SanitizesGeminiToolSchema(t *testing.T) {
	body := buildRequestBodyFromPayload(t, "gemini-2.5-pro")

	decl := extractFirstFunctionDeclaration(t, body)
	if _, ok := decl["parameters"]; ok {
		t.Fatal("native parametersJsonSchema was downgraded to parameters")
	}

	params, ok := decl["parametersJsonSchema"].(map[string]any)
	if !ok {
		t.Fatalf("parameters missing or invalid type")
	}
	assertSchemaSanitizedAndPropertyPreserved(t, params)
}

func TestAntigravityBuildRequest_SanitizesAntigravityToolSchema(t *testing.T) {
	body := buildRequestBodyFromPayload(t, "claude-opus-4-6")

	decl := extractFirstFunctionDeclaration(t, body)
	params, ok := decl["parametersJsonSchema"].(map[string]any)
	if !ok {
		t.Fatalf("parameters missing or invalid type")
	}
	assertSchemaSanitizedAndPropertyPreserved(t, params)
}

func TestAntigravityBuildRequestSelectsLegacyToolSchemaForModel(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],
		"tools":[{"functionDeclarations":[{"name":"lookup","parameters":{"type":"object","required":["value"],
		"properties":{"value":{"anyOf":[{"type":"string"},{"type":"integer"}]}}}}]}]}}`)
	for _, tc := range []struct {
		model  string
		strict bool
	}{
		{model: "gemini-3-pro-preview"},
		{model: "claude-opus-4-6", strict: true},
	} {
		t.Run(
			tc.model, func(t *testing.T) {
				auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "fixture-project"}}
				body, _, err := (&AntigravityExecutor{}).prepareAntigravityRequestPayload(
					t.Context(), auth, cliproxyexecutor.Request{Model: tc.model}, cliproxyexecutor.Options{}, payload,
					payload,
				)
				if err != nil {
					t.Fatal(err)
				}
				union := gjson.GetBytes(
					body, "request.tools.0.functionDeclarations.0.parameters.properties.value.anyOf",
				)
				validated := gjson.GetBytes(
					body, "request.toolConfig.functionCallingConfig.mode",
				).String() == "VALIDATED"
				if validated != tc.strict || (len(union.Array()) == 2) == tc.strict {
					t.Fatalf("unexpected outbound schema for %s: %s", tc.model, body)
				}
			},
		)
	}
}

func TestAntigravityClaudeToolNoneSurvivesUntilFinalRules(t *testing.T) {
	const model = "claude-opus-4-6"
	const path = "request.toolConfig.functionCallingConfig.mode"
	payload := []byte(
		(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{` +
			`"functionCallingConfig":{"mode":"NONE"}}}}`),
	)
	for _, want := range []string{"NONE", "AUTO"} {
		cfg := &config.Config{}
		if want == "AUTO" {
			cfg.Payload.Override = []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: model}},
					Params: map[string]any{"toolConfig.functionCallingConfig.mode": want},
				},
			}
		}
		executor := NewAntigravityExecutor(cfg)
		body, _, err := executor.prepareAntigravityRequestPayload(
			t.Context(), &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "fixture-project"}},
			cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}, payload, payload,
		)
		if err != nil || gjson.GetBytes(body, path).Str != want {
			t.Fatalf("expected %s on the wire: %s %v", want, body, err)
		}
	}
}

func TestAntigravityBuildRequestRoutesImageGeneration(t *testing.T) {
	tests := []struct {
		name            string
		payload         []byte
		wantRequestType string
	}{
		{
			name: "default image request type",
			payload: []byte(
				`{"request":{"contents":[{"role":"user","parts":[{"text":"draw a cat"}]}]}}`,
			),
			wantRequestType: "image_gen",
		},
		{
			name: "explicit request type",
			payload: []byte(
				(`{"requestType":"custom_image","request":{"contents":[{"role":"user",` +
					`"parts":[{"text":"draw a ` +
					`cat"}]}]}}`),
			),
			wantRequestType: "custom_image",
		},
	}
	requestIDPattern := regexp.MustCompile(
		`^image_gen/[0-9]+/[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}/12$`,
	)

	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				executor := &AntigravityExecutor{}
				auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "test-project"}}
				payload, wireSession, err := executor.prepareAntigravityRequestPayload(
					context.Background(), auth,
					cliproxyexecutor.Request{Model: "gemini-3.1-flash-image"},
					cliproxyexecutor.Options{Metadata: map[string]any{"session_id": "derived-session-id"}},
					test.payload, test.payload,
				)
				if err != nil {
					t.Fatal(err)
				}
				req, err := executor.buildRequest(
					context.Background(),
					auth,
					"token",
					payload,
					wireSession,
					false,
					"",
					"https://example.com",
				)
				if err != nil {
					t.Fatalf("buildRequest error: %v", err)
				}
				if req.URL.Path != antigravityGeneratePath || req.URL.RawQuery != "" {
					t.Fatalf("request URL = %s, want non-stream generation path", req.URL.String())
				}
				body, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					t.Fatalf("read request body: %v", errRead)
				}
				if got := gjson.GetBytes(body, "requestType").String(); got != test.wantRequestType {
					t.Fatalf("requestType = %q, want %q; body=%s", got, test.wantRequestType, body)
				}
				if requestID := gjson.GetBytes(body, "requestId").String(); !requestIDPattern.MatchString(
					requestID,
				) {
					t.Fatalf("requestId = %q, want image_gen/<millis>/<uuid>/12", requestID)
				}
				if sessionID := gjson.GetBytes(body, "request.sessionId"); sessionID.Exists() {
					t.Fatalf("image request generated sessionId = %s; body=%s", sessionID.Raw, body)
				}
			},
		)
	}
}

func TestValidateAntigravityRequestSignatures_DropsInvalidClaudeThinkingSignature(t *testing.T) {
	payload := []byte((`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"bad","` +
		`signature":"skip_thought_signature_validator"},{"type":"text","text":"visible"}]}]}`))

	out, err := validateAntigravityRequestSignatures(
		t.Context(),
		"claude-opus-4-6",
		sdktranslator.FromString("claude"),
		payload,
	)
	if err != nil {
		t.Fatalf("validateAntigravityRequestSignatures error: %v", err)
	}
	content := gjson.GetBytes(out, "messages.0.content")
	if got := len(content.Array()); got != 1 {
		t.Fatalf("content length = %d, want 1. Payload: %s", got, out)
	}
	if got := content.Array()[0].Get("text").String(); got != "visible" {
		t.Fatalf("text = %q, want visible. Payload: %s", got, out)
	}
}

func buildRequestBodyFromPayload(t *testing.T, modelName string) map[string]any {
	t.Helper()

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "test-project"}}
	payload := []byte(`{
		"request": {
			"tools": [
				{
					"function_declarations": [
						{
							"name": "tool_1",
							"parametersJsonSchema": {
								"$schema": "http://json-schema.org/draft-07/schema#",
								"$id": "root-schema",
								"type": "object",
								"properties": {
									"$id": {"type": "string"},
									"arg": {
										"type": "object",
										"prefill": "hello",
										"properties": {
											"mode": {
												"type": "string",
												"enum": ["a", "b"],
												"enumTitles": ["A", "B"]
											}
										}
									}
								},
								"patternProperties": {
									"^x-": {"type": "string"}
								}
							}
						}
					]
				}
			]
		}
	}`)

	payload, wireSession, err := executor.prepareAntigravityRequestPayload(
		context.Background(), auth,
		cliproxyexecutor.Request{Model: modelName}, cliproxyexecutor.Options{}, payload, payload,
	)
	if err != nil {
		t.Fatal(err)
	}
	req, err := executor.buildRequest(
		context.Background(), auth, "token", payload, wireSession, false, "", "https://example.com",
	)
	if err != nil {
		t.Fatalf("buildRequest error: %v", err)
	}

	raw, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read request body error: %v", err)
	}

	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal request body error: %v, body=%s", err, string(raw))
	}
	return body
}

func extractFirstFunctionDeclaration(t *testing.T, body map[string]any) map[string]any {
	t.Helper()

	request, ok := body["request"].(map[string]any)
	if !ok {
		t.Fatalf("request missing or invalid type")
	}
	tools, ok := request["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatalf("tools missing or empty")
	}
	tool, ok := tools[0].(map[string]any)
	if !ok {
		t.Fatalf("first tool invalid type")
	}
	decls, ok := tool["function_declarations"].([]any)
	if !ok || len(decls) == 0 {
		t.Fatalf("function_declarations missing or empty")
	}
	decl, ok := decls[0].(map[string]any)
	if !ok {
		t.Fatalf("first function declaration invalid type")
	}
	return decl
}

func assertSchemaSanitizedAndPropertyPreserved(t *testing.T, params map[string]any) {
	t.Helper()

	if _, ok := params["$id"]; ok {
		t.Fatalf("root $id should be removed from schema")
	}
	if _, ok := params["patternProperties"]; ok {
		t.Fatalf("patternProperties should be removed from schema")
	}

	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties missing or invalid type")
	}
	if _, ok := props["$id"]; !ok {
		t.Fatalf("property named $id should be preserved")
	}

	arg, ok := props["arg"].(map[string]any)
	if !ok {
		t.Fatalf("arg property missing or invalid type")
	}
	if _, ok := arg["prefill"]; ok {
		t.Fatalf("prefill should be removed from nested schema")
	}

	argProps, ok := arg["properties"].(map[string]any)
	if !ok {
		t.Fatalf("arg.properties missing or invalid type")
	}
	mode, ok := argProps["mode"].(map[string]any)
	if !ok {
		t.Fatalf("mode property missing or invalid type")
	}
	if _, ok := mode["enumTitles"]; ok {
		t.Fatalf("enumTitles should be removed from nested schema")
	}
}
