package auth

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
)

// ClaudeThreadTurn is the Manager's authenticated routing decision for an explicit Messages turn.
type ClaudeThreadTurn struct {
	Request  cliproxysession.ClaudeThreadRequest
	Previous cliproxysession.ClaudeThreadProfile
	Aliases  map[string]string
	manager  *Manager
	caller   string
	home     home.KVClient
	selected string
}

type claudeThreadContextKey struct{}

func claudeThreadFromContext(ctx context.Context) *ClaudeThreadTurn {
	if ctx == nil {
		return nil
	}
	turn, _ := ctx.Value(claudeThreadContextKey{}).(*ClaudeThreadTurn)
	return turn
}

// IsClaudeThreadContinuation reports whether the Manager resolved a native continuation owner.
func IsClaudeThreadContinuation(ctx context.Context) bool {
	turn := claudeThreadFromContext(ctx)
	return turn != nil && turn.Request.PreviousID != ""
}

func (m *Manager) planClaudeRequest(
	ctx context.Context,
	providers []string,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (context.Context, []string, cliproxyexecutor.Options, error) {
	spec, err := cliproxysession.ParseClaudeThreadRequest(req, opts)
	if err != nil {
		return ctx, providers, opts, err
	}
	marker, err := cliproxysession.ClaudeGPTCompactionMarker(req, opts)
	if err != nil {
		return ctx, providers, opts, err
	}
	if marker != "" {
		// 先验证记录归属，再限定候选，避免轮询或失败重试将历史转给其他账号
		exec, _ := m.Executor("codex")
		resolver, ok := exec.(interface {
			ClaudeGPTCompactionOwner(cliproxyexecutor.Request, cliproxyexecutor.Options, string) (string, error)
		})
		if !ok || spec.Type != "" || m.HomeEnabled() || !slices.Contains(m.normalizeProviders(providers), "codex") {
			return ctx, providers, opts, cliproxysession.ClaudeGPTCompactionError()
		}
		owner, err := resolver.ClaudeGPTCompactionOwner(req, opts, marker)
		if err != nil {
			return ctx, providers, opts, err
		}
		pinned := pinnedAuthIDFromMetadata(opts.Metadata)
		if owner == "" || (pinned != "" && pinned != owner) {
			return ctx, providers, opts, cliproxysession.ClaudeGPTCompactionError()
		}
		opts.Metadata = maps.Clone(opts.Metadata)
		if opts.Metadata == nil {
			opts.Metadata = make(map[string]any)
		}
		opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = owner
		return ctx, []string{"codex"}, opts, nil
	}
	if spec.Type == "" {
		return ctx, providers, opts, nil
	}
	if err := ctx.Err(); err != nil {
		return ctx, providers, opts, err
	}
	if !slices.Contains(m.normalizeProviders(providers), "claude") || cliproxyexecutor.DownstreamWebsocket(ctx) {
		return ctx, providers, opts, cliproxysession.ClaudeThreadRequestError(
			http.StatusBadRequest, "Claude thread requires the native Claude Messages endpoint and provider",
		)
	}
	caller := sessionMetadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	if caller == "" {
		if spec.PreviousID != "" {
			return ctx, providers, opts, cliproxysession.ClaudeThreadNotFound()
		}
		return ctx, providers, opts, cliproxysession.ClaudeThreadRequestError(
			http.StatusBadRequest, "Claude thread requires an authenticated caller",
		)
	}
	turn := &ClaudeThreadTurn{Request: spec, manager: m, caller: home.HashKeyPart(caller)}
	if m.HomeEnabled() {
		scope, ok := home.ClientScopeFromContext(ctx)
		if !ok || !scope.Enabled || scope.ID != m.runtimeScope || scope.Client == nil ||
			!reflect.ValueOf(scope.Client).Comparable() || !scope.Client.Enabled() || !scope.Client.HeartbeatOK() {
			return ctx, providers, opts, claudeThreadStorageError()
		}
		turn.home = scope.Client
	}
	opts.Metadata = maps.Clone(opts.Metadata)
	if opts.Metadata == nil {
		opts.Metadata = make(map[string]any)
	}
	if spec.PreviousID != "" {
		if err := turn.loadPrevious(ctx); err != nil {
			return ctx, providers, opts, err
		}
		if pinned := pinnedAuthIDFromMetadata(opts.Metadata); pinned != "" && pinned != turn.Previous.AuthID {
			return ctx, providers, opts, cliproxysession.ClaudeThreadRequestError(
				http.StatusConflict,
				"The pinned credential does not own this Claude thread. Replay with thread create.",
			)
		}
		opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = turn.Previous.AuthID
	}
	return context.WithValue(ctx, claudeThreadContextKey{}, turn), []string{"claude"}, opts, nil
}

func (t *ClaudeThreadTurn) key(messageID string) string {
	return "cpa:claude:thread:v1:" + t.caller + ":" + home.HashKeyPart(messageID)
}

func claudeThreadStorageError() error {
	return cliproxysession.ClaudeThreadRequestError(
		http.StatusServiceUnavailable, "Claude thread state is temporarily unavailable",
	)
}

func (t *ClaudeThreadTurn) loadPrevious(ctx context.Context) error {
	key := t.key(t.Request.PreviousID)
	if t.home == nil {
		profile, aliases, found := t.manager.claudeThreads.Lookup(key, nil)
		if !found {
			return cliproxysession.ClaudeThreadNotFound()
		}
		t.Previous, t.Aliases = profile, aliases
		return nil
	}
	var found bool
	var err error
	t.Previous, found, err = t.readHomeProfile(ctx, key)
	if err != nil {
		return err
	}
	if !found || t.Previous.AuthID == "" || t.Previous.Binding == "" || t.Previous.Generation != 0 {
		return cliproxysession.ClaudeThreadNotFound()
	}
	if t.Previous.NeedsAliases {
		profile, aliases, found := t.manager.claudeThreads.Lookup(key, t.home)
		if !found || profile != t.Previous || len(aliases) == 0 {
			return cliproxysession.ClaudeThreadNotFound()
		}
		t.Aliases = aliases
	}
	return nil
}

func (t *ClaudeThreadTurn) readHomeProfile(ctx context.Context, key string) (
	cliproxysession.ClaudeThreadProfile,
	bool,
	error,
) {
	var profile cliproxysession.ClaudeThreadProfile
	data, found, err := t.home.KVGet(ctx, key)
	if ctx.Err() != nil {
		return profile, false, ctx.Err()
	}
	if err != nil || found && json.Unmarshal(data, &profile) != nil {
		return profile, false, claudeThreadStorageError()
	}
	return profile, found, nil
}

func bindClaudeThreadSelection(ctx context.Context, auth *Auth) (context.Context, error) {
	turn := claudeThreadFromContext(ctx)
	if turn == nil {
		return ctx, nil
	}
	if err := turn.checkCredential(auth); err != nil {
		return ctx, err
	}
	attempt := *turn
	attempt.selected = auth.ID
	return context.WithValue(ctx, claudeThreadContextKey{}, &attempt), nil
}

func (t *ClaudeThreadTurn) checkCredential(auth *Auth) error {
	if auth == nil || auth.ID == "" || !strings.EqualFold(
		strings.TrimSpace(auth.Provider), "claude",
	) || executorKeyFromAuth(auth) != "claude" ||
		(t.home == nil) != (auth.credentialGeneration != 0) || auth.Disabled || auth.Status == StatusDisabled {
		return cliproxysession.ClaudeThreadNotFound()
	}
	binding := credentialBindingSHA256(auth)
	if binding == "" ||
		t.Request.PreviousID != "" &&
			(auth.ID != t.Previous.AuthID || auth.credentialGeneration != t.Previous.Generation ||
				binding != t.Previous.Binding) {
		return cliproxysession.ClaudeThreadNotFound()
	}
	if t.home == nil {
		current, found := t.manager.GetByID(auth.ID)
		if !found || current.Disabled || current.Status == StatusDisabled ||
			hasTerminalUnauthorizedAuthFailure(current) ||
			current.credentialGeneration != auth.credentialGeneration ||
			persistentAuthBindingChanged(auth, current) {
			return cliproxysession.ClaudeThreadNotFound()
		}
	}
	return nil
}

// ClaudeThreadExecution verifies the executor received the actual selected credential, not an input pin.
func ClaudeThreadExecution(ctx context.Context, auth *Auth, opts cliproxyexecutor.Options) (*ClaudeThreadTurn, error) {
	turn := claudeThreadFromContext(ctx)
	if turn == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if auth == nil || turn.selected != auth.ID || sessionMetadataString(
		opts.Metadata, cliproxyexecutor.SelectedAuthMetadataKey,
	) != turn.selected {
		return nil, cliproxysession.ClaudeThreadNotFound()
	}
	if err := turn.checkCredential(auth); err != nil {
		return nil, err
	}
	return turn, nil
}

// Remember publishes the authenticated owner and the final wire profile before successful delivery.
func (t *ClaudeThreadTurn) Remember(
	ctx context.Context,
	auth *Auth,
	id string,
	profile cliproxysession.ClaudeThreadProfile,
	aliases map[string]string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := t.checkCredential(auth); err != nil {
		return err
	}
	profile.AuthID = auth.ID
	profile.Generation = auth.credentialGeneration
	profile.Binding = credentialBindingSHA256(auth)
	profile.NeedsAliases = len(aliases) != 0
	key := t.key(id)
	if t.home != nil {
		data, err := json.Marshal(profile)
		if err != nil {
			return claudeThreadStorageError()
		}
		set, err := t.home.KVSet(ctx, key, data, home.KVSetOptions{EX: cliproxysession.ClaudeThreadTTL, NX: true})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return claudeThreadStorageError()
		}
		if !set {
			current, found, err := t.readHomeProfile(ctx, key)
			if err != nil {
				return err
			}
			if !found || current != profile {
				return claudeThreadStorageError()
			}
		}
		if !profile.NeedsAliases {
			return ctx.Err()
		}
	}
	stored, err := t.manager.claudeThreads.Remember(ctx, key, t.home, profile, aliases)
	if err != nil {
		return err
	}
	if !stored {
		return claudeThreadStorageError()
	}
	return nil
}

func verifyClaudeThreadHome(ctx context.Context, dispatcher homeAuthDispatcher) error {
	turn := claudeThreadFromContext(ctx)
	if turn == nil {
		return nil
	}
	actual, ok := dispatcher.(home.KVClient)
	if !ok || actual == nil || !reflect.ValueOf(actual).Comparable() || actual != turn.home {
		return claudeThreadStorageError()
	}
	if turn.Request.PreviousID != "" {
		if _, ok := dispatcher.(homeConstraintsDispatcher); !ok {
			return claudeThreadStorageError()
		}
	}
	return nil
}

func restoreClaudeThreadSelectedAuth(ctx context.Context, opts cliproxyexecutor.Options) cliproxyexecutor.Options {
	if turn := claudeThreadFromContext(ctx); turn != nil {
		opts.Metadata = maps.Clone(opts.Metadata)
		if opts.Metadata == nil {
			opts.Metadata = make(map[string]any)
		}
		opts.Metadata[cliproxyexecutor.SelectedAuthMetadataKey] = turn.selected
	}
	return opts
}

func claudeThreadOwnerError(ctx context.Context, err error) error {
	turn := claudeThreadFromContext(ctx)
	if err == nil || turn == nil || turn.Request.PreviousID == "" || isRequestStopError(err) ||
		isRequestScopedError(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if IsTerminalAuthError(err) {
		return cliproxysession.ClaudeThreadNotFound()
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil {
		switch authErr.Code {
		case "auth_not_found", "auth_unavailable", "auth_removed", "pinned_auth_not_found", "session_auth_unavailable":
			return cliproxysession.ClaudeThreadNotFound()
		}
	}
	return err
}
