package executor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	maxDevinToolCalls        = 128
	maxDevinLoggedFields     = 256
	maxDevinDecodedLogSource = 1 << 20
	maxDevinPatchBytes       = 1 << 20
	devinStopContentFilter   = 11
)

var errDevinPatch = errors.New("invalid or incomplete Devin apply_patch arguments")

type devinToolAccumulator struct {
	index        int
	id           string
	name         string
	arguments    strings.Builder
	patchBytes   int
	patchValid   bool
	custom       bool
	patch        bool
	pendingPatch bool
}

func (tool *devinToolAccumulator) patchArguments() bool {
	return tool.patch || tool.pendingPatch || tool.custom && tool.name == "apply_patch"
}

type devinResponseStep struct {
	text    strings.Builder
	thought *devinThoughtSignature
	tool    *devinToolAccumulator
}

type devinResponseAccumulator struct {
	contentBuffer    helps.UTF8SplitBuffer
	thinkingBuffer   helps.UTF8SplitBuffer
	logBodyLimit     int
	logBodyBytes     int
	content          strings.Builder
	preToolContent   strings.Builder
	postToolContent  strings.Builder
	thinking         strings.Builder
	signature        []byte
	signatureType    string
	usage            *helps.DevinUsage
	patchIdentity    *translatorcommon.ResponsesToolIdentity
	tools            map[int]*devinToolAccumulator
	toolsByID        map[string]*devinToolAccumulator
	toolOrder        []*devinToolAccumulator
	lastTool         *devinToolAccumulator
	unknownFields    map[int]struct{}
	frames           int
	stopReason       uint64
	validateThought  func(string, string) string
	orderedSteps     []*devinResponseStep
	latestThought    *devinThoughtSignature
	nextThought      devinThoughtSignature
	captureLogBody   bool
	logBodyTruncated bool
}

type devinUsageLog struct {
	PromptTokens     *int64 `json:"prompt_tokens,omitempty"`
	CompletionTokens *int64 `json:"completion_tokens,omitempty"`
	CachedTokens     *int64 `json:"cached_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`
	StatusCode       uint64 `json:"status_code,omitempty"`
	RequestID        string `json:"request_id,omitempty"`
	ModelName        string `json:"model_name,omitempty"`
}

type devinPatchLog struct {
	Bytes int    `json:"argument_bytes"`
	State string `json:"state"`
}

type devinResponseLog struct {
	Status        string                `json:"status"`
	Frames        int                   `json:"frames"`
	Truncated     bool                  `json:"truncated,omitempty"`
	Content       string                `json:"content,omitempty"`
	Thinking      string                `json:"thinking,omitempty"`
	Signature     string                `json:"signature,omitempty"`
	SignatureType string                `json:"signature_type,omitempty"`
	ToolCalls     []helps.DevinToolCall `json:"tool_calls,omitempty"`
	Usage         *devinUsageLog        `json:"usage,omitempty"`
	UnknownFields []int                 `json:"unknown_fields,omitempty"`
	PatchCalls    []devinPatchLog       `json:"apply_patch_calls,omitempty"`
}

func consumeDevinFrames(
	body io.Reader,
	model string,
	original []byte,
	validateThought func(string, string) string,
) ([]byte, []byte, *helps.DevinUsage, error) {
	state := newDevinResponseAccumulator()
	state.validateThought = validateThought
	state.patchIdentity = devinPatchIdentity(original)
	for {
		flag, payload, err := helps.ReadConnectFrame(body)
		if err != nil {
			if errors.Is(err, io.EOF) {
				protocolErr := devinProtocolError("Devin response ended before the Connect EOS trailer")
				return nil, state.logBytes("missing_eos"), state.usage, protocolErr
			}
			protocolErr := devinProtocolError(fmt.Sprintf("read Devin Connect frame: %v", err))
			return nil, state.logBytes("read_error"), state.usage, protocolErr
		}
		state.frames++
		if flag&helps.ConnectFlagEndStream != 0 {
			statusCode, trailerErr := helps.ParseDevinTrailerError(payload)
			if trailerErr != nil {
				if statusCode == 0 {
					statusCode = http.StatusBadGateway
				}
				failure := classifyDevinRequestRejection(
					newUpstreamStatusErrMessage(
						statusCode, trailerErr.Error(), nil,
					), payload,
				)
				if failure.IsRequestScoped() && state.frames > 1 {
					return nil, state.logBytes(
						"trailer_error",
					), state.usage, acceptedRequestError{
						responseStartedError{cause: failure},
					}
				}
				return nil, state.logBytes("trailer_error"), state.usage, failure
			}
			break
		}

		frame, parseErr := helps.ParseDevinFrame(payload)
		if parseErr != nil {
			protocolErr := devinProtocolError(fmt.Sprintf("parse Devin response frame: %v", parseErr))
			return nil, state.logBytes("parse_error"), state.usage, protocolErr
		}
		if applyErr := state.applyFrame(frame); applyErr != nil {
			protocolErr := devinProtocolError(applyErr.Error())
			return nil, state.logBytes("protocol_error"), state.usage, protocolErr
		}
	}

	if err := state.finishText(); err != nil {
		return nil, state.logBytes("utf8_error"), state.usage, devinProtocolError(err.Error())
	}
	if err := state.validateTools(); err != nil {
		return nil, state.logBytes("tool_error"), state.usage, devinProtocolError(err.Error())
	}
	hasOutput := state.content.Len() > 0 || state.thinking.Len() > 0 || len(state.signature) > 0
	if !hasOutput && state.validateThought != nil && state.latestThought != nil {
		hasOutput = state.validateThought(string(state.latestThought.raw), state.latestThought.kind) != ""
	}
	if err := state.checkCompletion(hasOutput); err != nil {
		return nil, state.logBytes("empty_completion"), state.usage, err
	}
	interaction, err := state.interactionJSON(model)
	if err != nil {
		return nil, state.logBytes("encode_error"), state.usage, devinProtocolError(err.Error())
	}
	return interaction, state.logBytes("completed"), state.usage, nil
}

func newDevinResponseAccumulator() *devinResponseAccumulator {
	return &devinResponseAccumulator{
		captureLogBody: true,
		tools:          make(map[int]*devinToolAccumulator),
		toolsByID:      make(map[string]*devinToolAccumulator),
		unknownFields:  make(map[int]struct{}),
	}
}

func newDevinStreamingResponseAccumulator(captureLogBody bool) *devinResponseAccumulator {
	state := newDevinResponseAccumulator()
	state.captureLogBody = captureLogBody
	state.logBodyLimit = maxDevinDecodedLogSource
	return state
}

func (state *devinResponseAccumulator) recordUnknownFields(fields []int) {
	if state == nil || !state.captureLogBody {
		return
	}
	for _, field := range fields {
		if _, exists := state.unknownFields[field]; exists {
			continue
		}
		if len(state.unknownFields) >= maxDevinLoggedFields {
			state.logBodyTruncated = true
			continue
		}
		state.unknownFields[field] = struct{}{}
	}
}

func (state *devinResponseAccumulator) captureLogText(builder *strings.Builder, value string) {
	if state == nil || !state.captureLogBody || builder == nil || value == "" {
		return
	}
	if state.logBodyLimit <= 0 {
		builder.WriteString(value)
		return
	}
	remaining := state.logBodyLimit - state.logBodyBytes
	if remaining <= 0 {
		state.logBodyTruncated = true
		return
	}
	if len(value) > remaining {
		value = value[:remaining]
		state.logBodyTruncated = true
	}
	builder.WriteString(value)
	state.logBodyBytes += len(value)
}

func (state *devinResponseAccumulator) captureLogSignature(value []byte) {
	if state == nil || !state.captureLogBody || len(value) == 0 {
		return
	}
	if state.logBodyLimit <= 0 {
		state.signature = append(state.signature, value...)
		return
	}
	remaining := state.logBodyLimit - state.logBodyBytes
	if remaining <= 0 {
		state.logBodyTruncated = true
		return
	}
	if len(value) > remaining {
		value = value[:remaining]
		state.logBodyTruncated = true
	}
	state.signature = append(state.signature, value...)
	state.logBodyBytes += len(value)
}

func (state *devinResponseAccumulator) applyFrame(frame helps.DevinFrameResult) error {
	if state == nil {
		return errors.New("devin response state is nil")
	}
	if frame.StopReason != 0 {
		state.stopReason = frame.StopReason
	}
	mergeDevinUsage(&state.usage, frame.Usage)
	if len(frame.ResponseDimensionGroups) > 0 {
		fallback, err := helps.ParseDevinResponseDimensionGroups(frame.ResponseDimensionGroups...)
		if err != nil {
			return fmt.Errorf("parse Devin response dimension usage: %w", err)
		}
		if state.usage == nil {
			state.usage = &helps.DevinUsage{}
		}
		state.usage.FillMissingTokenMetrics(fallback)
	}
	state.recordUnknownFields(frame.UnknownFieldNumbers)
	if frame.ThinkingText != "" {
		text := state.thinkingBuffer.Feed([]byte(frame.ThinkingText))
		state.thinking.WriteString(text)
		if state.validateThought != nil && text != "" {
			state.orderedText(text, true)
		}
	}
	if state.validateThought != nil {
		if len(frame.DeltaSignature) > 0 && state.latestThought == nil {
			state.orderedText("", true)
		}
		if state.latestThought != nil {
			state.latestThought.add(frame.DeltaSignature, frame.DeltaSignatureType)
		} else {
			state.nextThought.add(nil, frame.DeltaSignatureType)
		}
	} else {
		state.signature = append(state.signature, frame.DeltaSignature...)
	}
	if frame.DeltaSignatureType != "" {
		state.signatureType = frame.DeltaSignatureType
	}
	for _, delta := range frame.ToolCallDeltas {
		previousCount := len(state.toolOrder)
		if err := state.applyToolDelta(delta); err != nil {
			return err
		}
		if state.validateThought != nil && len(state.toolOrder) > previousCount {
			state.orderedSteps = append(state.orderedSteps, &devinResponseStep{tool: state.lastTool})
		}
	}
	if frame.ContentText != "" {
		text := state.contentBuffer.Feed([]byte(frame.ContentText))
		state.content.WriteString(text)
		if state.validateThought != nil {
			if text != "" {
				state.orderedText(text, false)
			}
		} else if len(state.toolOrder) > 0 {
			state.postToolContent.WriteString(text)
		} else {
			state.preToolContent.WriteString(text)
		}
	}
	return validateDevinUsage(state.usage)
}

func (state *devinResponseAccumulator) orderedText(text string, thought bool) {
	if len(state.orderedSteps) > 0 {
		step := state.orderedSteps[len(state.orderedSteps)-1]
		if step.tool == nil && (step.thought != nil) == thought {
			step.text.WriteString(text)
			return
		}
	}
	step := &devinResponseStep{}
	if thought {
		step.thought = &devinThoughtSignature{}
		*step.thought = state.nextThought
		state.nextThought = devinThoughtSignature{}
		state.latestThought = step.thought
	}
	step.text.WriteString(text)
	state.orderedSteps = append(state.orderedSteps, step)
}

func mergeDevinUsage(dst **helps.DevinUsage, src *helps.DevinUsage) {
	if src == nil {
		return
	}
	if *dst == nil {
		*dst = &helps.DevinUsage{}
	}
	(*dst).MergeFrom(src)
}

func validateDevinUsage(value *helps.DevinUsage) error {
	if value == nil {
		return nil
	}
	if value.CacheWriteTokens < 0 {
		return errors.New("devin cache write token count is negative")
	}
	input, ok := usage.AddNonNegativeInt64(value.PromptTokens, value.CachedTokens)
	if !ok {
		return errors.New("devin input token count overflows int64")
	}
	if _, ok = usage.AddNonNegativeInt64(input, value.CompletionTokens); !ok {
		return errors.New("devin total token count overflows int64")
	}
	return nil
}

func (state *devinResponseAccumulator) applyToolDelta(delta helps.DevinToolCallDelta) error {
	if delta.Index < 0 || delta.Index >= maxDevinToolCalls {
		return fmt.Errorf(
			"devin tool call index %d exceeds supported range [0,%d)",
			delta.Index,
			maxDevinToolCalls,
		)
	}
	tool := state.tools[delta.Index]
	if delta.ID != "" {
		if existing := state.toolsByID[delta.ID]; existing != nil {
			tool = existing
		} else if tool != nil && tool.id != "" {
			tool = nil
		}
	}
	if tool == nil {
		if len(state.toolOrder) >= maxDevinToolCalls {
			return fmt.Errorf("devin tool call count exceeds supported limit %d", maxDevinToolCalls)
		}
		tool = &devinToolAccumulator{index: delta.Index}
		state.toolOrder = append(state.toolOrder, tool)
	}
	if delta.ID != "" {
		tool.id = delta.ID
		state.toolsByID[delta.ID] = tool
	}
	if delta.Name != "" {
		if tool.name != "" && tool.name != delta.Name {
			return fmt.Errorf(
				"devin tool call %d changed name from %q to %q",
				delta.Index,
				tool.name,
				delta.Name,
			)
		}
		tool.name = delta.Name
	}
	tool.custom = tool.custom || delta.IsCustomToolCall
	if tool.name != "" {
		declaration, err := state.patchIdentity.ResolveDeclaration(tool.name, "")
		tool.patch = err == nil && declaration.Kind == translatorcommon.ResponsesCustomTool &&
			declaration.Name == "apply_patch"
		if tool.patch {
			tool.custom = true
		} else if tool.pendingPatch {
			return errors.New("devin custom tool call has no matching apply_patch declaration")
		}
	}
	invalidJSON := delta.InvalidJSONStr != "" || delta.InvalidJSONErr != ""
	if invalidJSON && tool.name == "" && state.patchIdentity != nil {
		tool.pendingPatch = true
	}
	if !tool.custom && !tool.pendingPatch && invalidJSON {
		return fmt.Errorf("devin tool call %q has invalid JSON arguments", tool.name)
	}
	arguments := delta.Arguments
	if (tool.custom || tool.pendingPatch) && delta.InvalidJSONStr != "" {
		arguments = delta.InvalidJSONStr
	}
	if tool.patchArguments() {
		tool.patchBytes = tool.arguments.Len() + len(arguments)
		if tool.patchBytes > maxDevinPatchBytes {
			return errDevinPatch
		}
	}
	if !tool.patch && !tool.pendingPatch && !utf8.ValidString(arguments) {
		return fmt.Errorf("devin tool call %q has invalid UTF-8 arguments", tool.name)
	}
	tool.arguments.WriteString(arguments)
	state.tools[delta.Index] = tool
	state.lastTool = tool
	return nil
}

func (state *devinResponseAccumulator) finishText() error {
	if err := state.thinkingBuffer.Finish(); err != nil {
		return err
	}
	return state.contentBuffer.Finish()
}

func (state *devinResponseAccumulator) validateTools() error {
	for _, tool := range state.toolOrder {
		if strings.TrimSpace(tool.name) == "" {
			return fmt.Errorf("devin tool call %d is missing a name", tool.index)
		}
		arguments := strings.TrimSpace(tool.arguments.String())
		if tool.patch {
			patch, ok := validateDevinPatch(arguments)
			if !ok {
				return errDevinPatch
			}
			tool.arguments.Reset()
			tool.arguments.WriteString(patch)
			tool.patchValid = true
		}
		if !tool.custom && arguments != "" && !json.Valid([]byte(arguments)) {
			return fmt.Errorf("devin tool call %d has invalid JSON arguments", tool.index)
		}
	}
	return nil
}

func devinPatchIdentity(original []byte) *translatorcommon.ResponsesToolIdentity {
	identity := translatorcommon.NewResponsesToolIdentity(original)
	for _, declaration := range identity.Declarations() {
		if declaration.Kind == translatorcommon.ResponsesCustomTool && declaration.Name == "apply_patch" {
			return identity
		}
	}
	return nil
}

func validateDevinPatch(arguments string) (string, bool) {
	if len(arguments) == 0 || len(arguments) > maxDevinPatchBytes || !utf8.ValidString(arguments) {
		return "", false
	}
	patch := arguments
	wrapped := strings.HasPrefix(arguments, "{")
	if wrapped {
		var input translatorcommon.ResponsesPatchInput
		if _, err := input.Finish(arguments); err != nil {
			return "", false
		}
		patch = input.Input()
	}
	first, rest, found := strings.Cut(strings.TrimSpace(patch), "\n")
	if !found || strings.TrimSuffix(first, "\r") != "*** Begin Patch" {
		return "", false
	}
	if wrapped && rest == "*** End Patch" {
		return patch, true
	}
	body, found := strings.CutSuffix(rest, "\n*** End Patch")
	if !found {
		return "", false
	}
	var mode byte
	var bodyStarted, hunkStarted, moved, eof, environment bool
	sectionComplete := func() bool { return mode == 0 || mode == 'd' || bodyStarted }
	for raw := range strings.SplitSeq(body, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if label, value, ok := strings.Cut(line, ": "); ok && strings.HasPrefix(label, "*** ") {
			if strings.TrimSpace(value) == "" {
				return "", false
			}
			switch label {
			case "*** Environment ID":
				if mode != 0 || environment {
					return "", false
				}
				environment = true
				continue
			case "*** Move to":
				if mode != 'u' || moved || hunkStarted || eof {
					return "", false
				}
				moved = true
				continue
			default:
				if !sectionComplete() {
					return "", false
				}
			}
			switch label {
			case "*** Add File":
				mode = 'a'
			case "*** Delete File":
				mode = 'd'
			case "*** Update File":
				mode = 'u'
			default:
				return "", false
			}
			bodyStarted, hunkStarted, moved, eof = false, false, false, false
			continue
		}
		if mode == 'u' && !eof {
			switch {
			case line == "*** End of File" && bodyStarted:
				eof = true
				continue
			case line == "@@" || strings.HasPrefix(line, "@@ "):
				if hunkStarted && !bodyStarted {
					return "", false
				}
				hunkStarted, bodyStarted = true, false
				continue
			case len(line) > 0 && strings.ContainsRune(" +-", rune(line[0])):
				hunkStarted, bodyStarted = true, true
				continue
			}
		}
		if mode != 'a' || !strings.HasPrefix(line, "+") {
			return "", false
		}
		bodyStarted = true
	}
	return patch, mode != 0 && sectionComplete()
}

func devinCustomToolArguments(name, arguments string, opts cliproxyexecutor.Options) (string, error) {
	identity := translatorcommon.NewResponsesToolIdentity(opts.OriginalRequest)
	declaration, err := identity.ResolveDeclaration(name, "")
	if err != nil || declaration.Kind != translatorcommon.ResponsesCustomTool {
		return "", fmt.Errorf("devin custom tool call %q is unsupported without a custom-tool bridge", name)
	}
	return translatorcommon.WrapResponsesCustomToolInput(gjson.Result{Type: gjson.String, Str: arguments}), nil
}

func (state *devinResponseAccumulator) toolCalls() []helps.DevinToolCall {
	calls := make([]helps.DevinToolCall, 0, len(state.toolOrder))
	for _, tool := range state.toolOrder {
		id := tool.id
		if id == "" {
			id = fmt.Sprintf("call_%d", tool.index)
		}
		calls = append(
			calls, helps.DevinToolCall{
				ID:        id,
				Name:      tool.name,
				Arguments: tool.arguments.String(),
			},
		)
	}
	return calls
}

func (state *devinResponseAccumulator) interactionJSON(model string) ([]byte, error) {
	interactionID := "interaction_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	out := []byte(`{"id":"","object":"interaction","model":"","status":"completed","steps":[],"usage":{}}`)
	out, _ = sjson.SetBytes(out, "id", interactionID)
	out, _ = sjson.SetBytes(out, "model", model)
	out = setDevinTerminationJSON(out, "", state.stopReason)

	appendStep := func(step []byte) { out, _ = sjson.SetRawBytes(out, "steps.-1", step) }
	if state.validateThought != nil {
		for _, step := range state.orderedSteps {
			switch {
			case step.tool != nil:
				appendStep(devinInteractionToolStep(step.tool))
			case step.thought != nil:
				raw := string(step.thought.raw)
				if state.validateThought(raw, step.thought.kind) == "" {
					raw = ""
				}
				if raw != "" || step.text.Len() > 0 {
					appendStep(devinInteractionThoughtStep(step.text.String(), raw, step.thought.kind))
				}
			default:
				appendStep(devinInteractionTextStep(step.text.String()))
			}
		}
	} else {
		if state.thinking.Len() > 0 || len(state.signature) > 0 {
			appendStep(
				devinInteractionThoughtStep(
					state.thinking.String(), string(state.signature), state.signatureType,
				),
			)
		}
		if state.preToolContent.Len() > 0 {
			appendStep(devinInteractionTextStep(state.preToolContent.String()))
		}
		for _, tool := range state.toolOrder {
			appendStep(devinInteractionToolStep(tool))
		}
		if state.postToolContent.Len() > 0 {
			appendStep(devinInteractionTextStep(state.postToolContent.String()))
		}
	}
	out, err := setDevinUsageJSON(out, "usage", state.usage)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func devinInteractionThoughtStep(text, signature, kind string) []byte {
	step := []byte(`{"type":"thought","content":[]}`)
	if text != "" {
		content := []byte(`{"type":"text","text":""}`)
		content, _ = sjson.SetBytes(content, "text", text)
		step, _ = sjson.SetRawBytes(step, "content.-1", content)
	}
	if signature != "" {
		step, _ = sjson.SetBytes(step, "signature", signature)
		step, _ = sjson.SetBytes(step, "thought_signature", signature)
	}
	if kind != "" {
		step, _ = sjson.SetBytes(step, "signature_type", kind)
	}
	return step
}

func devinInteractionTextStep(text string) []byte {
	step, _ := sjson.SetBytes(
		[]byte(`{"type":"model_output","content":[{"type":"text","text":""}]}`), "content.0.text", text,
	)
	return step
}

func devinInteractionToolStep(tool *devinToolAccumulator) []byte {
	id := tool.id
	if id == "" {
		id = fmt.Sprintf("call_%d", tool.index)
	}
	id = helps.EncodeDevinToolCallID(id)
	step := []byte(`{"type":"function_call","id":"","call_id":"","name":"","arguments":{}}`)
	step, _ = sjson.SetBytes(step, "id", id)
	step, _ = sjson.SetBytes(step, "call_id", id)
	step, _ = sjson.SetBytes(step, "name", tool.name)
	if arguments := tool.arguments.String(); tool.custom {
		step, _ = sjson.SetBytes(step, "is_custom_tool_call", true)
		step, _ = translatorcommon.SetStringWithoutHTMLEscape(step, "arguments", arguments)
	} else if strings.TrimSpace(arguments) != "" {
		step, _ = sjson.SetRawBytes(step, "arguments", []byte(arguments))
	}
	return step
}

func (state *devinResponseAccumulator) checkCompletion(hasOutput bool) error {
	if hasOutput || len(state.toolOrder) > 0 || state.stopReason == devinStopContentFilter ||
		state.usage != nil && state.usage.CompletionTokens > 0 {
		return nil
	}
	return devinProtocolError("Devin returned an empty completion")
}

func setDevinTerminationJSON(out []byte, path string, stopReason uint64) []byte {
	var reason, detail string
	switch stopReason {
	case 1, 3:
		reason, detail = "length", "max_output_tokens"
	case devinStopContentFilter:
		reason, detail = "content_filter", "content_filter"
	default:
		return out
	}
	if path != "" {
		path += "."
	}
	out, _ = sjson.SetBytes(out, path+"status", "incomplete")
	out, _ = sjson.SetBytes(out, path+"finish_reason", reason)
	out, _ = sjson.SetBytes(out, path+"incomplete_details.reason", detail)
	return out
}

func setDevinUsageJSON(out []byte, path string, value *helps.DevinUsage) ([]byte, error) {
	if value == nil {
		return out, nil
	}
	if err := validateDevinUsage(value); err != nil {
		return nil, err
	}
	if value.PromptTokensPresent || value.CachedTokensPresent {
		input, _ := usage.AddNonNegativeInt64(value.PromptTokens, value.CachedTokens)
		out, _ = sjson.SetBytes(out, path+".total_input_tokens", input)
		out, _ = sjson.SetBytes(out, path+".input_tokens", input)
	}
	if value.CompletionTokensPresent {
		out, _ = sjson.SetBytes(out, path+".total_output_tokens", value.CompletionTokens)
		out, _ = sjson.SetBytes(out, path+".output_tokens", value.CompletionTokens)
	}
	if value.CachedTokensPresent {
		out, _ = sjson.SetBytes(out, path+".total_cached_tokens", value.CachedTokens)
		out, _ = sjson.SetBytes(out, path+".cached_tokens", value.CachedTokens)
	}
	if value.CacheWriteTokensPresent {
		out, _ = sjson.SetBytes(out, path+".cache_write_tokens", value.CacheWriteTokens)
	}
	if value.PromptTokensPresent && value.CompletionTokensPresent && value.CachedTokensPresent {
		input, _ := usage.AddNonNegativeInt64(value.PromptTokens, value.CachedTokens)
		total, _ := usage.AddNonNegativeInt64(input, value.CompletionTokens)
		out, _ = sjson.SetBytes(out, path+".total_tokens", total)
	}
	return out, nil
}

func (state *devinResponseAccumulator) logBytes(status string) []byte {
	if state == nil {
		return nil
	}
	var patchCalls []devinPatchLog
	for _, tool := range state.toolOrder {
		if !tool.patchArguments() {
			continue
		}
		result := "unvalidated"
		if tool.patchValid {
			result = "valid"
		}
		patchCalls = append(patchCalls, devinPatchLog{Bytes: tool.patchBytes, State: result})
	}
	if len(patchCalls) != 0 {
		logValue := devinResponseLog{Status: status, Frames: state.frames, PatchCalls: patchCalls}
		if data, err := json.Marshal(logValue); err == nil {
			return append([]byte("DEVIN CONNECT RESPONSE\n"), data...)
		}
		return nil
	}
	unknownFields := make([]int, 0, len(state.unknownFields))
	for field := range state.unknownFields {
		unknownFields = append(unknownFields, field)
	}
	sort.Ints(unknownFields)
	remaining := maxDevinDecodedLogSource
	content, contentTruncated := takeDevinLogValue(state.content.String(), &remaining)
	thinking, thinkingTruncated := takeDevinLogValue(state.thinking.String(), &remaining)
	loggedSignature, signatureTruncated := takeDevinLogValue(string(state.signature), &remaining)
	toolCalls, toolsTruncated := state.toolCallsForLog(&remaining)
	logValue := devinResponseLog{
		Status: status,
		Frames: state.frames,
		Truncated: state.logBodyTruncated || contentTruncated || thinkingTruncated ||
			signatureTruncated || toolsTruncated,
		Content:       content,
		Thinking:      thinking,
		Signature:     loggedSignature,
		SignatureType: state.signatureType,
		ToolCalls:     toolCalls,
		Usage:         devinUsageForLog(state.usage),
		UnknownFields: unknownFields,
	}
	encoded, err := json.MarshalIndent(logValue, "", "  ")
	if err != nil {
		return nil
	}
	return append([]byte("DEVIN CONNECT RESPONSE\n"), encoded...)
}

func (state *devinResponseAccumulator) toolCallsForLog(remaining *int) ([]helps.DevinToolCall, bool) {
	calls := make([]helps.DevinToolCall, 0, len(state.toolOrder))
	truncated := false
	for _, tool := range state.toolOrder {
		id := tool.id
		if id == "" {
			id = fmt.Sprintf("call_%d", tool.index)
		}
		loggedID, clippedID := takeDevinLogValue(id, remaining)
		loggedName, clippedName := takeDevinLogValue(tool.name, remaining)
		loggedArguments, clippedArguments := takeDevinLogValue(tool.arguments.String(), remaining)
		truncated = truncated || clippedID || clippedName || clippedArguments
		calls = append(
			calls, helps.DevinToolCall{
				ID:        loggedID,
				Name:      loggedName,
				Arguments: loggedArguments,
			},
		)
	}
	return calls, truncated
}

func takeDevinLogValue(value string, remaining *int) (string, bool) {
	if value == "" {
		return "", false
	}
	if remaining == nil || *remaining <= 0 {
		return "", true
	}
	if len(value) <= *remaining {
		*remaining -= len(value)
		return value, false
	}
	clipped := value[:*remaining]
	*remaining = 0
	return clipped, true
}

func devinUsageForLog(value *helps.DevinUsage) *devinUsageLog {
	if value == nil {
		return nil
	}
	logged := &devinUsageLog{
		StatusCode: value.StatusCode,
		RequestID:  value.RequestID,
		ModelName:  value.ModelName,
	}
	if value.PromptTokensPresent {
		logged.PromptTokens = new(value.PromptTokens)
	}
	if value.CompletionTokensPresent {
		logged.CompletionTokens = new(value.CompletionTokens)
	}
	if value.CachedTokensPresent {
		logged.CachedTokens = new(value.CachedTokens)
	}
	if value.CacheWriteTokensPresent {
		logged.CacheWriteTokens = new(value.CacheWriteTokens)
	}
	return logged
}

func devinProtocolError(message string) error {
	return markResponseStarted(statusErr{code: http.StatusBadGateway, msg: message, requestScoped: true})
}

type devinPendingAction struct {
	text      string
	toolDelta *helps.DevinToolCallDelta
}

type devinPostToolText struct {
	index int
	parts []string
}

type devinStreamState struct {
	executor       *DevinExecutor
	ctx            context.Context
	req            cliproxyexecutor.Request
	opts           cliproxyexecutor.Options
	requestBody    []byte
	responseFormat sdktranslator.Format
	reporter       *usageReporter
	out            chan<- cliproxyexecutor.StreamChunk
	interactionID  string
	createdSent    bool
	translateParam any

	response             *devinResponseAccumulator
	toolStepIndices      map[*devinToolAccumulator]int
	toolStepStarted      map[*devinToolAccumulator]bool
	nextStepIndex        int
	activeTextType       string
	activeTextIndex      int
	thoughtStepIndex     int
	pendingActions       []devinPendingAction
	postToolContent      []devinPostToolText
	deferredThoughtStops []int
	thoughtSignatures    map[int]*devinThoughtSignature
	nextThoughtSignature devinThoughtSignature
	validateThought      func(string, string) string
	sawText              bool
	signedThought        bool
	receivedToolFrame    bool
	upstreamDone         bool
	failed               bool
}

func (e *DevinExecutor) streamDevinFrames(
	auth *cliproxyauth.Auth,
	ctx context.Context,
	body io.Reader,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	requestBody []byte,
	reporter *usageReporter,
	out chan<- cliproxyexecutor.StreamChunk,
) {
	state := &devinStreamState{
		executor:         e,
		ctx:              ctx,
		req:              req,
		opts:             opts,
		requestBody:      requestBody,
		responseFormat:   devinResponseFormat(opts),
		reporter:         reporter,
		out:              out,
		interactionID:    "interaction_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		response:         newDevinStreamingResponseAccumulator(requestLogCaptureEnabled(e.cfg)),
		toolStepIndices:  make(map[*devinToolAccumulator]int),
		toolStepStarted:  make(map[*devinToolAccumulator]bool),
		activeTextIndex:  -1,
		thoughtStepIndex: -1,
		validateThought:  translatorcommon.DevinResponsesReasoningFromContext(ctx).Validate,
	}
	state.response.patchIdentity = devinPatchIdentity(opts.OriginalRequest)
	defer func() {
		if !state.upstreamDone && !state.failed && ctx.Err() != nil {
			reporter.publishFailureWithDetail(
				ctx,
				devinUsageDetail(state.response.usage),
				markResponseStarted(ctx.Err()),
			)
		}
		reporter.ensurePublished(ctx)
	}()

	for {
		flag, payload, err := helps.ReadConnectFrame(body)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, io.EOF) {
				state.fail(
					devinProtocolError("Devin stream ended before the Connect EOS trailer"),
					"missing_eos",
				)
				return
			}
			state.fail(
				devinProtocolError(fmt.Sprintf("read Devin Connect frame: %v", err)),
				"stream_read_error",
			)
			return
		}
		state.response.frames++
		if flag&helps.ConnectFlagEndStream != 0 {
			statusCode, trailerErr := helps.ParseDevinTrailerError(payload)
			if trailerErr != nil {
				if statusCode == 0 {
					statusCode = http.StatusBadGateway
				}
				failure := devinQuotaScopedError(
					classifyDevinRequestRejection(
						newUpstreamStatusErrMessage(statusCode, trailerErr.Error(), nil), payload,
					),
					auth, time.Now(), true, e.cfg != nil && e.cfg.Devin.ModelLevelCooling,
				)
				if _, scoped := errors.AsType[devinQuotaError](failure); !scoped &&
					(state.createdSent || state.receivedToolFrame) {
					failure = acceptedRequestError{responseStartedError{cause: failure}}
				}
				state.fail(failure, "trailer_error")
				return
			}
			state.upstreamDone = true
			break
		}

		frame, parseErr := helps.ParseDevinFrame(payload)
		if parseErr != nil {
			state.fail(
				devinProtocolError(fmt.Sprintf("parse Devin response frame: %v", parseErr)),
				"frame_parse_error",
			)
			return
		}
		if processErr := state.processFrame(frame); processErr != nil {
			if ctx.Err() != nil {
				return
			}
			state.fail(devinProtocolError(processErr.Error()), "protocol_error")
			return
		}
	}

	if err := state.response.finishText(); err != nil {
		state.fail(devinProtocolError(err.Error()), "utf8_error")
		return
	}
	if err := state.flushPendingActions(); err != nil {
		if ctx.Err() == nil {
			state.fail(devinProtocolError(err.Error()), "protocol_error")
		}
		return
	}
	if err := state.response.validateTools(); err != nil {
		state.fail(devinProtocolError(err.Error()), "tool_error")
		return
	}
	if err := state.response.checkCompletion(state.hasStreamOutput()); err != nil {
		state.fail(err, "empty_completion")
		return
	}
	if !state.closeDeferredThoughts() || !state.stopText() || !state.flushTools() || !state.flushPostToolText() {
		return
	}
	state.complete()
}

func (state *devinStreamState) processFrame(frame helps.DevinFrameResult) error {
	state.receivedToolFrame = state.receivedToolFrame || len(frame.ToolCallDeltas) > 0
	if frame.StopReason != 0 {
		state.response.stopReason = frame.StopReason
	}
	mergeDevinUsage(&state.response.usage, frame.Usage)
	if len(frame.ResponseDimensionGroups) > 0 {
		fallback, err := helps.ParseDevinResponseDimensionGroups(frame.ResponseDimensionGroups...)
		if err != nil {
			return fmt.Errorf("parse Devin response dimension usage: %w", err)
		}
		if state.response.usage == nil {
			state.response.usage = &helps.DevinUsage{}
		}
		state.response.usage.FillMissingTokenMetrics(fallback)
	}
	if err := validateDevinUsage(state.response.usage); err != nil {
		return err
	}
	if state.response.usage != nil {
		state.reporter.setResponseModel(state.response.usage.ModelName)
	}
	state.response.recordUnknownFields(frame.UnknownFieldNumbers)

	if frame.ThinkingText != "" {
		if !state.closeDeferredThoughts() {
			return context.Canceled
		}
		if err := state.flushPendingActions(); err != nil {
			return err
		}
		text := state.response.thinkingBuffer.Feed([]byte(frame.ThinkingText))
		state.response.captureLogText(&state.response.thinking, text)
		if text != "" && !state.emitText("thought", text) {
			return context.Canceled
		}
	}
	if len(frame.DeltaSignature) > 0 ||
		((state.responseFormat == sdktranslator.FormatOpenAIResponse ||
			state.responseFormat == sdktranslator.FormatClaude) &&
			frame.DeltaSignatureType != "") {
		if state.validateThought == nil {
			state.response.captureLogSignature(frame.DeltaSignature)
		}
		if !state.emitSignature(frame.DeltaSignature, frame.DeltaSignatureType) {
			return context.Canceled
		}
	}
	if frame.DeltaSignatureType != "" {
		state.response.signatureType = frame.DeltaSignatureType
	}
	if state.responseFormat == sdktranslator.FormatClaude && state.activeTextType == "thought" &&
		(len(state.pendingActions) > 0 || len(frame.ToolCallDeltas) > 0 || frame.ContentText != "") &&
		state.nextThoughtSignature.complete() {
		if !state.stopText() {
			return context.Canceled
		}
		if err := state.flushPendingActions(); err != nil {
			return err
		}
	}
	for _, delta := range frame.ToolCallDeltas {
		if state.activeTextType == "thought" || len(state.deferredThoughtStops) > 0 {
			copyDelta := delta
			state.pendingActions = append(state.pendingActions, devinPendingAction{toolDelta: &copyDelta})
			continue
		}
		if err := state.processToolDelta(delta); err != nil {
			return err
		}
	}
	if frame.ContentText != "" {
		text := state.response.contentBuffer.Feed([]byte(frame.ContentText))
		state.response.captureLogText(&state.response.content, text)
		if text != "" {
			streamContentEarly := state.responseFormat == sdktranslator.FormatOpenAI ||
				state.responseFormat == sdktranslator.FormatOpenAIResponse
			if len(state.pendingActions) > 0 || (state.activeTextType == "thought" && !streamContentEarly) {
				state.pendingActions = append(state.pendingActions, devinPendingAction{text: text})
			} else if !state.emitText("model_output", text) {
				return context.Canceled
			}
		}
	}
	return nil
}

func (state *devinStreamState) flushPendingActions() error {
	if len(state.pendingActions) == 0 {
		return nil
	}
	if !state.closeDeferredThoughts() || !state.stopText() {
		return context.Canceled
	}
	actions := state.pendingActions
	state.pendingActions = nil
	var firstErr error
	for _, action := range actions {
		if action.toolDelta != nil {
			if err := state.processToolDelta(*action.toolDelta); err != nil {
				if !state.failed || errors.Is(err, context.Canceled) {
					return err
				}
				if firstErr == nil {
					firstErr = err
				}
			}
		} else if !state.emitText("model_output", action.text) {
			return context.Canceled
		}
	}
	return firstErr
}

func (state *devinStreamState) processToolDelta(delta helps.DevinToolCallDelta) error {
	previous := state.response.tools[delta.Index]
	if delta.ID != "" {
		if known := state.response.toolsByID[delta.ID]; known != nil {
			previous = known
		} else if previous != nil && previous.id != "" {
			previous = nil
		}
	}
	wasWaitingForName := previous != nil && previous.name == "" && state.response.patchIdentity != nil
	metadataChanged := previous != nil && ((previous.id == "" && delta.ID != "") ||
		(previous.name == "" && delta.Name != ""))
	if err := state.response.applyToolDelta(delta); err != nil {
		return err
	}
	tool := state.response.lastTool
	arguments := delta.Arguments
	if tool.custom && delta.InvalidJSONStr != "" {
		arguments = delta.InvalidJSONStr
	}
	if state.toolStepIndices == nil {
		state.toolStepIndices = make(map[*devinToolAccumulator]int)
	}
	stepIndex, exists := state.toolStepIndices[tool]
	if !exists {
		if !state.stopText() {
			return context.Canceled
		}
		stepIndex = state.nextStepIndex
		state.nextStepIndex++
		state.toolStepIndices[tool] = stepIndex
	}
	if tool.patch || tool.pendingPatch || tool.name == "" && state.response.patchIdentity != nil {
		return nil
	}
	if tool.custom && state.responseFormat != sdktranslator.FormatInteractions {
		if tool.id == "" || strings.TrimSpace(tool.name) == "" {
			return nil
		}
		if !state.toolStepStarted[tool] {
			if _, err := devinCustomToolArguments(tool.name, "", state.opts); err != nil {
				return err
			}
			if !state.emitToolStart(stepIndex, tool) {
				return context.Canceled
			}
			state.toolStepStarted[tool] = true
		}
		return nil
	}
	if state.responseFormat == sdktranslator.FormatInteractions {
		if wasWaitingForName {
			arguments = tool.arguments.String()
		}
		if !exists || metadataChanged {
			if !state.emitToolStart(stepIndex, tool) {
				return context.Canceled
			}
		}
		if arguments != "" && !state.emitToolArguments(stepIndex, tool, arguments) {
			return context.Canceled
		}
		return nil
	}
	if !state.toolStepStarted[tool] {
		if tool.id == "" || strings.TrimSpace(tool.name) == "" {
			return nil
		}
		if !state.emitToolStart(stepIndex, tool) {
			return context.Canceled
		}
		if state.toolStepStarted == nil {
			state.toolStepStarted = make(map[*devinToolAccumulator]bool)
		}
		state.toolStepStarted[tool] = true
		if tool.arguments.Len() > 0 && !state.emitToolArguments(stepIndex, tool, tool.arguments.String()) {
			return context.Canceled
		}
		return nil
	}
	if arguments != "" && !state.emitToolArguments(stepIndex, tool, arguments) {
		return context.Canceled
	}
	return nil
}

func (state *devinStreamState) emitToolArguments(stepIndex int, tool *devinToolAccumulator, arguments string) bool {
	event := []byte(`{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":""}}`)
	event, _ = sjson.SetBytes(event, "index", stepIndex)
	event, _ = translatorcommon.SetStringWithoutHTMLEscape(event, "delta.arguments", arguments)
	return state.emitEvent(event, !tool.patchArguments())
}

func (state *devinStreamState) emitToolStart(stepIndex int, tool *devinToolAccumulator) bool {
	if tool == nil {
		return false
	}
	event := []byte(
		(`{"event_type":"step.start","index":0,"step":{"type":"function_call",` +
			`"id":"","call_id":"","name":"","arguments":` +
			`{}}}`),
	)
	event, _ = sjson.SetBytes(event, "index", stepIndex)
	id := helps.EncodeDevinToolCallID(tool.id)
	event, _ = sjson.SetBytes(event, "step.id", id)
	event, _ = sjson.SetBytes(event, "step.call_id", id)
	event, _ = sjson.SetBytes(event, "step.name", tool.name)
	if tool.custom {
		event, _ = sjson.SetBytes(event, "step.is_custom_tool_call", true)
	}
	return state.emit(event)
}

func (state *devinStreamState) emitText(stepType, text string) bool {
	state.sawText = true
	if stepType == "model_output" && len(state.toolStepIndices) > 0 {
		last := len(state.postToolContent) - 1
		ordered := state.validateThought != nil
		if last < 0 || (ordered && state.postToolContent[last].index+1 != state.nextStepIndex) {
			index := -1
			if ordered {
				index = state.nextStepIndex
				state.nextStepIndex++
			}
			last++
			state.postToolContent = append(state.postToolContent, devinPostToolText{index: index})
		}
		entry := &state.postToolContent[last]
		entry.parts = append(entry.parts, text)
		return true
	}
	if state.activeTextType != stepType {
		if state.activeTextType == "thought" && stepType == "model_output" &&
			state.responseFormat == sdktranslator.FormatOpenAIResponse {
			state.deferredThoughtStops = append(state.deferredThoughtStops, state.activeTextIndex)
			state.activeTextType = ""
			state.activeTextIndex = -1
		} else if !state.stopText() {
			return false
		}
		index := state.nextStepIndex
		state.nextStepIndex++
		if !state.startText(stepType, index) {
			return false
		}
	}
	return state.emitTextDelta(stepType, text)
}

func (state *devinStreamState) startText(stepType string, index int) bool {
	start := []byte(`{"event_type":"step.start","index":0,"step":{"type":""}}`)
	start, _ = sjson.SetBytes(start, "index", index)
	start, _ = sjson.SetBytes(start, "step.type", stepType)
	if !state.emit(start) {
		return false
	}
	state.activeTextType = stepType
	state.activeTextIndex = index
	if stepType == "thought" {
		state.thoughtStepIndex = index
		if state.responseFormat == sdktranslator.FormatOpenAIResponse {
			if state.thoughtSignatures == nil {
				state.thoughtSignatures = make(map[int]*devinThoughtSignature)
			}
			thought := state.nextThoughtSignature
			state.thoughtSignatures[index] = &thought
			state.nextThoughtSignature = devinThoughtSignature{}
		}
	}
	return true
}

func (state *devinStreamState) emitTextDelta(stepType, text string) bool {
	var delta []byte
	if stepType == "thought" {
		delta = []byte(
			(`{"event_type":"step.delta","index":0,"delta":{"type":` +
				`"thought_summary","text":"","content":{"type":"text","text":` +
				`""}}}`),
		)
		delta, _ = sjson.SetBytes(delta, "delta.text", text)
		delta, _ = sjson.SetBytes(delta, "delta.content.text", text)
	} else {
		delta = []byte(`{"event_type":"step.delta","index":0,"delta":{"type":"text","text":""}}`)
		delta, _ = sjson.SetBytes(delta, "delta.text", text)
	}
	delta, _ = sjson.SetBytes(delta, "index", state.activeTextIndex)
	return state.emit(delta)
}

func (state *devinStreamState) emitSignature(signature []byte, signatureType string) bool {
	responses := state.responseFormat == sdktranslator.FormatOpenAIResponse
	if state.thoughtStepIndex < 0 {
		if len(signature) == 0 {
			state.nextThoughtSignature.add(nil, signatureType)
			return true
		}
		if !state.stopText() {
			return false
		}
		index := state.nextStepIndex
		state.nextStepIndex++
		if !state.startText("thought", index) {
			return false
		}
	}
	if responses {
		state.thoughtSignatures[state.thoughtStepIndex].add(signature, signatureType)
		return true
	}
	if state.responseFormat == sdktranslator.FormatClaude {
		state.nextThoughtSignature.add(signature, signatureType)
		if len(signature) == 0 {
			return true
		}
	}
	return state.emitSignatureDelta(state.thoughtStepIndex, string(signature), signatureType)
}

func (s *devinThoughtSignature) complete() bool {
	if s.invalid || len(s.raw) == 0 {
		return false
	}
	raw := string(s.raw)
	if s.kind == "gemini" {
		return signature.DevinResponsesEncryptedContent(raw, s.kind, signature.ProviderGemini) != ""
	}
	if kind := signature.DevinResponsesSignatureType(raw); kind != "" {
		return kind != "gemini" && (s.kind == "" || kind == s.kind)
	}
	if s.kind != "" && s.kind != "anthropic" {
		return false
	}
	payload, ok := signature.CompatibleSignatureForProvider(
		signature.ProviderClaude, raw, signature.BlockKindClaudeThinking,
	)
	if !ok {
		return false
	}
	// A valid prefix can arrive without the final protobuf trailer.
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return false
	}
	trailer := false
	for len(data) > 0 {
		num, kind, n := protowire.ConsumeTag(data)
		if n < 0 {
			return false
		}
		size := protowire.ConsumeFieldValue(num, kind, data[n:])
		if size < 0 {
			return false
		}
		trailer = trailer || num == 3 && kind == protowire.VarintType
		data = data[n+size:]
	}
	return trailer
}

func (state *devinStreamState) emitSignatureDelta(index int, raw, kind string) bool {
	delta := []byte(`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":""}}`)
	delta, _ = sjson.SetBytes(delta, "index", index)
	delta, _ = sjson.SetBytes(delta, "delta.signature", raw)
	if kind != "" {
		delta, _ = sjson.SetBytes(delta, "delta.signature_type", kind)
	}
	return state.emitEvent(delta, state.validateThought == nil)
}

func (state *devinStreamState) hasStreamOutput() bool {
	if state.validateThought == nil {
		return state.createdSent || len(state.postToolContent) > 0
	}
	if state.sawText || state.signedThought {
		return true
	}
	for _, thought := range state.thoughtSignatures {
		if state.validateThought(string(thought.raw), thought.kind) != "" {
			return true
		}
	}
	return false
}

func (state *devinStreamState) closeDeferredThoughts() bool {
	for _, index := range state.deferredThoughtStops {
		if !state.stopStep(index) {
			return false
		}
	}
	state.deferredThoughtStops = nil
	return true
}

func (state *devinStreamState) stopText() bool {
	if state.activeTextType == "" {
		return true
	}
	if !state.stopStep(state.activeTextIndex) {
		return false
	}
	if state.responseFormat == sdktranslator.FormatClaude && state.activeTextType == "thought" {
		state.thoughtStepIndex = -1
		state.nextThoughtSignature = devinThoughtSignature{}
	}
	state.activeTextType = ""
	state.activeTextIndex = -1
	return true
}

func (state *devinStreamState) stopStep(index int) bool {
	if thought, ok := state.thoughtSignatures[index]; ok {
		delete(state.thoughtSignatures, index)
		if index == state.thoughtStepIndex {
			state.thoughtStepIndex = -1
		}
		raw := string(thought.raw)
		if !state.failed && raw != "" {
			if state.validateThought != nil {
				state.signedThought = state.signedThought || state.validateThought(raw, thought.kind) != ""
			}
			if !state.emitSignatureDelta(index, raw, thought.kind) {
				return false
			}
		}
	}
	stop, _ := sjson.SetBytes([]byte(`{"event_type":"step.stop","index":0}`), "index", index)
	return state.emit(stop)
}

func (state *devinStreamState) flushPostToolText() bool {
	entries := state.postToolContent
	state.postToolContent = nil
	for _, entry := range entries {
		index := entry.index
		if index < 0 {
			index = state.nextStepIndex
			state.nextStepIndex++
		}
		if !state.startText("model_output", index) {
			return false
		}
		for _, text := range entry.parts {
			if !state.emitTextDelta("model_output", text) {
				return false
			}
		}
		if !state.stopText() {
			return false
		}
	}
	return true
}

func (state *devinStreamState) flushTools() bool {
	type toolStep struct {
		tool      *devinToolAccumulator
		stepIndex int
	}
	steps := make([]toolStep, 0, len(state.toolStepIndices))
	for tool, stepIndex := range state.toolStepIndices {
		steps = append(steps, toolStep{tool: tool, stepIndex: stepIndex})
	}
	sort.Slice(
		steps, func(left, right int) bool {
			return steps[left].stepIndex < steps[right].stepIndex
		},
	)
	for _, step := range steps {
		if step.tool.patch || step.tool.pendingPatch {
			if state.failed || !step.tool.patchValid {
				delete(state.toolStepIndices, step.tool)
				delete(state.toolStepStarted, step.tool)
				continue
			}
			if step.tool.id == "" {
				step.tool.id = fmt.Sprintf("call_%d", step.tool.index)
			}
			if !state.emitToolStart(step.stepIndex, step.tool) {
				return false
			}
			state.toolStepStarted[step.tool] = true
			if state.responseFormat == sdktranslator.FormatInteractions &&
				!state.emitToolArguments(step.stepIndex, step.tool, step.tool.arguments.String()) {
				return false
			}
		}
		arguments := strings.TrimSpace(step.tool.arguments.String())
		if state.failed && (strings.TrimSpace(step.tool.name) == "" ||
			(!step.tool.custom && arguments != "" && !json.Valid([]byte(arguments)))) {
			delete(state.toolStepIndices, step.tool)
			delete(state.toolStepStarted, step.tool)
			continue
		}
		if state.responseFormat != sdktranslator.FormatInteractions && !state.toolStepStarted[step.tool] {
			if state.failed {
				delete(state.toolStepIndices, step.tool)
				continue
			}
			if step.tool.id == "" {
				step.tool.id = fmt.Sprintf("call_%d", step.tool.index)
			}
			if !state.emitToolStart(step.stepIndex, step.tool) {
				return false
			}
			if !step.tool.custom && step.tool.arguments.Len() > 0 && !state.emitToolArguments(
				step.stepIndex, step.tool, step.tool.arguments.String(),
			) {
				return false
			}
		}
		if step.tool.custom && state.responseFormat != sdktranslator.FormatInteractions {
			wrapped, err := devinCustomToolArguments(step.tool.name, step.tool.arguments.String(), state.opts)
			if err != nil {
				delete(state.toolStepIndices, step.tool)
				delete(state.toolStepStarted, step.tool)
				state.fail(devinProtocolError(err.Error()), "protocol_error")
				return false
			}
			if !state.emitToolArguments(step.stepIndex, step.tool, wrapped) {
				return false
			}
		}
		stop := []byte(`{"event_type":"step.stop","index":0}`)
		stop, _ = sjson.SetBytes(stop, "index", step.stepIndex)
		if !state.emit(stop) {
			return false
		}
		delete(state.toolStepIndices, step.tool)
		delete(state.toolStepStarted, step.tool)
	}
	return true
}

func (state *devinStreamState) complete() {
	completed := []byte((`{"event_type":"interaction.completed","interaction":{"id":"","object":` +
		`"interaction","status":"completed","model":"","usage":{}}}`))
	completed, _ = sjson.SetBytes(completed, "interaction.id", state.interactionID)
	completed, _ = sjson.SetBytes(completed, "interaction.model", state.req.Model)
	completed = setDevinTerminationJSON(completed, "interaction", state.response.stopReason)
	var err error
	completed, err = setDevinUsageJSON(completed, "interaction.usage", state.response.usage)
	if err != nil {
		state.fail(devinProtocolError(err.Error()), "usage_error")
		return
	}
	if !state.emit(completed) || !state.emitDone() {
		return
	}
	detail := devinUsageWithCacheWrites(parseInteractionsUsage(completed))
	detail.CacheReadReported = state.response.usage != nil && state.response.usage.CachedTokensPresent
	cacheWriteReported := state.response.usage != nil && state.response.usage.CacheWriteTokensPresent
	detail.CacheWriteReported = &cacheWriteReported
	state.reporter.publish(state.ctx, detail)
	state.appendResponseLog("completed")
}

func (state *devinStreamState) fail(err error, code string) {
	if state.failed || err == nil {
		return
	}
	state.failed = true
	if flushErr := state.flushPendingActions(); flushErr != nil && !errors.Is(flushErr, context.Canceled) &&
		code != "trailer_error" && code != "missing_eos" && code != "stream_read_error" {
		err = devinProtocolError(flushErr.Error())
		code = "protocol_error"
	}
	_ = state.closeDeferredThoughts()
	_ = state.stopText()
	_ = state.flushTools()
	_ = state.flushPostToolText()
	state.appendResponseLog(code)
	recordAPIResponseError(state.ctx, state.executor.cfg, err)
	state.reporter.publishFailureWithDetail(state.ctx, devinUsageDetail(state.response.usage), err)

	statusCode := http.StatusBadGateway
	if statusErrValue, ok := err.(interface{ StatusCode() int }); ok && statusErrValue.StatusCode() != 0 {
		statusCode = statusErrValue.StatusCode()
	}
	failed := []byte((`{"event_type":"response.failed","interaction_id":"","response":{"id":"` +
		`","status":"failed","error":{"type":"api_error","code":"","message":""` +
		`}},"error":{"type":"api_error","code":"","message":""}}`))
	failed, _ = sjson.SetBytes(failed, "interaction_id", state.interactionID)
	failed, _ = sjson.SetBytes(failed, "response.id", state.interactionID)
	if clienterror.IsUnauthorizedClient(statusCode, err, err.Error()) {
		code = "unauthorized_client"
		failed, _ = sjson.SetBytes(failed, "response.error.type", "permission_error")
		failed, _ = sjson.SetBytes(failed, "error.type", "permission_error")
	}
	failed, _ = sjson.SetBytes(failed, "response.error.code", code)
	failed, _ = sjson.SetBytes(failed, "response.error.message", err.Error())
	failed, _ = sjson.SetBytes(failed, "response.status_code", statusCode)
	failed, _ = sjson.SetBytes(failed, "error.code", code)
	failed, _ = sjson.SetBytes(failed, "error.message", err.Error())
	_ = state.emit(failed)
	_ = sendStreamChunk(state.ctx, state.out, cliproxyexecutor.StreamChunk{Err: err})
}

func (state *devinStreamState) appendResponseLog(status string) {
	if state == nil || state.executor == nil || !requestLogCaptureEnabled(state.executor.cfg) {
		return
	}
	appendAPIResponseChunk(state.ctx, state.executor.cfg, state.response.logBytes(status))
}

func devinUsageDetail(value *helps.DevinUsage) usage.Detail {
	if value == nil || validateDevinUsage(value) != nil {
		return usage.Detail{}
	}
	input, _ := usage.AddNonNegativeInt64(value.PromptTokens, value.CachedTokens)
	total, _ := usage.AddNonNegativeInt64(input, value.CompletionTokens)
	detail := usage.Detail{
		InputTokens:         input,
		OutputTokens:        value.CompletionTokens,
		CachedTokens:        value.CachedTokens,
		CacheReadTokens:     value.CachedTokens,
		CacheReadReported:   value.CachedTokensPresent,
		CacheWriteReported:  new(value.CacheWriteTokensPresent),
		CacheCreationTokens: value.CacheWriteTokens,
		TotalTokens:         total,
	}
	detail.TokenBreakdown = usage.NewIndependentTokenBreakdown(
		value.PromptTokens,
		value.CachedTokens,
		0,
		value.CompletionTokens,
		0,
		total,
	)
	return devinUsageWithCacheWrites(detail)
}

func devinUsageWithCacheWrites(detail usage.Detail) usage.Detail {
	if detail.CacheCreationTokens > 0 {
		// Devin excludes cache writes from its reported input and total token counts.
		detail.TokenBreakdown = usage.NewUnclassifiedTokenBreakdown(detail.TotalTokens)
		detail.TokenBreakdown.Quality = usage.TokenAccountingQualityUnclassified
	}
	return detail
}

func (state *devinStreamState) emit(payload []byte) bool {
	return state.emitEvent(payload, true)
}

func (state *devinStreamState) emitEvent(payload []byte, logPayload bool) bool {
	if len(payload) == 0 {
		return true
	}
	if !state.createdSent {
		eventType := gjson.GetBytes(payload, "event_type").String()
		if !state.receivedToolFrame && (eventType == "response.failed" || eventType == "interaction.failed") {
			appendAPIResponseChunk(state.ctx, state.executor.cfg, append(bytes.Clone(payload), '\n'))
			return true
		}
		state.createdSent = true
		if eventType != "interaction.created" {
			created := []byte(
				(`{"event_type":"interaction.created","interaction":{"id":"","object":` +
					`"interaction","status":"in_progress","model":` +
					`""}}`),
			)
			created, _ = sjson.SetBytes(created, "interaction.id", state.interactionID)
			created, _ = sjson.SetBytes(created, "interaction.model", state.req.Model)
			if !state.emit(created) {
				return false
			}
		}
	}
	if logPayload {
		appendAPIResponseChunk(state.ctx, state.executor.cfg, append(bytes.Clone(payload), '\n'))
	}
	if state.responseFormat == sdktranslator.FormatInteractions {
		return sendStreamChunk(
			state.ctx,
			state.out,
			cliproxyexecutor.StreamChunk{Payload: encodeSSEDataFrame(payload)},
		)
	}
	chunks := sdktranslator.TranslateStream(
		state.ctx,
		sdktranslator.FormatInteractions,
		state.responseFormat,
		state.req.Model,
		state.opts.OriginalRequest,
		state.requestBody,
		payload,
		&state.translateParam,
	)
	sent := sendStreamPayloads(state.ctx, state.out, chunks)
	if errTranslate := sdktranslator.ResponseTranslationError(&state.translateParam); errTranslate != nil {
		state.fail(errTranslate, "invalid_tool_arguments")
		return false
	}
	return sent
}

func (state *devinStreamState) emitDone() bool {
	if state.responseFormat == sdktranslator.FormatInteractions {
		return sendStreamChunk(
			state.ctx,
			state.out,
			cliproxyexecutor.StreamChunk{Payload: []byte("data: [DONE]\n\n")},
		)
	}
	chunks := sdktranslator.TranslateStream(
		state.ctx,
		sdktranslator.FormatInteractions,
		state.responseFormat,
		state.req.Model,
		state.opts.OriginalRequest,
		state.requestBody,
		[]byte("[DONE]"),
		&state.translateParam,
	)
	if errTranslate := sdktranslator.ResponseTranslationError(&state.translateParam); errTranslate != nil {
		state.fail(errTranslate, "invalid_tool_arguments")
		return false
	}
	return sendStreamPayloads(state.ctx, state.out, chunks)
}
