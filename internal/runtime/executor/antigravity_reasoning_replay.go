package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"

	internalcache "github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	homekv "github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	internalsignature "github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func antigravityReplayLogKey(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum[:8])
}

func antigravityCountClaudeToolProvenanceIDs(payload []byte) int {
	count := 0
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return 0
	}
	for _, content := range contents.Array() {
		for _, part := range content.Get("parts").Array() {
			for _, tool := range []gjson.Result{
				translatorcommon.GeminiFunctionCall(part), translatorcommon.GeminiFunctionResponse(part),
			} {
				if util.IsGeminiClaudeToolUseID(tool.Get("id").String()) {
					count++
				}
			}
		}
	}
	return count
}

type antigravityReasoningReplayScope struct {
	modelName     string
	sessionKey    string
	cacheSnapshot internalcache.AntigravityReasoningReplaySnapshot
	readOnly      bool
}

func (s antigravityReasoningReplayScope) valid() bool {
	return strings.TrimSpace(s.modelName) != "" && strings.TrimSpace(s.sessionKey) != ""
}

func antigravitySignatureStateReadOnly(ctx context.Context, opts cliproxyexecutor.Options) bool {
	if opts.CountTokens {
		return true
	}
	if ctx == nil {
		return false
	}
	compaction, _ := ctx.Value(antigravityCompactionContextKey{}).(antigravityCompactionRequestContext)
	return compaction.summary
}

func antigravityReasoningReplayScopeFromPayload(
	modelName string,
	payload []byte,
) antigravityReasoningReplayScope {
	sessionID := antigravityReplaySessionIDFromPayload(payload)
	if sessionID == "" {
		if stable := strings.TrimSpace(generateStableSessionID(payload)); stable != "" {
			sessionID = strings.TrimPrefix(stable, "-")
			if sessionID == "" {
				sessionID = stable
			}
		}
	}
	if sessionID == "" {
		return antigravityReasoningReplayScope{}
	}
	return antigravityReasoningReplayScope{
		modelName:  strings.TrimSpace(modelName),
		sessionKey: "session:" + sessionID,
	}
}

func antigravityReasoningReplayScopeFromRequest(
	ctx context.Context,
	modelName string,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	payload []byte,
) antigravityReasoningReplayScope {
	// Prefer an explicit downstream session over a provider sessionId synthesized
	// from request text. This keeps identical prompts in separate client sessions
	// from sharing an opaque Gemini reasoning chain.
	if sessionKey := antigravityReasoningReplayClientSessionKey(ctx, req, opts); sessionKey != "" {
		return antigravityReasoningReplayScope{modelName: modelName, sessionKey: sessionKey}
	}
	if scope := antigravityReasoningReplayScopeFromPayload(modelName, payload); scope.valid() {
		return scope
	}
	if scope := antigravityReasoningReplayScopeFromPayload(modelName, req.Payload); scope.valid() {
		return scope
	}
	_ = ctx
	return antigravityReasoningReplayScope{}
}

func antigravityReasoningReplayClientSessionKey(
	ctx context.Context,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) string {
	for _, raw := range [][]byte{opts.OriginalRequest, req.Payload} {
		if scope, ok := helps.ClaudeCodeExecutionScope(ctx, raw, opts.Headers); ok {
			if lane := antigravityClaudeReplaySystemLane(raw); lane != "" {
				return scope + ":context:" + lane
			}
			return scope
		}
	}
	for _, name := range []string{"Session-Id", "Session_id"} {
		if value := cliproxysession.ExplicitHeaderValue(opts.Headers, name); value != "" {
			return "responses:" + value
		}
	}
	for _, raw := range [][]byte{opts.OriginalRequest, req.Payload} {
		if len(raw) == 0 {
			continue
		}
		for _, path := range []string{"session_id", "metadata.session_id"} {
			if value := cliproxysession.NormalizeExplicitID(gjson.GetBytes(raw, path).String()); value != "" {
				return "responses:" + value
			}
		}
	}
	for _, metadata := range []map[string]any{opts.Metadata, req.Metadata} {
		id := metadataString(metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey)
		if strings.HasPrefix(id, "agy:") || strings.HasPrefix(id, "conv:") ||
			strings.HasPrefix(id, "session:") || strings.HasPrefix(id, "header:") {
			return id
		}
	}
	if value := metadataString(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); value != "" {
		return "execution:" + value
	}
	if value := metadataString(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); value != "" {
		return "execution:" + value
	}
	for _, raw := range [][]byte{opts.OriginalRequest, req.Payload} {
		if value := cliproxysession.NormalizeExplicitID(gjson.GetBytes(raw, "prompt_cache_key").String()); value != "" {
			return "prompt-cache:" + value
		}
	}
	if value := helps.DerivedSessionID(opts.Metadata, req.Metadata); value != "" {
		return "derived:" + value
	}
	return ""
}

func antigravityClaudeReplaySystemLane(payload []byte) string {
	system := util.GetGJSONBytesNoCopy(payload, "system")
	if !system.Exists() {
		return ""
	}
	var value any
	if errUnmarshal := json.Unmarshal([]byte(system.Raw), &value); errUnmarshal != nil {
		return ""
	}
	value = antigravityClaudeReplayNormalizeSystem(value)
	normalized, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return ""
	}
	sum := sha256.Sum256(normalized)
	return fmt.Sprintf("%x", sum[:16])
}

func antigravityClaudeReplayNormalizeSystem(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		normalized := make(map[string]any, len(typed))
		for key, child := range typed {
			if strings.EqualFold(strings.TrimSpace(key), "cache_control") {
				continue
			}
			normalized[key] = antigravityClaudeReplayNormalizeSystem(child)
		}
		return normalized
	case []any:
		normalized := make([]any, len(typed))
		for index, child := range typed {
			normalized[index] = antigravityClaudeReplayNormalizeSystem(child)
		}
		return normalized
	default:
		return value
	}
}

func antigravityReplaySessionIDFromPayload(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	for _, path := range []string{"sessionId", "session_id", "request.sessionId", "request.session_id"} {
		if id := cliproxysession.NormalizeExplicitID(gjson.GetBytes(payload, path).String()); id != "" {
			return id
		}
	}
	return ""
}

func antigravityReasoningReplayResolveContentIndex(payload []byte, cached int) int {
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return cached
	}
	arr := contents.Array()
	if cached >= 0 && cached < len(arr) {
		return cached
	}
	return -1
}

// logAntigravityReasoningReplayDegraded records replay-state failures while the
// request continues without replay. Unsupported Home CAS is already warned once
// by the Home client, so per-request occurrences stay at debug level.
func logAntigravityReasoningReplayDegraded(scope antigravityReasoningReplayScope, stage string, err error) {
	if err == nil {
		return
	}
	if errors.Is(err, homekv.ErrCompareAndSwapUnsupported) {
		log.Debugf(
			"antigravity executor: reasoning replay %s unavailable on this Home (session=%s)",
			stage,
			antigravityReplayLogKey(scope.sessionKey),
		)
		return
	}
	log.Warnf(
		"antigravity executor: reasoning replay %s failed; continuing without replay (session=%s)",
		stage,
		antigravityReplayLogKey(scope.sessionKey),
	)
}

func prepareAntigravityGeminiReasoningReplayPayload(
	ctx context.Context,
	modelName string,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	payload []byte,
) ([]byte, antigravityReasoningReplayScope, error) {
	if !antigravityUsesReasoningReplayCache(modelName) {
		return payload, antigravityReasoningReplayScope{}, nil
	}
	updated, scope, replayApplied, errReplay := applyAntigravityReasoningReplayCache(
		ctx,
		modelName,
		req,
		opts,
		payload,
	)
	if errReplay != nil {
		// Replay state is an optimization. Returning this untyped error would make
		// MarkResult treat a Home KV failure as a credential failure.
		logAntigravityReasoningReplayDegraded(scope, "read", errReplay)
		updated = payload
		replayApplied = false
	}
	updated = normalizeAntigravityGeminiFunctionResponseRoles(updated)
	if antigravityPayloadHasClaudeToolProvenanceID(updated) {
		degradedPayload, degradedCount := degradeAntigravityClaudeToolProvenanceIDs(updated)
		log.Warnf(
			"antigravity executor: replay state missing for %d tool ID(s); rewriting them to synthetic IDs "+
				"and continuing without reasoning replay for those calls",
			degradedCount,
		)
		updated = degradedPayload
	}
	updated = antigravityRepairUnsignedFirstFunctionCalls(updated)
	if errPairing := internalsignature.ValidateGeminiFunctionCallPairing(updated); errPairing != nil {
		originalPairingValid := internalsignature.ValidateGeminiFunctionCallPairing(payload) == nil
		if replayApplied && originalPairingValid && scope.valid() {
			if !scope.readOnly {
				snapshot,
					deleted, errDelete := internalcache.DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot(
					ctx, scope.modelName, scope.sessionKey, scope.cacheSnapshot,
				)
				if errDelete != nil || !deleted {
					logAntigravityReasoningReplayDegraded(scope, "invalidate", errDelete)
					scope = antigravityReasoningReplayScope{}
				} else {
					scope.cacheSnapshot = snapshot
				}
			}
			log.Warnf(
				"antigravity executor: reasoning replay broke Gemini function call "+
					"pairing (%v); degrading to original "+
					"payload",
				errPairing,
			)
			return payload, scope, nil
		}
		return payload, scope, statusErr{
			code: http.StatusBadRequest,
			msg:  fmt.Sprintf("antigravity executor: invalid Gemini function call history: %v", errPairing),
		}
	}
	return updated, scope, nil
}

func clearAntigravityReasoningReplayOnError(
	ctx context.Context,
	scope antigravityReasoningReplayScope,
	err error,
) error {
	if err == nil || !scope.valid() {
		return nil
	}
	var status statusErr
	if !errors.As(err, &status) {
		return nil
	}
	return clearAntigravityReasoningReplayOnInvalidSignature(
		ctx,
		scope,
		status.code,
		[]byte(status.msg),
	)
}

func clearAntigravityReasoningReplayOnInvalidSignature(
	ctx context.Context,
	scope antigravityReasoningReplayScope,
	statusCode int,
	body []byte,
) error {
	if !scope.valid() || scope.readOnly {
		return nil
	}
	if statusCode != http.StatusBadRequest {
		return nil
	}
	bodyText := strings.ToLower(string(body))
	if !strings.Contains(bodyText, "thoughtsignature") && !strings.Contains(
		bodyText, "thought_signature",
	) && !strings.Contains(bodyText, "signature") {
		return nil
	}
	_, errDelete := internalcache.DeleteAntigravityReasoningReplayItemsIfUnchanged(
		ctx, scope.modelName, scope.sessionKey, scope.cacheSnapshot,
	)
	return errDelete
}

func applyAntigravityReasoningReplayCache(
	ctx context.Context,
	modelName string,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	payload []byte,
) ([]byte, antigravityReasoningReplayScope, bool, error) {
	scope := antigravityReasoningReplayScopeFromRequest(ctx, modelName, req, opts, payload)
	scope.sessionKey = internalcache.AntigravityReplaySession(ctx, scope.sessionKey)
	scope.readOnly = antigravitySignatureStateReadOnly(ctx, opts)
	if !scope.valid() {
		return payload, scope, false, nil
	}
	var items [][]byte
	var ok bool
	var err error
	if scope.readOnly {
		items, ok, err = internalcache.GetAntigravityReasoningReplayItemsRequired(
			ctx, scope.modelName, scope.sessionKey,
		)
	} else {
		items, scope.cacheSnapshot, ok, err = internalcache.GetAntigravityReasoningReplayItemsWithSnapshotRequired(
			ctx, scope.modelName, scope.sessionKey,
		)
	}
	reservedBefore := antigravityCountClaudeToolProvenanceIDs(payload)
	if err != nil || !ok || len(items) == 0 {
		if reservedBefore > 0 {
			log.Debugf(
				"antigravity replay: ledger miss with %d reserved tool provenance ID(s) present (session=%s found=%t)",
				reservedBefore,
				antigravityReplayLogKey(scope.sessionKey),
				ok,
			)
		}
		return payload, scope, false, err
	}
	var toolSchemas antigravityReplayTools
	if opts.SourceFormat.String() == "claude" {
		toolSchemas = antigravityReplayToolSchemasFromRequests(opts.OriginalRequest, req.Payload)
	}
	updated, changed := applyAntigravityReasoningReplayItems(payload, items, toolSchemas)
	if reservedBefore > 0 {
		log.Debugf(
			"antigravity replay: ledger items=%d reserved before=%d after=%d applied=%t (session=%s)",
			len(items),
			reservedBefore,
			antigravityCountClaudeToolProvenanceIDs(updated),
			changed,
			antigravityReplayLogKey(scope.sessionKey),
		)
	}
	if !changed {
		return payload, scope, false, nil
	}
	return updated, scope, true, nil
}

func applyAntigravityReasoningReplayItems(
	payload []byte,
	items [][]byte,
	toolSchemas antigravityReplayTools,
) ([]byte, bool) {
	updated := payload
	changed := false
	index := newAntigravityReplayRequestIndex(payload)
	for len(items) > 0 {
		batch := newAntigravityReplayBatch(index)
		handled := 0
		for handled < len(items) && batch.apply(items[handled], toolSchemas) {
			handled++
		}
		if handled > 0 {
			next, ok := batch.build(updated)
			if !ok {
				next, sequentialChanged := applyAntigravityReasoningReplayItemsSequential(
					index, updated, items, toolSchemas,
				)
				return next, changed || sequentialChanged
			}
			updated = next
			changed = batch.applied || changed
			items = items[handled:]
			if len(items) == 0 {
				break
			}
			index = newAntigravityReplayRequestIndex(updated)
			continue
		}

		next, itemChanged := applyAntigravityReasoningReplayItemsSequential(
			index,
			updated,
			items[:1],
			toolSchemas,
		)
		updated = next
		changed = itemChanged || changed
		items = items[1:]
		if len(items) > 0 && itemChanged {
			index = newAntigravityReplayRequestIndex(updated)
		}
	}
	return updated, changed
}

func applyAntigravityReasoningReplayItemsSequential(
	index *antigravityReplayRequestIndex,
	payload []byte,
	items [][]byte,
	toolSchemas antigravityReplayTools,
) ([]byte, bool) {
	updated := payload
	changed := false
	for itemIndex, item := range items {
		eligible := filterAntigravityReasoningReplayItemsForRequestWithIndex(index, [][]byte{item}, toolSchemas)
		if len(eligible) != 1 {
			continue
		}
		next, applied := insertAntigravityReasoningReplayItemsWithSchemas(updated, eligible, toolSchemas)
		if !applied {
			continue
		}
		updated = next
		changed = true
		if itemIndex+1 < len(items) {
			index = newAntigravityReplayRequestIndex(updated)
		}
	}
	return updated, changed
}

type antigravityReplayPartKey struct {
	contentIndex int
	partIndex    int
}

type antigravityReplayBatch struct {
	index                     *antigravityReplayRequestIndex
	replacements              map[antigravityReplayPartKey][]byte
	functionResponsePartsByID map[string][]antigravityReplayPartKey
	applied                   bool
	identityChanged           bool
}

func newAntigravityReplayBatch(index *antigravityReplayRequestIndex) *antigravityReplayBatch {
	batch := &antigravityReplayBatch{
		index:                     index,
		replacements:              make(map[antigravityReplayPartKey][]byte),
		functionResponsePartsByID: make(map[string][]antigravityReplayPartKey),
	}
	if index != nil {
		// 批次使用暂存身份计算上下文，原索引保留给顺序处理
		contextIndex := *index
		contextIndex.contextFingerprints = newAntigravityReplayContextFingerprints(
			index.payload, index.contents, index.validContents,
		)
		contextIndex.contextFingerprints.replacements = batch.replacements
		batch.index = &contextIndex
		for callID, keys := range index.functionResponsePartsByID {
			batch.functionResponsePartsByID[callID] = append([]antigravityReplayPartKey(nil), keys...)
		}
	}
	return batch
}

func (b *antigravityReplayBatch) apply(item []byte, toolSchemas antigravityReplayTools) bool {
	itemResult := gjson.ParseBytes(item)
	switch strings.TrimSpace(itemResult.Get("type").String()) {
	case "thought_signature":
		return b.applyThoughtSignature(itemResult)
	case "function_call_part":
		return b.applyFunctionCallSignature(itemResult, toolSchemas)
	default:
		return true
	}
}

func (b *antigravityReplayBatch) part(key antigravityReplayPartKey) (gjson.Result, bool) {
	original, ok := b.indexedPart(key)
	if !ok {
		return original, false
	}
	if replacement, found := b.replacements[key]; found {
		return gjson.ParseBytes(replacement), true
	}
	return original, true
}

func (b *antigravityReplayBatch) setPart(key antigravityReplayPartKey, part []byte) bool {
	current, ok := b.part(key)
	changed := !ok || !bytes.Equal([]byte(current.Raw), part)
	b.replacements[key] = part
	return changed
}

func (b *antigravityReplayBatch) removeThoughtSignatureFromOtherParts(
	contentIndex int,
	signature string,
	keep antigravityReplayPartKey,
) bool {
	signature = strings.TrimSpace(signature)
	if signature == "" || b == nil || b.index == nil || contentIndex < 0 ||
		contentIndex >= len(b.index.contents) {
		return false
	}
	changed := false
	for partIndex := range b.index.contents[contentIndex].parts {
		key := antigravityReplayPartKey{contentIndex: contentIndex, partIndex: partIndex}
		if key == keep {
			continue
		}
		part, ok := b.part(key)
		if !ok || antigravityNativePartThoughtSignature(part) != signature {
			continue
		}
		updated := []byte(part.Raw)
		updated = antigravityRemovePartSignatures(updated, "")
		changed = b.setPart(key, updated) || changed
	}
	return changed
}

func (b *antigravityReplayBatch) applyThoughtSignature(itemResult gjson.Result) bool {
	signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
	if signature == "" {
		return true
	}
	if b.identityChanged && strings.TrimSpace(itemResult.Get("targetHash").String()) == "" {
		return false
	}
	contentIndex, partIndex, ok := b.index.thoughtSignaturePartIndex(itemResult)
	if !ok {
		return true
	}
	key := antigravityReplayPartKey{contentIndex: contentIndex, partIndex: partIndex}
	part, ok := b.part(key)
	if !ok {
		return false
	}
	if antigravityHasNativeThoughtSignature(antigravityNativePartThoughtSignature(part)) {
		return true
	}
	updated, errSet := sjson.SetBytes(
		antigravityRemovePartSignatures([]byte(part.Raw), ""), "thoughtSignature", signature,
	)
	if errSet != nil {
		return false
	}
	b.removeThoughtSignatureFromOtherParts(contentIndex, signature, key)
	b.setPart(key, updated)
	b.applied = true
	return true
}

func (b *antigravityReplayBatch) applyFunctionCallSignature(
	itemResult gjson.Result,
	toolSchemas antigravityReplayTools,
) bool {
	location, found := b.index.functionCallPartLocationForReplayWithSchemas(itemResult, toolSchemas)
	if !found {
		location, found = b.index.functionCallProvenanceLocation(itemResult, toolSchemas)
		if !found {
			return false
		}
	}
	key := antigravityReplayPartKey{contentIndex: location.contentIndex, partIndex: location.partIndex}
	part, ok := b.part(key)
	if !ok {
		return false
	}
	functionCall := translatorcommon.GeminiFunctionCall(part)
	nativeID := strings.TrimSpace(itemResult.Get("call_id").String())
	name := strings.TrimSpace(itemResult.Get("name").String())
	currentID := strings.TrimSpace(functionCall.Get("id").String())
	nativeCall, okCall := antigravityNativeFunctionCallJSON(itemResult, nativeID)
	if !okCall {
		return false
	}
	sameNativeCall := currentID == nativeID && bytes.Equal(
		antigravityCanonicalReplayJSON([]byte(functionCall.Raw)),
		antigravityCanonicalReplayJSON(nativeCall),
	)
	stableID := util.GeminiClaudeToolUseID(nativeID, name, itemResult.Get("args").Raw)
	restoreStableID := currentID != nativeID && currentID == stableID
	if !sameNativeCall && !restoreStableID {
		return false
	}
	if restoreStableID && b.index.functionCallCountsByID[currentID] != 1 {
		return false
	}
	signature := antigravityNativePartThoughtSignature(part)
	if !antigravityHasNativeThoughtSignature(signature) {
		signature = ""
		if b.index.contextMatches(itemResult, location.contentIndex) {
			signature = strings.TrimSpace(itemResult.Get("thoughtSignature").String())
		}
	}
	if sameNativeCall &&
		(signature == "" || antigravityHasNativeThoughtSignature(antigravityNativePartThoughtSignature(part))) {
		return true
	}
	if b.identityChanged && currentID == nativeID {
		return false
	}
	if restoreStableID && !b.functionResponsesCanRestoreID(currentID, name) {
		return true
	}
	updated, errSet := sjson.SetRawBytes([]byte(part.Raw), "functionCall", nativeCall)
	if errSet != nil {
		return false
	}
	updated, _ = sjson.DeleteBytes(updated, "function_call")
	updated = antigravityRemovePartSignatures(updated, "")
	if signature != "" {
		updated, errSet = sjson.SetBytes(updated, "thoughtSignature", signature)
		if errSet != nil {
			return false
		}
	}

	pending := map[antigravityReplayPartKey][]byte{key: updated}
	if signature != "" {
		for partIndex := range b.index.contents[location.contentIndex].parts {
			otherKey := antigravityReplayPartKey{contentIndex: location.contentIndex, partIndex: partIndex}
			if otherKey == key {
				continue
			}
			otherPart, okPart := b.part(otherKey)
			if !okPart || antigravityNativePartThoughtSignature(otherPart) != signature {
				continue
			}
			otherUpdated := []byte(otherPart.Raw)
			otherUpdated = antigravityRemovePartSignatures(otherUpdated, "")
			pending[otherKey] = otherUpdated
		}
	}
	if restoreStableID && !b.stageFunctionResponseIDRestores(pending, currentID, nativeID, name) {
		return false
	}
	if restoreStableID {
		for pendingKey := range pending {
			if pendingKey.contentIndex < len(b.index.contextFingerprints.sums)-1 {
				return false
			}
		}
	}
	itemChanged := false
	for pendingKey, pendingPart := range pending {
		itemChanged = b.setPart(pendingKey, pendingPart) || itemChanged
	}
	if restoreStableID {
		keys := b.functionResponsePartsByID[currentID]
		if len(keys) > 0 {
			delete(b.functionResponsePartsByID, currentID)
			b.functionResponsePartsByID[nativeID] = append(b.functionResponsePartsByID[nativeID], keys...)
		}
		b.identityChanged = true
	}
	b.applied = itemChanged || b.applied
	return true
}

func (b *antigravityReplayBatch) functionResponsesCanRestoreID(currentID, nativeName string) bool {
	if currentID == "" {
		return true
	}
	for _, key := range b.functionResponsePartsByID[currentID] {
		part, ok := b.part(key)
		if !ok {
			return false
		}
		response := translatorcommon.GeminiFunctionResponse(part)
		if !response.Exists() || strings.TrimSpace(response.Get("id").String()) != currentID {
			return false
		}
		name := strings.TrimSpace(response.Get("name").String())
		if name != "" && name != "unknown" && name != nativeName {
			return false
		}
	}
	return true
}

func (b *antigravityReplayBatch) stageFunctionResponseIDRestores(
	pending map[antigravityReplayPartKey][]byte,
	currentID, nativeID, nativeName string,
) bool {
	if currentID == "" || nativeID == "" || nativeName == "" || currentID == nativeID {
		return true
	}
	for _, key := range b.functionResponsePartsByID[currentID] {
		part, ok := b.part(key)
		if replacement, exists := pending[key]; exists {
			part = gjson.ParseBytes(replacement)
			ok = true
		}
		if !ok {
			return false
		}
		response := translatorcommon.GeminiFunctionResponse(part)
		if !response.Exists() || strings.TrimSpace(response.Get("id").String()) != currentID {
			return false
		}
		field := "functionResponse"
		if !part.Get(field).IsObject() {
			field = "function_response"
		}
		updated, errSet := sjson.SetBytes([]byte(part.Raw), field+".id", nativeID)
		if errSet != nil {
			return false
		}
		updated, errSet = sjson.SetBytes(updated, field+".name", nativeName)
		if errSet != nil {
			return false
		}
		pending[key] = updated
	}
	return true
}

func (b *antigravityReplayBatch) build(payload []byte) ([]byte, bool) {
	if b == nil || b.index == nil || len(b.replacements) == 0 {
		return payload, true
	}
	outputSize := len(payload)
	replacementCount := 0
	for key, replacement := range b.replacements {
		original, ok := b.indexedPart(key)
		if !ok {
			return nil, false
		}
		if bytes.Equal(replacement, []byte(original.Raw)) {
			continue
		}
		outputSize += len(replacement) - len(original.Raw)
		replacementCount++
	}
	if replacementCount == 0 || outputSize < 0 {
		return payload, true
	}
	out := make([]byte, 0, outputSize)
	last := 0
	applied := 0
	for contentIndex, content := range b.index.contents {
		for partIndex, part := range content.parts {
			key := antigravityReplayPartKey{contentIndex: contentIndex, partIndex: partIndex}
			replacement, ok := b.replacements[key]
			if !ok || bytes.Equal(replacement, []byte(part.Raw)) {
				continue
			}
			start := part.Index
			end := start + len(part.Raw)
			if start < last || start < 0 || end < start || end > len(payload) ||
				!bytes.Equal(payload[start:end], []byte(part.Raw)) {
				return nil, false
			}
			out = append(out, payload[last:start]...)
			out = append(out, replacement...)
			last = end
			applied++
		}
	}
	if applied != replacementCount {
		return nil, false
	}
	out = append(out, payload[last:]...)
	return out, true
}

func (b *antigravityReplayBatch) indexedPart(key antigravityReplayPartKey) (gjson.Result, bool) {
	if b == nil || b.index == nil || key.contentIndex < 0 || key.contentIndex >= len(b.index.contents) {
		return gjson.Result{}, false
	}
	parts := b.index.contents[key.contentIndex].parts
	if key.partIndex < 0 || key.partIndex >= len(parts) {
		return gjson.Result{}, false
	}
	return parts[key.partIndex], true
}

func filterAntigravityReasoningReplayItemsForRequestWithIndex(
	index *antigravityReplayRequestIndex,
	items [][]byte,
	toolSchemas antigravityReplayTools,
) [][]byte {
	filtered := make([][]byte, 0, len(items))
	for _, item := range items {
		itemResult := gjson.ParseBytes(item)
		switch strings.TrimSpace(itemResult.Get("type").String()) {
		case "function_call_part":
			signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
			if location, foundCall := index.functionCallPartLocationForReplayWithSchemas(
				itemResult, toolSchemas,
			); foundCall {
				currentID := strings.TrimSpace(location.functionCall.Get("id").String())
				nativeID := strings.TrimSpace(itemResult.Get("call_id").String())
				needsNativeRestore := currentID != nativeID || !bytes.Equal(
					antigravityCanonicalReplayJSON([]byte(location.functionCall.Get("args").Raw)),
					antigravityCanonicalReplayJSON([]byte(itemResult.Get("args").Raw)),
				)
				if !needsNativeRestore &&
					(signature ==
						"" ||
						antigravityHasNativeThoughtSignature(antigravityNativePartThoughtSignature(location.part))) {
					continue
				}
				break
			}
			if _, foundProvenance := index.functionCallProvenanceLocation(itemResult, toolSchemas); foundProvenance {
				break
			}
			callID := strings.TrimSpace(itemResult.Get("call_id").String())
			if callID == "" {
				continue
			}
			responseIndex, _, foundResponse := index.functionResponseContentIndexForReplay(itemResult)
			if !foundResponse {
				continue
			}
			contextMatches := index.contextMatches(itemResult, responseIndex)
			if !contextMatches && responseIndex > 0 {
				previousRole := index.contents[responseIndex-1].content.Get("role").String()
				contextMatches = strings.EqualFold(strings.TrimSpace(previousRole), "model") &&
					index.contextMatches(itemResult, responseIndex-1)
			}
			if !contextMatches {
				continue
			}
		case "thought_signature":
			if index.hasThoughtSignatureAt(itemResult) {
				continue
			}
		default:
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func antigravityReplayToolCallKeys(itemResult gjson.Result) []string {
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if callID == "" {
		callID = strings.TrimSpace(itemResult.Get("id").String())
	}
	name := strings.TrimSpace(itemResult.Get("name").String())
	if name == "" {
		return nil
	}
	args := itemResult.Get("args").Raw
	key := antigravityFunctionCallKey(name, args, callID)
	if key == "" {
		return nil
	}
	return []string{key}
}

func antigravityReplayToolCallKeysFromPart(fc gjson.Result) []string {
	return antigravityReplayToolCallKeys(gjson.Parse(fc.Raw))
}

func antigravityFunctionCallKey(name, argsRaw, callID string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if strings.TrimSpace(argsRaw) != "" {
		argsRaw = string(antigravityCanonicalReplayJSON([]byte(argsRaw)))
	}
	h := sha256.Sum256([]byte(strings.Join([]string{name, argsRaw, callID}, "\x00")))
	return fmt.Sprintf("fc:%x", h[:8])
}

func antigravityRequestHasMatchingFunctionResponse(payload []byte, itemResult gjson.Result) bool {
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if callID == "" {
		return true
	}
	_, _, ok := antigravityFunctionResponseContentIndexForReplay(payload, itemResult)
	return ok
}

func antigravityFunctionResponseReplayIDs(item gjson.Result) []string {
	callID := strings.TrimSpace(item.Get("call_id").String())
	name := strings.TrimSpace(item.Get("name").String())
	ids := []string{callID}
	stableID := util.GeminiClaudeToolUseID(callID, name, item.Get("args").Raw)
	if stableID != "" && stableID != callID {
		ids = append(ids, stableID)
	}
	return ids
}

func antigravityFunctionResponseContentIndexForReplay(
	payload []byte,
	itemResult gjson.Result,
) (int, string, bool) {
	for _, candidateID := range antigravityFunctionResponseReplayIDs(itemResult) {
		if contentIndex, ok := antigravityFunctionResponseContentIndex(payload, candidateID); ok {
			return contentIndex, candidateID, true
		}
	}
	return -1, "", false
}

func antigravityFunctionResponseContentIndex(payload []byte, callID string) (int, bool) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return -1, false
	}
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return -1, false
	}
	for i, content := range contents.Array() {
		parts := content.Get("parts")
		if !parts.IsArray() {
			continue
		}
		for _, part := range parts.Array() {
			fr := translatorcommon.GeminiFunctionResponse(part)
			if fr.Exists() && strings.TrimSpace(fr.Get("id").String()) == callID {
				return i, true
			}
		}
	}
	return -1, false
}

func restoreAntigravityFunctionResponseReplayIdentity(
	payload []byte,
	currentID, nativeID, nativeName string,
	start, end int,
) []byte {
	currentID = strings.TrimSpace(currentID)
	nativeID = strings.TrimSpace(nativeID)
	nativeName = strings.TrimSpace(nativeName)
	if currentID == "" || nativeID == "" || nativeName == "" || currentID == nativeID {
		return payload
	}
	out := payload
	contents := util.GetGJSONBytesNoCopy(out, "request.contents")
	contents.ForEach(
		func(contentKey, content gjson.Result) bool {
			ci := int(contentKey.Int())
			if ci < start {
				return true
			}
			if end >= 0 && ci >= end {
				return false
			}
			content.Get("parts").ForEach(
				func(partKey, part gjson.Result) bool {
					response := translatorcommon.GeminiFunctionResponse(part)
					if !response.Exists() || strings.TrimSpace(response.Get("id").String()) != currentID {
						return true
					}
					field := "functionResponse"
					if !part.Get(field).IsObject() {
						field = "function_response"
					}
					responsePath := fmt.Sprintf(
						"request.contents.%d.parts.%d.%s", contentKey.Int(), partKey.Int(), field,
					)
					out, _ = sjson.SetBytes(out, responsePath+".id", nativeID)
					out, _ = sjson.SetBytes(out, responsePath+".name", nativeName)
					return true
				},
			)
			return true
		},
	)
	return out
}

func antigravityPayloadHasFunctionCallID(payload []byte, callID string) bool {
	_, _, ok := antigravityFunctionCallPartLocation(payload, callID)
	return ok
}

func antigravityFunctionCallPartLocation(
	payload []byte,
	callID string,
) (contentIndex int, partIndex int, ok bool) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return -1, -1, false
	}
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return -1, -1, false
	}
	for ci, content := range contents.Array() {
		parts := content.Get("parts")
		if !parts.IsArray() {
			continue
		}
		for pi, part := range parts.Array() {
			fc := translatorcommon.GeminiFunctionCall(part)
			if fc.Exists() && strings.TrimSpace(fc.Get("id").String()) == callID {
				return ci, pi, true
			}
		}
	}
	return -1, -1, false
}

func antigravityFunctionCallPartLocationForReplayWithSchemas(
	payload []byte,
	itemResult gjson.Result,
	toolSchemas antigravityReplayTools,
) (contentIndex int, partIndex int, ok bool) {
	location, found := newAntigravityReplayRequestIndex(payload).functionCallPartLocationForReplayWithSchemas(
		itemResult, toolSchemas,
	)
	if !found {
		return -1, -1, false
	}
	return location.contentIndex, location.partIndex, true
}

func antigravityFunctionCallProvenanceLocation(
	payload []byte,
	itemResult gjson.Result,
	toolSchemas antigravityReplayTools,
) (contentIndex int, partIndex int, ok bool) {
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if name == "" || !args.Exists() || callID == "" {
		return -1, -1, false
	}
	stableID := util.GeminiClaudeToolUseID(callID, name, args.Raw)
	if stableID == "" || stableID == callID {
		return -1, -1, false
	}
	ci, pi, found := antigravityFunctionCallPartLocation(payload, stableID)
	if !found {
		return -1, -1, false
	}
	functionCall := translatorcommon.GeminiFunctionCall(
		gjson.GetBytes(
			payload, fmt.Sprintf("request.contents.%d.parts.%d", ci, pi),
		),
	)
	if !antigravityFunctionCallMatchesReplayItem(functionCall, itemResult, toolSchemas) {
		return -1, -1, false
	}
	return ci, pi, true
}

func insertAntigravityModelFunctionCallBeforeContent(
	payload []byte,
	beforeIndex int,
	name, callID, thoughtSig string,
	args gjson.Result,
) ([]byte, bool) {
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return payload, false
	}
	arr := contents.Array()
	if beforeIndex < 0 || beforeIndex > len(arr) {
		return payload, false
	}
	fc := map[string]any{"name": name}
	if callID != "" {
		fc["id"] = callID
	}
	if args.Exists() {
		fc["args"] = args.Value()
	}
	part := map[string]any{"functionCall": fc}
	if thoughtSig == "" {
		thoughtSig = "skip_thought_signature_validator"
	}
	part["thoughtSignature"] = thoughtSig
	newContent := map[string]any{
		"role":  "model",
		"parts": []any{part},
	}
	newArr := make([]any, 0, len(arr)+1)
	for i := range beforeIndex {
		newArr = append(newArr, arr[i].Value())
	}
	newArr = append(newArr, newContent)
	for i := beforeIndex; i < len(arr); i++ {
		newArr = append(newArr, arr[i].Value())
	}
	updated, err := sjson.SetBytes(payload, "request.contents", newArr)
	if err != nil {
		return payload, false
	}
	return updated, true
}

func appendAntigravityFunctionCallToModelContent(
	payload []byte,
	contentIndex int,
	name, callID, thoughtSig string,
	args gjson.Result,
) ([]byte, bool) {
	contentPath := fmt.Sprintf("request.contents.%d", contentIndex)
	if !strings.EqualFold(
		strings.TrimSpace(gjson.GetBytes(payload, contentPath+".role").String()), "model",
	) || !gjson.GetBytes(payload, contentPath+".parts").IsArray() {
		return payload, false
	}
	fc := map[string]any{"name": name}
	if callID != "" {
		fc["id"] = callID
	}
	if args.Exists() {
		fc["args"] = args.Value()
	}
	part := map[string]any{"functionCall": fc}
	if thoughtSig == "" {
		hasFunctionCall := false
		gjson.GetBytes(payload, contentPath+".parts").ForEach(
			func(_, existingPart gjson.Result) bool {
				hasFunctionCall = translatorcommon.GeminiFunctionCall(existingPart).Exists()
				return !hasFunctionCall
			},
		)
		if !hasFunctionCall {
			thoughtSig = "skip_thought_signature_validator"
		}
	}
	if thoughtSig != "" {
		part["thoughtSignature"] = thoughtSig
	}
	updated, errSet := sjson.SetBytes(payload, contentPath+".parts.-1", part)
	if errSet != nil {
		return payload, false
	}
	return updated, true
}

func antigravityRemoveThoughtSignatureFromOtherParts(
	payload []byte,
	contentIndex int,
	signature, keepPartPath string,
) []byte {
	signature = strings.TrimSpace(signature)
	partsPath := fmt.Sprintf("request.contents.%d.parts", contentIndex)
	parts := gjson.GetBytes(payload, partsPath)
	if signature == "" || !parts.IsArray() {
		return payload
	}
	out := payload
	for partIndex, part := range parts.Array() {
		partPath := fmt.Sprintf("%s.%d", partsPath, partIndex)
		if partPath == keepPartPath || antigravityNativePartThoughtSignature(part) != signature {
			continue
		}
		out = antigravityRemovePartSignatures(out, partPath)
	}
	return out
}

func antigravityRemovePartSignatures(payload []byte, partPath string) []byte {
	prefix := partPath
	if prefix != "" {
		prefix += "."
	}
	for _, field := range []string{
		"thoughtSignature", "thought_signature", "extra_content.google.thoughtSignature",
		"extra_content.google.thought_signature", "extraContent.google.thoughtSignature",
		"extraContent.google.thought_signature",
	} {
		path := prefix + field
		for gjson.GetBytes(payload, path).Exists() {
			updated, err := sjson.DeleteBytes(payload, path)
			if err != nil || bytes.Equal(updated, payload) {
				break
			}
			payload = updated
		}
	}
	for _, shell := range []string{"extra_content.google", "extra_content", "extraContent.google", "extraContent"} {
		if node := gjson.GetBytes(payload, prefix+shell); node.IsObject() && len(node.Map()) == 0 {
			payload, _ = sjson.DeleteBytes(payload, prefix+shell)
		}
	}
	return payload
}

func antigravityHasNativeThoughtSignature(signature string) bool {
	signature = strings.TrimSpace(signature)
	return signature != "" &&
		!internalsignature.IsGeminiBypass(internalsignature.PayloadWithoutProviderPrefix(signature))
}

func antigravityReplayPartFingerprint(part gjson.Result) (kind, fingerprint string) {
	if translatorcommon.GeminiFunctionCall(part).Exists() || translatorcommon.GeminiFunctionResponse(part).Exists() {
		return "", ""
	}
	text := part.Get("text")
	if !text.Exists() {
		return "", ""
	}
	kind = "text"
	if part.Get("thought").Bool() {
		kind = "thought"
	}
	sum := sha256.Sum256([]byte(kind + "\x00" + text.String()))
	return kind, fmt.Sprintf("%x", sum[:])
}

func antigravityReplayPartOccurrence(
	parts []gjson.Result,
	targetPartIndex int,
	targetKind, targetHash string,
) int {
	occurrence := 0
	for partIndex := 0; partIndex < targetPartIndex && partIndex < len(parts); partIndex++ {
		kind, fingerprint := antigravityReplayPartFingerprint(parts[partIndex])
		if kind == targetKind && fingerprint == targetHash {
			occurrence++
		}
	}
	return occurrence
}

type antigravityReplayIndexedPart struct {
	contentIndex int
	partIndex    int
	part         gjson.Result
	functionCall gjson.Result
}

type antigravityReplayIndexedContent struct {
	content gjson.Result
	parts   []gjson.Result
}

// antigravityReplayRequestIndex is an immutable request-scoped view over one
// exact payload revision. Its no-copy GJSON values alias payload and must be
// discarded after any mutation.
type antigravityReplayRequestIndex struct {
	payload                     []byte
	validContents               bool
	contents                    []antigravityReplayIndexedContent
	functionCallsByID           map[string]antigravityReplayIndexedPart
	functionCallCountsByID      map[string]int
	functionResponseContentByID map[string]int
	functionResponsePartsByID   map[string][]antigravityReplayPartKey
	contextFingerprints         *antigravityReplayContextFingerprints
}

func newAntigravityReplayRequestIndex(payload []byte) *antigravityReplayRequestIndex {
	index := &antigravityReplayRequestIndex{
		payload:                     payload,
		functionCallsByID:           make(map[string]antigravityReplayIndexedPart),
		functionCallCountsByID:      make(map[string]int),
		functionResponseContentByID: make(map[string]int),
		functionResponsePartsByID:   make(map[string][]antigravityReplayPartKey),
	}
	contentsResult := util.GetGJSONBytesNoCopy(payload, "request.contents")
	index.validContents = contentsResult.IsArray()
	if index.validContents {
		contents := contentsResult.Array()
		index.contents = make([]antigravityReplayIndexedContent, len(contents))
		for contentIndex, content := range contents {
			indexedContent := antigravityReplayIndexedContent{content: content}
			partsResult := content.Get("parts")
			if partsResult.IsArray() {
				indexedContent.parts = partsResult.Array()
			}
			index.contents[contentIndex] = indexedContent
			for partIndex, part := range indexedContent.parts {
				if functionCall := translatorcommon.GeminiFunctionCall(part); functionCall.Exists() {
					callID := strings.TrimSpace(functionCall.Get("id").String())
					if callID != "" {
						index.functionCallCountsByID[callID]++
					}
					if _, exists := index.functionCallsByID[callID]; callID != "" && !exists {
						index.functionCallsByID[callID] = antigravityReplayIndexedPart{
							contentIndex: contentIndex,
							partIndex:    partIndex,
							part:         part,
							functionCall: functionCall,
						}
					}
				}
				if functionResponse := translatorcommon.GeminiFunctionResponse(part); functionResponse.Exists() {
					callID := strings.TrimSpace(functionResponse.Get("id").String())
					if _, exists := index.functionResponseContentByID[callID]; callID != "" && !exists {
						index.functionResponseContentByID[callID] = contentIndex
					}
					if callID != "" {
						key := antigravityReplayPartKey{contentIndex: contentIndex, partIndex: partIndex}
						index.functionResponsePartsByID[callID] = append(
							index.functionResponsePartsByID[callID],
							key,
						)
					}
				}
			}
		}
	}
	index.contextFingerprints = newAntigravityReplayContextFingerprints(
		payload,
		index.contents,
		index.validContents,
	)
	return index
}

func (i *antigravityReplayRequestIndex) functionCallPartLocation(
	callID string,
) (antigravityReplayIndexedPart, bool) {
	if i == nil {
		return antigravityReplayIndexedPart{}, false
	}
	location, ok := i.functionCallsByID[strings.TrimSpace(callID)]
	return location, ok
}

func (i *antigravityReplayRequestIndex) functionResponseContentIndex(callID string) (int, bool) {
	if i == nil {
		return -1, false
	}
	contentIndex, ok := i.functionResponseContentByID[strings.TrimSpace(callID)]
	return contentIndex, ok
}

func (i *antigravityReplayRequestIndex) functionResponseContentIndexForReplay(
	itemResult gjson.Result,
) (int, string, bool) {
	for _, candidateID := range antigravityFunctionResponseReplayIDs(itemResult) {
		if contentIndex, ok := i.functionResponseContentIndex(candidateID); ok {
			return contentIndex, candidateID, true
		}
	}
	return -1, "", false
}

func (i *antigravityReplayRequestIndex) contextFingerprint(beforeContentIndex int) string {
	if i == nil || i.contextFingerprints == nil {
		return ""
	}
	return i.contextFingerprints.at(beforeContentIndex)
}

func (i *antigravityReplayRequestIndex) contextMatches(itemResult gjson.Result, contentIndex int) bool {
	expected := strings.TrimSpace(itemResult.Get("contextHash").String())
	return expected == "" || expected == i.contextFingerprint(contentIndex)
}

func (i *antigravityReplayRequestIndex) pendingModelContentIndex() (contentIndex int, basePartIndex int) {
	if i == nil || len(i.contents) == 0 {
		return 0, 0
	}
	lastIndex := len(i.contents) - 1
	last := i.contents[lastIndex]
	if strings.EqualFold(strings.TrimSpace(last.content.Get("role").String()), "model") {
		for _, part := range last.parts {
			if translatorcommon.GeminiFunctionResponse(part).Exists() {
				return len(i.contents), 0
			}
		}
		return lastIndex, len(last.parts)
	}
	return len(i.contents), 0
}

func (i *antigravityReplayRequestIndex) thoughtSignaturePartIndex(
	itemResult gjson.Result,
) (contentIndex int, partIndex int, ok bool) {
	contentIndex = int(itemResult.Get("contentIndex").Int())
	if i == nil || contentIndex < 0 || contentIndex >= len(i.contents) {
		return -1, -1, false
	}
	content := i.contents[contentIndex]
	if !strings.EqualFold(strings.TrimSpace(content.content.Get("role").String()), "model") {
		return -1, -1, false
	}
	if !i.contextMatches(itemResult, contentIndex) {
		return -1, -1, false
	}
	parts := content.parts
	targetKind := strings.TrimSpace(itemResult.Get("targetKind").String())
	targetHash := strings.TrimSpace(itemResult.Get("targetHash").String())
	partIndex = -1
	if targetHash != "" {
		if targetOccurrence := itemResult.Get("targetOccurrence"); targetOccurrence.Exists() {
			wantedOccurrence := int(targetOccurrence.Int())
			occurrence := 0
			for candidateIndex, part := range parts {
				kind, fingerprint := antigravityReplayPartFingerprint(part)
				if fingerprint != targetHash || (targetKind != "" && kind != targetKind) {
					continue
				}
				if occurrence == wantedOccurrence {
					partIndex = candidateIndex
					break
				}
				occurrence++
			}
		} else {
			candidateIndex := int(itemResult.Get("partIndex").Int())
			if candidateIndex >= 0 && candidateIndex < len(parts) {
				kind, fingerprint := antigravityReplayPartFingerprint(parts[candidateIndex])
				if fingerprint == targetHash && (targetKind == "" || kind == targetKind) {
					partIndex = candidateIndex
				}
			}
			if partIndex < 0 {
				for candidateIndex, part := range parts {
					kind, fingerprint := antigravityReplayPartFingerprint(part)
					if fingerprint == targetHash && (targetKind == "" || kind == targetKind) {
						partIndex = candidateIndex
						break
					}
				}
			}
		}
	} else {
		candidateIndex := int(itemResult.Get("partIndex").Int())
		if candidateIndex >= 0 && candidateIndex < len(parts) && parts[candidateIndex].Type != gjson.Null {
			if kind, _ := antigravityReplayPartFingerprint(parts[candidateIndex]); kind != "" {
				partIndex = candidateIndex
			}
		}
		if partIndex < 0 {
			for candidateIndex, part := range slices.Backward(parts) {
				if kind, _ := antigravityReplayPartFingerprint(part); kind != "" {
					partIndex = candidateIndex
					break
				}
			}
		}
	}
	if partIndex < 0 {
		return -1, -1, false
	}
	return contentIndex, partIndex, true
}

func (i *antigravityReplayRequestIndex) hasThoughtSignatureAt(itemResult gjson.Result) bool {
	contentIndex, partIndex, ok := i.thoughtSignaturePartIndex(itemResult)
	if !ok {
		return false
	}
	return antigravityHasNativeThoughtSignature(
		antigravityNativePartThoughtSignature(i.contents[contentIndex].parts[partIndex]),
	)
}

func (i *antigravityReplayRequestIndex) functionCallPartLocationForReplayWithSchemas(
	itemResult gjson.Result,
	toolSchemas antigravityReplayTools,
) (antigravityReplayIndexedPart, bool) {
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	if name == "" || !args.Exists() {
		return antigravityReplayIndexedPart{}, false
	}
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if callID == "" {
		callID = strings.TrimSpace(itemResult.Get("id").String())
	}
	stableID := util.GeminiClaudeToolUseID(callID, name, args.Raw)
	candidateIDs := []string{callID}
	if stableID != "" && stableID != callID {
		candidateIDs = append(candidateIDs, stableID)
	}
	for _, candidateID := range candidateIDs {
		if candidateID == "" {
			continue
		}
		location, found := i.functionCallPartLocation(candidateID)
		if !found {
			continue
		}
		if i.functionCallCountsByID[candidateID] > 1 {
			ci := int(itemResult.Get("contentIndex").Int())
			if ci < 0 || ci >= len(i.contents) ||
				strings.TrimSpace(itemResult.Get("contextHash").String()) == "" {
				return antigravityReplayIndexedPart{}, false
			}
			found = false
			for pi, part := range i.contents[ci].parts {
				functionCall := translatorcommon.GeminiFunctionCall(part)
				if strings.TrimSpace(functionCall.Get("id").String()) != candidateID {
					continue
				}
				if found {
					return antigravityReplayIndexedPart{}, false
				}
				location = antigravityReplayIndexedPart{
					contentIndex: ci, partIndex: pi, part: part, functionCall: functionCall,
				}
				found = true
			}
			if !found {
				return antigravityReplayIndexedPart{}, false
			}
		}
		if i.contextMatches(itemResult, location.contentIndex) &&
			antigravityFunctionCallMatchesReplayItem(location.functionCall, itemResult, toolSchemas) {
			return location, true
		}
		return antigravityReplayIndexedPart{}, false
	}

	cachedContentIndex := int(itemResult.Get("contentIndex").Int())
	if targetOccurrence := itemResult.Get("targetOccurrence"); targetOccurrence.Exists() {
		if cachedContentIndex < 0 || cachedContentIndex >= len(i.contents) ||
			!i.contextMatches(itemResult, cachedContentIndex) {
			return antigravityReplayIndexedPart{}, false
		}
		wantedOccurrence := int(targetOccurrence.Int())
		occurrence := 0
		for partIndex, part := range i.contents[cachedContentIndex].parts {
			functionCall := translatorcommon.GeminiFunctionCall(part)
			functionCallID := functionCall.Get("id").String()
			mismatchedOpaqueID := util.IsGeminiClaudeToolUseID(functionCallID) && functionCallID != stableID
			if !functionCall.Exists() || mismatchedOpaqueID ||
				!antigravityFunctionCallMatchesReplayItem(functionCall, itemResult, toolSchemas) {
				continue
			}
			if occurrence == wantedOccurrence {
				return antigravityReplayIndexedPart{
					contentIndex: cachedContentIndex,
					partIndex:    partIndex,
					part:         part,
					functionCall: functionCall,
				}, true
			}
			occurrence++
		}
		return antigravityReplayIndexedPart{}, false
	}

	matches := make([]antigravityReplayIndexedPart, 0, 1)
	for contentIndex, content := range i.contents {
		if !i.contextMatches(itemResult, contentIndex) {
			continue
		}
		for partIndex, part := range content.parts {
			functionCall := translatorcommon.GeminiFunctionCall(part)
			functionCallID := functionCall.Get("id").String()
			mismatchedOpaqueID := util.IsGeminiClaudeToolUseID(functionCallID) && functionCallID != stableID
			if !functionCall.Exists() || mismatchedOpaqueID {
				continue
			}
			if antigravityFunctionCallMatchesReplayItem(functionCall, itemResult, toolSchemas) {
				matches = append(
					matches, antigravityReplayIndexedPart{
						contentIndex: contentIndex,
						partIndex:    partIndex,
						part:         part,
						functionCall: functionCall,
					},
				)
			}
		}
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	return antigravityReplayIndexedPart{}, false
}

func (i *antigravityReplayRequestIndex) functionCallProvenanceLocation(
	itemResult gjson.Result,
	toolSchemas antigravityReplayTools,
) (antigravityReplayIndexedPart, bool) {
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if name == "" || !args.Exists() || callID == "" {
		return antigravityReplayIndexedPart{}, false
	}
	stableID := util.GeminiClaudeToolUseID(callID, name, args.Raw)
	if stableID == "" || stableID == callID {
		return antigravityReplayIndexedPart{}, false
	}
	location, found := i.functionCallPartLocation(stableID)
	if !found || !antigravityFunctionCallMatchesReplayItem(location.functionCall, itemResult, toolSchemas) {
		return antigravityReplayIndexedPart{}, false
	}
	return location, true
}

type antigravityReplayContextFingerprints struct {
	contents     []antigravityReplayIndexedContent
	replacements map[antigravityReplayPartKey][]byte
	hasher       hash.Hash
	sums         []string
	wroteBytes   bool
	valid        bool
}

func newAntigravityReplayContextFingerprints(
	payload []byte,
	contents []antigravityReplayIndexedContent,
	valid bool,
) *antigravityReplayContextFingerprints {
	fingerprints := &antigravityReplayContextFingerprints{
		valid:    valid,
		contents: contents,
		hasher:   sha256.New(),
	}
	if !valid {
		fingerprints.sums = []string{""}
		return fingerprints
	}
	for _, path := range []string{"request.systemInstruction", "request.tools", "request.toolConfig"} {
		if value := util.GetGJSONBytesNoCopy(payload, path); value.Exists() {
			fingerprints.writeString(path)
			fingerprints.writeByte(0)
			fingerprints.write(antigravityCanonicalReplayJSON([]byte(value.Raw)))
			fingerprints.writeByte(0)
		}
	}
	fingerprints.sums = []string{fingerprints.sum()}
	return fingerprints
}

func (f *antigravityReplayContextFingerprints) write(data []byte) {
	if len(data) == 0 {
		return
	}
	_, _ = f.hasher.Write(data)
	f.wroteBytes = true
}

func (f *antigravityReplayContextFingerprints) writeString(value string) {
	if value == "" {
		return
	}
	_, _ = io.WriteString(f.hasher, value)
	f.wroteBytes = true
}

func (f *antigravityReplayContextFingerprints) writeByte(value byte) {
	f.write([]byte{value})
}

func (f *antigravityReplayContextFingerprints) sum() string {
	if !f.wroteBytes {
		return ""
	}
	return hex.EncodeToString(f.hasher.Sum(nil))
}

func (f *antigravityReplayContextFingerprints) at(beforeContentIndex int) string {
	if f == nil || !f.valid || beforeContentIndex < 0 || beforeContentIndex > len(f.contents) {
		return ""
	}
	for len(f.sums) <= beforeContentIndex {
		contentIndex := len(f.sums) - 1
		content := f.contents[contentIndex]
		f.writeString(strings.ToLower(strings.TrimSpace(content.content.Get("role").String())))
		f.writeByte(0)
		for partIndex, part := range content.parts {
			normalized := []byte(part.Raw)
			if replacement, ok := f.replacements[antigravityReplayPartKey{
				contentIndex: contentIndex, partIndex: partIndex,
			}]; ok {
				normalized = replacement
			}
			normalized = antigravityRemovePartSignatures(normalized, "")
			f.write(antigravityCanonicalReplayJSON(normalized))
			f.writeByte(0)
		}
		f.sums = append(f.sums, f.sum())
	}
	return f.sums[beforeContentIndex]
}

func antigravityReplayContextFingerprint(payload []byte, beforeContentIndex int) string {
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() || beforeContentIndex < 0 {
		return ""
	}
	contentArr := contents.Array()
	if beforeContentIndex > len(contentArr) {
		return ""
	}
	var builder strings.Builder
	for _, path := range []string{"request.systemInstruction", "request.tools", "request.toolConfig"} {
		if value := gjson.GetBytes(payload, path); value.Exists() {
			builder.WriteString(path)
			builder.WriteByte('\x00')
			builder.Write(antigravityCanonicalReplayJSON([]byte(value.Raw)))
			builder.WriteByte('\x00')
		}
	}
	for ci := range beforeContentIndex {
		content := contentArr[ci]
		builder.WriteString(strings.ToLower(strings.TrimSpace(content.Get("role").String())))
		builder.WriteByte('\x00')
		parts := content.Get("parts")
		if !parts.IsArray() {
			continue
		}
		parts.ForEach(
			func(_, part gjson.Result) bool {
				normalized := []byte(part.Raw)
				normalized = antigravityRemovePartSignatures(normalized, "")
				builder.Write(antigravityCanonicalReplayJSON(normalized))
				builder.WriteByte('\x00')
				return true
			},
		)
	}
	if builder.Len() == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(builder.String()))
	return fmt.Sprintf("%x", sum[:])
}

type antigravityReplayTool struct {
	legacyPrefix string
	schema       any
}

type antigravityReplayTools map[string]antigravityReplayTool

func antigravityReplayToolSchemasFromRequests(rawRequests ...[]byte) antigravityReplayTools {
	toolSchemas := make(antigravityReplayTools)
	for _, raw := range rawRequests {
		if len(raw) == 0 {
			continue
		}
		nameMap := util.SanitizedFunctionNameMap(raw)
		tools := util.GetGJSONBytesNoCopy(raw, "tools")
		if !tools.IsArray() {
			continue
		}
		for _, tool := range tools.Array() {
			candidates := []gjson.Result{tool}
			if function := tool.Get("function"); function.Exists() {
				candidates = append(candidates, function)
			}
			for _, candidate := range candidates {
				name := strings.TrimSpace(candidate.Get("name").String())
				if name == "" {
					continue
				}
				var schema gjson.Result
				for _, path := range []string{
					"input_schema", "parameters",
					"parametersJsonSchema", "parameters_json_schema",
				} {
					if value := candidate.Get(path); value.Exists() && value.IsObject() {
						schema = value
						break
					}
				}
				if !schema.Exists() {
					continue
				}
				schemaValue, err := util.DecodeJSON([]byte(schema.Raw))
				if err != nil {
					continue
				}
				// Calls use the upstream name; legacy IDs use the original client name.
				wireName := translatorcommon.AntigravityToolNameToUpstream(util.MapSanitizedFunctionName(nameMap, name))
				if _, exists := toolSchemas[wireName]; !exists && wireName != "" {
					toolSchemas[wireName] = antigravityReplayTool{
						legacyPrefix: util.SanitizeClaudeToolID(name) + "-", schema: schemaValue,
					}
				}
			}
		}
	}
	return toolSchemas
}

func antigravityReplayJSONValue(result gjson.Result) (any, bool) {
	raw := result.Raw
	if result.Type == gjson.String {
		raw = result.String()
	}
	value, err := util.DecodeJSON([]byte(raw))
	return value, err == nil
}

func antigravityNormalizeReplayToolValue(value, schema any) any {
	schemaObject, _ := schema.(map[string]any)
	switch typed := value.(type) {
	case map[string]any:
		normalized := make(map[string]any, len(typed))
		properties, _ := schemaObject["properties"].(map[string]any)
		for key, child := range typed {
			childSchema := properties[key]
			normalizedChild := antigravityNormalizeReplayToolValue(child, childSchema)
			if propertySchema, ok := childSchema.(map[string]any); ok {
				if defaultValue, hasDefault := propertySchema["default"]; hasDefault && reflect.DeepEqual(
					normalizedChild, antigravityNormalizeReplayToolValue(defaultValue, childSchema),
				) {
					continue
				}
			}
			normalized[key] = normalizedChild
		}
		return normalized
	case []any:
		itemSchema := schemaObject["items"]
		normalized := make([]any, len(typed))
		for index, child := range typed {
			normalized[index] = antigravityNormalizeReplayToolValue(child, itemSchema)
		}
		return normalized
	default:
		return value
	}
}

func antigravityFunctionCallMatchesReplayItem(
	functionCall, itemResult gjson.Result,
	toolSchemas antigravityReplayTools,
) bool {
	name := strings.TrimSpace(itemResult.Get("name").String())
	if name == "" || strings.TrimSpace(functionCall.Get("name").String()) != name {
		return false
	}
	currentArgs := functionCall.Get("args")
	nativeArgs := itemResult.Get("args")
	if !currentArgs.Exists() || !nativeArgs.Exists() {
		return false
	}
	if util.JSONEqual([]byte(currentArgs.Raw), []byte(nativeArgs.Raw)) {
		return true
	}
	tool, okSchema := toolSchemas[name]
	if !okSchema {
		return false
	}
	currentValue, okCurrent := antigravityReplayJSONValue(currentArgs)
	nativeValue, okNative := antigravityReplayJSONValue(nativeArgs)
	if !okCurrent || !okNative {
		return false
	}
	return reflect.DeepEqual(
		antigravityNormalizeReplayToolValue(currentValue, tool.schema),
		antigravityNormalizeReplayToolValue(nativeValue, tool.schema),
	)
}

func antigravityPayloadHasClaudeToolProvenanceID(payload []byte) bool {
	return antigravityCountClaudeToolProvenanceIDs(payload) > 0
}

func antigravitySyntheticToolCallID(reservedID string) string {
	sum := sha256.Sum256([]byte("antigravity-degraded-tool-call\x00" + reservedID))
	return fmt.Sprintf("call_%x", sum[:6])
}

// degradeAntigravityClaudeToolProvenanceIDs rewrites unresolved reserved tool
// provenance IDs to deterministic neutral IDs. A valid signature on the first
// function call is preserved; otherwise it receives Gemini's bypass sentinel.
// Parallel siblings lose stale signatures so the turn has one leading signature.
func degradeAntigravityClaudeToolProvenanceIDs(payload []byte) ([]byte, int) {
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return payload, 0
	}
	type partReplacement struct {
		start    int
		end      int
		original []byte
		data     []byte
	}
	replacements := make([]partReplacement, 0)
	for _, content := range contents.Array() {
		parts := content.Get("parts")
		if !parts.IsArray() {
			continue
		}
		seenFunctionCallInTurn := false
		for _, part := range parts.Array() {
			if functionCall := translatorcommon.GeminiFunctionCall(part); functionCall.Exists() {
				isFirstFunctionCall := !seenFunctionCallInTurn
				seenFunctionCallInTurn = true
				id := strings.TrimSpace(functionCall.Get("id").String())
				if !util.IsGeminiClaudeToolUseID(id) {
					continue
				}
				field := "functionCall"
				if !part.Get(field).IsObject() {
					field = "function_call"
				}
				updatedPart, errSet := sjson.SetBytes(
					[]byte(part.Raw), field+".id", antigravitySyntheticToolCallID(id),
				)
				if errSet != nil {
					return payload, 0
				}
				signature := antigravityNativePartThoughtSignature(part)
				if !isFirstFunctionCall || !antigravityHasNativeThoughtSignature(signature) {
					updatedPart = antigravityRemovePartSignatures(updatedPart, "")
					if isFirstFunctionCall {
						updatedPart, errSet = sjson.SetBytes(
							updatedPart,
							"thoughtSignature",
							internalsignature.GeminiSkipThoughtSignatureValidator,
						)
						if errSet != nil {
							return payload, 0
						}
					}
				}
				replacements = append(
					replacements, partReplacement{
						start:    part.Index,
						end:      part.Index + len(part.Raw),
						original: []byte(part.Raw),
						data:     updatedPart,
					},
				)
				continue
			}
			if functionResponse := translatorcommon.GeminiFunctionResponse(part); functionResponse.Exists() {
				id := strings.TrimSpace(functionResponse.Get("id").String())
				if !util.IsGeminiClaudeToolUseID(id) {
					continue
				}
				field := "functionResponse"
				if !part.Get(field).IsObject() {
					field = "function_response"
				}
				updatedPart, errSet := sjson.SetBytes(
					[]byte(part.Raw), field+".id", antigravitySyntheticToolCallID(id),
				)
				if errSet != nil {
					return payload, 0
				}
				replacements = append(
					replacements, partReplacement{
						start:    part.Index,
						end:      part.Index + len(part.Raw),
						original: []byte(part.Raw),
						data:     updatedPart,
					},
				)
			}
		}
	}
	if len(replacements) == 0 {
		return payload, 0
	}

	outputSize := len(payload)
	last := 0
	for _, replacement := range replacements {
		if replacement.start < last || replacement.start < 0 || replacement.end < replacement.start ||
			replacement.end > len(payload) ||
			!bytes.Equal(payload[replacement.start:replacement.end], replacement.original) {
			return payload, 0
		}
		outputSize += len(replacement.data) - (replacement.end - replacement.start)
		if outputSize < 0 {
			return payload, 0
		}
		last = replacement.end
	}
	out := make([]byte, 0, outputSize)
	last = 0
	for _, replacement := range replacements {
		if replacement.start < last || replacement.start < 0 || replacement.end < replacement.start ||
			replacement.end > len(payload) {
			return payload, 0
		}
		out = append(out, payload[last:replacement.start]...)
		out = append(out, replacement.data...)
		last = replacement.end
	}
	out = append(out, payload[last:]...)
	return out, len(replacements)
}

func antigravityRepairUnsignedFirstFunctionCalls(payload []byte) []byte {
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return payload
	}
	out := payload
	for ci, content := range contents.Array() {
		if !strings.EqualFold(strings.TrimSpace(content.Get("role").String()), "model") {
			continue
		}
		parts := content.Get("parts")
		if !parts.IsArray() {
			continue
		}
		for pi, part := range parts.Array() {
			if !translatorcommon.GeminiFunctionCall(part).Exists() {
				continue
			}
			if antigravityNativePartThoughtSignature(part) == "" {
				out, _ = sjson.SetBytes(
					out,
					fmt.Sprintf("request.contents.%d.parts.%d.thoughtSignature", ci, pi),
					internalsignature.GeminiSkipThoughtSignatureValidator,
				)
			}
			break
		}
	}
	return out
}

func antigravityCanonicalReplayJSON(raw []byte) []byte {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return bytes.TrimSpace(raw)
	}
	canonical, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return bytes.TrimSpace(raw)
	}
	return canonical
}

func antigravityReplayItemContextMatches(payload []byte, itemResult gjson.Result, contentIndex int) bool {
	expected := strings.TrimSpace(itemResult.Get("contextHash").String())
	return expected == "" || expected == antigravityReplayContextFingerprint(payload, contentIndex)
}

func antigravitySetReplayItemContextHash(item []byte, payload []byte, contentIndex int) []byte {
	return antigravitySetReplayItemContextHashValue(
		item, newAntigravityReplayRequestIndex(payload).contextFingerprint(contentIndex),
	)
}

func antigravitySetReplayItemContextHashValue(item []byte, contextHash string) []byte {
	if contextHash != "" {
		item, _ = sjson.SetBytes(item, "contextHash", contextHash)
	}
	return item
}

//goland:noinspection DuplicatedCode
func antigravityThoughtSignatureReplayPartPath(payload []byte, itemResult gjson.Result) (string, bool) {
	ci := int(itemResult.Get("contentIndex").Int())
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return "", false
	}
	contentArr := contents.Array()
	if ci < 0 || ci >= len(contentArr) || !strings.EqualFold(
		strings.TrimSpace(contentArr[ci].Get("role").String()), "model",
	) {
		return "", false
	}
	parts := contentArr[ci].Get("parts")
	if !parts.IsArray() {
		return "", false
	}
	if !antigravityReplayItemContextMatches(payload, itemResult, ci) {
		return "", false
	}
	partArr := parts.Array()
	targetKind := strings.TrimSpace(itemResult.Get("targetKind").String())
	targetHash := strings.TrimSpace(itemResult.Get("targetHash").String())
	if targetHash != "" {
		if targetOccurrence := itemResult.Get("targetOccurrence"); targetOccurrence.Exists() {
			wanted := int(targetOccurrence.Int())
			occurrence := 0
			for pi, part := range partArr {
				kind, fingerprint := antigravityReplayPartFingerprint(part)
				if fingerprint != targetHash || (targetKind != "" && kind != targetKind) {
					continue
				}
				if occurrence == wanted {
					return fmt.Sprintf("request.contents.%d.parts.%d", ci, pi), true
				}
				occurrence++
			}
			return "", false
		}
		pi := int(itemResult.Get("partIndex").Int())
		if pi >= 0 && pi < len(partArr) {
			kind, fingerprint := antigravityReplayPartFingerprint(partArr[pi])
			if fingerprint == targetHash && (targetKind == "" || kind == targetKind) {
				return fmt.Sprintf("request.contents.%d.parts.%d", ci, pi), true
			}
		}
		for pi, part := range partArr {
			kind, fingerprint := antigravityReplayPartFingerprint(part)
			if fingerprint == targetHash && (targetKind == "" || kind == targetKind) {
				return fmt.Sprintf("request.contents.%d.parts.%d", ci, pi), true
			}
		}
		return "", false
	}

	pi := int(itemResult.Get("partIndex").Int())
	if pi >= 0 && pi < len(partArr) && partArr[pi].Type != gjson.Null {
		if kind, _ := antigravityReplayPartFingerprint(partArr[pi]); kind != "" {
			return fmt.Sprintf("request.contents.%d.parts.%d", ci, pi), true
		}
	}
	// Legacy cache entries may point at a streamed signature-only part after
	// multiple text chunks. Attach them to the last semantic part in the same
	// model content, never to a different turn.
	for candidate, p := range slices.Backward(partArr) {
		if kind, _ := antigravityReplayPartFingerprint(p); kind != "" {
			return fmt.Sprintf("request.contents.%d.parts.%d", ci, candidate), true
		}
	}
	return "", false
}

func antigravityExistingReplayPartPath(payload []byte, contentIndex int, partIndex int) (string, bool) {
	if contentIndex < 0 || partIndex < 0 {
		return "", false
	}
	partsPath := fmt.Sprintf("request.contents.%d.parts", contentIndex)
	parts := gjson.GetBytes(payload, partsPath)
	if !parts.IsArray() {
		return "", false
	}
	arr := parts.Array()
	if partIndex >= len(arr) || arr[partIndex].Type == gjson.Null {
		return "", false
	}
	return fmt.Sprintf("%s.%d", partsPath, partIndex), true
}

func antigravityReplayPartWritePath(payload []byte, contentIndex int, partIndex int) string {
	if path, ok := antigravityExistingReplayPartPath(payload, contentIndex, partIndex); ok {
		return path
	}
	partsPath := fmt.Sprintf("request.contents.%d.parts", contentIndex)
	if gjson.GetBytes(payload, partsPath).IsArray() {
		return partsPath + ".-1"
	}
	return partsPath + ".0"
}

func insertAntigravityReasoningReplayItems(payload []byte, items [][]byte) ([]byte, bool) {
	return insertAntigravityReasoningReplayItemsWithSchemas(payload, items, nil)
}

func insertAntigravityReasoningReplayItemsWithSchemas(
	payload []byte,
	items [][]byte,
	toolSchemas antigravityReplayTools,
) ([]byte, bool) {
	out := payload
	changed := false
	for _, item := range items {
		itemResult := gjson.ParseBytes(item)
		switch strings.TrimSpace(itemResult.Get("type").String()) {
		case "thought_signature":
			sig := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
			if sig == "" {
				continue
			}
			partPath, exists := antigravityThoughtSignatureReplayPartPath(out, itemResult)
			if !exists {
				continue
			}
			path := partPath + ".thoughtSignature"
			if antigravityHasNativeThoughtSignature(gjson.GetBytes(out, path).String()) {
				continue
			}
			ci := int(itemResult.Get("contentIndex").Int())
			out = antigravityRemoveThoughtSignatureFromOtherParts(out, ci, sig, partPath)
			updated, err := sjson.SetBytes(antigravityRemovePartSignatures(out, partPath), path, sig)
			if err != nil {
				continue
			}
			out = updated
			changed = true
		case "function_call_part":
			updated, ok := mergeAntigravityFunctionCallPartReplayWithSchemas(out, itemResult, toolSchemas)
			if ok {
				out = updated
				changed = true
			}
		}
	}
	return out, changed
}

func antigravityNativeFunctionCallJSON(itemResult gjson.Result, fallbackID string) ([]byte, bool) {
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	if name == "" || !args.Exists() {
		return nil, false
	}
	functionCall := []byte(`{"name":""}`)
	functionCall, _ = sjson.SetBytes(functionCall, "name", name)
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if callID == "" {
		callID = fallbackID
	}
	if callID != "" {
		functionCall, _ = sjson.SetBytes(functionCall, "id", callID)
	}
	if args.Type == gjson.String {
		if parsed := gjson.Parse(args.String()); parsed.Exists() {
			functionCall, _ = sjson.SetRawBytes(functionCall, "args", []byte(parsed.Raw))
		} else {
			functionCall, _ = sjson.SetBytes(functionCall, "args", args.String())
		}
	} else {
		functionCall, _ = sjson.SetRawBytes(functionCall, "args", []byte(args.Raw))
	}
	return functionCall, true
}

func antigravityFunctionResponsesCanRestoreID(payload []byte, currentID, nativeName string) bool {
	if currentID == "" {
		return true
	}
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return false
	}
	valid := true
	contents.ForEach(
		func(_, content gjson.Result) bool {
			content.Get("parts").ForEach(
				func(_, part gjson.Result) bool {
					response := translatorcommon.GeminiFunctionResponse(part)
					if !response.Exists() || strings.TrimSpace(response.Get("id").String()) != currentID {
						return true
					}
					name := strings.TrimSpace(response.Get("name").String())
					valid = name == "" || name == "unknown" || name == nativeName
					return valid
				},
			)
			return valid
		},
	)
	return valid
}

func restoreAntigravityNativeFunctionCallReplay(
	payload []byte,
	contentIndex,
	partIndex int,
	itemResult gjson.Result,
	toolSchemas antigravityReplayTools,
	allowSignature bool,
) ([]byte, bool) {
	partPath := fmt.Sprintf("request.contents.%d.parts.%d", contentIndex, partIndex)
	currentCall := translatorcommon.GeminiFunctionCall(gjson.GetBytes(payload, partPath))
	if !currentCall.Exists() {
		return payload, false
	}
	currentID := strings.TrimSpace(currentCall.Get("id").String())
	nativeID := strings.TrimSpace(itemResult.Get("call_id").String())
	nativeName := strings.TrimSpace(itemResult.Get("name").String())
	stableID := util.GeminiClaudeToolUseID(nativeID, nativeName, itemResult.Get("args").Raw)
	restoreStableID := currentID != nativeID && currentID == stableID
	responseStart, responseEnd := 0, -1
	if restoreStableID {
		index := newAntigravityReplayRequestIndex(payload)
		if index.functionCallCountsByID[currentID] != 1 {
			if strings.TrimSpace(itemResult.Get("contextHash").String()) == "" ||
				int(itemResult.Get("contentIndex").Int()) != contentIndex ||
				!index.contextMatches(itemResult, contentIndex) {
				return payload, false
			}
			callsInContent := 0
			for _, part := range index.contents[contentIndex].parts {
				if strings.TrimSpace(translatorcommon.GeminiFunctionCall(part).Get("id").String()) == currentID {
					callsInContent++
				}
			}
			if callsInContent != 1 {
				return payload, false
			}
			responseStart = contentIndex
			for ci := contentIndex + 1; ci < len(index.contents) && responseEnd < 0; ci++ {
				for _, part := range index.contents[ci].parts {
					if strings.TrimSpace(translatorcommon.GeminiFunctionCall(part).Get("id").String()) == currentID {
						responseEnd = ci
						break
					}
				}
			}
		}
	}
	restoreIdentity := currentID == nativeID || restoreStableID
	if !restoreIdentity && toolSchemas != nil {
		prefix := toolSchemas[nativeName].legacyPrefix
		suffix, matches := strings.CutPrefix(currentID, prefix)
		if prefix == "" || currentID != "" && (!matches || suffix == "") {
			return payload, false
		}
		if currentID != "" && newAntigravityReplayRequestIndex(payload).functionCallCountsByID[currentID] != 1 {
			return payload, false
		}
		restoreIdentity = true
	}
	if !restoreIdentity {
		signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
		if !allowSignature || signature == "" || antigravityHasNativeThoughtSignature(
			antigravityNativePartThoughtSignature(gjson.GetBytes(payload, partPath)),
		) {
			return payload, false
		}
		payload = antigravityRemoveThoughtSignatureFromOtherParts(payload, contentIndex, signature, partPath)
		updated, errSet := sjson.SetBytes(
			antigravityRemovePartSignatures(payload, partPath), partPath+".thoughtSignature", signature,
		)
		return updated, errSet == nil
	}
	if currentID != nativeID && !antigravityFunctionResponsesCanRestoreID(payload, currentID, nativeName) {
		return payload, false
	}
	nativeCall, okCall := antigravityNativeFunctionCallJSON(itemResult, currentID)
	if !okCall {
		return payload, false
	}
	out, errSet := sjson.SetRawBytes(payload, partPath+".functionCall", nativeCall)
	if errSet != nil {
		return payload, false
	}
	out, _ = sjson.DeleteBytes(out, partPath+".function_call")
	signature := antigravityNativePartThoughtSignature(gjson.GetBytes(payload, partPath))
	if !antigravityHasNativeThoughtSignature(signature) {
		signature = ""
		if allowSignature {
			signature = strings.TrimSpace(itemResult.Get("thoughtSignature").String())
		}
	}
	out = antigravityRemovePartSignatures(out, partPath)
	if signature != "" {
		out = antigravityRemoveThoughtSignatureFromOtherParts(out, contentIndex, signature, partPath)
		out, _ = sjson.SetBytes(out, partPath+".thoughtSignature", signature)
	}
	out = restoreAntigravityFunctionResponseReplayIdentity(
		out, currentID, nativeID, nativeName, responseStart, responseEnd,
	)
	return out, !bytes.Equal(out, payload)
}

//goland:noinspection DuplicatedCode
func mergeAntigravityFunctionCallPartReplayWithSchemas(
	payload []byte,
	itemResult gjson.Result,
	toolSchemas antigravityReplayTools,
) ([]byte, bool) {
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	sig := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
	if name == "" || !args.Exists() {
		return payload, false
	}
	if ci, pi, exists := antigravityFunctionCallPartLocationForReplayWithSchemas(
		payload, itemResult, toolSchemas,
	); exists {
		return restoreAntigravityNativeFunctionCallReplay(payload, ci, pi, itemResult, toolSchemas, true)
	}
	if ci, pi, exists := antigravityFunctionCallProvenanceLocation(payload, itemResult, toolSchemas); exists {
		return restoreAntigravityNativeFunctionCallReplay(
			payload, ci, pi, itemResult, nil, antigravityReplayItemContextMatches(payload, itemResult, ci),
		)
	}
	if callID != "" {
		stableID := util.GeminiClaudeToolUseID(callID, name, args.Raw)
		if antigravityPayloadHasFunctionCallID(payload, callID) ||
			(stableID != "" && antigravityPayloadHasFunctionCallID(payload, stableID)) {
			// The ID is present but its semantic payload did not match above. Never
			// replay or reinsert an opaque signature onto that changed call.
			return payload, false
		}
		if frIndex, currentResponseID, ok := antigravityFunctionResponseContentIndexForReplay(payload, itemResult); ok {
			parallelModelIndex := frIndex - 1
			if parallelModelIndex >= 0 && strings.EqualFold(
				strings.TrimSpace(
					gjson.GetBytes(
						payload, fmt.Sprintf("request.contents.%d.role", parallelModelIndex),
					).String(),
				), "model",
			) && antigravityReplayItemContextMatches(payload, itemResult, parallelModelIndex) {
				if updated, appended := appendAntigravityFunctionCallToModelContent(
					payload, parallelModelIndex, name, callID, sig, args,
				); appended {
					return restoreAntigravityFunctionResponseReplayIdentity(
						updated, currentResponseID, callID, name, 0, -1,
					), true
				}
			}
			if antigravityReplayItemContextMatches(payload, itemResult, frIndex) {
				if updated, inserted := insertAntigravityModelFunctionCallBeforeContent(
					payload, frIndex, name, callID, sig, args,
				); inserted {
					return restoreAntigravityFunctionResponseReplayIdentity(
						updated, currentResponseID, callID, name, 0, -1,
					), true
				}
			}
		}
	} else {
		// Without a native call ID, only an exact semantic match is safe. Never
		// put an opaque signature on a different call at the old numeric slot.
		return payload, false
	}

	ci := antigravityReasoningReplayResolveContentIndex(payload, int(itemResult.Get("contentIndex").Int()))
	if ci < 0 || !antigravityReplayItemContextMatches(payload, itemResult, ci) {
		return payload, false
	}
	pi := int(itemResult.Get("partIndex").Int())
	out := payload
	changed := false

	partPath, exists := antigravityExistingReplayPartPath(out, ci, pi)
	if !exists {
		fc := map[string]any{"name": name, "id": callID}
		if args.Type == gjson.String {
			fc["args"] = args.String()
		} else {
			var parsed any
			if json.Unmarshal([]byte(args.Raw), &parsed) == nil {
				fc["args"] = parsed
			}
		}
		part := map[string]any{"functionCall": fc}
		if sig != "" {
			part["thoughtSignature"] = sig
		}
		if updated, err := sjson.SetBytes(out, antigravityReplayPartWritePath(out, ci, pi), part); err == nil {
			return updated, true
		}
		return payload, false
	}

	pathSig := partPath + ".thoughtSignature"
	if sig != "" && !antigravityHasNativeThoughtSignature(
		antigravityNativePartThoughtSignature(
			gjson.GetBytes(
				out, partPath,
			),
		),
	) {
		out = antigravityRemoveThoughtSignatureFromOtherParts(out, ci, sig, partPath)
		if updated, err := sjson.SetBytes(antigravityRemovePartSignatures(out, partPath), pathSig, sig); err == nil {
			out = updated
			changed = true
		}
	}
	pathFC := partPath + ".functionCall"
	if !translatorcommon.GeminiFunctionCall(gjson.GetBytes(out, partPath)).Exists() {
		fc := map[string]any{"name": name, "id": callID}
		if args.Type == gjson.String {
			fc["args"] = args.String()
		} else {
			var parsed any
			if json.Unmarshal([]byte(args.Raw), &parsed) == nil {
				fc["args"] = parsed
			}
		}
		if updated, err := sjson.SetBytes(out, pathFC, fc); err == nil {
			out = updated
			changed = true
		}
	}
	return out, changed
}

type antigravityPendingThoughtSignature struct {
	signature  string
	targetKind string
}

type antigravityPendingFunctionCall struct {
	partIndex int
	signature string
}

type antigravityReasoningReplayAccumulator struct {
	toolArguments           translatorcommon.VertexToolArguments
	pendingCalls            map[*translatorcommon.VertexToolCall]antigravityPendingFunctionCall
	invalidToolArguments    bool
	scope                   antigravityReasoningReplayScope
	responseContextHash     string
	items                   [][]byte
	seenFC                  map[string]bool
	seenSignatures          map[string]bool
	segmentOccurrences      map[string]int
	functionCallOccurrences map[string]int
	contentIndex            int
	nextPartIndex           int
	visibleText             strings.Builder
	thoughtText             strings.Builder
	visiblePartIndex        int
	thoughtPartIndex        int
	lastResponseKind        string
	pendingSignatures       []antigravityPendingThoughtSignature
	itemBytes               int
	overflow                bool
	terminal                bool
}

func newAntigravityReasoningReplayAccumulator(
	scope antigravityReasoningReplayScope,
	requestPayload []byte,
) *antigravityReasoningReplayAccumulator {
	if !scope.valid() {
		return nil
	}
	index := newAntigravityReplayRequestIndex(requestPayload)
	contentIndex, basePartIndex := index.pendingModelContentIndex()
	items := index.reasoningReplayItemsFromRequest()
	seenSignatures := make(map[string]bool, len(items))
	for _, item := range items {
		itemResult := gjson.ParseBytes(item)
		if signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String()); signature != "" {
			seenSignatures[signature] = true
		}
	}
	itemBytes := 0
	for _, item := range items {
		itemBytes += len(item)
	}
	segmentOccurrences := make(map[string]int)
	functionCallOccurrences := make(map[string]int)
	if contentIndex >= 0 && contentIndex < len(index.contents) {
		for _, part := range index.contents[contentIndex].parts {
			if functionCall := translatorcommon.GeminiFunctionCall(part); functionCall.Exists() {
				key := antigravityFunctionCallKey(
					functionCall.Get("name").String(), functionCall.Get("args").Raw, "",
				)
				if key != "" {
					functionCallOccurrences[key]++
				}
				continue
			}
			if kind, fingerprint := antigravityReplayPartFingerprint(part); fingerprint != "" {
				segmentOccurrences[kind+"\x00"+fingerprint]++
			}
		}
	}
	return &antigravityReasoningReplayAccumulator{
		scope:                   scope,
		responseContextHash:     index.contextFingerprint(contentIndex),
		items:                   items,
		seenFC:                  make(map[string]bool),
		seenSignatures:          seenSignatures,
		segmentOccurrences:      segmentOccurrences,
		functionCallOccurrences: functionCallOccurrences,
		contentIndex:            contentIndex,
		nextPartIndex:           basePartIndex,
		visiblePartIndex:        -1,
		thoughtPartIndex:        -1,
		itemBytes:               itemBytes,
		overflow: len(items) > internalcache.AntigravityReasoningReplayCacheMaxItemsPerEntry ||
			itemBytes > internalcache.AntigravityReasoningReplayCacheMaxBytesPerEntry,
	}
}

func antigravityReasoningReplayItemsFromRequest(payload []byte) [][]byte {
	return newAntigravityReplayRequestIndex(payload).reasoningReplayItemsFromRequest()
}

func (i *antigravityReplayRequestIndex) reasoningReplayItemsFromRequest() [][]byte {
	if i == nil || !i.validContents {
		return nil
	}
	items := make([][]byte, 0)
	for contentIndex, content := range i.contents {
		if !strings.EqualFold(strings.TrimSpace(content.content.Get("role").String()), "model") ||
			len(content.parts) == 0 {
			continue
		}
		functionCallOccurrences := make(map[string]int)
		for partIndex, part := range content.parts {
			signature := antigravityNativePartThoughtSignature(part)
			if !antigravityHasNativeThoughtSignature(signature) {
				signature = ""
			}
			if functionCall := translatorcommon.GeminiFunctionCall(part); functionCall.Exists() {
				key := antigravityFunctionCallKey(
					functionCall.Get("name").String(), functionCall.Get("args").Raw, "",
				)
				occurrence := functionCallOccurrences[key]
				if key != "" {
					functionCallOccurrences[key] = occurrence + 1
				}
				if item := buildAntigravityFunctionCallPartItem(
					contentIndex, partIndex, occurrence, functionCall, signature,
				); len(item) > 0 {
					items = append(
						items, antigravitySetReplayItemContextHashValue(
							item, i.contextFingerprint(contentIndex),
						),
					)
				}
				continue
			}
			if signature == "" || translatorcommon.GeminiFunctionResponse(part).Exists() {
				continue
			}
			targetPartIndex := partIndex
			kind, fingerprint := antigravityReplayPartFingerprint(part)
			if fingerprint == "" && partIndex > 0 {
				targetPartIndex = partIndex - 1
				kind, fingerprint = antigravityReplayPartFingerprint(content.parts[targetPartIndex])
			}
			if fingerprint == "" {
				continue
			}
			item := buildAntigravityThoughtSignatureItem(
				contentIndex, targetPartIndex, signature, kind, fingerprint,
			)
			item, _ = sjson.SetBytes(
				item,
				"targetOccurrence",
				antigravityReplayPartOccurrence(content.parts, targetPartIndex, kind, fingerprint),
			)
			items = append(
				items, antigravitySetReplayItemContextHashValue(
					item, i.contextFingerprint(contentIndex),
				),
			)
		}
	}
	return items
}

func (a *antigravityReasoningReplayAccumulator) appendItem(item []byte) {
	if a == nil || len(item) == 0 || a.overflow {
		return
	}
	if len(a.items)+1 > internalcache.AntigravityReasoningReplayCacheMaxItemsPerEntry ||
		a.itemBytes+len(item) > internalcache.AntigravityReasoningReplayCacheMaxBytesPerEntry {
		a.overflow = true
		return
	}
	a.items = append(a.items, item)
	a.itemBytes += len(item)
}

func (a *antigravityReasoningReplayAccumulator) attachDetachedSignatureToLastFunctionCall(signature string) {
	if a == nil || signature == "" {
		return
	}
	for itemIndex := len(a.items) - 1; itemIndex >= 0; itemIndex-- {
		item := gjson.ParseBytes(a.items[itemIndex])
		if item.Get("type").String() != "function_call_part" {
			continue
		}
		if strings.TrimSpace(item.Get("thoughtSignature").String()) != "" {
			return
		}
		updated, errSet := sjson.SetBytes(a.items[itemIndex], "thoughtSignature", signature)
		if errSet != nil {
			return
		}
		delta := len(updated) - len(a.items[itemIndex])
		if a.itemBytes+delta > internalcache.AntigravityReasoningReplayCacheMaxBytesPerEntry {
			a.overflow = true
			return
		}
		a.items[itemIndex] = updated
		a.itemBytes += delta
		return
	}
}

func (a *antigravityReasoningReplayAccumulator) observeSSELine(line []byte) {
	if a == nil {
		return
	}
	payload := jsonPayload(line)
	if payload == nil {
		return
	}
	a.observeResponsePayload(payload)
}

func (a *antigravityReasoningReplayAccumulator) observeResponsePayload(payload []byte) {
	a.toolArguments.NextFrame()
	defer func() {
		if a.terminal && a.toolArguments.CheckEnd() != nil {
			a.invalidToolArguments = true
		}
	}()
	root := gjson.ParseBytes(payload)
	if translatorcommon.GeminiTerminalFinish(root) != "" {
		a.terminal = true
	}
	parts := translatorcommon.GeminiField(
		root, gjson.Result.IsArray, "response.candidates", "candidates",
	).Get("0.content.parts")
	if !parts.IsArray() {
		return
	}
	parts.ForEach(
		func(_, part gjson.Result) bool {
			pi := a.nextPartIndex
			a.nextPartIndex++
			signature := antigravityNativePartThoughtSignature(part)
			if !antigravityHasNativeThoughtSignature(signature) {
				signature = ""
			}
			if fc := translatorcommon.GeminiFunctionCall(part); fc.Exists() {
				if a.lastResponseKind == "text" || a.lastResponseKind == "thought" {
					a.flushPendingThoughtSignaturesForKind(a.lastResponseKind)
				}
				if a.observeStreamingFunctionCall(part, pi, signature) {
					a.lastResponseKind = "function_call"
					return true
				}
				if signature != "" {
					remainingPending := a.pendingSignatures[:0]
					for _, pending := range a.pendingSignatures {
						if pending.targetKind != "" {
							remainingPending = append(remainingPending, pending)
						}
					}
					a.pendingSignatures = remainingPending
				}
				if signature == "" {
					for pendingIndex, v := range slices.Backward(a.pendingSignatures) {
						if v.targetKind == "" {
							signature = v.signature
							a.pendingSignatures = append(
								a.pendingSignatures[:pendingIndex], a.pendingSignatures[pendingIndex+1:]...,
							)
							break
						}
					}
				}
				a.recordReplayFunctionCall(fc, pi, signature)
				return true
			}

			if translatorcommon.GeminiFunctionResponse(part).Exists() {
				a.lastResponseKind = ""
				return true
			}
			targetKind := ""
			if part.Get("thought").Bool() {
				targetKind = "thought"
			}
			text := part.Get("text")
			hasSemanticText := text.Exists() && text.String() != ""
			signatureOnly := signature != "" && !hasSemanticText
			if signatureOnly && a.lastResponseKind == "function_call" {
				if len(a.pendingCalls) != 0 {
					if len(a.pendingCalls) == 1 {
						for call, pending := range a.pendingCalls {
							if pending.signature == "" {
								pending.signature = signature
								a.pendingCalls[call] = pending
							}
						}
					}
					return true
				}
				if !a.seenSignatures[signature] {
					a.attachDetachedSignatureToLastFunctionCall(signature)
					a.seenSignatures[signature] = true
				}
				return true
			}
			if hasSemanticText {
				if targetKind != "thought" {
					targetKind = "text"
				}
				if signature != "" {
					remainingPending := a.pendingSignatures[:0]
					for _, pending := range a.pendingSignatures {
						unboundPrefix := pending.targetKind == ""
						if pending.targetKind == targetKind {
							unboundPrefix = (targetKind == "text" && a.visibleText.Len() == 0) ||
								(targetKind == "thought" && a.thoughtText.Len() == 0)
						}
						if unboundPrefix {
							if pending.signature == signature {
								delete(a.seenSignatures, signature)
							}
							continue
						}
						remainingPending = append(remainingPending, pending)
					}
					a.pendingSignatures = remainingPending
					for _, pending := range a.pendingSignatures {
						if pending.targetKind == targetKind && pending.signature != signature {
							a.flushPendingThoughtSignaturesForKind(targetKind)
							break
						}
					}
				}
				if a.lastResponseKind != "" && a.lastResponseKind != targetKind &&
					(a.lastResponseKind == "text" || a.lastResponseKind == "thought") {
					a.flushPendingThoughtSignaturesForKind(a.lastResponseKind)
				}
				if targetKind == "thought" {
					if a.thoughtText.Len() == 0 {
						a.thoughtPartIndex = pi
					}
					a.thoughtText.WriteString(text.String())
				} else {
					if a.visibleText.Len() == 0 {
						a.visiblePartIndex = pi
					}
					a.visibleText.WriteString(text.String())
				}
				a.lastResponseKind = targetKind
			}
			acceptedSignature := false
			if signature != "" && !a.seenSignatures[signature] {
				if targetKind == "" {
					targetKind = a.lastResponseKind
				}
				unmatchedDetachedCarrier := signatureOnly && a.lastResponseKind == targetKind &&
					((targetKind ==
						"text" &&
						a.visibleText.Len() ==
							0) ||
						(targetKind ==
							"thought" &&
							a.thoughtText.Len() ==
								0))
				if unmatchedDetachedCarrier {
					a.seenSignatures[signature] = true
				} else if len(a.pendingSignatures)+
					len(a.items)+
					1 >
					internalcache.AntigravityReasoningReplayCacheMaxItemsPerEntry ||
					a.itemBytes+
						len(signature) >
						internalcache.AntigravityReasoningReplayCacheMaxBytesPerEntry {
					a.overflow = true
					a.seenSignatures[signature] = true
				} else {
					a.pendingSignatures = append(
						a.pendingSignatures,
						antigravityPendingThoughtSignature{signature: signature, targetKind: targetKind},
					)
					a.seenSignatures[signature] = true
					acceptedSignature = true
				}
			}
			if acceptedSignature && (signatureOnly || hasSemanticText) {
				switch targetKind {
				case "text":
					if a.visibleText.Len() > 0 {
						a.flushPendingThoughtSignaturesForKind("text")
					}
				case "thought":
					if a.thoughtText.Len() > 0 {
						a.flushPendingThoughtSignaturesForKind("thought")
					}
				}
			}
			return true
		},
	)
}

func buildAntigravityThoughtSignatureItem(
	contentIndex, partIndex int,
	signature, targetKind, targetHash string,
) []byte {
	item := []byte(fmt.Sprintf(
		`{"type":"thought_signature","thoughtSignature":%q,"contentIndex":%d,"partIndex":%d}`,
		signature, contentIndex, partIndex,
	))
	if targetKind != "" {
		item, _ = sjson.SetBytes(item, "targetKind", targetKind)
	}
	if targetHash != "" {
		item, _ = sjson.SetBytes(item, "targetHash", targetHash)
	}
	return item
}

func buildAntigravityFunctionCallPartItem(
	contentIndex, partIndex, targetOccurrence int,
	fc gjson.Result,
	signature string,
) []byte {
	item := map[string]any{
		"type":             "function_call_part",
		"contentIndex":     contentIndex,
		"partIndex":        partIndex,
		"targetOccurrence": targetOccurrence,
		"name":             fc.Get("name").String(),
	}
	if id := strings.TrimSpace(fc.Get("id").String()); id != "" {
		item["call_id"] = id
	}
	if args := fc.Get("args"); args.Exists() {
		if args.Type == gjson.String {
			item["args"] = args.String()
		} else {
			item["args"] = json.RawMessage(args.Raw)
		}
	}
	if signature != "" {
		item["thoughtSignature"] = signature
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return nil
	}
	return raw
}

func (a *antigravityReasoningReplayAccumulator) flushPendingThoughtSignaturesForKind(targetKind string) {
	if a == nil || (targetKind != "text" && targetKind != "thought") {
		return
	}
	text := a.visibleText.String()
	partIndex := a.visiblePartIndex
	if targetKind == "thought" {
		text = a.thoughtText.String()
		partIndex = a.thoughtPartIndex
	}
	targetHash := ""
	targetOccurrence := 0
	if text != "" {
		sum := sha256.Sum256([]byte(targetKind + "\x00" + text))
		targetHash = fmt.Sprintf("%x", sum[:])
		occurrenceKey := targetKind + "\x00" + targetHash
		targetOccurrence = a.segmentOccurrences[occurrenceKey]
		a.segmentOccurrences[occurrenceKey] = targetOccurrence + 1
	}
	remaining := a.pendingSignatures[:0]
	for _, pending := range a.pendingSignatures {
		if pending.targetKind != targetKind || targetHash == "" {
			remaining = append(remaining, pending)
			continue
		}
		item := buildAntigravityThoughtSignatureItem(
			a.contentIndex, partIndex, pending.signature, targetKind, targetHash,
		)
		item, _ = sjson.SetBytes(item, "targetOccurrence", targetOccurrence)
		a.appendItem(antigravitySetReplayItemContextHashValue(item, a.responseContextHash))
	}
	a.pendingSignatures = remaining
	if targetKind == "thought" {
		a.thoughtText.Reset()
		a.thoughtPartIndex = -1
	} else {
		a.visibleText.Reset()
		a.visiblePartIndex = -1
	}
}

func (a *antigravityReasoningReplayAccumulator) appendPendingThoughtSignatures() {
	if a == nil {
		return
	}
	for index := range a.pendingSignatures {
		if a.pendingSignatures[index].targetKind != "" {
			continue
		}
		switch {
		case a.lastResponseKind == "text" && a.visibleText.Len() > 0:
			a.pendingSignatures[index].targetKind = "text"
		case a.lastResponseKind == "thought" && a.thoughtText.Len() > 0:
			a.pendingSignatures[index].targetKind = "thought"
		case a.visibleText.Len() > 0:
			a.pendingSignatures[index].targetKind = "text"
		case a.thoughtText.Len() > 0:
			a.pendingSignatures[index].targetKind = "thought"
		}
	}
	a.flushPendingThoughtSignaturesForKind("thought")
	a.flushPendingThoughtSignaturesForKind("text")
	a.pendingSignatures = nil
}

func (a *antigravityReasoningReplayAccumulator) observeStreamingFunctionCall(
	part gjson.Result,
	index int,
	signature string,
) bool {
	call, started, _, handled, err := a.toolArguments.Push(0, part)
	if !handled {
		return false
	}
	if err != nil {
		a.invalidToolArguments = true
		return true
	}
	if !started {
		a.nextPartIndex--
	}
	if call == nil {
		return true
	}
	pending := a.pendingCalls[call]
	if started {
		pending = antigravityPendingFunctionCall{partIndex: index}
	}
	if signature != "" {
		if pending.signature != "" && pending.signature != signature {
			a.invalidToolArguments = true
			return true
		}
		pending.signature = signature
	}
	if !call.Complete {
		if a.pendingCalls == nil {
			a.pendingCalls = make(map[*translatorcommon.VertexToolCall]antigravityPendingFunctionCall)
		}
		a.pendingCalls[call] = pending
		return true
	}
	delete(a.pendingCalls, call)
	raw, err := json.Marshal(
		struct {
			Name string          `json:"name"`
			ID   string          `json:"id,omitempty"`
			Args json.RawMessage `json:"args"`
		}{call.Name, call.ID, json.RawMessage(call.Arguments())},
	)
	if err != nil {
		a.invalidToolArguments = true
		return true
	}
	a.recordReplayFunctionCall(gjson.ParseBytes(raw), pending.partIndex, pending.signature)
	return true
}

func (a *antigravityReasoningReplayAccumulator) recordReplayFunctionCall(fc gjson.Result, index int, signature string) {
	keys := antigravityReplayToolCallKeysFromPart(fc)
	for _, key := range keys {
		dedupeKey := key + "\x00" + signature
		if signature == "" {
			dedupeKey = fmt.Sprintf("%s\x00part:%d", key, index)
		}
		if a.seenFC[dedupeKey] {
			return
		}
		a.seenFC[dedupeKey] = true
	}
	occurrenceKey := antigravityFunctionCallKey(fc.Get("name").String(), fc.Get("args").Raw, "")
	occurrence := a.functionCallOccurrences[occurrenceKey]
	if occurrenceKey != "" {
		a.functionCallOccurrences[occurrenceKey] = occurrence + 1
	}
	if item := buildAntigravityFunctionCallPartItem(a.contentIndex, index, occurrence, fc, signature); len(item) > 0 {
		a.appendItem(antigravitySetReplayItemContextHashValue(item, a.responseContextHash))
		if signature != "" {
			a.seenSignatures[signature] = true
		}
	}
	a.lastResponseKind = "function_call"
}

func (a *antigravityReasoningReplayAccumulator) commit(ctx context.Context) {
	if a == nil || a.scope.readOnly || !a.scope.valid() || !a.terminal || a.invalidToolArguments ||
		a.toolArguments.CheckEnd() != nil {
		return
	}
	if !a.overflow {
		a.appendPendingThoughtSignatures()
	}
	if a.overflow || len(a.items) == 0 {
		_, errDelete := internalcache.DeleteAntigravityReasoningReplayItemsIfUnchanged(
			ctx, a.scope.modelName, a.scope.sessionKey, a.scope.cacheSnapshot,
		)
		logAntigravityReasoningReplayDegraded(a.scope, "clear", errDelete)
		return
	}
	if _, errReplace := internalcache.ReplaceAntigravityReasoningReplayItemsIfUnchanged(
		ctx, a.scope.modelName, a.scope.sessionKey, a.scope.cacheSnapshot, a.items,
	); errReplace != nil {
		logAntigravityReasoningReplayDegraded(a.scope, "write", errReplace)
		_, errDelete := internalcache.DeleteAntigravityReasoningReplayItemsIfUnchanged(
			ctx, a.scope.modelName, a.scope.sessionKey, a.scope.cacheSnapshot,
		)
		logAntigravityReasoningReplayDegraded(a.scope, "clear", errDelete)
	}
}

func cacheAntigravityReasoningReplayFromResponse(
	ctx context.Context,
	scope antigravityReasoningReplayScope,
	requestPayload, body []byte,
) {
	if !scope.valid() || len(body) == 0 {
		return
	}
	acc := newAntigravityReasoningReplayAccumulator(scope, requestPayload)
	acc.observeResponsePayload(body)
	acc.commit(ctx)
}

func applyAntigravityNativeSignatureReplayIfNeeded(modelName string, payload []byte) []byte {
	if antigravityUsesReasoningReplayCache(modelName) {
		return payload
	}
	return payload
}

func antigravityUsesReasoningReplayCache(modelName string) bool {
	modelName = strings.ToLower(modelName)
	if util.IsClaudeModel(modelName) {
		return false
	}
	return strings.Contains(modelName, "gemini") || strings.Contains(modelName, "flash") || strings.Contains(
		modelName, "agent",
	)
}

func antigravityNativePartThoughtSignature(part gjson.Result) string {
	bypass := ""
	for _, path := range []string{
		"thoughtSignature", "thought_signature", "extra_content.google.thoughtSignature",
		"extra_content.google.thought_signature", "extraContent.google.thoughtSignature",
		"extraContent.google.thought_signature",
	} {
		if value := part.Get(path); value.Type == gjson.String && strings.TrimSpace(value.Str) != "" {
			signature := strings.TrimSpace(value.Str)
			if !internalsignature.IsGeminiBypass(internalsignature.PayloadWithoutProviderPrefix(signature)) {
				return signature
			}
			bypass = signature
		}
	}
	return bypass
}
