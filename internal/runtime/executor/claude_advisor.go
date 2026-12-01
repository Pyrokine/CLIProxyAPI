package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func isClaudeAdvisorTool(tool gjson.Result) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(tool.Get("type").String())), "advisor_")
}

func normalizeClaudeAdvisorToolModels(body []byte) ([]byte, error) {
	for index, tool := range gjson.GetBytes(body, "tools").Array() {
		if !isClaudeAdvisorTool(tool) {
			continue
		}
		model := tool.Get("model")
		if model.Type != gjson.String {
			continue
		}
		parsed := thinking.ParseSuffix(strings.TrimSpace(model.String()))
		if !parsed.HasSuffix || parsed.ModelName == "" {
			continue
		}
		updated, err := sjson.SetBytes(body, "tools."+strconv.Itoa(index)+".model", parsed.ModelName)
		if err != nil {
			return nil, fmt.Errorf("normalize Claude Advisor model: %w", err)
		}
		body = updated
	}
	return body, nil
}

type claudeNativeReplayBinding struct {
	scope      [sha256.Size]byte
	credential [sha256.Size]byte
}

type claudeAdvisorRequestState struct {
	claudeNativeReplayBinding
	pending map[string]struct{}
}

func prepareClaudeAdvisorRequest(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options, apiKey, baseURL string, body []byte, remember bool,
) ([]byte, *claudeAdvisorRequestState, error) {
	if claudeBodyHasAdvisorTool(body) {
		var err error
		body, err = normalizeClaudeAdvisorToolModels(body)
		if err != nil {
			return nil, nil, err
		}
	} else if !claudeHistoryHasAdvisorCallOrResult(body) {
		return body, nil, nil
	}
	state := newClaudeAdvisorRequestState(ctx, auth, req, opts, apiKey, baseURL)
	body, err := state.filter(body, remember)
	return body, state, err
}

func newClaudeAdvisorRequestState(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options, apiKey, baseURL string,
) *claudeAdvisorRequestState {
	binding, ok := claudeNativeReplayBindingForRequest(ctx, auth, req, opts, apiKey, baseURL)
	if !ok {
		return nil
	}
	return &claudeAdvisorRequestState{claudeNativeReplayBinding: binding}
}

func claudeNativeReplayBindingForRequest(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options, apiKey, baseURL string,
) (claudeNativeReplayBinding, bool) {
	if auth == nil || apiKey == "" || !strings.EqualFold(auth.Provider, "claude") || !isAnthropicUpstreamBase(baseURL) {
		return claudeNativeReplayBinding{}, false
	}
	caller := usage.APIKeyIdentityFromContext(ctx)
	if caller == "" {
		caller = metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	if caller == "" {
		return claudeNativeReplayBinding{}, false
	}
	req.Payload = originalRequestPayload(req, opts)
	session := codexReasoningReplaySessionKey(ctx, opts.SourceFormat, req, opts, req.Payload)
	if session == "" || strings.HasPrefix(session, "prompt-cache:") {
		return claudeNativeReplayBinding{}, false
	}
	return claudeNativeReplayBinding{
		scope: sha256.Sum256(fmt.Appendf(nil, "%q/%q", caller, session)),
		credential: sha256.Sum256(
			fmt.Appendf(
				nil, "%q/%d/%q/%q", auth.ID, auth.Generation,
				strings.TrimRight(baseURL, "/"), apiKey,
			),
		),
	}, true
}

func claudeAdvisorBlock(block gjson.Result) (id string, advisor bool) {
	switch block.Get("type").String() {
	case "server_tool_use":
		if block.Get("name").String() == "advisor" {
			return block.Get("id").String(), true
		}
	case "advisor_tool_result", "advisor_redacted_result":
		return block.Get("tool_use_id").String(), true
	case "tool_result":
		inner := block.Get("content")
		if inner.Get("type").String() == "advisor_redacted_result" {
			return block.Get("tool_use_id").String(), true
		}
		if inner.IsArray() {
			for _, item := range inner.Array() {
				if item.Get("type").String() == "advisor_redacted_result" {
					return block.Get("tool_use_id").String(), true
				}
			}
		}
	}
	return "", false
}

func (state *claudeAdvisorRequestState) keepBlock(
	block gjson.Result,
	ordinary map[string]struct{},
	remember bool,
) (string, error) {
	id, advisor := claudeAdvisorBlock(block)
	if !advisor || id == "" || len(id) > 256 {
		return block.Raw, nil
	}
	owner, known := cache.ClaudeAdvisorOwner(state.scope, id)
	if !known || owner == state.credential {
		if !known && remember {
			state.add(id)
		}
		return block.Raw, nil
	}
	if _, shared := ordinary[id]; !shared || block.Get("type").String() != "tool_result" {
		return "", nil
	}
	// A regular call with the same ID still needs its own result.
	var parts []string
	if inner := block.Get("content"); inner.IsArray() {
		for _, part := range inner.Array() {
			if part.Get("type").String() != "advisor_redacted_result" {
				parts = append(parts, part.Raw)
			}
		}
	}
	content := []byte(`""`)
	if len(parts) != 0 {
		content = rawJSONArray(parts)
	}
	return sjson.SetRaw(block.Raw, "content", string(content))
}

func (state *claudeAdvisorRequestState) filter(body []byte, remember bool) ([]byte, error) {
	if state == nil || !claudeHistoryHasAdvisorCallOrResult(body) {
		return body, nil
	}
	messages := gjson.GetBytes(body, "messages").Array()
	ordinary := make(map[string]struct{})
	for _, message := range messages {
		for _, block := range message.Get("content").Array() {
			if block.Get("type").String() == "tool_use" {
				ordinary[block.Get("id").String()] = struct{}{}
			}
		}
	}
	kept := make([]string, 0, len(messages))
	changed := false
	for _, message := range messages {
		content := message.Get("content")
		if content.IsArray() {
			items := content.Array()
			parts := make([]string, 0, len(items))
			updated := false
			for _, item := range items {
				raw, err := state.keepBlock(item, ordinary, remember)
				if err != nil {
					return nil, fmt.Errorf("filter Claude Advisor result: %w", err)
				}
				updated = updated || raw != item.Raw
				if raw != "" {
					parts = append(parts, raw)
				}
			}
			if updated {
				changed = true
				if len(parts) > 0 {
					raw, err := sjson.SetRaw(message.Raw, "content", string(rawJSONArray(parts)))
					if err != nil {
						return nil, fmt.Errorf("filter Claude Advisor message: %w", err)
					}
					kept = append(kept, raw)
				}
				continue
			}
		} else if content.IsObject() {
			raw, err := state.keepBlock(content, ordinary, remember)
			if err != nil {
				return nil, fmt.Errorf("filter Claude Advisor result: %w", err)
			}
			if raw != content.Raw {
				changed = true
				if raw != "" {
					messageRaw, err := sjson.SetRaw(message.Raw, "content", raw)
					if err != nil {
						return nil, fmt.Errorf("filter Claude Advisor message: %w", err)
					}
					kept = append(kept, messageRaw)
				}
				continue
			}
		}
		kept = append(kept, message.Raw)
	}
	if !changed {
		return body, nil
	}
	updated, err := sjson.SetRawBytes(body, "messages", rawJSONArray(kept))
	if err != nil {
		return nil, fmt.Errorf("filter Claude Advisor history: %w", err)
	}
	return updated, nil
}

func (state *claudeAdvisorRequestState) add(id string) {
	if id == "" || len(id) > 256 || len(state.pending) >= 4096 {
		return
	}
	if state.pending == nil {
		state.pending = make(map[string]struct{})
	}
	state.pending[strings.Clone(id)] = struct{}{}
}

func (state *claudeAdvisorRequestState) observeContent(content gjson.Result) {
	for _, block := range content.Array() {
		if id, advisor := claudeAdvisorBlock(block); advisor {
			state.add(id)
		}
	}
}

func (state *claudeAdvisorRequestState) ObserveClaudeSSELine(line []byte) {
	if state == nil || !bytes.HasPrefix(bytes.TrimSpace(line), []byte("data:")) {
		return
	}
	root := gjson.ParseBytes(jsonPayload(line))
	switch root.Get("type").String() {
	case "message_start":
		state.observeContent(root.Get("message.content"))
	case "content_block_start":
		if id, advisor := claudeAdvisorBlock(root.Get("content_block")); advisor {
			state.add(id)
		}
	}
}

func (state *claudeAdvisorRequestState) FinishClaudeStream(outcome claudeStreamOutcome) {
	if state == nil || outcome != claudeStreamOutcomeComplete {
		return
	}
	for id := range state.pending {
		cache.RememberClaudeAdvisorOwner(state.scope, id, state.credential)
	}
}

func (state *claudeAdvisorRequestState) recordResponse(ctx context.Context, data []byte, streamed bool) {
	if state == nil || ctx.Err() != nil {
		return
	}
	if streamed {
		for line := range bytes.SplitSeq(data, []byte("\n")) {
			state.ObserveClaudeSSELine(line)
		}
	} else {
		content := completeClaudeResponseContent(data)
		if !content.Exists() {
			return
		}
		state.observeContent(content)
	}
	state.FinishClaudeStream(claudeStreamOutcomeComplete)
}

func completeClaudeResponseContent(data []byte) gjson.Result {
	message := gjson.ParseBytes(data)
	content := message.Get("content")
	if message.Get("type").String() != "message" || message.Get("id").String() == "" ||
		message.Get("stop_reason").String() == "" || !content.IsArray() || !gjson.ValidBytes(data) {
		return gjson.Result{}
	}
	return content
}
