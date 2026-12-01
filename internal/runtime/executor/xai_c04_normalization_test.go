package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestNormalizeXAIObjectFunctionSchemaRootUnions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		schema     string
		union      string
		wantBranch string
	}{
		{
			name:       "anyOf keeps the object branch and removes nullable branch",
			schema:     `{"anyOf":[{"properties":{"query":{"type":"string"}},"required":["query"]},{"type":"null"}]}`,
			union:      "anyOf",
			wantBranch: "query",
		},
		{
			name: "oneOf narrows an object nullable type",
			schema: `{"oneOf":[{"type":["object","null"],"properties":{"path":{"type":` +
				`"string"}}},{"type":` +
				`"string"}]}`,
			union:      "oneOf",
			wantBranch: "path",
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				normalized, changed, err := normalizeXAIObjectFunctionSchema([]byte(tt.schema))
				if err != nil {
					t.Fatalf("normalizeXAIObjectFunctionSchema() error = %v", err)
				}
				if !changed {
					t.Fatal("normalizeXAIObjectFunctionSchema() changed = false")
				}
				if got := gjson.GetBytes(normalized, "type").String(); got != "object" {
					t.Fatalf("root type = %q, want object; schema=%s", got, normalized)
				}
				if got := gjson.GetBytes(normalized, tt.union+".#").Int(); got != 1 {
					t.Fatalf("%s branch count = %d, want 1; schema=%s", tt.union, got, normalized)
				}
				if got := gjson.GetBytes(normalized, tt.union+".0.type").String(); got != "object" {
					t.Fatalf("%s.0.type = %q, want object; schema=%s", tt.union, got, normalized)
				}
				if !gjson.GetBytes(normalized, tt.union+".0.properties."+tt.wantBranch).Exists() {
					t.Fatalf("object branch property %q missing; schema=%s", tt.wantBranch, normalized)
				}
			},
		)
	}
}

func TestNormalizeXAIToolResolvesDeepObjectUnionReferences(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		parameters := `{"anyOf":[{"$ref":"#/$defs/wrapper"}],"$defs":{` +
			`"wrapper":{"type":"object","oneOf":[{"$ref":"#/$defs/query"}]},` +
			`"query":{"type":"object","properties":{"term":{"type":"string"}},"required":["term"]}}}`
		if mixed {
			parameters = `{"anyOf":[{"$ref":"#/$defs/wrapper"},{"type":"string"}],"$defs":{` +
				`"wrapper":{"oneOf":[{"$ref":"#/$defs/query"},{"type":"null"}]},` +
				`"query":{"type":"object","properties":{"term":{"type":"string"}},"required":["term"]}}}`
		}
		tool := gjson.Parse(`{"type":"function","name":"lookup","parameters":` + parameters + `}`)
		updated, changed, err := normalizeXAITool(tool, "")
		if err != nil || !changed {
			t.Fatalf("mixed=%t normalizeXAITool() = (%s, %v, %v)", mixed, updated, changed, err)
		}
		if mixed {
			if got := gjson.GetBytes(updated, "parameters").Raw; got != xaiSafeFunctionParameters {
				t.Fatalf("mixed root schema = %s, want permissive object", got)
			}
			continue
		}
		for path, want := range map[string]string{
			"parameters.type":                                 "object",
			"parameters.anyOf.0.type":                         "object",
			"parameters.anyOf.0.oneOf.0.type":                 "object",
			"parameters.anyOf.0.oneOf.0.properties.term.type": "string",
		} {
			if got := gjson.GetBytes(updated, path).String(); got != want {
				t.Fatalf("%s = %q, want %q; tool=%s", path, got, want, updated)
			}
		}
		if gjson.GetBytes(updated, "parameters.$defs").Exists() || strings.Contains(string(updated), `"$ref"`) {
			t.Fatalf("resolved references remain: %s", updated)
		}
	}
}

func TestNormalizeXAIToolRejectsCyclicRootsWithoutObjectShape(t *testing.T) {
	for _, parameters := range []string{
		`{"$ref":"#/$defs/Loop","$defs":{"Loop":{"$ref":"#/$defs/Loop"}}}`,
		`{"$ref":"#/$defs/A","$defs":{"A":{"$ref":"#/$defs/B"},"B":{"$ref":"#/$defs/A"}}}`,
		`{"anyOf":[{"$ref":"#/$defs/Loop"},{"type":"null"}],"$defs":{"Loop":{"$ref":"#/$defs/Loop"}}}`,
	} {
		tool := gjson.Parse(`{"type":"function","name":"cyclic","parameters":` + parameters + `}`)
		if _, _, err := normalizeXAITool(tool, ""); err == nil {
			t.Fatalf("cyclic schema without object shape accepted: %s", parameters)
		}
	}
}

func TestNormalizeXAIToolPreservesRecursiveObjectShape(t *testing.T) {
	for _, parameters := range []string{
		`{"$ref":"#/$defs/Node","$defs":{"Node":{"type":"object","properties":{"child":{"$ref":"#/$defs/Node"}}}}}`,
		`{"$ref":"#/$defs/Alias","$defs":{"Alias":{"$ref":"#/$defs/Node"},"Node` +
			`":{"properties":{"child":{"$ref":"#/$defs/Alias"}}}}}`,
	} {
		tool := gjson.Parse(`{"type":"function","name":"recursive","parameters":` + parameters + `}`)
		normalized, changed, err := normalizeXAITool(tool, "")
		if err != nil || !changed {
			t.Fatalf("recursive object = (%s, %v, %v)", normalized, changed, err)
		}
		if gjson.GetBytes(normalized, "parameters.type").String() != "object" ||
			gjson.GetBytes(normalized, "parameters.properties.child.$ref").String() == "" ||
			!gjson.GetBytes(normalized, "parameters.$defs").Exists() {
			t.Fatalf("recursive object reference or definition lost: %s", normalized)
		}
	}
}

func TestNormalizeXAIObjectFunctionSchemaRejectsInvalidRoots(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		schema string
		want   string
	}{
		{name: "non-object root", schema: `{"type":"string"}`, want: "no valid object type"},
		{
			name: "anyOf without object branch", schema: `{"anyOf":[{"type":"string"},{"type":"null"}]}`,
			want: "anyOf has no valid object branch",
		},
		{
			name: "oneOf without object branch", schema: `{"oneOf":[{"type":"number"},false]}`,
			want: "oneOf has no valid object branch",
		},
		{name: "empty union", schema: `{"type":"object","anyOf":[]}`, want: "anyOf must be a non-empty array"},
	} {
		t.Run(
			tt.name, func(t *testing.T) {
				_, _, err := normalizeXAIObjectFunctionSchema([]byte(tt.schema))
				if err == nil {
					t.Fatal("normalizeXAIObjectFunctionSchema() error = nil")
				}
				if !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("error = %q, want substring %q", err, tt.want)
				}
			},
		)
	}
}

func TestXAIRequestPreparationPreservesControlsAndPathParity(t *testing.T) {
	t.Parallel()

	payload := []byte(("{\n\t\t\"model\":\"grok-4.3\",\n\t\t\"messages\":[{\"role\":\"user\",\"content\":\"" +
		"hello\"}],\n\t\t\"max_completion_tokens\":64,\n\t\t\"max_tokens\":128,\n\t\t\"temperature\":0,\n\t\t" +
		"\"top_p\":0.25,\n\t\t\"top_k\":7,\n\t\t\"stop\":[\"END\"],\n\t\t\"response_format\":{\"type\":\"" +
		"json_schema\",\"json_schema\":{\"name\":\"result\",\"strict\":true,\"schema\":{\"type\":\"object\"," +
		"\"properties\":{\"answer\":{\"type\":\"string\"}}}}},\n\t\t\"text\":{\"verbosity\":\"low\"},\n\t\t\"" +
		"tools\":[{\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"parameters\":{\"oneOf\":[{\"" +
		"properties\":{\"query\":{\"type\":\"string\"}}},{\"type\":\"null\"}]}}}]\n\t}"))
	req := cliproxyexecutor.Request{Model: "grok-4.3", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	}

	httpPrepared, err := newXAIExecutor(&config.Config{}).prepareResponsesRequest(req, opts, true)
	if err != nil {
		t.Fatalf("HTTP prepare error = %v", err)
	}
	wsPrepared, err := newXAIWebsocketsExecutor(&config.Config{}).prepareResponsesWebsocketRequest(
		context.Background(), nil, req, opts,
	)
	if err != nil {
		t.Fatalf("WebSocket prepare error = %v", err)
	}
	if !bytes.Equal(buildXAIWebsocketRequestBody(httpPrepared.body), wsPrepared.body) {
		t.Fatalf("HTTP/WS prepared bodies differ:\nHTTP=%s\nWS=%s", httpPrepared.body, wsPrepared.body)
	}

	for path, want := range map[string]string{
		"max_output_tokens":       "64",
		"temperature":             "0",
		"top_p":                   "0.25",
		"top_k":                   "7",
		"text.verbosity":          "low",
		"text.format.type":        "json_schema",
		"tools.0.parameters.type": "object",
		"tools.0.parameters.additionalProperties": "true",
	} {
		if got := gjson.GetBytes(httpPrepared.body, path).Raw; got != want && gjson.GetBytes(
			httpPrepared.body, path,
		).String() != want {
			t.Fatalf("%s = %q, want %q; body=%s", path, got, want, httpPrepared.body)
		}
	}
	if gjson.GetBytes(httpPrepared.body, "stop").Exists() {
		t.Fatalf("stop should be removed; body=%s", httpPrepared.body)
	}
	if gjson.GetBytes(httpPrepared.body, "verbosity").Exists() {
		t.Fatalf("root verbosity should be removed; body=%s", httpPrepared.body)
	}
}

func TestXAIResponsesPreparationNormalizesDeepSpecialKeyImages(t *testing.T) {
	t.Parallel()

	payload := []byte(`{
		"model":"grok-4.3",
		"input":[{
			"type":"message",
			"role":"user",
			"content":[{"type":"input_text","text":"hello"}],
			"metadata.with.dot":{"back\\slash":{"":{"image":{"image_url":"https://example.com/deep.png"}}}}
		}]
	}`)
	prepared, err := newXAIExecutor(&config.Config{}).prepareResponsesRequest(
		cliproxyexecutor.Request{Model: "grok-4.3", Payload: payload},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
		true,
	)
	if err != nil {
		t.Fatalf("prepareResponsesRequest() error = %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(prepared.body, &body); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	input := body["input"].([]any)[0].(map[string]any)
	metadata := input["metadata.with.dot"].(map[string]any)["back\\slash"].(map[string]any)
	image := metadata[""].(map[string]any)["image"].(map[string]any)
	if got := image["url"]; got != "https://example.com/deep.png" {
		t.Fatalf("deep image url = %#v", got)
	}
	if _, exists := image["image_url"]; exists {
		t.Fatalf("deep image_url was not removed: %#v", image)
	}
}

func TestXAIRequestPreparationAcceptsLegacyRootSchemasAcrossHTTPAndWebSocket(t *testing.T) {
	for _, parameters := range []string{
		`{"anyOf":[{"type":"string"},{"type":"null"}]}`,
		`{"oneOf":[{"type":"object"},{"type":"null"}]}`,
		`{"oneOf":[{"type":"object"},{"const":null}]}`,
		`{"anyOf":[{"properties":{"query":{"type":"string"}}},{"type":"null"}]}`,
	} {
		payload := []byte(`{"model":"grok-4.3","input":"hello","tools":[` +
			`{"type":"function","name":"lookup","strict":true,"parameters":` + parameters + `}]}`)
		req := cliproxyexecutor.Request{Model: "grok-4.3", Payload: payload}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
		httpPrepared, err := newXAIExecutor(&config.Config{}).prepareResponsesRequest(req, opts, true)
		if err != nil {
			t.Fatalf("HTTP error = %v for %s", err, parameters)
		}
		wsPrepared, err := newXAIWebsocketsExecutor(&config.Config{}).prepareResponsesWebsocketRequest(
			t.Context(), nil, req, opts,
		)
		if err != nil {
			t.Fatalf("WebSocket error = %v for %s", err, parameters)
		}
		for path, body := range map[string][]byte{"HTTP": httpPrepared.body, "WebSocket": wsPrepared.body} {
			tool := gjson.GetBytes(body, "tools.0")
			if tool.Get("parameters").Raw != xaiSafeFunctionParameters ||
				tool.Get("strict").Type != gjson.False {
				t.Errorf("%s schema = %s", path, tool.Raw)
			}
		}
		if !bytes.Equal(buildXAIWebsocketRequestBody(httpPrepared.body), wsPrepared.body) {
			t.Errorf("HTTP and WebSocket bodies differ for %s", parameters)
		}
	}
}

func TestXAIRequestPreparationDefaultsMissingToolParameters(t *testing.T) {
	for _, toolType := range []string{"function", "custom"} {
		for _, test := range []struct {
			name, field string
			wantError   bool
		}{
			{"missing", "", false},
			{"null", `,"parameters":null`, true},
			{"array", `,"parameters":[]`, true},
		} {
			t.Run(
				toolType+"/"+test.name, func(t *testing.T) {
					payload := []byte(`{"model":"grok-4.3","input":"hello","tools":[` +
						`{"type":"` + toolType + `","name":"lookup","strict":true` + test.field + `}]}`)
					req := cliproxyexecutor.Request{Model: "grok-4.3", Payload: payload}
					opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
					httpPrepared, httpErr := newXAIExecutor(
						&config.Config{},
					).prepareResponsesRequest(req, opts, true)
					wsPrepared, wsErr := newXAIWebsocketsExecutor(
						&config.Config{},
					).prepareResponsesWebsocketRequest(
						t.Context(), nil, req, opts,
					)
					for path, err := range map[string]error{"HTTP": httpErr, "WebSocket": wsErr} {
						if test.wantError {
							status, ok := err.(interface{ StatusCode() int })
							if !ok || status.StatusCode() != http.StatusBadRequest {
								t.Errorf("%s invalid parameters error = %v, want 400", path, err)
							}
						} else if err != nil {
							t.Errorf("%s missing parameters error = %v", path, err)
						}
					}
					if test.wantError || httpErr != nil || wsErr != nil {
						return
					}
					for path, body := range map[string][]byte{"HTTP": httpPrepared.body, "WebSocket": wsPrepared.body} {
						tool := gjson.GetBytes(body, "tools.0")
						if tool.Get("type").String() != "function" || tool.Get("strict").Type != gjson.True ||
							tool.Get("parameters").Raw != `{"type":"object","properties":{}}` {
							t.Errorf("%s default parameters = %s", path, tool.Raw)
						}
					}
				},
			)
		}
	}
}

func TestXAIRequestPreparationRejectsInvalidSchemaAcrossHTTPAndWebSocket(t *testing.T) {
	t.Parallel()

	for _, parameters := range []string{
		`{"type":"string"}`,
		`{"$ref":"#/$defs/Loop","$defs":{"Loop":{"$ref":"#/$defs/Loop"}}}`,
	} {
		payload := []byte(
			`{"model":"grok-4.3","input":"hello","tools":[{"type":"function",` +
				`"name":"bad","parameters":` +
				parameters +
				`}]}`,
		)
		req := cliproxyexecutor.Request{Model: "grok-4.3", Payload: payload}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}

		_, httpErr := newXAIExecutor(&config.Config{}).prepareResponsesRequest(req, opts, true)
		_, wsErr := newXAIWebsocketsExecutor(&config.Config{}).prepareResponsesWebsocketRequest(
			context.Background(), nil, req, opts,
		)
		for path, err := range map[string]error{"HTTP": httpErr, "WebSocket": wsErr} {
			if err == nil {
				t.Fatalf("%s prepare error = nil for %s", path, parameters)
			}
			status, ok := err.(interface{ StatusCode() int })
			if !ok || status.StatusCode() != http.StatusBadRequest {
				t.Fatalf("%s prepare error = %T %v, want status 400", path, err, err)
			}
			if !strings.Contains(err.Error(), "no valid object") {
				t.Fatalf("%s prepare error = %q", path, err)
			}
		}
	}
}

func TestNormalizeXAIImageRefsDeepSpecialKeys(t *testing.T) {
	t.Parallel()

	input := []byte(`{
		"metadata.with.dot":{"back\\slash":{"":{"items":[{"image":{"image_url":"https://example.com/a.png"}}]}}},
		"images":[{"image_url":{"url":"https://example.com/b.png"}}],
		"content":[{"type":"image_url","image_url":{"url":"https://example.com/keep.png"}}]
	}`)
	normalized := normalizeXAIImageRefs(input)
	var payload map[string]any
	if err := json.Unmarshal(normalized, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	metadata := payload["metadata.with.dot"].(map[string]any)["back\\slash"].(map[string]any)
	items := metadata[""].(map[string]any)["items"].([]any)
	deep := items[0].(map[string]any)["image"].(map[string]any)
	if got := deep["url"]; got != "https://example.com/a.png" {
		t.Fatalf("deep image url = %#v", got)
	}
	if _, exists := deep["image_url"]; exists {
		t.Fatalf("deep image_url was not removed: %#v", deep)
	}
	content := payload["content"].([]any)[0].(map[string]any)
	if _, exists := content["url"]; exists {
		t.Fatalf("chat content image_url was rewritten: %#v", content)
	}
}

func TestXAIMediaPathsShareImageNormalization(t *testing.T) {
	t.Parallel()

	var bodies [][]byte
	server := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatalf("read body: %v", err)
				}
				bodies = append(bodies, body)
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == xaiImagesEditsPath {
					_, _ = w.Write([]byte(`{"data":[{"b64_json":"AA=="}]}`))
				} else {
					_, _ = w.Write([]byte(`{"request_id":"synthetic-video"}`))
				}
			},
		),
	)
	defer server.Close()

	exec := newXAIExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Provider: "xai", Attributes: map[string]string{"base_url": server.URL}}
	payload := []byte(`{"nested.with.dot":{"image":{"image_url":"https://example.com/media.png"}}}`)
	requests := []struct {
		format sdktranslator.Format
		path   string
	}{
		{format: sdktranslator.FromString(xaiImageHandlerType), path: "/v1/images/edits"},
		{format: sdktranslator.FromString(xaiVideoHandlerType), path: "/v1/videos/edits"},
	}
	for _, request := range requests {
		_, err := exec.Execute(
			context.Background(), auth, cliproxyexecutor.Request{Model: "grok-media", Payload: payload},
			cliproxyexecutor.Options{
				SourceFormat: request.format,
				Metadata:     map[string]any{cliproxyexecutor.RequestPathMetadataKey: request.path},
			},
		)
		if err != nil {
			t.Fatalf("Execute(%s) error = %v", request.path, err)
		}
	}
	if len(bodies) != 2 {
		t.Fatalf("captured body count = %d, want 2", len(bodies))
	}
	if !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("image/video normalized bodies differ:\nimage=%s\nvideo=%s", bodies[0], bodies[1])
	}
	var body map[string]any
	if err := json.Unmarshal(bodies[0], &body); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	image := body["nested.with.dot"].(map[string]any)["image"].(map[string]any)
	if got := image["url"]; got != "https://example.com/media.png" {
		t.Fatalf("media image url = %#v", got)
	}
	if _, exists := image["image_url"]; exists {
		t.Fatalf("media image_url was not removed: %#v", image)
	}
}
