package auth

// ExecutorCapability looks up an optional capability on a registered executor.
// SDK-decorated executors keep the decorator's capabilities and inherit any
// optional capabilities it omits from the built-in executor.
func ExecutorCapability[T any](executor ProviderExecutor) (T, bool) {
	if capability, ok := executor.(T); ok {
		return capability, true
	}
	decorated, builtin := executorDelegates(executor)
	if capability, ok := decorated.(T); ok {
		return capability, true
	}
	capability, ok := builtin.(T)
	return capability, ok
}

func executorDelegates(executor ProviderExecutor) (decorated, builtin ProviderExecutor) {
	if binding, ok := executor.(interface {
		ExecutorDelegates() (decorated, builtin ProviderExecutor)
	}); ok {
		return binding.ExecutorDelegates()
	}
	return nil, executor
}

// ExecutionSessionSharer reports whether two executor instances own the same
// underlying execution sessions.
type ExecutionSessionSharer interface {
	SharesExecutionSessionsWith(other ProviderExecutor) bool
}

func executionSessionOwner(executor ProviderExecutor) ProviderExecutor {
	decorated, builtin := executorDelegates(executor)
	if _, ok := decorated.(ExecutionSessionCloser); ok {
		return decorated
	}
	return builtin
}

func closeReplacedExecutorSessions(previous, next ProviderExecutor) {
	if previous == nil || sameProviderExecutor(previous, next) {
		return
	}
	oldOwner, newOwner := executionSessionOwner(previous), executionSessionOwner(next)
	closer, ok := oldOwner.(ExecutionSessionCloser)
	if !ok || closer == nil || sameProviderExecutor(oldOwner, newOwner) {
		return
	}
	if sharer, ok := oldOwner.(ExecutionSessionSharer); ok && sharer.SharesExecutionSessionsWith(newOwner) {
		return
	}
	closer.CloseExecutionSession(CloseAllExecutionSessionsID)
}
