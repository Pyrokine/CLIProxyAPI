package openai

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
)

const (
	websocketToolOutputCacheMaxPerSession = 256
	websocketToolOutputCacheTTL           = 30 * time.Minute
)

var defaultWebsocketToolOutputCache = newWebsocketToolOutputCache(0, websocketToolOutputCacheMaxPerSession)
var defaultWebsocketToolCallCache = newWebsocketToolOutputCache(0, websocketToolOutputCacheMaxPerSession)
var defaultWebsocketToolSessionRefs = newWebsocketToolSessionRefCounter()
var defaultWebsocketToolCacheTransactionMu sync.RWMutex

type websocketToolOutputCache struct {
	mu            sync.Mutex
	ttl           time.Duration
	maxPerSession int
	sessions      map[string]*websocketToolOutputSession
}

type websocketToolOutputSession struct {
	lastSeen time.Time
	outputs  map[string]json.RawMessage
	order    []string
}

type responsesWebsocketToolCacheTurn struct {
	sessionKey  string
	outputs     map[string]json.RawMessage
	outputOrder []string
	calls       map[string]json.RawMessage
	callOrder   []string
}

func newWebsocketToolOutputCache(ttl time.Duration, maxPerSession int) *websocketToolOutputCache {
	if ttl < 0 {
		ttl = websocketToolOutputCacheTTL
	}
	if maxPerSession <= 0 {
		maxPerSession = websocketToolOutputCacheMaxPerSession
	}
	return &websocketToolOutputCache{
		ttl:           ttl,
		maxPerSession: maxPerSession,
		sessions:      make(map[string]*websocketToolOutputSession),
	}
}

func (c *websocketToolOutputCache) record(sessionKey string, callID string, item json.RawMessage) {
	sessionKey = strings.TrimSpace(sessionKey)
	callID = strings.Clone(strings.TrimSpace(callID))
	if sessionKey == "" || callID == "" || c == nil {
		return
	}

	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	c.cleanupLocked(now)

	session, ok := c.sessions[sessionKey]
	if !ok || session == nil {
		session = &websocketToolOutputSession{
			lastSeen: now,
			outputs:  make(map[string]json.RawMessage),
		}
		c.sessions[sessionKey] = session
	}
	session.lastSeen = now

	if _, exists := session.outputs[callID]; !exists {
		session.order = append(session.order, callID)
	}
	session.outputs[callID] = append(json.RawMessage(nil), item...)

	for len(session.order) > c.maxPerSession {
		evict := session.order[0]
		session.order[0] = ""
		session.order = session.order[1:]
		delete(session.outputs, evict)
	}
}

func (c *websocketToolOutputCache) get(sessionKey string, callID string) (json.RawMessage, bool) {
	sessionKey = strings.TrimSpace(sessionKey)
	callID = strings.TrimSpace(callID)
	if sessionKey == "" || callID == "" || c == nil {
		return nil, false
	}

	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	c.cleanupLocked(now)

	session, ok := c.sessions[sessionKey]
	if !ok || session == nil {
		return nil, false
	}
	session.lastSeen = now
	item, ok := session.outputs[callID]
	if !ok || len(item) == 0 {
		return nil, false
	}
	return append(json.RawMessage(nil), item...), true
}

func (c *websocketToolOutputCache) cleanupLocked(now time.Time) {
	if c == nil || c.ttl <= 0 {
		return
	}

	for key, session := range c.sessions {
		if session == nil {
			delete(c.sessions, key)
			continue
		}
		if now.Sub(session.lastSeen) > c.ttl {
			delete(c.sessions, key)
		}
	}
}

func (c *websocketToolOutputCache) deleteSession(sessionKey string) {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" || c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.sessions, sessionKey)
}

func websocketDownstreamSessionKey(req *http.Request) string {
	if req == nil {
		return ""
	}
	if requestID := strings.TrimSpace(req.Header.Get("X-Client-Request-Id")); requestID != "" {
		return requestID
	}
	if raw := strings.TrimSpace(req.Header.Get("X-Codex-Turn-Metadata")); raw != "" {
		if sessionID := strings.TrimSpace(gjson.Get(raw, "session_id").String()); sessionID != "" {
			return sessionID
		}
	}
	if sessionID := strings.TrimSpace(req.Header.Get("Session-Id")); sessionID != "" {
		return sessionID
	}
	if sessionID := strings.TrimSpace(req.Header.Get("Session_id")); sessionID != "" {
		return sessionID
	}
	return ""
}

type websocketToolSessionRefCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func newWebsocketToolSessionRefCounter() *websocketToolSessionRefCounter {
	return &websocketToolSessionRefCounter{counts: make(map[string]int)}
}

func (c *websocketToolSessionRefCounter) acquire(sessionKey string) {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" || c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.counts[sessionKey]++
}

func (c *websocketToolSessionRefCounter) release(sessionKey string) bool {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" || c == nil {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	count := c.counts[sessionKey]
	if count <= 1 {
		delete(c.counts, sessionKey)
		return true
	}
	c.counts[sessionKey] = count - 1
	return false
}

func retainResponsesWebsocketToolCaches(sessionKey string) {
	defaultWebsocketToolCacheTransactionMu.Lock()
	defer defaultWebsocketToolCacheTransactionMu.Unlock()
	if defaultWebsocketToolSessionRefs == nil {
		return
	}
	defaultWebsocketToolSessionRefs.acquire(sessionKey)
}

func releaseResponsesWebsocketToolCaches(sessionKey string) {
	defaultWebsocketToolCacheTransactionMu.Lock()
	defer defaultWebsocketToolCacheTransactionMu.Unlock()
	if defaultWebsocketToolSessionRefs == nil {
		return
	}
	if !defaultWebsocketToolSessionRefs.release(sessionKey) {
		return
	}

	if defaultWebsocketToolOutputCache != nil {
		defaultWebsocketToolOutputCache.deleteSession(sessionKey)
	}
	if defaultWebsocketToolCallCache != nil {
		defaultWebsocketToolCallCache.deleteSession(sessionKey)
	}
}

func newResponsesWebsocketToolCacheTurn(sessionKey string) *responsesWebsocketToolCacheTurn {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" {
		return nil
	}
	return &responsesWebsocketToolCacheTurn{
		sessionKey: sessionKey,
		outputs:    make(map[string]json.RawMessage),
		calls:      make(map[string]json.RawMessage),
	}
}

func (t *responsesWebsocketToolCacheTurn) recordRequest(payload []byte) {
	if t == nil || len(payload) == 0 {
		return
	}
	input := gjson.GetBytes(payload, "input")
	if !input.Exists() || !input.IsArray() {
		return
	}
	for _, item := range input.Array() {
		t.recordItem(item, false)
	}
}

func (t *responsesWebsocketToolCacheTurn) recordResponse(payload []byte) {
	if t == nil || len(payload) == 0 {
		return
	}
	switch strings.TrimSpace(gjson.GetBytes(payload, "type").String()) {
	case "response.completed", "response.done":
		output := gjson.GetBytes(payload, "response.output")
		if !output.Exists() || !output.IsArray() {
			return
		}
		for _, item := range output.Array() {
			if isCompleteResponsesWebsocketToolCall(item) {
				t.recordItem(item, true)
			}
		}
	case "response.output_item.added", "response.output_item.done":
		item := gjson.GetBytes(payload, "item")
		if isCompleteResponsesWebsocketToolCall(item) {
			t.recordItem(item, true)
		}
	}
}

func isCompleteResponsesWebsocketToolCall(item gjson.Result) bool {
	if !item.Exists() || !item.IsObject() {
		return false
	}
	callID := item.Get("call_id")
	name := item.Get("name")
	if callID.Type != gjson.String || strings.TrimSpace(callID.String()) == "" ||
		name.Type != gjson.String || strings.TrimSpace(name.String()) == "" {
		return false
	}

	switch strings.TrimSpace(item.Get("type").String()) {
	case "function_call":
		arguments := item.Get("arguments")
		return arguments.Exists() && arguments.Type == gjson.String
	case "custom_tool_call":
		input := item.Get("input")
		return input.Exists() && input.Type == gjson.String
	default:
		return false
	}
}

func (t *responsesWebsocketToolCacheTurn) recordItem(item gjson.Result, fromUpstream bool) {
	if t == nil || !item.Exists() {
		return
	}
	raw := item.Raw
	if fromUpstream {
		raw = sanitizeResponsesReplayOutput(raw)
	}
	parsed, errParse := parseResponsesWebsocketInputItem(json.RawMessage(raw))
	if errParse != nil {
		return
	}
	t.recordInputItem(parsed)
}

func (t *responsesWebsocketToolCacheTurn) recordInputItem(item responsesWebsocketInputItem) {
	if t == nil || item.callID == "" || len(item.raw) == 0 {
		return
	}
	raw := append(json.RawMessage(nil), item.raw...)
	switch {
	case isResponsesToolCallOutputType(item.itemType):
		if _, exists := t.outputs[item.callID]; !exists {
			t.outputOrder = append(t.outputOrder, item.callID)
		}
		t.outputs[item.callID] = raw
	case isResponsesToolCallType(item.itemType):
		if _, exists := t.calls[item.callID]; !exists {
			t.callOrder = append(t.callOrder, item.callID)
		}
		t.calls[item.callID] = raw
	}
}

func (t *responsesWebsocketToolCacheTurn) commit() {
	if t == nil || t.sessionKey == "" {
		return
	}
	defaultWebsocketToolCacheTransactionMu.Lock()
	defer defaultWebsocketToolCacheTransactionMu.Unlock()
	if defaultWebsocketToolOutputCache != nil {
		for _, callID := range t.outputOrder {
			defaultWebsocketToolOutputCache.record(t.sessionKey, callID, t.outputs[callID])
		}
	}
	if defaultWebsocketToolCallCache != nil {
		for _, callID := range t.callOrder {
			defaultWebsocketToolCallCache.record(t.sessionKey, callID, t.calls[callID])
		}
	}
}

func repairResponsesWebsocketToolCallsWithoutRecording(sessionKey string, payload []byte) []byte {
	defaultWebsocketToolCacheTransactionMu.RLock()
	defer defaultWebsocketToolCacheTransactionMu.RUnlock()
	return repairResponsesWebsocketToolCallsWithCachesMode(
		defaultWebsocketToolOutputCache, defaultWebsocketToolCallCache, sessionKey, payload, false, nil,
	)
}

func prepareResponsesWebsocketFallbackTurn(
	sessionKey string,
	payload []byte,
) ([]byte, *responsesWebsocketToolCacheTurn) {
	turn := newResponsesWebsocketToolCacheTurn(sessionKey)
	defaultWebsocketToolCacheTransactionMu.RLock()
	defer defaultWebsocketToolCacheTransactionMu.RUnlock()
	payload = repairResponsesWebsocketToolCallsWithCachesMode(
		defaultWebsocketToolOutputCache,
		defaultWebsocketToolCallCache,
		sessionKey,
		payload,
		false,
		turn,
	)
	return payload, turn
}

func repairResponsesWebsocketToolCallsWithCache(
	cache *websocketToolOutputCache,
	sessionKey string,
	payload []byte,
) []byte {
	return repairResponsesWebsocketToolCallsWithCaches(cache, nil, sessionKey, payload)
}

func repairResponsesWebsocketToolCallsWithCaches(
	outputCache, callCache *websocketToolOutputCache,
	sessionKey string,
	payload []byte,
) []byte {
	return repairResponsesWebsocketToolCallsWithCachesMode(
		outputCache, callCache, sessionKey, payload, true, nil,
	)
}

func repairResponsesWebsocketToolCallsWithCachesMode(
	outputCache, callCache *websocketToolOutputCache,
	sessionKey string,
	payload []byte,
	record bool,
	turn *responsesWebsocketToolCacheTurn,
) []byte {
	if len(payload) == 0 {
		return payload
	}

	input, previousResponseID, ok := parseResponsesWebsocketRepairRequest(payload)
	if !ok {
		return payload
	}
	items, rawItems, ok := parseResponsesWebsocketInputItemsNoCopy(payload, input)
	if !ok {
		return payload
	}

	sessionKey = strings.TrimSpace(sessionKey)
	repairEnabled := sessionKey != "" && outputCache != nil
	updatedItems, errRepair := repairResponsesToolCallItems(
		outputCache,
		callCache,
		sessionKey,
		items,
		repairEnabled && responsesWebsocketMetadataString(previousResponseID) != "",
		record && repairEnabled,
		turn,
		repairEnabled,
	)
	if errRepair != nil || responsesWebsocketInputItemsEqualRaw(updatedItems, rawItems) {
		return payload
	}

	updatedRaw, errMarshal := marshalResponsesWebsocketInputItems(updatedItems)
	if errMarshal != nil {
		return payload
	}
	updated, ok := replaceResponsesWebsocketRawResult(payload, input, []byte(updatedRaw))
	if !ok {
		return payload
	}
	return updated
}

func parseResponsesWebsocketRepairRequest(payload []byte) (gjson.Result, json.RawMessage, bool) {
	if !json.Valid(payload) {
		return gjson.Result{}, nil, false
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.IsObject() {
		return gjson.Result{}, nil, false
	}

	var input gjson.Result
	var previousResponseID json.RawMessage
	inputFound := false
	valid := true
	root.ForEach(
		func(key, value gjson.Result) bool {
			switch {
			case strings.EqualFold(key.String(), "input"):
				if !value.IsArray() && strings.TrimSpace(value.Raw) != "null" {
					valid = false
					return false
				}
				input = value
				inputFound = true
			case strings.EqualFold(key.String(), "previous_response_id"):
				var ok bool
				previousResponseID, ok = responsesWebsocketRawMessageForResult(payload, value)
				if !ok {
					valid = false
					return false
				}
			}
			return true
		},
	)
	if !valid || !inputFound || !input.IsArray() {
		return gjson.Result{}, nil, false
	}
	return input, previousResponseID, true
}

func replaceResponsesWebsocketRawResult(
	payload []byte,
	result gjson.Result,
	replacement []byte,
) ([]byte, bool) {
	if result.Index < 0 || result.Index > len(payload) || len(result.Raw) > len(payload)-result.Index {
		return nil, false
	}
	updated := make([]byte, 0, len(payload)-len(result.Raw)+len(replacement))
	updated = append(updated, payload[:result.Index]...)
	updated = append(updated, replacement...)
	updated = append(updated, payload[result.Index+len(result.Raw):]...)
	return updated, true
}

func parseResponsesWebsocketInputItemsNoCopy(
	payload []byte,
	input gjson.Result,
) ([]responsesWebsocketInputItem, []json.RawMessage, bool) {
	var items []responsesWebsocketInputItem
	var rawItems []json.RawMessage
	valid := true
	input.ForEach(
		func(_, itemResult gjson.Result) bool {
			rawItem, ok := responsesWebsocketRawMessageForResult(payload, itemResult)
			if !ok {
				valid = false
				return false
			}
			item, errItem := parseResponsesWebsocketInputItem(rawItem)
			if errItem != nil {
				valid = false
				return false
			}
			items = append(items, item)
			rawItems = append(rawItems, rawItem)
			return true
		},
	)
	if !valid {
		return nil, nil, false
	}
	return items, rawItems, true
}

func responsesWebsocketRawMessageForResult(payload []byte, result gjson.Result) (json.RawMessage, bool) {
	if result.Index < 0 || result.Index > len(payload) || len(result.Raw) > len(payload)-result.Index {
		return nil, false
	}
	return payload[result.Index : result.Index+len(result.Raw)], true
}

func repairResponsesToolCallItems(
	outputCache, callCache *websocketToolOutputCache,
	sessionKey string,
	items []responsesWebsocketInputItem,
	allowOrphanOutputs bool,
	record bool,
	turn *responsesWebsocketToolCacheTurn,
	repairEnabled bool,
) ([]responsesWebsocketInputItem, error) {
	items = dedupeExactResponsesToolItems(items)
	if !repairEnabled {
		return dedupeResponsesWebsocketInputItems(items), nil
	}

	outputPresent := make(map[string]struct{}, len(items))
	callPresent := make(map[string]struct{}, len(items))
	for _, item := range items {
		if turn != nil {
			turn.recordInputItem(item)
		}
		switch {
		case isResponsesToolCallOutputType(item.itemType):
			if item.callID == "" {
				continue
			}
			outputPresent[item.callID] = struct{}{}
			if record {
				outputCache.record(sessionKey, item.callID, item.raw)
			}
		case isResponsesToolCallType(item.itemType):
			if item.callID == "" {
				continue
			}
			callPresent[item.callID] = struct{}{}
			if record && callCache != nil {
				callCache.record(sessionKey, item.callID, item.raw)
			}
		}
	}

	filtered := make([]responsesWebsocketInputItem, 0, len(items))
	insertedCalls := make(map[string]struct{}, len(items))
	for _, item := range items {
		if isResponsesToolCallOutputType(item.itemType) {
			if item.callID == "" {
				name := gjson.GetBytes(item.raw, "name")
				if item.itemType == "function_call_output" && name.Type == gjson.String &&
					strings.TrimSpace(name.String()) != "" {
					filtered = append(filtered, item)
				}
				continue
			}

			if _, ok := callPresent[item.callID]; ok || allowOrphanOutputs {
				filtered = append(filtered, item)
				continue
			}
			if callCache != nil {
				if cached, ok := callCache.get(sessionKey, item.callID); ok {
					if _, already := insertedCalls[item.callID]; !already {
						cachedItem, errCached := parseResponsesWebsocketInputItem(cached)
						if errCached != nil {
							return nil, errCached
						}
						filtered = append(filtered, cachedItem)
						insertedCalls[item.callID] = struct{}{}
						callPresent[item.callID] = struct{}{}
					}
					filtered = append(filtered, item)
					continue
				}
			}
			continue
		}
		if !isResponsesToolCallType(item.itemType) {
			filtered = append(filtered, item)
			continue
		}
		if item.callID == "" {
			continue
		}
		if _, ok := outputPresent[item.callID]; ok {
			filtered = append(filtered, item)
			continue
		}
		if allowOrphanOutputs && isCompleteResponsesWebsocketToolCall(util.ParseGJSONBytesNoCopy(item.raw)) {
			filtered = append(filtered, item)
			continue
		}
		if cached, ok := outputCache.get(sessionKey, item.callID); ok {
			if allowOrphanOutputs {
				filtered = append(filtered, item)
				continue
			}
			cachedItem, errCached := parseResponsesWebsocketInputItem(cached)
			if errCached != nil {
				return nil, errCached
			}
			filtered = append(filtered, item, cachedItem)
			outputPresent[item.callID] = struct{}{}
		}
	}

	return dedupeResponsesWebsocketInputItems(filtered), nil
}

func responsesWebsocketInputItemsEqualRaw(
	items []responsesWebsocketInputItem,
	rawItems []json.RawMessage,
) bool {
	if len(items) != len(rawItems) {
		return false
	}
	for index := range items {
		if !bytes.Equal(items[index].raw, rawItems[index]) {
			return false
		}
	}
	return true
}

func recordResponsesWebsocketToolCallsFromPayload(sessionKey string, payload []byte) {
	recordResponsesWebsocketToolCallsFromPayloadWithCache(defaultWebsocketToolCallCache, sessionKey, payload)
}

func recordResponsesWebsocketToolCallsFromPayloadWithCache(
	cache *websocketToolOutputCache,
	sessionKey string,
	payload []byte,
) {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" || cache == nil || len(payload) == 0 {
		return
	}

	eventType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
	switch eventType {
	case "response.completed", "response.done":
		output := gjson.GetBytes(payload, "response.output")
		if !output.Exists() || !output.IsArray() {
			return
		}
		for _, item := range output.Array() {
			if !isCompleteResponsesWebsocketToolCall(item) {
				continue
			}
			callID := strings.TrimSpace(item.Get("call_id").String())
			cache.record(sessionKey, callID, json.RawMessage(sanitizeResponsesReplayOutput(item.Raw)))
		}
	case "response.output_item.added", "response.output_item.done":
		item := gjson.GetBytes(payload, "item")
		if !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		callID := strings.TrimSpace(item.Get("call_id").String())
		cache.record(sessionKey, callID, json.RawMessage(sanitizeResponsesReplayOutput(item.Raw)))
	}
}

// sanitizeResponsesReplayOutput removes response-only token metadata from generated history.
func sanitizeResponsesReplayOutput(raw string) string {
	const passthroughKey = "internal_chat_message_metadata_passthrough"
	if !strings.Contains(raw, passthroughKey) && !strings.Contains(raw, `\`) {
		return raw
	}
	item := gjson.Parse(raw)
	if !item.IsObject() {
		return raw
	}
	changed := false
	var fields []string
	item.ForEach(
		func(key, value gjson.Result) bool {
			if key.String() == passthroughKey && value.IsObject() {
				var metadata []string
				removed := false
				value.ForEach(
					func(name, field gjson.Result) bool {
						if name.String() == "content_token_count" {
							removed = true
						} else {
							metadata = append(metadata, name.Raw+":"+field.Raw)
						}
						return true
					},
				)
				if removed {
					changed = true
					if len(metadata) > 0 {
						fields = append(fields, key.Raw+":{"+strings.Join(metadata, ",")+"}")
					}
					return true
				}
			}
			fields = append(fields, key.Raw+":"+value.Raw)
			return true
		},
	)
	if changed {
		return "{" + strings.Join(fields, ",") + "}"
	}
	return raw
}

func dedupeExactResponsesToolItems(items []responsesWebsocketInputItem) []responsesWebsocketInputItem {
	seen := make(map[string]struct{})
	filtered := items[:0]
	for _, item := range items {
		if item.callID != "" &&
			(isResponsesToolCallType(item.itemType) || isResponsesToolCallOutputType(item.itemType)) {
			key := string(item.raw)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
		}
		filtered = append(filtered, item)
	}
	clear(items[len(filtered):])
	return filtered
}

func dedupeResponsesRequestToolItems(payload []byte) []byte {
	input, _, ok := parseResponsesWebsocketRepairRequest(payload)
	if !ok {
		return payload
	}
	items, rawItems, ok := parseResponsesWebsocketInputItemsNoCopy(payload, input)
	if !ok {
		return payload
	}
	unique := dedupeExactResponsesToolItems(items)
	if len(unique) == len(rawItems) {
		return payload
	}
	updatedInput, err := marshalResponsesWebsocketInputItems(unique)
	if err == nil {
		if updated, ok := replaceResponsesWebsocketRawResult(payload, input, []byte(updatedInput)); ok {
			return updated
		}
	}
	return payload
}

func isResponsesToolCallType(itemType string) bool {
	switch strings.TrimSpace(itemType) {
	case "function_call", "custom_tool_call":
		return true
	default:
		return false
	}
}

func isResponsesToolCallOutputType(itemType string) bool {
	switch strings.TrimSpace(itemType) {
	case "function_call_output", "custom_tool_call_output":
		return true
	default:
		return false
	}
}
