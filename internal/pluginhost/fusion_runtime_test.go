package pluginhost

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/httpwire"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestInterceptorRequestBodyPolicyUsesEachPluginSchema(t *testing.T) {
	for _, test := range []struct {
		schema                   uint32
		omitResponse, omitHeader bool
	}{
		{2, true, true}, {12, true, true}, {13, false, false},
		{13, true, true}, {13, true, false}, {13, false, true},
	} {
		client := newTestSymbolLookup(&testPlugin{})
		calls := 0
		client.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
			pluginabi.MethodPluginRegister: func(context.Context, []byte) ([]byte, error) {
				return marshalRPCResult(
					rpcRegistration{
						SchemaVersion: test.schema, Capabilities: rpcCapabilities{
							ResponseInterceptor: true, StreamChunkInterceptor: true,
							ResponseInterceptorOmitRequestBodies:     test.omitResponse,
							StreamChunkOmitRequestBodiesOnHeaderInit: test.omitHeader,
						},
					},
				)
			},
		}
		for _, method := range []string{
			pluginabi.MethodResponseInterceptAfter, pluginabi.MethodResponseInterceptStreamChunk,
		} {
			client.methodHandlers[method] = func(_ context.Context, raw []byte) ([]byte, error) {
				calls++
				var got pluginapi.StreamChunkInterceptRequest
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				omit := test.schema >= 13 && test.omitResponse
				if method == pluginabi.MethodResponseInterceptStreamChunk {
					omit = test.schema >= 3
					if got.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
						omit = test.schema >= 13 && test.omitHeader
					}
				}
				if (got.OriginalRequest == nil) != omit || (got.RequestBody == nil) != omit ||
					got.RequestID != "request" || got.Metadata["test"] != "ok" {
					t.Fatalf("schema %d %s omit=%t: %s", test.schema, method, omit, raw)
				}
				return marshalRPCResult(rpcEmptyResponse{})
			}
		}
		plugin, err := registerRPCPlugin(t.Context(), nil, "test", client, pluginabi.MethodPluginRegister, nil)
		if err != nil {
			t.Fatal(err)
		}
		host := newHostWithRecords(capabilityRecord{id: "test", plugin: plugin})
		if !host.IsolatesInterceptorRequestBodies() || !host.HasResponseInterceptorsExcept("") ||
			!host.HasStreamInterceptorsExcept("") || host.HasResponseInterceptorsExcept(" test ") ||
			host.HasStreamInterceptorsExcept(" test ") {
			t.Fatal("host did not report its active response and stream interceptors")
		}
		meta := map[string]any{"test": "ok"}
		host.InterceptResponse(
			t.Context(), pluginapi.ResponseInterceptRequest{
				OriginalRequest: []byte("client"), RequestBody: []byte("provider"), RequestID: "request",
				Metadata: meta,
			},
		)
		for _, index := range []int{pluginapi.StreamChunkHeaderInitIndex, 0} {
			host.InterceptStreamChunk(
				t.Context(), pluginapi.StreamChunkInterceptRequest{
					OriginalRequest: []byte("client"), RequestBody: []byte("provider"),
					RequestID: "request", Metadata: meta, ChunkIndex: index,
				},
			)
		}
		if calls != 3 {
			t.Fatalf("interceptor calls=%d", calls)
		}
	}
}

func TestFusionRPCBodyNegotiatesEachPhase(t *testing.T) {
	for _, version := range []uint32{6, 7, 9, 10} {
		t.Run(
			string(rune('a'+version)), func(t *testing.T) {
				requests := make(map[string]map[string]json.RawMessage)
				client := newTestSymbolLookup(&testPlugin{})
				client.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
					pluginabi.MethodPluginRegister: func(_ context.Context, raw []byte) ([]byte, error) {
						var req rpcLifecycleRequest
						if err := json.Unmarshal(
							raw, &req,
						); err != nil || req.SchemaVersion != pluginabi.SchemaVersion || !req.MultiAuthProviders {
							t.Fatalf("registration request = %#v, %v", req, err)
						}
						return marshalRPCResult(
							rpcRegistration{
								SchemaVersion: version, Capabilities: rpcCapabilities{
									FrontendAuthProvider: true, FrontendAuthProviderOmitBody: true,
									RequestInterceptor: true, RequestInterceptorOmitBodyBefore: true,
								},
							},
						)
					},
				}
				for _, method := range []string{
					pluginabi.MethodFrontendAuthAuthenticate, pluginabi.MethodRequestInterceptBefore,
					pluginabi.MethodRequestInterceptAfter,
				} {
					client.methodHandlers[method] = func(_ context.Context, raw []byte) ([]byte, error) {
						var fields map[string]json.RawMessage
						if err := json.Unmarshal(raw, &fields); err != nil {
							t.Fatal(err)
						}
						requests[method] = fields
						return marshalRPCResult(rpcEmptyResponse{})
					}
				}
				plugin, err := registerRPCPlugin(t.Context(), nil, "body", client, pluginabi.MethodPluginRegister, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = plugin.Capabilities.FrontendAuthProvider.Authenticate(
					t.Context(), pluginapi.FrontendAuthRequest{Body: []byte("wire")},
				); err != nil {
					t.Fatal(err)
				}
				req := pluginapi.RequestInterceptRequest{Body: []byte("wire")}
				if _, err = plugin.Capabilities.RequestInterceptor.InterceptRequestBeforeAuth(
					t.Context(), req,
				); err != nil {
					t.Fatal(err)
				}
				if _, err = plugin.Capabilities.RequestInterceptor.InterceptRequestAfterAuth(
					t.Context(), req,
				); err != nil {
					t.Fatal(err)
				}
				for method, fields := range requests {
					_, hasBody := fields["Body"]
					if want := version == 6 || method == pluginabi.MethodRequestInterceptAfter; hasBody != want {
						t.Fatalf("schema=%d method=%s body present=%t, want %t", version, method, hasBody, want)
					}
				}
			},
		)
	}
	client := newTestSymbolLookup(&testPlugin{})
	client.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
		pluginabi.MethodPluginRegister: func(_ context.Context, raw []byte) ([]byte, error) {
			return marshalRPCResult(
				rpcRegistration{
					SchemaVersion: 8, Capabilities: rpcCapabilities{RequiresRawBodyBefore: true},
				},
			)
		},
	}
	if _, err := registerRPCPlugin(t.Context(), nil, "raw", client, pluginabi.MethodPluginRegister, nil); err == nil {
		t.Fatal("registration accepted unsupported raw-body editing")
	}
}

func TestImageAuthDecodingUsesActiveOverrides(t *testing.T) {
	for _, disabled := range []bool{true, false} {
		manager := coreauth.NewManager(nil, nil, nil)
		if _, err := manager.Register(
			t.Context(), &coreauth.Auth{
				ID: "fixture", Provider: "codex", Disabled: disabled,
				Attributes: map[string]string{"disable_image_generation": "false"},
			},
		); err != nil {
			t.Fatal(err)
		}
		host := New()
		host.runtimeConfig = &config.Config{}
		host.runtimeConfig.DisableImageGeneration = config.DisableImageGenerationAll
		host.executorManager = manager
		called := false
		adapter := &accessAdapter{
			host: host, pluginID: "fixture", schema: 13, provider: frontendAuthProviderFunc{
				identifier: "fixture",
				authenticate: func(
					_ context.Context, req pluginapi.FrontendAuthRequest,
				) (pluginapi.FrontendAuthResponse, error) {
					called = true
					if req.DecodedBody != nil || string(req.Body) != "invalid gzip" {
						t.Error("unexpected image body")
					}
					return pluginapi.FrontendAuthResponse{Authenticated: true}, nil
				},
			},
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader("invalid gzip"))
		req.Header.Set("Content-Encoding", "gzip")
		_, failure := adapter.Authenticate(t.Context(), req)
		if called != disabled || (failure == nil) != disabled {
			t.Fatalf("disabled=%t called=%t error=%v", disabled, called, failure)
		}
	}
}

func TestFusionFrontendAuthDecodedBodyRetainsOriginalReader(t *testing.T) {
	var compressed bytes.Buffer
	zip := gzip.NewWriter(&compressed)
	if _, err := zip.Write([]byte(`{"synthetic":"request"}`)); err != nil {
		t.Fatal(err)
	}
	if err := zip.Close(); err != nil {
		t.Fatal(err)
	}
	original := bytes.Clone(compressed.Bytes())
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(original))
	req.Header.Set("Content-Encoding", "gzip")
	seen := 0
	adapter := &accessAdapter{
		host: New(), pluginID: "body", schema: 7, provider: frontendAuthProviderFunc{
			identifier: "fixture",
			authenticate: func(
				_ context.Context,
				request pluginapi.FrontendAuthRequest,
			) (pluginapi.FrontendAuthResponse, error) {
				seen++
				if !bytes.Equal(request.Body, original) || string(request.DecodedBody) != `{"synthetic":"request"}` {
					t.Fatalf("authentication body sizes = %d and %d", len(request.Body), len(request.DecodedBody))
				}
				return pluginapi.FrontendAuthResponse{Authenticated: true, Principal: "fixture"}, nil
			},
		},
	}
	result, problem := adapter.Authenticate(req.Context(), req)
	if result == nil || problem != nil || seen != 1 {
		t.Fatalf("authentication result=%#v error=%v calls=%d", result, problem, seen)
	}
	downstream, err := io.ReadAll(req.Body)
	if err != nil || !bytes.Equal(downstream, original) || req.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("the downstream reader no longer sees the unchanged request: %v", err)
	}
	tooLarge := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("body"))
	tooLarge.ContentLength = maxPluginRequestBodyBytes + 1
	if _, failure := adapter.Authenticate(
		tooLarge.Context(), tooLarge,
	); failure == nil || failure.HTTPStatusCode() != 413 || seen != 1 {
		t.Fatalf("oversize auth error = %v, calls=%d", failure, seen)
	}

	var packed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&packed, gzip.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Write(bytes.Repeat([]byte(" "), 1024)); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	bounded := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(packed.Bytes()))
	bounded.Header.Set("Content-Encoding", "gzip")
	bounded = bounded.WithContext(httpwire.WithRequestBodyLimit(bounded.Context(), int64(packed.Len())))
	_, failure := adapter.Authenticate(bounded.Context(), bounded)
	if failure == nil || failure.HTTPStatusCode() != http.StatusRequestEntityTooLarge || seen != 1 {
		t.Fatalf("decoded body exceeded deployment cap: failure=%v plugin calls=%d", failure, seen)
	}
}

func TestFusionRPCAuthPortalAndDataProviderRemainSeparate(t *testing.T) {
	var loginPortal, pollPortal, dataProvider string
	var refreshRequest pluginapi.AuthRefreshRequest
	client := newTestSymbolLookup(&testPlugin{})
	client.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
		pluginabi.MethodPluginRegister: func(context.Context, []byte) ([]byte, error) {
			return marshalRPCResult(
				rpcRegistration{
					SchemaVersion: 10, Capabilities: rpcCapabilities{AuthProvider: true},
				},
			)
		},
		pluginabi.MethodAuthIdentifier: func(context.Context, []byte) ([]byte, error) {
			return marshalRPCResult(
				rpcIdentifierResponse{
					Identifier: "login-a", Identifiers: []string{"login-b"},
					CredentialProviders: []string{"data-provider"},
					Entries:             []pluginapi.AuthProviderEntry{{Identifier: "login-b", Name: "Second portal"}},
				},
			)
		},
		pluginabi.MethodAuthLoginStart: func(_ context.Context, raw []byte) ([]byte, error) {
			var req pluginapi.AuthLoginStartRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
			loginPortal = req.Provider
			return marshalRPCResult(pluginapi.AuthLoginStartResponse{State: "state"})
		},
		pluginabi.MethodAuthLoginPoll: func(_ context.Context, raw []byte) ([]byte, error) {
			var req pluginapi.AuthLoginPollRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
			pollPortal = req.Provider
			return marshalRPCResult(
				pluginapi.AuthLoginPollResponse{
					Status: pluginapi.AuthLoginStatusSuccess,
					Auth:   pluginapi.AuthData{ID: "account", Provider: "data-provider"},
				},
			)
		},
		pluginabi.MethodAuthRefresh: func(_ context.Context, raw []byte) ([]byte, error) {
			if err := json.Unmarshal(raw, &refreshRequest); err != nil {
				return nil, err
			}
			return marshalRPCResult(
				pluginapi.AuthRefreshResponse{
					Auth: pluginapi.AuthData{
						StorageJSON: []byte(`{"change":"new","plugin_oauth_portal":"login-a"}`),
						Metadata:    map[string]any{pluginOAuthPortalMetadataKey: "login-a"},
					},
				},
			)
		},
		pluginabi.MethodAuthParse: func(_ context.Context, raw []byte) ([]byte, error) {
			var req pluginapi.AuthParseRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
			dataProvider = req.Provider
			return marshalRPCResult(pluginapi.AuthParseResponse{})
		},
	}
	plugin, err := registerRPCPlugin(t.Context(), nil, "portal", client, pluginabi.MethodPluginRegister, nil)
	if err != nil {
		t.Fatal(err)
	}
	host := newHostWithRecords(capabilityRecord{id: "portal", plugin: plugin})
	info := host.RegisteredPlugins()[0]
	if info.OAuthProvider != "login-a" || len(info.AuthProviders) != 2 ||
		info.AuthProviders[1].Name != "Second portal" {
		t.Fatalf("published portal metadata = %+v", info.AuthProviders)
	}
	for _, check := range []struct {
		portal, provider string
		allowed          bool
	}{
		{"login-b", "data-provider", true},
		{"unused", "data-provider", false},
		{"login-b", "login-b", false},
		{"login-b", "", false},
	} {
		if allowed := host.AllowsOAuthPortalProvider(check.portal, check.provider); allowed != check.allowed {
			t.Fatalf("credential provider relation %+v, got %t", check, allowed)
		}
	}
	old := plugin
	old.SchemaVersion = 6
	oldHost := newHostWithRecords(
		capabilityRecord{id: "legacy", priority: 10, plugin: old},
		capabilityRecord{id: "portal", priority: 1, plugin: plugin},
	)
	if oldHost.AllowsOAuthPortalProvider("login-a", "data-provider") {
		t.Fatal("legacy portal was authorized by another plugin's registration")
	}
	started, handled, err := host.StartLogin(t.Context(), "login-b", "https://local.invalid")
	if err != nil || !handled || started.Provider != "login-b" || loginPortal != "login-b" {
		t.Fatalf("login started=%+v handled=%t portal=%s err=%v", started, handled, loginPortal, err)
	}
	result, handled, err := host.PollLogin(t.Context(), "login-b", "state")
	if err != nil || !handled || pollPortal != "login-b" || result.Auth.Provider != "data-provider" {
		t.Fatalf("login result=%+v handled=%t portal=%s err=%v", result, handled, pollPortal, err)
	}
	result.Auth.StorageJSON = []byte(`{"unknown":"keep","change":"old"}`)
	auth := host.AuthDataToCoreAuth(result.Auth, "", "fixture.json")
	refreshed, handled, err := host.refreshAuth(t.Context(), auth)
	if err != nil || !handled || refreshed.ID != "account" || refreshed.Provider != "data-provider" ||
		refreshRequest.OAuthProvider != "login-b" ||
		refreshRequest.AuthProvider != "data-provider" || refreshRequest.AuthID != "account" {
		t.Fatalf("refresh changed the selected account or portal: handled=%t error=%v", handled, err)
	}
	var stored map[string]any
	if err := decodePluginStorageJSON(storageJSONFromAuth(refreshed), &stored); err != nil ||
		stored[pluginOAuthPortalMetadataKey] != "login-b" || stored["unknown"] != "keep" || stored["change"] != "new" {
		t.Fatalf("refresh did not preserve the host portal and the existing storage fields: %v", err)
	}
	_, _, err = host.ParseAuths(t.Context(), pluginapi.AuthParseRequest{Provider: "data-provider"})
	if err != nil || dataProvider != "data-provider" {
		t.Fatalf("parse provider=%q err=%v", dataProvider, err)
	}
	if _, handled, _ := host.StartLogin(t.Context(), "data-provider", "https://local.invalid"); handled {
		t.Fatal("data provider unexpectedly exposed a login entry")
	}
}

func TestPluginSSEFramingKeepsFieldsAcrossChunkBoundaries(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n", "\r"} {
		wire := ": heartbeat" + newline + newline +
			"extension: value" + newline + "id: 7" + newline + "retry: 10" + newline +
			"data" + newline + `data: {"type":"response.output_text.delta",` + newline +
			`data: "delta":"answer"}` + newline + newline +
			`data: {"type":"response.completed"}` + newline + newline
		for _, fragmented := range []bool{false, true} {
			in := make(chan pluginapi.ExecutorStreamChunk, len(wire))
			if fragmented {
				for i := range len(wire) {
					in <- pluginapi.ExecutorStreamChunk{Payload: []byte(wire[i : i+1])}
				}
			} else {
				in <- pluginapi.ExecutorStreamChunk{Payload: []byte(wire)}
			}
			close(in)
			var chunks []pluginapi.ExecutorStreamChunk
			for chunk := range deframeExecutorStream(t.Context(), in, sdktranslator.FormatOpenAIResponse, true) {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
				chunks = append(chunks, chunk)
			}
			if len(chunks) != 3 {
				t.Fatalf("newline=%q fragmented=%t chunks=%+v", newline, fragmented, chunks)
			}
			data, framed := executorSSEData(chunks[1].Payload)
			if !framed || string(data) != "\n{\"type\":\"response.output_text.delta\",\n\"delta\":\"answer\"}" ||
				!executorStreamHasOutput(data) || !bytes.Contains(chunks[1].Payload, []byte("extension: value\n")) {
				t.Fatalf("newline=%q fragmented=%t data=%q event=%q", newline, fragmented, data, chunks[1].Payload)
			}
		}
	}
	for _, strict := range []bool{false, true} {
		in := make(chan pluginapi.ExecutorStreamChunk, 1)
		in <- pluginapi.ExecutorStreamChunk{Payload: []byte(`data: {"type":"response.completed"}`)}
		close(in)
		chunk := <-deframeExecutorStream(t.Context(), in, sdktranslator.FormatOpenAIResponse, strict)
		if (chunk.Err != nil) != strict {
			t.Fatalf("strict=%t chunk=%+v", strict, chunk)
		}
	}
	in := make(chan pluginapi.ExecutorStreamChunk, 1)
	in <- pluginapi.ExecutorStreamChunk{
		Payload: append(
			[]byte("data: "), bytes.Repeat([]byte{'x'}, maxPluginSSEEventBytes)...,
		),
	}
	close(in)
	chunk := <-deframeExecutorStream(t.Context(), in, sdktranslator.FormatOpenAIResponse, true)
	if chunk.Err == nil || len(chunk.Payload) != 0 {
		t.Fatal("oversized event escaped the framing limit")
	}
}

func TestFusionStreamDeframesAndRejectsUnconfirmedEnd(t *testing.T) {
	for _, complete := range []bool{false, true} {
		in := make(chan pluginapi.ExecutorStreamChunk, 4)
		in <- pluginapi.ExecutorStreamChunk{Payload: []byte("ev")}
		in <- pluginapi.ExecutorStreamChunk{
			Payload: []byte("ent: example\r\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\r\n"),
		}
		in <- pluginapi.ExecutorStreamChunk{Payload: []byte("\r\n")}
		if complete {
			in <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: {\"type\":\"response.completed\"}\n\n")}
		}
		close(in)
		var chunks []pluginapi.ExecutorStreamChunk
		for chunk := range deframeExecutorStream(t.Context(), in, sdktranslator.FormatOpenAIResponse, true) {
			chunks = append(chunks, chunk)
		}
		if len(chunks) != 2 || !bytes.HasPrefix(chunks[0].Payload, []byte("event: example")) ||
			!bytes.Contains(
				chunks[0].Payload, []byte(`"delta":"hi"`),
			) || chunks[0].Err != nil || (chunks[1].Err == nil) != complete {
			t.Fatalf("complete=%t chunks=%+v", complete, chunks)
		}
	}
}

func TestFusionRedirectPolicyStripsCredentialsAfterAnOriginChange(t *testing.T) {
	first := httptest.NewRequest(http.MethodGet, "https://one.invalid/start", nil)
	same := httptest.NewRequest(http.MethodGet, "https://one.invalid:443/next", nil)
	header := http.Header{"x-api-key": {"synthetic-key"}, "X-Request-Id": {"correlation"}}
	same.Header = header.Clone()
	stripPluginRedirectCredentials(same, []*http.Request{first})
	if !reflect.DeepEqual(same.Header, header) {
		t.Fatal("same-origin redirect changed the request headers")
	}
	foreign := httptest.NewRequest(http.MethodGet, "https://two.invalid/next", nil)
	stripPluginRedirectCredentials(same, []*http.Request{first, foreign})
	if len(same.Header) != 1 || same.Header.Get("X-Request-ID") != "correlation" {
		t.Fatalf("redirect header keys = %v", same.Header)
	}
}

func TestFusionRequestScopedModelsChecksCallbackInstanceAndAuthIndex(t *testing.T) {
	host := New()
	auth := &coreauth.Auth{ID: "fusion-model-fixture", Provider: "synthetic-provider", Index: "index-1"}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "synthetic-model"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	instance := &hostCallbackInstance{id: 20}
	callback, done := host.openCallbackContextForPluginInstance(
		withPluginAuthModels(t.Context(), auth), "models", instance,
	)
	defer done()
	payload, err := json.Marshal(pluginapi.HostAuthModelsRequest{HostCallbackID: callback, AuthIndex: "index-1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := withHostCallbackInstance(withHostCallbackPluginID(t.Context(), "models"), instance)
	raw, err := host.callFromPlugin(ctx, pluginabi.MethodHostAuthModels, payload)
	if err != nil {
		t.Fatal(err)
	}
	models, err := decodeRPCEnvelope[pluginapi.HostAuthModelsResponse](raw)
	if err != nil || len(models.Credentials) != 1 || !reflect.DeepEqual(
		models.Credentials[0].Models, []string{"synthetic-model"},
	) {
		t.Fatalf("models=%+v err=%v", models, err)
	}
	if _, err := host.callFromPlugin(
		withHostCallbackInstance(ctx, &hostCallbackInstance{id: 21}), pluginabi.MethodHostAuthModels, payload,
	); err == nil {
		t.Fatal("another generation accessed the callback")
	}
}

func TestFusionPluginUsageKeepsMeasuredModalityAndUnknowns(t *testing.T) {
	delivered := make(chan pluginapi.UsageRecord, 1)
	adapter := &usageAdapter{
		host: New(), pluginID: "usage-fixture", plugin: usagePluginFunc(
			func(_ context.Context, record pluginapi.UsageRecord) {
				delivered <- record
			},
		),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	publisher := coreusage.NewManager(1)
	defer publisher.Stop()
	publisher.Register(adapter)
	native := coreusage.Record{
		ExecutionID: "event-modality", AuthIndex: "selected", ResponseServiceTier: "flex",
		Detail: coreusage.Detail{
			InputTokens: 11, CacheReadTokens: 4, CacheCreation5mInputTokens: 9,
			BillingMetadata: &coreusage.BillingMetadata{
				SchemaVersion: 1, Modalities: []coreusage.ModalityTokenUsage{
					{Category: "uncached_input", Modality: "text", Tokens: 7},
					{Category: "cache_read", Modality: "text", Tokens: 4},
					{Category: "uncached_input", Modality: "image", Tokens: 3},
					{Category: "output", Modality: "audio", Tokens: 0},
				},
			},
		},
	}
	if err := publisher.Publish(coreusage.WithSelectionID(ctx, "selected-credential"), native); err != nil {
		t.Fatal(err)
	}
	var received pluginapi.UsageRecord
	select {
	case received = <-delivered:
	case <-ctx.Done():
		t.Fatalf("plugin usage was not delivered: %v", ctx.Err())
	}
	if received.RequestID != "event-modality" || received.SelectionID != "selected-credential" ||
		received.AuthIndex != "selected" ||
		received.EffectiveServiceTier != "flex" {
		t.Fatalf("selection or tier changed: %+v", received)
	}
	encoded, err := json.Marshal(received.Detail)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"TextInputTokens": "11", "CachedTextTokens": "4", "AudioOutputTokens": "0", "CacheCreation5mTokens": "9",
	} {
		if string(wire[name]) != want {
			t.Fatalf("%s = %s, want %s", name, wire[name], want)
		}
	}
	if wire["ImageInputTokens"] != nil || wire["CacheCreation1hTokens"] != nil {
		t.Fatal("unreported cached or TTL counts appeared in plugin usage")
	}
}

func TestFusionExternalUsageRetriesOnlyUnacknowledgedConsumers(t *testing.T) {
	var calls []string
	attemptError := errors.New("consumer did not acknowledge")
	makeConsumer := func(id string) capabilityRecord {
		client := newTestSymbolLookup(&testPlugin{})
		client.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
			pluginabi.MethodUsageHandle: func(_ context.Context, raw []byte) ([]byte, error) {
				calls = append(calls, id)
				var record pluginapi.UsageRecord
				if err := json.Unmarshal(
					raw, &record,
				); err != nil || record.APIKey != "" ||
					record.RequestID != "event-1" || record.ResponseHeaders.Get("Set-Cookie") != "" {
					t.Errorf("consumer received unexpected usage metadata: %v", err)
				}
				if id == "second" && len(calls) == 2 {
					return nil, attemptError
				}
				return marshalRPCResult(rpcEmptyResponse{})
			},
		}
		return capabilityRecord{
			id: id, plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					UsagePlugin: &rpcPluginAdapter{id: id, client: client},
				},
			},
		}
	}
	first, second := makeConsumer("first"), makeConsumer("second")
	host := newHostWithRecords(first, second)
	event := pluginapi.UsageRecord{
		RequestID: "event-1", APIKey: "synthetic", ResponseHeaders: http.Header{"Set-Cookie": []string{"synthetic"}},
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := host.HandleUsage(ctx, event); !errors.Is(err, attemptError) {
		t.Fatalf("first delivery error = %v", err)
	}
	host.snapshot.Store(emptySnapshot())
	if host.HasUsagePlugins() || !errors.Is(host.HandleUsage(ctx, event), ErrUsageDeliveryUnavailable) {
		t.Fatal("retiring an unacknowledged consumer cannot complete an existing event")
	}
	host.snapshot.Store(&Snapshot{enabled: true, records: []capabilityRecord{first, second, makeConsumer("third")}})
	if err := host.HandleUsage(ctx, event); err != nil {
		t.Fatal(err)
	}
	if err := host.HandleUsage(ctx, event); err != nil || !reflect.DeepEqual(
		calls, []string{"first", "second", "second"},
	) {
		t.Fatalf("delivery calls=%v err=%v", calls, err)
	}
}
