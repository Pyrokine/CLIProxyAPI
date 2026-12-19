package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	internalapi "github.com/Pyrokine/CLIProxyAPI/v6/internal/api"
	internalconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginhost"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	sdkapi "github.com/Pyrokine/CLIProxyAPI/v6/sdk/api"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/gin-gonic/gin"
)

type embeddingExecutor struct {
	coreauth.ProviderExecutor
	payload []byte
}

// The application can return a value with an unrelated or circular Unwrap method.
func (e embeddingExecutor) Unwrap() coreauth.ProviderExecutor { return e }

func (e embeddingExecutor) Execute(
	context.Context,
	*coreauth.Auth,
	coreexecutor.Request,
	coreexecutor.Options,
) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: e.payload}, nil
}

func (e embeddingExecutor) ExecuteStream(
	context.Context,
	*coreauth.Auth,
	coreexecutor.Request,
	coreexecutor.Options,
) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: e.payload}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e embeddingExecutor) CountTokens(
	context.Context,
	*coreauth.Auth,
	coreexecutor.Request,
	coreexecutor.Options,
) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"input_tokens":13}`)}, nil
}

type embeddingHost struct{ handlers.PluginInterceptorHost }

func (*embeddingHost) HasRequestInterceptors() bool { return false }
func (*embeddingHost) HasStreamInterceptors() bool  { return false }

func TestSDKExecutorWrapperConsumesStartupAndConfigCommit(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("WRITABLE_PATH", root)
	const (
		model = "embedding-codex-model"
		key   = "synthetic-embedding-only"
	)
	cfg := &config.Config{
		AuthDir: filepath.Join(root, "auth"),
		CodexKey: []config.CodexKey{
			{
				APIKey: key, BaseURL: "https://synthetic-embedding.invalid/v1",
				Models: []internalconfig.CodexModel{{Name: model}},
			},
		},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	calls := 0
	configCalls := 0
	wrapper := func(provider string, builtin coreauth.ProviderExecutor) coreauth.ProviderExecutor {
		if provider != "codex" {
			return nil
		}
		if _, ok := builtin.(*runtimeexecutor.CodexAutoExecutor); !ok {
			t.Errorf("decorated executor received %T instead of the native instance", builtin)
		}
		calls++
		return embeddingExecutor{ProviderExecutor: builtin, payload: []byte(`{"fixture":"decorated"}`)}
	}
	var handler *handlers.BaseAPIHandler
	svc, err := NewBuilder().WithConfig(cfg).WithConfigPath(filepath.Join(root, "config.yaml")).
		WithCoreAuthManager(manager).WithPluginInterceptorHost(&embeddingHost{}).
		WithServerOptions(
			sdkapi.WithRouterConfigurator(
				func(_ *gin.Engine, h *handlers.BaseAPIHandler, _ *config.Config) {
					handler = h
				},
			),
		).WithExecutorWrapper(wrapper).
		WithConfigAppliedHook(
			func(svc *Service, cfg *config.Config) {
				configCalls++
				registered, _ := manager.Executor("codex")
				if native, ok := svc.builtinExecutor(registered).(*runtimeexecutor.CodexAutoExecutor); !ok ||
					!native.UsesConfig(cfg) {
					t.Error("config hook observed stale executor publication")
				}
			},
		).Build()
	if err != nil {
		t.Fatal(err)
	}
	opts := append([]internalapi.ServerOption{internalapi.WithPluginHost(svc.pluginHost)}, svc.serverOptions...)
	svc.server = internalapi.NewServer(svc.cfg, manager, svc.accessManager, svc.configPath, opts...)
	t.Cleanup(
		func() {
			if err := svc.server.Stop(context.Background()); err != nil {
				t.Error(err)
			}
		},
	)
	if handler == nil {
		t.Fatal("router configurator was not called with the SDK interceptor option")
	}
	if detector, ok := handler.PluginHost.(interface{ HasRequestInterceptors() bool }); !ok ||
		detector.HasRequestInterceptors() {
		t.Fatal("SDK interceptor option did not reach the server's handler")
	}
	if err := svc.registerConfigAPIKeyAuths(t.Context(), svc.cfg); err != nil {
		t.Fatal(err)
	}
	credentials := manager.List()
	if len(credentials) != 1 {
		t.Fatalf("startup credentials = %d, want 1", len(credentials))
	}
	credential := credentials[0]
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(credential.ID) })
	if err := svc.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), credential); err != nil {
		t.Fatal(err)
	}
	credential, _ = manager.GetByID(credential.ID)
	firstBinding, _ := manager.Executor("codex")
	svc.ensureExecutorsForAuth(credential)
	if current, _ := manager.Executor("codex"); calls != 1 || current != firstBinding {
		t.Fatalf("unchanged credential replaced or wrapped its executor again, factory calls=%d", calls)
	}

	request := coreexecutor.Request{Model: model, Payload: []byte(`{"model":"` + model + `"}`)}
	providers := []string{"codex"}
	assertExecution := func() {
		t.Helper()
		ordinary, execErr := manager.Execute(t.Context(), providers, request, coreexecutor.Options{})
		if execErr != nil || string(ordinary.Payload) != `{"fixture":"decorated"}` {
			t.Fatalf("Execute = %s, %v", ordinary.Payload, execErr)
		}
		stream, streamErr := manager.ExecuteStream(t.Context(), providers, request, coreexecutor.Options{})
		if streamErr != nil {
			t.Fatal(streamErr)
		}
		var payload []byte
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			payload = append(payload, chunk.Payload...)
		}
		if string(payload) != string(ordinary.Payload) {
			t.Fatalf("ExecuteStream payload = %q", payload)
		}
	}
	assertExecution()
	count, countErr := manager.ExecuteCount(t.Context(), providers, request, coreexecutor.Options{})
	if countErr != nil || string(count.Payload) != `{"input_tokens":13}` {
		t.Fatalf("ExecuteCount = %s, %v", count.Payload, countErr)
	}
	prepared, prepareErr := manager.NewHttpRequest(
		t.Context(), credential, http.MethodGet, "https://synthetic-embedding.invalid", nil, nil,
	)
	if prepareErr != nil || prepared.Header.Get("Authorization") != "Bearer "+key ||
		!manager.SupportsApplyPatchForProviders(providers) {
		t.Fatalf("built-in request preparation or patch capability lost: %v", prepareErr)
	}

	firstSession := embeddingDisconnect(t, firstBinding, "embedding-codex-session")
	t.Cleanup(func() { manager.CloseExecutionSession("embedding-codex-session") })
	next := *svc.cfg
	next.Debug = !next.Debug
	if !svc.applyConfigUpdate(&next) {
		t.Fatal("unrelated config update was not applied")
	}
	current, _ := manager.Executor("codex")
	if current == firstBinding || calls != 2 || configCalls != 1 {
		t.Fatalf("config update registrations=%d publications=%d", calls, configCalls)
	}
	if got := embeddingDisconnect(t, current, "embedding-codex-session"); got != firstSession {
		t.Fatal("unrelated config update discarded the original upstream session")
	}
	select {
	case <-firstSession:
		t.Fatal("unrelated config update notified the original upstream session of closure")
	default:
	}
	assertExecution()

	last := *svc.cfg
	last.ProxyURL = "http://synthetic-embedding-proxy.invalid"
	if !svc.applyConfigUpdate(&last) {
		t.Fatal("proxy config update was not applied")
	}
	select {
	case <-firstSession:
	default:
		t.Fatal("a changed connection owner left the old session open")
	}
	thirdBinding, _ := manager.Executor("codex")
	interrupter, ok := coreauth.ExecutorCapability[interface {
		InterruptExecutionSession(context.Context, string, []byte) error
	}](thirdBinding)
	if !ok || !errors.Is(
		interrupter.InterruptExecutionSession(t.Context(), "unopened", nil), coreexecutor.ErrNoActiveUpstreamWebsocket,
	) {
		t.Fatal("the wrapped executor did not retain native interrupt handling")
	}
}

func embeddingDisconnect(t *testing.T, executor coreauth.ProviderExecutor, sessionID string) <-chan error {
	t.Helper()
	watch, ok := coreauth.ExecutorCapability[interface{ UpstreamDisconnectChan(string) <-chan error }](executor)
	if !ok {
		t.Fatalf("executor %T lacks native disconnect notification", executor)
	}
	ch := watch.UpstreamDisconnectChan(sessionID)
	if ch == nil {
		t.Fatal("executor returned no session notification")
	}
	return ch
}

func TestSDKExecutorWrapperKeepsCompatAuthAndExternalOwner(t *testing.T) {
	const provider = "openai-compatible-embedding-fixture"
	var typedNil *embeddingExecutor
	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: &config.Config{}, coreManager: manager, pluginHost: pluginhost.New()}
	svc.executorWrapper = func(_ string, _ coreauth.ProviderExecutor) coreauth.ProviderExecutor { return typedNil }
	auth := &coreauth.Auth{
		ID: "embedding-compat", Provider: provider,
		Attributes: map[string]string{"compat_name": "fixture", "provider_key": provider},
	}
	svc.ensureExecutorsForAuth(auth)
	registered, _ := manager.Executor(provider)
	if _, ok := registered.(*runtimeexecutor.OpenAICompatExecutor); !ok {
		t.Fatalf("typed nil replaced native compat executor with %T", registered)
	}

	original := pluginHostHasAuthProvider
	pluginHostHasAuthProvider = func(host *pluginhost.Host, candidate string) bool {
		return host == svc.pluginHost && candidate == provider
	}
	t.Cleanup(func() { pluginHostHasAuthProvider = original })
	calls := 0
	svc.executorWrapper = func(_ string, inner coreauth.ProviderExecutor) coreauth.ProviderExecutor {
		calls++
		return embeddingExecutor{ProviderExecutor: inner}
	}
	svc.ensureExecutorsForAuth(auth)
	wrapped, _ := manager.Executor(provider)
	if calls != 1 || !pluginhost.IsPluginRefreshCompatExecutor(svc.builtinExecutor(wrapped)) {
		t.Fatalf(
			"compat refresh upgrade did not reach the native owner or wrapped twice: calls=%d type=%T", calls, wrapped,
		)
	}
	view, ok := coreauth.ExecutorCapability[coreauth.APIKeyConfigExecutor](wrapped)
	if !ok || view.ForAPIKey() == nil || !manager.SupportsApplyPatchForProviders([]string{provider}) || calls != 1 {
		t.Fatal("API key view lost native capabilities or re-ran the wrapper factory")
	}
	external := &customOwnedExecutor{id: provider}
	manager.RegisterExecutor(external)
	svc.ensureExecutorsForAuth(auth)
	svc.rebindExecutors()
	if current, _ := manager.Executor(provider); current != external || calls != 1 {
		t.Fatal("refresh overwrote a later externally owned registration")
	}
}

type embeddingSessionOwner struct {
	embeddingExecutor
	store  *int
	closed []string
}

func (owner *embeddingSessionOwner) CloseExecutionSession(sessionID string) {
	owner.closed = append(owner.closed, sessionID)
}

func (owner *embeddingSessionOwner) SharesExecutionSessionsWith(other coreauth.ProviderExecutor) bool {
	next, ok := other.(*embeddingSessionOwner)
	return ok && owner.store == next.store
}

func TestSDKExecutorWrapperRetiresActualSessionOwner(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{coreManager: manager}
	builtin := runtimeexecutor.NewCodexAutoExecutor(&config.Config{})
	first := &embeddingSessionOwner{ProviderExecutor: builtin, store: new(int)}
	second := &embeddingSessionOwner{ProviderExecutor: builtin, store: first.store}
	third := &embeddingSessionOwner{ProviderExecutor: builtin, store: new(int)}
	binding := func(owner *embeddingSessionOwner) coreauth.ProviderExecutor {
		return ExecutorWrapper(
			func(
				string,
				coreauth.ProviderExecutor,
			) coreauth.ProviderExecutor {
				return owner
			},
		).bind(svc, builtin)
	}
	manager.RegisterExecutor(binding(first))
	manager.RegisterExecutor(binding(second))
	if len(first.closed) != 0 {
		t.Fatal("replacement closed the same declared session owner")
	}
	previous, _ := manager.Executor("codex")
	if !manager.ReplaceExecutorIfSame(
		previous, binding(third),
	) || len(second.closed) != 1 || second.closed[0] != coreauth.CloseAllExecutionSessionsID {
		t.Fatal("replacement did not close the old wrapper's independent session store")
	}
}

func TestSDKExecutorWrapperPreservesHomeXAISession(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}
	calls := 0
	svc.executorWrapper = func(provider string, builtin coreauth.ProviderExecutor) coreauth.ProviderExecutor {
		if provider != "xai" {
			return nil
		}
		calls++
		return embeddingExecutor{ProviderExecutor: builtin}
	}
	svc.registerHomeExecutors()
	installed, _ := manager.Executor("xai")
	first := embeddingDisconnect(t, installed, "embedding-xai-session")
	t.Cleanup(func() { manager.CloseExecutionSession("embedding-xai-session") })
	svc.rebindExecutors()
	if after, _ := manager.Executor("xai"); after != installed || calls != 1 {
		t.Fatal("same Home snapshot rewrapped a live xAI owner")
	}
	newSnapshot := *svc.cfg
	newSnapshot.Debug = true
	svc.publishConfig(&newSnapshot)
	svc.ensureExecutorsForAuth(&coreauth.Auth{Provider: "xai"})
	if after, _ := manager.Executor("xai"); after == installed || calls != 2 {
		t.Fatal("auth publication reused an executor from a previous snapshot")
	}
	svc.registerHomeExecutors()
	svc.rebindExecutors()
	updated, _ := manager.Executor("xai")
	if calls != 2 || embeddingDisconnect(t, updated, "embedding-xai-session") != first {
		t.Fatalf("the xAI shared store was retired or wrapped twice on Home reconfiguration: calls=%d", calls)
	}
	manager.CloseExecutionSession("embedding-xai-session")
	select {
	case <-first:
	default:
		t.Fatal("Manager did not forward explicit session cleanup to xAI")
	}
}
