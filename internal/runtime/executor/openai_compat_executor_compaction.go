package executor

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	responsesCompactionCapsulePrefix   = "cpa-ag-compact-v1:"
	responsesCompactionSummaryMaxBytes = 128 << 10
	responsesCompactionCapsuleMaxBytes = 1 << 20
)

type openAICompatCompaction struct {
	scope   helps.AntigravityCompactionScope
	summary bool
}

func openAICompatCompactionTrigger(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" &&
		(helps.HasResponsesCompactionTrigger(req.Payload) || helps.HasResponsesCompactionTrigger(opts.OriginalRequest))
}

func openAICompatCompactionRequestError(message string) statusErr {
	return statusErr{
		code: http.StatusBadRequest, msg: message, requestScoped: true,
		dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
	}
}

func (e *OpenAICompatExecutor) prepareCompaction(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req *cliproxyexecutor.Request,
	opts *cliproxyexecutor.Options,
	baseModel string,
) (*openAICompatCompaction, error) {
	if opts.SourceFormat != sdktranslator.FormatOpenAIResponse {
		return nil, nil
	}
	native := opts.Alt == "responses/compact"
	summary := openAICompatCompactionTrigger(*req, *opts)
	var foundCapsule, foreignOnChat bool
	for _, payload := range [][]byte{req.Payload, opts.OriginalRequest} {
		for _, item := range gjson.GetBytes(payload, "input").Array() {
			if item.Get("type").String() != "compaction" {
				continue
			}
			if strings.HasPrefix(item.Get("encrypted_content").String(), responsesCompactionCapsulePrefix) {
				foundCapsule = true
			} else if !native {
				foreignOnChat = true
			}
		}
	}
	if foreignOnChat && !foundCapsule {
		return nil, openAICompatCompactionRequestError("native compaction history requires a Responses endpoint")
	}
	if !summary && !foundCapsule {
		return nil, nil
	}
	caller := usage.APIKeyIdentityFromContext(ctx)
	if caller == "" {
		caller = metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	session := antigravityCompactionSessionID(*req, *opts)
	if auth == nil || strings.TrimSpace(auth.ID) == "" || caller == "" || session == "" {
		return nil, openAICompatCompactionRequestError(
			"compaction requires a selected credential, caller and stable session",
		)
	}
	if summary && (cliproxyexecutor.ResponseFormatOrSource(*opts) != sdktranslator.FormatOpenAIResponse ||
		strings.TrimSpace(gjson.GetBytes(req.Payload, "previous_response_id").String()) != "") {
		return nil, openAICompatCompactionRequestError("compaction requires complete inline Responses history")
	}
	endpoint, key := e.resolveCredentials(auth)
	owner := sha256.Sum256(
		fmt.Appendf(
			nil, "%q:%d:%q:%q:%q", auth.ID, auth.Generation, strings.TrimRight(endpoint, "/"), caller, key,
		),
	)
	state := &openAICompatCompaction{
		scope: helps.AntigravityCompactionScope{
			Provider: "openai-compat:" + e.Identifier(), Owner: fmt.Sprintf("%x", owner), Session: session,
			Model: baseModel,
		},
		summary: summary,
	}
	if foundCapsule {
		original := opts.OriginalRequest
		var err error
		if req.Payload, err = state.expand(req.Payload, native); err != nil {
			return nil, err
		}
		if opts.OriginalRequest, err = state.expand(original, native); err != nil {
			return nil, err
		}
	}
	if summary {
		req.Payload = helps.PrepareAntigravityCompactionSummaryPayload(req.Payload, baseModel)
		opts.OriginalRequest = req.Payload
		opts.Stream = false
	}
	return state, nil
}

func (c *openAICompatCompaction) expand(payload []byte, native bool) ([]byte, error) {
	input := gjson.GetBytes(payload, "input")
	if !input.IsArray() {
		return payload, nil
	}
	items := make([]string, 0, len(input.Array()))
	replaced, foreign := false, false
	for _, item := range input.Array() {
		if item.Get("type").String() != "compaction" {
			items = append(items, item.Raw)
			continue
		}
		token := item.Get("encrypted_content").String()
		if !strings.HasPrefix(token, responsesCompactionCapsulePrefix) {
			if native {
				items = append(items, item.Raw)
			} else {
				foreign = true
			}
			continue
		}
		if len(token) > responsesCompactionCapsuleMaxBytes {
			return nil, openAICompatCompactionRequestError("compaction capsule exceeds the size limit")
		}
		text, err := helps.UnsealAntigravityCompaction(token, c.scope)
		if err != nil {
			return nil, openAICompatCompactionRequestError("invalid compaction capsule for the selected request scope")
		}
		message, err := sjson.Set(
			`{"type":"message","role":"developer","content":[{"type":"input_text"}]}`,
			"content.0.text", "Context summary from previous turns:\n"+text,
		)
		if err != nil {
			return nil, err
		}
		items = append(items, message)
		replaced = true
	}
	if foreign && !replaced {
		return nil, openAICompatCompactionRequestError("native compaction history requires a Responses endpoint")
	}
	if !replaced {
		return payload, nil
	}
	return sjson.SetRawBytes(payload, "input", []byte("["+strings.Join(items, ",")+"]"))
}

func (c *openAICompatCompaction) finalizeRequest(payload []byte, cline bool) ([]byte, error) {
	if c == nil {
		return payload, nil
	}
	if gjson.GetBytes(payload, "model").String() != c.scope.Model {
		return nil, openAICompatCompactionRequestError("compaction model changed after payload rules")
	}
	if !c.summary {
		return payload, nil
	}
	// A summary turn may only return text; payload rules can set budgets but cannot restore tools.
	var err error
	for _, path := range []string{"tools", "tool_choice", "functions", "function_call", "parallel_tool_calls", "n"} {
		if payload, err = sjson.DeleteBytes(payload, path); err != nil {
			return nil, err
		}
	}
	return sjson.SetBytes(payload, "stream", cline)
}

func (c *openAICompatCompaction) buildResponse(payload, upstream []byte) ([]byte, error) {
	if gjson.GetBytes(upstream, "choices.#").Int() != 1 || gjson.GetBytes(
		upstream, "choices.0.finish_reason",
	).String() != "stop" {
		return nil, fmt.Errorf("compaction summary did not complete")
	}
	return c.buildResponsesSummary(payload)
}

func (c *openAICompatCompaction) buildResponsesSummary(payload []byte) ([]byte, error) {
	if gjson.GetBytes(payload, "status").String() != "completed" {
		return nil, fmt.Errorf("compaction summary did not complete")
	}
	for _, item := range gjson.GetBytes(payload, "output").Array() {
		if itemType := item.Get("type").String(); itemType != "message" && itemType != "reasoning" {
			return nil, fmt.Errorf("compaction summary contained a non-text response item")
		}
	}
	summary, err := helps.ExtractAntigravitySummaryText(payload)
	if err != nil || strings.TrimSpace(summary) == "" {
		return nil, fmt.Errorf("compaction summary contained no text")
	}
	if len(summary) > responsesCompactionSummaryMaxBytes {
		return nil, fmt.Errorf("compaction summary exceeds the size limit")
	}
	capsule, err := helps.SealAntigravityCompaction(summary, c.scope)
	if err != nil {
		return nil, fmt.Errorf("compaction summary could not be sealed: %w", err)
	}
	if len(capsule) > responsesCompactionCapsuleMaxBytes {
		return nil, fmt.Errorf("compaction capsule exceeds the size limit")
	}
	result := helps.BuildAntigravityCompactionResponse(c.scope.Model, capsule, 0, 0, 0)
	return responsesCompactionUsage(result, "usage", gjson.GetBytes(payload, "usage"))
}

func responsesCompactionUsage(payload []byte, path string, observed gjson.Result) ([]byte, error) {
	if observed.IsObject() {
		return sjson.SetRawBytes(payload, path, []byte(observed.Raw))
	}
	return sjson.DeleteBytes(payload, path)
}

func (e *OpenAICompatExecutor) executeCompactionStream(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
) (*cliproxyexecutor.StreamResult, error) {
	result, err := e.Execute(ctx, auth, req, opts)
	if err != nil {
		return nil, err
	}
	return streamResponsesCompaction(result)
}

func streamResponsesCompaction(result cliproxyexecutor.Response) (*cliproxyexecutor.StreamResult, error) {
	model := gjson.GetBytes(result.Payload, "model").String()
	capsule := gjson.GetBytes(result.Payload, "output.0.encrypted_content").String()
	frames := helps.BuildAntigravityCompactionStreamChunks(model, capsule, 0, 0, 0)
	out := make(chan cliproxyexecutor.StreamChunk, len(frames))
	for _, frame := range frames {
		if data, _, _ := sseDataPayload(frame); gjson.GetBytes(data, "type").String() == "response.completed" {
			terminal, err := responsesCompactionUsage(data, "response.usage", gjson.GetBytes(result.Payload, "usage"))
			if err != nil {
				return nil, openAICompatResponseFailure(err, cliproxyexecutor.ExecutionOutcomeFailed)
			}
			frame = append([]byte("event: response.completed\n"), encodeSSEDataFrame(terminal)...)
		}
		out <- cliproxyexecutor.StreamChunk{Payload: frame}
	}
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
