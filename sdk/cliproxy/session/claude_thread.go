package session

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const (
	ClaudeThreadTTL          = 24 * time.Hour
	claudeThreadLimit        = 1024
	claudeThreadCountMessage = "Claude count_tokens requires the full conversation, without thread"
)

// ClaudeThreadRequest describes the explicit native Messages request before translation or payload rules.
type ClaudeThreadRequest struct {
	Type       string
	PreviousID string
}

func ParseClaudeThreadRequest(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (
	ClaudeThreadRequest,
	error,
) {
	if opts.SourceFormat != sdktranslator.FormatClaude ||
		cliproxyexecutor.ResponseFormatOrSource(opts) != sdktranslator.FormatClaude {
		return ClaudeThreadRequest{}, nil
	}
	path := metadataString(opts.Metadata, cliproxyexecutor.RequestPathMetadataKey)
	if path != "" && path != "/v1/messages" && path != "/v1/messages/count_tokens" {
		return ClaudeThreadRequest{}, nil
	}
	body := opts.OriginalRequest
	if len(body) == 0 {
		body = req.Payload
	}
	if !gjson.GetBytes(body, "thread").Exists() {
		return ClaudeThreadRequest{}, nil
	}
	if opts.CountTokens || path == "/v1/messages/count_tokens" {
		return ClaudeThreadRequest{}, ClaudeThreadCountError()
	}
	return ParseClaudeThreadPayload(body)
}

// ParseClaudeThreadPayload also checks the final wire body for conflicting routing keys.
func ParseClaudeThreadPayload(body []byte) (ClaudeThreadRequest, error) {
	root := gjson.ParseBytes(body)
	thread := root.Get("thread")
	if !thread.Exists() {
		return ClaudeThreadRequest{}, nil
	}
	if !gjson.ValidBytes(body) || !root.IsObject() || !thread.IsObject() ||
		duplicateClaudeThreadFields(root, "thread", "model", "system", "tools", "betas") ||
		duplicateClaudeThreadFields(thread, "type", "previous_message_id") {
		return ClaudeThreadRequest{}, ClaudeThreadRequestError(http.StatusBadRequest, "invalid Claude thread object")
	}
	previous := thread.Get("previous_message_id")
	switch thread.Get("type").String() {
	case "create":
		if !previous.Exists() {
			return ClaudeThreadRequest{Type: "create"}, nil
		}
	case "continue":
		if root.Get("system").Exists() || root.Get("tools").Exists() {
			return ClaudeThreadRequest{}, ClaudeThreadRequestError(
				http.StatusBadRequest, "Claude thread continue must omit system and tools",
			)
		}
		if previous.Type == gjson.String && ValidClaudeThreadMessageID(previous.Str) {
			return ClaudeThreadRequest{Type: "continue", PreviousID: previous.Str}, nil
		}
	}
	return ClaudeThreadRequest{}, ClaudeThreadRequestError(
		http.StatusBadRequest, "Claude thread requires type create or type continue with a valid previous_message_id",
	)
}

func duplicateClaudeThreadFields(object gjson.Result, fields ...string) bool {
	seen := make(map[string]bool, len(fields))
	duplicate := false
	object.ForEach(
		func(key, _ gjson.Result) bool {
			for _, field := range fields {
				if key.Str == field {
					duplicate = seen[field]
					seen[field] = true
					return !duplicate
				}
			}
			return true
		},
	)
	return duplicate
}

func ValidClaudeThreadMessageID(id string) bool {
	return len(id) > 0 && len(id) <= 256 && strings.TrimSpace(id) == id
}

type claudeThreadRequestError struct {
	status  int
	message string
}

func ClaudeThreadRequestError(status int, message string) error {
	return claudeThreadRequestError{status: status, message: message}
}

func ClaudeThreadNotFound() error {
	return ClaudeThreadRequestError(
		http.StatusNotFound,
		("No thread state was found for the requested previous_message_id. Replay the full conversation with " +
			"thread create."),
	)
}

func ClaudeThreadCountError() error {
	return ClaudeThreadRequestError(http.StatusBadRequest, claudeThreadCountMessage)
}

func (err claudeThreadRequestError) Error() string     { return err.message }
func (err claudeThreadRequestError) StatusCode() int   { return err.status }
func (claudeThreadRequestError) IsRequestScoped() bool { return true }
func (claudeThreadRequestError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	return cliproxyexecutor.ExecutionDisposition{
		DispatchPhase:  cliproxyexecutor.DispatchPhaseNotSent,
		Outcome:        cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing,
		RetryDirective: cliproxyexecutor.RetryDirectiveNoRetry,
		EffectScope:    cliproxyexecutor.StateEffectScopeRequest,
	}
}

// ClaudeThreadProfile is the persisted routing and wire contract; it contains no messages or credentials.
type ClaudeThreadProfile struct {
	AuthID       string `json:"owner"`
	Generation   uint64 `json:"generation,omitempty"`
	Binding      string `json:"binding"`
	Credential   string `json:"credential"`
	Target       string `json:"target"`
	Model        string `json:"model"`
	Policy       string `json:"policy"`
	Betas        string `json:"betas"`
	NeedsAliases bool   `json:"needs_local_aliases,omitempty"`
}

type claudeThreadEntry struct {
	profile ClaudeThreadProfile
	aliases map[string]string
	expires time.Time
}

type claudeThreadCacheKey struct {
	id   string
	home home.KVClient
}

// ClaudeThreadStore keeps a bounded set of completed turns in one Manager, independent of executor reloads.
type ClaudeThreadStore struct {
	mu      sync.Mutex
	entries map[claudeThreadCacheKey]claudeThreadEntry
	order   []claudeThreadCacheKey
}

func (s *ClaudeThreadStore) Lookup(id string, scope home.KVClient) (ClaudeThreadProfile, map[string]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[claudeThreadCacheKey{id: id, home: scope}]
	if !ok || !time.Now().Before(entry.expires) {
		return ClaudeThreadProfile{}, nil, false
	}
	return entry.profile, maps.Clone(entry.aliases), true
}

func (s *ClaudeThreadStore) Remember(
	ctx context.Context,
	id string,
	scope home.KVClient,
	profile ClaudeThreadProfile,
	aliases map[string]string,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	now := time.Now()
	key := claudeThreadCacheKey{id: id, home: scope}
	if s.entries == nil {
		s.entries = make(map[claudeThreadCacheKey]claudeThreadEntry)
	}
	if entry, ok := s.entries[key]; ok {
		if now.Before(entry.expires) {
			return entry.profile == profile && maps.Equal(entry.aliases, aliases), nil
		}
	} else {
		s.order = append(s.order, key)
	}
	s.entries[key] = claudeThreadEntry{
		profile: profile, aliases: maps.Clone(aliases), expires: now.Add(ClaudeThreadTTL),
	}
	if len(s.order) > claudeThreadLimit {
		delete(s.entries, s.order[0])
		s.order = s.order[1:]
	}
	return true, nil
}
