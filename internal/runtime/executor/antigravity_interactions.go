package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type antigravityInteractionsContinuation struct {
	id, environment string
	expires         time.Time
}

var antigravityInteractionsHistory = struct {
	sync.Mutex
	entries map[[sha256.Size]byte]antigravityInteractionsContinuation
}{entries: make(map[[sha256.Size]byte]antigravityInteractionsContinuation)}

type antigravityInteractionsTurn struct {
	scope   [sha256.Size]byte
	id, env string
	calls   []string
	action  bool
	invalid bool
}

func (e *GeminiExecutor) prepareAntigravityInteractionsContinuation(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
	body []byte, rules map[string]bool,
) (*antigravityInteractionsTurn, []byte, error) {
	model := gjson.GetBytes(body, "model").Str
	if model == "" && !rules["model"] {
		model = thinking.ParseSuffix(req.Model).ModelName
	}
	if e.Identifier() == "vertex" || !isNativeInteractionsAuth(auth) || model != "antigravity-preview-05-2026" ||
		strings.TrimSpace(auth.ID) == "" {
		return nil, body, nil
	}
	caller := usage.APIKeyIdentityFromContext(ctx)
	if caller == "" {
		caller = metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	if caller == "" {
		return nil, body, nil
	}
	items := gjson.GetBytes(body, "input").Array()
	identity := antigravityCompactionSessionID(req, opts)
	if identity == "" {
		for i, item := range slices.Backward(items) {
			if item.Get("type").Str != "user_input" {
				continue
			}
			prefix := make([]json.RawMessage, i+1)
			for j := range prefix {
				prefix[j] = json.RawMessage(items[j].Raw)
			}
			raw, err := json.Marshal(prefix)
			if err != nil {
				return nil, nil, err
			}
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			var canonical any
			if err = decoder.Decode(&canonical); err != nil {
				return nil, nil, err
			}
			raw, err = json.Marshal(canonical)
			if err != nil {
				return nil, nil, err
			}
			identity = fmt.Sprintf(
				"history:%x",
				sha256.Sum256(fmt.Appendf(nil, "%q:%q", raw, gjson.GetBytes(body, "system_instruction").Raw)),
			)
			break
		}
	}
	if identity == "" {
		return nil, body, nil
	}
	apiKey, bearer := geminiCreds(auth)
	if apiKey == "" && bearer == "" {
		return nil, body, nil
	}
	state := &antigravityInteractionsTurn{
		scope: sha256.Sum256(
			fmt.Appendf(
				nil, "%q:%d:%q:%q:%q:%q:%q:%q",
				auth.ID, auth.Generation, resolveGeminiBaseURL(auth), model, caller, apiKey, bearer, identity,
			),
		),
	}
	if gjson.GetBytes(body, "previous_interaction_id").Exists() || rules["previous_interaction_id"] || rules["input"] {
		return state, body, nil
	}
	start := len(items)
	var calls []string
	for start > 0 && items[start-1].Get("type").Str == "function_result" {
		start--
		calls = append(calls, items[start].Get("call_id").Str)
	}
	key, valid := state.callKey(calls)
	if !valid {
		return state, body, nil
	}
	antigravityInteractionsHistory.Lock()
	cached := antigravityInteractionsHistory.entries[key]
	antigravityInteractionsHistory.Unlock()
	if !time.Now().Before(cached.expires) {
		return state, body, nil
	}
	if provided := gjson.GetBytes(body, "environment_id"); provided.Exists() && provided.Str != cached.environment {
		return state, body, nil
	}
	body, err := sjson.SetBytes(body, "previous_interaction_id", cached.id)
	if err != nil {
		return nil, nil, err
	}
	if cached.environment != "" && !rules["environment_id"] && !gjson.GetBytes(body, "environment_id").Exists() {
		body, err = sjson.SetBytes(body, "environment_id", cached.environment)
		if err != nil {
			return nil, nil, err
		}
	}
	results := make([]json.RawMessage, len(items)-start)
	for i, item := range items[start:] {
		results[i] = json.RawMessage(item.Raw)
	}
	body, err = sjson.SetBytes(body, "input", results)
	return state, body, err
}

func (s *antigravityInteractionsTurn) callKey(calls []string) ([sha256.Size]byte, bool) {
	if len(calls) == 0 || len(calls) > 128 {
		return [sha256.Size]byte{}, false
	}
	sorted := slices.Clone(calls)
	slices.Sort(sorted)
	for i, id := range sorted {
		if id == "" || len(id) > 256 || i > 0 && id == sorted[i-1] {
			return [sha256.Size]byte{}, false
		}
	}
	return sha256.Sum256(fmt.Appendf(nil, "%x:%q", s.scope, sorted)), true
}

func (s *antigravityInteractionsTurn) observe(payload []byte) {
	if s == nil || s.invalid || !gjson.ValidBytes(payload) {
		return
	}
	root := gjson.ParseBytes(payload)
	event := root.Get("event_type").Str
	interaction := root
	if event != "" {
		interaction = root.Get("interaction")
	}
	if id := interaction.Get("id").Str; id != "" {
		if len(id) > 256 || s.id != "" && s.id != id {
			s.invalid = true
			return
		}
		s.id = strings.Clone(id)
	}
	if env := interaction.Get("environment_id").Str; env != "" {
		if len(env) > 256 || s.env != "" && s.env != env {
			s.invalid = true
			return
		}
		s.env = strings.Clone(env)
	}
	if event == "step.start" && root.Get("step.type").Str == "function_call" && len(s.calls) <= 128 {
		s.calls = append(s.calls, interactionToolID(root.Get("step")))
	}
	if event != "" && event != "interaction.completed" && event != "interaction.requires_action" {
		return
	}
	switch interaction.Get("status").Str {
	case "requires_action":
		s.action = true
	case "completed", "failed", "cancelled", "incomplete":
		s.action = false
	default:
		return
	}
	if steps := interaction.Get("steps"); s.action && steps.IsArray() && steps.Get("#").Int() > 0 {
		s.calls = nil
		for _, step := range steps.Array() {
			if step.Get("type").Str == "function_call" && len(s.calls) <= 128 {
				s.calls = append(s.calls, interactionToolID(step))
			}
		}
	}
}

func interactionToolID(step gjson.Result) string {
	id := step.Get("id").Str
	if id == "" {
		id = step.Get("call_id").Str
	}
	if len(id) > 256 {
		return ""
	}
	return strings.Clone(id)
}

func (s *antigravityInteractionsTurn) commit() {
	if s == nil || s.invalid || !s.action || s.id == "" {
		return
	}
	key, valid := s.callKey(s.calls)
	if !valid {
		return
	}
	antigravityInteractionsHistory.Lock()
	defer antigravityInteractionsHistory.Unlock()
	now := time.Now()
	entries := antigravityInteractionsHistory.entries
	if len(entries) >= 1024 {
		oldest := key
		var deadline time.Time
		for entry, continuation := range entries {
			if !now.Before(continuation.expires) {
				delete(entries, entry)
			} else if deadline.IsZero() || continuation.expires.Before(deadline) {
				oldest, deadline = entry, continuation.expires
			}
		}
		if len(entries) >= 1024 {
			delete(entries, oldest)
		}
	}
	entries[key] = antigravityInteractionsContinuation{id: s.id, environment: s.env, expires: now.Add(30 * time.Minute)}
}
