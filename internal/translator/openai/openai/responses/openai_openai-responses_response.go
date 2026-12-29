package responses

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type oaiToResponsesStateReasoning struct {
	ReasoningID   string
	ReasoningData string
	OutputIndex   int
}
type chatResponsesMessageKey struct {
	choice, segment int
}

func (key chatResponsesMessageKey) id(responseID string) string {
	if key.segment == 0 {
		return fmt.Sprintf("msg_%s_%d", responseID, key.choice)
	}
	return fmt.Sprintf("msg_%s_%d_%d", responseID, key.choice, key.segment)
}

type chatResponsesToolKey struct {
	choice, index int
}

type chatResponsesToolCall struct {
	chatResponsesToolKey
	outputIndex, sent          int
	id, name                   string
	args                       strings.Builder
	added, custom, barePending bool
	done                       []byte
}

type oaiToResponsesState struct {
	Seq             int
	ResponseID      string
	Created         int64
	ReasoningID     string
	ReasoningIndex  int
	ReasoningChoice int
	MsgSegment      map[int]int
	// aggregation buffers for response.output
	// Per-output message text buffers by index
	MsgTextBuf   map[chatResponsesMessageKey]*strings.Builder
	ReasoningBuf strings.Builder
	Reasonings   []oaiToResponsesStateReasoning
	MsgOutputIx  map[chatResponsesMessageKey]int
	MsgPhase     map[chatResponsesMessageKey]string
	NextOutputIx int
	// message item state per output index
	MsgItemAdded    map[chatResponsesMessageKey]bool // whether response.output_item.added emitted for message
	MsgContentAdded map[chatResponsesMessageKey]bool // whether response.content_part.added emitted for message
	MsgItemDone     map[chatResponsesMessageKey][]byte
	// function item state
	Calls                 map[chatResponsesToolKey]*chatResponsesToolCall
	FuncIdentityConflicts map[*chatResponsesToolCall]string
	ToolIdentity          *translatorcommon.ResponsesToolIdentity
	ToolNames             map[string]string
	LocalShell            responsesLocalShell
	ToolSearchName        string
	ChoiceFinish          map[int]string
	FinishReason          string
	err                   error
	// usage aggregation
	PromptTokens     int64
	CachedTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	ReasoningTokens  int64
	UsageSeen        bool
	Started          bool
	CompletedEmitted bool
}

// responseIDCounter provides a process-wide unique counter for synthesized response identifiers.
var responseIDCounter atomic.Uint64

func emitRespEvent(event string, payload []byte) []byte {
	return translatorcommon.SSEEventData(event, payload)
}

func pickRequestJSON(originalRequestRawJSON, requestRawJSON []byte) []byte {
	if len(originalRequestRawJSON) > 0 && gjson.ValidBytes(originalRequestRawJSON) {
		return originalRequestRawJSON
	}
	if len(requestRawJSON) > 0 && gjson.ValidBytes(requestRawJSON) {
		return requestRawJSON
	}
	return nil
}

func incompleteByFinishReason(reason string) ([]byte, bool) {
	switch reason {
	case "length", "max_tokens":
		return []byte(`{"reason":"max_output_tokens"}`), true
	case "content_filter":
		return []byte(`{"reason":"content_filter"}`), true
	default:
		return nil, false
	}
}

func (key chatResponsesToolKey) callID(responseID, supplied string) string {
	if supplied != "" {
		return supplied
	}
	return fmt.Sprintf("call_%s_%d_%d", responseID, key.choice, key.index)
}

func isChatPatch(identity *translatorcommon.ResponsesToolIdentity, name string) bool {
	decl, err := identity.ResolveDeclaration(name, "")
	return err == nil && decl.Kind == translatorcommon.ResponsesCustomTool && decl.Name == "apply_patch"
}

func bareChatPatch(args string) bool {
	return strings.HasPrefix(strings.TrimLeft(args, " \t\r\n"), "*")
}

func validBareChatPrefix(args string) bool {
	const marker = "*** Begin Patch"
	prefix := strings.TrimLeft(args, " \t\r\n")
	if len(prefix) <= len(marker) {
		return strings.HasPrefix(marker, prefix)
	}
	return strings.HasPrefix(prefix, marker+"\n") || strings.HasPrefix(prefix, marker+"\r")
}

func wrapBareChatPatch(args string) string {
	return translatorcommon.WrapResponsesCustomToolInput(gjson.Result{Type: gjson.String, Str: strings.TrimSpace(args)})
}

func (st *oaiToResponsesState) ResponseTranslationError() error { return st.err }

// CanAcceptResponseDone lets the translator validate delayed tool arguments only on a real [DONE].
func (st *oaiToResponsesState) CanAcceptResponseDone() bool {
	if st == nil || st.CompletedEmitted || st.FinishReason == "" || len(st.Calls) == 0 ||
		st.ReasoningID != "" || len(st.MsgItemDone) != len(st.MsgItemAdded) {
		return false
	}
	for _, call := range st.Calls {
		if st.ChoiceFinish[call.choice] == "" {
			return false
		}
	}
	return true
}

func buildResponsesCompletedEvent(st *oaiToResponsesState, requestRawJSON []byte, nextSeq func() int) []byte {
	eventType := "response.completed"
	status := "completed"
	incompleteDetails, isIncomplete := incompleteByFinishReason(st.FinishReason)
	if isIncomplete {
		eventType = "response.incomplete"
		status = "incomplete"
	}

	completed := []byte((`{"type":"","sequence_number":0,"response":{"id":"","object":"response"` +
		`,"created_at":0,"status":"","background":false,"error":null}}`))
	completed, _ = sjson.SetBytes(completed, "type", eventType)
	completed, _ = sjson.SetBytes(completed, "sequence_number", nextSeq())
	completed, _ = sjson.SetBytes(completed, "response.id", st.ResponseID)
	completed, _ = sjson.SetBytes(completed, "response.created_at", st.Created)
	completed, _ = sjson.SetBytes(completed, "response.status", status)
	if len(incompleteDetails) > 0 {
		completed, _ = sjson.SetRawBytes(completed, "response.incomplete_details", incompleteDetails)
	}
	// Inject original request fields into the completed response.
	if requestRawJSON != nil {
		completed = translatorcommon.EchoRequestFields(
			completed, gjson.ParseBytes(requestRawJSON), "response.",
		)
	}

	// Reuse the items actually announced to the client, including their original status and arguments.
	items := make([][]byte, st.NextOutputIx)
	for _, r := range st.Reasonings {
		item := []byte(`{"id":"","type":"reasoning","summary":[{"type":"summary_text","text":""}]}`)
		item, _ = sjson.SetBytes(item, "id", r.ReasoningID)
		item, _ = sjson.SetBytes(item, "summary.0.text", r.ReasoningData)
		items[r.OutputIndex] = item
	}
	for key, item := range st.MsgItemDone {
		items[st.MsgOutputIx[key]] = item
	}
	for _, call := range st.Calls {
		items[call.outputIndex] = call.done
	}
	if len(items) > 0 {
		completed, _ = sjson.SetRawBytes(completed, "response.output", translatorcommon.JoinRawArray(items))
	}
	if st.UsageSeen {
		completed, _ = sjson.SetBytes(completed, "response.usage.input_tokens", st.PromptTokens)
		completed, _ = sjson.SetBytes(
			completed,
			"response.usage.input_tokens_details.cached_tokens",
			st.CachedTokens,
		)
		completed, _ = sjson.SetBytes(completed, "response.usage.output_tokens", st.CompletionTokens)
		completed, _ = sjson.SetBytes(
			completed, "response.usage.output_tokens_details.reasoning_tokens", st.ReasoningTokens,
		)
		total := st.TotalTokens
		if total == 0 {
			total = st.PromptTokens + st.CompletionTokens
		}
		completed, _ = sjson.SetBytes(completed, "response.usage.total_tokens", total)
	}
	return emitRespEvent(eventType, completed)
}

// convertOpenAIChatCompletionsResponseToOpenAIResponses converts OpenAI Chat Completions streaming chunks
// to OpenAI Responses SSE events (response.*).
func convertOpenAIChatCompletionsResponseToOpenAIResponses(
	ctx context.Context,
	modelName string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
) [][]byte {
	param = translatorcommon.StreamState(param)
	if *param == nil {
		*param = &oaiToResponsesState{}
	}
	st := (*param).(*oaiToResponsesState)
	requestForNamespace := pickRequestJSON(originalRequestRawJSON, requestRawJSON)
	if st.ToolIdentity == nil {
		st.ToolIdentity = translatorcommon.NewResponsesToolIdentityWithClientSearch(requestForNamespace)
		toolNames := responsesChatToolNameMap(st.ToolIdentity, requestForNamespace)
		st.ToolNames = util.ReverseToolNameMap(toolNames)
		root := gjson.ParseBytes(requestForNamespace)
		st.LocalShell = newResponsesLocalShell(root, st.ToolIdentity, toolNames)
		st.ToolSearchName = newResponsesChatToolSearch(
			st.ToolIdentity, toolNames, root.Get("input").Array(),
		).wireName(requestRawJSON)
	}
	if st.CompletedEmitted {
		return [][]byte{}
	}

	if bytes.HasPrefix(rawJSON, []byte("data:")) {
		rawJSON = bytes.TrimSpace(rawJSON[5:])
	}

	rawJSON = bytes.TrimSpace(rawJSON)
	if len(rawJSON) == 0 {
		return [][]byte{}
	}
	isDone := bytes.Equal(rawJSON, []byte("[DONE]"))
	if isDone && (!st.Started || st.CompletedEmitted) {
		return [][]byte{}
	}

	root := gjson.ParseBytes(rawJSON)
	if !isDone {
		obj := root.Get("object")
		if obj.Exists() && obj.String() != "" && obj.String() != "chat.completion.chunk" {
			return [][]byte{}
		}
		if !root.Get("choices").Exists() || !root.Get("choices").IsArray() {
			return [][]byte{}
		}
	}

	nextSeq := func() int { st.Seq++; return st.Seq }
	allocOutputIndex := func() int {
		ix := st.NextOutputIx
		st.NextOutputIx++
		return ix
	}
	var out [][]byte
	failTool := func(err error) {
		st.err = err
		st.CompletedEmitted = true
		out = append(out, responsesToolFailureEvent(st.ResponseID, nextSeq(), err))
	}
	emitToolItem := func(call *chatResponsesToolCall, force bool) {
		if call.added {
			return
		}
		callID := call.id
		name := util.RestoreSanitizedToolName(st.ToolNames, call.name)
		if !force && (callID == "" || name == "") {
			return
		}
		if name == "" {
			if customToolName, ok := st.ToolIdentity.SingleCustomName(); ok {
				name = customToolName
				call.name = customToolName
			}
		}
		if callID == "" {
			callID = call.callID(st.ResponseID, call.id)
			call.id = callID
		}

		outputIndex := call.outputIndex
		// The SDK patch bridge consumes function arguments and restores the declared custom tool.
		call.custom = st.ToolIdentity.IsCustom(name) && !isChatPatch(st.ToolIdentity, name)
		if st.LocalShell.matches(name) || st.isToolSearch(call.name) {
			var item []byte
			if st.isToolSearch(call.name) {
				item = responsesToolSearchCall(callID, "", "in_progress")
			} else {
				item = shellCallPlaceholder(callID)
			}
			o := []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{}}`)
			o, _ = sjson.SetBytes(o, "sequence_number", nextSeq())
			o, _ = sjson.SetBytes(o, "output_index", outputIndex)
			o, _ = sjson.SetRawBytes(o, "item", item)
			out = append(out, emitRespEvent("response.output_item.added", o))
		} else if call.custom {
			o := []byte((`{"type":"response.output_item.added","sequence_number":0,"output_index` +
				`":0,"item":{"id":"","type":"custom_tool_call","status":"in_progress","` +
				`input":"","call_id":"","name":""}}`))
			o, _ = sjson.SetBytes(o, "sequence_number", nextSeq())
			o, _ = sjson.SetBytes(o, "output_index", outputIndex)
			o, _ = sjson.SetBytes(o, "item.id", fmt.Sprintf("ctc_%s", callID))
			o, _ = sjson.SetBytes(o, "item.call_id", callID)
			o = st.ToolIdentity.SetToolCallIdentity(o, name, "item")
			out = append(out, emitRespEvent("response.output_item.added", o))
		} else {
			o := []byte((`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"` +
				`id":"","type":"function_call","status":"in_progress","arguments":"","call_id":"","name":""}}`))
			o, _ = sjson.SetBytes(o, "sequence_number", nextSeq())
			o, _ = sjson.SetBytes(o, "output_index", outputIndex)
			o, _ = sjson.SetBytes(o, "item.id", fmt.Sprintf("fc_%s", callID))
			o, _ = sjson.SetBytes(o, "item.call_id", callID)
			o = st.ToolIdentity.SetToolCallIdentity(o, name, "item")
			out = append(out, emitRespEvent("response.output_item.added", o))
		}
		call.added = true
	}
	emitPendingFunctionArgs := func(call *chatResponsesToolCall, final bool) {
		if !call.added || call.done != nil || st.LocalShell.matches(call.name) || st.isToolSearch(call.name) {
			return
		}
		args := call.args.String()
		if !call.custom && bareChatPatch(args) {
			return
		}
		if call.custom {
			input, ok := translatorcommon.ParseResponsesCustomToolInput(args)
			if !ok {
				if !final {
					return
				}
				input = translatorcommon.UnwrapResponsesCustomToolInput(args)
			}
			sent := call.sent
			if sent < 0 || sent > len(input) {
				sent = 0
			}
			if sent == len(input) {
				return
			}
			delta := []byte(
				(`{"type":"response.custom_tool_call_input.delta","sequence_number":0,` +
					`"item_id":"","output_index":0,"delta":` +
					`""}`),
			)
			delta, _ = sjson.SetBytes(delta, "sequence_number", nextSeq())
			delta, _ = sjson.SetBytes(delta, "item_id", fmt.Sprintf("ctc_%s", call.id))
			delta, _ = sjson.SetBytes(delta, "output_index", call.outputIndex)
			delta, _ = sjson.SetBytes(delta, "delta", input[sent:])
			out = append(out, emitRespEvent("response.custom_tool_call_input.delta", delta))
			call.sent = len(input)
			return
		}
		if len(args) <= call.sent {
			return
		}
		deltaText := args[call.sent:]
		ad := []byte(
			(`{"type":"response.function_call_arguments.delta","sequence_number":0,` +
				`"item_id":"","output_index":0,"delta":` +
				`""}`),
		)
		ad, _ = sjson.SetBytes(ad, "sequence_number", nextSeq())
		ad, _ = sjson.SetBytes(ad, "item_id", fmt.Sprintf("fc_%s", call.id))
		ad, _ = sjson.SetBytes(ad, "output_index", call.outputIndex)
		ad, _ = translatorcommon.SetStringWithoutHTMLEscape(ad, "delta", deltaText)
		out = append(out, emitRespEvent("response.function_call_arguments.delta", ad))
		call.sent = len(args)
	}

	if !st.Started {
		st.ResponseID = root.Get("id").String()
		st.Created = root.Get("created").Int()
		// reset aggregation state for a new streaming response
		st.MsgTextBuf = make(map[chatResponsesMessageKey]*strings.Builder)
		st.ReasoningBuf.Reset()
		st.ReasoningID = ""
		st.ReasoningIndex = 0
		st.Calls = make(map[chatResponsesToolKey]*chatResponsesToolCall)
		st.ChoiceFinish = make(map[int]string)
		st.MsgPhase = make(map[chatResponsesMessageKey]string)
		st.MsgOutputIx = make(map[chatResponsesMessageKey]int)
		st.NextOutputIx = 0
		st.MsgItemAdded = make(map[chatResponsesMessageKey]bool)
		st.MsgContentAdded = make(map[chatResponsesMessageKey]bool)
		st.MsgItemDone = make(map[chatResponsesMessageKey][]byte)
		st.MsgSegment = make(map[int]int)
		st.FuncIdentityConflicts = nil
		st.PromptTokens = 0
		st.CachedTokens = 0
		st.CompletionTokens = 0
		st.TotalTokens = 0
		st.ReasoningTokens = 0
		st.FinishReason = ""
		st.UsageSeen = false
		st.CompletedEmitted = false
		// response.created
		created := []byte((`{"type":"response.created","sequence_number":0,"response":{"id":"","object":"` +
			`response","created_at":0,"status":"in_progress","background":false,"error":null,"output":[]}}`))
		created, _ = sjson.SetBytes(created, "sequence_number", nextSeq())
		created, _ = sjson.SetBytes(created, "response.id", st.ResponseID)
		created, _ = sjson.SetBytes(created, "response.created_at", st.Created)
		requestModelName := translatorcommon.RequestModelName(originalRequestRawJSON, requestRawJSON)
		if requestModelName == "" {
			requestModelName = modelName
		}
		if requestModelName != "" {
			created, _ = sjson.SetBytes(created, "response.model", requestModelName)
		}
		out = append(out, emitRespEvent("response.created", created))

		inprog := []byte((`{"type":"response.in_progress","sequence_number":0,"response":{"id":""` +
			`,"object":"response","created_at":0,"status":"in_progress","output":[]` +
			`}}`))
		inprog, _ = sjson.SetBytes(inprog, "sequence_number", nextSeq())
		inprog, _ = sjson.SetBytes(inprog, "response.id", st.ResponseID)
		inprog, _ = sjson.SetBytes(inprog, "response.created_at", st.Created)
		if requestModelName != "" {
			inprog, _ = sjson.SetBytes(inprog, "response.model", requestModelName)
		}
		out = append(out, emitRespEvent("response.in_progress", inprog))
		st.Started = true
	}

	if usage := root.Get("usage"); usage.Exists() {
		if v := usage.Get("prompt_tokens"); v.Exists() {
			st.PromptTokens = v.Int()
			st.UsageSeen = true
		}
		if v := usage.Get("prompt_tokens_details.cached_tokens"); v.Exists() {
			st.CachedTokens = v.Int()
			st.UsageSeen = true
		}
		if v := usage.Get("completion_tokens"); v.Exists() {
			st.CompletionTokens = v.Int()
			st.UsageSeen = true
		} else if v := usage.Get("output_tokens"); v.Exists() {
			st.CompletionTokens = v.Int()
			st.UsageSeen = true
		}
		if v := usage.Get("output_tokens_details.reasoning_tokens"); v.Exists() {
			st.ReasoningTokens = v.Int()
			st.UsageSeen = true
		} else if v := usage.Get("completion_tokens_details.reasoning_tokens"); v.Exists() {
			st.ReasoningTokens = v.Int()
			st.UsageSeen = true
		}
		if v := usage.Get("total_tokens"); v.Exists() {
			st.TotalTokens = v.Int()
			st.UsageSeen = true
		}
	}

	stopReasoning := func(text string) {
		// Emit reasoning done events
		textDone := []byte((`{"type":"response.reasoning_summary_text.done","sequence_number":0,"it` +
			`em_id":"","output_index":0,"summary_index":0,"text":""}`))
		textDone, _ = sjson.SetBytes(textDone, "sequence_number", nextSeq())
		textDone, _ = sjson.SetBytes(textDone, "item_id", st.ReasoningID)
		textDone, _ = sjson.SetBytes(textDone, "output_index", st.ReasoningIndex)
		textDone, _ = sjson.SetBytes(textDone, "text", text)
		out = append(out, emitRespEvent("response.reasoning_summary_text.done", textDone))
		partDone := []byte((`{"type":"response.reasoning_summary_part.done","sequence_number":0,"it` +
			`em_id":"","output_index":0,"summary_index":0,"part":{"type":"summary_t` +
			`ext","text":""}}`))
		partDone, _ = sjson.SetBytes(partDone, "sequence_number", nextSeq())
		partDone, _ = sjson.SetBytes(partDone, "item_id", st.ReasoningID)
		partDone, _ = sjson.SetBytes(partDone, "output_index", st.ReasoningIndex)
		partDone, _ = sjson.SetBytes(partDone, "part.text", text)
		out = append(out, emitRespEvent("response.reasoning_summary_part.done", partDone))
		outputItemDone := []byte((`{"type":"response.output_item.done","item":{"id":"","type":"reasoning"` +
			`,"encrypted_content":"","summary":[{"type":"summary_text","text":""}]}` +
			`,"output_index":0,"sequence_number":0}`))
		outputItemDone, _ = sjson.SetBytes(outputItemDone, "sequence_number", nextSeq())
		outputItemDone, _ = sjson.SetBytes(outputItemDone, "item.id", st.ReasoningID)
		outputItemDone, _ = sjson.SetBytes(outputItemDone, "output_index", st.ReasoningIndex)
		outputItemDone, _ = sjson.SetBytes(outputItemDone, "item.summary.0.text", text)
		out = append(out, emitRespEvent("response.output_item.done", outputItemDone))

		st.Reasonings = append(
			st.Reasonings, oaiToResponsesStateReasoning{
				ReasoningID: st.ReasoningID, ReasoningData: text, OutputIndex: st.ReasoningIndex,
			},
		)
		st.ReasoningID = ""
	}

	emitMessageItemDone := func(idx chatResponsesMessageKey) {
		if !st.MsgItemAdded[idx] || st.MsgItemDone[idx] != nil {
			return
		}
		msgOutputIndex := st.MsgOutputIx[idx]
		fullText := ""
		if b := st.MsgTextBuf[idx]; b != nil {
			fullText = b.String()
		}
		done := []byte((`{"type":"response.output_text.done","sequence_number":0,"item_id":"","` +
			`output_index":0,"content_index":0,"text":"","logprobs":[]}`))
		done, _ = sjson.SetBytes(done, "sequence_number", nextSeq())
		done, _ = sjson.SetBytes(done, "item_id", idx.id(st.ResponseID))
		done, _ = sjson.SetBytes(done, "output_index", msgOutputIndex)
		done, _ = sjson.SetBytes(done, "content_index", 0)
		done, _ = sjson.SetBytes(done, "text", fullText)
		out = append(out, emitRespEvent("response.output_text.done", done))

		partDone := []byte((`{"type":"response.content_part.done","sequence_number":0,"item_id":"","` +
			`output_index":0,"content_index":0,"part":{"type":"output_text","annotations":[],"logprobs":[],"` +
			`text":""}}`))
		partDone, _ = sjson.SetBytes(partDone, "sequence_number", nextSeq())
		partDone, _ = sjson.SetBytes(partDone, "item_id", idx.id(st.ResponseID))
		partDone, _ = sjson.SetBytes(partDone, "output_index", msgOutputIndex)
		partDone, _ = sjson.SetBytes(partDone, "content_index", 0)
		partDone, _ = sjson.SetBytes(partDone, "part.text", fullText)
		out = append(out, emitRespEvent("response.content_part.done", partDone))

		msgStatus := "completed"
		if _, isIncomplete := incompleteByFinishReason(st.ChoiceFinish[idx.choice]); isIncomplete {
			msgStatus = "incomplete"
		}
		itemDone := []byte((`{"type":"response.output_item.done","sequence_number":0,"output_index"` +
			`:0,"item":{"id":"","type":"message","status":"completed","content":[{"` +
			`type":"output_text","annotations":[],"logprobs":[],"text":""}],"role":` +
			`"assistant"}}`))
		itemDone, _ = sjson.SetBytes(itemDone, "sequence_number", nextSeq())
		itemDone, _ = sjson.SetBytes(itemDone, "output_index", msgOutputIndex)
		itemDone, _ = sjson.SetBytes(itemDone, "item.id", idx.id(st.ResponseID))
		itemDone, _ = sjson.SetBytes(itemDone, "item.status", msgStatus)
		itemDone, _ = sjson.SetBytes(itemDone, "item.content.0.text", fullText)
		if phase := st.MsgPhase[idx]; phase != "" {
			itemDone, _ = sjson.SetBytes(itemDone, "item.phase", phase)
		}
		out = append(out, emitRespEvent("response.output_item.done", itemDone))
		st.MsgItemDone[idx] = []byte(gjson.GetBytes(itemDone, "item").Raw)
		delete(st.MsgTextBuf, idx)
	}

	finalizeOpenItems := func(choice int) {
		if len(st.MsgItemAdded) > 0 {
			indices := make([]chatResponsesMessageKey, 0, len(st.MsgItemAdded))
			for idx := range st.MsgItemAdded {
				if isDone || idx.choice == choice {
					indices = append(indices, idx)
				}
			}
			sort.Slice(
				indices,
				func(i, j int) bool { return st.MsgOutputIx[indices[i]] < st.MsgOutputIx[indices[j]] },
			)
			for _, idx := range indices {
				emitMessageItemDone(idx)
			}
		}

		if st.ReasoningID != "" && (isDone || choice == st.ReasoningChoice) {
			stopReasoning(st.ReasoningBuf.String())
			st.ReasoningBuf.Reset()
		}

		var pending []*chatResponsesToolCall
		var counts map[string]int
		for _, call := range st.Calls {
			if call.done == nil && (isDone || call.choice == choice) {
				pending = append(pending, call)
			}
		}
		sort.Slice(pending, func(i, j int) bool { return pending[i].outputIndex < pending[j].outputIndex })
		for _, call := range pending {
			reason := st.ChoiceFinish[call.choice]
			_, isIncomplete := incompleteByFinishReason(reason)
			explicit := reason == "tool_calls" || reason == "stop"
			args := call.args.String()
			name := util.RestoreSanitizedToolName(st.ToolNames, call.name)
			if bareChatPatch(args) && (name == "" || isChatPatch(st.ToolIdentity, name)) {
				if !explicit || name == "" || (ctx != nil && ctx.Err() != nil) {
					failTool(fmt.Errorf("invalid or incomplete bare apply_patch"))
					return
				}
				if !isDone {
					call.barePending = true
					continue
				}
				if counts == nil {
					counts = make(map[string]int, len(st.Calls))
					for key, other := range st.Calls {
						counts[key.callID(st.ResponseID, other.id)]++
					}
				}
				if !call.barePending || counts[call.callID(st.ResponseID, call.id)] != 1 ||
					!translatorcommon.ValidBareResponsesPatch(args) {
					failTool(fmt.Errorf("ambiguous or unfinished bare apply_patch"))
					return
				}
				args = wrapBareChatPatch(args)
				call.args.Reset()
				call.args.WriteString(args)
				call.sent = 0
			}
			if !isIncomplete && (args != "" && !gjson.Valid(args) || args == "" && !explicit) {
				if !isDone {
					continue
				}
				if !st.isToolSearch(call.name) && !st.LocalShell.matches(name) && !st.ToolIdentity.IsCustom(name) {
					failTool(fmt.Errorf("invalid or incomplete function arguments"))
					return
				}
			}
			emitToolItem(call, true)
			emitPendingFunctionArgs(call, true)
			callID := call.id
			outputIndex := call.outputIndex
			toolStatus := "completed"
			if isIncomplete {
				toolStatus = "incomplete"
			} else if args == "" && explicit && !st.isToolSearch(call.name) {
				args = "{}"
			}
			if st.LocalShell.matches(call.name) || st.isToolSearch(call.name) {
				var item []byte
				if st.isToolSearch(call.name) {
					if _, conflict := st.FuncIdentityConflicts[call]; conflict {
						toolStatus = "incomplete"
					}
					item = responsesToolSearchCall(callID, args, toolStatus)
				} else {
					var err error
					item, err = shellCallItem(callID, args, toolStatus)
					if err != nil {
						failTool(err)
						return
					}
				}
				event := []byte(
					`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"item":{}}`,
				)
				event, _ = sjson.SetBytes(event, "sequence_number", nextSeq())
				event, _ = sjson.SetBytes(event, "output_index", outputIndex)
				event, _ = sjson.SetRawBytes(event, "item", item)
				out = append(out, emitRespEvent("response.output_item.done", event))
				call.done = item
				call.args.Reset()
				continue
			}
			if call.custom {
				input := translatorcommon.UnwrapResponsesCustomToolInput(args)
				inputDone := []byte(
					(`{"type":"response.custom_tool_call_input.done","sequence_number":0,` +
						`"item_id":"","output_index":0,"input":` +
						`""}`),
				)
				inputDone, _ = sjson.SetBytes(inputDone, "sequence_number", nextSeq())
				inputDone, _ = sjson.SetBytes(inputDone, "item_id", fmt.Sprintf("ctc_%s", callID))
				inputDone, _ = sjson.SetBytes(inputDone, "output_index", outputIndex)
				inputDone, _ = sjson.SetBytes(inputDone, "input", input)
				out = append(out, emitRespEvent("response.custom_tool_call_input.done", inputDone))

				itemDone := []byte((`{"type":"response.output_item.done","sequence_number":0,"output_index"` +
					`:0,"item":{"id":"","type":"custom_tool_call","status":"completed","inp` +
					`ut":"","call_id":"","name":""}}`))
				itemDone, _ = sjson.SetBytes(itemDone, "sequence_number", nextSeq())
				itemDone, _ = sjson.SetBytes(itemDone, "output_index", outputIndex)
				itemDone, _ = sjson.SetBytes(itemDone, "item.id", fmt.Sprintf("ctc_%s", callID))
				itemDone, _ = sjson.SetBytes(itemDone, "item.status", toolStatus)
				itemDone, _ = sjson.SetBytes(itemDone, "item.input", input)
				itemDone, _ = sjson.SetBytes(itemDone, "item.call_id", callID)
				itemDone = st.ToolIdentity.SetToolCallIdentity(
					itemDone, util.RestoreSanitizedToolName(st.ToolNames, call.name), "item",
				)
				out = append(out, emitRespEvent("response.output_item.done", itemDone))
				call.done = []byte(gjson.GetBytes(itemDone, "item").Raw)
				call.args.Reset()
				continue
			}
			fcDone := []byte(
				(`{"type":"response.function_call_arguments.done","sequence_number":0,` +
					`"item_id":"","output_index":0,"arguments":` +
					`""}`),
			)
			fcDone, _ = sjson.SetBytes(fcDone, "sequence_number", nextSeq())
			fcDone, _ = sjson.SetBytes(fcDone, "item_id", fmt.Sprintf("fc_%s", callID))
			fcDone, _ = sjson.SetBytes(fcDone, "output_index", outputIndex)
			fcDone, _ = translatorcommon.SetStringWithoutHTMLEscape(fcDone, "arguments", args)
			out = append(out, emitRespEvent("response.function_call_arguments.done", fcDone))

			itemDone := []byte((`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"` +
				`item":{"id":"","type":"function_call","status":"completed","arguments":"","call_id":"","` +
				`name":""}}`))
			itemDone, _ = sjson.SetBytes(itemDone, "sequence_number", nextSeq())
			itemDone, _ = sjson.SetBytes(itemDone, "output_index", outputIndex)
			itemDone, _ = sjson.SetBytes(itemDone, "item.id", fmt.Sprintf("fc_%s", callID))
			itemDone, _ = sjson.SetBytes(itemDone, "item.status", toolStatus)
			itemDone, _ = translatorcommon.SetStringWithoutHTMLEscape(itemDone, "item.arguments", args)
			itemDone, _ = sjson.SetBytes(itemDone, "item.call_id", callID)
			itemDone = st.ToolIdentity.SetToolCallIdentity(
				itemDone, util.RestoreSanitizedToolName(st.ToolNames, call.name), "item",
			)
			out = append(out, emitRespEvent("response.output_item.done", itemDone))
			call.done = []byte(gjson.GetBytes(itemDone, "item").Raw)
			call.args.Reset()
		}
	}

	if isDone {
		if st.FinishReason == "" && len(st.MsgItemAdded)+len(st.Calls) == 0 {
			return out
		}
		finalizeOpenItems(-1)
		if st.CompletedEmitted {
			return out
		}
		st.CompletedEmitted = true
		out = append(out, buildResponsesCompletedEvent(st, requestForNamespace, nextSeq))
		return out
	}

	// choices[].delta content / tool_calls / reasoning_content
	if choices := root.Get("choices"); choices.Exists() && choices.IsArray() {
		choices.ForEach(
			func(_, choice gjson.Result) bool {
				if st.CompletedEmitted {
					return false
				}
				idx := int(choice.Get("index").Int())
				delta := choice.Get("delta")
				if delta.Exists() {
					phase := delta.Get("phase").Str
					if phase != "" {
						key := chatResponsesMessageKey{idx, st.MsgSegment[idx]}
						if old := st.MsgPhase[key]; old != "" && old != phase {
							emitMessageItemDone(key)
						}
						if st.MsgItemDone[key] != nil {
							st.MsgSegment[idx]++
							key.segment = st.MsgSegment[idx]
						}
						st.MsgPhase[key] = phase
					}
					for _, segment := range chatResponseSegments(delta) {
						key := chatResponsesMessageKey{idx, st.MsgSegment[idx]}
						text := segment.text
						if segment.reasoning {
							emitMessageItemDone(key)
							if st.ReasoningID != "" && st.ReasoningChoice != idx {
								stopReasoning(st.ReasoningBuf.String())
								st.ReasoningBuf.Reset()
							}
							st.ReasoningChoice = idx
							// On first appearance, add reasoning item and part
							if st.ReasoningID == "" {
								st.ReasoningIndex = allocOutputIndex()
								st.ReasoningID = fmt.Sprintf("rs_%s_%d", st.ResponseID, st.ReasoningIndex)
								item := []byte(
									(`{"type":"response.output_item.added","sequence_number":0,"output_index` +
										`":0,"item":{"id":"","type":"reasoning","status":"in_progress","summary` +
										`":[]}}`),
								)
								item, _ = sjson.SetBytes(item, "sequence_number", nextSeq())
								item, _ = sjson.SetBytes(item, "output_index", st.ReasoningIndex)
								item, _ = sjson.SetBytes(item, "item.id", st.ReasoningID)
								out = append(out, emitRespEvent("response.output_item.added", item))
								part := []byte(
									(`{"type":"response.reasoning_summary_part.added","sequence_number":0,"i` +
										`tem_id":"","output_index":0,"summary_index":0,"part":{"type":"summary_` +
										`text","text":""}}`),
								)
								part, _ = sjson.SetBytes(part, "sequence_number", nextSeq())
								part, _ = sjson.SetBytes(part, "item_id", st.ReasoningID)
								part, _ = sjson.SetBytes(part, "output_index", st.ReasoningIndex)
								out = append(out, emitRespEvent("response.reasoning_summary_part.added", part))
							}
							// Append incremental text to reasoning buffer
							st.ReasoningBuf.WriteString(text)
							msg := []byte(
								(`{"type":"response.reasoning_summary_text.delta","sequence_number":0,"i` +
									`tem_id":"","output_index":0,"summary_index":0,"delta":""}`),
							)
							msg, _ = sjson.SetBytes(msg, "sequence_number", nextSeq())
							msg, _ = sjson.SetBytes(msg, "item_id", st.ReasoningID)
							msg, _ = sjson.SetBytes(msg, "output_index", st.ReasoningIndex)
							msg, _ = sjson.SetBytes(msg, "delta", text)
							out = append(out, emitRespEvent("response.reasoning_summary_text.delta", msg))
							continue
						}
						if st.MsgItemDone[key] != nil {
							st.MsgSegment[idx]++
							key.segment = st.MsgSegment[idx]
							if phase != "" {
								st.MsgPhase[key] = phase
							}
						}
						// Ensure the message item and its first content part are announced before any text deltas
						if st.ReasoningID != "" {
							stopReasoning(st.ReasoningBuf.String())
							st.ReasoningBuf.Reset()
						}
						if _, exists := st.MsgOutputIx[key]; !exists {
							st.MsgOutputIx[key] = allocOutputIndex()
						}
						msgOutputIndex := st.MsgOutputIx[key]
						if !st.MsgItemAdded[key] {
							item := []byte(
								(`{"type":"response.output_item.added","sequence_number":0,"output_index` +
									`":0,"item":{"id":"","type":"message","status":"in_progress","content":` +
									`[],"role":"assistant"}}`),
							)
							item, _ = sjson.SetBytes(item, "sequence_number", nextSeq())
							item, _ = sjson.SetBytes(item, "output_index", msgOutputIndex)
							item, _ = sjson.SetBytes(
								item,
								"item.id",
								key.id(st.ResponseID),
							)
							if phase := st.MsgPhase[key]; phase != "" {
								item, _ = sjson.SetBytes(item, "item.phase", phase)
							}
							out = append(out, emitRespEvent("response.output_item.added", item))
							st.MsgItemAdded[key] = true
						}
						if !st.MsgContentAdded[key] {
							part := []byte(
								(`{"type":"response.content_part.added","sequence_number":0,"item_id":"","` +
									`output_index":0,"content_index":0,"part":{"type":"output_text","` +
									`annotations":[],"logprobs":[],"text":""}}`),
							)
							part, _ = sjson.SetBytes(part, "sequence_number", nextSeq())
							part, _ = sjson.SetBytes(
								part,
								"item_id",
								key.id(st.ResponseID),
							)
							part, _ = sjson.SetBytes(part, "output_index", msgOutputIndex)
							part, _ = sjson.SetBytes(part, "content_index", 0)
							out = append(out, emitRespEvent("response.content_part.added", part))
							st.MsgContentAdded[key] = true
						}

						msg := []byte(
							(`{"type":"response.output_text.delta","sequence_number":0,"item_id":"",` +
								`"output_index":0,"content_index":0,"delta":"","logprobs":[]}`),
						)
						msg, _ = sjson.SetBytes(msg, "sequence_number", nextSeq())
						msg, _ = sjson.SetBytes(msg, "item_id", key.id(st.ResponseID))
						msg, _ = sjson.SetBytes(msg, "output_index", msgOutputIndex)
						msg, _ = sjson.SetBytes(msg, "content_index", 0)
						msg, _ = sjson.SetBytes(msg, "delta", text)
						out = append(out, emitRespEvent("response.output_text.delta", msg))
						// aggregate for response.output
						if st.MsgTextBuf[key] == nil {
							st.MsgTextBuf[key] = &strings.Builder{}
						}
						st.MsgTextBuf[key].WriteString(text)
					}

					// tool calls
					if tcs := delta.Get("tool_calls"); tcs.Exists() && tcs.IsArray() && len(tcs.Array()) > 0 {
						tcs.ForEach(
							func(_, tc gjson.Result) bool {
								key := chatResponsesToolKey{idx, int(tc.Get("index").Int())}
								call := st.Calls[key]
								if call == nil {
									call = &chatResponsesToolCall{
										chatResponsesToolKey: key,
										outputIndex:          allocOutputIndex(),
									}
									st.Calls[key] = call
								}
								if call.done != nil {
									return true
								}
								if st.ReasoningID != "" && st.ReasoningChoice == idx {
									stopReasoning(st.ReasoningBuf.String())
									st.ReasoningBuf.Reset()
								}
								emitMessageItemDone(chatResponsesMessageKey{idx, st.MsgSegment[idx]})
								newCallID := tc.Get("id").String()
								nameChunk := tc.Get("function.name").String()
								previousName := call.name
								idChanged := newCallID != "" && call.id != "" &&
									newCallID != call.id
								nameChanged := nameChunk != "" && previousName != "" &&
									nameChunk != previousName
								if nameChanged && isChatPatch(
									st.ToolIdentity, util.RestoreSanitizedToolName(st.ToolNames, nameChunk),
								) {
									failTool(fmt.Errorf("apply_patch tool identity changed during streaming"))
									return false
								}
								if idChanged || nameChanged {
									if st.FuncIdentityConflicts == nil {
										st.FuncIdentityConflicts = make(map[*chatResponsesToolCall]string)
									}
									if st.FuncIdentityConflicts[call] == "" {
										st.FuncIdentityConflicts[call] = previousName
									}
								}
								if newCallID != "" && call.id == "" {
									call.id = newCallID
								}
								if nameChunk != "" && !call.added {
									call.name = nameChunk
								}

								if args := tc.Get("function.arguments").String(); args != "" {
									if call.barePending {
										failTool(fmt.Errorf("bare apply_patch continued after finish"))
										return false
									}
									call.args.WriteString(args)
								}
								args := call.args.String()
								if bareChatPatch(args) && !validBareChatPrefix(args) &&
									isChatPatch(
										st.ToolIdentity,
										util.RestoreSanitizedToolName(st.ToolNames, call.name),
									) {
									failTool(fmt.Errorf("invalid bare apply_patch prefix"))
									return false
								}
								emitToolItem(call, false)
								emitPendingFunctionArgs(call, false)
								return true
							},
						)
					}
				}

				if st.CompletedEmitted {
					return false
				}
				// finish_reason triggers item-level finalization. response.completed is
				// deferred until the terminal [DONE] marker so late usage-only chunks can
				// still populate response.usage.
				if fr := choice.Get("finish_reason"); fr.Type == gjson.String && fr.String() != "" {
					if _, incomplete := incompleteByFinishReason(st.ChoiceFinish[idx]); !incomplete {
						st.ChoiceFinish[idx] = fr.String()
					}
					if _, incomplete := incompleteByFinishReason(st.FinishReason); !incomplete {
						st.FinishReason = fr.String()
					}
					finalizeOpenItems(idx)
				}

				return true
			},
		)
	}

	return out
}

// ValidateResponseToolIdentity 在 SDK 恢复原始 patch 声明时检查迟到的身份冲突
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (st *oaiToResponsesState) ValidateResponseToolIdentity(request []byte) error {
	if st == nil || len(st.FuncIdentityConflicts) == 0 {
		return nil
	}
	identity := translatorcommon.NewResponsesToolIdentity(request)
	for call, previousName := range st.FuncIdentityConflicts {
		for _, name := range []string{previousName, call.name} {
			name = util.RestoreSanitizedToolName(st.ToolNames, name)
			if name == "" {
				if st.ChoiceFinish[call.choice] == "" || call.name != "" {
					continue
				}
				name, _ = identity.SingleCustomName()
			}
			declaration, err := identity.ResolveDeclaration(name, "")
			if err == nil && declaration.Kind == translatorcommon.ResponsesCustomTool &&
				declaration.Name == "apply_patch" {
				return fmt.Errorf("apply_patch tool identity changed during streaming")
			}
		}
	}
	return nil
}

// CanFinalizeResponseStream allows an upstream clean EOF to close a fully finished response.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (st *oaiToResponsesState) CanFinalizeResponseStream() bool {
	if st == nil || !st.Started || st.CompletedEmitted || st.FinishReason == "" ||
		len(st.MsgItemAdded)+len(st.Calls) == 0 || st.ReasoningID != "" {
		return false
	}
	if len(st.MsgItemDone) != len(st.MsgItemAdded) {
		return false
	}
	for _, call := range st.Calls {
		if call.done == nil {
			return false
		}
	}
	return true
}

type chatResponseSegment struct {
	text      string
	reasoning bool
}

func chatResponseSegments(message gjson.Result) []chatResponseSegment {
	var segments []chatResponseSegment
	appendSegment := func(text string, reasoning bool) {
		if text != "" {
			segments = append(segments, chatResponseSegment{text, reasoning})
		}
	}
	for _, key := range []string{"reasoning_content", "reasoning"} {
		appendSegment(chatReasoningText(message.Get(key)), true)
		if len(segments) > 0 {
			break
		}
	}
	content := message.Get("content")
	appendSegment(content.Str, false)
	for _, part := range content.Array() {
		switch part.Get("type").Str {
		case "thinking", "reasoning", "thought", "reasoning.text", "reasoning_text":
			appendSegment(chatReasoningText(part), true)
		case "text", "output_text":
			appendSegment(part.Get("text").Str, false)
		case "refusal":
			value := part.Get("refusal").Str
			if value == "" {
				value = part.Get("text").Str
			}
			appendSegment(value, false)
		}
	}
	return segments
}

func chatReasoningText(node gjson.Result) string {
	if node.IsArray() {
		var text strings.Builder
		for _, part := range node.Array() {
			if !part.IsArray() {
				text.WriteString(chatReasoningText(part))
			}
		}
		return text.String()
	}
	if node.Type == gjson.String {
		return node.Str
	}
	for _, key := range []string{"thinking", "reasoning", "reasoning_content", "text"} {
		if text := node.Get(key).Str; text != "" {
			return text
		}
	}
	return ""
}

// Include undeclared siblings: a synthesized patch ID must not take over their tool result.
func chatResponseCallCounts(responseID string, choices gjson.Result) map[string]int {
	counts := make(map[string]int)
	for _, choice := range choices.Array() {
		for i, call := range choice.Get("message.tool_calls").Array() {
			key := chatResponsesToolKey{int(choice.Get("index").Int()), i}
			counts[key.callID(responseID, call.Get("id").String())]++
		}
	}
	return counts
}

// convertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream builds a single Responses JSON
// from a non-streaming OpenAI Chat Completions response.
func convertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(
	ctx context.Context,
	_ string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
) []byte {
	root := gjson.ParseBytes(rawJSON)
	requestForNamespace := pickRequestJSON(originalRequestRawJSON, requestRawJSON)
	toolIdentity := translatorcommon.NewResponsesToolIdentityWithClientSearch(requestForNamespace)
	forwardNames := responsesChatToolNameMap(toolIdentity, requestForNamespace)
	toolNames := util.ReverseToolNameMap(forwardNames)
	original := gjson.ParseBytes(requestForNamespace)
	localShell := newResponsesLocalShell(original, toolIdentity, forwardNames)
	searchName := newResponsesChatToolSearch(
		toolIdentity, forwardNames, original.Get("input").Array(),
	).wireName(requestRawJSON)
	var toolError error
	var callCounts map[string]int
	var incompleteDetails []byte

	// Basic response scaffold
	resp := []byte((`{"id":"","object":"response","created_at":0,"status":"completed","back` +
		`ground":false,"error":null,"incomplete_details":null}`))

	// id: use provider id if present, otherwise synthesize
	id := root.Get("id").String()
	if id == "" {
		id = fmt.Sprintf("resp_%x_%d", time.Now().UnixNano(), responseIDCounter.Add(1))
	}
	resp, _ = sjson.SetBytes(resp, "id", id)

	// created_at: map from chat.completion created
	created := root.Get("created").Int()
	if created == 0 {
		created = time.Now().Unix()
	}
	resp, _ = sjson.SetBytes(resp, "created_at", created)

	// Echo request fields when available, matching the streaming path.
	if len(requestRawJSON) > 0 {
		req := gjson.ParseBytes(requestRawJSON)
		resp = translatorcommon.EchoRequestFields(resp, req, "")
		if !req.Get("max_output_tokens").Exists() {
			if v := req.Get("max_tokens"); v.Exists() {
				resp, _ = sjson.SetBytes(resp, "max_output_tokens", v.Int())
			}
		}
		if !req.Get("model").Exists() {
			if v := root.Get("model"); v.Exists() {
				resp, _ = sjson.SetBytes(resp, "model", v.String())
			}
		}
	} else if v := root.Get("model"); v.Exists() {
		resp, _ = sjson.SetBytes(resp, "model", v.String())
	}

	// Build output list from choices[...]
	outputsWrapper := []byte(`{"arr":[]}`)
	reasoningItems := 0
	rid := strings.TrimPrefix(id, "resp_")
	appendReasoning := func(text string) {
		item := []byte(`{"id":"","type":"reasoning","encrypted_content":"","summary":[]}`)
		itemID := "rs_" + rid
		if reasoningItems > 0 {
			itemID = fmt.Sprintf("%s_%d", itemID, reasoningItems)
		}
		reasoningItems++
		item, _ = sjson.SetBytes(item, "id", itemID)
		if text != "" {
			item, _ = sjson.SetBytes(item, "summary.0.type", "summary_text")
			item, _ = sjson.SetBytes(item, "summary.0.text", text)
		}
		outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
	}

	if choices := root.Get("choices"); choices.Exists() && choices.IsArray() {
		choices.ForEach(
			func(choicePosition, choice gjson.Result) bool {
				finish := choice.Get("finish_reason").String()
				responseStatus := "completed"
				if details, incomplete := incompleteByFinishReason(finish); incomplete {
					responseStatus = "incomplete"
					if incompleteDetails == nil {
						incompleteDetails = details
					}
				}
				msg := choice.Get("message")
				if msg.Exists() {
					segments := chatResponseSegments(msg)
					if choicePosition.Int() == 0 && gjson.GetBytes(requestRawJSON, "reasoning").Exists() {
						hasReasoning := false
						for _, segment := range segments {
							hasReasoning = hasReasoning || segment.reasoning
						}
						if !hasReasoning {
							appendReasoning("")
						}
					}
					key := chatResponsesMessageKey{choice: int(choicePosition.Int())}
					if supplied := choice.Get("index"); supplied.Type == gjson.Number {
						key.choice = int(supplied.Int())
					}
					for i := 0; i < len(segments); {
						reasoning := segments[i].reasoning
						var text strings.Builder
						for ; i < len(segments) && segments[i].reasoning == reasoning; i++ {
							text.WriteString(segments[i].text)
						}
						if reasoning {
							appendReasoning(text.String())
							continue
						}
						item := []byte(
							(`{"id":"","type":"message","status":"completed","content":[{"type":"output_text",` +
								`"annotations":[],"logprobs":[],"text":""}],"role":"assistant"}`),
						)
						item, _ = sjson.SetBytes(item, "id", key.id(id))
						item, _ = sjson.SetBytes(item, "status", responseStatus)
						if phase := msg.Get("phase").Str; phase != "" {
							item, _ = sjson.SetBytes(item, "phase", phase)
						}
						item, _ = sjson.SetBytes(item, "content.0.text", text.String())
						outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
						key.segment++
					}

					// Function/tool calls
					if tcs := msg.Get("tool_calls"); tcs.Exists() && tcs.IsArray() {
						tcs.ForEach(
							func(tcIndex, tc gjson.Result) bool {
								toolKey := chatResponsesToolKey{int(choice.Get("index").Int()), int(tcIndex.Int())}
								callID := toolKey.callID(id, tc.Get("id").String())
								name := util.RestoreSanitizedToolName(
									toolNames,
									tc.Get("function.name").String(),
								)
								args := tc.Get("function.arguments").String()
								if searchName != "" && tc.Get("function.name").String() == searchName {
									outputsWrapper, _ = sjson.SetRawBytes(
										outputsWrapper, "arr.-1", responsesToolSearchCall(callID, args, responseStatus),
									)
									return true
								}
								if localShell.matches(name) {
									item, err := shellCallItem(callID, args, responseStatus)
									if err != nil {
										toolError = err
										return false
									}
									outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
									return true
								}
								patch := isChatPatch(toolIdentity, name)
								if patch && bareChatPatch(args) {
									if callCounts == nil {
										if !gjson.ValidBytes(rawJSON) {
											toolError = fmt.Errorf("incomplete apply_patch response")
											return false
										}
										callCounts = chatResponseCallCounts(id, choices)
									}
									if (finish != "tool_calls" && finish != "stop") ||
										(ctx != nil && ctx.Err() != nil) ||
										callCounts[callID] != 1 || !translatorcommon.ValidBareResponsesPatch(args) {
										toolError = fmt.Errorf("invalid or incomplete bare apply_patch")
										return false
									}
									args = wrapBareChatPatch(args)
								}
								if !patch && toolIdentity.IsCustom(name) {
									item := []byte(
										(`{"id":"","type":"custom_tool_call","status":"completed","input":"",` +
											`"call_id":"","name":` +
											`""}`),
									)
									item, _ = sjson.SetBytes(item, "id", fmt.Sprintf("ctc_%s", callID))
									item, _ = sjson.SetBytes(item, "status", responseStatus)
									item, _ = sjson.SetBytes(
										item, "input", translatorcommon.UnwrapResponsesCustomToolInput(args),
									)
									item, _ = sjson.SetBytes(item, "call_id", callID)
									item = toolIdentity.SetToolCallIdentity(item, name, "")
									outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
									return true
								}
								if !patch && responseStatus == "completed" && args != "" && !gjson.Valid(args) {
									toolError = fmt.Errorf("invalid or incomplete function arguments")
									return false
								}
								item := []byte(
									(`{"id":"","type":"function_call","status":"completed","arguments":"",` +
										`"call_id":"","name":` +
										`""}`),
								)
								item, _ = sjson.SetBytes(item, "id", fmt.Sprintf("fc_%s", callID))
								item, _ = sjson.SetBytes(item, "status", responseStatus)
								item, _ = translatorcommon.SetStringWithoutHTMLEscape(item, "arguments", args)
								item, _ = sjson.SetBytes(item, "call_id", callID)
								item = toolIdentity.SetToolCallIdentity(item, name, "")
								outputsWrapper, _ = sjson.SetRawBytes(outputsWrapper, "arr.-1", item)
								return true
							},
						)
					}
				}
				return toolError == nil
			},
		)
	}
	if toolError != nil {
		if param != nil {
			*param = &oaiToResponsesState{err: toolError}
		}
		return responsesToolFailure(id, toolError)
	}
	if incompleteDetails != nil {
		resp, _ = sjson.SetBytes(resp, "status", "incomplete")
		resp, _ = sjson.SetRawBytes(resp, "incomplete_details", incompleteDetails)
	}
	if gjson.GetBytes(outputsWrapper, "arr.#").Int() > 0 {
		resp, _ = sjson.SetRawBytes(resp, "output", []byte(gjson.GetBytes(outputsWrapper, "arr").Raw))
	}

	// usage mapping
	if usage := root.Get("usage"); usage.Exists() {
		// Map common tokens
		if usage.Get("prompt_tokens").Exists() || usage.Get("completion_tokens").Exists() ||
			usage.Get("total_tokens").Exists() {
			resp, _ = sjson.SetBytes(resp, "usage.input_tokens", usage.Get("prompt_tokens").Int())
			resp, _ = sjson.SetBytes(
				resp,
				"usage.input_tokens_details.cached_tokens",
				usage.Get("prompt_tokens_details.cached_tokens").Int(),
			)
			resp, _ = sjson.SetBytes(resp, "usage.output_tokens", usage.Get("completion_tokens").Int())
			reasoningTokens := usage.Get("output_tokens_details.reasoning_tokens")
			if !reasoningTokens.Exists() {
				reasoningTokens = usage.Get("completion_tokens_details.reasoning_tokens")
			}
			resp, _ = sjson.SetBytes(
				resp,
				"usage.output_tokens_details.reasoning_tokens",
				reasoningTokens.Int(),
			)
			resp, _ = sjson.SetBytes(resp, "usage.total_tokens", usage.Get("total_tokens").Int())
		} else {
			// Fallback to raw usage object if structure differs
			resp, _ = sjson.SetBytes(resp, "usage", usage.Value())
		}
	}

	return resp
}
