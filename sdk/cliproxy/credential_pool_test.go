package cliproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/api/handlers/management"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/modelcatalog"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/httptransport"
	"github.com/gin-gonic/gin"
)

const poolRuntimeYAML = `proxy-url: http://pool-proxy.invalid:8080
openai-compatibility:
  - name: pool-fixture
    base-url: http://upstream.invalid/v1
    api-key-entries:
      - api-key: synthetic-a
        connection-pool: {}
      - api-key: synthetic-b
        connection-pool: {}
      - api-key: synthetic-legacy
`

func TestCredentialConnectionPoolServiceLifecycle(t *testing.T) {
	t.Chdir(t.TempDir())
	release := make(chan struct{})
	released := false
	t.Cleanup(
		func() {
			if !released {
				close(release)
			}
		},
	)
	installCredentialPoolPipe(t, release)
	cfg, err := config.ParseConfigBytes([]byte(poolRuntimeYAML))
	if err != nil {
		t.Fatal(err)
	}
	a := newCredentialPoolService(t, cfg)
	b := newCredentialPoolService(t, cfg)
	oldAuth := credentialPoolAuth(t, a, "synthetic-a")
	otherAuth := credentialPoolAuth(t, a, "synthetic-b")
	oldExec, ok := a.coreManager.Executor(oldAuth.Provider)
	if !ok {
		t.Fatal("native compatibility executor is missing")
	}

	first := exerciseCredentialPool(t, a.coreManager, oldAuth, "", false, false)
	second := exerciseCredentialPool(t, a.coreManager, oldAuth, "", true, false)
	if first.transport != second.transport {
		t.Fatal("the same credential selected a different transport")
	}
	other := exerciseCredentialPool(t, a.coreManager, otherAuth, "", false, false)
	separate := exerciseCredentialPool(t, b.coreManager, credentialPoolAuth(t, b, "synthetic-a"), "", false, false)
	if first.transport == other.transport || first.transport == separate.transport {
		t.Fatal("distinct credentials or Services share a transport")
	}
	legacy := credentialPoolAuth(t, a, "synthetic-legacy")
	for range 2 {
		if transport := exerciseCredentialPool(
			t, a.coreManager, legacy, "", false, false,
		).transport; transport == first.transport {
			t.Fatal("credential that omitted the setting joined an enabled pool")
		}
	}

	proxyA := "http://proxy-user-a:pass@override.invalid:8080"
	proxyB := "http://proxy-user-b:pass@override.invalid:8080"
	overrideA := exerciseCredentialPool(t, a.coreManager, oldAuth, proxyA, false, false)
	overrideB := exerciseCredentialPool(t, a.coreManager, oldAuth, proxyB, false, false)
	if overrideA.transport == overrideB.transport || overrideA.transport == first.transport {
		t.Fatal("resolved execution proxies share a transport")
	}
	exerciseCredentialPool(t, a.coreManager, oldAuth, proxyA, true, false)

	next, err := config.ParseConfigBytes(
		[]byte(strings.Replace(
			poolRuntimeYAML, "connection-pool: {}", "connection-pool: {max-idle-conns-per-host: 1}", 1,
		)),
	)
	if err != nil {
		t.Fatal(err)
	}
	rejected := *next
	rejected.OpenAICompatibility = append([]config.OpenAICompatibility(nil), next.OpenAICompatibility...)
	rejected.OpenAICompatibility[0].APIKeyEntries = append(
		[]config.OpenAICompatibilityAPIKey(nil), next.OpenAICompatibility[0].APIKeyEntries...,
	)
	rejected.OpenAICompatibility[0].APIKeyEntries[0].Weight = new(1_000_001)
	if applied, err := a.applyConfigUpdateRuntimeGeneration(t.Context(), &rejected, 0); applied || err == nil {
		t.Fatalf("rejected pool publication = %t, %v", applied, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if applied, err := a.applyConfigUpdateRuntimeGeneration(ctx, next, 0); applied || !errors.Is(
		err, context.Canceled,
	) {
		t.Fatalf("canceled pool publication = %t, %v", applied, err)
	}
	exerciseCredentialPool(t, a.coreManager, oldAuth, "", true, false)

	inFlight := exerciseCredentialPool(t, a.coreManager, oldAuth, "", true, true)
	if err := a.applyConfigUpdateRuntime(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	close(release)
	released = true
	readPoolResponse(t, inFlight.response)
	current := credentialPoolAuth(t, a, "synthetic-a")
	newPool := exerciseCredentialPool(t, a.coreManager, current, "", false, false)
	if newPool.transport == first.transport {
		t.Fatal("changed credential reused its retired transport")
	}
	for range 2 {
		exerciseCredentialPool(t, oldExec, oldAuth, "", false, false)
	}
	exerciseCredentialPool(t, a.coreManager, otherAuth, "", true, false)
	exerciseCredentialPool(t, b.coreManager, credentialPoolAuth(t, b, "synthetic-a"), "", true, false)

	currentExec, ok := a.coreManager.Executor(current.Provider)
	if !ok {
		t.Fatal("native compatibility executor was not rebound")
	}
	if err := a.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		exerciseCredentialPool(t, currentExec, current, "", false, false)
	}
	exerciseCredentialPool(t, b.coreManager, credentialPoolAuth(t, b, "synthetic-a"), "", true, false)
}

func TestCredentialConnectionPoolYAMLCommitRejection(t *testing.T) {
	t.Chdir(t.TempDir())
	installCredentialPoolPipe(t, nil)
	cfg, err := config.ParseConfigBytes([]byte(poolRuntimeYAML))
	if err != nil {
		t.Fatal(err)
	}
	service := newCredentialPoolService(t, cfg)
	t.Setenv("MANAGEMENT_PASSWORD", "")
	if err := os.WriteFile(service.configPath, []byte(poolRuntimeYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := modelcatalog.Save(
		service.configPath, modelcatalog.File{
			Models: []modelcatalog.Model{{Name: "catalog-fixture", Channel: "claude", Enabled: true}},
		},
	); err != nil {
		t.Fatal(err)
	}
	var appliedConfigs []*config.Config
	wantAlias := "changed-fixture"
	panicInHook := false
	service.onConfigApplied = func(current *Service, applied *config.Config) {
		current.cfgMu.RLock()
		published := current.cfg
		current.cfgMu.RUnlock()
		if current != service || applied != published {
			t.Error("callback did not receive the final runtime configuration")
		}
		appliedConfigs = append(appliedConfigs, applied)
		doc, errLoad := modelcatalog.Load(current.configPath)
		if errLoad != nil {
			t.Error(errLoad)
			return
		}
		if aliases := doc.ToOAuthModelAlias()["claude"]; len(aliases) != 1 || aliases[0].Alias != wantAlias {
			t.Errorf("callback ran before alias %q was persisted: %v", wantAlias, aliases)
		}
		if panicInHook {
			panic("config observer fixture")
		}
	}
	auth := credentialPoolAuth(t, service, "synthetic-a")
	original := exerciseCredentialPool(t, service.coreManager, auth, "", false, false)
	failFiles := true
	handler := management.NewHandler(
		service.cfg, service.configPath, service.coreManager,
		management.WithConfigCommitted(
			func(ctx context.Context, commit management.ConfigCommit) error {
				if err := service.applyManagementConfigCommit(ctx, commit); err != nil {
					return err
				}
				if failFiles {
					failFiles = false
					return os.WriteFile(
						modelcatalog.PreviousPath(service.configPath), []byte("# concurrent fixture\n"), 0o600,
					)
				}
				return nil
			},
		),
		management.WithModelCatalogRuntimeSync(service.applyModelCatalogRuntimeUpdate),
	)
	t.Cleanup(
		func() {
			if err := handler.Close(); err != nil {
				t.Error(err)
			}
		},
	)
	engine := gin.New()
	const route = "/v0/management/config.yaml"
	engine.PUT(route, handler.PutConfigYAML)
	replacement := strings.Replace(
		poolRuntimeYAML, "connection-pool: {}", "connection-pool: {idle-conn-timeout: 12s}", 1,
	) +
		"oauth-model-alias: {claude: [{name: catalog-fixture, alias: changed-fixture}]}\n"
	put := func(want int) {
		t.Helper()
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, route, strings.NewReader(replacement)))
		if recorder.Code != want {
			t.Fatalf("YAML commit status = %d, want %d; body=%s", recorder.Code, want, recorder.Body.String())
		}
	}
	put(http.StatusServiceUnavailable)
	if len(appliedConfigs) != 0 {
		t.Errorf("rejected configuration or its rollback notified the callback %d time(s)", len(appliedConfigs))
	}
	preserved := exerciseCredentialPool(t, service.coreManager, auth, "", true, false)
	if preserved.transport != original.transport {
		t.Fatal("CommitFiles rejection retired the original pool")
	}
	// Restore the prepared transaction's previous-catalog fixture for the successful comparison.
	if err := os.Remove(modelcatalog.PreviousPath(service.configPath)); err != nil {
		t.Fatal(err)
	}
	put(http.StatusOK)
	if len(appliedConfigs) != 1 || appliedConfigs[0] != service.cfg {
		t.Errorf(
			"accepted configuration did not notify exactly once with the published snapshot: %d callback(s)",
			len(appliedConfigs),
		)
	}
	current := credentialPoolAuth(t, service, "synthetic-a")
	candidate := exerciseCredentialPool(t, service.coreManager, current, "", false, false)
	cached, ok := candidate.transport.(*helps.CachedTransport)
	if !ok || cached.IdleConnTimeout != 12*time.Second {
		t.Fatalf("successful YAML publication did not activate the configured pool: %T", candidate.transport)
	}
	exerciseCredentialPool(t, service.coreManager, auth, "", false, false)

	wantAlias = "next-fixture"
	replacement = strings.Replace(replacement, "changed-fixture", wantAlias, 1)
	panicInHook = true
	put(http.StatusOK)
	if len(appliedConfigs) != 2 || appliedConfigs[1] != service.cfg {
		t.Fatalf("panicking callback changed the committed configuration: %d callback(s)", len(appliedConfigs))
	}
}

func newCredentialPoolService(t *testing.T, cfg *config.Config) *Service {
	t.Helper()
	root := t.TempDir()
	t.Setenv("WRITABLE_PATH", root)
	service, err := NewBuilder().WithConfig(cfg).WithConfigPath(filepath.Join(root, "config.yaml")).
		WithCoreAuthManager(coreauth.NewManager(nil, nil, nil)).Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := service.Shutdown(ctx); err != nil {
				t.Error(err)
			}
		},
	)
	if err := service.registerConfigAPIKeyAuths(t.Context(), service.cfg); err != nil {
		t.Fatal(err)
	}
	service.rebindExecutors()
	return service
}

func credentialPoolAuth(t *testing.T, service *Service, key string) *coreauth.Auth {
	t.Helper()
	auths, err := synthesizeServiceConfigAPIKeyAuths(service.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, auth := range auths {
		if auth.Attributes[coreauth.AttributeAPIKey] == key {
			if registered, ok := service.coreManager.GetByID(auth.ID); ok {
				return registered
			}
		}
	}
	t.Fatalf("synthetic credential %q is not registered", key)
	return nil
}

type poolRequestHandler interface {
	HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error)
}

type poolRequestResult struct {
	transport http.RoundTripper
	response  *http.Response
}

func exerciseCredentialPool(
	t *testing.T,
	exec poolRequestHandler,
	auth *coreauth.Auth,
	proxy string,
	reuse, hold bool,
) poolRequestResult {
	t.Helper()
	var out poolRequestResult
	ctx := cliproxyexecutor.WithRequestProxyURL(t.Context(), proxy)
	ctx = httptransport.WithDecorator(
		ctx, func(next http.RoundTripper) http.RoundTripper {
			out.transport = next
			return next
		},
	)
	gotConn := make(chan bool, 4)
	ctx = httptrace.WithClientTrace(
		ctx, &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				gotConn <- info.Reused
			},
		},
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://upstream.invalid/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	if hold {
		req.Header.Set("X-Fixture-Pause", "true")
	}
	out.response, err = exec.HttpRequest(ctx, auth, req)
	if err != nil {
		t.Fatal(err)
	}
	if !hold {
		readPoolResponse(t, out.response)
	}
	if len(gotConn) != 1 || <-gotConn != reuse {
		t.Fatalf("credential %s: expected connection reused=%t", auth.ID, reuse)
	}
	return out
}

func readPoolResponse(t *testing.T, response *http.Response) {
	t.Helper()
	body, err := io.ReadAll(response.Body)
	if err := errors.Join(err, response.Body.Close()); err != nil || string(body) != "ok" {
		t.Fatalf("synthetic response = %q, %v", body, err)
	}
}

func installCredentialPoolPipe(t *testing.T, release <-chan struct{}) {
	t.Helper()
	previous := http.DefaultTransport
	transport := previous.(*http.Transport).Clone()
	var mu sync.Mutex
	var pipes []net.Conn
	transport.DialContext = func(_ context.Context, _, address string) (net.Conn, error) {
		if address != "pool-proxy.invalid:8080" && address != "override.invalid:8080" {
			return nil, fmt.Errorf("unexpected synthetic dial address %q", address)
		}
		client, server := net.Pipe()
		mu.Lock()
		pipes = append(pipes, client)
		mu.Unlock()
		go func() {
			defer func() { _ = server.Close() }()
			reader := bufio.NewReader(server)
			for {
				req, err := http.ReadRequest(reader)
				if err != nil {
					return
				}
				if _, err = io.WriteString(server, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n"); err != nil {
					return
				}
				if req.Header.Get("X-Fixture-Pause") == "true" {
					<-release
				}
				if _, err = io.WriteString(server, "ok"); err != nil || req.Close {
					return
				}
			}
		}()
		return client, nil
	}
	http.DefaultTransport = transport
	t.Cleanup(
		func() {
			http.DefaultTransport = previous
			transport.CloseIdleConnections()
			mu.Lock()
			defer mu.Unlock()
			for _, pipe := range pipes {
				_ = pipe.Close()
			}
		},
	)
}
