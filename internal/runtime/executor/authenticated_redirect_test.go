package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

type authenticatedRedirectCase struct {
	name, operation, path, payload, response string
	executor                                 cliproxyauth.ProviderExecutor
	format                                   sdktranslator.Format
	projectID                                string
	bearer                                   bool
}

func (c authenticatedRedirectCase) run(ctx context.Context, baseURL string) error {
	auth := &cliproxyauth.Auth{
		Provider: c.executor.Identifier(),
		Attributes: map[string]string{
			"api_key": "synthetic-redirect-key", "base_url": baseURL,
		},
	}
	if c.bearer {
		delete(auth.Attributes, "api_key")
		auth.Metadata = map[string]any{"access_token": "synthetic-redirect-key"}
	}
	if auth.Provider == "vertex" {
		auth.Attributes["interactions"] = "true"
		auth.Metadata = map[string]any{"project_id": c.projectID}
	}
	if c.operation == "http" {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+c.path, strings.NewReader(c.payload))
		if err != nil {
			return err
		}
		resp, err := c.executor.HttpRequest(ctx, auth, req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err == nil && string(body) != c.response {
			return fmt.Errorf("unexpected redirected response: %q", body)
		}
		return err
	}
	model := "gemini-2.5-pro"
	if auth.Provider == "xai" {
		model = "grok-4.3"
	}
	req := cliproxyexecutor.Request{Model: model, Payload: []byte(c.payload)}
	opts := cliproxyexecutor.Options{
		SourceFormat: c.format, ResponseFormat: c.format,
		Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: c.path},
	}
	if c.operation == "compact" {
		opts.Alt = "responses/compact"
	}
	if c.operation == "stream" || c.operation == "compact-stream" {
		opts.Stream = true
		result, err := c.executor.ExecuteStream(ctx, auth, req, opts)
		if err != nil {
			return err
		}
		var payload []byte
		var streamErr error
		for chunk := range result.Chunks {
			payload = append(payload, chunk.Payload...)
			if chunk.Err != nil {
				streamErr = chunk.Err
			}
		}
		if streamErr == nil && len(payload) == 0 {
			return fmt.Errorf("redirected stream returned no payload")
		}
		return streamErr
	}
	var resp cliproxyexecutor.Response
	var err error
	if c.operation == "count" {
		resp, err = c.executor.CountTokens(ctx, auth, req, opts)
	} else {
		resp, err = c.executor.Execute(ctx, auth, req, opts)
	}
	if err == nil && len(resp.Payload) == 0 {
		return fmt.Errorf("redirected request returned no payload")
	}
	return err
}

func TestAuthenticatedExecutorsKeepRedirectsOnConfiguredOrigin(t *testing.T) {
	cfg := &config.Config{}
	gemini := NewGeminiExecutor(cfg)
	interactions := NewGeminiInteractionsExecutor(cfg)
	vertex := NewGeminiVertexExecutor(cfg)
	xai := newXAIExecutor(cfg)
	const geminiPayload = `{"contents":[{"role":"user","parts":[{"text":"synthetic private prompt"}]}]}`
	const geminiResponse = `{"candidates":[{"content":{"role":"model","parts":[{"text":"synthetic response"}]},` +
		`"finishReason":"STOP"}]}`
	const interactionsPayload = `{"model":"gemini-2.5-pro","input":"synthetic private prompt"}`
	const interactionsResponse = `{"id":"synthetic-interaction","status":"completed",` +
		`"outputs":[{"type":"text","text":"synthetic response"}]}`
	const interactionsStream = "data: {\"delta\":\"synthetic response\"}\n\nevent: done\n\n"
	const xaiPayload = `{"model":"grok-4.3","input":[{"role":"user","content":"synthetic private prompt"}]}`
	const xaiResponse = `data: {"type":"response.completed","response":{"id":"synthetic-response",` +
		`"object":"response","status":"completed","output":[{"type":"message","role":"assistant",` +
		`"content":[{"type":"output_text","text":"synthetic response"}]}]}}` + "\n\n"
	const compactResponse = `{"id":"synthetic-response","object":"response.compaction",` +
		`"output":[{"type":"compaction","encrypted_content":"synthetic-compaction"}]}`
	cases := []authenticatedRedirectCase{
		{
			name: "gemini-http", executor: gemini, operation: "http", path: "/configured",
			payload: "synthetic private prompt", response: "synthetic response",
		},
		{
			name: "gemini-bearer-http", executor: gemini, operation: "http", path: "/configured",
			payload: "synthetic private prompt", response: "synthetic response", bearer: true,
		},
		{
			name: "gemini-execute", executor: gemini, path: "/v1beta/models/gemini-2.5-pro:generateContent",
			payload: geminiPayload, response: geminiResponse, format: sdktranslator.FormatGemini,
		},
		{
			name: "gemini-stream", executor: gemini, operation: "stream",
			path: "/v1beta/models/gemini-2.5-pro:streamGenerateContent", payload: geminiPayload,
			response: "data: " + geminiResponse + "\n\ndata: [DONE]\n\n", format: sdktranslator.FormatGemini,
		},
		{
			name: "gemini-count", executor: gemini, operation: "count",
			path: "/v1beta/models/gemini-2.5-pro:countTokens", payload: geminiPayload,
			response: `{"totalTokens":1}`, format: sdktranslator.FormatGemini,
		},
		{
			name: "gemini-interactions", executor: interactions, path: "/v1beta/interactions",
			payload: interactionsPayload, response: interactionsResponse, format: sdktranslator.FormatInteractions,
		},
		{
			name: "gemini-interactions-stream", executor: interactions, operation: "stream",
			path:    "/v1beta/interactions",
			payload: interactionsPayload, response: interactionsStream, format: sdktranslator.FormatInteractions,
		},
		{
			name: "vertex-interactions", executor: vertex, path: "/v1beta1/interactions",
			payload: interactionsPayload, response: interactionsResponse, format: sdktranslator.FormatInteractions,
		},
		{
			name: "vertex-interactions-stream", executor: vertex, operation: "stream", path: "/v1beta1/interactions",
			payload: interactionsPayload, response: interactionsStream, format: sdktranslator.FormatInteractions,
		},
		{
			name: "vertex-project-interactions", executor: vertex, projectID: "synthetic-project",
			path:    "/v1beta1/projects/synthetic-project/locations/global/interactions",
			payload: interactionsPayload, response: interactionsResponse, format: sdktranslator.FormatInteractions,
		},
		{
			name: "vertex-project-interactions-stream", executor: vertex, operation: "stream",
			projectID: "synthetic-project",
			path:      "/v1beta1/projects/synthetic-project/locations/global/interactions",
			payload:   interactionsPayload, response: interactionsStream, format: sdktranslator.FormatInteractions,
		},
		{
			name: "xai-http", executor: xai, operation: "http", path: "/configured",
			payload: "synthetic private prompt", response: "synthetic response",
		},
		{
			name: "xai-bearer-http", executor: xai, operation: "http", path: "/configured",
			payload: "synthetic private prompt", response: "synthetic response", bearer: true,
		},
		{
			name: "xai-execute", executor: xai, path: "/responses",
			payload: xaiPayload, response: xaiResponse, format: sdktranslator.FormatOpenAIResponse,
		},
		{
			name: "xai-stream", executor: xai, operation: "stream", path: "/responses",
			payload: xaiPayload, response: xaiResponse, format: sdktranslator.FormatOpenAIResponse,
		},
		{
			name: "xai-compact", executor: xai, operation: "compact", path: "/responses/compact",
			payload: xaiPayload, response: compactResponse, format: sdktranslator.FormatOpenAIResponse,
		},
		{
			name: "xai-compact-stream", executor: xai, operation: "compact-stream", path: "/responses/compact",
			payload: `{"model":"grok-4.3","input":[{"role":"user","content":"synthetic private prompt"},` +
				`{"type":"compaction_trigger"}]}`,
			response: compactResponse, format: sdktranslator.FormatOpenAIResponse,
		},
	}
	for _, path := range []string{xaiImagesGenerationsPath, xaiImagesEditsPath} {
		cases = append(
			cases, authenticatedRedirectCase{
				name: "xai" + path, executor: xai, path: path,
				payload:  `{"model":"grok-imagine-image","prompt":"synthetic private prompt"}`,
				response: `{"data":[{"b64_json":"AA=="}]}`, format: sdktranslator.FromString(xaiImageHandlerType),
			},
		)
	}
	for _, path := range []string{
		xaiVideosGenerationsPath, xaiVideosEditsPath, xaiVideosExtensionsPath, "/videos/synthetic-task",
	} {
		payload := `{"model":"grok-imagine-video","prompt":"synthetic private prompt"}`
		if path == "/videos/synthetic-task" {
			payload = `{"request_id":"synthetic-task"}`
		}
		cases = append(
			cases, authenticatedRedirectCase{
				name: "xai" + path, executor: xai, path: path, payload: payload,
				response: `{"request_id":"synthetic-task","status":"pending"}`,
				format:   sdktranslator.FromString(xaiVideoHandlerType),
			},
		)
	}
	for _, tc := range cases {
		for _, scenario := range []struct {
			name, baseURL, location string
			status                  int
			allowed                 bool
		}{
			{
				"302-host", "https://provider.fixture.invalid", "https://other.fixture.invalid/final", http.StatusFound,
				false,
			},
			{
				"302-port", "https://provider.fixture.invalid", "https://provider.fixture.invalid:8443/final",
				http.StatusFound, false,
			},
			{
				"302-scheme", "https://provider.fixture.invalid", "http://provider.fixture.invalid/final",
				http.StatusFound, false,
			},
			{
				"307-host", "https://provider.fixture.invalid", "https://other.fixture.invalid/final",
				http.StatusTemporaryRedirect, false,
			},
			{
				"307-port", "https://provider.fixture.invalid", "https://provider.fixture.invalid:8443/final",
				http.StatusTemporaryRedirect, false,
			},
			{
				"307-scheme", "https://provider.fixture.invalid", "http://provider.fixture.invalid/final",
				http.StatusTemporaryRedirect, false,
			},
			{
				"302-loopback-target", "https://provider.fixture.invalid", "http://127.0.0.1/internal",
				http.StatusFound, false,
			},
			{
				"307-loopback-target", "https://provider.fixture.invalid", "http://127.0.0.1/internal",
				http.StatusTemporaryRedirect, false,
			},
			{"302-relative", "https://provider.fixture.invalid", "/final", http.StatusFound, true},
			{"relative", "https://provider.fixture.invalid", "/final", http.StatusTemporaryRedirect, true},
			{
				"https-default-port", "https://provider.fixture.invalid", "https://PROVIDER.fixture.invalid:443/final",
				http.StatusTemporaryRedirect, true,
			},
			{
				"http-default-port", "http://provider.fixture.invalid", "http://provider.fixture.invalid:80/final",
				http.StatusTemporaryRedirect, true,
			},
			{"loopback-provider", "http://127.0.0.1:11434", "/final", http.StatusTemporaryRedirect, true},
			{"private-provider", "http://10.0.0.1:11434", "/final", http.StatusTemporaryRedirect, true},
			{"ipv6-loopback-provider", "http://[::1]:11434", "/final", http.StatusTemporaryRedirect, true},
		} {
			t.Run(
				tc.name+"/"+scenario.name, func(t *testing.T) {
					requests := 0
					var initialBody []byte
					var initialMethod string
					var initialCredentials http.Header
					ctx := util.WithRoundTripper(
						t.Context(), proxyTestRoundTripper(
							func(req *http.Request) (*http.Response, error) {
								requests++
								var body []byte
								if req.Body != nil {
									var err error
									body, err = io.ReadAll(req.Body)
									_ = req.Body.Close()
									if err != nil {
										return nil, err
									}
								}
								if requests == 1 {
									if req.URL.Path != tc.path {
										t.Errorf("initial path = %q, want %q", req.URL.Path, tc.path)
									}
									initialMethod, initialBody = req.Method, body
									initialCredentials = req.Header.Clone()
									if req.Header.Get("X-Goog-Api-Key") == "" && req.Header.Get("Authorization") == "" {
										t.Error("initial request is missing synthetic credentials")
									}
									if tc.path != "/videos/synthetic-task" && !bytes.Contains(
										body, []byte("synthetic private prompt"),
									) {
										t.Errorf("initial request is missing private payload: %q", body)
									}
									if strings.Contains(tc.path, "/interactions") {
										if req.Header.Get("Api-Revision") != geminiInteractionsAPIRevision {
											t.Errorf("Api-Revision = %q", req.Header.Get("Api-Revision"))
										}
										wantQuery := ""
										if tc.executor.Identifier() == "vertex" && tc.operation == "stream" {
											wantQuery = "alt=sse"
										}
										if req.URL.RawQuery != wantQuery {
											t.Errorf("Interactions query = %q, want %q", req.URL.RawQuery, wantQuery)
										}
									}
									return &http.Response{
										StatusCode: scenario.status,
										Header:     http.Header{"Location": {scenario.location}},
										Body:       http.NoBody, Request: req,
									}, nil
								}
								if !scenario.allowed {
									t.Errorf(
										"rejected target was dispatched: %s, credentials=%v, body=%q", req.URL,
										req.Header, body,
									)
									return nil, fmt.Errorf("rejected redirect target reached transport")
								}
								wantMethod, wantBody := initialMethod, initialBody
								if scenario.status == http.StatusFound &&
									wantMethod != http.MethodGet && wantMethod != http.MethodHead {
									wantMethod, wantBody = http.MethodGet, nil
								}
								if req.Method != wantMethod || req.URL.Path != "/final" || !bytes.Equal(
									body, wantBody,
								) {
									t.Errorf(
										"same-origin redirect changed method, path or body: %s %s, %q", req.Method,
										req.URL, body,
									)
								}
								for _, header := range []string{"X-Goog-Api-Key", "Authorization"} {
									if req.Header.Get(header) != initialCredentials.Get(header) {
										t.Errorf("same-origin redirect changed %s", header)
									}
								}
								return &http.Response{
									StatusCode: http.StatusOK,
									Header:     http.Header{"Content-Type": {"application/json"}},
									Body:       io.NopCloser(strings.NewReader(tc.response)), Request: req,
								}, nil
							},
						),
					)
					err := tc.run(ctx, scenario.baseURL)
					if scenario.allowed {
						if err != nil || requests != 2 {
							t.Fatalf("same-origin redirect: requests=%d, error=%v", requests, err)
						}
					} else if err == nil || !strings.Contains(
						err.Error(), "outside the configured origin",
					) || requests != 1 {
						t.Fatalf("cross-origin redirect: requests=%d, error=%v", requests, err)
					}
				},
			)
		}
	}
}

func TestAuthenticatedExecutorsLimitSameOriginRedirects(t *testing.T) {
	for _, executor := range []cliproxyauth.ProviderExecutor{
		NewGeminiExecutor(&config.Config{}), newXAIExecutor(&config.Config{}),
	} {
		t.Run(
			executor.Identifier(), func(t *testing.T) {
				requests := 0
				ctx := util.WithRoundTripper(
					t.Context(), proxyTestRoundTripper(
						func(req *http.Request) (*http.Response, error) {
							requests++
							return &http.Response{
								StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {"/next"}},
								Body: http.NoBody, Request: req,
							}, nil
						},
					),
				)
				req, err := http.NewRequestWithContext(
					ctx, http.MethodPost, "https://provider.fixture.invalid/start",
					strings.NewReader("synthetic private prompt"),
				)
				if err != nil {
					t.Fatal(err)
				}
				_, err = executor.HttpRequest(
					ctx, &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "synthetic-redirect-key"}}, req,
				)
				if err == nil || !strings.Contains(
					err.Error(), "stopped after 10 upstream redirects",
				) || requests != 10 {
					t.Fatalf("redirect limit: requests=%d, error=%v", requests, err)
				}
			},
		)
	}
}
