package executor

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	claudeauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type claudeDiagnosticsRequestState struct {
	key               string
	sequence          uint64
	promptID          string
	requestID         string
	previousMessageID string
	billingTurn       helps.ClaudeBillingTurn
	diagnostics       bool
}

func injectClaudeDiagnostics(
	body []byte,
	auth *cliproxyauth.Auth,
	sessionID string,
	states ...claudeDiagnosticsRequestState,
) ([]byte, claudeDiagnosticsRequestState) {
	var key, previousMessageID string
	var sequence uint64
	if len(states) > 0 {
		key, sequence, previousMessageID = states[0].key, states[0].sequence, states[0].previousMessageID
	} else {
		key, sequence, previousMessageID = helps.BeginClaudeDiagnostics(
			claudeDiagnosticsCredentialIdentity(auth), sessionID,
		)
	}
	if key == "" {
		return body, claudeDiagnosticsRequestState{}
	}
	value := `{"previous_message_id":null}`
	if previousMessageID != "" {
		value = `{"previous_message_id":` + marshalClaudeJSONString(previousMessageID) + `}`
	}

	if diagnostics := gjson.GetBytes(body, "diagnostics"); diagnostics.Exists() {
		updated, errSet := sjson.SetRawBytes(body, "diagnostics", []byte(value))
		if errSet == nil {
			return updated, claudeDiagnosticsRequestState{key: key, sequence: sequence, diagnostics: true}
		}
	}
	if contextManagement := gjson.GetBytes(body, "context_management"); contextManagement.Exists() {
		start := contextManagement.Index
		insertAt := start + len(contextManagement.Raw)
		if start >= 0 && insertAt >= start && insertAt <= len(body) &&
			bytes.Equal(body[start:insertAt], []byte(contextManagement.Raw)) {
			updated := make([]byte, 0, len(body)+len(value)+len(`,"diagnostics":`))
			updated = append(updated, body[:insertAt]...)
			updated = append(updated, `,"diagnostics":`...)
			updated = append(updated, value...)
			updated = append(updated, body[insertAt:]...)
			return updated, claudeDiagnosticsRequestState{key: key, sequence: sequence, diagnostics: true}
		}
	}
	updated, errSet := sjson.SetRawBytes(body, "diagnostics", []byte(value))
	if errSet != nil {
		return body, claudeDiagnosticsRequestState{}
	}
	return updated, claudeDiagnosticsRequestState{key: key, sequence: sequence, diagnostics: true}
}

func prepareClaudeContinuity(
	body, continuityBody []byte,
	auth *cliproxyauth.Auth,
	sessionID, callerScope string,
	executionMetadata, signing, diagnosticsAllowed, diagnosticsTouched bool,
) ([]byte, claudeDiagnosticsRequestState) {
	if helps.IsClaudeProbeOrHelperRequest(body) {
		return helps.StripClaudeBillingTags(body), claudeDiagnosticsRequestState{}
	}
	if len(continuityBody) == 0 {
		continuityBody = body
	}
	identity := claudeDiagnosticsCredentialIdentity(auth)
	if identity == "" {
		return body, claudeDiagnosticsRequestState{}
	}
	owner := fmt.Sprintf("%q/%q/%q", callerScope, identity, helps.ClaudeCredentialAccountUUID(auth))
	previousRequest, explicitPrompt := helps.ExtractClaudeBillingTags(continuityBody)
	newPrompt := helps.IsClaudeNewPromptTurn(continuityBody)
	key, sequence, previousMessage, storedRequest, prompt := helps.BeginClaudeContinuity(
		owner, sessionID, newPrompt, explicitPrompt,
	)
	if key == "" {
		return body, claudeDiagnosticsRequestState{}
	}
	if explicitPrompt == "" && !executionMetadata && (previousMessage == "" || newPrompt) {
		prompt = helps.ClaudeDeterministicPromptID(
			"cpa:prompt:" + key + "\x00" + claudeBillingFingerprintMessageText(continuityBody),
		)
	}
	if executionMetadata || previousRequest != "" {
		if storedRequest != "" {
			previousRequest = storedRequest
		}
	} else {
		previousMessage = ""
	}
	entrypoint := "cli"
	if billing := gjson.GetBytes(body, "system.0.text").String(); strings.Contains(billing, "cc_entrypoint=") {
		_, value, _ := strings.Cut(billing, "cc_entrypoint=")
		entrypoint, _, _ = strings.Cut(value, ";")
	}
	turn := helps.NextClaudeBillingTurn(key, newPrompt, entrypoint, continuityBody)
	state := claudeDiagnosticsRequestState{
		key: key, sequence: sequence, promptID: prompt, previousMessageID: previousMessage,
		billingTurn: turn, diagnostics: !diagnosticsTouched,
	}
	if signing {
		body = helps.InjectClaudeBillingTags(body, previousRequest, prompt, turn)
	}
	if diagnosticsAllowed && !diagnosticsTouched && !gjson.GetBytes(body, "diagnostics").Exists() {
		body, _ = injectClaudeDiagnostics(body, auth, sessionID, state)
	}
	return body, state
}

func claudeDiagnosticsCredentialIdentity(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if id := strings.TrimSpace(auth.ID); id != "" {
		return "id:" + id
	}
	if index := strings.TrimSpace(auth.Index); index != "" {
		return "index:" + index
	}
	deviceIDs := claudeauth.NormalizeDeviceIDPool(claudeauth.ReadDeviceIDPool(&auth.Metadata))
	if len(deviceIDs) > 0 {
		return "device:" + deviceIDs[0]
	}
	if accountUUID := helps.ClaudeCredentialAccountUUID(auth); accountUUID != "" {
		return "account:" + accountUUID
	}
	if filename := strings.TrimSpace(auth.FileName); filename != "" {
		return "file:" + filename
	}
	if apiKey, _ := claudeCreds(auth); strings.TrimSpace(apiKey) != "" {
		digest := sha256.Sum256([]byte(apiKey))
		return "key:" + hex.EncodeToString(digest[:])
	}
	return ""
}

func commitClaudeDiagnostics(state claudeDiagnosticsRequestState, messageID string) {
	if !state.diagnostics {
		messageID = ""
	}
	helps.CommitClaudeContinuityTurn(
		state.key, state.sequence, messageID, state.requestID, state.promptID, state.billingTurn,
	)
}

func claudeMessageIDFromResponse(data []byte) string {
	if !gjson.ValidBytes(data) || gjson.GetBytes(data, "error").Exists() {
		return ""
	}
	return strings.TrimSpace(gjson.GetBytes(data, "id").String())
}

func observeClaudeStreamLine(line []byte, messageID *string, completed *bool) {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	if !gjson.ValidBytes(payload) {
		return
	}
	root := gjson.ParseBytes(payload)
	switch root.Get("type").String() {
	case "message_start":
		if id := strings.TrimSpace(root.Get("message.id").String()); id != "" {
			*messageID = id
		}
	case "message_stop":
		*completed = true
	}
}

func claudeMessageIDFromSSE(data []byte) string {
	var messageID string
	completed := false
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		observeClaudeStreamLine(line, &messageID, &completed)
	}
	if !completed {
		return ""
	}
	return messageID
}

type claudeDiagnosticsStreamObserver struct {
	state     claudeDiagnosticsRequestState
	messageID string
	completed bool
}

func newClaudeDiagnosticsStreamObserver(
	state claudeDiagnosticsRequestState,
) claudeStreamObserver {
	if state.key == "" || state.sequence == 0 {
		return nil
	}
	return &claudeDiagnosticsStreamObserver{state: state}
}

func (observer *claudeDiagnosticsStreamObserver) ObserveClaudeSSELine(line []byte) {
	if observer == nil {
		return
	}
	observeClaudeStreamLine(line, &observer.messageID, &observer.completed)
}

func (observer *claudeDiagnosticsStreamObserver) FinishClaudeStream(outcome claudeStreamOutcome) {
	if observer == nil || outcome != claudeStreamOutcomeComplete || !observer.completed {
		return
	}
	commitClaudeDiagnostics(observer.state, observer.messageID)
}

type claudeStreamObservers []claudeStreamObserver

func combineClaudeStreamObservers(observers ...claudeStreamObserver) claudeStreamObserver {
	combined := make(claudeStreamObservers, 0, len(observers))
	for _, observer := range observers {
		if observer != nil {
			combined = append(combined, observer)
		}
	}
	if len(combined) == 0 {
		return nil
	}
	return combined
}

func (observers claudeStreamObservers) ObserveClaudeSSELine(line []byte) {
	for _, observer := range observers {
		observer.ObserveClaudeSSELine(line)
	}
}

func (observers claudeStreamObservers) FinishClaudeStream(outcome claudeStreamOutcome) {
	for _, observer := range observers {
		observer.FinishClaudeStream(outcome)
	}
}
