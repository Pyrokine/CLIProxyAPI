package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const claudeOutputSchemaFixture = (`{"type":"object","properties":{"fixture_schema_key":{"type":"string"}},` +
	`"required":["fixture_schema_key"],`) +
	`"additionalProperties":false}`

func claudeStructuredOutputRequest(from sdktranslator.Format, model string) cliproxyexecutor.Request {
	const title = `"name":"fixture_result","description":"Use the fixture label.","strict":true,"schema":` +
		claudeOutputSchemaFixture
	var request string
	switch from {
	case sdktranslator.FormatOpenAI:
		request = (`{"model":"public-alias","messages":[{"role":"system","content":"Keep this instruction."},{` +
			`"role":"user","content":"Hello"}],"response_format":{"type":"json_schema","json_schema":{`) + title +
			(`}},"tools":[{"type":"function","function":{"name":"one","strict":true}},{"type":"function","function":{` +
				`"name":"two","strict":false}}],"tool_choice":"auto","parallel_tool_calls":false}`)
	case sdktranslator.FormatOpenAIResponse:
		request = (`{"model":"public-alias","instructions":"Keep this instruction.","input":"Hello","text":{` +
			`"format":{"type":"json_schema",`) + title +
			(`}},"tools":[{"type":"function","name":"one","parameters":{"type":"object"}}],"tool_choice":"auto",` +
				`"parallel_tool_calls":false}`)
	case sdktranslator.FormatClaude:
		request = (`{"model":"public-alias","system":[{"type":"text","text":"Keep this ` +
			`instruction."}],"max_tokens":64,"messages":[{"role":"user",` +
			`"content":"Hello"}],"output_config":{"format":{"type":"json_schema",` +
			`"schema":`) + claudeOutputSchemaFixture + ((`}},"tools":[{"name":"one","strict":true,"input_schema":{` +
			`"type":"object"}},{"name":"two","strict":false,`) +
			`"input_schema":{"type":"object"}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`)
	}
	return cliproxyexecutor.Request{Model: model, Payload: []byte(request)}
}

func captureClaudeOutputSchemaRequest(
	t *testing.T,
	e *ClaudeExecutor,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	operation string,
) []byte {
	t.Helper()
	var sent []byte
	var calls int
	ctx := util.WithRoundTripper(
		t.Context(), claudeContractTransport(
			func(httpReq *http.Request) (*http.Response, error) {
				calls++
				var err error
				sent, err = io.ReadAll(httpReq.Body)
				if err != nil {
					return nil, err
				}
				if (operation == "count") != strings.HasSuffix(httpReq.URL.Path, "/count_tokens") {
					t.Errorf("operation %q sent to %s", operation, httpReq.URL.Path)
				}
				return claudeContractResponse(httpReq, sent), nil
			},
		),
	)
	if operation == "count" {
		opts.ResponseFormat = sdktranslator.FormatClaude
		response, err := e.CountTokens(ctx, auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		if gjson.GetBytes(response.Payload, "input_tokens").Int() != 7 {
			t.Fatalf("upstream count was not retained: %s", response.Payload)
		}
	} else {
		executeClaudeContractRequest(t, e, ctx, auth, req, opts, operation)
	}
	if calls != 1 {
		t.Fatalf("transport called %d times, want once", calls)
	}
	return sent
}

func TestClaudeStructuredOutputActualRoutes(t *testing.T) {
	key := &cliproxyauth.Auth{Provider: "claude", Attributes: map[string]string{"api_key": "synthetic-key"}}
	gateway := &cliproxyauth.Auth{
		Provider:   "claude",
		Attributes: map[string]string{"api_key": "synthetic-key", "base_url": "https://gateway.invalid"},
	}
	oauth := &cliproxyauth.Auth{Provider: "claude", Metadata: claudeOAuthTestMetadata()}
	oauth.Metadata["access_token"] = "sk-ant-oat01-synthetic-schema"
	for _, route := range []struct {
		name, model string
		auth        *cliproxyauth.Auth
		native      bool
	}{
		{"api-key", "claude-sonnet-5-5", key, true},
		{"oauth", "claude-sonnet-5-5", oauth, true},
		{"opus-5.6", "claude-opus-5-6", key, true},
		{"sonnet-5.6", "claude-sonnet-5-6", key, true},
		{"compatible-5.6", "claude-opus-5-6", gateway, false},
		{"legacy", "claude-sonnet-4-20250514", key, false},
		{"unknown", "claude-sonnet-5-5-custom", key, false},
		{"compatible-gateway", "claude-sonnet-5-5", gateway, false},
	} {
		for _, from := range []sdktranslator.Format{
			sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude,
		} {
			for _, operation := range []string{"messages", "stream", "count"} {
				if route.auth == gateway && operation == "count" {
					continue // The local estimate is asserted separately.
				}
				t.Run(
					route.name+"/"+from.String()+"/"+operation, func(t *testing.T) {
						opts := cliproxyexecutor.Options{SourceFormat: from}
						req := claudeStructuredOutputRequest(from, route.model)
						body := captureClaudeOutputSchemaRequest(
							t, NewClaudeExecutor(&config.Config{}), route.auth, req, opts, operation,
						)
						format := gjson.GetBytes(body, "output_config.format")
						explicit := from == sdktranslator.FormatClaude
						wantNative := route.native || explicit
						if format.Exists() != wantNative ||
							(wantNative && format.Get("schema").Raw != claudeOutputSchemaFixture) {
							t.Fatalf("wrong format for selected credential and model: %s", body)
						}
						if strings.Contains(
							string(body), "conforms strictly",
						) == wantNative || !strings.Contains(string(body), "Keep this instruction.") ||
							(!explicit && (!strings.Contains(
								string(body), "Schema Name: fixture_result",
							) || !strings.Contains(string(body), "Use the fixture label."))) {
							t.Fatalf("schema prompt or source instructions changed: %s", body)
						}
						if gjson.GetBytes(body, "model").String() != route.model ||
							gjson.GetBytes(body, "tool_choice.type").String() != "auto" || !gjson.GetBytes(
							body, "tool_choice.disable_parallel_tool_use",
						).Bool() {
							t.Fatalf("selected model or tool choice changed: %s", body)
						}
						if from != sdktranslator.FormatOpenAIResponse && (gjson.GetBytes(
							body, "tools.0.strict",
						).Type != gjson.True ||
							gjson.GetBytes(body, "tools.1.strict").Type != gjson.False) {
							t.Fatalf("explicit tool strict changed: %s", body)
						}
					},
				)
			}
		}
	}
}

func TestClaudeStructuredOutputTracksPayloadRules(t *testing.T) {
	auth := &cliproxyauth.Auth{Provider: "claude", Metadata: claudeOAuthTestMetadata()}
	auth.Metadata["access_token"] = "sk-ant-oat01-synthetic-schema"
	const native, legacy = "claude-sonnet-5-5", "claude-sonnet-4-20250514"
	for _, tc := range []struct {
		name, initial, final, formatType string
		filter, wantPrompt, bareSchema   bool
	}{
		{name: "sees and filters native", initial: native, final: native, filter: true},
		{name: "sees and overrides native", initial: native, final: native, formatType: "configured"},
		{name: "model changed to legacy", initial: native, final: legacy, wantPrompt: true},
		{
			name: "model changed to legacy without labels", initial: native, final: legacy, wantPrompt: true,
			bareSchema: true,
		},
		{name: "model changed to native", initial: legacy, final: native, formatType: "json_schema"},
		{
			name: "model changed to native without labels", initial: legacy, final: native, formatType: "json_schema",
			bareSchema: true,
		},
	} {
		for _, op := range []string{"messages", "stream", "count"} {
			t.Run(
				tc.name+"/"+op, func(t *testing.T) {
					cfg := &config.Config{}
					models := []config.PayloadModelRule{{Name: "*"}}
					if tc.filter || tc.formatType == "configured" {
						models[0].Match = []map[string]any{{"output_config.format.type": "json_schema"}}
					}
					if tc.filter {
						cfg.Payload.Filter = []config.PayloadFilterRule{
							{
								Models: models, Params: []string{"output_config.format"},
							},
						}
					} else {
						params := map[string]any{"model": tc.final}
						if tc.formatType == "configured" {
							params["output_config.format.type"] = tc.formatType
						}
						cfg.Payload.Override = []config.PayloadRule{{Models: models, Params: params}}
					}
					from := sdktranslator.FormatOpenAIResponse
					req := claudeStructuredOutputRequest(from, tc.initial)
					if tc.bareSchema {
						var err error
						req.Payload, err = sjson.SetRawBytes(
							req.Payload, "text.format",
							[]byte(`{"type":"json_schema","schema":`+claudeOutputSchemaFixture+`}`),
						)
						if err != nil {
							t.Fatal(err)
						}
					}
					body := captureClaudeOutputSchemaRequest(
						t, NewClaudeExecutor(cfg), auth, req, cliproxyexecutor.Options{SourceFormat: from}, op,
					)
					if gjson.GetBytes(body, "model").String() != tc.final || gjson.GetBytes(
						body, "output_config.format.type",
					).String() != tc.formatType ||
						strings.Contains(
							string(body), "conforms strictly",
						) != tc.wantPrompt || !strings.Contains(string(body), "Keep this instruction.") {
						t.Fatalf("wire schema disregarded model or payload rules: %s", body)
					}
				},
			)
		}
	}
}

func TestClaudeStructuredOutputAliasUsesSelectedCredential(t *testing.T) {
	const alias = "schema-alias"
	for _, model := range []string{"claude-sonnet-5-5", "claude-sonnet-4-20250514"} {
		t.Run(
			model, func(t *testing.T) {
				cfg := &config.Config{
					ClaudeKey: []config.ClaudeKey{
						{
							APIKey: "synthetic-key", Models: []config.ClaudeModel{
								{
									Name: model, Alias: alias,
								},
							},
						},
					},
				}
				manager := cliproxyauth.NewManager(nil, nil, nil)
				manager.SetConfig(cfg)
				manager.RegisterExecutor(NewClaudeExecutor(cfg))
				auth := &cliproxyauth.Auth{
					ID: t.Name(), Provider: "claude", Attributes: map[string]string{"api_key": "synthetic-key"},
				}
				catalog := registry.GetGlobalRegistry()
				catalog.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: alias, CatalogName: model}})
				t.Cleanup(func() { catalog.UnregisterClient(auth.ID) })
				if _, err := manager.Register(t.Context(), auth); err != nil {
					t.Fatal(err)
				}
				calls := 0
				ctx := util.WithRoundTripper(
					t.Context(), claudeContractTransport(
						func(request *http.Request) (*http.Response, error) {
							calls++
							sent, err := io.ReadAll(request.Body)
							if err != nil {
								return nil, err
							}
							if gjson.GetBytes(
								sent, "model",
							).String() != model || request.Header.Get("X-Api-Key") != "synthetic-key" ||
								gjson.GetBytes(
									sent, "output_config.format",
								).Exists() != (model == "claude-sonnet-5-5") {
								t.Errorf("wrong wire model, schema, or credential for alias: %s", sent)
							}
							return claudeContractResponse(request, sent), nil
						},
					),
				)
				from := sdktranslator.FormatOpenAI
				req := claudeStructuredOutputRequest(from, alias)
				req.Payload, _ = sjson.SetBytes(req.Payload, "model", alias)
				if _, err := manager.Execute(
					ctx, []string{"claude"}, req, cliproxyexecutor.Options{SourceFormat: from},
				); err != nil {
					t.Fatal(err)
				}
				if calls != 1 {
					t.Fatalf("expected one selected credential dispatch, got %d", calls)
				}
			},
		)
	}
}

func TestClaudeStructuredOutputLocalCountingAndForcedToolRejection(t *testing.T) {
	key := &cliproxyauth.Auth{Provider: "claude", Attributes: map[string]string{"api_key": "synthetic-key"}}
	gateway := &cliproxyauth.Auth{
		Provider:   "claude",
		Attributes: map[string]string{"api_key": "synthetic-key", "base_url": "https://gateway.invalid"},
	}
	e := NewClaudeExecutor(&config.Config{})
	ctx := util.WithRoundTripper(
		t.Context(), claudeContractTransport(
			func(*http.Request) (*http.Response, error) {
				t.Error("request reached transport")
				return nil, errors.New("unexpected transport")
			},
		),
	)
	for _, from := range []sdktranslator.Format{
		sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude,
	} {
		t.Run(
			from.String(), func(t *testing.T) {
				req := claudeStructuredOutputRequest(from, "claude-sonnet-5-5")
				opts := cliproxyexecutor.Options{SourceFormat: from, ResponseFormat: sdktranslator.FormatClaude}
				translated, err := sdktranslator.TranslateRequestChecked(
					t.Context(), from, sdktranslator.FormatClaude, req.Model, req.Payload, true,
				)
				if err != nil {
					t.Fatal(err)
				}
				want, err := countClaudeInputTokens(translated)
				if err != nil || want == 0 {
					t.Fatalf("expected schema token count: %d, err=%v", want, err)
				}
				response, err := e.CountTokens(ctx, gateway, req, opts)
				if err != nil || gjson.GetBytes(response.Payload, "input_tokens").Int() != want {
					t.Fatalf("local count = %s, want %d, err=%v", response.Payload, want, err)
				}

				choice := []byte(`"required"`)
				if from == sdktranslator.FormatClaude {
					choice = []byte(`{"type":"any"}`)
				}
				req.Payload, err = sjson.SetRawBytes(req.Payload, "tool_choice", choice)
				if err != nil {
					t.Fatal(err)
				}
				for name, call := range map[string]func(context.Context) error{
					"messages": func(ctx context.Context) error {
						_, err := e.Execute(
							ctx, key, req, opts,
						)
						return err
					},
					"stream": func(ctx context.Context) error {
						_, err := e.ExecuteStream(
							ctx, key, req, opts,
						)
						return err
					},
					"count": func(ctx context.Context) error {
						_, err := e.CountTokens(
							ctx, key, req, opts,
						)
						return err
					},
				} {
					var scoped interface{ IsRequestScoped() bool }
					if err := call(ctx); !errors.As(
						err, &scoped,
					) || !scoped.IsRequestScoped() || statusErrCode(err) != http.StatusBadRequest {
						t.Fatalf(
							"%s: expected request-scoped 400 for forced tool choice with schema, got %v", name, err,
						)
					}
				}
			},
		)
	}
}
