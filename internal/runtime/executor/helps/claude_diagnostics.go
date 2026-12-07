package helps

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	claudeDiagnosticsTTL            = time.Hour
	claudeDiagnosticsCleanupPeriod  = 15 * time.Minute
	claudeDiagnosticsMaxEntries     = 4096
	claudeDiagnosticsEvictBatchSize = 256
)

var (
	claudeRequestIDPattern = regexp.MustCompile(`^req_[A-Za-z0-9_-]{1,36}$`)
	claudePromptIDPattern  = regexp.MustCompile(
		`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`,
	)
)

type claudeDiagnosticsEntry struct {
	previousMessageID string
	previousRequestID string
	promptID          string
	promptIndex       int
	turnIndex         int
	hasPrompt         bool
	billingInput      [32]byte
	pinnedDate        string
	minimumSequence   uint64
	committedSequence uint64
	lastAccess        uint64
	expiresAt         time.Time
}

var claudeDiagnosticsState = struct {
	sync.Mutex
	entries      map[string]claudeDiagnosticsEntry
	lastCleanup  time.Time
	nextSequence uint64
	nextAccess   uint64
}{entries: make(map[string]claudeDiagnosticsEntry)}

// isValidClaudePromptID verifies whether an explicit prompt ID adheres to strict RFC 4122 UUIDv4 semantics.
func isValidClaudePromptID(id string) bool {
	id = strings.TrimSpace(id)
	if !claudePromptIDPattern.MatchString(id) {
		return false
	}
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.Version() == 4 && parsed.Variant() == uuid.RFC4122
}

// ClaudeDeterministicPromptID generates a deterministic RFC 4122 UUIDv4 from a seed string.
func ClaudeDeterministicPromptID(seed string) string {
	digest := sha256.Sum256([]byte(seed))
	digest[6] = (digest[6] & 0x0f) | 0x40 // Version 4
	digest[8] = (digest[8] & 0x3f) | 0x80 // Variant RFC 4122
	return fmt.Sprintf(
		"%08x-%04x-%04x-%04x-%012x",
		digest[0:4],
		digest[4:6],
		digest[6:8],
		digest[8:10],
		digest[10:16],
	)
}

// BeginClaudeContinuity starts one request generation for a stable credential
// identity and Claude conversation. It tracks the previous upstream message ID,
// previous upstream request ID (cc_prev_req), and active prompt ID (cc_prompt_id).
// If explicitPromptID is provided and valid, it is adopted. Otherwise, if isNewPromptTurn
// is true (or if no prompt ID exists), a fresh UUIDv4 is generated.
func BeginClaudeContinuity(
	credentialIdentity, sessionID string,
	isNewPromptTurn bool,
	explicitPromptID string,
) (key string, sequence uint64, previousMessageID, previousRequestID, promptID string) {
	credentialIdentity = strings.TrimSpace(credentialIdentity)
	sessionID = strings.TrimSpace(sessionID)
	if credentialIdentity == "" || sessionID == "" {
		return "", 0, "", "", ""
	}
	digest := sha256.Sum256([]byte(credentialIdentity + "\x00" + sessionID))
	key = hex.EncodeToString(digest[:])
	now := time.Now()

	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	cleanupClaudeDiagnosticsLocked(now)

	entry, found := claudeDiagnosticsState.entries[key]
	newGeneration := !found || (!entry.expiresAt.IsZero() && now.After(entry.expiresAt))
	if newGeneration && !found {
		evictClaudeDiagnosticsLocked()
	}

	claudeDiagnosticsState.nextSequence++
	sequence = claudeDiagnosticsState.nextSequence
	if newGeneration {
		entry = claudeDiagnosticsEntry{minimumSequence: sequence}
	}

	activePromptID := entry.promptID
	explicitPromptID = strings.TrimSpace(explicitPromptID)
	if explicitPromptID != "" && isValidClaudePromptID(explicitPromptID) {
		activePromptID = strings.ToLower(explicitPromptID)
	} else if isNewPromptTurn || activePromptID == "" {
		activePromptID = uuid.NewString()
	}

	claudeDiagnosticsState.nextAccess++
	entry.lastAccess = claudeDiagnosticsState.nextAccess
	entry.expiresAt = now.Add(claudeDiagnosticsTTL)
	claudeDiagnosticsState.entries[key] = entry
	return key, sequence, entry.previousMessageID, entry.previousRequestID, activePromptID
}

type ClaudeBillingTurn struct {
	PromptIndex int
	TurnIndex   int
	Origin      string
	input       [32]byte
}

func NextClaudeBillingTurn(key string, newPrompt bool, entrypoint string, payloads ...[]byte) ClaudeBillingTurn {
	claudeDiagnosticsState.Lock()
	entry := claudeDiagnosticsState.entries[key]
	claudeDiagnosticsState.Unlock()
	turn := ClaudeBillingTurn{PromptIndex: entry.promptIndex, TurnIndex: entry.turnIndex + 1, Origin: "human"}
	if !entry.hasPrompt {
		turn.PromptIndex, turn.TurnIndex = 0, 1
	} else if newPrompt {
		turn.PromptIndex++
		turn.TurnIndex = 1
	}
	if len(payloads) > 0 {
		if messages := gjson.GetBytes(payloads[0], "messages"); messages.IsArray() {
			turn.input = sha256.Sum256([]byte(messages.Raw))
			if entry.hasPrompt && turn.input == entry.billingInput {
				turn.PromptIndex, turn.TurnIndex = entry.promptIndex, entry.turnIndex
			}
		}
		billing := gjson.GetBytes(payloads[0], "system")
		text := billing.String()
		if billing.IsArray() {
			text = billing.Get("0.text").String()
		}
		if strings.HasPrefix(text, "x-anthropic-billing-header:") {
			for _, field := range []struct {
				name    string
				target  *int
				minimum int
			}{{"cc_prompt_index=", &turn.PromptIndex, 0}, {"cc_turn_index=", &turn.TurnIndex, 1}} {
				if _, rest, found := strings.Cut(text, field.name); found {
					value, _, _ := strings.Cut(rest, ";")
					if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && parsed >= field.minimum {
						*field.target = parsed
					}
				}
			}
		}
	}
	switch entrypoint {
	case "sdk-cli":
		turn.Origin = "sdk"
	case "sdk-ts", "sdk-py":
		turn.Origin = "sdk"
	}
	return turn
}

// PinClaudeSessionDate keeps the first calendar date for a live continuity session.
func PinClaudeSessionDate(key, date string, legacyKeys ...string) string {
	key = strings.TrimSpace(key)
	date = strings.TrimSpace(date)
	if key == "" || date == "" {
		return date
	}
	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	entry, ok := claudeDiagnosticsState.entries[key]
	if !ok {
		return date
	}
	if entry.pinnedDate == "" {
		for _, legacyKey := range legacyKeys {
			legacy, found := claudeDiagnosticsState.entries[legacyKey]
			if found && legacy.pinnedDate != "" && time.Now().Before(legacy.expiresAt) {
				date = legacy.pinnedDate
				break
			}
		}
		entry.pinnedDate = date
		claudeDiagnosticsState.entries[key] = entry
	}
	return entry.pinnedDate
}

// BeginClaudeDiagnostics starts one request generation for a stable credential
// identity and Claude conversation. It returns the last successfully completed
// upstream message ID, if any. The cache key retains only the SHA-256 digest
// of the credential identity and session, so access-token rotation does not
// interrupt continuity.
func BeginClaudeDiagnostics(credentialIdentity, sessionID string) (
	key string,
	sequence uint64,
	previousMessageID string,
) {
	key, sequence, prevMsg, _, _ := BeginClaudeContinuity(credentialIdentity, sessionID, false, "")
	return key, sequence, prevMsg
}

// CommitClaudeContinuity advances continuity only after a response completes.
// It commits the upstream message ID (msg_01...), request ID (req_01...), and prompt ID (cc_prompt_id).
// A non-empty messageID is required so incomplete/truncated streams do not advance sequence.
func CommitClaudeContinuity(key string, sequence uint64, messageID, requestID string, promptIDs ...string) {
	promptID := ""
	if len(promptIDs) > 0 {
		promptID = promptIDs[0]
	}
	if strings.TrimSpace(messageID) == "" {
		return
	}
	CommitClaudeContinuityTurn(key, sequence, messageID, requestID, promptID, ClaudeBillingTurn{PromptIndex: -1})
}

func CommitClaudeContinuityTurn(
	key string,
	sequence uint64,
	messageID, requestID, promptID string,
	turn ClaudeBillingTurn,
) {
	key = strings.TrimSpace(key)
	messageID = strings.TrimSpace(messageID)
	requestID = strings.TrimSpace(requestID)
	if key == "" || sequence == 0 || messageID == "" && !isValidClaudePromptID(promptID) {
		return
	}
	now := time.Now()

	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	entry, ok := claudeDiagnosticsState.entries[key]
	if !ok || (!entry.expiresAt.IsZero() && now.After(entry.expiresAt)) || sequence < entry.minimumSequence ||
		sequence < entry.committedSequence {
		return
	}
	claudeDiagnosticsState.nextAccess++
	if messageID != "" {
		entry.previousMessageID = messageID
	}
	if requestID != "" && claudeRequestIDPattern.MatchString(requestID) {
		entry.previousRequestID = requestID
	} else {
		entry.previousRequestID = ""
	}
	if isValidClaudePromptID(promptID) {
		entry.promptID = strings.ToLower(strings.TrimSpace(promptID))
	}
	if turn.PromptIndex >= 0 && turn.TurnIndex > 0 {
		entry.promptIndex, entry.turnIndex, entry.hasPrompt = turn.PromptIndex, turn.TurnIndex, true
		entry.billingInput = turn.input
	}
	entry.committedSequence = sequence
	entry.lastAccess = claudeDiagnosticsState.nextAccess
	entry.expiresAt = now.Add(claudeDiagnosticsTTL)
	claudeDiagnosticsState.entries[key] = entry
}

// commitClaudeDiagnostics advances continuity only after a response completes.
// A response from an older concurrently-started request cannot overwrite a
// newer committed generation, including after TTL expiry or capacity eviction.
func commitClaudeDiagnostics(key string, sequence uint64, messageID string) {
	CommitClaudeContinuity(key, sequence, messageID, "")
}

func cleanupClaudeDiagnosticsLocked(now time.Time) {
	if !claudeDiagnosticsState.lastCleanup.IsZero() &&
		now.Sub(claudeDiagnosticsState.lastCleanup) < claudeDiagnosticsCleanupPeriod {
		return
	}
	for key, entry := range claudeDiagnosticsState.entries {
		if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			delete(claudeDiagnosticsState.entries, key)
		}
	}
	claudeDiagnosticsState.lastCleanup = now
}

func evictClaudeDiagnosticsLocked() {
	if len(claudeDiagnosticsState.entries) < claudeDiagnosticsMaxEntries {
		return
	}
	type candidate struct {
		key        string
		lastAccess uint64
	}
	candidates := make([]candidate, 0, len(claudeDiagnosticsState.entries))
	for key, entry := range claudeDiagnosticsState.entries {
		candidates = append(candidates, candidate{key: key, lastAccess: entry.lastAccess})
	}
	sort.Slice(
		candidates, func(i, j int) bool {
			return candidates[i].lastAccess < candidates[j].lastAccess
		},
	)
	count := min(claudeDiagnosticsEvictBatchSize, len(candidates))
	for _, candidate := range candidates[:count] {
		delete(claudeDiagnosticsState.entries, candidate.key)
	}
}

// ResetClaudeDiagnosticsForTest resets in-memory continuity state for test isolation.
func ResetClaudeDiagnosticsForTest() {
	resetClaudeDiagnosticsForTest()
}

func resetClaudeDiagnosticsForTest() {
	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	claudeDiagnosticsState.entries = make(map[string]claudeDiagnosticsEntry)
	claudeDiagnosticsState.lastCleanup = time.Time{}
	claudeDiagnosticsState.nextSequence = 0
	claudeDiagnosticsState.nextAccess = 0
}

// IsClaudeNewPromptTurn inspects the request messages to determine whether
// this request starts a new user prompt turn (requiring a new cc_prompt_id)
// versus a tool continuation step (which reuses the current cc_prompt_id).
func IsClaudeNewPromptTurn(body []byte) bool {
	if IsClaudeProbeOrHelperRequest(body) {
		return false
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return true
	}
	arr := messages.Array()
	if len(arr) == 0 {
		return true
	}
	lastMsg := arr[len(arr)-1]
	if lastMsg.Get("role").String() != "user" {
		return false
	}
	content := lastMsg.Get("content")
	if content.IsArray() {
		// If any element is a tool_result, this is a tool continuation turn.
		for _, part := range content.Array() {
			if part.Get("type").String() == "tool_result" {
				return false
			}
		}
	}
	return true
}

var (
	claudePrevReqBillingPattern  = regexp.MustCompile(`\s*cc_prev_req=[^;]+;`)
	claudePromptIDBillingPattern = regexp.MustCompile(`\s*cc_prompt_id=[^;]+;`)
	claudeTurnBillingPattern     = regexp.MustCompile(`\s*cc_(?:turn_origin|prompt_index|turn_index)=[^;]+;`)
)

func isClaudeProbeRequest(body []byte) bool {
	maxTokens := gjson.GetBytes(body, "max_tokens")
	if !maxTokens.Exists() || maxTokens.Int() != 1 {
		return false
	}
	tools := gjson.GetBytes(body, "tools")
	if tools.Exists() && len(tools.Array()) > 0 {
		return false
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.Exists() || !messages.IsArray() || len(messages.Array()) == 0 {
		return true // headless preflight probe without messages
	}
	arr := messages.Array()
	if len(arr) != 1 {
		return false
	}
	firstMsg := arr[0]
	if firstMsg.Get("role").String() != "user" {
		return false
	}
	content := firstMsg.Get("content")
	if content.Type == gjson.String {
		str := strings.TrimSpace(content.String())
		return str == "quota" || str == "test" || str == "." || str == "probe"
	}
	if content.IsArray() {
		nonReminderCount := 0
		matched := false
		for _, part := range content.Array() {
			t := strings.TrimSpace(part.Get("text").String())
			if strings.Contains(t, "<system-reminder>") {
				continue
			}
			nonReminderCount++
			if t == "quota" || t == "test" || t == "." || t == "probe" ||
				(t == "Hi" && part.Get("cache_control").Exists()) {
				matched = true
			}
		}
		return nonReminderCount == 1 && matched
	}
	return false
}

func isClaudeTitleHelperInstruction(body []byte) bool {
	matchesTitlePrompt := func(t string) bool {
		return strings.Contains(t, "Return a short title") ||
			strings.Contains(t, "naming a coding session") ||
			strings.Contains(t, "Write the title in the predominant language") ||
			strings.Contains(t, "<session>")
	}
	system := gjson.GetBytes(body, "system")
	if system.IsArray() {
		for _, part := range system.Array() {
			if matchesTitlePrompt(part.Get("text").String()) {
				return true
			}
		}
	} else if matchesTitlePrompt(system.String()) {
		return true
	}
	messages := gjson.GetBytes(body, "messages")
	if messages.IsArray() {
		for _, msg := range messages.Array() {
			content := msg.Get("content")
			if content.IsArray() {
				for _, part := range content.Array() {
					if matchesTitlePrompt(part.Get("text").String()) {
						return true
					}
				}
			} else if matchesTitlePrompt(content.String()) {
				return true
			}
		}
	}
	return false
}

// jsonMayContainASCII skips JSON walks unless a needle or printable ASCII escape is present.
func jsonMayContainASCII(body []byte, needles ...string) bool {
	for rest := body; ; {
		index := bytes.Index(rest, []byte(`\u00`))
		if index < 0 || index+4 >= len(rest) {
			break
		}
		if firstHexDigit := rest[index+4]; firstHexDigit >= '2' && firstHexDigit <= '7' {
			return true
		}
		rest = rest[index+4:]
	}
	for _, needle := range needles {
		if bytes.Contains(body, []byte(needle)) {
			return true
		}
	}
	return false
}

func isClaudeTitleHelperRequest(body []byte) bool {
	if !jsonMayContainASCII(
		body, "output_config", "naming a coding session", "Return a short title",
		"Write the title in the predominant language",
	) {
		return false
	}
	props := gjson.GetBytes(body, "output_config.format.schema.properties")
	if props.Exists() {
		if props.Get("title").Exists() && len(props.Map()) == 1 {
			return isClaudeTitleHelperInstruction(body)
		}
		return false
	}

	// When structured output schema is absent, it can only be an internal helper
	// if a system-role block (either in system or in messages) contains the title instruction.
	// Ordinary user messages ("role": "user") without a title schema are never internal helpers.
	matchesSystemTitleInstruction := func(t string) bool {
		return strings.Contains(t, "naming a coding session") ||
			strings.Contains(t, "Return a short title") ||
			strings.Contains(t, "Write the title in the predominant language")
	}
	system := gjson.GetBytes(body, "system")
	if system.IsArray() {
		for _, part := range system.Array() {
			if matchesSystemTitleInstruction(part.Get("text").String()) {
				return true
			}
		}
	} else if matchesSystemTitleInstruction(system.String()) {
		return true
	}

	messages := gjson.GetBytes(body, "messages")
	if messages.IsArray() {
		for _, msg := range messages.Array() {
			if msg.Get("role").String() == "system" {
				content := msg.Get("content")
				if content.IsArray() {
					for _, part := range content.Array() {
						if matchesSystemTitleInstruction(part.Get("text").String()) {
							return true
						}
					}
				} else if matchesSystemTitleInstruction(content.String()) {
					return true
				}
			}
		}
	}
	return false
}

// IsClaudeProbeOrHelperRequest reports whether the request is a minimal
// probe/preflight (max_tokens: 1) or an automated title generation helper,
// which in native Claude Code do not emit cc_prompt_id or cc_prev_req.
func IsClaudeProbeOrHelperRequest(body []byte) bool {
	return isClaudeProbeRequest(body) || isClaudeTitleHelperRequest(body)
}

// IsClaudeSubagentRequest reports whether the request belongs to a Claude Code subagent.
func IsClaudeSubagentRequest(headers http.Header, body []byte) bool {
	if HeaderValueCaseInsensitive(headers, "X-Claude-Code-Agent-Id") != "" ||
		HeaderValueCaseInsensitive(headers, "X-Claude-Code-Parent-Agent-Id") != "" {
		return true
	}
	if gjson.GetBytes(body, "metadata.user_id.parent_session_id").Exists() {
		return true
	}
	if userID := gjson.GetBytes(body, "metadata.user_id").String(); strings.Contains(userID, `"parent_session_id"`) {
		return true
	}
	system := gjson.GetBytes(body, "system")
	if system.IsArray() && len(system.Array()) > 0 {
		return strings.Contains(system.Array()[0].Get("text").String(), "cc_is_subagent=true")
	}
	return system.Type == gjson.String && strings.Contains(system.String(), "cc_is_subagent=true")
}

// ClaudePayloadHas1hTTL reports whether any cache breakpoint explicitly uses a one-hour TTL.
func ClaudePayloadHas1hTTL(payload []byte) bool {
	if len(payload) == 0 || !jsonMayContainASCII(payload, `"1h"`) || !gjson.ValidBytes(payload) {
		return false
	}
	has1h := false
	checkBlock := func(item gjson.Result) bool {
		cacheControl := item.Get("cache_control")
		if cacheControl.IsObject() && cacheControl.Get("ttl").String() == "1h" {
			has1h = true
			return false
		}
		return true
	}
	if !checkBlock(gjson.ParseBytes(payload)) {
		return true
	}
	if tools := gjson.GetBytes(payload, "tools"); tools.IsArray() {
		tools.ForEach(func(_, item gjson.Result) bool { return checkBlock(item) })
		if has1h {
			return true
		}
	}
	if system := gjson.GetBytes(payload, "system"); system.IsArray() {
		system.ForEach(func(_, item gjson.Result) bool { return checkBlock(item) })
		if has1h {
			return true
		}
	}
	if messages := gjson.GetBytes(payload, "messages"); messages.IsArray() {
		messages.ForEach(
			func(_, message gjson.Result) bool {
				if content := message.Get("content"); content.IsArray() {
					content.ForEach(func(_, item gjson.Result) bool { return checkBlock(item) })
				}
				return !has1h
			},
		)
	}
	return has1h
}

// ClaudeSubagentRequests1h reports whether a subagent explicitly requested one-hour caching.
func ClaudeSubagentRequests1h(headers http.Header, body []byte) bool {
	if ClaudePayloadHas1hTTL(body) {
		return true
	}
	betas := strings.Join(HeaderValuesCaseInsensitive(headers, "Anthropic-Beta"), ",")
	return strings.Contains(betas, "extended-cache-ttl-2025-04-11")
}

func claudeBillingTextWithoutRequestTags(body []byte) (original, cleaned string) {
	system := gjson.GetBytes(body, "system")
	if !system.IsArray() {
		return "", ""
	}
	blocks := system.Array()
	if len(blocks) == 0 {
		return "", ""
	}
	billingText := blocks[0].Get("text").String()
	if !strings.HasPrefix(billingText, "x-anthropic-billing-header:") {
		return "", ""
	}
	cleaned = claudePrevReqBillingPattern.ReplaceAllString(billingText, "")
	return billingText, claudePromptIDBillingPattern.ReplaceAllString(cleaned, "")
}

// StripClaudeBillingTags removes request continuity and turn tags from the billing header.
func StripClaudeBillingTags(body []byte) []byte {
	billingText, cleaned := claudeBillingTextWithoutRequestTags(body)
	cleaned = claudeTurnBillingPattern.ReplaceAllString(cleaned, "")
	if cleaned != billingText {
		updated, err := sjson.SetBytes(body, "system.0.text", cleaned)
		if err == nil {
			return updated
		}
	}
	return body
}

// InjectClaudeBillingTags 向已有 billing header 写入连续请求和主会话来源标签
func InjectClaudeBillingTags(body []byte, prevReq, promptID string, turns ...ClaudeBillingTurn) []byte {
	billingText, cleaned := claudeBillingTextWithoutRequestTags(body)
	if billingText == "" {
		return body
	}
	cleaned = strings.TrimSpace(cleaned)
	if !strings.HasSuffix(cleaned, ";") {
		cleaned += ";"
	}
	if prevReq != "" {
		cleaned += " cc_prev_req=" + prevReq + ";"
	}
	if promptID != "" {
		cleaned += " cc_prompt_id=" + promptID + ";"
	}
	if !IsClaudeSubagentRequest(nil, body) && !IsClaudeProbeOrHelperRequest(body) {
		origin := "human"
		if len(turns) > 0 && turns[0].Origin == "sdk" {
			origin = "sdk"
		}
		if !strings.Contains(cleaned, "cc_turn_origin=") {
			cleaned += " cc_turn_origin=" + origin + ";"
		}
		if len(turns) > 0 && promptID != "" {
			if !strings.Contains(cleaned, "cc_prompt_index=") {
				cleaned += fmt.Sprintf(" cc_prompt_index=%d;", turns[0].PromptIndex)
			}
			if !strings.Contains(cleaned, "cc_turn_index=") {
				cleaned += fmt.Sprintf(" cc_turn_index=%d;", turns[0].TurnIndex)
			}
		}
	}
	updated, err := sjson.SetBytes(body, "system.0.text", cleaned)
	if err == nil {
		return updated
	}
	return body
}

// ExtractClaudeBillingTags extracts existing cc_prev_req and cc_prompt_id values
// from a billing header in system text, if present.
func ExtractClaudeBillingTags(body []byte) (prevReq, promptID string) {
	system := gjson.GetBytes(body, "system")
	var billingText string
	if system.IsArray() && len(system.Array()) > 0 {
		billingText = system.Array()[0].Get("text").String()
	} else if system.Type == gjson.String {
		billingText = system.String()
	}
	if billingText == "" || !strings.HasPrefix(billingText, "x-anthropic-billing-header:") {
		return "", ""
	}
	if idx := strings.Index(billingText, "cc_prev_req="); idx >= 0 {
		val := billingText[idx+len("cc_prev_req="):]
		if end := strings.IndexByte(val, ';'); end >= 0 {
			val = val[:end]
		}
		if claudeRequestIDPattern.MatchString(val) {
			prevReq = val
		}
	}
	if idx := strings.Index(billingText, "cc_prompt_id="); idx >= 0 {
		val := billingText[idx+len("cc_prompt_id="):]
		if end := strings.IndexByte(val, ';'); end >= 0 {
			val = val[:end]
		}
		if isValidClaudePromptID(val) {
			promptID = strings.ToLower(val)
		}
	}
	return prevReq, promptID
}
