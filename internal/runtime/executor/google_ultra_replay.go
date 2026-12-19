package executor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	exec "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type googleUltraThoughts struct {
	sync.Mutex
	expires time.Time
	steps   []string
}

type googleUltraReplay struct {
	executor *GoogleUltraExecutor
	scope    [32]byte
	model    string
}

func (e *GoogleUltraExecutor) newReplay(
	ctx context.Context, auth *coreauth.Auth, model string, req exec.Request, opts exec.Options,
) *googleUltraReplay {
	if e.thoughts == nil || opts.SourceFormat != translator.FormatOpenAIResponse ||
		exec.ResponseFormatOrSource(opts) != translator.FormatOpenAIResponse || model == "" || auth.ID == "" {
		return nil
	}
	caller := metadataString(opts.Metadata, exec.CallerScopeMetadataKey)
	if other := metadataString(req.Metadata, exec.CallerScopeMetadataKey); other != "" {
		if caller != "" && caller != other {
			return nil
		}
		caller = other
	}
	identity := usage.APIKeyIdentityFromContext(ctx)
	if caller == "" && identity == "" {
		return nil
	}
	info, ok := session.ExtractSessionInfo(opts.Headers, opts.OriginalRequest, nil)
	if ok && strings.HasPrefix(info.SessionID, "clientreq:") {
		info, ok = session.ExtractSessionInfo(nil, opts.OriginalRequest, nil)
	}
	if !ok || info.SessionID == "" || strings.HasPrefix(info.SessionID, "user:") ||
		strings.HasPrefix(info.SessionID, "geminicache:") {
		return nil
	}
	grant, _ := auth.Metadata["refresh_token"].(string)
	if grant == "" {
		grant = coreauth.AccessTokenSHA256(auth)
	}
	if grant == "" {
		return nil
	}
	scope := sha256.Sum256(
		fmt.Appendf(
			nil, "%q:%q:%q:%q:%d:%q:%q", caller, identity, info.SessionID,
			auth.ID, auth.Generation, grant, model,
		),
	)
	return &googleUltraReplay{executor: e, scope: scope, model: model}
}

func googleUltraUniqueFields(node gjson.Result, depth int) bool {
	if depth > 64 {
		return false
	}
	if !node.IsObject() && !node.IsArray() {
		return true
	}
	seen := make(map[string]bool)
	valid := true
	node.ForEach(
		func(key, value gjson.Result) bool {
			if key.Type == gjson.String {
				if seen[key.Str] {
					valid = false
					return false
				}
				seen[key.Str] = true
			}
			valid = googleUltraUniqueFields(value, depth+1)
			return valid
		},
	)
	return valid
}

// The complete ordered call group, including arguments, identifies a provider-signed step.
func (r *googleUltraReplay) group(calls []gjson.Result) *googleUltraThoughts {
	if len(calls) == 0 || len(calls) > 128 {
		return nil
	}
	h := sha256.New()
	h.Write(r.scope[:])
	seen := make(map[string]bool)
	for _, call := range calls {
		id, name := interactionToolID(call), call.Get("name").Str
		args := call.Get("arguments")
		if id == "" || seen[id] || strings.TrimSpace(name) == "" || !args.IsObject() || len(call.Raw) > 64<<10 ||
			!googleUltraUniqueFields(call, 0) {
			return nil
		}
		seen[id] = true
		decoder := json.NewDecoder(strings.NewReader(args.Raw))
		decoder.UseNumber()
		var values map[string]any
		if decoder.Decode(&values) != nil || json.NewEncoder(h).Encode([]any{id, name, values}) != nil {
			return nil
		}
	}
	key := [32]byte(h.Sum(nil))
	return r.executor.thoughts.GetOrAdd(key, func() *googleUltraThoughts { return new(googleUltraThoughts) })
}

func (r *googleUltraReplay) remember(response gjson.Result) {
	if r == nil || (response.Get("status").Str != "completed" && response.Get("status").Str != "requires_action") ||
		response.Get("steps.#").Int() > 256 {
		return
	}
	if actual := response.Get("model").Str; actual != "" && actual != r.model {
		return
	}
	steps := response.Get("steps").Array()
	for i := 0; i < len(steps); {
		if steps[i].Get("type").Str != "thought" {
			i++
			continue
		}
		var signed []string
		size := 0
		for i < len(steps) && steps[i].Get("type").Str == "thought" {
			step := steps[i]
			i++
			sig := step.Get("signature").Str
			if sig == "" {
				continue
			}
			size += len(step.Raw)
			if size > 64<<10 || signature.DetectProvider(sig) != signature.ProviderGemini ||
				signature.IsGeminiBypass(sig) || !strings.HasPrefix(sig, "E") {
				return
			}
			clean := map[string]any{"type": "thought", "signature": sig}
			if summary := step.Get("summary"); summary.IsArray() {
				clean["summary"] = json.RawMessage(summary.Raw)
			}
			encoded, err := json.Marshal(clean)
			if err != nil {
				return
			}
			signed = append(signed, string(encoded))
		}
		start := i
		for i < len(steps) && steps[i].Get("type").Str == "function_call" {
			i++
		}
		if len(signed) == 0 {
			continue
		}
		if group := r.group(steps[start:i]); group != nil {
			group.Lock()
			now := time.Now()
			if !now.Before(group.expires) {
				group.steps, group.expires = signed, now.Add(30*time.Minute)
			} else if !slices.Equal(group.steps, signed) {
				group.steps = nil
			}
			group.Unlock()
		}
	}
}

func (r *googleUltraReplay) restore(body []byte) ([]byte, error) {
	if r == nil || gjson.GetBytes(body, "previous_interaction_id").Exists() ||
		gjson.GetBytes(body, "input.#").Int() > 256 {
		return body, nil
	}
	items := gjson.GetBytes(body, "input").Array()
	counts := make(map[string]int)
	for _, item := range items {
		if item.Get("type").Str == "function_call" {
			counts[interactionToolID(item)]++
		}
	}
	var out []string
	inserted := 0
	for i, item := range items {
		if item.Get("type").Str == "function_call" && (i == 0 ||
			(items[i-1].Get("type").Str != "thought" && items[i-1].Get("type").Str != "function_call")) {
			end := i
			for end < len(items) && items[end].Get("type").Str == "function_call" {
				end++
			}
			calls := items[i:end]
			if !googleUltraMatchedResults(calls, items[end:], counts) {
				return body, nil
			}
			if group := r.group(calls); group != nil {
				group.Lock()
				if time.Now().Before(group.expires) {
					for _, signed := range group.steps {
						inserted += len(signed)
						out = append(out, signed)
					}
				}
				group.Unlock()
			}
		}
		out = append(out, item.Raw)
	}
	if inserted == 0 || inserted > 256<<10 {
		return body, nil
	}
	return sjson.SetRawBytes(body, "input", helps.JoinRawJSONStrings(out))
}

func googleUltraMatchedResults(calls, rest []gjson.Result, counts map[string]int) bool {
	if len(rest) < len(calls) {
		return false
	}
	pending := make(map[string]bool)
	for _, call := range calls {
		id := interactionToolID(call)
		if counts[id] != 1 || call.Get("signature").Exists() {
			return false
		}
		pending[id] = true
	}
	for _, result := range rest[:len(calls)] {
		id := result.Get("call_id").Str
		if result.Get("type").Str != "function_result" || !pending[id] || !googleUltraUniqueFields(result, 0) {
			return false
		}
		delete(pending, id)
	}
	return len(rest) == len(calls) || rest[len(calls)].Get("type").Str != "function_result"
}
