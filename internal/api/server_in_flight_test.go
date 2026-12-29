package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/api/handlers/management"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/redisqueue"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

const (
	inFlightManagementPath = "/v0/management/observability/requests/in-flight"
	inFlightManagementKey  = "in-flight-management-fixture"
)

func newInFlightServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("MANAGEMENT_PASSWORD", "")
	s := newTestServerWithOptions(
		t, WithLocalManagementPassword(inFlightManagementKey), WithUsageQueue(redisqueue.NewQueue()),
	)
	t.Cleanup(s.quotaScheduler.Stop)
	t.Cleanup(s.authRateLimiter.Stop)
	return s
}

func requestInFlightManagement(s *Server, method, path, key, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = "127.0.0.1:12345"
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if token != "" {
		req.Header.Set(management.SessionTokenHeader, token)
	}
	recorder := httptest.NewRecorder()
	s.engine.ServeHTTP(recorder, req)
	return recorder
}

func TestStandaloneInFlightManagementRoute(t *testing.T) {
	s := newInFlightServer(t)
	for _, key := range []string{"", "test-key"} {
		if got := requestInFlightManagement(
			s, http.MethodGet, inFlightManagementPath, key, "",
		); got.Code != http.StatusUnauthorized {
			t.Fatalf("request without a management credential returned %d", got.Code)
		}
	}
	login := requestInFlightManagement(s, http.MethodPost, "/v0/management/session", inFlightManagementKey, "")
	var session struct {
		Token string `json:"session_token"`
	}
	if login.Code != http.StatusCreated || json.Unmarshal(login.Body.Bytes(), &session) != nil || session.Token == "" {
		t.Fatalf("management login did not issue a session: status %d", login.Code)
	}
	assertEmpty := func(key, token string, observable bool) {
		t.Helper()
		got := requestInFlightManagement(s, http.MethodGet, inFlightManagementPath, key, token)
		var snapshot auth.InFlightSnapshot
		var fields map[string]json.RawMessage
		if got.Code != http.StatusOK || got.Header().Get("Cache-Control") != "no-store" ||
			json.Unmarshal(got.Body.Bytes(), &snapshot) != nil || snapshot.Observable != observable ||
			snapshot.InFlight != 0 || snapshot.ByProvider == nil || len(snapshot.ByProvider) != 0 ||
			json.Unmarshal(got.Body.Bytes(), &fields) != nil || len(fields) != 3 || fields["observable"] == nil {
			t.Fatalf("empty management snapshot returned %d, %v, %s", got.Code, got.Header(), got.Body.String())
		}
	}
	assertEmpty("", session.Token, true)
	s.handlers.AuthManager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
	assertEmpty(inFlightManagementKey, "", false)
	s.handlers.AuthManager = nil
	assertEmpty(inFlightManagementKey, "", false)

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/v8/management/observability/requests/in-flight"},
		{http.MethodPost, inFlightManagementPath},
	} {
		if got := requestInFlightManagement(
			s, route.method, route.path, inFlightManagementKey, "",
		); got.Code != http.StatusNotFound {
			t.Fatalf("%s %s returned %d", route.method, route.path, got.Code)
		}
	}
	s.managementRoutesEnabled.store(false)
	if got := requestInFlightManagement(
		s, http.MethodGet, inFlightManagementPath, inFlightManagementKey, "",
	); got.Code != http.StatusNotFound {
		t.Fatalf("disabled management route returned %d", got.Code)
	}
}

type inFlightTestTransport struct {
	compressionFixtureTransport
	beforeTerminalFlush func() error
}

func (w *inFlightTestTransport) FlushError() error {
	if bytes.HasSuffix(w.Body.Bytes(), []byte("data: [DONE]\n\n")) {
		if err := w.beforeTerminalFlush(); err != nil {
			return err
		}
	}
	return w.compressionFixtureTransport.FlushError()
}

func TestStandaloneInFlightReadBackBeforeTerminalFlush(t *testing.T) {
	for _, scenario := range []struct {
		name string
		err  error
	}{
		{name: "delivered"},
		{name: "disconnect", err: errors.New("synthetic downstream disconnect")},
	} {
		t.Run(
			scenario.name, func(t *testing.T) {
				s := newInFlightServer(t)
				m := s.handlers.AuthManager
				const model = "in-flight-api-model"
				const authID = "in-flight-api-credential"
				const account = "in-flight-api-account@example.invalid"
				const address = "https://in-flight-api-address.example.invalid"
				const prompt = "in-flight-api-prompt"
				acknowledged := make(chan error, 1)
				upstream := &compressionFixtureExecutor{
					chunks: []executor.StreamChunk{
						{
							Payload: []byte(
								`{"choices":[{"index":0,"delta":{"content":"synthetic"},"finish_reason":null}]}`,
							),
						},
						{Payload: []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)},
						{Terminal: true, Acknowledge: func(err error) { acknowledged <- err }},
					},
				}
				m.RegisterExecutor(upstream)
				registerC02Credential(
					t, s, &auth.Auth{
						ID: authID, Provider: upstream.Identifier(), Status: auth.StatusActive, Label: account,
						Attributes: map[string]string{"base_url": address}, Metadata: map[string]any{"email": account},
					}, model,
				)
				results := make(chan auth.Result, 1)
				t.Cleanup(m.AddHook(compressionFixtureHook{result: results}))
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				req := httptest.NewRequestWithContext(
					ctx,
					http.MethodPost,
					"/v1/chat/completions",
					strings.NewReader(
						`{"model":"`+model+`","messages":[{"role":"user","content":"`+prompt+`"}],"stream":true}`,
					),
				)
				req.Header.Set("Authorization", "Bearer test-key")
				req.Header.Set("Content-Type", "application/json")
				sawTerminalFlush := false
				transport := &inFlightTestTransport{
					ResponseRecorder: httptest.NewRecorder(),
					beforeTerminalFlush: func() error {
						sawTerminalFlush = true
						select {
						case err := <-acknowledged:
							t.Fatalf("terminal was acknowledged before flush: %v", err)
						default:
						}
						rec := requestInFlightManagement(
							s, http.MethodGet, inFlightManagementPath, inFlightManagementKey, "",
						)
						var snapshot auth.InFlightSnapshot
						if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &snapshot) != nil ||
							!snapshot.Observable || snapshot.InFlight != 1 ||
							!maps.Equal(snapshot.ByProvider, map[string]int64{"other": 1}) ||
							snapshot.OldestStartedAt.IsZero() || snapshot.OldestStartedAt.Location() != time.UTC {
							t.Fatalf("snapshot before terminal flush returned %d, %s", rec.Code, rec.Body.String())
						}
						var fields map[string]json.RawMessage
						if err := json.Unmarshal(rec.Body.Bytes(), &fields); err != nil || len(fields) != 4 {
							t.Fatalf("unexpected management fields: %v", fields)
						}
						for _, private := range []string{
							authID, account, address, prompt, model, upstream.Identifier(),
						} {
							if strings.Contains(rec.Body.String(), private) {
								t.Fatalf("management returned synthetic private data: %s", private)
							}
						}
						return scenario.err
					},
				}
				s.engine.ServeHTTP(transport, req)
				if transport.Code != http.StatusOK || !sawTerminalFlush || upstream.calls.Load() != 1 {
					t.Fatalf(
						"stream status %d, terminal flush %t, upstream calls %d", transport.Code, sawTerminalFlush,
						upstream.calls.Load(),
					)
				}
				select {
				case err := <-acknowledged:
					if !errors.Is(err, scenario.err) {
						t.Fatalf("terminal acknowledgement = %v, want %v", err, scenario.err)
					}
				case <-ctx.Done():
					t.Fatal("no terminal acknowledgement")
				}
				select {
				case result := <-results:
					if result.Success != (scenario.err == nil) ||
						result.Disposition.RetryDirective != executor.RetryDirectiveNoRetry {
						t.Fatalf("terminal execution result = %+v", result)
					}
				case <-ctx.Done():
					t.Fatal("no terminal execution result")
				}
				ticker := time.NewTicker(time.Millisecond)
				defer ticker.Stop()
				for {
					rec := requestInFlightManagement(
						s, http.MethodGet, inFlightManagementPath, inFlightManagementKey, "",
					)
					if rec.Code == http.StatusOK &&
						rec.Body.String() == `{"observable":true,"in_flight":0,"by_provider":{}}` {
						break
					}
					select {
					case <-ticker.C:
					case <-ctx.Done():
						t.Fatalf(
							"request remained in flight after transport completion: %d %s", rec.Code, rec.Body.String(),
						)
					}
				}
			},
		)
	}
}
