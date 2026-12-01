package executor

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestGeminiClaudeToolEnvelopeAtExecutors(t *testing.T) {
	const model, callID = "gemini-2.5-flash", "fixture-call"
	for _, provider := range []string{"gemini", "vertex"} {
		for _, streaming := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream=%t", provider, streaming), func(t *testing.T) {
					fixtureSignature := validGeminiExecutorThoughtSignature()
					issued := fmt.Sprintf(
						(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup",` +
							`"id":%q,"args":{"key":"status"}},"thoughtSignature":%q}]},"finishReason":"STOP"}]}`),
						callID,
						fixtureSignature,
					)
					const done = (`{"candidates":[{"content":{"role":"model","parts":[{` +
						`"text":"done"}]},"finishReason":"STOP"}]}`)
					var executor auth.ProviderExecutor = NewGeminiExecutor(&config.Config{})
					if provider == "vertex" {
						executor = NewGeminiVertexExecutor(&config.Config{})
					}
					var calls int
					ctx := util.WithRoundTripper(
						t.Context(), devinTestRoundTripper(
							func(r *http.Request) (*http.Response, error) {
								calls++
								action, mime, response := "generateContent", "application/json", issued
								if calls == 2 {
									body, err := io.ReadAll(r.Body)
									if err != nil {
										return nil, err
									}
									tool := gjson.GetBytes(body, `contents.#(role=="model").parts.0`)
									if tool.Get("functionCall.id").String() != callID ||
										tool.Get("functionCall.args.key").String() != "status" ||
										tool.Get("thoughtSignature").String() != fixtureSignature ||
										gjson.GetBytes(
											body, "contents.2.parts.0.functionResponse.id",
										).String() != callID {
										return nil, fmt.Errorf(
											"tool call lost its original function, response ID or signature",
										)
									}
									response = done
									if streaming {
										action, mime, response = "streamGenerateContent",
											"text/event-stream", "data: "+done+"\n\n"
									}
								}
								if calls > 2 || r.URL.Host != "gemini-envelope.invalid" ||
									r.Method != http.MethodPost ||
									!strings.HasSuffix(r.URL.Path, "/"+model+":"+action) {
									return nil, fmt.Errorf("unexpected executor endpoint or number of attempts")
								}
								return &http.Response{
									StatusCode: http.StatusOK, Request: r,
									Header: http.Header{"Content-Type": {mime}},
									Body:   io.NopCloser(strings.NewReader(response)),
								}, nil
							},
						),
					)
					credential := &auth.Auth{
						ID: t.Name(), Provider: provider, Attributes: map[string]string{
							"base_url": "https://gemini-envelope.invalid", "api_key": "synthetic-key",
						},
					}
					opts := core.Options{SourceFormat: translator.FormatClaude, ResponseFormat: translator.FormatClaude}
					const userMessage = `{"role":"user","content":"Look up the status"}`
					request := core.Request{
						Model: model, Payload: []byte(`{"max_tokens":128,"messages":[` + userMessage + `]}`),
					}
					first, err := executor.Execute(ctx, credential, request, opts)
					if err != nil {
						t.Fatal(err)
					}
					tool := gjson.GetBytes(first.Payload, "content.0")
					if !json.Valid([]byte(tool.Raw)) || tool.Get("type").String() != "tool_use" ||
						tool.Get("id").String() != callID || tool.Get("signature").String() != fixtureSignature {
						t.Fatal("the Claude response lost the upstream tool ID or signature")
					}
					request.Payload = []byte(`{"max_tokens":128,"messages":[` + userMessage +
						`,{"role":"assistant","content":[` + tool.Raw + `]},` +
						`{"role":"user","content":[{"type":"tool_result","tool_use_id":"` +
						callID + `","content":"available"}]}]}`)
					if streaming {
						stream, err := executor.ExecuteStream(ctx, credential, request, opts)
						if err != nil {
							t.Fatal(err)
						}
						for chunk := range stream.Chunks {
							if chunk.Err != nil {
								t.Fatal(chunk.Err)
							}
						}
					} else if _, err := executor.Execute(ctx, credential, request, opts); err != nil {
						t.Fatal(err)
					}
					if calls != 2 {
						t.Fatalf("requests = %d, want 2", calls)
					}
				},
			)
		}
	}
}
