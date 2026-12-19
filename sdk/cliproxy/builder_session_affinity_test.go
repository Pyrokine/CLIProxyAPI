package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	internalapi "github.com/Pyrokine/CLIProxyAPI/v6/internal/api"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

func TestBuilderAppliesInitialSessionAffinitySubagentSetting(t *testing.T) {
	t.Chdir(t.TempDir())
	subagentAffinity := false
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.Routing.Strategy = "round-robin"
	cfg.Routing.SessionAffinity = true
	cfg.Routing.SessionAffinitySubagents = &subagentAffinity

	service, errBuild := NewBuilder().
		WithConfig(cfg).
		WithConfigPath(filepath.Join(t.TempDir(), "config.yaml")).
		Build()
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	affinity, ok := service.coreManager.Selector().(*coreauth.SessionAffinitySelector)
	if !ok || affinity == nil {
		t.Fatalf("startup selector = %#v, want session affinity selector", service.coreManager.Selector())
	}
	defer affinity.Stop()

	auths := []*coreauth.Auth{
		{ID: "a", Provider: "gemini", Status: coreauth.StatusActive},
		{ID: "b", Provider: "gemini", Status: coreauth.StatusActive},
	}
	rootOptions := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"session_id":"root"}`),
		Metadata:        map[string]any{},
	}
	root, errRoot := affinity.Pick(context.Background(), "gemini", "model", rootOptions, auths[:1])
	if errRoot != nil || root == nil || root.ID != "a" {
		t.Fatalf("root Pick() = %#v, %v", root, errRoot)
	}
	childOptions := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"session_id":"child","parent_session_id":"root"}`),
		Metadata:        map[string]any{},
	}
	child, errChild := affinity.Pick(context.Background(), "gemini", "model", childOptions, auths)
	if errChild != nil || child == nil || child.ID != "b" {
		t.Fatalf("child Pick() = %#v, %v, want fallback auth b", child, errChild)
	}
}

func TestSessionAffinityRebindBuilderAndReload(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.Routing.SessionAffinity = true
	cfg.Routing.SessionAffinityRebindOn = "quota"
	builder := NewBuilder().WithConfig(cfg).WithConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	invalid := *cfg
	invalid.Routing.SessionAffinityRebindOn = "typo"
	if _, err := builder.WithConfig(&invalid).Build(); err == nil || !strings.Contains(
		err.Error(), "session-affinity-rebind-on",
	) {
		t.Fatalf("builder error = %v", err)
	}
	service, err := builder.WithConfig(cfg).Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { service.coreManager.SetSelector(nil) })
	const provider, model = "affinity-reload-provider", "affinity-reload-model"
	opts := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			Headers: http.Header{"X-Session-ID": {"reload"}}, Metadata: make(map[string]any),
		}
	}
	auths := []*coreauth.Auth{{ID: "a", Provider: provider}, {ID: "b", Provider: provider}}
	selector := service.coreManager.Selector()
	if got, err := selector.Pick(t.Context(), provider, model, opts(), auths[:1]); err != nil || got.ID != "a" {
		t.Fatalf("initial Pick = %v, %v", got, err)
	}
	auths[0].ModelStates = map[string]*coreauth.ModelState{
		model: {
			Unavailable: true, NextRetryAfter: time.Now().Add(time.Minute),
			LastError: &coreauth.Error{HTTPStatus: http.StatusBadGateway},
		},
	}
	if got, err := selector.Pick(t.Context(), provider, model, opts(), auths); err != nil || got.ID != "b" {
		t.Fatalf("quota Pick = %v, %v", got, err)
	}
	never := *cfg
	never.Routing.SessionAffinityRebindOn = "never"
	apply := func(cfg *config.Config, generation uint64) error {
		return service.applyManagementConfigCommit(
			t.Context(), internalapi.ManagementConfigCommit{Config: cfg, Generation: generation},
		)
	}
	if err := apply(&never, 1); err != nil {
		t.Fatal(err)
	}
	if service.coreManager.Selector() != selector {
		t.Fatal("policy-only reload replaced the live selector")
	}
	assertNever := func() {
		t.Helper()
		got, err := selector.Pick(t.Context(), provider, model, opts(), auths)
		status, found := errors.AsType[interface {
			error
			StatusCode() int
		}](err)
		if got != nil || !found || status.StatusCode() != http.StatusBadGateway {
			t.Fatalf("never Pick = %v, %v", got, err)
		}
	}
	assertNever()
	if err := apply(&invalid, 2); err == nil || !strings.Contains(err.Error(), "session-affinity-rebind-on") {
		t.Fatalf("reload error = %v", err)
	}
	assertNever()
	auths[0].ModelStates = nil
	if got, err := selector.Pick(t.Context(), provider, model, opts(), auths); err != nil || got.ID != "a" {
		t.Fatalf("recovered Pick = %v, %v", got, err)
	}
}
