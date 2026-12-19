package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	copilotReplayCapacity     = 128
	copilotReplaySize         = 256 << 10
	copilotReplayTTL          = 20 * time.Minute
	copilotStoredItemCapacity = 128
)

type copilotReplayCache struct {
	mu      sync.Mutex
	entries map[[32]byte]copilotReplayTurn
}

type copilotReplayTurn struct {
	responseID          string
	started             time.Time
	prefix              [32]byte
	prefixLen           int
	visible             [32]byte
	visibleLen          int
	items               []json.RawMessage
	storedItems         []copilotStoredItem
	grokReasoning       map[string]json.RawMessage
	grokReasoningExpiry map[string]time.Time
	grokAmbiguous       map[string]bool
}

type copilotStoredItem struct {
	id        string
	expiresAt time.Time
}

func (t copilotReplayTurn) empty() bool {
	return t.responseID == "" && len(t.items) == 0 && len(t.storedItems) == 0 &&
		len(t.grokReasoning) == 0 && len(t.grokAmbiguous) == 0
}

func (p copilotPrepared) storesNativeResponse() bool {
	return p.upstream == translator.FormatOpenAIResponse && p.downstream == p.upstream &&
		gjson.GetBytes(p.body, "store").Type == gjson.True
}

func appendCopilotStoredItem(refs []copilotStoredItem, ref copilotStoredItem) []copilotStoredItem {
	if len(refs) >= copilotStoredItemCapacity || ref.id == "" || len(ref.id) > 256 ||
		slices.ContainsFunc(refs, func(saved copilotStoredItem) bool { return saved.id == ref.id }) {
		return refs
	}
	ref.id = strings.Clone(ref.id)
	return append(refs, ref)
}

func copilotReplayKey(
	ctx context.Context, auth *cliproxyauth.Auth, p copilotPrepared,
	from translator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
) [32]byte {
	caller := usage.APIKeyIdentityFromContext(ctx)
	if caller == "" {
		caller = metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	session := metadataString(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
	if session == "" {
		session = cliproxyauth.ExtractSessionID(opts.Headers, req.Payload, opts.Metadata)
	}
	if caller == "" || session == "" {
		return [32]byte{}
	}
	binding := p.route.Binding
	if binding == [32]byte{} {
		base, _ := auth.Metadata["base_url"].(string)
		binding = sha256.Sum256(fmt.Appendf(nil, "%q:%q:%q", auth.ID, base, cliproxyauth.AccessTokenSHA256(auth)))
	}
	return sha256.Sum256(
		fmt.Appendf(
			nil, "%x:%d:%q:%q:%q:%q:%q", binding, auth.Generation, p.route.ModelID, p.route.Endpoint, from, caller,
			session,
		),
	)
}

func (c *copilotReplayCache) load(key [32]byte) copilotReplayTurn {
	if key == [32]byte{} {
		return copilotReplayTurn{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if !time.Now().Before(entry.started.Add(copilotReplayTTL)) {
		delete(c.entries, key)
		return copilotReplayTurn{}
	}
	return entry
}

func (c *copilotReplayCache) save(key [32]byte, entry copilotReplayTurn) {
	now := time.Now()
	if key == [32]byte{} || entry.empty() || !now.Before(entry.started.Add(copilotReplayTTL)) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.entries[key]
	if current.started.After(entry.started) {
		return
	}
	if len(current.storedItems) > 0 {
		refs := slices.Clone(entry.storedItems)
		for _, ref := range current.storedItems {
			if len(refs) == copilotStoredItemCapacity {
				break
			}
			if now.Before(ref.expiresAt) {
				refs = appendCopilotStoredItem(refs, ref)
			}
		}
		entry.storedItems = refs
	}
	if len(current.grokReasoning) > 0 || len(current.grokAmbiguous) > 0 {
		if entry.grokReasoning == nil {
			entry.grokReasoning = make(map[string]json.RawMessage)
		}
		if entry.grokReasoningExpiry == nil {
			entry.grokReasoningExpiry = make(map[string]time.Time)
		}
		if entry.grokAmbiguous == nil {
			entry.grokAmbiguous = make(map[string]bool)
		}
		budget := copilotReplaySize
		for cipher, item := range entry.grokReasoning {
			budget -= len(cipher) + len(item)
		}
		for cipher, expires := range current.grokReasoningExpiry {
			if !now.Before(expires) {
				continue
			}
			prior := current.grokReasoning[cipher]
			if next, exists := entry.grokReasoning[cipher]; exists {
				if current.grokAmbiguous[cipher] || !bytes.Equal(next, prior) {
					delete(entry.grokReasoning, cipher)
					entry.grokAmbiguous[cipher] = true
				}
				entry.grokReasoningExpiry[cipher] = expires
				continue
			}
			if len(entry.grokReasoning)+len(entry.grokAmbiguous) >= copilotStoredItemCapacity ||
				len(cipher)+len(prior) > budget {
				continue
			}
			if current.grokAmbiguous[cipher] {
				entry.grokAmbiguous[cipher] = true
			} else {
				entry.grokReasoning[cipher] = prior
			}
			entry.grokReasoningExpiry[cipher] = expires
			budget -= len(cipher) + len(prior)
		}
	}
	if c.entries == nil {
		c.entries = make(map[[32]byte]copilotReplayTurn)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= copilotReplayCapacity {
		var oldest [32]byte
		oldestAt := entry.started
		for candidate, stored := range c.entries {
			if !stored.started.After(oldestAt) {
				oldest, oldestAt = candidate, stored.started
			}
		}
		if oldest == [32]byte{} {
			return
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = entry
}

func copilotConversationField(format translator.Format) string {
	if format == translator.FormatOpenAIResponse {
		return "input"
	}
	return "messages"
}

func copilotVisibleItems(items []gjson.Result, format translator.Format) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		body := []byte(item.Raw)
		var err error
		switch format {
		case translator.FormatOpenAIResponse:
			if item.Get("type").String() == "reasoning" {
				continue
			}
		case translator.FormatClaude:
			if item.Get("role").String() == "assistant" {
				body, err = copilotRewriteArray(
					body, "content", func(part gjson.Result) bool {
						return part.Get("type").String() != "thinking" &&
							part.Get("type").String() != "redacted_thinking"
					},
				)
				for i, part := range gjson.GetBytes(body, "content").Array() {
					if err != nil {
						break
					}
					if part.Get("type").String() != "tool_use" {
						continue
					}
					prefix := "content." + strconv.Itoa(i) + "."
					for _, path := range []string{
						"signature", "thoughtSignature", "thought_signature", "extra_content.google.thought_signature",
					} {
						if part.Get(path).Exists() {
							body, err = sjson.DeleteBytes(body, prefix+path)
							if err != nil {
								break
							}
						}
					}
				}
			}
		case translator.FormatOpenAI:
			for _, path := range []string{"reasoning_content", "reasoning", "reasoning_text", "reasoning_details"} {
				if gjson.GetBytes(body, path).Exists() {
					body, err = sjson.DeleteBytes(body, path)
					if err != nil {
						break
					}
				}
			}
		}
		if err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(body))
	}
	return out, nil
}

func stripCopilotPrivate(body []byte, format translator.Format) ([]byte, error) {
	field := copilotConversationField(format)
	array := gjson.GetBytes(body, field)
	if !array.IsArray() {
		return body, nil
	}
	items := array.Array()
	visible, err := copilotVisibleItems(items, format)
	if err != nil {
		return nil, err
	}
	if slices.EqualFunc(
		items, visible, func(before gjson.Result, after json.RawMessage) bool {
			return before.Raw == string(after)
		},
	) {
		return body, nil
	}
	return sjson.SetBytes(body, field, visible)
}

func copilotCanonicalDigest(items []json.RawMessage, format translator.Format) [32]byte {
	if len(items) == 0 {
		return sha256.Sum256(nil)
	}
	normalized := make([]any, 0, len(items))
	for _, raw := range items {
		var item any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(&item) != nil {
			return [32]byte{}
		}
		if obj, ok := item.(map[string]any); ok {
			if format == translator.FormatOpenAIResponse {
				delete(obj, "status")
				if kind, _ := obj["type"].(string); kind == "message" || kind == "function_call" ||
					kind == "custom_tool_call" {
					delete(obj, "id")
				}
			}
			if format == translator.FormatOpenAI && obj["role"] == "assistant" {
				for field, value := range obj {
					if value == nil || value == "" {
						delete(obj, field)
					}
				}
			}
		}
		normalized = append(normalized, item)
	}
	data, err := json.Marshal(normalized)
	if err != nil {
		return [32]byte{}
	}
	return sha256.Sum256(data)
}

func copilotReplayPrefix(body []byte, format translator.Format, items []json.RawMessage) [32]byte {
	prefix := copilotCanonicalDigest(items, format)
	if prefix == [32]byte{} {
		return prefix
	}
	system, instructions := gjson.GetBytes(body, "system").Raw, gjson.GetBytes(body, "instructions").Raw
	return sha256.Sum256(fmt.Appendf(nil, "%x:%q:%q", prefix, system, instructions))
}

func copilotItemReference(item gjson.Result) bool {
	return item.Get("type").Str == "item_reference"
}

func copilotUniqueContinuationFields(object gjson.Result, fields ...string) bool {
	seen := make(map[string]bool, len(fields))
	unique := true
	object.ForEach(
		func(key, _ gjson.Result) bool {
			if field := strings.ToLower(key.Str); slices.Contains(fields, field) {
				unique = key.Str == field && !seen[field]
				seen[field] = true
			}
			return unique
		},
	)
	return unique
}

func copilotValidateContinuation(body []byte, format translator.Format, turn copilotReplayTurn) error {
	if format != translator.FormatOpenAIResponse {
		return nil
	}
	root := gjson.ParseBytes(body)
	if !copilotUniqueContinuationFields(
		root,
		"model",
		"input",
		"stream",
		"store",
		"previous_response_id",
		"conversation",
	) {
		return copilotRequestError(http.StatusBadRequest, "copilot: ambiguous Responses request fields")
	}
	if value := root.Get("conversation"); value.Exists() && value.Type != gjson.Null {
		return copilotRequestError(
			http.StatusBadRequest, "copilot: resend the full conversation instead of a conversation reference",
		)
	}
	if previous := root.Get("previous_response_id"); previous.Exists() && previous.Type != gjson.Null &&
		(previous.Type != gjson.String || previous.Str == "" || previous.Str != turn.responseID) {
		return copilotRequestError(
			http.StatusBadRequest,
			"copilot: previous response is unavailable for this account and session; resend the full conversation",
		)
	}
	now := time.Now()
	for _, item := range root.Get("input").Array() {
		if item.IsObject() && !copilotUniqueContinuationFields(item, "type", "id") {
			return copilotRequestError(http.StatusBadRequest, "copilot: ambiguous Responses input item fields")
		}
		if !copilotItemReference(item) {
			continue
		}
		id := item.Get("id").Str
		if !slices.ContainsFunc(
			turn.storedItems, func(ref copilotStoredItem) bool {
				return id == ref.id && now.Before(ref.expiresAt)
			},
		) {
			return copilotRequestError(
				http.StatusBadRequest,
				"copilot: stored item is unavailable for this account and session; resend the full conversation",
			)
		}
	}
	return nil
}

func restoreCopilotReplay(body []byte, format translator.Format, turn copilotReplayTurn) ([]byte, error) {
	if len(turn.items) == 0 || turn.visibleLen == 0 {
		return body, nil
	}
	field := copilotConversationField(format)
	items, err := copilotVisibleItems(gjson.GetBytes(body, field).Array(), format)
	if err != nil {
		return nil, err
	}
	start, end := turn.prefixLen, turn.prefixLen+turn.visibleLen
	if end >= len(items) || copilotReplayPrefix(body, format, items[:start]) != turn.prefix ||
		copilotCanonicalDigest(items[start:end], format) != turn.visible {
		return body, nil
	}
	return sjson.SetBytes(body, field, slices.Replace(items, start, end, turn.items...))
}

func buildCopilotReplayTurn(p copilotPrepared, response []byte) copilotReplayTurn {
	turn := copilotReplayTurn{started: p.started}
	if len(response) == 0 || len(response) > copilotReplaySize || p.replayKey == [32]byte{} {
		return turn
	}
	root := gjson.ParseBytes(response)
	if p.route.Grok {
		turn.grokReasoning, turn.grokAmbiguous = copilotGrokReasoningEntries(p.grok, response)
		turn.grokReasoningExpiry = make(map[string]time.Time, len(turn.grokReasoning)+len(turn.grokAmbiguous))
		for cipher := range turn.grokAmbiguous {
			turn.grokReasoningExpiry[cipher] = p.started.Add(copilotReplayTTL)
		}
		for cipher := range turn.grokReasoning {
			turn.grokReasoningExpiry[cipher] = p.started.Add(copilotReplayTTL)
		}
	}
	var assistant []gjson.Result
	switch p.upstream {
	case translator.FormatOpenAIResponse:
		assistant = root.Get("output").Array()
		if p.storesNativeResponse() {
			if id := root.Get("id").Str; len(id) <= 256 {
				turn.responseID = strings.Clone(id)
			}
			expiresAt := p.started.Add(copilotReplayTTL)
			for _, item := range assistant {
				if len(turn.storedItems) == copilotStoredItemCapacity {
					break
				}
				turn.storedItems = appendCopilotStoredItem(
					turn.storedItems,
					copilotStoredItem{item.Get("id").Str, expiresAt},
				)
			}
		}
	case translator.FormatClaude:
		if content := root.Get("content"); content.IsArray() {
			message := append([]byte(`{"role":"assistant","content":`), []byte(content.Raw)...)
			message = append(message, '}')
			assistant = []gjson.Result{gjson.ParseBytes(message)}
		}
	case translator.FormatOpenAI:
		if msg := root.Get("choices.0.message"); msg.IsObject() && len(root.Get("choices").Array()) == 1 {
			assistant = []gjson.Result{msg}
		}
	}
	visible, err := copilotVisibleItems(assistant, p.upstream)
	if err != nil || len(visible) == 0 {
		return turn
	}
	input, err := copilotVisibleItems(
		gjson.GetBytes(
			p.conversationBody(), copilotConversationField(p.upstream),
		).Array(), p.upstream,
	)
	if err != nil {
		return turn
	}
	for i, item := range assistant {
		switch p.upstream {
		case translator.FormatClaude:
			payload := []byte(`{"messages":[` + item.Raw + `]}`)
			safe, _ := signature.SanitizeClaudeMessagesForClaudeUpstream(payload, p.route.ModelID)
			assistant[i] = gjson.GetBytes(safe, "messages.0")
		case translator.FormatOpenAIResponse:
			if item.Get("type").String() != "reasoning" {
				break
			}
			value := item.Get("encrypted_content")
			_, gptError := signature.InspectGPTReasoningSignature(value.String())
			_, grokError := signature.InspectGrokEncryptedContent(value.String())
			if value.Type != gjson.String || gptError != nil && (!strings.HasPrefix(
				p.route.ModelID, "grok-",
			) || grokError != nil) {
				assistant[i] = gjson.Result{}
			}
		}
		if item := assistant[i]; item.IsObject() {
			turn.items = append(turn.items, json.RawMessage(item.Raw))
		}
	}
	if slices.EqualFunc(
		turn.items, visible, func(left, right json.RawMessage) bool { return bytes.Equal(left, right) },
	) {
		turn.items = nil
		return turn
	}
	turn.prefix, turn.prefixLen = copilotReplayPrefix(p.conversationBody(), p.upstream, input), len(input)
	turn.visible, turn.visibleLen = copilotCanonicalDigest(visible, p.upstream), len(visible)
	return turn
}
