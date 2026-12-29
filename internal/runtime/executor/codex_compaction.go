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
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type codexCompactionKey struct{}

type codexCompaction struct {
	scope   helps.AntigravityCompactionScope
	summary bool
	claude  *claudeGPTCompaction
}

func (c *codexCompaction) generating() bool {
	return c != nil && c.summary || c.nativeAuto()
}

func (c *codexCompaction) nativeAuto() bool {
	return c != nil && c.claude != nil && c.claude.auto
}

func codexCompactionFromContext(ctx context.Context) *codexCompaction {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(codexCompactionKey{}).(*codexCompaction)
	return state
}

func (e *codexExecutor) prepareCodexCompaction(
	ctx context.Context, auth *cliproxyauth.Auth, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options,
	baseModel, endpoint, token string,
) (context.Context, error) {
	if opts.SourceFormat == sdktranslator.FormatClaude {
		return e.prepareClaudeGPTCompaction(ctx, auth, req, *opts, baseModel, endpoint)
	}
	if !sourceFormatEqual(opts.SourceFormat, sdktranslator.FormatOpenAIResponse) &&
		!sourceFormatEqual(opts.SourceFormat, sdktranslator.FormatCodex) {
		return ctx, nil
	}
	compatibleResponses := opts.SourceFormat == sdktranslator.FormatOpenAIResponse && helps.APIKeyModelIsCompat(*req)
	summary := compatibleResponses && openAICompatCompactionTrigger(*req, *opts)
	var localCapsule, foreignCapsule bool
	for _, body := range [][]byte{req.Payload, opts.OriginalRequest} {
		if strings.HasPrefix(strings.TrimSpace(gjson.GetBytes(body, "previous_response_id").Str), "resp_ag_compact_") {
			return ctx, openAICompatCompactionRequestError(
				"previous_response_id identifies a local compaction; resend the complete input",
			)
		}
		for _, item := range gjson.GetBytes(body, "input").Array() {
			if item.Get("type").Str != "compaction" {
				continue
			}
			capsule := item.Get("encrypted_content").Str
			if !strings.HasPrefix(capsule, responsesCompactionCapsulePrefix) {
				foreignCapsule = true
				continue
			}
			if len(capsule) > responsesCompactionCapsuleMaxBytes {
				return ctx, openAICompatCompactionRequestError("compaction capsule exceeds the size limit")
			}
			localCapsule = true
		}
	}
	if !summary && !localCapsule {
		return ctx, nil
	}
	if foreignCapsule {
		return ctx, openAICompatCompactionRequestError(
			"local compaction requires history from the selected Codex route",
		)
	}
	if summary && (cliproxyexecutor.ResponseFormatOrSource(*opts) != sdktranslator.FormatOpenAIResponse ||
		gjson.GetBytes(req.Payload, "type").Str == "response.append" ||
		strings.TrimSpace(gjson.GetBytes(req.Payload, "previous_response_id").Str) != "" ||
		strings.TrimSpace(gjson.GetBytes(opts.OriginalRequest, "previous_response_id").Str) != "" ||
		cliproxyexecutor.RequiredUpstreamWebsocket(ctx)) {
		return ctx, openAICompatCompactionRequestError("local compaction requires complete inline Responses input")
	}
	session := antigravityCompactionSessionID(*req, *opts)
	caller := usage.APIKeyIdentityFromContext(ctx)
	for _, metadata := range []map[string]any{opts.Metadata, req.Metadata} {
		if caller == "" {
			caller = metadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey)
		}
		if derived := metadataString(metadata, cliproxyexecutor.DerivedSessionIDMetadataKey); derived != "" &&
			session == cliproxysession.BoundSessionIdentity("derived:"+derived) {
			session = ""
		}
	}
	if auth == nil || auth.ID == "" || caller == "" || session == "" || token == "" {
		return ctx, openAICompatCompactionRequestError(
			"local compaction requires a selected credential, caller and stable session",
		)
	}
	owner := sha256.Sum256(fmt.Appendf(nil, "%q:%d:%q:%q:%q", auth.ID, auth.Generation, endpoint, caller, token))
	state := &codexCompaction{
		scope: helps.AntigravityCompactionScope{
			Provider: "codex", Owner: fmt.Sprintf("%x", owner), Session: session, Model: baseModel,
		},
		summary: summary,
	}
	if localCapsule {
		for _, body := range []*[]byte{&req.Payload, &opts.OriginalRequest} {
			expanded, err := helps.ExpandAntigravityCompactionCapsules(*body, state.scope)
			if err != nil {
				return ctx, openAICompatCompactionRequestError(
					"invalid compaction capsule for the selected Codex request",
				)
			}
			*body = expanded
		}
	}
	if summary {
		input := gjson.GetBytes(req.Payload, "input")
		meaningful := input.Type == gjson.String && strings.TrimSpace(input.Str) != ""
		for _, item := range input.Array() {
			meaningful = meaningful || item.IsObject() && item.Get("type").Str != "compaction_trigger"
		}
		if !meaningful {
			return ctx, openAICompatCompactionRequestError("local compaction requires non-empty conversation input")
		}
		req.Payload = helps.PrepareAntigravityCompactionSummaryPayload(req.Payload, baseModel)
		opts.OriginalRequest = req.Payload
	}
	return context.WithValue(ctx, codexCompactionKey{}, state), nil
}

func (c *codexCompaction) finalize(body []byte) ([]byte, error) {
	if c.claude != nil {
		return c.claude.finalize(body)
	}
	if gjson.GetBytes(body, "model").Str != c.scope.Model {
		return nil, openAICompatCompactionRequestError("compaction model changed after payload rules")
	}
	if !c.summary {
		return body, nil
	}
	var err error
	for _, field := range []string{"tools", "parallel_tool_calls", "previous_response_id", "background"} {
		if body, err = sjson.DeleteBytes(body, field); err != nil {
			return nil, err
		}
	}
	return sjson.SetBytes(body, "tool_choice", "none")
}

func (c *codexCompaction) complete(eventType string, body []byte) ([]byte, error) {
	fail := func(message string) error {
		return acceptedRequestError{responseStartedError{cause: statusErr{code: http.StatusBadGateway, msg: message}}}
	}
	root := gjson.ParseBytes(body)
	if eventType != "response.completed" || root.Get("status").Str != "completed" {
		return nil, fail("Codex compaction summary did not complete")
	}
	for _, item := range root.Get("output").Array() {
		if kind := item.Get("type").Str; kind != "message" && kind != "reasoning" ||
			item.Get(`content.#(type=="refusal")`).Exists() {
			return nil, fail("Codex compaction summary contained a non-text result")
		}
	}
	summary, err := helps.ExtractAntigravitySummaryText(body)
	if err != nil || strings.TrimSpace(summary) == "" || len(summary) > responsesCompactionSummaryMaxBytes {
		return nil, fail("Codex compaction summary contained no usable text")
	}
	capsule, err := helps.SealAntigravityCompaction(summary, c.scope)
	if err != nil || len(capsule) > responsesCompactionCapsuleMaxBytes {
		return nil, fail("Codex compaction summary could not be sealed")
	}
	compacted := helps.BuildAntigravityCompactionResponse(c.scope.Model, capsule, 0, 0, 0)
	return responsesCompactionUsage(compacted, "usage", root.Get("usage"))
}

func (e *codexExecutor) streamLocalCompaction(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
	model, token, endpoint string,
) (*cliproxyexecutor.StreamResult, error) {
	result, err := e.executeResponse(ctx, auth, req, opts, model, token, endpoint)
	if err != nil {
		return nil, err
	}
	if state := codexCompactionFromContext(ctx); state != nil && state.claude != nil {
		return streamClaudeGPTCompaction(result)
	}
	return streamResponsesCompaction(result)
}
