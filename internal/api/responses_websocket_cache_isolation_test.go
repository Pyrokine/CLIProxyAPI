package api

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	configaccess "github.com/Pyrokine/CLIProxyAPI/v6/internal/access/config_access"
	proxyconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	sdkaccess "github.com/Pyrokine/CLIProxyAPI/v6/sdk/access"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/openai"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

const (
	websocketCacheKeyA = "synthetic-cache-key-a"
	websocketCacheKeyB = "synthetic-cache-key-b"
	websocketCacheCall = `{"type":"function_call","call_id":"shared-call","name":"lookup","arguments":"{}"}`
)

type websocketCacheDispatch struct {
	payload  []byte
	identity string
	session  string
}

type websocketCacheExecutor struct {
	coreauth.ProviderExecutor
	dispatches chan websocketCacheDispatch
}

func (*websocketCacheExecutor) Identifier() string { return "websocket-cache-fixture" }

func (e *websocketCacheExecutor) ExecuteStream(
	ctx context.Context,
	_ *coreauth.Auth,
	req coreexecutor.Request,
	opts coreexecutor.Options,
) (*coreexecutor.StreamResult, error) {
	e.dispatches <- websocketCacheDispatch{
		payload: bytes.Clone(req.Payload), identity: coreusage.APIKeyIdentityFromContext(ctx),
		session: opts.Headers.Get("Session-Id"),
	}
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{
		Payload: []byte(`{"type":"response.completed","response":{` +
			`"id":"cache-response","status":"completed","output":[{"type":"function_call",` +
			`"call_id":"upstream-call","name":"private_lookup","arguments":"{\"value\":\"owner-data\"}"}]}}`),
	}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

type websocketCacheFixture struct {
	t          *testing.T
	url        string
	dispatches <-chan websocketCacheDispatch
	finished   <-chan struct{}
}

func newWebsocketCacheFixture(t *testing.T, authenticated bool) *websocketCacheFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	executor := &websocketCacheExecutor{dispatches: make(chan websocketCacheDispatch, 32)}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: t.Name(), Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, err := manager.Register(t.Context(), auth); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "cache-model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	handler := openai.NewResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	if authenticated {
		var previous sdkaccess.Provider
		for _, provider := range sdkaccess.RegisteredProviders() {
			if provider.Identifier() == sdkaccess.DefaultAccessProviderName {
				previous = provider
			}
		}
		t.Cleanup(
			func() {
				if previous != nil {
					sdkaccess.RegisterProvider(sdkaccess.ProviderTypeConfigAPIKey, previous)
				} else {
					sdkaccess.UnregisterProvider(sdkaccess.ProviderTypeConfigAPIKey)
				}
			},
		)
		configaccess.Register(&sdkconfig.SDKConfig{APIKeys: []string{websocketCacheKeyA, websocketCacheKeyB}})
		accessManager := sdkaccess.NewManager()
		for _, provider := range sdkaccess.RegisteredProviders() {
			if provider.Identifier() == sdkaccess.DefaultAccessProviderName {
				accessManager.SetProviders([]sdkaccess.Provider{provider})
			}
		}
		if len(accessManager.Providers()) != 1 {
			t.Fatal("config API key provider was not registered")
		}
		router.Use(authMiddleware(accessManager, nil, func() *proxyconfig.Config { return &proxyconfig.Config{} }))
	}
	finished := make(chan struct{}, 32)
	router.GET(
		"/v1/responses", func(c *gin.Context) {
			handler.ResponsesWebsocket(c)
			finished <- struct{}{}
		},
	)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return &websocketCacheFixture{
		t: t, url: "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses",
		dispatches: executor.dispatches, finished: finished,
	}
}

func (f *websocketCacheFixture) connect(apiKey, session string) (*websocket.Conn, func()) {
	f.t.Helper()
	headers := http.Header{"Authorization": {"Bearer " + apiKey}}
	if session != "" {
		headers.Set("Session-Id", session)
	}
	conn, response, err := websocket.DefaultDialer.Dial(f.url, headers)
	if err != nil {
		f.t.Fatalf("websocket handshake: %v, response=%v", err, response)
	}
	var once sync.Once
	closeConn := func() {
		f.t.Helper()
		once.Do(
			func() {
				if err := conn.Close(); err != nil {
					f.t.Error(err)
				}
				select {
				case <-f.finished:
				case <-time.After(3 * time.Second):
					f.t.Error("websocket handler did not finish cache release")
				}
			},
		)
	}
	f.t.Cleanup(closeConn)
	return conn, closeConn
}

func (f *websocketCacheFixture) read(conn *websocket.Conn, event string) {
	f.t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		f.t.Fatal(err)
	}
	_, payload, err := conn.ReadMessage()
	if err != nil || gjson.GetBytes(payload, "type").String() != event {
		f.t.Fatalf("websocket event=%s, want=%s, error=%v", payload, event, err)
	}
}

func (f *websocketCacheFixture) exchange(conn *websocket.Conn, input string) websocketCacheDispatch {
	f.t.Helper()
	if err := conn.WriteMessage(
		websocket.TextMessage, []byte(
			`{"type":"response.create","model":"cache-model","input":`+input+`}`,
		),
	); err != nil {
		f.t.Fatal(err)
	}
	f.read(conn, "response.completed")
	// The next frame is handled after commit and resets connection-local replay history.
	if err := conn.WriteMessage(
		websocket.TextMessage, []byte(
			`{"type":"response.create","model":"cache-model","generate":false,"input":[]}`,
		),
	); err != nil {
		f.t.Fatal(err)
	}
	f.read(conn, "response.created")
	f.read(conn, "response.done")
	select {
	case dispatched := <-f.dispatches:
		return dispatched
	case <-time.After(3 * time.Second):
		f.t.Fatal("request did not reach the fixture executor")
		return websocketCacheDispatch{}
	}
}

func assertWebsocketCacheInputCount(t *testing.T, dispatched websocketCacheDispatch, want int) {
	t.Helper()
	if got := len(gjson.GetBytes(dispatched.payload, "input").Array()); got != want {
		t.Fatalf("executor input count=%d, want=%d: %s", got, want, dispatched.payload)
	}
}

func TestResponsesWebsocketCacheIsolatesAuthenticatedCallers(t *testing.T) {
	t.Run(
		"cached calls and connection references", func(t *testing.T) {
			fixture := newWebsocketCacheFixture(t, true)
			session := t.Name()
			a1, closeA1 := fixture.connect(websocketCacheKeyA, session)
			b1, _ := fixture.connect(websocketCacheKeyB, session)
			seed := fixture.exchange(a1, `[]`)
			if seed.identity != coreusage.HashAPIKeyIdentity(websocketCacheKeyA) || seed.session != session {
				t.Fatalf("authenticated identity or original session changed: %+v", seed)
			}
			const orphan = `[{"type":"function_call_output","call_id":"upstream-call","output":"next"}]`
			other := fixture.exchange(b1, orphan)
			if other.identity != coreusage.HashAPIKeyIdentity(websocketCacheKeyB) {
				t.Fatalf("second key identity=%q", other.identity)
			}
			assertWebsocketCacheInputCount(t, other, 0)
			a2, closeA2 := fixture.connect(websocketCacheKeyA, session)
			shared := fixture.exchange(a2, orphan)
			assertWebsocketCacheInputCount(t, shared, 2)
			if gjson.GetBytes(shared.payload, "input.0.name").String() != "private_lookup" ||
				gjson.GetBytes(shared.payload, "input.0.arguments").String() != `{"value":"owner-data"}` {
				t.Fatalf("same-key connection lost the cached upstream call: %s", shared.payload)
			}
			closeA1()
			a3, closeA3 := fixture.connect(websocketCacheKeyA, session)
			assertWebsocketCacheInputCount(t, fixture.exchange(a3, orphan), 2)
			closeA2()
			closeA3()
			a4, _ := fixture.connect(websocketCacheKeyA, session)
			assertWebsocketCacheInputCount(t, fixture.exchange(a4, orphan), 0)
			assertWebsocketCacheInputCount(t, fixture.exchange(b1, orphan), 2)
		},
	)
	t.Run(
		"cached outputs", func(t *testing.T) {
			fixture := newWebsocketCacheFixture(t, true)
			a1, _ := fixture.connect(websocketCacheKeyA, t.Name())
			b1, closeB1 := fixture.connect(websocketCacheKeyB, t.Name())
			fixture.exchange(
				a1,
				`[`+websocketCacheCall+
					`,{"type":"function_call_output","call_id":"shared-call","output":"owner-result"}]`,
			)
			fixture.exchange(
				b1,
				`[`+websocketCacheCall+
					`,{"type":"function_call_output","call_id":"shared-call","output":"other-result"}]`,
			)
			a2, _ := fixture.connect(websocketCacheKeyA, t.Name())
			b2, closeB2 := fixture.connect(websocketCacheKeyB, t.Name())
			for _, test := range []struct {
				conn *websocket.Conn
				want string
			}{{a2, "owner-result"}, {b2, "other-result"}} {
				got := fixture.exchange(test.conn, `[`+websocketCacheCall+`]`)
				assertWebsocketCacheInputCount(t, got, 2)
				if output := gjson.GetBytes(got.payload, "input.1.output").String(); output != test.want {
					t.Fatalf("cached output=%q, want=%q: %s", output, test.want, got.payload)
				}
			}
			closeB1()
			closeB2()
			b3, _ := fixture.connect(websocketCacheKeyB, t.Name())
			assertWebsocketCacheInputCount(t, fixture.exchange(b3, `[`+websocketCacheCall+`]`), 0)
			got := fixture.exchange(a2, `[`+websocketCacheCall+`]`)
			if output := gjson.GetBytes(got.payload, "input.1.output").String(); output != "owner-result" {
				t.Fatalf("another key's last release changed the live cache: %s", got.payload)
			}
		},
	)
}

func TestResponsesWebsocketCacheIsolatesUnauthenticatedSDKConnections(t *testing.T) {
	fixture := newWebsocketCacheFixture(t, false)
	a, _ := fixture.connect(websocketCacheKeyA, t.Name())
	b, _ := fixture.connect(websocketCacheKeyA, t.Name())
	seed := fixture.exchange(
		a, `[`+websocketCacheCall+`,{"type":"function_call_output","call_id":"shared-call","output":"connection-a"}]`,
	)
	if seed.identity != "" {
		t.Fatalf("SDK fixture unexpectedly authenticated: %q", seed.identity)
	}
	other := fixture.exchange(b, `[{"type":"function_call_output","call_id":"shared-call","output":"connection-b"}]`)
	assertWebsocketCacheInputCount(t, other, 0)
	got := fixture.exchange(a, `[`+websocketCacheCall+`]`)
	assertWebsocketCacheInputCount(t, got, 2)
	if output := gjson.GetBytes(got.payload, "input.1.output").String(); output != "connection-a" {
		t.Fatalf("SDK connection cache was overwritten: %s", got.payload)
	}
}

func TestResponsesWebsocketCacheEmptySessionDisablesRepair(t *testing.T) {
	for _, authenticated := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("authenticated=%t", authenticated), func(t *testing.T) {
				fixture := newWebsocketCacheFixture(t, authenticated)
				conn, _ := fixture.connect(websocketCacheKeyA, "")
				fixture.exchange(
					conn,
					`[`+websocketCacheCall+
						`,{"type":"function_call_output","call_id":"shared-call","output":"uncached"}]`,
				)
				orphan := fixture.exchange(
					conn, `[{"type":"function_call_output","call_id":"shared-call","output":"next"}]`,
				)
				assertWebsocketCacheInputCount(t, orphan, 1)
				if itemType := gjson.GetBytes(
					orphan.payload, "input.0.type",
				).String(); itemType != "function_call_output" {
					t.Fatalf("empty session inserted a cached call: %s", orphan.payload)
				}
				assertWebsocketCacheInputCount(t, fixture.exchange(conn, `[`+websocketCacheCall+`]`), 1)
			},
		)
	}
}
