package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	codexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	internalcache "github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/client/grokbuild"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/tiktoken-go/tokenizer"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	codexClientVersion         = "0.154.0"
	codexUserAgent             = "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)"
	codexOriginator            = "codex-tui"
	codexResponsesLiteHeader   = "X-OpenAI-Internal-Codex-Responses-Lite"
	codexResponsesLiteMetadata = "client_metadata.ws_request_header_x_openai_internal_codex_responses_lite"
	maxCodexResponseBytes      = 50 << 20
)

var dataTag = []byte("data:")

const codexIncompleteStreamMessage = "stream error: stream disconnected before completion: stream closed " +
	"before response.completed"

type codexIncompleteStreamError struct {
	statusErr
}

func newCodexIncompleteStreamError() codexIncompleteStreamError {
	return codexIncompleteStreamError{
		code: http.StatusRequestTimeout,
		msg:  codexIncompleteStreamMessage,
	}
}

func (codexIncompleteStreamError) IsRequestScoped() bool {
	return true
}

func (codexIncompleteStreamError) IsStreamTruncated() bool {
	return true
}

func (codexIncompleteStreamError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	return cliproxyexecutor.ExecutionDisposition{
		DispatchPhase:  cliproxyexecutor.DispatchPhaseResponseStarted,
		Outcome:        cliproxyexecutor.ExecutionOutcomeUnknown,
		RetryDirective: cliproxyexecutor.RetryDirectiveNoRetry,
		EffectScope:    cliproxyexecutor.StateEffectScopeRequest,
	}
}

func readCodexResponseBody(body io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("codex executor: invalid response size limit %d", maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil {
		return data, markResponseStarted(err)
	}
	if int64(len(data)) > maxBytes {
		return nil, markResponseStarted(
			statusErr{
				code: http.StatusBadGateway,
				msg: fmt.Sprintf(
					"codex executor: upstream response exceeds maximum allowed size of %d bytes", maxBytes,
				),
			},
		)
	}
	return data, nil
}

func collectCodexOutputItemDone(
	eventData []byte,
	outputItemsByIndex map[int64][]byte,
	outputItemsFallback *[][]byte,
) {
	itemResult := gjson.GetBytes(eventData, "item")
	if !itemResult.Exists() || itemResult.Type != gjson.JSON {
		return
	}
	outputIndexResult := gjson.GetBytes(eventData, "output_index")
	if outputIndexResult.Exists() {
		outputItemsByIndex[outputIndexResult.Int()] = []byte(itemResult.Raw)
		return
	}
	*outputItemsFallback = append(*outputItemsFallback, []byte(itemResult.Raw))
}

func hydrateCodexCompletedOutputItemIDs(
	eventData []byte,
	outputItems []gjson.Result,
	outputItemsByIndex map[int64][]byte,
) []byte {
	patchedData := eventData
	for outputIndex, outputItem := range outputItems {
		itemID := outputItem.Get("id")
		if itemID.Exists() && itemID.Type != gjson.Null &&
			(itemID.Type != gjson.String || strings.TrimSpace(itemID.String()) != "") {
			continue
		}
		completedItem, ok := outputItemsByIndex[int64(outputIndex)]
		if !ok {
			continue
		}
		completedID := gjson.GetBytes(completedItem, "id")
		if completedID.Type != gjson.String || strings.TrimSpace(completedID.String()) == "" {
			continue
		}
		updatedData, err := sjson.SetRawBytes(
			patchedData, fmt.Sprintf("response.output.%d.id", outputIndex), []byte(completedID.Raw),
		)
		if err == nil {
			patchedData = updatedData
		}
	}
	return patchedData
}

func patchCodexCompletedOutput(
	eventData []byte,
	outputItemsByIndex map[int64][]byte,
	outputItemsFallback [][]byte,
) []byte {
	outputResult := gjson.GetBytes(eventData, "response.output")
	if outputResult.Exists() && outputResult.IsArray() && len(outputResult.Array()) > 0 {
		return hydrateCodexCompletedOutputItemIDs(eventData, outputResult.Array(), outputItemsByIndex)
	}
	shouldPatchOutput := (!outputResult.Exists() || !outputResult.IsArray() || len(outputResult.Array()) == 0) &&
		(len(outputItemsByIndex) > 0 || len(outputItemsFallback) > 0)
	if !shouldPatchOutput {
		return eventData
	}

	indexes := make([]int64, 0, len(outputItemsByIndex))
	for idx := range outputItemsByIndex {
		indexes = append(indexes, idx)
	}
	slices.Sort(
		indexes,
	)

	items := make([][]byte, 0, len(outputItemsByIndex)+len(outputItemsFallback))
	for _, idx := range indexes {
		items = append(items, outputItemsByIndex[idx])
	}
	items = append(items, outputItemsFallback...)
	array := make([]string, 0, len(items))
	for _, item := range items {
		if len(bytes.TrimSpace(item)) > 0 {
			array = append(array, string(item))
		}
	}
	if len(array) == 0 {
		return eventData
	}
	updated, err := sjson.SetRawBytes(eventData, "response.output", []byte("["+strings.Join(array, ",")+"]"))
	if err != nil {
		return eventData
	}
	return updated
}

type codexReasoningReplayScope struct {
	modelName          string
	sessionKey         string
	requestFingerprint string
}

func (s codexReasoningReplayScope) valid() bool {
	return strings.TrimSpace(s.modelName) != "" && strings.TrimSpace(s.sessionKey) != ""
}

func applyCodexReasoningReplayCacheRequired(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	from sdktranslator.Format,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	body []byte,
) ([]byte, codexReasoningReplayScope, error) {
	if codexSIWCSelected(ctx) {
		return body, codexReasoningReplayScope{}, nil
	}
	scope := codexReasoningReplayScopeFromRequest(ctx, auth, from, req, opts, body)
	if !scope.valid() {
		return body, scope, nil
	}
	items, ok, errReplay := internalcache.GetCodexReasoningReplayItemsRequired(
		ctx,
		scope.modelName,
		scope.sessionKey,
	)
	if errReplay != nil || !ok {
		return body, scope, errReplay
	}
	updated, ok := insertCodexReasoningReplayTurns(body, items)
	if !ok {
		return body, scope, nil
	}
	return updated, scope, nil
}

func codexReasoningReplayScopeFromRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	from sdktranslator.Format,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	body []byte,
) codexReasoningReplayScope {
	if !sourceFormatEqual(from, sdktranslator.FormatClaude) {
		return codexReasoningReplayScope{}
	}
	modelName := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	if modelName == "" {
		modelName = thinking.ParseSuffix(req.Model).ModelName
	}
	sessionKey := codexReasoningReplaySessionKey(ctx, from, req, opts, body)
	caller := strings.TrimSpace(apiKeyFromContext(ctx))
	if caller == "" {
		caller = metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	if caller == "" {
		caller = metadataString(req.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	if sessionKey != "" && (auth != nil || caller != "") {
		credential, baseURL := codexCreds(auth)
		if auth != nil && auth.ID != "" {
			credential = auth.ID
		}
		namespace := sha256.Sum256([]byte(strings.Join([]string{credential, baseURL, caller}, "\x00")))
		sessionKey = "scope:" + hex.EncodeToString(namespace[:]) + ":" + sessionKey
	}
	inputItems := gjson.GetBytes(body, "input").Array()
	return codexReasoningReplayScope{
		modelName:          modelName,
		sessionKey:         sessionKey,
		requestFingerprint: codexReplayInputPrefixFingerprint(inputItems, len(inputItems)),
	}
}

func sourceFormatEqual(from, want sdktranslator.Format) bool {
	return strings.EqualFold(strings.TrimSpace(from.String()), want.String())
}

func codexClaudeCodeReplaySessionKey(
	ctx context.Context,
	payload []byte,
	headers http.Header,
) string {
	sessionKey, _ := helps.ClaudeCodeExecutionScope(ctx, payload, headers)
	return sessionKey
}

func codexReasoningReplaySessionKey(
	ctx context.Context,
	from sdktranslator.Format,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	body []byte,
) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if sourceFormatEqual(from, sdktranslator.FormatClaude) {
		if sessionKey := codexClaudeCodeReplaySessionKey(ctx, req.Payload, opts.Headers); sessionKey != "" {
			return sessionKey
		}
	}
	if value := metadataString(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); value != "" {
		return "execution:" + value
	}
	if value := metadataString(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); value != "" {
		return "execution:" + value
	}
	if value := codexReasoningReplaySessionKeyFromPayload(body); value != "" {
		return value
	}
	if value := codexReasoningReplaySessionKeyFromPayload(req.Payload); value != "" {
		return value
	}
	if value := codexReasoningReplaySessionKeyFromHeaders(opts.Headers); value != "" {
		return value
	}
	if ginCtx, ok := util.GinContextValue(ctx).(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		if value := codexReasoningReplaySessionKeyFromHeaders(ginCtx.Request.Header); value != "" {
			return value
		}
	}
	if sourceFormatEqual(from, sdktranslator.FormatOpenAI) {
		if apiKey := strings.TrimSpace(apiKeyFromContext(ctx)); apiKey != "" {
			return "prompt-cache:" + uuid.NewSHA1(
				uuid.NameSpaceOID, []byte("cli-proxy-api:codex:prompt-cache:"+apiKey),
			).String()
		}
	}
	return ""
}

func metadataString(metadata map[string]any, key string) string {
	if len(metadata) == 0 {
		return ""
	}
	raw, ok := metadata[key]
	if !ok || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return cliproxysession.NormalizeExplicitID(v)
	case []byte:
		return cliproxysession.NormalizeExplicitID(string(v))
	default:
		return ""
	}
}

func codexReasoningReplaySessionKeyFromPayload(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	if promptCacheKey := cliproxysession.NormalizeExplicitID(
		gjson.GetBytes(
			payload, "prompt_cache_key",
		).String(),
	); promptCacheKey != "" {
		return "prompt-cache:" + promptCacheKey
	}
	if windowID := cliproxysession.NormalizeExplicitID(
		gjson.GetBytes(
			payload, "client_metadata.x-codex-window-id",
		).String(),
	); windowID != "" {
		return "window:" + windowID
	}
	if turnMetadata := strings.TrimSpace(
		gjson.GetBytes(
			payload, "client_metadata.x-codex-turn-metadata",
		).String(),
	); turnMetadata != "" {
		return codexReasoningReplaySessionKeyFromTurnMetadata(turnMetadata)
	}
	return ""
}

func codexReasoningReplaySessionKeyFromHeaders(headers http.Header) string {
	if headers == nil {
		return ""
	}
	if turnMetadata := strings.TrimSpace(headers.Get("X-Codex-Turn-Metadata")); turnMetadata != "" {
		if key := codexReasoningReplaySessionKeyFromTurnMetadata(turnMetadata); key != "" {
			return key
		}
	}
	if windowID := cliproxysession.ExplicitHeaderValue(headers, "X-Codex-Window-Id"); windowID != "" {
		return "window:" + windowID
	}
	for _, headerName := range []string{"Session_id", "session_id", "Session-Id"} {
		if value := cliproxysession.ExplicitHeaderValue(headers, headerName); value != "" {
			return "session-id:" + value
		}
	}
	if conversationID := cliproxysession.ExplicitHeaderValue(headers, "Conversation_id"); conversationID != "" {
		return "conversation_id:" + conversationID
	}
	return ""
}

func headerValueCaseInsensitive(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	if value := headers.Get(name); value != "" {
		return value
	}
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func setHeaderCasePreserved(headers http.Header, name string, value string) {
	if headers == nil {
		return
	}
	for key := range headers {
		if strings.EqualFold(key, name) && key != name {
			delete(headers, key)
		}
	}
	headers[name] = []string{value}
}

func codexSessionHeaderValue(headers http.Header) string {
	if headers == nil {
		return ""
	}
	for _, name := range []string{"Session-Id", "Session_id", "session_id"} {
		if value := strings.TrimSpace(headerValueCaseInsensitive(headers, name)); value != "" {
			return value
		}
	}
	return ""
}

func setCodexSessionHeader(headers http.Header, value string) {
	if headers == nil {
		return
	}
	for key := range headers {
		normalized := strings.ToLower(key)
		if normalized == "session-id" || normalized == "session_id" {
			delete(headers, key)
		}
	}
	if value = strings.TrimSpace(value); value != "" {
		headers["Session-Id"] = []string{value}
	}
}

func ensureCodexSessionHeader(target http.Header, source http.Header, fallbackValue string) {
	if target == nil {
		return
	}
	value := codexSessionHeaderValue(target)
	if value == "" {
		value = codexSessionHeaderValue(source)
	}
	if value == "" {
		value = strings.TrimSpace(fallbackValue)
	}
	setCodexSessionHeader(target, value)
}

func codexReasoningReplaySessionKeyFromTurnMetadata(turnMetadata string) string {
	if promptCacheKey := cliproxysession.NormalizeExplicitID(
		gjson.Get(
			turnMetadata, "prompt_cache_key",
		).String(),
	); promptCacheKey != "" {
		return "prompt-cache:" + promptCacheKey
	}
	if windowID := cliproxysession.NormalizeExplicitID(gjson.Get(turnMetadata, "window_id").String()); windowID != "" {
		return "window:" + windowID
	}
	return ""
}

func codexInputHasValidReasoningEncryptedContent(body []byte) bool {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return false
	}
	for _, item := range input.Array() {
		if strings.TrimSpace(item.Get("type").String()) != "reasoning" {
			continue
		}
		encryptedContent := item.Get("encrypted_content")
		if encryptedContent.Type != gjson.String {
			continue
		}
		if internalcache.IsValidGPTReasoningEncryptedContent(encryptedContent.String()) {
			return true
		}
	}
	return false
}

func replayToolCallIndex(input []gjson.Result) (calls, outputs map[string]bool) {
	calls = make(map[string]bool)
	outputs = make(map[string]bool)
	for _, inputItem := range input {
		itemType := strings.TrimSpace(inputItem.Get("type").String())
		if itemType == "function_call_output" || itemType == "custom_tool_call_output" {
			callID := strings.TrimSpace(inputItem.Get("call_id").String())
			if callID != "" {
				for _, candidate := range codexReplayComparableCallIDs(callID) {
					outputs[candidate] = true
				}
			}
		}
		for _, key := range codexReplayToolCallKeys(inputItem) {
			calls[key] = true
		}
	}
	return calls, outputs
}

func filterCodexReasoningReplayItemsForInput(body []byte, items [][]byte) [][]byte {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return nil
	}

	hasInputReasoning := codexInputHasValidReasoningEncryptedContent(body)
	existingCalls, existingOutputs := replayToolCallIndex(input.Array())

	filtered := make([][]byte, 0, len(items))
	for _, item := range items {
		itemResult := gjson.ParseBytes(item)
		switch strings.TrimSpace(itemResult.Get("type").String()) {
		case "reasoning":
			if hasInputReasoning {
				continue
			}
		case "function_call", "custom_tool_call":
			keys := codexReplayToolCallKeys(itemResult)
			if len(keys) == 0 || codexReplayAnyToolCallKeyExists(existingCalls, keys) {
				continue
			}
			hasMatchingOutput := false
			callID := strings.TrimSpace(itemResult.Get("call_id").String())
			if callID != "" {
				for _, candidate := range codexReplayComparableCallIDs(callID) {
					if existingOutputs[candidate] {
						hasMatchingOutput = true
						break
					}
				}
			}
			if !hasMatchingOutput {
				continue
			}
			for _, key := range keys {
				existingCalls[key] = true
			}
		default:
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func insertCodexReasoningReplayItems(body []byte, replayItems [][]byte) ([]byte, bool) {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() || len(replayItems) == 0 {
		return body, false
	}
	inputItems := input.Array()
	insertIndex := codexReasoningReplayInsertIndex(inputItems, replayItems)
	replayItems = codexAlignReasoningReplayToolCallIDs(inputItems, replayItems)
	items := make([]string, 0, len(inputItems)+len(replayItems))
	for i, inputItem := range inputItems {
		if i == insertIndex {
			for _, replayItem := range replayItems {
				items = append(items, string(replayItem))
			}
		}
		items = append(items, inputItem.Raw)
	}
	if insertIndex == len(inputItems) {
		for _, replayItem := range replayItems {
			items = append(items, string(replayItem))
		}
	}
	updated, err := sjson.SetRawBytes(body, "input", []byte("["+strings.Join(items, ",")+"]"))
	if err != nil {
		return body, false
	}
	return updated, true
}

func codexReasoningReplayInsertIndex(inputItems []gjson.Result, replayItems [][]byte) int {
	replayCallIDs := make(map[string]bool)
	for _, replayItem := range replayItems {
		itemResult := gjson.ParseBytes(replayItem)
		itemType := strings.TrimSpace(itemResult.Get("type").String())
		if itemType != "function_call" && itemType != "custom_tool_call" {
			continue
		}
		for _, callID := range codexReplayComparableCallIDs(itemResult.Get("call_id").String()) {
			replayCallIDs[callID] = true
		}
	}
	if len(replayCallIDs) > 0 {
		for index, inputItem := range inputItems {
			itemType := strings.TrimSpace(inputItem.Get("type").String())
			if itemType != "function_call_output" && itemType != "custom_tool_call_output" {
				continue
			}
			callID := strings.TrimSpace(inputItem.Get("call_id").String())
			if callID == "" || replayCallIDs[callID] {
				return index
			}
		}
	}
	for index, inputItem := range slices.Backward(inputItems) {

		if role, ok := codexReplayMessageRole(inputItem); ok && role == "assistant" {
			return index
		}
	}
	for index, inputItem := range inputItems {
		if shouldInsertCodexReasoningReplayBefore(inputItem) {
			return index
		}
	}
	return len(inputItems)
}

func codexAlignReasoningReplayToolCallIDs(inputItems []gjson.Result, replayItems [][]byte) [][]byte {
	outputCallIDs := codexReplayOutputCallIDs(inputItems)
	if len(outputCallIDs) == 0 {
		return replayItems
	}

	aligned := make([][]byte, 0, len(replayItems))
	for _, replayItem := range replayItems {
		itemResult := gjson.ParseBytes(replayItem)
		itemType := strings.TrimSpace(itemResult.Get("type").String())
		if itemType != "function_call" && itemType != "custom_tool_call" {
			aligned = append(aligned, replayItem)
			continue
		}

		callID := strings.TrimSpace(itemResult.Get("call_id").String())
		outputCallID := ""
		for _, candidate := range codexReplayComparableCallIDs(callID) {
			if value := outputCallIDs[candidate]; value != "" {
				outputCallID = value
				break
			}
		}
		if outputCallID == "" || outputCallID == callID {
			aligned = append(aligned, replayItem)
			continue
		}

		updated, err := sjson.SetBytes(replayItem, "call_id", outputCallID)
		if err != nil {
			aligned = append(aligned, replayItem)
			continue
		}
		aligned = append(aligned, updated)
	}
	return aligned
}

func codexReplayOutputCallIDs(inputItems []gjson.Result) map[string]string {
	outputCallIDs := make(map[string]string)
	for _, inputItem := range inputItems {
		itemType := strings.TrimSpace(inputItem.Get("type").String())
		if itemType != "function_call_output" && itemType != "custom_tool_call_output" {
			continue
		}
		callID := strings.TrimSpace(inputItem.Get("call_id").String())
		if callID == "" {
			continue
		}
		for _, candidate := range codexReplayComparableCallIDs(callID) {
			outputCallIDs[candidate] = callID
		}
	}
	return outputCallIDs
}

func shouldInsertCodexReasoningReplayBefore(item gjson.Result) bool {
	role, ok := codexReplayMessageRole(item)
	if !ok {
		return true
	}
	switch role {
	case "developer", "system":
		return false
	default:
		return true
	}
}

func codexReplayMessageRole(item gjson.Result) (string, bool) {
	itemType := strings.TrimSpace(item.Get("type").String())
	role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
	if role == "" || (itemType != "" && itemType != "message") {
		return "", false
	}
	return role, true
}

func codexReplayToolCallKeys(item gjson.Result) []string {
	itemType := strings.TrimSpace(item.Get("type").String())
	if itemType != "function_call" && itemType != "custom_tool_call" {
		return nil
	}
	callIDs := codexReplayComparableCallIDs(item.Get("call_id").String())
	if len(callIDs) == 0 {
		return nil
	}
	keys := make([]string, 0, len(callIDs))
	for _, callID := range callIDs {
		keys = append(keys, itemType+":"+callID)
	}
	return keys
}

func codexReplayAnyToolCallKeyExists(existing map[string]bool, keys []string) bool {
	for _, key := range keys {
		if existing[key] {
			return true
		}
	}
	return false
}

func codexReplayComparableCallIDs(callID string) []string {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil
	}

	claudeVisibleCallID := shortenCodexReplayCallIDIfNeeded(util.SanitizeClaudeToolID(callID))
	if claudeVisibleCallID == "" || claudeVisibleCallID == callID {
		return []string{callID}
	}
	return []string{callID, claudeVisibleCallID}
}

func shortenCodexReplayCallIDIfNeeded(id string) string {
	const limit = 64
	if len(id) <= limit {
		return id
	}

	sum := sha256.Sum256([]byte(id))
	suffix := "_" + hex.EncodeToString(sum[:8])
	prefixLen := limit - len(suffix)
	if prefixLen <= 0 {
		return suffix[len(suffix)-limit:]
	}
	return id[:prefixLen] + suffix
}

func cacheCodexReasoningReplayFromCompleted(
	ctx context.Context,
	scope codexReasoningReplayScope,
	completedData []byte,
) {
	if !scope.valid() {
		return
	}
	output := gjson.GetBytes(completedData, "response.output")
	if !output.IsArray() {
		return
	}
	replayItems := make([][]byte, 0, len(output.Array()))
	callIDs := make([]string, 0)
	assistantFingerprint := ""
	for _, item := range output.Array() {
		switch strings.TrimSpace(item.Get("type").String()) {
		case "reasoning":
			replayItems = append(replayItems, []byte(item.Raw))
		case "function_call", "custom_tool_call":
			replayItems = append(replayItems, []byte(item.Raw))
			if callID := strings.TrimSpace(item.Get("call_id").String()); callID != "" {
				callIDs = append(callIDs, callID)
			}
		case "message":
			if fingerprint := codexReplayAssistantMessageFingerprint(item); fingerprint != "" {
				assistantFingerprint = fingerprint
			}
		}
	}
	if len(replayItems) == 0 {
		return
	}

	hasher := sha256.New()
	_, _ = hasher.Write([]byte(scope.requestFingerprint))
	_, _ = hasher.Write([]byte("\x00assistant\x00" + assistantFingerprint))
	for _, callID := range callIDs {
		_, _ = hasher.Write([]byte("\x00call\x00" + callID))
	}
	for _, item := range replayItems {
		_, _ = hasher.Write([]byte("\x00item\x00"))
		_, _ = hasher.Write(item)
	}
	marker := []byte(`{"type":"` + internalcache.CodexReasoningReplayTurnType + `"}`)
	marker, _ = sjson.SetBytes(marker, "id", hex.EncodeToString(hasher.Sum(nil)))
	if assistantFingerprint != "" {
		marker, _ = sjson.SetBytes(marker, "assistant_fingerprint", assistantFingerprint)
	}
	if scope.requestFingerprint != "" {
		marker, _ = sjson.SetBytes(marker, "request_fingerprint", scope.requestFingerprint)
	}
	for _, callID := range callIDs {
		marker, _ = sjson.SetBytes(marker, "call_ids.-1", callID)
	}
	items := make([][]byte, 0, len(replayItems)+1)
	items = append(items, marker)
	items = append(items, replayItems...)
	if ctx == nil {
		ctx = context.Background()
	}
	if !internalcache.AppendCodexReasoningReplayItemsBestEffort(
		ctx,
		scope.modelName,
		scope.sessionKey,
		items,
	) {
		log.Warn("codex reasoning replay cache append failed")
	}
}

func clearCodexReasoningReplayOnInvalidSignature(
	ctx context.Context,
	scope codexReasoningReplayScope,
	statusCode int,
	body []byte,
) error {
	if !scope.valid() {
		return nil
	}
	code, _, ok := codexStatusErrorClassification(statusCode, body)
	if ok && code == "thinking_signature_invalid" {
		return internalcache.DeleteCodexReasoningReplayItemRequired(
			ctx,
			scope.modelName,
			scope.sessionKey,
		)
	}
	return nil
}

func codexStatusErrorClassification(statusCode int, body []byte) (string, string, bool) {
	if statusCode < 400 {
		return "", "", false
	}
	code := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.code").String()))
	message := gjson.GetBytes(body, "error.message").String()
	if message == "" {
		message = gjson.GetBytes(body, "message").String()
	}
	message = strings.ToLower(strings.TrimSpace(message))
	typeName := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.type").String()))
	lower := strings.ToLower(string(body))
	isInvalidRequest := typeName == "" || typeName == "invalid_request_error"
	switch {
	case statusCode ==
		http.StatusRequestEntityTooLarge ||
		code ==
			"context_length_exceeded" ||
		code ==
			"context_too_large" ||
		isInvalidRequest && (strings.Contains(message, "context length") || strings.Contains(
			message, "context_length",
		) ||
			strings.Contains(message, "maximum context") || strings.Contains(message, "too many tokens")):
		return "context_too_large", "invalid_request_error", true
	case code == "thinking_signature_invalid" || strings.Contains(
		lower, "invalid signature in thinking block",
	) || strings.Contains(lower, "invalid_encrypted_content"):
		return "thinking_signature_invalid", "invalid_request_error", true
	case code == "previous_response_not_found" || strings.Contains(lower, "previous_response_not_found") ||
		strings.Contains(lower, "previous_response_id") && strings.Contains(lower, "not found"):
		return "previous_response_not_found", "invalid_request_error", true
	case statusCode == http.StatusUnauthorized || typeName == "authentication_error" || code == "invalid_api_key" ||
		strings.Contains(lower, "invalid or expired token") || strings.Contains(lower, "refresh_token_reused"):
		return "auth_unavailable", "authentication_error", true
	default:
		return "", "", false
	}
}

// codexExecutor is a stateless executor for Codex (OpenAI Responses API entrypoint).
// 凭据选择遵守 AuthKind，OAuth 使用 access_token，API Key 沿用原字段合同
type codexExecutor struct {
	cfg *config.Config
}

func newCodexExecutor(cfg *config.Config) *codexExecutor { return &codexExecutor{cfg: cfg} }

func (e *codexExecutor) Identifier() string { return "codex" }

func (e *codexExecutor) SupportsApplyPatch() bool { return e != nil }

// PrepareRequest injects Codex credentials into the outgoing HTTP request.
func (e *codexExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey, _ := codexCreds(auth)
	bearer := ""
	if strings.TrimSpace(apiKey) != "" {
		bearer = "Bearer " + apiKey
	}
	util.ApplyCredentialHeader(req, "Authorization", bearer)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	req.Header.Del("Content-Length")
	return nil
}

// HttpRequest injects Codex credentials into the request and executes it.
func (e *codexExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (
	*http.Response,
	error,
) {
	if req == nil {
		return nil, fmt.Errorf("codex executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := newProtectedUtlsHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

func (e *codexExecutor) Execute(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	if opts.Alt == "responses/compact" {
		return e.executeCompact(ctx, auth, req, opts)
	}
	if err := codexImageRouteError(e.cfg, auth, req, opts); err != nil {
		return resp, err
	}
	if isCodexOpenAIImageRequest(opts) {
		return e.executeOpenAIImage(ctx, auth, req, opts)
	}
	if codexPublicImageResponsesRequest(req, opts) {
		return e.executeDirectOpenAIImage(ctx, auth, req, opts, "/responses")
	}
	ctx, baseModel, apiKey, baseURL, err := e.prepareCodexResponsesRoute(ctx, auth, &req, &opts)
	if err != nil {
		return resp, err
	}
	return e.executeResponse(ctx, auth, req, opts, baseModel, apiKey, baseURL)
}

func (e *codexExecutor) prepareCodexResponsesRoute(
	ctx context.Context, auth *cliproxyauth.Auth, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options,
) (context.Context, string, string, string, error) {
	ctx, baseModel, apiKey, baseURL, err := e.codexResponsesRoute(ctx, auth, *req, *opts)
	if err != nil {
		return ctx, "", "", "", err
	}
	ctx, err = e.prepareCodexCompaction(ctx, auth, req, opts, baseModel, baseURL, apiKey)
	return ctx, baseModel, apiKey, baseURL, err
}

func (e *codexExecutor) prepareCodexResponsesHTTPRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	baseURL, apiKey string,
	originalPayload, body []byte,
	reporter *usageReporter,
) (*http.Request, []byte, codexIdentityConfuseState, error) {
	url := strings.TrimSuffix(baseURL, "/") + "/responses"
	httpReq, body, identityState, err := e.cacheHelper(
		ctx, opts.SourceFormat, url, auth, req, originalPayload, body, nil, opts.Headers,
	)
	if err != nil {
		return nil, nil, codexIdentityConfuseState{}, err
	}
	reporter.setTranslatedReasoningEffort(body, sdktranslator.FormatCodex.String())
	e.applyResponseHeaders(httpReq, auth, apiKey, true, body, &identityState, opts)
	if codexCompactionFromContext(ctx).nativeAuto() {
		enableCodexCompactionV2(httpReq.Header)
	}
	if codexNativeResponsesRoute(ctx, auth, baseURL) {
		if err := validateCodexHostedImages(
			body, httpReq.Header, gjson.GetBytes(body, "model").Str, codexImageConfig(e.cfg, auth),
		); err != nil {
			return nil, nil, codexIdentityConfuseState{}, err
		}
	}
	if err := e.compressCodexHTTPRequest(httpReq, body); err != nil {
		return nil, nil, codexIdentityConfuseState{}, err
	}
	recordUpstreamRequest(ctx, e.cfg, url, httpReq.Header.Clone(), body, e.Identifier(), auth)
	return httpReq, body, identityState, nil
}

func (e *codexExecutor) executeResponse(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
	baseModel, apiKey, baseURL string,
) (resp cliproxyexecutor.Response, err error) {
	compaction := codexCompactionFromContext(ctx)
	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)
	defer func() { err = codexRequestPartitionError(ctx, err) }()

	from := opts.SourceFormat
	to := sdktranslator.FromString("codex")
	ctx = e.withCodexCommentary(ctx, auth, req, opts, baseModel, baseURL)
	prepared, err := codexResponsesBody(
		ctx, e.cfg, auth, baseModel, req.Model, e.Identifier(), from, opts, req, false, true,
	)
	if err != nil {
		return resp, err
	}
	finalize := codexPayloadFinalizer(ctx, e.cfg, &prepared, &req, opts, e.Identifier())
	body, err := finalize(prepared.Body)
	if err != nil {
		return resp, err
	}
	ctx = codexCommentaryAfterModelSelection(ctx, baseModel, body)
	originalPayload := prepared.OriginalPayload
	body, replayScope, errReplay := applyCodexReasoningReplayCacheRequired(ctx, auth, from, req, opts, body)
	if errReplay != nil {
		return resp, errReplay
	}

	httpClient := e.codexResponseHTTPClient(ctx, auth)
	httpReq, upstreamBody, identityState, err := e.prepareCodexResponsesHTTPRequest(
		ctx, auth, req, opts, baseURL, apiKey, originalPayload, body, reporter,
	)
	if err != nil {
		return resp, err
	}
	body = upstreamBody
	httpResp, errDo := doCodexResponsesRequest(httpClient, httpReq)
	if errDo != nil {
		recordAPIResponseError(ctx, e.cfg, errDo, httpResp)
		return resp, errDo
	}
	data, readErr := func() ([]byte, error) {
		recordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone(), httpResp)
		if err := decodeCodexHTTPResponse(httpResp); err != nil {
			recordAPIResponseError(ctx, e.cfg, err, httpResp)
			return nil, err
		}
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("codex executor: close response body error: %v", errClose)
			}
		}()
		if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
			_, errHTTP := e.readCodexHTTPError(ctx, httpReq, httpResp, identityState)
			return nil, errHTTP
		}
		payload, errRead := readCodexResponseBody(httpResp.Body, maxCodexResponseBytes)
		if errRead != nil {
			recordAPIResponseError(ctx, e.cfg, errRead)
		}
		return payload, errRead
	}()
	if readErr != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return resp, errCtx
		}
		if statusCode := statusErrCode(readErr); statusCode != 0 {
			if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(
				ctx,
				replayScope,
				statusCode,
				[]byte(readErr.Error()),
			); errClearReplay != nil {
				log.Warn("codex reasoning replay cache delete failed")
			}
			return resp, readErr
		}
	}
	data = helps.RestoreCodexMultiAgentV2Response(data, prepared.OptimizedMultiAgentV2)
	data = applyCodexIdentityConfuseResponsePayload(data, identityState)
	appendAPIResponseChunk(ctx, e.cfg, data)

	recovered := newCodexNonStreamRecovery(req.Model)
	commentaryPhases := codexCommentaryPhases(ctx, opts)
	var streamErr error
	var terminalPayload []byte
	terminalType := ""
	nativeCompact := compaction.nativeAuto()
	var compactDone gjson.Result
	observedUsage := streamUsageBuffer{responsesUsage: true}
	sawOutput := false
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	remaining := data
events:
	for len(remaining) > 0 {
		frameLen := sseFrameLen(remaining)
		if frameLen == 0 {
			if len(bytes.TrimSpace(remaining)) > 0 {
				streamErr = statusErr{
					code: http.StatusBadGateway,
					msg:  "codex executor: upstream stream ended with incomplete SSE frame",
				}
			}
			break
		}
		frame := remaining[:frameLen]
		remaining = remaining[frameLen:]
		eventData, hasData, valid := sseDataPayload(frame)
		if !hasData {
			continue
		}
		if !valid {
			streamErr = statusErr{
				code: http.StatusBadGateway,
				msg:  "codex executor: upstream returned malformed stream data",
			}
			break
		}
		if bytes.Equal(eventData, []byte("[DONE]")) {
			continue
		}

		eventData = normalizeCodexCompletionEvent(eventData)
		eventData = helps.RestoreCodexMultiAgentV2Response(eventData, prepared.OptimizedMultiAgentV2)
		eventData = commentaryPhases.patch(eventData)
		observeResponseTokenEvent(ctx, eventData)
		reporter.observeResponseModel(eventData)
		observedUsage.observeOpenAIEvent(eventData)
		recovered.addEvent(eventData)
		if errEvent, ok := parseCodexEventError(eventData, httpResp.Header); ok {
			streamErr = codexStreamErrorAfterOutput(claudeGPTReplayError(ctx, eventData, errEvent), sawOutput)
			break
		}
		eventType := gjson.GetBytes(eventData, "type").String()
		sawOutput = sawOutput || codexOutputEvent(eventType, eventData)
		switch eventType {
		case "response.output_item.done":
			if nativeCompact && gjson.GetBytes(eventData, "item.type").Str == "compaction" {
				if compactDone.Exists() {
					streamErr = claudeGPTCompactionFailure()
					break events
				}
				compactDone = gjson.GetBytes(eventData, "item")
			}
			collectCodexOutputItemDone(eventData, outputItemsByIndex, &outputItemsFallback)
		case "response.completed", "response.incomplete":
			terminalType = eventType
			terminalPayload = eventData
			if !prepared.Native {
				terminalPayload = patchCodexCompletedOutput(
					eventData,
					outputItemsByIndex,
					outputItemsFallback,
				)
			}
			break events
		}
	}
	if nativeCompact && streamErr == nil {
		if ctx.Err() != nil {
			streamErr = ctx.Err()
		} else if readErr != nil || len(terminalPayload) == 0 {
			streamErr = claudeGPTCompactionFailure()
		} else {
			terminalPayload, streamErr = compaction.claude.complete(terminalPayload, compaction.scope, compactDone)
		}
	}
	if streamErr != nil {
		recordAPIResponseError(ctx, e.cfg, streamErr)
		reporter.publishFailureWithDetail(ctx, observedUsage.detail, streamErr)
		if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(
			ctx,
			replayScope,
			statusErrCode(streamErr),
			[]byte(streamErr.Error()),
		); errClearReplay != nil {
			log.Warn("codex reasoning replay cache delete failed")
		}
		return resp, streamErr
	}
	if len(terminalPayload) == 0 && readErr == nil && !codexSIWCSelected(ctx) && !compaction.generating() {
		terminalPayload, _ = recovered.completedPayload()
		terminalType = "response.completed"
	}
	if len(terminalPayload) > 0 {
		var param any
		out := sdktranslator.TranslateNonStream(
			ctx, to, cliproxyexecutor.ResponseFormatOrSource(opts), req.Model, originalPayload, body,
			applyCodexIdentityExposeResponsePayload(terminalPayload, identityState), &param,
		)
		if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil ||
			len(out) == 0 {
			if errTranslate == nil {
				errTranslate = markResponseStarted(
					statusErr{
						code: http.StatusBadGateway, msg: "upstream response translation returned an empty payload",
					},
				)
			}
			recordAPIResponseError(ctx, e.cfg, errTranslate)
			reporter.publishFailureWithDetail(ctx, observedUsage.detail, errTranslate)
			return resp, errTranslate
		}
		if compaction != nil && compaction.summary {
			out, err = compaction.complete(terminalType, out)
			if err != nil {
				recordAPIResponseError(ctx, e.cfg, err)
				reporter.publishFailureWithDetail(ctx, observedUsage.detail, err)
				return resp, err
			}
		} else if !nativeCompact && terminalType == "response.completed" {
			prepared.persistent.RememberToolCall(ctx, terminalPayload)
			cacheCodexReasoningReplayFromCompleted(ctx, replayScope, terminalPayload)
		}
		if detail, ok := observedUsage.detailValue(); ok {
			reporter.publish(ctx, detail)
		}
		reporter.ensurePublished(ctx)
		publishCodexImageToolUsage(ctx, reporter, body, terminalPayload, outputItemsByIndex, outputItemsFallback)
		resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
		return resp, nil
	}
	incomplete := newCodexIncompleteStreamError()
	reporter.publishFailureWithDetail(ctx, observedUsage.detail, incomplete)
	return resp, incomplete
}

func (e *codexExecutor) executeCompact(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp cliproxyexecutor.Response, err error) {
	ctx, baseModel, apiKey, baseURL, err := e.prepareCodexResponsesRoute(ctx, auth, &req, &opts)
	if err != nil {
		return resp, err
	}

	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)
	defer func() { err = codexRequestPartitionError(ctx, err) }()

	from := opts.SourceFormat
	to := sdktranslator.FromString("openai-response")
	originalPayload := originalRequestPayload(req, opts)
	originalTranslated, body, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, false,
		helps.APIKeyModelIsCompat(req), &req,
	)
	if err != nil {
		return resp, err
	}
	body, _, err = applyCodexRequestThinking(ctx, auth, req, opts, body, originalPayload, to, e.Identifier())
	if err != nil {
		return resp, err
	}

	requestedModel := payloadRequestedModel(opts, req.Model)
	body = helps.SetStringIfDifferent(body, "model", baseModel)
	body, _ = sjson.DeleteBytes(body, "stream")
	body = normalizeCodexInstructions(body, helps.IsNativeCodexRequest(req.Payload, opts))
	prepared := codexResponsesBodyResult{
		auth: auth, Body: body, OriginalPayload: originalPayload, Native: helps.IsNativeCodexRequest(req.Payload, opts),
		baseModel: baseModel, requestedModel: requestedModel, from: from,
		originalTranslated: bytes.Clone(originalTranslated),
	}
	finalize := codexPayloadFinalizer(ctx, e.cfg, &prepared, &req, opts, e.Identifier())

	url := strings.TrimSuffix(baseURL, "/") + "/responses/compact"
	// noinspection DuplicatedCode
	httpReq, upstreamBody, identityState, err := e.cacheHelper(
		ctx, from, url, auth, req, originalPayload, body, finalize, opts.Headers,
	)
	if err != nil {
		return resp, err
	}
	body = upstreamBody
	optimizedMultiAgentV2 := prepared.OptimizedMultiAgentV2
	reporter.setTranslatedReasoningEffort(body, to.String())
	e.applyResponseHeaders(httpReq, auth, apiKey, false, body, &identityState, opts)
	if err := e.compressCodexHTTPRequest(httpReq, body); err != nil {
		return resp, err
	}
	recordUpstreamRequest(ctx, e.cfg, url, httpReq.Header.Clone(), upstreamBody, e.Identifier(), auth)
	httpResp, err := e.sendCodexResponsesRequest(ctx, auth, httpReq)
	if err != nil {
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
	}()
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		_, err = e.readCodexHTTPError(ctx, httpReq, httpResp, identityState)
		return resp, err
	}
	data, err := readCodexResponseBody(httpResp.Body, maxCodexResponseBytes)
	if err != nil {
		appendAPIResponseChunk(ctx, e.cfg, applyCodexIdentityConfuseResponsePayload(data, identityState))
		recordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	data = helps.RestoreCodexMultiAgentV2Response(data, optimizedMultiAgentV2)
	data = applyCodexIdentityConfuseResponsePayload(data, identityState)
	appendAPIResponseChunk(ctx, e.cfg, data)
	var param any
	out := sdktranslator.TranslateNonStream(
		ctx, to, cliproxyexecutor.ResponseFormatOrSource(opts), req.Model, originalPayload, body,
		applyCodexIdentityExposeResponsePayload(data, identityState), &param,
	)
	if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil || len(out) == 0 {
		if errTranslate == nil {
			errTranslate = markResponseStarted(
				statusErr{
					code: http.StatusBadGateway, msg: "upstream response translation returned an empty payload",
				},
			)
		}
		recordAPIResponseError(ctx, e.cfg, errTranslate)
		detail := parseOpenAIUsage(data)
		reporter.publishFailureWithDetail(ctx, detail, errTranslate)
		return resp, errTranslate
	}
	observeResponseTokenEvent(ctx, data)
	reporter.observeResponseModel(data)
	reporter.publish(ctx, parseOpenAIUsage(data))
	reporter.ensurePublished(ctx)
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}

func (e *codexExecutor) ExecuteStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (resp *cliproxyexecutor.StreamResult, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{
			code: http.StatusBadRequest,
			msg:  "streaming not supported for /responses/compact",
		}
	}
	if err := codexImageRouteError(e.cfg, auth, req, opts); err != nil {
		return resp, err
	}
	if isCodexOpenAIImageRequest(opts) {
		return e.executeOpenAIImageStream(ctx, auth, req, opts)
	}
	if codexPublicImageResponsesRequest(req, opts) {
		return e.executeDirectOpenAIImageStream(ctx, auth, req, opts, "/responses")
	}
	ctx, baseModel, apiKey, baseURL, err := e.prepareCodexResponsesRoute(ctx, auth, &req, &opts)
	if err != nil {
		return resp, err
	}
	if codexCompactionFromContext(ctx).generating() {
		return e.streamLocalCompaction(ctx, auth, req, opts, baseModel, apiKey, baseURL)
	}

	reporter := newUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)
	defer func() { err = codexRequestPartitionError(ctx, err) }()

	from := opts.SourceFormat
	to := sdktranslator.FromString("codex")
	ctx = e.withCodexCommentary(ctx, auth, req, opts, baseModel, baseURL)
	prepared, err := codexResponsesBody(
		ctx, e.cfg, auth, baseModel, req.Model, e.Identifier(), from, opts, req, true, true,
	)
	if err != nil {
		return nil, err
	}
	finalize := codexPayloadFinalizer(ctx, e.cfg, &prepared, &req, opts, e.Identifier())
	body, err := finalize(prepared.Body)
	if err != nil {
		return nil, err
	}
	ctx = codexCommentaryAfterModelSelection(ctx, baseModel, body)
	originalPayload := prepared.OriginalPayload
	body, replayScope, errReplay := applyCodexReasoningReplayCacheRequired(ctx, auth, from, req, opts, body)
	if errReplay != nil {
		return nil, errReplay
	}
	isGrokClient := grokbuild.IsGrokClientContext(ctx, opts.Headers)

	httpReq, upstreamBody, identityState, err := e.prepareCodexResponsesHTTPRequest(
		ctx, auth, req, opts, baseURL, apiKey, originalPayload, body, reporter,
	)
	if err != nil {
		return nil, err
	}
	body = upstreamBody

	httpResp, err := e.sendCodexResponsesRequest(ctx, auth, httpReq)
	if err != nil {
		return nil, err
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		data, errHTTP := e.readCodexHTTPError(ctx, httpReq, httpResp, identityState)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
		if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(
			ctx, replayScope, httpResp.StatusCode, data,
		); errClearReplay != nil {
			log.Warn("codex reasoning replay cache delete failed")
		}
		return nil, errHTTP
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("codex executor: close response body error: %v", errClose)
			}
		}()
		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(nil, 52_428_800) // 50MB
		scanner.Split(scanSSEFrame)
		var param any
		inputTokensHandled := from != sdktranslator.FormatClaude ||
			cliproxyexecutor.ResponseFormatOrSource(opts) != sdktranslator.FormatClaude
		var finalClaudeFormat gjson.Result
		if !inputTokensHandled {
			finalClaudeFormat = gjson.GetBytes(upstreamBody, "text.format")
		}
		recovered := newCodexNonStreamRecovery(req.Model)
		outputItemsByIndex := make(map[int64][]byte)
		var outputItemsFallback [][]byte
		var terminalUsagePayload []byte
		var prelude codexStreamPrelude
		observedUsage := streamUsageBuffer{responsesUsage: true}
		sawTerminal, sawOutput := false, false
		for scanner.Scan() {
			frame := applyCodexIdentityConfuseResponsePayload(bytes.Clone(scanner.Bytes()), identityState)
			if len(bytes.TrimSpace(frame)) == 0 {
				continue
			}
			appendAPIResponseChunk(ctx, e.cfg, frame)
			if !isCompleteSSEFrame(frame) {
				errIncomplete := statusErr{
					code: http.StatusBadGateway,
					msg:  "codex executor: upstream stream ended with incomplete SSE frame",
				}
				recordAPIResponseError(ctx, e.cfg, errIncomplete)
				reporter.publishFailureWithDetail(ctx, observedUsage.detail, errIncomplete)
				_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errIncomplete})
				return
			}

			if transformed, ok := grokbuild.TransformKeepaliveSSEFrame(frame, isGrokClient); ok {
				frame = transformed
			} else if !grokbuild.IsKeepaliveSSEFrame(frame) {
				eventData, hasData, valid := sseDataPayload(frame)
				if hasData {
					if !valid {
						errMalformed := statusErr{
							code: http.StatusBadGateway,
							msg:  "codex executor: upstream returned malformed stream data",
						}
						recordAPIResponseError(ctx, e.cfg, errMalformed)
						reporter.publishFailureWithDetail(ctx, observedUsage.detail, errMalformed)
						_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errMalformed})
						return
					}
					if !bytes.Equal(eventData, []byte("[DONE]")) {
						eventData = normalizeCodexCompletionEvent(eventData)
						eventData = helps.RestoreCodexMultiAgentV2Response(eventData, prepared.OptimizedMultiAgentV2)
						observedUsage.observeOpenAIEvent(eventData)
						recovered.addEvent(eventData)
						if errEvent, ok := parseCodexEventError(eventData, httpResp.Header); ok {
							if !isCodexBillingQuotaError(eventData) && !prelude.flush(ctx, out) {
								reporter.publishFailureWithDetail(ctx, observedUsage.detail, ctx.Err())
								return
							}
							errEvent = claudeGPTReplayError(ctx, eventData, errEvent)
							errEvent = codexStreamErrorAfterOutput(errEvent, sawOutput)
							if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(
								ctx,
								replayScope,
								statusErrCode(errEvent),
								[]byte(errEvent.Error()),
							); errClearReplay != nil {
								log.Warn("codex reasoning replay cache delete failed")
							}
							recordAPIResponseError(ctx, e.cfg, errEvent)
							reporter.publishFailureWithDetail(ctx, observedUsage.detail, errEvent)
							_ = sendStreamChunk(
								ctx, out, cliproxyexecutor.StreamChunk{Err: codexRequestPartitionError(ctx, errEvent)},
							)
							return
						}
						observeResponseTokenEvent(ctx, eventData)
						reporter.observeResponseModel(eventData)
						eventType := gjson.GetBytes(eventData, "type").String()
						sawOutput = sawOutput || codexOutputEvent(eventType, eventData)
						switch eventType {
						case "response.output_item.done":
							collectCodexOutputItemDone(eventData, outputItemsByIndex, &outputItemsFallback)
						case "response.completed", "response.incomplete":
							sawTerminal = true
							if !prepared.Native {
								eventData = patchCodexCompletedOutput(
									eventData,
									outputItemsByIndex,
									outputItemsFallback,
								)
							}
							terminalUsagePayload = bytes.Clone(eventData)
						}
					}
					frame = encodeCodexHTTPEvent(eventData)
				}
			}

			chunks := sdktranslator.TranslateStream(
				ctx, to, cliproxyexecutor.ResponseFormatOrSource(opts), req.Model, originalPayload, body,
				applyCodexIdentityExposeResponsePayload(frame, identityState), &param,
			)
			chunks = estimateClaudeStreamInputTokens(
				ctx, chunks, originalPayload, &inputTokensHandled, finalClaudeFormat,
			)
			if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil {
				recordAPIResponseError(ctx, e.cfg, errTranslate)
				reporter.publishFailureWithDetail(ctx, observedUsage.detail, errTranslate)
				_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errTranslate})
				return
			}
			if !sawOutput && !sawTerminal && prelude.hold(len(frame), chunks) {
				continue
			}
			if !prelude.flush(ctx, out) || !sendStreamPayloads(ctx, out, chunks) {
				errSend := ctx.Err()
				recordAPIResponseError(ctx, e.cfg, errSend)
				reporter.publishFailureWithDetail(ctx, observedUsage.detail, errSend)
				return
			}
			if sawTerminal {
				if gjson.GetBytes(terminalUsagePayload, "type").String() == "response.completed" {
					prepared.persistent.RememberToolCall(ctx, terminalUsagePayload)
					cacheCodexReasoningReplayFromCompleted(ctx, replayScope, terminalUsagePayload)
				}
				if !observedUsage.publish(ctx, reporter) {
					reporter.ensurePublished(ctx)
				}
				publishCodexImageToolUsage(
					ctx, reporter, body, terminalUsagePayload, outputItemsByIndex, outputItemsFallback,
				)
				return
			}
		}
		if !prelude.flush(ctx, out) {
			reporter.publishFailureWithDetail(ctx, observedUsage.detail, ctx.Err())
			return
		}
		if errScan := scanner.Err(); errScan != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				reporter.publishFailureWithDetail(ctx, observedUsage.detail, errCtx)
				return
			}
			recordAPIResponseError(ctx, e.cfg, errScan)
			streamErr := newCodexIncompleteStreamError()
			reporter.publishFailureWithDetail(ctx, observedUsage.detail, streamErr)
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: streamErr})
			return
		}
		if !sawTerminal {
			if recoveredPayload, ok := recovered.completedPayload(); ok && !codexSIWCSelected(ctx) {
				translated := sdktranslator.TranslateStream(
					ctx,
					to,
					cliproxyexecutor.ResponseFormatOrSource(opts),
					req.Model,
					originalPayload,
					body,
					applyCodexIdentityExposeResponsePayload(
						encodeCodexHTTPEvent(recoveredPayload),
						identityState,
					),
					&param,
				)
				translated = estimateClaudeStreamInputTokens(
					ctx,
					translated,
					originalPayload,
					&inputTokensHandled,
					finalClaudeFormat,
				)
				if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil {
					recordAPIResponseError(ctx, e.cfg, errTranslate)
					reporter.publishFailureWithDetail(ctx, observedUsage.detail, errTranslate)
					_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errTranslate})
					return
				}
				for i := range translated {
					if !sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Payload: translated[i]}) {
						errSend := ctx.Err()
						if errSend == nil {
							errSend = context.Canceled
						}
						recordAPIResponseError(ctx, e.cfg, errSend)
						reporter.publishFailureWithDetail(ctx, observedUsage.detail, errSend)
						return
					}
				}
				prepared.persistent.RememberToolCall(ctx, recoveredPayload)
				cacheCodexReasoningReplayFromCompleted(ctx, replayScope, recoveredPayload)
				if !observedUsage.publish(ctx, reporter) {
					reporter.ensurePublished(ctx)
				}
				return
			}
			streamEOFErr := newCodexIncompleteStreamError()
			recordAPIResponseError(ctx, e.cfg, streamEOFErr)
			reporter.publishFailureWithDetail(ctx, observedUsage.detail, streamEOFErr)
			_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: streamEOFErr})
			return
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

func (e *codexExecutor) CountTokens(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	opts.CountTokens = true
	baseModel, token, endpoint := codexResolveBase(auth, req.Model)
	var err error
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse && e.siwcBinding(auth) &&
		helps.MayHaveCodexPersistent(req.Payload) {
		ctx, baseModel, token, endpoint, err = e.codexResponsesRoute(ctx, auth, req, opts)
		if err != nil {
			return cliproxyexecutor.Response{}, err
		}
	}
	ctx, err = e.prepareCodexCompaction(ctx, auth, &req, &opts, baseModel, endpoint, token)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	from := opts.SourceFormat
	to := sdktranslator.FromString("codex")
	if from == sdktranslator.FormatClaude {
		if _, _, _, baseURL, routeErr := e.codexResponsesRoute(ctx, auth, req, opts); routeErr == nil {
			ctx = e.withCodexCommentary(ctx, auth, req, opts, baseModel, baseURL)
		}
	}
	prepared, err := codexResponsesBody(
		ctx, e.cfg, auth, baseModel, req.Model, e.Identifier(), from, opts, req, false, false,
	)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	body := prepared.Body
	enc, err := tokenizerForCodexModel(gjson.GetBytes(body, "model").String())
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("codex executor: tokenizer init failed: %w", err)
	}

	count, err := countCodexInputTokens(enc, body)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("codex executor: token counting failed: %w", err)
	}

	usageJSON := fmt.Sprintf(
		`{"response":{"usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d}}}`, count, count,
	)
	translated := sdktranslator.TranslateTokenCount(
		ctx, to, cliproxyexecutor.ResponseFormatOrSource(opts), count, []byte(usageJSON),
	)
	return cliproxyexecutor.Response{Payload: translated}, nil
}

func tokenizerForCodexModel(model string) (tokenizer.Codec, error) {
	sanitized := strings.ToLower(strings.TrimSpace(model))
	switch {
	case sanitized == "":
		return tokenizer.Get(tokenizer.Cl100kBase)
	case sanitized == "gpt-6", strings.HasPrefix(sanitized, "gpt-6."), strings.HasPrefix(sanitized, "gpt-6-"):
		return tokenizer.Get(tokenizer.O200kBase)
	case strings.HasPrefix(sanitized, "gpt-5"):
		return tokenizer.ForModel(tokenizer.GPT5)
	case strings.HasPrefix(sanitized, "gpt-4.1"):
		return tokenizer.ForModel(tokenizer.GPT41)
	case strings.HasPrefix(sanitized, "gpt-4o"):
		return tokenizer.ForModel(tokenizer.GPT4o)
	case strings.HasPrefix(sanitized, "gpt-4"):
		return tokenizer.ForModel(tokenizer.GPT4)
	case strings.HasPrefix(sanitized, "gpt-3.5"), strings.HasPrefix(sanitized, "gpt-3"):
		return tokenizer.ForModel(tokenizer.GPT35Turbo)
	default:
		return tokenizer.Get(tokenizer.Cl100kBase)
	}
}

func countCodexInputTokens(enc tokenizer.Codec, body []byte) (int64, error) {
	if enc == nil {
		return 0, fmt.Errorf("encoder is nil")
	}
	if len(body) == 0 {
		return 0, nil
	}

	root := gjson.ParseBytes(body)
	var segments []string

	if inst := strings.TrimSpace(root.Get("instructions").String()); inst != "" {
		segments = append(segments, inst)
	}

	inputItems := root.Get("input")
	if inputItems.Type == gjson.String {
		if text := strings.TrimSpace(inputItems.String()); text != "" {
			segments = append(segments, text)
		}
	} else if inputItems.IsArray() {
		arr := inputItems.Array()
		for i := range arr {
			item := arr[i]
			kind := item.Get("type").String()
			if kind == "" && item.Get("role").Type == gjson.String {
				kind = "message"
			}
			switch kind {
			case "message":
				content := item.Get("content")
				if content.Type == gjson.String {
					if text := strings.TrimSpace(content.Str); text != "" {
						segments = append(segments, text)
					}
				} else if content.IsArray() {
					for _, part := range content.Array() {
						if text := strings.TrimSpace(part.Get("text").String()); text != "" {
							segments = append(segments, text)
						}
					}
				}
			case "function_call":
				if name := strings.TrimSpace(item.Get("name").String()); name != "" {
					segments = append(segments, name)
				}
				if args := strings.TrimSpace(item.Get("arguments").String()); args != "" {
					segments = append(segments, args)
				}
			case "function_call_output":
				if out := strings.TrimSpace(item.Get("output").String()); out != "" {
					segments = append(segments, out)
				}
			default:
				if text := strings.TrimSpace(item.Get("text").String()); text != "" {
					segments = append(segments, text)
				}
			}
		}
	}

	tools := root.Get("tools")
	if tools.IsArray() {
		toolArray := tools.Array()
		for i := range toolArray {
			tool := toolArray[i]
			if name := strings.TrimSpace(tool.Get("name").String()); name != "" {
				segments = append(segments, name)
			}
			if desc := strings.TrimSpace(tool.Get("description").String()); desc != "" {
				segments = append(segments, desc)
			}
			if params := tool.Get("parameters"); params.Exists() {
				val := params.Raw
				if params.Type == gjson.String {
					val = params.String()
				}
				if trimmed := strings.TrimSpace(val); trimmed != "" {
					segments = append(segments, trimmed)
				}
			}
		}
	}

	textFormat := root.Get("text.format")
	if textFormat.Exists() {
		if name := strings.TrimSpace(textFormat.Get("name").String()); name != "" {
			segments = append(segments, name)
		}
		if schema := textFormat.Get("schema"); schema.Exists() {
			val := schema.Raw
			if schema.Type == gjson.String {
				val = schema.String()
			}
			if trimmed := strings.TrimSpace(val); trimmed != "" {
				segments = append(segments, trimmed)
			}
		}
	}

	text := strings.Join(segments, "\n")
	if text == "" {
		return 0, nil
	}

	count, err := enc.Count(text)
	if err != nil {
		return 0, err
	}
	return int64(count), nil
}

func (e *codexExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("codex executor: refresh called")
	if refreshed, handled, err := refreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return nil, statusErr{code: 500, msg: "codex executor: auth is nil"}
	}
	var refreshToken string
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["refresh_token"].(string); ok && v != "" {
			refreshToken = v
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	supplementalOnly := cliproxyauth.IsSupplementalAuthRefresh(ctx)
	refreshOuter := !supplementalOnly && refreshToken != ""
	refreshSIWC := e.shouldRefreshSIWC(time.Now(), auth)
	if !refreshOuter && !refreshSIWC {
		if supplementalOnly {
			return nil, errors.New("SIWC authorization is not due to renew")
		}
		return auth, nil
	}
	svc := codexauth.NewAuth(e.cfg, newProxyAwareHTTPClient(ctx, e.cfg, auth, 30*time.Second))
	var td *codexauth.TokenData
	var outerErr error
	if refreshOuter {
		td, outerErr = svc.RefreshTokensWithRetry(ctx, refreshToken, 3)
	}
	var secondary *codexauth.SIWCTokenData
	var secondaryErr error
	if refreshSIWC {
		secondary, secondaryErr = svc.RefreshSIWCTokensWithRetry(ctx, codexauth.SIWCFromMetadata(auth.Metadata), 3)
		if secondaryErr != nil {
			secondaryErr = codexSIWCRenewalError{cause: secondaryErr}
		}
	}
	if td == nil && secondary == nil {
		outerDeferred := errors.Is(outerErr, authfile.ErrRefreshDeferred) && codexauth.IsRefreshPreSendError(outerErr)
		secondaryDeferred := errors.Is(
			secondaryErr, authfile.ErrRefreshDeferred,
		) && codexauth.IsRefreshPreSendError(secondaryErr)
		if outerDeferred && secondaryErr != nil && !secondaryDeferred {
			return nil, secondaryErr
		}
		if secondaryDeferred && outerErr != nil && !outerDeferred {
			return nil, outerErr
		}
		return nil, errors.Join(outerErr, secondaryErr)
	}
	if outerErr != nil || secondaryErr != nil {
		log.WithError(errors.Join(outerErr, secondaryErr)).Warn("Codex renewal completed for only one authorization")
	}
	auth = auth.Clone()
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	if secondary != nil {
		partition, _ := auth.Metadata["siwc"].(map[string]any)
		updated := make(map[string]any, len(partition))
		maps.Copy(updated, partition)
		maps.Copy(updated, secondary.Metadata())
		auth.Metadata["siwc"] = updated
	}
	if td == nil {
		if storage, ok := auth.Storage.(*codexauth.TokenStorage); ok && storage != nil {
			updatedStorage := *storage
			updatedStorage.Metadata = auth.Metadata
			auth.Storage = &updatedStorage
		}
		return auth, nil
	}
	if td.IDToken != "" {
		auth.Metadata["id_token"] = td.IDToken
	}
	auth.Metadata["access_token"] = td.AccessToken
	if td.RefreshToken != "" {
		auth.Metadata["refresh_token"] = td.RefreshToken
	}
	if td.AccountID != "" {
		auth.Metadata["account_id"] = td.AccountID
	}
	planType := strings.TrimSpace(td.PlanType)
	if planType == "" {
		planType = codexauth.DefaultPlanType
	}
	auth.Metadata["plan_type"] = planType
	auth.Metadata["email"] = td.Email
	// Use unified key in files
	auth.Metadata["expired"] = td.Expire
	auth.Metadata["type"] = "codex"
	now := time.Now().Format(time.RFC3339)
	auth.Metadata["last_refresh"] = now
	attributes := make(map[string]string, len(auth.Attributes)+1)
	maps.Copy(attributes, auth.Attributes)
	attributes["plan_type"] = planType
	auth.Attributes = attributes
	if storage, ok := auth.Storage.(*codexauth.TokenStorage); ok && storage != nil {
		updatedStorage := *storage
		if td.IDToken != "" {
			updatedStorage.IDToken = td.IDToken
		}
		updatedStorage.AccessToken = td.AccessToken
		if td.RefreshToken != "" {
			updatedStorage.RefreshToken = td.RefreshToken
		}
		if td.AccountID != "" {
			updatedStorage.AccountID = td.AccountID
		}
		updatedStorage.Email = td.Email
		updatedStorage.Expire = td.Expire
		updatedStorage.LastRefresh = now
		updatedStorage.PlanType = planType
		updatedStorage.Metadata = auth.Metadata
		auth.Storage = &updatedStorage
	}
	return auth, nil
}

type codexIdentityConfuseState struct {
	enabled                bool
	authID                 string
	originalPromptCacheKey string
	promptCacheKey         string
	turnIDs                []codexIdentityReplacement
}

type codexIdentityReplacement struct {
	original string
	confused string
}

func applyCodexIdentityConfuseBody(
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	userPayload []byte,
	rawJSON []byte,
	configuredPromptCache ...bool,
) ([]byte, codexIdentityConfuseState) {
	if !codexIdentityConfuseEnabled(cfg) || auth == nil || strings.TrimSpace(auth.ID) == "" ||
		len(rawJSON) == 0 {
		return rawJSON, codexIdentityConfuseState{}
	}

	state := codexIdentityConfuseState{enabled: true, authID: strings.TrimSpace(auth.ID)}
	if promptCacheKey := cliproxysession.NormalizeExplicitID(
		gjson.GetBytes(
			userPayload, "prompt_cache_key",
		).String(),
	); promptCacheKey != "" && !(len(configuredPromptCache) > 0 && configuredPromptCache[0]) {
		state.originalPromptCacheKey = promptCacheKey
		cacheIdentity := cliproxysession.NormalizeExplicitID(
			gjson.GetBytes(rawJSON, "prompt_cache_key").String(),
		)
		if cacheIdentity == "" {
			cacheIdentity = promptCacheKey
		}
		state.promptCacheKey = codexIdentityConfuseUUID(
			auth.ID, "prompt-cache",
			codexPromptCacheModelName(gjson.GetBytes(rawJSON, "model").String())+"\x00"+cacheIdentity,
		)
		rawJSON = helps.SetStringIfDifferent(rawJSON, "prompt_cache_key", state.promptCacheKey)
	}
	if installationID := strings.TrimSpace(
		gjson.GetBytes(
			userPayload, "client_metadata.x-codex-installation-id",
		).String(),
	); installationID != "" {
		rawJSON, _ = sjson.SetBytes(
			rawJSON, "client_metadata.x-codex-installation-id",
			codexIdentityConfuseUUID(auth.ID, "installation", installationID),
		)
	}
	if turnMetadata := strings.TrimSpace(
		gjson.GetBytes(
			rawJSON, "client_metadata.x-codex-turn-metadata",
		).String(),
	); turnMetadata != "" {
		rawJSON, _ = sjson.SetBytes(
			rawJSON, "client_metadata.x-codex-turn-metadata",
			applyCodexTurnMetadataIdentityConfuse(turnMetadata, &state),
		)
	}
	if state.promptCacheKey != "" {
		if windowID := strings.TrimSpace(
			gjson.GetBytes(
				rawJSON, "client_metadata.x-codex-window-id",
			).String(),
		); windowID != "" {
			rawJSON, _ = sjson.SetBytes(rawJSON, "client_metadata.x-codex-window-id", state.promptCacheKey+":0")
		}
	}

	return rawJSON, state
}

func applyCodexIdentityConfuseHeaders(headers http.Header, state *codexIdentityConfuseState) {
	if headers == nil || state == nil || !state.enabled {
		return
	}
	if rawTurnMetadata := strings.TrimSpace(headers.Get("X-Codex-Turn-Metadata")); rawTurnMetadata != "" {
		headers.Set("X-Codex-Turn-Metadata", applyCodexTurnMetadataIdentityConfuse(rawTurnMetadata, state))
	}
	if state.promptCacheKey == "" {
		return
	}
	setCodexSessionHeader(headers, state.promptCacheKey)
	if headerValueCaseInsensitive(headers, "Conversation_id") != "" {
		headers.Set("Conversation_id", state.promptCacheKey)
	}
	headers.Set("X-Client-Request-Id", state.promptCacheKey)
	headers.Set("Thread-Id", state.promptCacheKey)
	headers.Set("X-Codex-Window-Id", state.promptCacheKey+":0")
}

func applyCodexTurnMetadataIdentityConfuse(rawTurnMetadata string, state *codexIdentityConfuseState) string {
	updatedTurnMetadata := rawTurnMetadata
	if state == nil || !state.enabled {
		return updatedTurnMetadata
	}
	if state.promptCacheKey != "" && gjson.Get(rawTurnMetadata, "prompt_cache_key").Exists() {
		updatedTurnMetadata, _ = sjson.Set(updatedTurnMetadata, "prompt_cache_key", state.promptCacheKey)
	} else if state.promptCacheKey != "" && state.originalPromptCacheKey != "" {
		updatedTurnMetadata = strings.ReplaceAll(
			updatedTurnMetadata, state.originalPromptCacheKey, state.promptCacheKey,
		)
	}
	if turnID := strings.TrimSpace(gjson.Get(rawTurnMetadata, "turn_id").String()); turnID != "" {
		updatedTurnMetadata, _ = sjson.Set(updatedTurnMetadata, "turn_id", state.confuseTurnID(turnID))
	}
	if state.promptCacheKey != "" && gjson.Get(rawTurnMetadata, "window_id").Exists() {
		updatedTurnMetadata, _ = sjson.Set(updatedTurnMetadata, "window_id", state.promptCacheKey+":0")
	}
	return updatedTurnMetadata
}

func applyCodexIdentityConfuseResponsePayload(payload []byte, state codexIdentityConfuseState) []byte {
	payload = replaceCodexIdentityResponsePayload(payload, state.originalPromptCacheKey, state.promptCacheKey)
	for _, turnID := range state.turnIDs {
		payload = replaceCodexIdentityResponsePayload(payload, turnID.original, turnID.confused)
	}
	return payload
}

func applyCodexIdentityExposeResponsePayload(payload []byte, state codexIdentityConfuseState) []byte {
	payload = replaceCodexIdentityResponsePayload(payload, state.promptCacheKey, state.originalPromptCacheKey)
	for _, turnID := range state.turnIDs {
		payload = replaceCodexIdentityResponsePayload(payload, turnID.confused, turnID.original)
	}
	return payload
}

func (state *codexIdentityConfuseState) confuseTurnID(turnID string) string {
	turnID = strings.TrimSpace(turnID)
	if state == nil || !state.enabled || strings.TrimSpace(state.authID) == "" || turnID == "" {
		return turnID
	}
	for _, replacement := range state.turnIDs {
		if replacement.original == turnID || replacement.confused == turnID {
			return replacement.confused
		}
	}
	confusedTurnID := codexIdentityConfuseUUID(state.authID, "turn", turnID)
	state.turnIDs = append(state.turnIDs, codexIdentityReplacement{original: turnID, confused: confusedTurnID})
	return confusedTurnID
}

func replaceCodexIdentityResponsePayload(payload []byte, from string, to string) []byte {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if len(payload) == 0 || from == "" || to == "" || from == to || !bytes.Contains(payload, []byte(from)) {
		return payload
	}
	return bytes.ReplaceAll(payload, []byte(from), []byte(to))
}

func codexIdentityConfuseEnabled(cfg *config.Config) bool {
	if cfg == nil || !cfg.Codex.IdentityConfuse {
		return false
	}
	strategy := strings.ToLower(strings.TrimSpace(cfg.Routing.Strategy))
	return cfg.Routing.SessionAffinity || strategy == "fill-first" || strategy == "fillfirst" ||
		strategy == "ff"
}

func codexIdentityConfuseUUID(authID string, kind string, value string) string {
	name := strings.Join(
		[]string{
			"cli-proxy-api", "codex", "identity-confuse", kind, strings.TrimSpace(authID), strings.TrimSpace(value),
		}, ":",
	)
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String()
}

func (e *codexExecutor) cacheHelper(
	ctx context.Context,
	from sdktranslator.Format,
	url string,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	userPayload []byte,
	rawJSON []byte,
	finalize func([]byte) ([]byte, error),
	headerSets ...http.Header,
) (*http.Request, []byte, codexIdentityConfuseState, error) {
	var requestHeaders http.Header
	if len(headerSets) > 0 {
		requestHeaders = headerSets[0]
	}
	if finalize != nil {
		var errFinalize error
		rawJSON, errFinalize = finalize(rawJSON)
		if errFinalize != nil {
			return nil, nil, codexIdentityConfuseState{}, errFinalize
		}
	}
	if codexSIWCSelected(ctx) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawJSON))
		return httpReq, rawJSON, codexIdentityConfuseState{}, err
	}
	rawJSON, cacheHeaders := applyCodexPromptCacheHeadersWithContext(ctx, from, req, rawJSON, requestHeaders, auth)
	rawJSON, identityState := applyCodexIdentityConfuseBody(
		e.cfg, auth, userPayload, rawJSON, req.Metadata[codexConfiguredPromptCacheMetadataKey] == true,
	)
	cacheID := strings.TrimSpace(gjson.GetBytes(rawJSON, "prompt_cache_key").String())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawJSON))
	if err != nil {
		return nil, nil, codexIdentityConfuseState{}, err
	}
	httpReq.Header = cacheHeaders
	if cacheID != "" {
		httpReq.Header.Set("Conversation_id", cacheID)
		setCodexSessionHeader(httpReq.Header, cacheID)
	}
	return httpReq, rawJSON, identityState, nil
}

func applyModelHeaderOverrides(headers http.Header, modelName string, provider ...string) map[string]string {
	if headers == nil {
		return nil
	}
	overrides := registry.ModelOverrideHeaders(modelName, provider...)
	if len(overrides) == 0 {
		return nil
	}
	for key, value := range overrides {
		headers.Set(key, value)
	}
	if strings.Contains(headers.Get("User-Agent"), "Mac OS") && codexSessionHeaderValue(headers) == "" {
		setCodexSessionHeader(headers, uuid.NewString())
	}
	return overrides
}

var imageGenToolJSON = []byte(`{"type":"image_generation","output_format":"png"}`)
var imageGenToolArrayJSON = []byte(`[{"type":"image_generation","output_format":"png"}]`)

func isCodexFreePlanAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.Attributes == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes["plan_type"]), "free")
}

func isImageGenerationFunctionTool(tool gjson.Result) bool {
	switch tool.Get("type").String() {
	case "function":
		return tool.Get("name").String() == "image_gen.imagegen"
	case "namespace":
		if tool.Get("name").String() != "image_gen" {
			return false
		}
		tools := tool.Get("tools")
		if !tools.IsArray() {
			return false
		}
		for _, nestedTool := range tools.Array() {
			if nestedTool.Get("type").String() == "function" && nestedTool.Get("name").String() == "imagegen" {
				return true
			}
		}
	}
	return false
}

func normalizeCodexParallelToolCalls(body []byte, headers http.Header) []byte {
	if isCodexResponsesLiteRequest(body, headers) {
		body = helps.SetBoolIfDifferent(body, "parallel_tool_calls", false)
		return body
	}
	return normalizeCodexParallelToolCallsForTools(body)
}

func normalizeCodexParallelToolCallsForTools(body []byte) []byte {
	if !gjson.GetBytes(body, "parallel_tool_calls").Exists() {
		return body
	}
	tools := gjson.GetBytes(body, "tools")
	if tools.Exists() && tools.IsArray() && len(tools.Array()) > 0 {
		return body
	}
	body, _ = sjson.DeleteBytes(body, "parallel_tool_calls")
	return body
}

func isCodexResponsesLiteRequest(body []byte, headers http.Header) bool {
	for key, values := range headers {
		if !strings.EqualFold(key, codexResponsesLiteHeader) {
			continue
		}
		for _, value := range values {
			if strings.EqualFold(strings.TrimSpace(value), "true") {
				return true
			}
		}
	}
	value := gjson.GetBytes(body, codexResponsesLiteMetadata)
	if !value.Exists() {
		return false
	}
	return value.Type == gjson.True || value.Type == gjson.String && strings.EqualFold(
		strings.TrimSpace(value.String()), "true",
	)
}

func codexSkipsHostedImageTool(model string) bool {
	name := strings.ToLower(strings.TrimSpace(thinking.ParseSuffix(model).ModelName))
	return strings.HasPrefix(name[strings.LastIndexByte(name, '/')+1:], "muse-")
}

func ensureImageGenerationTool(
	body []byte,
	baseModel string,
	auth *cliproxyauth.Auth,
	headers http.Header,
) []byte {
	if isCodexResponsesLiteRequest(body, headers) {
		return body
	}
	if strings.HasSuffix(baseModel, "spark") || codexSkipsHostedImageTool(baseModel) ||
		codexSkipsHostedImageTool(gjson.GetBytes(body, "model").Str) {
		return body
	}
	if isCodexFreePlanAuth(auth) {
		return body
	}

	tools := gjson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() {
		body, _ = sjson.SetRawBytes(body, "tools", imageGenToolArrayJSON)
		return body
	}
	for _, tool := range tools.Array() {
		if tool.Get("type").String() == "image_generation" || isImageGenerationFunctionTool(tool) {
			return body
		}
	}
	body, _ = sjson.SetRawBytes(body, "tools.-1", imageGenToolJSON)
	return body
}

func applyCodexHeaders(
	r *http.Request,
	auth *cliproxyauth.Auth,
	token string,
	stream bool,
	cfg *config.Config,
	clientHeaders ...http.Header,
) {
	var identityHeaders http.Header
	var customHeaderSource http.Header
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		customHeaderSource = clientHeaders[0]
		identityHeaders = trustedCodexClientHeaders(customHeaderSource, codexCloakingDisabled(cfg, auth))
	} else if ginCtx, ok := util.GinContextValue(r.Context()).(*gin.Context); ok &&
		ginCtx !=
			nil &&
		ginCtx.Request !=
			nil {
		customHeaderSource = ginCtx.Request.Header
		identityHeaders = trustedCodexClientHeaders(customHeaderSource, codexCloakingDisabled(cfg, auth))
	}
	applyCodexHeadersFromSources(r, auth, token, stream, cfg, identityHeaders, customHeaderSource)
}

// applyCodexDirectImageHeaders sets Codex upstream headers for direct /images/* calls.
// Downstream client User-Agent values are not forwarded to reduce Cloudflare 1010 blocks.
func applyCodexDirectImageHeaders(
	r *http.Request,
	auth *cliproxyauth.Auth,
	token string,
	stream bool,
	cfg *config.Config,
	clientHeaders ...http.Header,
) {
	var identityHeaders http.Header
	var customHeaderSource http.Header
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		customHeaderSource = clientHeaders[0]
		identityHeaders = trustedCodexClientHeaders(customHeaderSource, codexCloakingDisabled(cfg, auth))
		if identityHeaders != nil {
			identityHeaders = identityHeaders.Clone()
		}
	} else if ginCtx, ok := util.GinContextValue(r.Context()).(*gin.Context); ok &&
		ginCtx !=
			nil &&
		ginCtx.Request !=
			nil {
		customHeaderSource = ginCtx.Request.Header
		identityHeaders = trustedCodexClientHeaders(customHeaderSource, codexCloakingDisabled(cfg, auth))
		if identityHeaders != nil {
			identityHeaders = identityHeaders.Clone()
		}
	}
	if identityHeaders != nil {
		identityHeaders.Del("User-Agent")
	}
	applyCodexHeadersFromSources(r, auth, token, stream, cfg, identityHeaders, customHeaderSource)
}

func applyCodexHeadersFromSources(
	r *http.Request,
	auth *cliproxyauth.Auth,
	token string,
	stream bool,
	cfg *config.Config,
	identityHeaders http.Header,
	customHeaderSource http.Header,
) {
	misc.ScrubProxyAndFingerprintHeaders(r)
	if userAgent := strings.TrimSpace(r.Header.Get("User-Agent")); userAgent != "" &&
		!isCodexUserAgent(userAgent) {
		r.Header.Del("User-Agent")
	}
	r.Header.Set("Content-Type", "application/json")
	bearer := ""
	if strings.TrimSpace(token) != "" {
		bearer = "Bearer " + token
	}
	util.ApplyCredentialHeader(r, "Authorization", bearer)

	cfgUserAgent, _ := codexHeaderDefaults(cfg, auth)
	misc.EnsureHeader(r.Header, identityHeaders, "Version", "")
	ensureCodexFeatureHeaders(r.Header, identityHeaders, "")
	misc.EnsureHeader(r.Header, identityHeaders, "X-Codex-Turn-Metadata", "")
	misc.EnsureHeader(r.Header, identityHeaders, "X-Codex-Turn-State", "")
	misc.EnsureHeader(r.Header, identityHeaders, "X-Client-Request-Id", "")
	misc.EnsureHeader(r.Header, identityHeaders, "X-Codex-Window-Id", "")
	misc.EnsureHeader(r.Header, identityHeaders, "Thread-Id", "")
	misc.EnsureHeader(r.Header, identityHeaders, codexResponsesLiteHeader, "")
	ensureHeaderWithConfigPrecedence(r.Header, identityHeaders, "User-Agent", cfgUserAgent, codexUserAgent)
	sessionFallback := ""
	if strings.Contains(r.Header.Get("User-Agent"), "Mac OS") {
		sessionFallback = uuid.NewString()
	}
	ensureCodexSessionHeader(r.Header, identityHeaders, sessionFallback)

	if stream {
		r.Header.Set("Accept", "text/event-stream")
	} else {
		r.Header.Set("Accept", "application/json")
	}
	r.Header.Set("Connection", "Keep-Alive")

	isAPIKey := auth.AuthKind() == cliproxyauth.AuthKindAPIKey
	if originator := strings.TrimSpace(identityHeaders.Get("Originator")); originator != "" {
		r.Header.Set("Originator", originator)
	} else if !isAPIKey {
		r.Header.Set("Originator", codexOriginator)
	}
	if !isAPIKey {
		if auth != nil && auth.Metadata != nil {
			if accountID, ok := auth.Metadata["account_id"].(string); ok {
				if trimmed := strings.TrimSpace(accountID); trimmed != "" {
					setHeaderCasePreserved(r.Header, "ChatGPT-Account-ID", trimmed)
				}
			}
		}
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(r, attrs, customHeaderSource)
	r.Header.Del("Content-Length")
	applyCodexCloakingHeaders(r.Header, cfg, auth)
}

func codexCloakingDisabled(cfg *config.Config, auth *cliproxyauth.Auth) bool {
	if auth != nil {
		if raw, exists := auth.Attributes[cliproxyauth.AttributeCodexDisableCloaking]; exists {
			if disabled, err := strconv.ParseBool(strings.TrimSpace(raw)); err == nil {
				return disabled
			}
			log.Warn(
				"codex executor: invalid disable-codex-cloaking credential attribute; using global setting",
			)
		}
	}
	return cfg != nil && cfg.Codex.DisableCodexCloaking
}

func applyCodexCloakingHeaders(headers http.Header, cfg *config.Config, auth *cliproxyauth.Auth) {
	if headers == nil || cfg == nil || codexCloakingDisabled(cfg, auth) {
		return
	}
	headers.Set("User-Agent", codexUserAgent)
	headers.Set("Originator", codexOriginator)
}

func codexHeaderDefaults(cfg *config.Config, auth *cliproxyauth.Auth) (string, string) {
	if cfg == nil || auth == nil || auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		return "", ""
	}
	return strings.TrimSpace(
			cfg.CodexHeaderDefaults.UserAgent,
		), strings.TrimSpace(
			cfg.CodexHeaderDefaults.BetaFeatures,
		)
}

func ensureHeaderWithConfigPrecedence(
	target http.Header,
	source http.Header,
	key, configValue, fallbackValue string,
) {
	if target == nil {
		return
	}
	if source != nil {
		if val := strings.TrimSpace(source.Get(key)); val != "" {
			target.Set(key, val)
			return
		}
	}
	if val := strings.TrimSpace(configValue); val != "" {
		target.Set(key, val)
		return
	}
	if strings.TrimSpace(target.Get(key)) != "" {
		return
	}
	if val := strings.TrimSpace(fallbackValue); val != "" {
		target.Set(key, val)
	}
}

func ensureCodexFeatureHeaders(dst, src http.Header, defaultBeta string) {
	const beta = "X-Codex-Beta-Features"
	if feature := strings.TrimSpace(headerValueCaseInsensitive(src, beta)); feature != "" &&
		!strings.ContainsAny(feature, "\r\n") {
		dst.Set(beta, feature)
	} else if dst.Get(beta) == "" && defaultBeta != "" {
		dst.Set(beta, defaultBeta)
	}
	for _, canonical := range []string{"X-Codex-Exclude", "X-Codex-Exclude-Stream-Fields"} {
		keys := []string{canonical}
		for name := range src {
			if name != canonical && strings.EqualFold(name, canonical) {
				keys = append(keys, name)
			}
		}
		slices.Sort(keys[1:])
		var values []string
		for _, name := range keys {
			for _, raw := range src[name] {
				if value := strings.TrimSpace(raw); value != "" && !strings.ContainsAny(value, "\r\n") {
					values = append(values, value)
				}
			}
		}
		if len(values) != 0 {
			dst[canonical] = values
		}
	}
}

func trustedCodexClientHeaders(headers http.Header, cloakingDisabled bool) http.Header {
	if headers == nil {
		return nil
	}
	if cloakingDisabled {
		return headers
	}
	userAgent := strings.TrimSpace(headers.Get("User-Agent"))
	if userAgent != "" {
		if isCodexUserAgent(userAgent) {
			return headers
		}
	} else if isCodexOriginator(headers.Get("Originator")) {
		return headers
	}
	if isCodexResponsesLiteRequest(nil, headers) {
		return http.Header{http.CanonicalHeaderKey(codexResponsesLiteHeader): {"true"}}
	}
	return nil
}

func isCodexUserAgent(userAgent string) bool {
	normalized := strings.ToLower(strings.TrimSpace(userAgent))
	return strings.HasPrefix(normalized, "codex_cli_rs/") || strings.HasPrefix(normalized, "codex-tui/")
}

func isCodexOriginator(originator string) bool {
	normalized := strings.ToLower(strings.TrimSpace(originator))
	return normalized == codexOriginator || normalized == "codex_cli_rs"
}

func newCodexStatusErr(statusCode int, body []byte, headers ...http.Header) statusErr {
	code, kind, classified := codexStatusErrorClassification(statusCode, body)
	if classified && !isCodexBillingQuotaError(body) {
		message := gjson.GetBytes(body, "error.message").String()
		if message == "" {
			message = gjson.GetBytes(body, "message").String()
		}
		if message == "" {
			message = strings.TrimSpace(string(body))
		}
		if message == "" {
			message = http.StatusText(statusCode)
		}
		if !gjson.ParseBytes(body).IsObject() {
			body = []byte(`{}`)
		}
		body = helps.SetStringIfDifferent(body, "error.message", message)
		body = helps.SetStringIfDifferent(body, "error.code", code)
		body = helps.SetStringIfDifferent(body, "error.type", kind)
	}
	if isCodexUsageLimitError(body) || isCodexBillingQuotaError(body) || isCodexModelCapacityError(body) {
		statusCode = http.StatusTooManyRequests
	}
	err := statusErr{code: statusCode, msg: string(body)}
	if clienterror.IsContentPolicyError(err) {
		return err.withUpstreamResponse(nil).asRequestRejection()
	}
	now := time.Now()
	if len(headers) > 0 {
		err = err.withUpstreamResponse(headers[0])
		if statusCode == http.StatusTooManyRequests && headers[0].Values("Retry-After") == nil {
			frameHeaders, _ := parseCodexWebsocketErrorHeaders(body)
			err.retryAfter = parseRetryAfterHeader(frameHeaders, now)
		}
	}
	if retryAfter := parseCodexRetryAfter(statusCode, body, now); retryAfter != nil {
		err.retryAfter = retryAfter
	} else if isCodexWebsocketConnectionLimitError(gjson.ParseBytes(body)) {
		delay := time.Duration(0)
		err.retryAfter = &delay
		err.requestScoped = statusCode == http.StatusTooManyRequests && !isCodexUsageLimitError(body)
	}
	return err
}

type codexCapacityError struct{ statusErrWithHeaders }

func (codexCapacityError) IsModelCapacityError() bool { return true }

func (e codexCapacityError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	d := e.statusErr.ExecutionDisposition()
	d.EffectScope = cliproxyexecutor.StateEffectScopeExactModel
	return d
}

type codexBillingQuotaError struct{ statusErrWithHeaders }

func (e codexBillingQuotaError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	d := e.statusErr.ExecutionDisposition()
	d.EffectScope = cliproxyexecutor.StateEffectScopeCredential
	d.RetryDirective = cliproxyexecutor.RetryDirectiveNextAuth
	return d
}

func codexStatusWithEvidence(err statusErr, headers http.Header) error {
	wrapped := statusErrWithHeaders{statusErr: err, headers: headers.Clone()}
	body := []byte(err.msg)
	if err.code == http.StatusTooManyRequests && !err.requestScoped && isCodexBillingQuotaError(body) {
		return codexBillingQuotaError{statusErrWithHeaders: wrapped}
	}
	if err.code == http.StatusTooManyRequests && !err.requestScoped &&
		!isCodexUsageLimitError(body) && isCodexModelCapacityError(body) {
		return codexCapacityError{statusErrWithHeaders: wrapped}
	}
	if len(headers) > 0 {
		return wrapped
	}
	return err
}

func codexStreamErrorAfterOutput(err error, output bool) error {
	if !output {
		return err
	}
	if clienterror.IsContentPolicyError(err) {
		return acceptedRequestError{responseStartedError{cause: err}}
	}
	return codexAcceptedOutputError{responseStartedError{cause: err}}
}

type codexAcceptedOutputError struct{ responseStartedError }

func (e codexAcceptedOutputError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	d := e.responseStartedError.ExecutionDisposition()
	d.Outcome = cliproxyexecutor.ExecutionOutcomeFailed
	d.RetryDirective = cliproxyexecutor.RetryDirectiveNoRetry
	return d
}

// codexStreamPrelude holds metadata so an immediate billing rejection can reach the scheduler before any payload.
type codexStreamPrelude struct {
	chunks  [][]byte
	frames  int
	bytes   int
	flushed bool
}

func (p *codexStreamPrelude) hold(rawSize int, chunks [][]byte) bool {
	if p.flushed || p.frames == 48 {
		return false
	}
	size := rawSize
	for _, chunk := range chunks {
		size += len(chunk)
	}
	if size > (1<<20)-p.bytes {
		return false
	}
	p.frames++
	p.bytes += size
	p.chunks = append(p.chunks, chunks...)
	return true
}

func (p *codexStreamPrelude) flush(ctx context.Context, out chan<- cliproxyexecutor.StreamChunk) bool {
	p.flushed = true
	chunks := p.chunks
	p.chunks = nil
	return sendStreamPayloads(ctx, out, chunks)
}

// Only known metadata and empty announcements can precede a safe retry.
func codexOutputEvent(eventType string, payload []byte) bool {
	switch eventType {
	case "response.created", "response.queued", "response.in_progress", "response.metadata",
		"codex.response.metadata", "codex.rate_limits", "rate_limits.updated", "keepalive":
		return false
	case "response.output_item.added":
		item := gjson.GetBytes(payload, "item")
		switch item.Get("type").String() {
		case "message":
			return !codexEmptyContent(item.Get("content"))
		case "reasoning":
			return item.Get("encrypted_content").String() != "" ||
				!codexEmptyContent(item.Get("summary")) || !codexEmptyContent(item.Get("content"))
		case "function_call":
			return item.Get("arguments").String() != ""
		case "custom_tool_call":
			return item.Get("input").String() != ""
		}
	case "response.content_part.added", "response.reasoning_summary_part.added":
		return !codexEmptyContentPart(gjson.GetBytes(payload, "part"))
	}
	// An upstream tool can start as soon as its item is announced.
	return true
}

func codexEmptyContent(list gjson.Result) bool {
	if list.Type == gjson.Null {
		return true
	}
	if !list.IsArray() {
		return false
	}
	for _, part := range list.Array() {
		if !codexEmptyContentPart(part) {
			return false
		}
	}
	return true
}

func codexEmptyContentPart(part gjson.Result) bool {
	switch part.Get("type").String() {
	case "output_text", "summary_text", "reasoning_text", "text":
		return part.Get("text").String() == "" && part.Get("annotations.#").Int() == 0 &&
			part.Get("logprobs.#").Int() == 0
	case "refusal":
		return part.Get("refusal").String() == ""
	default:
		return false
	}
}

func statusErrCode(err error) int {
	if err == nil {
		return 0
	}
	if se, ok := err.(interface{ StatusCode() int }); ok {
		return se.StatusCode()
	}
	return 0
}

func codexResponseEventType(root gjson.Result) string {
	if eventType := root.Get("type"); eventType.Exists() {
		if eventType.Type == gjson.String {
			return strings.TrimSpace(eventType.String())
		}
		return ""
	}
	for _, path := range []string{"error", "body.error", "response.error"} {
		if value := root.Get(path); value.IsObject() ||
			value.Type == gjson.String && strings.TrimSpace(value.String()) != "" {
			return "error"
		}
	}
	code, message := root.Get("code"), root.Get("message")
	if code.Type == gjson.String && strings.TrimSpace(code.String()) != "" &&
		message.Type == gjson.String && strings.TrimSpace(message.String()) != "" {
		return "error"
	}
	return ""
}

func parseCodexEventError(payload []byte, headers ...http.Header) (error, bool) {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return nil, false
	}
	root := gjson.ParseBytes(payload)
	eventType := codexResponseEventType(root)
	if eventType != "error" && eventType != "response.failed" {
		return nil, false
	}
	errNode := root.Get("body.error")
	if !errNode.Exists() || errNode.Type == gjson.Null {
		errNode = root.Get("error")
	}
	if !errNode.Exists() || errNode.Type == gjson.Null {
		errNode = root.Get("response.error")
	}
	frameHeaders, hasFrameHeaders := parseCodexWebsocketErrorHeaders(payload)
	status := codexEventFailureStatus(root, errNode, hasFrameHeaders)
	body := bytes.Clone(payload)
	if eventType == "error" && root.Get("status").Int() <= 0 {
		body, _ = sjson.SetBytes(body, "status", status)
	}
	if errNode.Exists() && errNode.Type != gjson.Null && strings.TrimSpace(errNode.Raw) != "" {
		body, _ = sjson.SetRawBytes(body, "error", []byte(errNode.Raw))
	} else {
		msg := strings.TrimSpace(root.Get("message").String())
		if msg == "" {
			msg = strings.TrimSpace(root.Get("response.error.message").String())
		}
		if msg == "" && eventType == "error" {
			msg = http.StatusText(status)
		}
		if msg == "" {
			msg = "upstream stream failed without error details"
		}
		errorType := "server_error"
		if status == http.StatusBadRequest {
			errorType = "invalid_request_error"
		}
		body, _ = sjson.SetBytes(body, "error.type", errorType)
		body, _ = sjson.SetBytes(body, "error.message", msg)
		for _, field := range []string{"code", "param", "resets_at", "resets_in_seconds"} {
			if value := root.Get(field); value.Exists() {
				body, _ = sjson.SetRawBytes(body, "error."+field, []byte(value.Raw))
			}
		}
	}
	responseHeaders := frameHeaders
	if len(headers) > 0 && len(headers[0]) > 0 {
		responseHeaders = headers[0]
		if retry := frameHeaders.Get("Retry-After"); retry != "" && parseRetryAfterHeader(
			responseHeaders, time.Now(),
		) == nil {
			responseHeaders = responseHeaders.Clone()
			responseHeaders.Set("Retry-After", retry)
		}
	}
	err := codexStatusWithEvidence(newCodexStatusErr(status, body, responseHeaders), responseHeaders)
	sawOutput := root.Get("response.output.#").Int() > 0 || root.Get("response.usage.output_tokens").Int() > 0
	return codexStreamErrorAfterOutput(err, sawOutput), true
}

func codexEventFailureStatus(root, errNode gjson.Result, frameHeaderEvidence ...bool) int {
	errorCode := strings.ToLower(strings.TrimSpace(errNode.Get("code").String()))
	if errorCode == "" {
		errorCode = strings.ToLower(strings.TrimSpace(root.Get("code").String()))
	}
	if errorCode == "cyber_policy" {
		return http.StatusBadRequest
	}
	if payload := []byte(root.Raw); isCodexBillingQuotaError(payload) || isCodexModelCapacityError(payload) {
		return http.StatusTooManyRequests
	}
	for _, path := range []string{"status", "status_code", "body.status", "body.status_code", "response.status_code"} {
		if status := int(root.Get(path).Int()); status >= 400 && status <= 599 {
			return status
		}
	}
	for _, path := range []string{"status_code", "status"} {
		if status := int(errNode.Get(path).Int()); status >= 400 && status <= 599 {
			return status
		}
	}

	if len(frameHeaderEvidence) > 0 && frameHeaderEvidence[0] && isCodexWebsocketConnectionLimitError(root) {
		return http.StatusTooManyRequests
	}

	errorType := strings.ToLower(strings.TrimSpace(errNode.Get("type").String()))
	switch {
	case errorType == "not_found_error", errorCode == "not_found", errorCode == "model_not_found":
		return http.StatusNotFound
	case errorType == "authentication_error", errorCode == "invalid_api_key", errorCode == "unauthorized":
		return http.StatusUnauthorized
	case errorType == "permission_error", errorCode == "forbidden", errorCode == "permission_denied":
		return http.StatusForbidden
	case errorType == "rate_limit_error", errorType == "usage_limit_reached",
		errorCode == "rate_limit_exceeded", errorCode == "model_at_capacity":
		return http.StatusTooManyRequests
	case errorType == "invalid_request_error", errorType == "bad_request_error",
		errorCode == "context_length_exceeded", errorCode == "context_too_large":
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

func isCodexWebsocketConnectionLimitError(root gjson.Result) bool {
	for _, path := range []string{
		"error.code", "error.type", "body.error.code", "body.error.type", "code", "error",
		"response.error.code", "response.error.type",
	} {
		if strings.TrimSpace(root.Get(path).String()) == "websocket_connection_limit_reached" {
			return true
		}
	}
	return false
}

func codexErrorNodes(body []byte) [4]gjson.Result {
	root := gjson.ParseBytes(body)
	return [4]gjson.Result{root.Get("body.error"), root.Get("error"), root.Get("response.error"), root}
}

func isCodexModelCapacityError(errorBody []byte) bool {
	nodes := codexErrorNodes(errorBody)
	for _, node := range nodes {
		switch strings.ToLower(strings.TrimSpace(node.Get("code").String())) {
		case "turn_rate_limit_exceeded", "model_at_capacity", "model_is_at_capacity":
			return true
		case "":
		default:
			return false
		}
	}
	for i, node := range nodes {
		message := node.Get("message").String()
		if node.Type == gjson.String {
			message = node.String()
		}
		if i == len(nodes)-1 && message == "" && !gjson.ValidBytes(errorBody) {
			message = string(errorBody)
		}
		message = strings.ToLower(strings.TrimSpace(message))
		if strings.Contains(message, "at capacity") &&
			(strings.Contains(message, "model") || strings.EqualFold(node.Get("type").String(), "rate_limit_error")) {
			return true
		}
	}
	return false
}

func isCodexUsageLimitError(errorBody []byte) bool {
	for _, node := range codexErrorNodes(errorBody) {
		if strings.EqualFold(strings.TrimSpace(node.Get("type").String()), "usage_limit_reached") {
			return true
		}
	}
	return false
}

func isCodexBillingQuotaError(body []byte) bool {
	for _, node := range codexErrorNodes(body) {
		if strings.EqualFold(strings.TrimSpace(node.Get("type").String()), "insufficient_quota") {
			return true
		}
		switch strings.ToLower(strings.TrimSpace(node.Get("code").String())) {
		case "insufficient_quota", "credit_balance_exhausted", "subscription_sharing_usage_limit_exceeded":
			return true
		}
	}
	return false
}

func parseCodexRetryAfter(statusCode int, errorBody []byte, now time.Time) *time.Duration {
	if statusCode != http.StatusTooManyRequests || len(errorBody) == 0 {
		return nil
	}
	for _, quota := range codexErrorNodes(errorBody) {
		if !strings.EqualFold(strings.TrimSpace(quota.Get("type").String()), "usage_limit_reached") &&
			!strings.EqualFold(strings.TrimSpace(quota.Get("code").Str), "subscription_sharing_usage_limit_exceeded") {
			continue
		}
		if resetsAt := quota.Get("resets_at").Int(); resetsAt > 0 {
			resetAtTime := time.Unix(resetsAt, 0)
			if resetAtTime.After(now) {
				retryAfter := resetAtTime.Sub(now)
				return &retryAfter
			}
		}
		if resetsInSeconds := quota.Get("resets_in_seconds").Int(); resetsInSeconds > 0 {
			retryAfter := time.Duration(min(resetsInSeconds, math.MaxInt64/int64(time.Second))) * time.Second
			return &retryAfter
		}
	}
	return nil
}

type codexRecoveredToolCall struct {
	outputKey string
	callID    string
	name      string
	arguments string
}

type codexNonStreamRecovery struct {
	defaultModel string
	responseID   string
	model        string
	createdAt    int64
	reasoning    strings.Builder
	text         strings.Builder
	toolCalls    []codexRecoveredToolCall
	pending      map[string]struct{}
	outputKeys   map[string]string
	incomplete   bool
}

func newCodexNonStreamRecovery(model string) *codexNonStreamRecovery {
	return &codexNonStreamRecovery{
		defaultModel: strings.TrimSpace(model),
		pending:      make(map[string]struct{}),
		outputKeys:   make(map[string]string),
	}
}

func (r *codexNonStreamRecovery) outputKey(root gjson.Result) string {
	itemID := root.Get("item_id").String()
	if itemID == "" {
		itemID = root.Get("item.id").String()
	}
	if index := root.Get("output_index"); index.Exists() {
		key := "output:" + strconv.FormatInt(index.Int(), 10) + "/"
		if itemID != "" {
			r.outputKeys[itemID] = key
		}
		return key
	}
	if itemID != "" {
		if key, ok := r.outputKeys[itemID]; ok {
			return key
		}
		return "item:" + strconv.Quote(itemID) + "/"
	}
	return "output:0/"
}

func (r *codexNonStreamRecovery) addEvent(payload []byte) {
	if r == nil || len(payload) == 0 || !gjson.ValidBytes(payload) {
		return
	}
	root := gjson.ParseBytes(payload)
	key := r.outputKey(root)
	textKey := key + "text:" + strconv.FormatInt(root.Get("content_index").Int(), 10)
	reasoningKey := key + "reasoning:" + strconv.FormatInt(root.Get("summary_index").Int(), 10)
	switch root.Get("type").String() {
	case "response.created":
		if id := strings.TrimSpace(root.Get("response.id").String()); id != "" {
			r.responseID = id
		}
		if model := strings.TrimSpace(root.Get("response.model").String()); model != "" {
			r.model = model
		}
		if createdAt := root.Get("response.created_at").Int(); createdAt > 0 {
			r.createdAt = createdAt
		}
	case "response.content_part.added":
		r.pending[textKey] = struct{}{}
	case "response.reasoning_summary_part.added":
		r.pending[reasoningKey] = struct{}{}
	case "response.reasoning_summary_text.delta":
		r.pending[reasoningKey] = struct{}{}
		r.reasoning.WriteString(root.Get("delta").String())
	case "response.output_text.delta":
		r.pending[textKey] = struct{}{}
		r.text.WriteString(root.Get("delta").String())
	case "response.content_part.done", "response.output_text.done":
		delete(r.pending, textKey)
		delete(r.pending, key+"item")
		if r.text.Len() == 0 {
			text := root.Get("text")
			if !text.Exists() {
				text = root.Get("part.text")
			}
			r.text.WriteString(text.String())
		}
	case "response.reasoning_summary_part.done", "response.reasoning_summary_text.done":
		delete(r.pending, reasoningKey)
		delete(r.pending, key+"item")
		if r.reasoning.Len() == 0 {
			text := root.Get("text")
			if !text.Exists() {
				text = root.Get("part.text")
			}
			r.reasoning.WriteString(text.String())
		}
	case "response.output_item.added":
		r.pending[key+"item"] = struct{}{}
		item := root.Get("item")
		if item.Get("type").String() == "function_call" {
			r.upsertToolCall(
				key, item.Get("call_id").String(), item.Get("name").String(), item.Get("arguments").String(),
			)
		}
	case "response.function_call_arguments.delta":
		r.pending[key+"arguments"] = struct{}{}
		for i := range r.toolCalls {
			if r.toolCalls[i].outputKey == key {
				r.toolCalls[i].arguments += root.Get("delta").String()
				break
			}
		}
	case "response.function_call_arguments.done":
		delete(r.pending, key+"arguments")
		delete(r.pending, key+"item")
		for i := range r.toolCalls {
			if r.toolCalls[i].outputKey == key {
				if arguments := root.Get("arguments"); arguments.Exists() {
					r.toolCalls[i].arguments = arguments.String()
				}
				break
			}
		}
	case "response.output_item.done":
		item := root.Get("item")
		if status := item.Get("status").String(); status != "" && status != "completed" {
			r.incomplete = true
		}
		for pending := range r.pending {
			if strings.HasPrefix(pending, key) {
				delete(r.pending, pending)
			}
		}
		switch item.Get("type").String() {
		case "function_call":
			r.upsertToolCall(
				key, item.Get("call_id").String(), item.Get("name").String(), item.Get("arguments").String(),
			)
		case "message":
			if r.text.Len() == 0 {
				content := item.Get("content")
				if content.IsArray() {
					content.ForEach(
						func(_, part gjson.Result) bool {
							if part.Get("type").String() == "output_text" {
								r.text.WriteString(part.Get("text").String())
							}
							return true
						},
					)
				}
			}
		}
	}
}

func (r *codexNonStreamRecovery) upsertToolCall(outputKey, callID, name, arguments string) {
	callID = strings.TrimSpace(callID)
	name = strings.TrimSpace(name)
	for i := range r.toolCalls {
		if r.toolCalls[i].outputKey == outputKey {
			if callID != "" {
				r.toolCalls[i].callID = callID
			}
			if name != "" {
				r.toolCalls[i].name = name
			}
			if arguments != "" {
				r.toolCalls[i].arguments = arguments
			}
			return
		}
	}
	r.toolCalls = append(
		r.toolCalls, codexRecoveredToolCall{
			outputKey: outputKey, callID: callID, name: name, arguments: arguments,
		},
	)
}

func (r *codexNonStreamRecovery) completedPayload() ([]byte, bool) {
	if r == nil || r.incomplete || len(r.pending) > 0 {
		return nil, false
	}
	for _, tool := range r.toolCalls {
		if tool.callID == "" || tool.name == "" || !gjson.Valid(tool.arguments) {
			return nil, false
		}
	}
	outputCount := 0
	payload := []byte(
		`{"type":"response.completed","response":{"id":"","model":"","created_at":0,"status":"completed","output":[]}}`,
	)
	responseID := strings.TrimSpace(r.responseID)
	if responseID == "" {
		responseID = "resp_" + uuid.NewString()
	}
	payload, _ = sjson.SetBytes(payload, "response.id", responseID)
	model := strings.TrimSpace(r.model)
	if model == "" {
		model = thinking.ParseSuffix(r.defaultModel).ModelName
		if model == "" {
			model = r.defaultModel
		}
	}
	payload, _ = sjson.SetBytes(payload, "response.model", model)
	createdAt := r.createdAt
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
	}
	payload, _ = sjson.SetBytes(payload, "response.created_at", createdAt)
	if r.reasoning.Len() > 0 {
		reasoning := []byte(`{"type":"reasoning","summary":[{"type":"summary_text","text":""}]}`)
		reasoning, _ = sjson.SetBytes(reasoning, "summary.0.text", r.reasoning.String())
		payload, _ = sjson.SetRawBytes(payload, "response.output.-1", reasoning)
		outputCount++
	}
	if r.text.Len() > 0 {
		message := []byte(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}`)
		message, _ = sjson.SetBytes(message, "content.0.text", r.text.String())
		payload, _ = sjson.SetRawBytes(payload, "response.output.-1", message)
		outputCount++
	}
	for i := range r.toolCalls {
		tool := r.toolCalls[i]
		call := []byte(`{"type":"function_call","call_id":"","name":"","arguments":""}`)
		call, _ = sjson.SetBytes(call, "call_id", tool.callID)
		call, _ = sjson.SetBytes(call, "name", tool.name)
		call, _ = sjson.SetBytes(call, "arguments", tool.arguments)
		payload, _ = sjson.SetRawBytes(payload, "response.output.-1", call)
		outputCount++
	}
	if outputCount == 0 {
		return nil, false
	}
	if len(r.toolCalls) > 0 {
		payload, _ = sjson.SetBytes(payload, "response.stop_reason", "tool_use")
	}
	return payload, true
}

func codexCreds(a *cliproxyauth.Auth) (apiKey, baseURL string) {
	if a == nil {
		return "", ""
	}
	if a.Attributes != nil {
		baseURL = a.Attributes["base_url"]
		if a.AuthKind() != cliproxyauth.AuthKindOAuth {
			apiKey = a.Attributes["api_key"]
		}
	}
	if apiKey == "" && a.Metadata != nil {
		if v, ok := a.Metadata["access_token"].(string); ok {
			apiKey = v
		}
	}
	return
}

func normalizeCodexInstructions(body []byte, nativeRequest ...bool) []byte {
	if len(nativeRequest) > 0 && nativeRequest[0] {
		return body
	}
	instructions := gjson.GetBytes(body, "instructions")
	if !instructions.Exists() || instructions.Type == gjson.Null {
		body, _ = sjson.SetBytes(body, "instructions", "")
	}
	return body
}

const codexRoutingHintHeader = "X-Codex-Routing-Hint"

func applyCodexRoutingHint(
	ctx context.Context,
	headers http.Header,
	auth *cliproxyauth.Auth,
	model string,
	body []byte,
	clientHeaders http.Header,
) {
	if headers == nil || auth == nil || auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		return
	}
	rules := &http.Request{Header: make(http.Header)}
	if ctx != nil {
		rules = rules.WithContext(ctx)
	}
	if clientHeaders != nil {
		util.ApplyCustomHeadersFromAttrs(rules, auth.Attributes, clientHeaders)
	} else {
		util.ApplyCustomHeadersFromAttrs(rules, auth.Attributes)
	}
	if value := strings.TrimSpace(rules.Header.Get(codexRoutingHintHeader)); value != "" {
		headers.Set(codexRoutingHintHeader, value)
		return
	}
	headers.Del(codexRoutingHintHeader)
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	hint := "model=" + model
	if tier := gjson.GetBytes(body, "service_tier"); tier.Type == gjson.String {
		if value := strings.TrimSpace(tier.String()); value != "" {
			hint += ";tier=" + value
		}
	}
	headers.Set(codexRoutingHintHeader, hint)
}
