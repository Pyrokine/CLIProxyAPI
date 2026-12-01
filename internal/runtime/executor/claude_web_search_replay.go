package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type claudeWebSearchReplay struct {
	store   *cache.ClaudeSearchReplayCache
	scope   [sha256.Size]byte
	pending map[string]string
	bytes   int
}

func (e *ClaudeExecutor) prepareClaudeWebSearchReplay(
	ctx context.Context, auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request, opts cliproxyexecutor.Options, apiKey, baseURL string, body []byte,
) ([]byte, *claudeWebSearchReplay, error) {
	if !sourceFormatEqual(opts.SourceFormat, sdktranslator.FormatOpenAIResponse) || !isAnthropicUpstreamBase(baseURL) {
		return body, nil, nil
	}
	var state *claudeWebSearchReplay
	if e.webSearchResults != nil && e.cfg != nil && e.cfg.Client.Codex.WebSearchResultCache.Enabled {
		if binding, ok := claudeNativeReplayBindingForRequest(ctx, auth, req, opts, apiKey, baseURL); ok {
			var scope [2 * sha256.Size]byte
			copy(scope[:], binding.scope[:])
			copy(scope[sha256.Size:], binding.credential[:])
			state = &claudeWebSearchReplay{store: e.webSearchResults, scope: sha256.Sum256(scope[:])}
		}
	}
	body, err := state.restore(body)
	return body, state, err
}

func (state *claudeWebSearchReplay) restore(body []byte) ([]byte, error) {
	var missing bool
	for messageIndex, message := range gjson.GetBytes(body, "messages").Array() {
		content := message.Get("content")
		switch message.Get("role").String() {
		case "user":
			if !content.IsArray() {
				missing = false
			}
			for _, part := range content.Array() {
				if part.Get("type").String() != "tool_result" {
					missing = false
					break
				}
			}
		case "assistant":
			if !content.IsArray() {
				continue
			}
			parts := content.Array()
			for index, part := range parts {
				if part.Get("type").String() != "web_search_tool_result" {
					continue
				}
				result := part.Get("content")
				if result.IsObject() || result.IsArray() && len(result.Array()) > 0 {
					continue
				}
				if state != nil {
					if raw, ok := state.store.Result(state.scope, part.Get("tool_use_id").String()); ok {
						var err error
						body, err = sjson.SetRawBytes(
							body, fmt.Sprintf("messages.%d.content.%d.content", messageIndex, index), []byte(raw),
						)
						if err != nil {
							return nil, fmt.Errorf("restore Claude web search result: %w", err)
						}
						continue
					}
				}
				missing = true
			}
			if !missing {
				continue
			}
			for index, part := range parts {
				if part.Get("type").String() != "text" {
					continue
				}
				citations := part.Get("citations").Array()
				var kept []string
				for _, citation := range citations {
					if citation.Get("type").String() != "web_search_result_location" {
						kept = append(kept, citation.Raw)
					}
				}
				if len(kept) == len(citations) {
					continue
				}
				path := fmt.Sprintf("messages.%d.content.%d.citations", messageIndex, index)
				var err error
				if len(kept) == 0 {
					body, err = sjson.DeleteBytes(body, path)
				} else {
					body, err = sjson.SetRawBytes(body, path, rawJSONArray(kept))
				}
				if err != nil {
					return nil, fmt.Errorf("remove Claude web search citations without results: %w", err)
				}
			}
		}
	}
	return body, nil
}

func (state *claudeWebSearchReplay) observe(block gjson.Result) {
	if block.Get("type").String() != "web_search_tool_result" {
		return
	}
	id, content := block.Get("tool_use_id"), block.Get("content")
	if id.Type != gjson.String || id.String() == "" || len(id.String()) > 256 ||
		len(
			content.Raw,
		) > cache.MaxClaudeSearchReplayResultBytes ||
		!(content.IsObject() || content.IsArray() && len(content.Array()) > 0) ||
		state.bytes+len(content.Raw) > 1<<20 {
		return
	}
	if state.pending == nil {
		state.pending = make(map[string]string)
	}
	if _, already := state.pending[id.String()]; !already {
		state.pending[strings.Clone(id.String())] = strings.Clone(content.Raw)
		state.bytes += len(content.Raw)
	}
}

func (state *claudeWebSearchReplay) ObserveClaudeSSELine(line []byte) {
	if !bytes.HasPrefix(bytes.TrimSpace(line), []byte("data:")) {
		return
	}
	root := gjson.ParseBytes(jsonPayload(line))
	switch root.Get("type").String() {
	case "message_start":
		for _, block := range root.Get("message.content").Array() {
			state.observe(block)
		}
	case "content_block_start":
		state.observe(root.Get("content_block"))
	}
}

func (state *claudeWebSearchReplay) FinishClaudeStream(outcome claudeStreamOutcome) {
	if outcome == claudeStreamOutcomeComplete {
		for id, result := range state.pending {
			state.store.Remember(state.scope, id, result)
		}
	}
}

func (state *claudeWebSearchReplay) recordResponse(ctx context.Context, data []byte, streamed bool) {
	if state == nil || ctx.Err() != nil {
		return
	}
	if streamed {
		for line := range bytes.SplitSeq(data, []byte("\n")) {
			state.ObserveClaudeSSELine(line)
		}
	} else {
		message := gjson.ParseBytes(data)
		if message.Get("type").String() != "message" || message.Get("id").String() == "" ||
			message.Get("stop_reason").String() == "" || !message.Get("content").IsArray() || !gjson.ValidBytes(data) {
			return
		}
		for _, block := range message.Get("content").Array() {
			state.observe(block)
		}
	}
	state.FinishClaudeStream(claudeStreamOutcomeComplete)
}
