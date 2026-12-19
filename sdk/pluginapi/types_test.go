package pluginapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

type compileTimePlugin struct{}

var _ ModelRegistrar = (*compileTimePlugin)(nil)
var _ ModelProvider = (*compileTimePlugin)(nil)
var _ AuthProvider = (*compileTimePlugin)(nil)
var _ FrontendAuthProvider = (*compileTimePlugin)(nil)
var _ Scheduler = (*compileTimePlugin)(nil)
var _ ProviderExecutor = (*compileTimePlugin)(nil)
var _ HostHTTPClient = (*compileTimePlugin)(nil)
var _ RequestTranslator = (*compileTimePlugin)(nil)
var _ RequestNormalizer = (*compileTimePlugin)(nil)
var _ ResponseTranslator = (*compileTimePlugin)(nil)
var _ ResponseNormalizer = (*compileTimePlugin)(nil)
var _ RequestInterceptor = (*compileTimePlugin)(nil)
var _ RequestLifecyclePlugin = (*compileTimePlugin)(nil)
var _ ResponseInterceptor = (*compileTimePlugin)(nil)
var _ StreamChunkInterceptor = (*compileTimePlugin)(nil)
var _ WebSocketResponseObserver = (*compileTimePlugin)(nil)
var _ ThinkingApplier = (*compileTimePlugin)(nil)
var _ QuotaProvider = (*compileTimePlugin)(nil)
var _ UsagePlugin = (*compileTimePlugin)(nil)
var _ CommandLinePlugin = (*compileTimePlugin)(nil)
var _ ManagementAPI = (*compileTimePlugin)(nil)
var _ ManagementHandler = (*compileTimePlugin)(nil)

func TestMetadataConfigFieldsExposePluginSchema(t *testing.T) {
	meta := Metadata{
		Name:             "example",
		Version:          "1.0.0",
		Author:           "test",
		GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
		Logo:             "https://example.com/logo.svg",
		ConfigFields: []ConfigField{
			{
				Name:        "mode",
				Type:        ConfigFieldTypeEnum,
				EnumValues:  []string{"safe", "fast"},
				Description: "Execution mode.",
			},
		},
	}
	if meta.Logo == "" || len(meta.ConfigFields) != 1 {
		t.Fatalf("metadata missing logo or config fields: %#v", meta)
	}
}

func TestResourceRouteMenuFieldsExposeManagementUIHints(t *testing.T) {
	route := ResourceRoute{
		Path:        "/status",
		Menu:        "Example Status",
		Description: "Shows example plugin status.",
		Handler:     compileTimePlugin{},
	}
	if route.Menu == "" || route.Description == "" {
		t.Fatalf("resource route missing menu fields: %#v", route)
	}
}

func TestHostInjectedHTTPClientIsNotEncodedInPluginJSON(t *testing.T) {
	requests := []struct {
		name string
		req  any
		dst  any
	}{
		{
			name: "auth login start",
			req:  AuthLoginStartRequest{Provider: "plugin-example", HTTPClient: compileTimePlugin{}},
			dst:  &AuthLoginStartRequest{},
		},
		{
			name: "auth login poll",
			req:  AuthLoginPollRequest{Provider: "plugin-example", HTTPClient: compileTimePlugin{}},
			dst:  &AuthLoginPollRequest{},
		},
		{
			name: "auth refresh",
			req:  AuthRefreshRequest{AuthID: "auth-1", HTTPClient: compileTimePlugin{}},
			dst:  &AuthRefreshRequest{},
		},
		{
			name: "auth model",
			req:  AuthModelRequest{AuthID: "auth-1", HTTPClient: compileTimePlugin{}},
			dst:  &AuthModelRequest{},
		},
		{
			name: "executor request",
			req:  ExecutorRequest{Model: "model-1", HTTPClient: compileTimePlugin{}},
			dst:  &ExecutorRequest{},
		},
		{
			name: "executor http request",
			req:  ExecutorHTTPRequest{AuthID: "auth-1", HTTPClient: compileTimePlugin{}},
			dst:  &ExecutorHTTPRequest{},
		},
		{
			name: "quota fetch",
			req:  QuotaFetchRequest{AuthID: "auth-1", HTTPClient: compileTimePlugin{}},
			dst:  &QuotaFetchRequest{},
		},
		{
			name: "quota reset",
			req:  QuotaResetRequest{AuthID: "auth-1", HTTPClient: compileTimePlugin{}},
			dst:  &QuotaResetRequest{},
		},
	}

	for _, tt := range requests {
		raw, errMarshal := json.Marshal(tt.req)
		if errMarshal != nil {
			t.Fatalf("%s marshal error = %v", tt.name, errMarshal)
		}
		if strings.Contains(string(raw), "HTTPClient") {
			t.Fatalf("%s JSON contains host HTTPClient: %s", tt.name, raw)
		}
		withLegacyHTTPClient := append(raw[:len(raw)-1], []byte(`,"HTTPClient":{}}`)...)
		if errUnmarshal := json.Unmarshal(withLegacyHTTPClient, tt.dst); errUnmarshal != nil {
			t.Fatalf("%s unmarshal with legacy HTTPClient object error = %v", tt.name, errUnmarshal)
		}
	}
}

func TestAuthMultiRecordResponsesPreserveNativeAndRPCCompatibility(t *testing.T) {
	tests := []struct {
		name       string
		value      any
		newValue   func() any
		assertWire func(*testing.T, any)
	}{
		{
			name: "parse legacy single auth",
			value: AuthParseResponse{
				Handled: true,
				Auth:    AuthData{ID: "legacy"},
			},
			newValue: func() any { return &AuthParseResponse{} },
			assertWire: func(t *testing.T, value any) {
				response := value.(*AuthParseResponse)
				if response.Auth.ID != "legacy" || response.Auths != nil {
					t.Fatalf("legacy parse response = %#v", response)
				}
			},
		},
		{
			name: "parse explicit handled empty",
			value: AuthParseResponse{
				Handled: true,
				Auth:    AuthData{ID: "must-not-fallback"},
				Auths:   []AuthData{},
			},
			newValue: func() any { return &AuthParseResponse{} },
			assertWire: func(t *testing.T, value any) {
				response := value.(*AuthParseResponse)
				if response.Auths == nil || len(response.Auths) != 0 ||
					response.Auth.ID != "must-not-fallback" {
					t.Fatalf("explicit empty parse response = %#v", response)
				}
			},
		},
		{
			name: "parse batch auths",
			value: AuthParseResponse{
				Handled: true,
				Auths:   []AuthData{{ID: "a"}, {ID: "b"}},
			},
			newValue: func() any { return &AuthParseResponse{} },
			assertWire: func(t *testing.T, value any) {
				response := value.(*AuthParseResponse)
				if len(response.Auths) != 2 || response.Auths[0].ID != "a" || response.Auths[1].ID != "b" {
					t.Fatalf("batch parse response = %#v", response)
				}
			},
		},
		{
			name: "parse original batch auths",
			value: AuthParseResponse{
				Handled: true,
				Auth:    AuthData{Provider: "gemini-cli", ID: "primary.json"},
				Auths: []AuthData{
					{Provider: "gemini-cli", ID: "primary.json"},
					{Provider: "gemini-cli", ID: "primary-project-a.json"},
				},
			},
			newValue: func() any { return &AuthParseResponse{} },
			assertWire: func(t *testing.T, value any) {
				response := value.(*AuthParseResponse)
				if !response.Handled || response.Auth.ID != "primary.json" || len(response.Auths) != 2 ||
					response.Auths[1].ID != "primary-project-a.json" {
					t.Fatalf("original parse response = %#v", response)
				}
			},
		},
		{
			name: "poll original batch auths",
			value: AuthLoginPollResponse{
				Status: AuthLoginStatusSuccess,
				Auth:   AuthData{Provider: "gemini-cli", ID: "primary.json"},
				Auths: []AuthData{
					{Provider: "gemini-cli", ID: "primary.json"},
					{Provider: "gemini-cli", ID: "primary-project-a.json"},
				},
			},
			newValue: func() any { return &AuthLoginPollResponse{} },
			assertWire: func(t *testing.T, value any) {
				response := value.(*AuthLoginPollResponse)
				if response.Status != AuthLoginStatusSuccess || response.Auth.ID != "primary.json" ||
					len(response.Auths) != 2 || response.Auths[1].ID != "primary-project-a.json" {
					t.Fatalf("original poll response = %#v", response)
				}
			},
		},
		{
			name: "poll batch auths",
			value: AuthLoginPollResponse{
				Status: AuthLoginStatusSuccess,
				Auth:   AuthData{ID: "legacy"},
				Auths:  []AuthData{{ID: "a"}, {ID: "b"}},
			},
			newValue: func() any { return &AuthLoginPollResponse{} },
			assertWire: func(t *testing.T, value any) {
				response := value.(*AuthLoginPollResponse)
				if response.Status != AuthLoginStatusSuccess || len(response.Auths) != 2 ||
					response.Auth.ID != "legacy" {
					t.Fatalf("batch poll response = %#v", response)
				}
			},
		},
	}

	for _, testCase := range tests {
		t.Run(
			testCase.name, func(t *testing.T) {
				raw, errMarshal := json.Marshal(testCase.value)
				if errMarshal != nil {
					t.Fatal(errMarshal)
				}
				decoded := testCase.newValue()
				if errUnmarshal := json.Unmarshal(raw, decoded); errUnmarshal != nil {
					t.Fatal(errUnmarshal)
				}
				testCase.assertWire(t, decoded)
			},
		)
	}
}

func TestHostModelTypesPreserveFields(t *testing.T) {
	request := HostModelExecutionRequest{
		EntryProtocol:  "openai",
		ExitProtocol:   "claude",
		Model:          "gpt-test",
		Stream:         true,
		Body:           []byte(`{"input":"hello"}`),
		Headers:        http.Header{"X-Test": []string{"one", "two"}},
		Query:          url.Values{"alt": []string{"beta"}},
		Alt:            "chat",
		ForcedProvider: "claude",
		AuthID:         "auth-1",
		ProxyURL:       "socks5://localhost:1080",
		Path:           "/v1/images/generations",
	}
	rawRequest, errMarshalRequest := json.Marshal(request)
	if errMarshalRequest != nil {
		t.Fatalf("marshal HostModelExecutionRequest: %v", errMarshalRequest)
	}
	requestJSON := string(rawRequest)
	for _, field := range []string{
		"entry_protocol", "exit_protocol", "model", "stream", "body", "headers", "query", "alt",
		"forced_provider", "auth_id", "proxy_url", "path",
	} {
		if !strings.Contains(requestJSON, `"`+field+`"`) {
			t.Fatalf("HostModelExecutionRequest JSON missing field %q: %s", field, requestJSON)
		}
	}
	var decodedRequest HostModelExecutionRequest
	if errUnmarshalRequest := json.Unmarshal(rawRequest, &decodedRequest); errUnmarshalRequest != nil {
		t.Fatalf("unmarshal HostModelExecutionRequest: %v", errUnmarshalRequest)
	}
	if decodedRequest.EntryProtocol != request.EntryProtocol ||
		decodedRequest.ExitProtocol != request.ExitProtocol ||
		decodedRequest.Model != request.Model ||
		decodedRequest.Stream != request.Stream ||
		string(decodedRequest.Body) != string(request.Body) ||
		decodedRequest.Headers.Get("X-Test") != "one" ||
		decodedRequest.Query.Get("alt") != "beta" ||
		decodedRequest.Alt != request.Alt ||
		decodedRequest.ForcedProvider != request.ForcedProvider ||
		decodedRequest.AuthID != request.AuthID || decodedRequest.ProxyURL != request.ProxyURL ||
		decodedRequest.Path != request.Path {
		t.Fatalf("HostModelExecutionRequest round trip = %#v", decodedRequest)
	}
	if got := decodedRequest.Headers.Values("X-Test"); len(got) != 2 || got[1] != "two" {
		t.Fatalf("HostModelExecutionRequest headers = %#v", decodedRequest.Headers)
	}

	response := HostModelExecutionResponse{
		StatusCode: http.StatusAccepted,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       []byte(`{"ok":true}`),
	}
	rawResponse, errMarshalResponse := json.Marshal(response)
	if errMarshalResponse != nil {
		t.Fatalf("marshal HostModelExecutionResponse: %v", errMarshalResponse)
	}
	responseJSON := string(rawResponse)
	for _, field := range []string{"status_code", "headers", "body"} {
		if !strings.Contains(responseJSON, `"`+field+`"`) {
			t.Fatalf("HostModelExecutionResponse JSON missing field %q: %s", field, responseJSON)
		}
	}
	var decodedResponse HostModelExecutionResponse
	if errUnmarshalResponse := json.Unmarshal(rawResponse, &decodedResponse); errUnmarshalResponse != nil {
		t.Fatalf("unmarshal HostModelExecutionResponse: %v", errUnmarshalResponse)
	}
	if decodedResponse.StatusCode != response.StatusCode ||
		decodedResponse.Headers.Get("Content-Type") != "application/json" ||
		string(decodedResponse.Body) != string(response.Body) {
		t.Fatalf("HostModelExecutionResponse round trip = %#v", decodedResponse)
	}

	streamResponse := HostModelStreamResponse{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"text/event-stream"}},
		StreamID:   "stream-1",
	}
	rawStreamResponse, errMarshalStreamResponse := json.Marshal(streamResponse)
	if errMarshalStreamResponse != nil {
		t.Fatalf("marshal HostModelStreamResponse: %v", errMarshalStreamResponse)
	}
	streamResponseJSON := string(rawStreamResponse)
	for _, field := range []string{"status_code", "headers", "stream_id"} {
		if !strings.Contains(streamResponseJSON, `"`+field+`"`) {
			t.Fatalf("HostModelStreamResponse JSON missing field %q: %s", field, streamResponseJSON)
		}
	}
	var decodedStreamResponse HostModelStreamResponse
	if errUnmarshalStreamResponse := json.Unmarshal(
		rawStreamResponse, &decodedStreamResponse,
	); errUnmarshalStreamResponse != nil {
		t.Fatalf("unmarshal HostModelStreamResponse: %v", errUnmarshalStreamResponse)
	}
	if decodedStreamResponse.StatusCode != streamResponse.StatusCode ||
		decodedStreamResponse.Headers.Get("Content-Type") != "text/event-stream" ||
		decodedStreamResponse.StreamID != streamResponse.StreamID {
		t.Fatalf("HostModelStreamResponse round trip = %#v", decodedStreamResponse)
	}

	readRequest := HostModelStreamReadRequest{StreamID: "stream-1"}
	rawReadRequest, errMarshalReadRequest := json.Marshal(readRequest)
	if errMarshalReadRequest != nil {
		t.Fatalf("marshal HostModelStreamReadRequest: %v", errMarshalReadRequest)
	}
	if !strings.Contains(string(rawReadRequest), `"stream_id"`) {
		t.Fatalf("HostModelStreamReadRequest JSON missing stream_id: %s", rawReadRequest)
	}
	var decodedReadRequest HostModelStreamReadRequest
	if errUnmarshalReadRequest := json.Unmarshal(rawReadRequest, &decodedReadRequest); errUnmarshalReadRequest != nil {
		t.Fatalf("unmarshal HostModelStreamReadRequest: %v", errUnmarshalReadRequest)
	}
	if decodedReadRequest.StreamID != readRequest.StreamID {
		t.Fatalf("HostModelStreamReadRequest round trip = %#v", decodedReadRequest)
	}

	readResponse := HostModelStreamReadResponse{
		Payload: []byte("data: test\n\n"),
		Error:   "temporary stream error",
		Done:    true,
	}
	rawReadResponse, errMarshalReadResponse := json.Marshal(readResponse)
	if errMarshalReadResponse != nil {
		t.Fatalf("marshal HostModelStreamReadResponse: %v", errMarshalReadResponse)
	}
	readResponseJSON := string(rawReadResponse)
	for _, field := range []string{"payload", "error", "done"} {
		if !strings.Contains(readResponseJSON, `"`+field+`"`) {
			t.Fatalf("HostModelStreamReadResponse JSON missing field %q: %s", field, readResponseJSON)
		}
	}
	var decodedReadResponse HostModelStreamReadResponse
	if errUnmarshalReadResponse := json.Unmarshal(
		rawReadResponse, &decodedReadResponse,
	); errUnmarshalReadResponse != nil {
		t.Fatalf("unmarshal HostModelStreamReadResponse: %v", errUnmarshalReadResponse)
	}
	if string(decodedReadResponse.Payload) != string(readResponse.Payload) ||
		decodedReadResponse.Error != readResponse.Error ||
		decodedReadResponse.Done != readResponse.Done {
		t.Fatalf("HostModelStreamReadResponse round trip = %#v", decodedReadResponse)
	}

	closeRequest := HostModelStreamCloseRequest{StreamID: "stream-1"}
	rawCloseRequest, errMarshalCloseRequest := json.Marshal(closeRequest)
	if errMarshalCloseRequest != nil {
		t.Fatalf("marshal HostModelStreamCloseRequest: %v", errMarshalCloseRequest)
	}
	if !strings.Contains(string(rawCloseRequest), `"stream_id"`) {
		t.Fatalf("HostModelStreamCloseRequest JSON missing stream_id: %s", rawCloseRequest)
	}
	var decodedCloseRequest HostModelStreamCloseRequest
	if errUnmarshalCloseRequest := json.Unmarshal(
		rawCloseRequest, &decodedCloseRequest,
	); errUnmarshalCloseRequest != nil {
		t.Fatalf("unmarshal HostModelStreamCloseRequest: %v", errUnmarshalCloseRequest)
	}
	if decodedCloseRequest.StreamID != closeRequest.StreamID {
		t.Fatalf("HostModelStreamCloseRequest round trip = %#v", decodedCloseRequest)
	}
}

func TestRequestInterceptPathRoundTrip(t *testing.T) {
	original := RequestInterceptResponse{Path: "/v1/images/edits"}
	raw, errMarshal := json.Marshal(original)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if !strings.Contains(string(raw), `"path":"/v1/images/edits"`) {
		t.Fatalf("interceptor response path missing from JSON: %s", raw)
	}
	var decoded RequestInterceptResponse
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil || decoded.Path != original.Path {
		t.Fatalf("interceptor path round trip = %+v, %v", decoded, errUnmarshal)
	}
}

func TestSchedulerTypesExposeRoutingFields(t *testing.T) {
	request := SchedulerPickRequest{
		Plugin:    Metadata{Name: "scheduler-plugin"},
		Provider:  "openai",
		Providers: []string{"openai", "gemini"},
		Model:     "gpt-test",
		Stream:    true,
		Options: SchedulerOptions{
			Headers:  map[string][]string{"X-Test": {"1"}},
			Metadata: map[string]any{"tenant": "demo"},
		},
		Candidates: []SchedulerAuthCandidate{
			{
				ID:         "auth-1",
				Provider:   "openai",
				Priority:   10,
				Status:     "ready",
				Attributes: map[string]string{"region": "us"},
				Metadata:   map[string]any{"load": 0.5},
			},
		},
	}
	response := SchedulerPickResponse{
		AuthID:          request.Candidates[0].ID,
		DelegateBuiltin: SchedulerBuiltinRoundRobin,
		Handled:         true,
	}

	if request.Plugin.Name != "scheduler-plugin" {
		t.Fatalf("Plugin.Name = %q", request.Plugin.Name)
	}
	if request.Provider != "openai" {
		t.Fatalf("Provider = %q", request.Provider)
	}
	if len(request.Providers) != 2 || request.Providers[1] != "gemini" {
		t.Fatalf("Providers = %#v", request.Providers)
	}
	if request.Model != "gpt-test" {
		t.Fatalf("Model = %q", request.Model)
	}
	if !request.Stream {
		t.Fatalf("Stream = %v", request.Stream)
	}
	if got := request.Options.Headers["X-Test"]; len(got) != 1 || got[0] != "1" {
		t.Fatalf("Options.Headers = %#v", request.Options.Headers)
	}
	if request.Options.Metadata["tenant"] != "demo" {
		t.Fatalf("Options.Metadata = %#v", request.Options.Metadata)
	}
	if len(request.Candidates) != 1 {
		t.Fatalf("Candidates = %#v", request.Candidates)
	}
	candidate := request.Candidates[0]
	if candidate.ID != "auth-1" || candidate.Provider != "openai" || candidate.Priority != 10 ||
		candidate.Status != "ready" {
		t.Fatalf("Candidate = %#v", candidate)
	}
	if candidate.Attributes["region"] != "us" {
		t.Fatalf("Candidate.Attributes = %#v", candidate.Attributes)
	}
	if candidate.Metadata["load"] != 0.5 {
		t.Fatalf("Candidate.Metadata = %#v", candidate.Metadata)
	}
	if response.AuthID != "auth-1" || response.DelegateBuiltin != SchedulerBuiltinRoundRobin ||
		!response.Handled {
		t.Fatalf("SchedulerPickResponse = %#v", response)
	}
}

func TestSchedulerPickResponseAcceptsLegacyAndSnakeCase(t *testing.T) {
	for _, tc := range []struct {
		payload string
		want    SchedulerPickResponse
	}{
		{`{"AuthID":"legacy","Handled":true}`, SchedulerPickResponse{AuthID: "legacy", Handled: true}},
		{`{"auth_id":"snake","handled":true}`, SchedulerPickResponse{AuthID: "snake", Handled: true}},
		{
			`{"DelegateBuiltin":"round-robin","Handled":true}`,
			SchedulerPickResponse{DelegateBuiltin: "round-robin", Handled: true},
		},
		{
			`{"delegate_builtin":"fill-first","handled":true}`,
			SchedulerPickResponse{DelegateBuiltin: "fill-first", Handled: true},
		},
		{
			`{"AuthID":"legacy","Handled":true,"Reject":true,"RejectCode":"policy","RejectReason":"blocked"}`,
			SchedulerPickResponse{
				AuthID: "legacy", Handled: true, Reject: true, RejectCode: "policy", RejectReason: "blocked",
			},
		},
		{
			`{"auth_id":"snake","handled":true,"reject":true,"reject_code":"quota","reject_reason":"exhausted"}`,
			SchedulerPickResponse{
				AuthID: "snake", Handled: true, Reject: true, RejectCode: "quota", RejectReason: "exhausted",
			},
		},
	} {
		var response SchedulerPickResponse
		if err := json.Unmarshal([]byte(tc.payload), &response); err != nil {
			t.Fatalf("decode scheduler response: %v", err)
		}
		if !reflect.DeepEqual(response, tc.want) {
			t.Fatalf("scheduler response = %#v, want %#v", response, tc.want)
		}
	}
	response := SchedulerPickResponse{
		AuthID: "old", DelegateBuiltin: "round-robin", Handled: true,
		Reject: true, RejectCode: "old", RejectReason: "old",
	}
	if err := json.Unmarshal(
		[]byte((`{"handled":false,"reject":false,"auth_id":"","delegate_builtin":"",` +
			`"reject_code":"","reject_reason":` +
			`""}`)),
		&response,
	); err != nil {
		t.Fatalf("decode explicit false: %v", err)
	}
	if !reflect.DeepEqual(response, SchedulerPickResponse{}) {
		t.Fatalf("explicit false and empty values did not overwrite prior decision: %#v", response)
	}

	response = SchedulerPickResponse{
		AuthID: "keep", DelegateBuiltin: "fill-first", Handled: true, RejectCode: "keep", RejectReason: "keep",
	}
	want := response
	want.Reject = true
	if err := json.Unmarshal([]byte(`{"reject":true}`), &response); err != nil {
		t.Fatalf("decode partial decision: %v", err)
	}
	if !reflect.DeepEqual(response, want) {
		t.Fatalf("omitted fields changed: %#v, want %#v", response, want)
	}
}

func TestSchedulerRejectDetailsJSON(t *testing.T) {
	const rejectBody = `{ "error": {"code":"quota","resets_at":9007199254740993} }`
	for _, raw := range []string{
		`{"Handled":true,"Reject":true,"RejectHTTPStatus":429,"RejectRetryAfterSeconds":17,` +
			`"RejectBody": ` + rejectBody + `}`,
		`{"handled":true,"reject":true,"reject_http_status":429,"reject_retry_after_seconds":17,` +
			`"reject_body": ` + rejectBody + `}`,
	} {
		var response SchedulerPickResponse
		if err := json.Unmarshal([]byte(raw), &response); err != nil {
			t.Fatal(err)
		}
		if response.RejectHTTPStatus != 429 || response.RejectRetryAfterSeconds != 17 ||
			string(response.RejectBody) != `{"error":{"code":"quota","resets_at":9007199254740993}}` {
			t.Fatalf("reject details = %#v", response)
		}
		encoded, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		var decoded SchedulerPickResponse
		if err := json.Unmarshal(encoded, &decoded); err != nil || !reflect.DeepEqual(response, decoded) {
			t.Fatalf("round trip = %#v, %v", decoded, err)
		}
		if err := json.Unmarshal([]byte(`{}`), &decoded); err != nil || !reflect.DeepEqual(response, decoded) {
			t.Fatalf("omitted details = %#v, %v", decoded, err)
		}
		for _, resetPayload := range []string{
			`{"RejectHTTPStatus":0,"RejectRetryAfterSeconds":0,"RejectBody":null}`,
			`{"reject_http_status":null,"reject_retry_after_seconds":null,"reject_body":[]}`,
		} {
			decoded = response
			if err := json.Unmarshal([]byte(resetPayload), &decoded); err != nil || decoded.RejectHTTPStatus != 0 ||
				decoded.RejectRetryAfterSeconds != 0 || decoded.RejectBody != nil || !decoded.Reject {
				t.Fatalf("cleared details = %#v, %v", decoded, err)
			}
		}
	}
}

func TestQuotaPayloadAcceptsCamelAndSnakeCase(t *testing.T) {
	for _, testCase := range []struct {
		name string
		raw  string
	}{
		{
			name: "camel case",
			raw: `{
				"subscription":{"plan":"pro","tierName":"Pro","tierId":"tier-pro"},
				"summary":[
					{"key":"credits_used","label":"Credits used","value":1740.28,"unit":"credits","format":"number"},
					{"key":"charged","label":"Charged","value":29.61,"format":"currency","currency":"USD"}
				],
				"serverTimeOffsetMs":123,
				"groups":[{"displayName":"Requests","buckets":[{
					"window":"daily","remainingFraction":0.8,"resetTime":"2026-09-23T00:00:00Z"
				}]}]
			}`,
		},
		{
			name: "snake case",
			raw: `{
				"subscription":{"plan":"pro","tier_name":"Pro","tier_id":"tier-pro"},
				"server_time_offset_ms":123,
				"groups":[{"display_name":"Requests","buckets":[{
					"window":"daily","remaining_fraction":0.8,"reset_time":"2026-09-23T00:00:00Z"
				}]}]
			}`,
		},
	} {
		t.Run(
			testCase.name, func(t *testing.T) {
				var response QuotaFetchResponse
				if errUnmarshal := json.Unmarshal([]byte(testCase.raw), &response); errUnmarshal != nil {
					t.Fatalf("json.Unmarshal() error = %v", errUnmarshal)
				}
				if response.Subscription == nil || response.Subscription.Plan != "pro" ||
					response.Subscription.TierName != "Pro" || response.Subscription.TierID != "tier-pro" ||
					response.ServerTimeOffsetMs != 123 || len(response.Groups) != 1 ||
					response.Groups[0].DisplayName != "Requests" || len(response.Groups[0].Buckets) != 1 ||
					response.Groups[0].Buckets[0].RemainingFraction != 0.8 ||
					response.Groups[0].Buckets[0].ResetTime != "2026-09-23T00:00:00Z" {
					t.Fatalf("quota response = %#v", response)
				}
				if testCase.name == "camel case" {
					want := []QuotaMetric{
						{
							Key:    "credits_used",
							Label:  "Credits used",
							Value:  1740.28,
							Unit:   "credits",
							Format: "number",
						},
						{Key: "charged", Label: "Charged", Value: 29.61, Format: "currency", Currency: "USD"},
					}
					if len(response.Summary) != len(want) {
						t.Fatalf("quota summary = %#v, want %#v", response.Summary, want)
					}
					for i, metric := range want {
						if response.Summary[i] != metric {
							t.Fatalf("quota summary metric %d = %#v, want %#v", i, response.Summary[i], metric)
						}
					}
				}
			},
		)
	}

	var exhausted QuotaBucket
	if errUnmarshal := json.Unmarshal(
		[]byte(`{"remainingFraction":0,"remaining_fraction":0.8}`), &exhausted,
	); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(explicit zero) error = %v", errUnmarshal)
	}
	if exhausted.RemainingFraction != 0 {
		t.Fatalf("explicit zero RemainingFraction = %v", exhausted.RemainingFraction)
	}
}

// noinspection GoBoolExpressions
func TestQuotaProbeContractRoundTrip(t *testing.T) {
	probe := QuotaProbe{
		URL:    "https://quota.example.test/v1/usage",
		Method: http.MethodPost,
		Data:   map[string]any{"scope": "account"},
		Headers: map[string]string{
			"Authorization": "Bearer " + QuotaProbeTokenPlaceholder,
		},
		Mapping: map[string]string{
			"remaining_fraction": "quota.remaining",
		},
	}
	raw, errMarshal := json.Marshal(probe)
	if errMarshal != nil {
		t.Fatalf("json.Marshal() error = %v", errMarshal)
	}
	var decoded QuotaProbe
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal() error = %v", errUnmarshal)
	}
	if QuotaProbeMetadataKey != "quota_probe" || QuotaProbeTokenPlaceholder != "TOKEN" ||
		decoded.URL != probe.URL || decoded.Method != http.MethodPost ||
		decoded.Headers["Authorization"] != "Bearer TOKEN" ||
		decoded.Mapping["remaining_fraction"] != "quota.remaining" {
		t.Fatalf("quota probe contract = %#v", decoded)
	}
}

func TestModelDiscoveryOutcomeWireValues(t *testing.T) {
	values := map[ModelDiscoveryOutcome]string{
		ModelDiscoveryComplete:     "complete",
		ModelDiscoveryPartial:      "partial",
		ModelDiscoveryInconclusive: "inconclusive",
	}
	for outcome, want := range values {
		if string(outcome) != want {
			t.Fatalf("model discovery outcome = %q, want %q", outcome, want)
		}
	}
	if response := (ModelResponse{}); response.Outcome != "" {
		t.Fatalf("zero ModelResponse outcome = %q, want compatibility default", response.Outcome)
	}

	encoded, errMarshal := json.Marshal(
		ModelResponse{
			Provider: "plugin-provider",
			Models:   []ModelInfo{{ID: "plugin-model"}},
			Outcome:  ModelDiscoveryPartial,
			AuthUpdate: AuthData{
				ID:       "plugin-auth",
				Metadata: map[string]any{"token": "updated"},
			},
		},
	)
	if errMarshal != nil {
		t.Fatalf("json.Marshal(ModelResponse) error = %v", errMarshal)
	}
	var decoded ModelResponse
	if errUnmarshal := json.Unmarshal(encoded, &decoded); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(ModelResponse) error = %v", errUnmarshal)
	}
	if decoded.Provider != "plugin-provider" || decoded.Outcome != ModelDiscoveryPartial ||
		len(decoded.Models) != 1 || decoded.Models[0].ID != "plugin-model" ||
		decoded.AuthUpdate.ID != "plugin-auth" || decoded.AuthUpdate.Metadata["token"] != "updated" {
		t.Fatalf("ModelResponse round trip = %#v", decoded)
	}
}

func (compileTimePlugin) RegisterModels(
	context.Context,
	ModelRegistrationRequest,
) (ModelRegistrationResponse, error) {
	return ModelRegistrationResponse{}, nil
}

func (compileTimePlugin) StaticModels(context.Context, StaticModelRequest) (ModelResponse, error) {
	return ModelResponse{}, nil
}

func (compileTimePlugin) ModelsForAuth(context.Context, AuthModelRequest) (ModelResponse, error) {
	return ModelResponse{}, nil
}

func (compileTimePlugin) Identifier() string { return "compile-time" }

func (compileTimePlugin) ParseAuth(context.Context, AuthParseRequest) (AuthParseResponse, error) {
	return AuthParseResponse{}, nil
}

func (compileTimePlugin) StartLogin(context.Context, AuthLoginStartRequest) (AuthLoginStartResponse, error) {
	return AuthLoginStartResponse{}, nil
}

func (compileTimePlugin) PollLogin(context.Context, AuthLoginPollRequest) (AuthLoginPollResponse, error) {
	return AuthLoginPollResponse{}, nil
}

func (compileTimePlugin) RefreshAuth(context.Context, AuthRefreshRequest) (AuthRefreshResponse, error) {
	return AuthRefreshResponse{}, nil
}

func (compileTimePlugin) Authenticate(context.Context, FrontendAuthRequest) (FrontendAuthResponse, error) {
	return FrontendAuthResponse{}, nil
}

func (compileTimePlugin) Pick(context.Context, SchedulerPickRequest) (SchedulerPickResponse, error) {
	return SchedulerPickResponse{}, nil
}

func (compileTimePlugin) Execute(context.Context, ExecutorRequest) (ExecutorResponse, error) {
	return ExecutorResponse{}, nil
}

func (compileTimePlugin) ExecuteStream(context.Context, ExecutorRequest) (ExecutorStreamResponse, error) {
	return ExecutorStreamResponse{}, nil
}

func (compileTimePlugin) CountTokens(context.Context, ExecutorRequest) (ExecutorResponse, error) {
	return ExecutorResponse{}, nil
}

func (compileTimePlugin) HttpRequest(context.Context, ExecutorHTTPRequest) (ExecutorHTTPResponse, error) {
	return ExecutorHTTPResponse{}, nil
}

func (compileTimePlugin) Do(context.Context, HTTPRequest) (HTTPResponse, error) {
	return HTTPResponse{}, nil
}

func (compileTimePlugin) DoStream(context.Context, HTTPRequest) (HTTPStreamResponse, error) {
	return HTTPStreamResponse{}, nil
}

func (compileTimePlugin) TranslateRequest(context.Context, RequestTransformRequest) (PayloadResponse, error) {
	return PayloadResponse{}, nil
}

func (compileTimePlugin) NormalizeRequest(context.Context, RequestTransformRequest) (PayloadResponse, error) {
	return PayloadResponse{}, nil
}

func (compileTimePlugin) TranslateResponse(context.Context, ResponseTransformRequest) (PayloadResponse, error) {
	return PayloadResponse{}, nil
}

func (compileTimePlugin) NormalizeResponse(context.Context, ResponseTransformRequest) (PayloadResponse, error) {
	return PayloadResponse{}, nil
}

func (compileTimePlugin) InterceptRequestBeforeAuth(context.Context, RequestInterceptRequest) (
	RequestInterceptResponse,
	error,
) {
	return RequestInterceptResponse{}, nil
}

func (compileTimePlugin) InterceptRequestAfterAuth(context.Context, RequestInterceptRequest) (
	RequestInterceptResponse,
	error,
) {
	return RequestInterceptResponse{}, nil
}

func (compileTimePlugin) HandleRequestComplete(context.Context, RequestCompletion) error {
	return nil
}

func (compileTimePlugin) InterceptResponse(context.Context, ResponseInterceptRequest) (
	ResponseInterceptResponse,
	error,
) {
	return ResponseInterceptResponse{}, nil
}

func (compileTimePlugin) InterceptStreamChunk(
	context.Context,
	StreamChunkInterceptRequest,
) (StreamChunkInterceptResponse, error) {
	return StreamChunkInterceptResponse{}, nil
}

func (compileTimePlugin) ObserveWebSocketResponseEvent(context.Context, WebSocketResponseEvent) error {
	return nil
}

func (compileTimePlugin) ApplyThinking(context.Context, ThinkingApplyRequest) (PayloadResponse, error) {
	return PayloadResponse{}, nil
}

func (compileTimePlugin) DescribeQuota(context.Context, QuotaDescribeRequest) (QuotaDescribeResponse, error) {
	return QuotaDescribeResponse{}, nil
}

func (compileTimePlugin) FetchQuota(context.Context, QuotaFetchRequest) (QuotaFetchResponse, error) {
	return QuotaFetchResponse{}, nil
}

func (compileTimePlugin) ResetQuota(context.Context, QuotaResetRequest) (QuotaResetResponse, error) {
	return QuotaResetResponse{}, nil
}

func (compileTimePlugin) HandleUsage(context.Context, UsageRecord) {}

func (compileTimePlugin) RegisterCommandLine(
	context.Context,
	CommandLineRegistrationRequest,
) (CommandLineRegistrationResponse, error) {
	return CommandLineRegistrationResponse{}, nil
}

func (compileTimePlugin) ExecuteCommandLine(context.Context, CommandLineExecutionRequest) (
	CommandLineExecutionResponse,
	error,
) {
	return CommandLineExecutionResponse{}, nil
}

func (compileTimePlugin) RegisterManagement(
	context.Context,
	ManagementRegistrationRequest,
) (ManagementRegistrationResponse, error) {
	return ManagementRegistrationResponse{}, nil
}

func (compileTimePlugin) HandleManagement(context.Context, ManagementRequest) (ManagementResponse, error) {
	return ManagementResponse{}, nil
}
