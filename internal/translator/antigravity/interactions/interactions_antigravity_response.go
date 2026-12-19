package interactions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type antigravityToInteractionsStreamState struct {
	Started         bool
	HasFunctionCall bool
	FinishReason    string
	Completed       bool
	Done            bool
	ActiveStepOpen  bool
	Usage           gjson.Result
	ID              string
	ToolIDs         map[string]struct{}
	ActiveToolID    string
	ActiveToolName  string
	ToolHasMembers  bool
	NativeTool      bool
	NativeArgs      translatorcommon.VertexToolArguments
	Err             error
	ActiveStepType  string
	ActiveStepIndex int
	StepIndex       int
	ToolNameMap     map[string]string
}

func (s *antigravityToInteractionsStreamState) ResponseTranslationError() error { return s.Err }

func convertAntigravityResponseToInteractions(
	_ context.Context,
	modelName string,
	originalRequestRawJSON, _, rawJSON []byte,
	param *any,
) [][]byte {

	if param == nil {
		var local any
		param = &local
	}
	if *param == nil {
		*param = &antigravityToInteractionsStreamState{
			ID:          translatorcommon.ResponseID("", "interaction_"),
			ToolNameMap: util.DisambiguatedToolNameMap(originalRequestRawJSON),
		}
	}
	st := (*param).(*antigravityToInteractionsStreamState)
	if st.Err != nil {
		return nil
	}
	const incompleteToolArguments = "antigravity interactions: stream ended with incomplete tool arguments"
	payloads := antigravityStreamPayloads(rawJSON)
	out := make([][]byte, 0)
	for _, payload := range payloads {
		if st.Done {
			break
		}
		if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
			if !st.Completed {
				if st.ActiveStepType == "function_call" {
					st.Err = errors.New(incompleteToolArguments)
					return nil
				}
				out = appendAntigravityInteractionsStepStop(out, st)
				if st.FinishReason != "" {
					out = appendAntigravityInteractionsCompleted(out, st, modelName, st.Usage)
				}
			}
			out = appendAntigravityInteractionsDone(out, st)
			continue
		}
		if st.Completed {
			continue
		}
		root := unwrapAntigravityResponse(gjson.ParseBytes(payload))
		root = restoreInteractionsFunctionNames(root, st.ToolNameMap)
		if !root.IsObject() {
			continue
		}
		if !st.Started {
			if id := translatorcommon.GeminiField(
				root, func(v gjson.Result) bool { return v.Type == gjson.String && strings.TrimSpace(v.Str) != "" },
				"responseId", "response_id",
			); id.Exists() {
				st.ID = strings.Clone(id.Str)
			}
			out = appendAntigravityInteractionsCreated(out, st, modelName)
			out = appendAntigravityInteractionsStatusUpdate(out, st)
			st.Started = true
		}
		if errNode := root.Get("error"); errNode.IsObject() {
			out = appendAntigravityInteractionsStepStop(out, st)
			out = append(out, translatorcommon.GeminiInteractionsError(errNode, st.ID))
			st.Completed = true
			continue
		}
		st.NativeArgs.NextFrame()
		translatorcommon.GeminiField(root, gjson.Result.IsArray, "candidates.0.content.parts").ForEach(
			func(_, part gjson.Result) bool {
				out = appendAntigravityPartToInteractionsStream(out, st, part)
				return st.Err == nil
			},
		)
		if st.Err != nil {
			return nil
		}
		finish := antigravityInteractionsFinishReason(root)
		hasUsage := hasAntigravityStreamUsage(root)
		if hasUsage {
			wire, _ := sjson.SetRawBytes([]byte(`{}`), "usageMetadata", []byte(antigravityUsageNode(root).Raw))
			st.Usage = gjson.ParseBytes(wire)
		}
		if finish != "" && st.FinishReason == "" {
			if st.ActiveStepType == "function_call" {
				st.Err = errors.New(incompleteToolArguments)
				return nil
			}
			out = appendAntigravityInteractionsStepStop(out, st)
			st.FinishReason = finish
		}
		if hasUsage && st.FinishReason != "" &&
			(root.Get("usageMetadata").IsObject() || root.Get("usage_metadata").IsObject()) {
			out = appendAntigravityInteractionsCompleted(out, st, modelName, st.Usage)
		}
	}
	return out
}

func convertAntigravityResponseToInteractionsNonStream(
	_ context.Context,
	modelName string,
	originalRequestRawJSON, _, rawJSON []byte,
	_ *any,
) []byte {

	root := unwrapAntigravityResponse(gjson.ParseBytes(rawJSON))
	root = restoreInteractionsFunctionNames(root, util.DisambiguatedToolNameMap(originalRequestRawJSON))
	var toolIDs map[string]struct{}
	out := translatorcommon.GeminiInteractionsResponse(
		root, modelName, func(part gjson.Result) []byte {
			step := antigravityPartToInteractionsStep(part)
			if gjson.GetBytes(step, "type").Str == "function_call" {
				call := translatorcommon.GeminiFunctionCall(part)
				id := claimAntigravityInteractionsToolID(translatorcommon.GeminiToolCallID(call), &toolIDs)
				step, _ = sjson.SetBytes(step, "id", id)
				step, _ = sjson.SetBytes(step, "call_id", id)
				step, _ = sjson.SetRawBytes(step, "arguments", []byte(antigravityInteractionsArgs(call.Get("args"))))
			}
			return step
		},
	)
	out = setInteractionsUsageFromAntigravity(out, "usage", root)
	return out
}

func antigravityStreamPayloads(rawJSON []byte) [][]byte {
	trimmed := bytes.TrimSpace(rawJSON)
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		return [][]byte{trimmed}
	}
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		return [][]byte{bytes.TrimSpace(trimmed[5:])}
	}
	root := gjson.ParseBytes(trimmed)
	if root.IsArray() {
		payloads := make([][]byte, 0)
		root.ForEach(
			func(_, item gjson.Result) bool {
				if response := item.Get("response"); response.Exists() {
					payloads = append(payloads, []byte(response.Raw))
				} else if item.Exists() {
					payloads = append(payloads, []byte(item.Raw))
				}
				return true
			},
		)
		if len(payloads) > 0 {
			return payloads
		}
	}
	return [][]byte{trimmed}
}

func unwrapAntigravityResponse(root gjson.Result) gjson.Result {
	if response := root.Get("response"); response.IsObject() &&
		(response.Get("candidates").IsArray() || response.Get("error").IsObject() ||
			!root.Get("candidates").IsArray()) {
		return response
	}
	return root
}

func restoreInteractionsFunctionNames(root gjson.Result, nameMap map[string]string) gjson.Result {
	if !root.Exists() || len(nameMap) == 0 {
		return root
	}
	raw := []byte(root.Raw)
	for candidateIndex, candidate := range root.Get("candidates").Array() {
		for partIndex, part := range translatorcommon.GeminiField(
			candidate, gjson.Result.IsArray, "content.parts",
		).Array() {
			for _, field := range []string{"functionCall", "function_call", "functionResponse", "function_response"} {
				nameResult := part.Get(field + ".name")
				name := nameResult.String()
				if name == "" {
					continue
				}
				restoredName := util.RestoreSanitizedToolName(nameMap, name)
				if nameResult.Type == gjson.String && restoredName == name {
					continue
				}
				path := fmt.Sprintf(
					"candidates.%d.content.parts.%d.%s.name",
					candidateIndex,
					partIndex,
					field,
				)
				raw, _ = sjson.SetBytes(raw, path, restoredName)
			}
		}
	}
	return gjson.ParseBytes(raw)
}

func antigravityInteractionsFinishReason(root gjson.Result) string {
	return translatorcommon.GeminiTerminalFinish(root)
}

func appendAntigravityInteractionsCreated(
	out [][]byte,
	st *antigravityToInteractionsStreamState,
	modelName string,
) [][]byte {
	created := []byte(
		(`{"interaction":{"id":"","status":"in_progress","object":"interaction",` +
			`"model":""},"event_type":` +
			`"interaction.created"}`),
	)
	created, _ = sjson.SetBytes(created, "interaction.id", st.ID)
	created, _ = sjson.SetBytes(created, "interaction.model", modelName)
	return append(out, translatorcommon.SSEEventData("interaction.created", created))
}

func appendAntigravityInteractionsStatusUpdate(
	out [][]byte,
	st *antigravityToInteractionsStreamState,
) [][]byte {
	statusUpdate := []byte(
		`{"interaction_id":"","status":"in_progress","event_type":"interaction.status_update"}`,
	)
	statusUpdate, _ = sjson.SetBytes(statusUpdate, "interaction_id", st.ID)
	return append(out, translatorcommon.SSEEventData("interaction.status_update", statusUpdate))
}

func appendAntigravityInteractionsCompleted(
	out [][]byte,
	st *antigravityToInteractionsStreamState,
	modelName string,
	root gjson.Result,
) [][]byte {
	completed := translatorcommon.NewInteractionsCompletion(st.ID, modelName)
	completed, _ = sjson.SetBytes(
		completed, "interaction.status", translatorcommon.GeminiInteractionsStatus(st.FinishReason, st.HasFunctionCall),
	)
	if root.Exists() {
		completed = setInteractionsStreamUsageFromAntigravity(completed, "interaction.usage", root)
	}
	out = append(out, translatorcommon.SSEEventData("interaction.completed", completed))
	st.Completed = true
	return out
}

func appendAntigravityInteractionsDone(out [][]byte, st *antigravityToInteractionsStreamState) [][]byte {
	if st.Done {
		return out
	}
	out = append(out, translatorcommon.SSEEventData("done", []byte("[DONE]")))
	st.Done = true
	return out
}

func appendAntigravityInteractionsStepStart(
	out [][]byte,
	st *antigravityToInteractionsStreamState,
	stepType string,
	part gjson.Result,
) [][]byte {
	st.ActiveStepIndex = st.StepIndex
	st.StepIndex++
	st.ActiveStepType = stepType
	st.ActiveStepOpen = true
	stepStart := []byte(`{"index":0,"step":{"type":""},"event_type":"step.start"}`)
	stepStart, _ = sjson.SetBytes(stepStart, "index", st.ActiveStepIndex)
	stepStart, _ = sjson.SetBytes(stepStart, "step.type", stepType)
	if stepType == "function_call" {
		st.ActiveToolID = strings.Clone(translatorcommon.GeminiToolCallID(part))
		st.ActiveToolName = strings.Clone(part.Get("name").Str)
		id := claimAntigravityInteractionsToolID(st.ActiveToolID, &st.ToolIDs)
		stepStart, _ = sjson.SetBytes(stepStart, "step.id", id)
		stepStart, _ = sjson.SetBytes(stepStart, "step.call_id", id)
		stepStart, _ = sjson.SetBytes(stepStart, "step.name", part.Get("name").String())
		stepStart, _ = sjson.SetRawBytes(stepStart, "step.arguments", []byte(`{}`))
	}
	return append(out, translatorcommon.SSEEventData("step.start", stepStart))
}

func appendAntigravityInteractionsStepStop(out [][]byte, st *antigravityToInteractionsStreamState) [][]byte {
	if !st.ActiveStepOpen {
		return out
	}
	stepStop := []byte(`{"index":0,"event_type":"step.stop"}`)
	stepStop, _ = sjson.SetBytes(stepStop, "index", st.ActiveStepIndex)
	out = append(out, translatorcommon.SSEEventData("step.stop", stepStop))
	if st.ActiveStepType == "function_call" && st.ActiveToolName != "" {
		st.HasFunctionCall = true
	}
	st.ActiveStepOpen = false
	st.ActiveStepType = ""
	st.ActiveToolID, st.ActiveToolName, st.ToolHasMembers, st.NativeTool = "", "", false, false
	return out
}

func ensureAntigravityInteractionsStep(
	out [][]byte,
	st *antigravityToInteractionsStreamState,
	stepType string,
	part gjson.Result,
) [][]byte {
	if st.ActiveStepOpen && st.ActiveStepType == stepType {
		return out
	}
	out = appendAntigravityInteractionsStepStop(out, st)
	return appendAntigravityInteractionsStepStart(out, st, stepType, part)
}

//goland:noinspection DuplicatedCode
func appendAntigravityPartToInteractionsStream(
	out [][]byte,
	st *antigravityToInteractionsStreamState,
	part gjson.Result,
) [][]byte {
	fc := translatorcommon.GeminiFunctionCall(part)
	if st.ActiveStepType == "function_call" && !fc.IsObject() {
		if translatorcommon.GeminiInteractionsThoughtSignature(part) != "" && len(part.Map()) == 1 {
			return appendAntigravityThoughtSignature(out, st, part)
		}
		st.Err = errors.New("antigravity interactions: changed steps with incomplete tool arguments")
		return out
	}
	if text := part.Get("text"); text.Str != "" && !fc.IsObject() {
		if part.Get("thought").Bool() {
			out = ensureAntigravityInteractionsStep(out, st, "thought", gjson.Result{})
			delta := []byte(
				(`{"index":0,"delta":{"content":{"text":"","type":"text"},"type":` +
					`"thought_summary"},"event_type":` +
					`"step.delta"}`),
			)
			delta, _ = sjson.SetBytes(delta, "index", st.ActiveStepIndex)
			delta, _ = sjson.SetBytes(delta, "delta.content.text", text.String())
			out = append(out, translatorcommon.SSEEventData("step.delta", delta))
			return appendAntigravityThoughtSignature(out, st, part)
		}
		out = ensureAntigravityInteractionsStep(out, st, "model_output", gjson.Result{})
		delta := []byte(`{"index":0,"delta":{"text":"","type":"text"},"event_type":"step.delta"}`)
		delta, _ = sjson.SetBytes(delta, "index", st.ActiveStepIndex)
		delta, _ = sjson.SetBytes(delta, "delta.text", text.String())
		out = append(out, translatorcommon.SSEEventData("step.delta", delta))
		return appendAntigravityThoughtSignature(out, st, part)
	}
	if fc.IsObject() {
		return appendAntigravityInteractionsToolCall(out, st, part, fc)
	}
	if fr := translatorcommon.GeminiFunctionResponse(part); fr.IsObject() {
		out = ensureAntigravityInteractionsStep(out, st, "function_result", fr)
		delta := []byte(
			`{"index":0,"delta":{"type":"function_result","name":"","result":{}},"event_type":"step.delta"}`,
		)
		delta, _ = sjson.SetBytes(delta, "index", st.ActiveStepIndex)
		delta, _ = sjson.SetBytes(delta, "delta.name", fr.Get("name").String())
		if response := fr.Get("response"); response.Exists() {
			delta, _ = sjson.SetRawBytes(delta, "delta.result", []byte(response.Raw))
		}
		out = append(out, translatorcommon.SSEEventData("step.delta", delta))
		return appendAntigravityInteractionsStepStop(out, st)
	}
	if !part.Get("thought").Bool() {
		if item := antigravityInteractionsMediaItem(part); len(item) > 0 {
			out = ensureAntigravityInteractionsStep(out, st, "model_output", gjson.Result{})
			delta := []byte(`{"index":0,"delta":{},"event_type":"step.delta"}`)
			delta, _ = sjson.SetBytes(delta, "index", st.ActiveStepIndex)
			delta, _ = sjson.SetRawBytes(delta, "delta", item)
			out = append(out, translatorcommon.SSEEventData("step.delta", delta))
		}
	}
	return appendAntigravityThoughtSignature(out, st, part)
}

func appendAntigravityThoughtSignature(
	out [][]byte,
	st *antigravityToInteractionsStreamState,
	part gjson.Result,
) [][]byte {
	if signature := translatorcommon.GeminiInteractionsThoughtSignature(part); signature != "" {
		if st.ActiveStepType != "function_call" {
			out = ensureAntigravityInteractionsStep(out, st, "thought", gjson.Result{})
		}
		signatureDelta := []byte(
			`{"index":0,"delta":{"signature":"","type":"thought_signature"},"event_type":"step.delta"}`,
		)
		signatureDelta, _ = sjson.SetBytes(signatureDelta, "index", st.ActiveStepIndex)
		signatureDelta, _ = sjson.SetBytes(signatureDelta, "delta.signature", signature)
		return append(out, translatorcommon.SSEEventData("step.delta", signatureDelta))
	}
	return out
}

func antigravityPartToInteractionsStep(part gjson.Result) []byte {
	if step := translatorcommon.GeminiInteractionsToolStep(part); len(step) > 0 {
		return step
	}
	if text := part.Get("text"); text.Exists() {
		step := []byte(`{"type":"model_output","content":[]}`)
		if part.Get("thought").Bool() {
			step, _ = sjson.SetBytes(step, "type", "thought")
		}
		item := []byte(`{"type":"text","text":""}`)
		item, _ = sjson.SetBytes(item, "text", text.String())
		step, _ = sjson.SetRawBytes(step, "content.-1", item)
		if signature := translatorcommon.GeminiInteractionsThoughtSignature(part); signature != "" {
			step, _ = sjson.SetBytes(step, "signature", signature)
		}
		return step
	}
	var step []byte
	if item := antigravityInteractionsMediaItem(part); len(item) > 0 {
		step, _ = sjson.SetRawBytes([]byte(`{"type":"model_output","content":[]}`), "content.-1", item)
	}
	if signature := translatorcommon.GeminiInteractionsThoughtSignature(part); signature != "" {
		if len(step) == 0 {
			step = []byte(`{"type":"thought","content":[]}`)
		}
		step, _ = sjson.SetBytes(step, "signature", signature)
	}
	return step
}

func antigravityInteractionsMediaItem(part gjson.Result) []byte {
	inline := part.Get("inlineData")
	if !inline.IsObject() {
		inline = part.Get("inline_data")
	}
	mimeType := inline.Get("mimeType").Str
	if mimeType == "" {
		mimeType = inline.Get("mime_type").Str
	}
	data := inline.Get("data").Str
	if mimeType == "" || data == "" {
		return nil
	}
	contentType := "document"
	lower := strings.ToLower(mimeType)
	switch {
	case strings.HasPrefix(lower, "image/"):
		contentType = "image"
	case strings.HasPrefix(lower, "audio/"):
		contentType = "audio"
	case strings.HasPrefix(lower, "video/"):
		contentType = "video"
	}
	item := []byte(`{"type":"","mime_type":"","data":""}`)
	item, _ = sjson.SetBytes(item, "type", contentType)
	item, _ = sjson.SetBytes(item, "mime_type", mimeType)
	item, _ = sjson.SetBytes(item, "data", data)
	return item
}

func hasAntigravityStreamUsage(root gjson.Result) bool {
	usage := antigravityUsageNode(root)
	if !usage.Exists() {
		return false
	}
	for _, path := range []string{
		"promptTokenCount",
		"candidatesTokenCount",
		"totalTokenCount",
		"thoughtsTokenCount",
		"cachedContentTokenCount",
		"prompt_token_count",
		"candidates_token_count",
		"total_token_count",
		"thoughts_token_count",
		"cached_content_token_count",
	} {
		if usage.Get(path).Exists() {
			return true
		}
	}
	return false
}

func setInteractionsUsageFromAntigravity(out []byte, path string, root gjson.Result) []byte {
	usage := antigravityUsageNode(root)
	if !usage.Exists() {
		return out
	}
	out, _ = sjson.SetBytes(
		out, path+".input_tokens", firstAntigravityUsageInt(usage, "promptTokenCount", "prompt_token_count"),
	)
	out, _ = sjson.SetBytes(
		out,
		path+".output_tokens",
		firstAntigravityUsageInt(usage, "candidatesTokenCount", "candidates_token_count"),
	)
	if antigravityUsagePathExists(usage, "thoughtsTokenCount", "thoughts_token_count") {
		out, _ = sjson.SetBytes(
			out, path+".reasoning_tokens",
			firstAntigravityUsageInt(usage, "thoughtsTokenCount", "thoughts_token_count"),
		)
	}
	out, _ = sjson.SetBytes(
		out, path+".total_tokens", firstAntigravityUsageInt(usage, "totalTokenCount", "total_token_count"),
	)
	if antigravityUsagePathExists(usage, "cachedContentTokenCount", "cached_content_token_count") {
		out, _ = sjson.SetBytes(
			out, path+".cached_tokens",
			firstAntigravityUsageInt(usage, "cachedContentTokenCount", "cached_content_token_count"),
		)
	}
	return out
}

func setInteractionsStreamUsageFromAntigravity(out []byte, path string, root gjson.Result) []byte {
	usage := antigravityUsageNode(root)
	if !usage.Exists() {
		return out
	}
	inputTokens := firstAntigravityUsageInt(usage, "promptTokenCount", "prompt_token_count")
	outputTokens := firstAntigravityUsageInt(usage, "candidatesTokenCount", "candidates_token_count")
	totalTokens := firstAntigravityUsageInt(usage, "totalTokenCount", "total_token_count")
	thoughtTokens := firstAntigravityUsageInt(usage, "thoughtsTokenCount", "thoughts_token_count")
	cachedTokens := firstAntigravityUsageInt(usage, "cachedContentTokenCount", "cached_content_token_count")
	return translatorcommon.SetInteractionsStreamUsage(
		out, path, inputTokens, outputTokens, totalTokens, cachedTokens, thoughtTokens,
	)
}

func antigravityUsageNode(root gjson.Result) gjson.Result {
	for _, key := range []string{"usageMetadata", "usage_metadata", "cpaUsageMetadata", "cpa_usage_metadata"} {
		if usage := root.Get(key); usage.IsObject() {
			return usage
		}
	}
	return gjson.Result{}
}

func firstAntigravityUsageInt(usage gjson.Result, paths ...string) int64 {
	for _, path := range paths {
		if value, ok := util.GJSONInt64(usage.Get(path)); ok {
			return value
		}
	}
	return 0
}

func antigravityUsagePathExists(usage gjson.Result, paths ...string) bool {
	for _, path := range paths {
		if usage.Get(path).Exists() {
			return true
		}
	}
	return false
}

func claimAntigravityInteractionsToolID(id string, seen *map[string]struct{}) string {
	if _, used := (*seen)[id]; used || id == "" {
		id = translatorcommon.ResponseID("", "call_")
	}
	if *seen == nil {
		*seen = make(map[string]struct{})
	}
	(*seen)[strings.Clone(id)] = struct{}{}
	return id
}

func antigravityInteractionsArgs(args gjson.Result) string {
	raw := strings.TrimSpace(args.String())
	if gjson.Valid(raw) && gjson.Parse(raw).IsObject() {
		return raw
	}
	return "{}"
}

func appendAntigravityInteractionsToolCall(
	out [][]byte,
	st *antigravityToInteractionsStreamState,
	part, call gjson.Result,
) [][]byte {
	continuing := st.ActiveStepType == "function_call"
	name := call.Get("name").Str
	if !continuing && strings.TrimSpace(name) == "" {
		return appendAntigravityThoughtSignature(out, st, part)
	}
	flag := translatorcommon.GeminiField(call, gjson.Result.IsBool, "willContinue", "will_continue")
	if !flag.Exists() {
		flag = call.Get("willContinue")
		if !flag.Exists() {
			flag = call.Get("will_continue")
		}
	}
	argsNode := call.Get("args")
	partial := translatorcommon.GeminiField(call, gjson.Result.IsArray, "partialArgs", "partial_args")
	if !partial.Exists() {
		partial = call.Get("partialArgs")
		if !partial.Exists() {
			partial = call.Get("partial_args")
		}
	}
	if st.NativeTool || (partial.Exists() && (!partial.IsArray() || len(partial.Array()) > 0)) ||
		(flag.Exists() && !argsNode.Exists() && st.ActiveStepType != "function_call") {
		return appendAntigravityInteractionsNativeToolCall(out, st, part, call)
	}
	if flag.Exists() && !flag.IsBool() {
		st.Err = errors.New("antigravity interactions: tool continuation flag must be boolean")
		return out
	}
	if continuing {
		id := translatorcommon.GeminiToolCallID(call)
		if (id != "" && id != st.ActiveToolID) || (name != "" && (id == "" || name != st.ActiveToolName)) {
			st.Err = errors.New("antigravity interactions: tool fragments have conflicting identities")
			return out
		}
	} else {
		out = ensureAntigravityInteractionsStep(out, st, "function_call", call)
	}
	out = appendAntigravityThoughtSignature(out, st, part)
	args := antigravityInteractionsArgs(argsNode)
	members := strings.TrimSpace(args[1 : len(args)-1])
	var deltaArgs string
	if !continuing {
		deltaArgs = "{"
	} else if members != "" && st.ToolHasMembers {
		deltaArgs = ","
	}
	st.ToolHasMembers = st.ToolHasMembers || members != ""
	deltaArgs += members
	if !flag.Bool() {
		deltaArgs += "}"
	}
	out = appendAntigravityInteractionsArgumentDelta(out, st, deltaArgs)
	if flag.Bool() {
		return out
	}
	return appendAntigravityInteractionsStepStop(out, st)
}

func appendAntigravityInteractionsNativeToolCall(
	out [][]byte,
	st *antigravityToInteractionsStreamState,
	part, wire gjson.Result,
) [][]byte {
	if st.ActiveStepType == "function_call" && !st.NativeTool {
		st.Err = errors.New("antigravity interactions: changed argument formats within a tool step")
		return out
	}
	call, started, delta, handled, err := st.NativeArgs.Push(0, part)
	if err != nil {
		st.Err = err
		return out
	}
	if !handled || call == nil || started == st.NativeTool {
		st.Err = errors.New("antigravity interactions: tool fragments do not belong to one active step")
		return out
	}
	if started {
		out = ensureAntigravityInteractionsStep(out, st, "function_call", wire)
	}
	st.NativeTool = !call.Complete
	out = appendAntigravityThoughtSignature(out, st, part)
	out = appendAntigravityInteractionsArgumentDelta(out, st, delta)
	if call.Complete {
		return appendAntigravityInteractionsStepStop(out, st)
	}
	return out
}

func appendAntigravityInteractionsArgumentDelta(
	out [][]byte,
	st *antigravityToInteractionsStreamState,
	arguments string,
) [][]byte {
	if arguments == "" {
		return out
	}
	delta := []byte(`{"index":0,"delta":{"arguments":"","type":"arguments_delta"},"event_type":"step.delta"}`)
	delta, _ = sjson.SetBytes(delta, "index", st.ActiveStepIndex)
	delta, _ = sjson.SetBytes(delta, "delta.arguments", arguments)
	return append(out, translatorcommon.SSEEventData("step.delta", delta))
}
