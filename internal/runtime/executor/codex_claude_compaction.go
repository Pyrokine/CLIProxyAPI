package executor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Claude Code 只保存文字摘要，记录随对话保存，各分支按自己的记录恢复
// Item 是 Codex V2 返回的原生项，CPA 不解析其中的 encrypted_content
type claudeGPTRecord struct {
	AuthID  string          `json:"auth"`
	Binding string          `json:"binding"`
	Model   string          `json:"model"`
	Item    json.RawMessage `json:"item"`
}

type claudeGPTCompaction struct {
	auto   bool
	marker string
	record claudeGPTRecord
}

func (e *codexExecutor) claudeGPTScope(
	req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
) (helps.AntigravityCompactionScope, bool) {
	info, ok := cliproxysession.ExtractSessionInfo(opts.Headers, req.Payload, opts.Metadata)
	if !ok || info.ClientType != "claude" || info.SessionID == "" || info.CallerScope == "" ||
		e == nil || e.cfg == nil || e.cfg.Home.Enabled ||
		cliproxyexecutor.ResponseFormatOrSource(opts) != sdktranslator.FormatClaude {
		return helps.AntigravityCompactionScope{}, false
	}
	model := gjson.GetBytes(originalRequestPayload(req, opts), "model").Str
	if model == "" {
		model = payloadRequestedModel(opts, req.Model)
	}
	return helps.AntigravityCompactionScope{
		Provider: "claude-code:codex-v2", Session: info.SessionID, Owner: info.CallerScope,
		Model: thinking.ParseSuffix(model).ModelName, KeyMaterial: []byte(e.cfg.RemoteManagement.SecretKey),
	}, true
}

func openClaudeGPTRecord(marker string, scope helps.AntigravityCompactionScope) (claudeGPTRecord, error) {
	var record claudeGPTRecord
	capsule := responsesCompactionCapsulePrefix + strings.TrimPrefix(marker, cliproxysession.ClaudeGPTCompactionPrefix)
	payload, err := helps.UnsealAntigravityCompaction(capsule, scope)
	if err != nil || json.Unmarshal([]byte(payload), &record) != nil || record.AuthID == "" || record.Binding == "" ||
		record.Model == "" || gjson.GetBytes(record.Item, "type").Str != "compaction" {
		return claudeGPTRecord{}, cliproxysession.ClaudeGPTCompactionError()
	}
	return record, nil
}

// ClaudeGPTCompactionOwner 仅允许已验证的记录影响凭证选择
func (e *CodexAutoExecutor) ClaudeGPTCompactionOwner(
	req cliproxyexecutor.Request, opts cliproxyexecutor.Options, marker string,
) (string, error) {
	scope, ok := e.httpExec.claudeGPTScope(req, opts)
	if !ok {
		return "", cliproxysession.ClaudeGPTCompactionError()
	}
	record, err := openClaudeGPTRecord(marker, scope)
	if err != nil {
		return "", err
	}
	return record.AuthID, nil
}

func (e *codexExecutor) prepareClaudeGPTCompaction(
	ctx context.Context, auth *cliproxyauth.Auth, req *cliproxyexecutor.Request, opts cliproxyexecutor.Options,
	model, endpoint string,
) (context.Context, error) {
	marker, err := cliproxysession.ClaudeGPTCompactionMarker(*req, opts)
	if err != nil {
		return ctx, err
	}
	auto := false
	if e.cfg != nil && e.cfg.ClaudeCode.GPTNativeCompaction && !opts.CountTokens {
		trigger := helps.HeaderValuesCaseInsensitive(opts.Headers, "X-Claude-Code-Compaction")
		class := helps.HeaderValuesCaseInsensitive(opts.Headers, "X-Claude-Code-Request-Class")
		auto = len(trigger) == 1 && trigger[0] == "auto" && len(class) == 1 && class[0] == "compaction"
	}
	if !auto && marker == "" {
		return ctx, nil
	}
	scope, ok := e.claudeGPTScope(*req, opts)
	if !ok || auth == nil || auth.ID == "" || !strings.EqualFold(auth.Provider, "codex") ||
		!codexNativeResponsesRoute(ctx, auth, endpoint) || helps.APIKeyModelIsCompat(*req) ||
		opts.Alt == "responses/compact" || gjson.GetBytes(req.Payload, "thread").Exists() ||
		!strings.HasPrefix(model, "gpt-") || registry.IsOpenAIImageModel(model) ||
		registry.LookupStaticModelInfoByChannel(model, "codex") == nil {
		if marker != "" {
			return ctx, cliproxysession.ClaudeGPTCompactionError()
		}
		log.Warn("Claude Code auto-compaction uses a text summary: no eligible Codex OAuth route or session")
		return ctx, nil
	}
	native := &claudeGPTCompaction{auto: auto, marker: marker}
	binding := auth.CodexCompactionBinding()
	if marker != "" {
		// 调度后再次按实际请求检查，覆盖账号替换、模型别名和请求拦截器改写
		native.record, err = openClaudeGPTRecord(marker, scope)
		if err != nil || native.record.AuthID != auth.ID || native.record.Binding != binding ||
			native.record.Model != model {
			return ctx, cliproxysession.ClaudeGPTCompactionError()
		}
	} else {
		if binding == "" || gjson.GetBytes(req.Payload, "messages.#").Int() == 0 {
			return ctx, openAICompatCompactionRequestError("GPT native compaction requires an account and history")
		}
		native.record = claudeGPTRecord{AuthID: auth.ID, Binding: binding, Model: model}
	}
	if auto {
		history, err := claudeGPTCompactionHistory(req.Payload, claudeCodeSummaryTemplates)
		if err != nil {
			return ctx, err
		}
		req.Payload = history
	}
	return context.WithValue(ctx, codexCompactionKey{}, &codexCompaction{scope: scope, claude: native}), nil
}

// 按 CC 自动压缩请求末尾的完整文字模板匹配，保留所有未识别的版本和用户改写
var claudeCodeSummaryTemplates = []string{
	"9db22486986ce97cd82cb71176a48509767d92189d4eaebb73cb8c16815b0953", // 2.1.346、2.1.352 首次压缩
	"b195450592508d5ed0b45faa40b13b135bc3f5610c408045affc6710294b24ed", // 2.1.352 已有摘要
	"fad126162ae3f5ba6fe5ecc212074e45c12f1a193af6565fe84e0f0a6b8f10f7", // 2.1.329、2.1.335
}

func claudeGPTCompactionHistory(payload []byte, templates []string) ([]byte, error) {
	messages := util.GetGJSONBytesNoCopy(payload, "messages").Array()
	last := len(messages) - 1
	if last < 0 || messages[last].Get("role").Str != "user" {
		return payload, nil
	}
	text := messages[last].Get("content")
	parts := text.Array()
	if last == 0 && len(parts) <= 1 {
		return payload, nil
	}
	removePath := fmt.Sprintf("messages.%d", last)
	textPath := removePath + ".content"
	// CC 有时把模板追加到工具结果或其他用户内容后面，只处理最后一个文字块
	if text.IsArray() {
		i := len(parts) - 1
		if i < 0 || parts[i].Get("type").Str != "text" {
			return payload, nil
		}
		block := fmt.Sprintf("%s.%d", textPath, i)
		if i > 0 {
			removePath = block
		}
		textPath = block + ".text"
		text = parts[i].Get("text")
	}
	if text.Type != gjson.String {
		return payload, nil
	}

	// PreCompact 的自定义要求位于模板的最后一段提醒前，按原文保留
	template := text.Str
	var custom string
	if prefix, rest, ok := strings.Cut(template, "\n\nAdditional Instructions:\n"); ok {
		if end := strings.LastIndex(rest, "\n\nREMINDER:"); end >= 0 {
			custom = rest[:end]
			template = prefix + rest[end:]
		}
	}
	if !slices.Contains(templates, fmt.Sprintf("%x", sha256.Sum256([]byte(template)))) {
		log.Warn("Claude Code automatic compaction: preserving unrecognized summary instructions")
		return payload, nil
	}
	if custom != "" {
		return sjson.SetBytes(payload, textPath, custom)
	}
	return sjson.DeleteBytes(payload, removePath)
}

func (c *claudeGPTCompaction) finalize(body []byte) ([]byte, error) {
	root := util.ParseGJSONBytesNoCopy(body)
	input := root.Get("input")
	if root.Get("model").Str != c.record.Model || !input.IsArray() || root.Get("previous_response_id").Exists() ||
		root.Get("conversation").Exists() || input.Get(`#(type=="compaction_trigger")`).Exists() ||
		input.Get(`#(type=="compaction")`).Exists() {
		return nil, cliproxysession.ClaudeGPTCompactionError()
	}
	if c.marker != "" {
		var err error
		body, err = c.restore(body, input)
		if err != nil {
			return nil, err
		}
	}
	if !c.auto {
		return body, nil
	}
	return sjson.SetRawBytes(body, "input.-1", []byte(`{"type":"compaction_trigger"}`))
}

// 同一条 user 消息可包含系统提醒、上次摘要和新问题，按原顺序保留标记前后的内容
func (c *claudeGPTCompaction) restore(body []byte, input gjson.Result) ([]byte, error) {
	var items [][]byte
	found := false
	for _, item := range input.Array() {
		if item.Get("role").Str != "user" || !strings.Contains(item.Raw, cliproxysession.ClaudeGPTCompactionPrefix) {
			items = append(items, []byte(item.Raw))
			continue
		}
		var parts [][]byte
		flush := func() {
			if len(parts) != 0 {
				items = append(items, translatorcommon.SetRawArrayItems([]byte(item.Raw), "content", parts))
				parts = nil
			}
		}
		for _, part := range item.Get("content").Array() {
			before, after, match := strings.Cut(part.Get("text").Str, c.marker)
			if !match || part.Get("type").Str != "input_text" {
				parts = append(parts, []byte(part.Raw))
				continue
			}
			if found || strings.Contains(after, c.marker) {
				return nil, cliproxysession.ClaudeGPTCompactionError()
			}
			found = true
			appendText := func(text string) {
				if strings.TrimSpace(text) != "" {
					data, _ := sjson.SetBytes([]byte(part.Raw), "text", text)
					parts = append(parts, data)
				}
			}
			appendText(before)
			flush()
			items = append(items, c.record.Item)
			appendText(after)
		}
		flush()
	}
	if !found {
		return nil, cliproxysession.ClaudeGPTCompactionError()
	}
	return sjson.SetRawBytes(body, "input", translatorcommon.JoinRawArray(items))
}

func enableCodexCompactionV2(headers http.Header) {
	const key, feature = "X-Codex-Beta-Features", "remote_compaction_v2"
	features := strings.FieldsFunc(headers.Get(key), func(r rune) bool { return r == ',' || r == ' ' })
	if !slices.Contains(features, feature) {
		headers.Set(key, strings.Join(append(features, feature), ","))
	}
}

// 按上游原始错误码区分原生记录失效与普通推理签名错误
func claudeGPTReplayError(ctx context.Context, payload []byte, err error) error {
	state := codexCompactionFromContext(ctx)
	if state == nil || state.claude == nil || state.claude.marker == "" {
		return err
	}
	for _, node := range codexErrorNodes(payload) {
		switch node.Get("code").Str {
		case "compaction_model_incompatible", "invalid_encrypted_content":
			return newUpstreamStatusErrMessage(
				http.StatusBadRequest,
				"GPT rejected the native history. Restore the original history and run /compact for a text summary.",
				nil,
			).asRequestRejection()
		}
	}
	return err
}

func claudeGPTCompactionFailure() error {
	return acceptedRequestError{
		responseStartedError{
			cause: statusErr{
				code: http.StatusBadGateway,
				msg:  "GPT native compaction did not return one usable record. Run /compact for a text summary.",
			},
		},
	}
}

func (c *claudeGPTCompaction) complete(
	terminal []byte, scope helps.AntigravityCompactionScope, done gjson.Result,
) ([]byte, error) {
	root := util.ParseGJSONBytesNoCopy(terminal)
	response := root.Get("response")
	stop := response.Get("stop_reason").Str
	if root.Get("type").Str != "response.completed" || response.Get("status").Str != "completed" ||
		response.Get("error").Type != gjson.Null || response.Get("incomplete_details").Type != gjson.Null ||
		(stop != "" && stop != "stop" && stop != "completed" && stop != "end_turn") || !gjson.ValidBytes(terminal) {
		return nil, claudeGPTCompactionFailure()
	}
	var compact gjson.Result
	for _, item := range response.Get("output").Array() {
		if item.Get("type").Str != "compaction" {
			continue
		}
		if compact.Exists() {
			return nil, claudeGPTCompactionFailure()
		}
		compact = item
	}
	if !compact.Exists() {
		compact = done
	}
	content := compact.Get("encrypted_content").Str
	if strings.TrimSpace(content) == "" || len(compact.Raw) > responsesCompactionCapsuleMaxBytes ||
		strings.HasPrefix(content, responsesCompactionCapsulePrefix) ||
		strings.HasPrefix(content, cliproxysession.ClaudeGPTCompactionPrefix) ||
		(compact.Get("status").Exists() && compact.Get("status").Str != "completed") ||
		(done.Get("status").Exists() && done.Get("status").Str != "completed") ||
		(done.Exists() && done.Get("encrypted_content").Str != content) ||
		(done.Get("id").Str != "" && compact.Get("id").Str != "" && done.Get("id").Str != compact.Get("id").Str) {
		return nil, claudeGPTCompactionFailure()
	}
	record := c.record
	record.Item = json.RawMessage(compact.Raw)
	payload, err := json.Marshal(record)
	if err != nil {
		return nil, claudeGPTCompactionFailure()
	}
	capsule, err := helps.SealAntigravityCompaction(string(payload), scope)
	if err != nil {
		return nil, claudeGPTCompactionFailure()
	}
	marker := cliproxysession.ClaudeGPTCompactionPrefix + strings.TrimPrefix(capsule, responsesCompactionCapsulePrefix)
	if len(marker) > responsesCompactionCapsuleMaxBytes {
		return nil, claudeGPTCompactionFailure()
	}
	output := []byte(`[{"type":"message","role":"assistant","content":[{"type":"output_text"}]}]`)
	// CC 用摘要标签判断是否需要重试，保存时去掉标签，记录仍独占一行
	output, err = sjson.SetBytes(output, "0.content.0.text", "<summary>\n"+marker+"\n</summary>")
	if err != nil {
		return nil, claudeGPTCompactionFailure()
	}
	return sjson.SetRawBytes(terminal, "response.output", output)
}

func streamClaudeGPTCompaction(result cliproxyexecutor.Response) (*cliproxyexecutor.StreamResult, error) {
	message := gjson.ParseBytes(result.Payload)
	text := message.Get("content.0.text").Str
	if !strings.HasPrefix(text, "<summary>\n"+cliproxysession.ClaudeGPTCompactionPrefix) ||
		!strings.HasSuffix(text, "\n</summary>") || message.Get("stop_reason").Str != "end_turn" {
		return nil, markResponseStarted(statusErr{code: http.StatusBadGateway, msg: "invalid GPT compaction response"})
	}
	start := []byte(`{"type":"message_start","message":{"type":"message","role":"assistant","content":[],` +
		`"usage":{"input_tokens":0,"output_tokens":0},"stop_reason":null,"stop_sequence":null}}`)
	start, _ = sjson.SetBytes(start, "message.id", message.Get("id").Str)
	start, _ = sjson.SetBytes(start, "message.model", message.Get("model").Str)
	frame := translatorcommon.AppendSSEEventBytes(nil, "message_start", start, 2)
	for _, event := range translatorcommon.EmitTextOrThinkingBlock(&translatorcommon.ClaudeBlockState{}, text, false) {
		frame = translatorcommon.AppendSSEEventString(frame, event.Event, event.Data, 2)
	}
	frame = translatorcommon.AppendSSEEventString(
		frame, "content_block_stop", `{"type":"content_block_stop","index":0}`, 2,
	)
	delta := []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}}`)
	delta, _ = sjson.SetRawBytes(delta, "usage", []byte(message.Get("usage").Raw))
	frame = translatorcommon.AppendSSEEventBytes(frame, "message_delta", delta, 2)
	frame = translatorcommon.AppendSSEEventString(frame, "message_stop", `{"type":"message_stop"}`, 2)
	out := make(chan cliproxyexecutor.StreamChunk, 1)
	out <- cliproxyexecutor.StreamChunk{Payload: frame}
	close(out)
	headers := result.Headers
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	headers.Del("Content-Length")
	headers.Del("Content-Encoding")
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}
