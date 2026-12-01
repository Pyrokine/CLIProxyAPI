package cliproxy

import (
	"reflect"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	log "github.com/sirupsen/logrus"
)

// ExecutorWrapper decorates a built-in executor for a normalized provider key.
// Return nil to keep the built-in executor, or a decorator with the same key.
type ExecutorWrapper func(provider string, executor coreauth.ProviderExecutor) coreauth.ProviderExecutor

type serviceExecutorBinding struct {
	coreauth.ProviderExecutor
	builtin coreauth.ProviderExecutor
	owner   *Service
}

func (binding *serviceExecutorBinding) ExecutorDelegates() (decorated, builtin coreauth.ProviderExecutor) {
	return binding.ProviderExecutor, binding.builtin
}

func (binding *serviceExecutorBinding) serviceBinding() *serviceExecutorBinding { return binding }

type serviceAPIKeyExecutorBinding struct {
	*serviceExecutorBinding
	view func() coreauth.ProviderExecutor
}

func (binding *serviceAPIKeyExecutorBinding) ForAPIKey() coreauth.ProviderExecutor {
	return binding.view()
}

func (s *Service) builtinExecutor(published coreauth.ProviderExecutor) coreauth.ProviderExecutor {
	if owned, ok := published.(interface {
		serviceBinding() *serviceExecutorBinding
	}); ok {
		binding := owned.serviceBinding()
		if binding.owner == s {
			return binding.builtin
		}
	}
	return published
}

func (s *Service) rebindSessionExecutor(provider string, cfg *config.Config) bool {
	published, _ := s.coreManager.Executor(provider)
	var next coreauth.ProviderExecutor
	switch current := s.builtinExecutor(published).(type) {
	case *executor.CodexAutoExecutor:
		if current.UsesConfig(cfg) {
			return true
		}
		next = current.WithConfig(cfg)
	case *executor.XAIAutoExecutor:
		if current.UsesConfig(cfg) {
			return true
		}
		next = executor.NewXAIAutoExecutor(cfg)
	default:
		return false
	}
	s.coreManager.ReplaceExecutorIfSame(published, s.executorWrapper.bind(s, next))
	return true
}

func (wrap ExecutorWrapper) bind(owner *Service, builtin coreauth.ProviderExecutor) coreauth.ProviderExecutor {
	if wrap == nil {
		return builtin
	}
	provider := strings.ToLower(strings.TrimSpace(builtin.Identifier()))
	decorated := wrap(provider, builtin)
	if !validExecutorDecorator(provider, decorated) || sameComparableExecutor(builtin, decorated) {
		return builtin
	}
	binding := &serviceExecutorBinding{ProviderExecutor: decorated, builtin: builtin, owner: owner}
	builtinView, hasBuiltinView := builtin.(coreauth.APIKeyConfigExecutor)
	if decoratorView, ok := decorated.(coreauth.APIKeyConfigExecutor); ok {
		return &serviceAPIKeyExecutorBinding{
			serviceExecutorBinding: binding, view: func() coreauth.ProviderExecutor {
				selected := builtin
				if hasBuiltinView {
					selected = builtinView.ForAPIKey()
					if !validExecutorDecorator(provider, selected) {
						return nil
					}
				}
				decoratedScope := decoratorView.ForAPIKey()
				if !validExecutorDecorator(provider, decoratedScope) {
					return nil
				}
				return &serviceExecutorBinding{ProviderExecutor: decoratedScope, builtin: selected, owner: owner}
			},
		}
	}
	if !hasBuiltinView {
		return binding
	}

	// Build the API key view once per registration, so dispatch never reruns
	// the wrapper factory and never executes against an OAuth-only view.
	var keyExecutor coreauth.ProviderExecutor
	if selected := builtinView.ForAPIKey(); validExecutorDecorator(provider, selected) {
		if sameComparableExecutor(builtin, selected) {
			keyExecutor = binding
		} else if wrapped := wrap(provider, selected); validExecutorDecorator(provider, wrapped) {
			keyExecutor = &serviceExecutorBinding{ProviderExecutor: wrapped, builtin: selected, owner: owner}
		} else {
			keyExecutor = selected
		}
	}
	return &serviceAPIKeyExecutorBinding{
		serviceExecutorBinding: binding, view: func() coreauth.ProviderExecutor {
			return keyExecutor
		},
	}
}

func validExecutorDecorator(provider string, executor coreauth.ProviderExecutor) bool {
	if executor == nil {
		return false
	}
	value := reflect.ValueOf(executor)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if value.IsNil() {
			return false
		}
	default:
		// IsNil panics for other kinds.
	}
	if strings.ToLower(strings.TrimSpace(executor.Identifier())) != provider {
		log.WithField("provider", provider).Warn("cliproxy: executor decorator changed the provider key")
		return false
	}
	return true
}

func sameComparableExecutor(left, right coreauth.ProviderExecutor) bool {
	return reflect.ValueOf(left).Comparable() && reflect.ValueOf(right).Comparable() && left == right
}
