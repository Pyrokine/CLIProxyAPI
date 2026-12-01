package auth

import (
	"strings"

	internalconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

// NativeToolSearchSupport reports support on the selected credential and wire model.
type NativeToolSearchSupport interface {
	SupportsNativeToolSearch(auth *Auth, upstreamModel string) bool
}

// SupportsNativeToolSearchForModel requires explicit support from every local
// route and every upstream target of a configured alias pool.
func (m *Manager) SupportsNativeToolSearchForModel(model string) bool {
	model = strings.TrimSpace(model)
	if m == nil || model == "" || m.HomeEnabled() {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil || !cfg.Claude.ToolSearch {
		return false
	}
	providers := registry.GetGlobalRegistry().GetModelProviders(model)
	if len(providers) != 1 || providers[0] != "claude" {
		return false
	}
	found := false
	for _, auth := range m.List() {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled || !m.authSupportsRouteModel(auth, model) {
			continue
		}
		if executorKeyFromAuth(auth) != "claude" || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
			return false
		}
		executor, exists := m.Executor(executorKeyFromAuth(auth))
		if !exists {
			return false
		}
		selected, err := executorForAuth(executor, auth)
		support, ok := selected.(NativeToolSearchSupport)
		if err != nil || !ok {
			return false
		}
		for _, alias := range m.executionModelAliases(auth, rewriteModelForAuth(model, auth)) {
			target := alias.UpstreamModel
			req, err := m.attachExecutionModelInfo(cliproxyexecutor.Request{Model: target}, auth, model)
			if err != nil || !support.SupportsNativeToolSearch(auth, target) {
				return false
			}
			if info, ok := ResolvedModelInfo(req); ok && info.IsCompat {
				return false
			}
			found = true
		}
	}
	return found
}
