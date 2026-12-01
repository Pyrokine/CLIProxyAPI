package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	claudehandler "github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/claude"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const threadFixtureModel = "claude-opus-4-7"

func threadFixtureAuth(id, key string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: id, Provider: "claude", Attributes: map[string]string{"api_key": key}}
}

func newThreadFixtureManager(
	t *testing.T,
	cfg *config.Config,
	credentials ...*cliproxyauth.Auth,
) *cliproxyauth.Manager {
	t.Helper()
	m := cliproxyauth.NewManager(nil, nil, nil)
	m.SetHomeClientProvider(func() cliproxyauth.HomeClient { return nil })
	m.SetConfig(cfg)
	m.RegisterExecutor(NewClaudeExecutor(cfg))
	for _, credential := range credentials {
		registry.GetGlobalRegistry().RegisterClient(
			credential.ID, "claude", []*registry.ModelInfo{{ID: threadFixtureModel}},
		)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
		if _, err := m.Register(t.Context(), credential); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

func threadFixtureRequest(thread string) cliproxyexecutor.Request {
	return cliproxyexecutor.Request{
		Model: threadFixtureModel,
		Payload: []byte(
			`{"model":"` + threadFixtureModel +
				`","max_tokens":32,"messages":[{"role":"user","content":"synthetic"}]` + thread + `}`,
		),
	}
}

func threadFixtureContinue(id string) string {
	return fmt.Sprintf(`,"thread":{"type":"continue","previous_message_id":%q}`, id)
}

func threadFixtureOptions() cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Metadata:     map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "synthetic-caller"},
	}
}

type threadFixtureTransport func(*http.Request) (*http.Response, error)

func (transport threadFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func (transport threadFixtureTransport) RoundTripperFor(*cliproxyauth.Auth) http.RoundTripper {
	return transport
}

func threadFixtureResponse(req *http.Request, status int, contentType string, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Request: req, Header: http.Header{"Content-Type": {contentType}},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func threadFixtureMessage(id, reason string) string {
	return fmt.Sprintf(
		(`{"id":%q,"type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"ok"}],` +
			`"stop_reason":%q,"usage":{"input_tokens":1,"output_tokens":1}}`),
		id,
		threadFixtureModel,
		reason,
	)
}

func requireThreadStatus(t *testing.T, err error, status int) {
	t.Helper()
	if err == nil || clienterror.HTTPStatusFromError(err) != status {
		t.Fatalf("error=%v, want HTTP %d", err, status)
	}
}

func TestNativeClaudeThreadRoutesAndFreezesWire(t *testing.T) {
	first := threadFixtureAuth(t.Name()+"-first", "synthetic-first-key")
	second := threadFixtureAuth(t.Name()+"-second", "synthetic-second-key")
	cfg := &config.Config{}
	m := newThreadFixtureManager(t, cfg, first, second)
	var calls int
	var originalBetas string
	transport := threadFixtureTransport(
		func(req *http.Request) (*http.Response, error) {
			calls++
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			if req.URL.Host != "api.anthropic.com" || req.URL.Path != "/v1/messages" {
				return nil, fmt.Errorf("unexpected test endpoint %s", req.URL)
			}
			betas := helps.HeaderValueCaseInsensitive(req.Header, "Anthropic-Beta")
			root := gjson.ParseBytes(body)
			switch root.Get("thread.type").Str {
			case "create":
				originalBetas = betas
				for _, beta := range []string{claudeMessageThreadsBeta, "fixture-header-beta", "fixture-body-beta"} {
					if !claudeRequestedBetas(betas, nil)[beta] {
						return nil, fmt.Errorf("create is missing %q in %q", beta, betas)
					}
				}
			case "continue":
				if req.Header.Get("X-Api-Key") != "synthetic-first-key" || betas != originalBetas ||
					root.Get(
						"thread.previous_message_id",
					).Str != "msg_1" || root.Get("system").Exists() || root.Get("tools").Exists() {
					return nil, errors.New("continuation changed the pinned wire profile")
				}
				if root.Get("messages.#").Int() != 1 ||
					root.Get("messages.0.content.0.text").Str != "synthetic" &&
						root.Get("messages.0.content").Str != "synthetic" {
					return nil, errors.New("continuation did not send only the new message")
				}
				if root.Get("metadata.fixture_thread_expired").Bool() {
					return threadFixtureResponse(
						req,
						404,
						"application/json",
						(`{"type":"error","error":{"type":"not_found_error","message":"expired","details":{` +
							`"error_code":"thread_not_found"}}}`),
					), nil
				}
			case "":
				if betas != claudeMessageThreadsBeta {
					return nil, errors.New("ordinary supplied beta did not retain existing pass-through")
				}
			}
			return threadFixtureResponse(
				req, 200, "application/json", threadFixtureMessage(fmt.Sprintf("msg_%d", calls), "end_turn"),
			), nil
		},
	)
	ctx := util.WithRoundTripper(t.Context(), transport)
	opts := threadFixtureOptions()
	opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = first.ID
	opts.Headers = http.Header{"Anthropic-Beta": {"fixture-header-beta"}}
	firstRequest := threadFixtureRequest(
		`,"thread":{"type":"create"},"system":"fixture system","betas":["fixture-body-beta"]`,
	)
	response, err := m.Execute(ctx, []string{"claude"}, firstRequest, opts)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(response.Payload, "id").Str != "msg_1" {
		t.Fatalf("create response=%s, want msg_1", response.Payload)
	}
	cont := threadFixtureRequest(threadFixtureContinue("msg_1"))
	m.RegisterExecutor(NewClaudeExecutor(cfg))
	if _, err := m.Execute(ctx, []string{"claude"}, cont, threadFixtureOptions()); err != nil {
		t.Fatalf("continuation after executor reload: %v", err)
	}
	for _, tc := range []struct {
		name    string
		params  map[string]any
		request cliproxyexecutor.Request
		status  int
	}{
		{"changed beta policy", map[string]any{"betas": []string{"fixture-managed-beta"}}, cont, 409},
		{"injected continue system", map[string]any{"system": "fixture"}, cont, 400},
		{
			"rule cannot invent thread", map[string]any{"thread": map[string]any{"type": "create"}},
			threadFixtureRequest(""), 400,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				policy := &config.Config{}
				policy.Payload.Override = []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{
							{
								Name: "*", Protocol: "claude",
							},
						}, Params: tc.params,
					},
				}
				m.RegisterExecutor(NewClaudeExecutor(policy))
				_, err := m.Execute(ctx, []string{"claude"}, tc.request, threadFixtureOptions())
				requireThreadStatus(t, err, tc.status)
			},
		)
	}
	m.RegisterExecutor(NewClaudeExecutor(cfg))
	betaOnly := threadFixtureOptions()
	betaOnly.Headers = http.Header{"Anthropic-Beta": {claudeMessageThreadsBeta}}
	if _, err := m.Execute(ctx, []string{"claude"}, threadFixtureRequest(""), betaOnly); err != nil {
		t.Fatalf("ordinary request: %v", err)
	}
	for _, tc := range []struct {
		name, extra string
		opts        func(*cliproxyexecutor.Options)
		status      int
	}{
		{
			name: "other caller", opts: func(o *cliproxyexecutor.Options) {
				o.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = "other-caller"
			}, status: 404,
		},
		{
			name: "no authenticated caller", opts: func(o *cliproxyexecutor.Options) {
				o.Metadata = nil
				o.Headers = http.Header{"X-Api-Key": {"unverified"}}
			}, status: 404,
		},
		{
			name: "conflicting pin",
			opts: func(o *cliproxyexecutor.Options) {
				o.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = second.ID
			},
			status: 409,
		},
		{
			name:   "new header beta",
			opts:   func(o *cliproxyexecutor.Options) { o.Headers = http.Header{"Anthropic-Beta": {"changed-beta"}} },
			status: 409,
		},
		{name: "new body beta", extra: `,"betas":["changed-beta"]`, status: 409},
		{name: "fast needs new beta", extra: `,"speed":"fast"`, status: 409},
		{name: "system null", extra: `,"system":null`, status: 400},
		{name: "tools null", extra: `,"tools":null`, status: 400},
		{name: "repeated thread", extra: `,"thread":{"type":"create"}`, status: 400},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				opts := threadFixtureOptions()
				if tc.opts != nil {
					tc.opts(&opts)
				}
				_, err := m.Execute(
					ctx, []string{"claude"}, threadFixtureRequest(threadFixtureContinue("msg_1")+tc.extra), opts,
				)
				requireThreadStatus(t, err, tc.status)
			},
		)
	}
	_, err = m.Execute(
		ctx, []string{"claude"}, threadFixtureRequest(threadFixtureContinue("msg_3")), threadFixtureOptions(),
	)
	requireThreadStatus(t, err, 404)
	_, err = m.Execute(
		ctx, []string{"claude"},
		threadFixtureRequest(threadFixtureContinue("msg_1")+`,"metadata":{"fixture_thread_expired":true}`),
		threadFixtureOptions(),
	)
	requireThreadStatus(t, err, 404)
	var requestErr cliproxyexecutor.RequestScopedError
	if !errors.As(err, &requestErr) || !requestErr.IsRequestScoped() {
		t.Fatalf("upstream stale Thread would affect its credential: %v", err)
	}
	changed := first.Clone()
	changed.Attributes["api_key"] = "synthetic-replacement"
	if _, err := m.Update(t.Context(), changed); err != nil {
		t.Fatal(err)
	}
	_, err = m.Execute(ctx, []string{"claude"}, cont, threadFixtureOptions())
	requireThreadStatus(t, err, 404)
	if calls != 4 {
		t.Fatalf("unexpected number of attempts with the synthetic upstream: %d", calls)
	}
}

func TestNativeClaudeThreadPublicErrorsAndCount(t *testing.T) {
	cfg := &config.Config{}
	m := newThreadFixtureManager(t, cfg, threadFixtureAuth(t.Name(), "synthetic-api-key"))
	var sent int
	transport := threadFixtureTransport(
		func(req *http.Request) (*http.Response, error) {
			sent++
			if req.URL.Path != "/v1/messages/count_tokens" {
				return nil, fmt.Errorf("unexpected route %s", req.URL)
			}
			body, err := io.ReadAll(req.Body)
			if err != nil || gjson.GetBytes(body, "thread").Exists() || gjson.GetBytes(body, "messages.#").Int() != 1 {
				return nil, errors.New("count did not receive the complete stateless request")
			}
			return threadFixtureResponse(req, 200, "application/json", `{"input_tokens":7}`), nil
		},
	)
	m.SetRoundTripperProvider(transport)
	handler := claudehandler.NewCodeAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, m))
	run := func(path string, req cliproxyexecutor.Request, serve func(*gin.Context)) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(req.Payload)).WithContext(t.Context())
		c.Set("apiKey", "synthetic-caller")
		serve(c)
		return rec
	}
	continuation := threadFixtureRequest(threadFixtureContinue("msg_missing"))
	for _, stream := range []string{"", `,"stream":true`} {
		rec := run(
			"/v1/messages", threadFixtureRequest(threadFixtureContinue("msg_missing")+stream), handler.ClaudeMessages,
		)
		if rec.Code != 404 || gjson.Get(rec.Body.String(), "error.details.error_code").Str != "thread_not_found" {
			t.Fatalf("stream=%q status=%d body=%s", stream, rec.Code, rec.Body)
		}
	}
	rec := run("/v1/messages/count_tokens", continuation, handler.ClaudeCountTokens)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "full conversation") || sent != 0 {
		t.Fatalf("status=%d calls=%d body=%s", rec.Code, sent, rec.Body)
	}
	rec = run("/v1/messages/count_tokens", threadFixtureRequest(""), handler.ClaudeCountTokens)
	if rec.Code != 200 || sent != 1 || gjson.Get(rec.Body.String(), "input_tokens").Int() != 7 {
		t.Fatalf("status=%d calls=%d body=%s", rec.Code, sent, rec.Body)
	}
	// The local count path applies the same rejection without consulting the transport.
	_, err := NewClaudeExecutor(cfg).CountTokens(t.Context(), nil, continuation, threadFixtureOptions())
	requireThreadStatus(t, err, 400)
	local, err := NewClaudeExecutor(cfg).CountTokens(t.Context(), nil, threadFixtureRequest(""), threadFixtureOptions())
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(local.Payload, "input_tokens").Int() <= 0 {
		t.Fatalf("local count=%s, want positive input_tokens", local.Payload)
	}
}

const threadStreamStart = (("event: message_start\ndata: {\"type\":\"message_start\"," +
	"\"message\":{\"id\":\"msg_stream\",") +
	"\"model\":\"claude-opus-4-7\"}}\n\n")

const threadStreamDelta = ("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{" +
	"\"stop_reason\":\"end_turn\"}}\n\n")
const threadStreamStop = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

func TestNativeClaudeThreadStreamCommitsOnlyOnRealStop(t *testing.T) {
	for _, tc := range []struct {
		name, tail       string
		cancel, complete bool
	}{
		{name: "complete", tail: threadStreamStop, complete: true},
		{name: "truncated"},
		{name: "unframed stop", tail: strings.TrimRight(threadStreamStop, "\n")},
		{name: "event name only", tail: "event: message_stop\n\n"},
		{name: "fake terminal", tail: "event: message_stop\ndata: {\"type\":\"ping\"}\n\n"},
		{name: "malformed", tail: "data: {\n\n"},
		{
			name: "upstream refusal event",
			tail: ("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"permission_error\"," +
				"\"message\":\"synthetic policy refusal\"}}\n\n"),
		},
		{name: "canceled", cancel: true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				m := newThreadFixtureManager(t, &config.Config{}, threadFixtureAuth(t.Name(), "synthetic-stream-key"))
				prefixRead := make(chan struct{})
				release := make(chan struct{})
				writerDone := make(chan struct{})
				reader, writer := io.Pipe()
				go func() {
					defer close(writerDone)
					defer func() { _ = writer.Close() }()
					_, _ = io.WriteString(writer, threadStreamStart+threadStreamDelta)
					close(prefixRead)
					<-release
					_, _ = io.WriteString(writer, tc.tail)
				}()
				t.Cleanup(
					func() {
						_ = reader.Close()
						select {
						case <-release:
						default:
							close(release)
						}
						<-writerDone
					},
				)
				var beta string
				transport := threadFixtureTransport(
					func(req *http.Request) (*http.Response, error) {
						body, err := io.ReadAll(req.Body)
						if err != nil {
							return nil, err
						}
						wireBeta := helps.HeaderValueCaseInsensitive(req.Header, "Anthropic-Beta")
						if gjson.GetBytes(body, "thread.type").Str == "continue" {
							if beta != wireBeta {
								return nil, errors.New("stream owner lost its final beta")
							}
							return threadFixtureResponse(
								req, 200, "application/json", threadFixtureMessage("msg_next", "end_turn"),
							), nil
						}
						beta = wireBeta
						return &http.Response{
							StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader,
							Request: req,
						}, nil
					},
				)
				ctx := util.WithRoundTripper(t.Context(), transport)
				streamCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				opts := threadFixtureOptions()
				opts.Stream = true
				stream, err := m.ExecuteStream(
					streamCtx, []string{"claude"},
					threadFixtureRequest(`,"stream":true,"thread":{"type":"create"},"betas":["fixture-stream-beta"]`),
					opts,
				)
				if err != nil {
					t.Fatal(err)
				}
				first := <-stream.Chunks
				if first.Err != nil || !bytes.Contains(first.Payload, []byte("message_start")) {
					t.Fatalf("first=%+v", first)
				}
				<-prefixRead
				continueNow := func() error {
					_, err := m.Execute(
						ctx, []string{"claude"}, threadFixtureRequest(threadFixtureContinue("msg_stream")),
						threadFixtureOptions(),
					)
					return err
				}
				requireThreadStatus(t, continueNow(), 404)
				select {
				case chunk := <-stream.Chunks:
					t.Fatalf("terminal was released before upstream stop: %+v", chunk)
				default:
				}
				if tc.cancel {
					cancel()
				}
				close(release)
				var delta, stop bool
				var failure error
				for chunk := range stream.Chunks {
					if bytes.Contains(chunk.Payload, []byte("message_delta")) {
						delta = true
						if err := continueNow(); err != nil {
							t.Fatalf("visible terminal preceded commit: %v", err)
						}
					}
					stop = stop || bytes.Contains(chunk.Payload, []byte("message_stop"))
					if chunk.Err != nil {
						failure = chunk.Err
					}
				}
				if tc.complete {
					if !delta || !stop || failure != nil {
						t.Fatalf("complete delta=%t stop=%t failure=%v", delta, stop, failure)
					}
					return
				}
				if delta || stop {
					t.Fatalf("failed stream published a success delta=%t stop=%t", delta, stop)
				}
				if !tc.cancel {
					disposition, ok := errors.AsType[cliproxyexecutor.ExecutionDispositionError](failure)
					if !ok || disposition.ExecutionDisposition().Outcome != cliproxyexecutor.ExecutionOutcomeFailed ||
						disposition.ExecutionDisposition().RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry {
						t.Fatalf("failure=%v disposition=%v", failure, disposition)
					}
				}
				requireThreadStatus(t, continueNow(), 404)
			},
		)
	}
}

type nativeThreadFixtureHome struct {
	mu               sync.Mutex
	auth             *cliproxyauth.Auth
	values           map[string][]byte
	gets, dispatches int
	pin              string
	setOptions       home.KVSetOptions
	setError         error
}

func (*nativeThreadFixtureHome) Enabled() bool     { return true }
func (*nativeThreadFixtureHome) HeartbeatOK() bool { return true }
func (*nativeThreadFixtureHome) GetRefreshAuth(context.Context, string, string) ([]byte, error) {
	return nil, errors.New("unexpected refresh")
}
func (h *nativeThreadFixtureHome) RPopAuth(
	ctx context.Context,
	model, session string,
	headers http.Header,
	count int,
) ([]byte, error) {
	return h.RPopAuthWithConstraints(ctx, model, session, headers, count, home.AuthDispatchConstraints{})
}
func (h *nativeThreadFixtureHome) RPopAuthWithConstraints(
	_ context.Context,
	model, _ string,
	_ http.Header,
	_ int,
	constraints home.AuthDispatchConstraints,
) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dispatches++
	h.pin = constraints.PinnedAuthID
	return json.Marshal(
		map[string]any{
			"selection_id": "synthetic-selection", "model": model, "auth": h.auth,
			"user_api_key": "untrusted-dispatch-caller",
		},
	)
}
func (h *nativeThreadFixtureHome) KVGet(_ context.Context, key string) ([]byte, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gets++
	value, ok := h.values[key]
	return bytes.Clone(value), ok, nil
}
func (h *nativeThreadFixtureHome) KVSet(_ context.Context, key string, value []byte, options home.KVSetOptions) (
	bool,
	error,
) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.setError != nil {
		return false, h.setError
	}
	h.setOptions = options
	if _, found := h.values[key]; found && options.NX {
		return false, nil
	}
	if h.values == nil {
		h.values = make(map[string][]byte)
	}
	h.values[key] = bytes.Clone(value)
	return true, nil
}
func (*nativeThreadFixtureHome) KVDel(context.Context, ...string) (int64, error) {
	panic("unexpected delete")
}
func (*nativeThreadFixtureHome) KVExpire(context.Context, string, time.Duration) (bool, error) {
	panic("unexpected expire")
}

func TestNativeClaudeThreadHomeScopeAndProof(t *testing.T) {
	cfg := &config.Config{}
	cfg.Home.Enabled = true
	credential := threadFixtureAuth(t.Name(), "synthetic-home-key")
	fake := &nativeThreadFixtureHome{auth: credential}
	newManager := func(client *nativeThreadFixtureHome) *cliproxyauth.Manager {
		m := newThreadFixtureManager(t, cfg)
		m.SetHomeClientProvider(func() cliproxyauth.HomeClient { return client })
		return m
	}
	m := newManager(fake)
	var wire int
	transport := threadFixtureTransport(
		func(req *http.Request) (*http.Response, error) {
			wire++
			return threadFixtureResponse(
				req, 200, "application/json", threadFixtureMessage(fmt.Sprintf("msg_home_%d", wire), "end_turn"),
			), nil
		},
	)
	ctx := util.WithRoundTripper(t.Context(), transport)
	create := threadFixtureRequest(`,"thread":{"type":"create"}`)
	cont := threadFixtureRequest(threadFixtureContinue("msg_home_1"))
	if _, err := m.Execute(ctx, []string{"claude"}, create, threadFixtureOptions()); err != nil {
		t.Fatal(err)
	}
	if fake.setOptions.EX != cliproxysession.ClaudeThreadTTL || !fake.setOptions.NX || len(fake.values) != 1 {
		t.Fatalf("home options=%+v values=%d", fake.setOptions, len(fake.values))
	}
	for _, value := range fake.values {
		if bytes.Contains(value, []byte("synthetic-home-key")) || gjson.GetBytes(
			value, "messages",
		).Exists() || bytes.Contains(value, []byte("untrusted-dispatch-caller")) {
			t.Fatalf("unexpected private values in profile: %s", value)
		}
	}
	m = newManager(fake)
	for key, saved := range fake.values {
		fake.values[key] = []byte(`null`)
		before := fake.dispatches
		_, err := m.Execute(ctx, []string{"claude"}, cont, threadFixtureOptions())
		requireThreadStatus(t, err, 404)
		if fake.dispatches != before {
			t.Fatal("invalid Home owner triggered selection")
		}
		fake.values[key] = saved
	}
	if _, err := m.Execute(ctx, []string{"claude"}, cont, threadFixtureOptions()); err != nil {
		t.Fatalf("matching credential across manager replacement: %v", err)
	}
	if fake.pin != credential.ID {
		t.Fatalf("Home continuation pin=%q", fake.pin)
	}
	fake.auth = threadFixtureAuth("other-home-owner", "synthetic-home-key")
	_, err := m.Execute(ctx, []string{"claude"}, cont, threadFixtureOptions())
	requireThreadStatus(t, err, 404)
	fake.auth = threadFixtureAuth(credential.ID, "synthetic-replacement")
	_, err = m.Execute(ctx, []string{"claude"}, cont, threadFixtureOptions())
	requireThreadStatus(t, err, 404)
	otherHome := &nativeThreadFixtureHome{auth: credential}
	_, err = newManager(otherHome).Execute(ctx, []string{"claude"}, cont, threadFixtureOptions())
	requireThreadStatus(t, err, 404)
	if otherHome.dispatches != 0 || wire != 2 {
		t.Fatalf("wrong scope selected=%d sent=%d", otherHome.dispatches, wire)
	}
	before := fake.gets
	_, err = m.ExecuteCount(ctx, []string{"claude"}, cont, threadFixtureOptions())
	requireThreadStatus(t, err, 400)
	if fake.gets != before {
		t.Fatal("count_tokens looked up a Home thread")
	}
	fake.auth = credential
	fake.setError = errors.New("synthetic storage failure")
	_, err = m.Execute(ctx, []string{"claude"}, create, threadFixtureOptions())
	requireThreadStatus(t, err, 503)
	disposition, ok := errors.AsType[cliproxyexecutor.ExecutionDispositionError](err)
	if !ok || disposition.ExecutionDisposition().Outcome != cliproxyexecutor.ExecutionOutcomeFailed ||
		disposition.ExecutionDisposition().RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry ||
		len(fake.values) != 2 ||
		wire != 3 {
		t.Fatalf("failed publication outcome=%v values=%d sends=%d", disposition, len(fake.values), wire)
	}
}
