package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type devinCompaction struct {
	scope   helps.AntigravityCompactionScope
	summary bool
}

func devinCompactionRequested(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return opts.SourceFormat == sdktranslator.FormatOpenAIResponse &&
		(opts.Alt == "responses/compact" || helps.HasResponsesCompactionTrigger(req.Payload) ||
			helps.HasResponsesCompactionTrigger(opts.OriginalRequest))
}

func prepareDevinCompaction(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req *cliproxyexecutor.Request,
	opts *cliproxyexecutor.Options,
) (*devinCompaction, error) {
	if opts.SourceFormat != sdktranslator.FormatOpenAIResponse {
		return nil, nil
	}
	summary := devinCompactionRequested(*req, *opts)
	if !summary && !hasDevinLocalCompaction(req.Payload) && !hasDevinLocalCompaction(opts.OriginalRequest) {
		return nil, nil
	}

	sessionID := antigravityCompactionSessionID(*req, *opts)
	for _, metadata := range []map[string]any{opts.Metadata, req.Metadata} {
		if id := metadataString(metadata, cliproxyexecutor.DerivedSessionIDMetadataKey); id != "" &&
			sessionID == cliproxysession.BoundSessionIdentity("derived:"+id) {
			sessionID = ""
		}
	}
	caller := usage.APIKeyIdentityFromContext(ctx)
	if caller == "" {
		caller = metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	token, endpoint, _ := devinAuthCredentials(auth)
	if auth == nil || token == "" || caller == "" || sessionID == "" {
		return nil, devinRequestError(
			errors.New("compaction requires a selected credential, caller and stable session"),
		)
	}
	model := thinking.ParseSuffix(req.Model).ModelName
	// The usage reporter may assign Auth.Index after the first request.
	owner := sha256.Sum256(
		fmt.Appendf(
			nil, "%q:%d:%q:%q:%q", strings.TrimSpace(auth.ID), auth.Generation,
			strings.TrimRight(endpoint, "/"), caller, token,
		),
	)
	state := &devinCompaction{
		scope: helps.AntigravityCompactionScope{
			Provider: "devin", Owner: fmt.Sprintf("%x", owner), Session: sessionID, Model: model,
		},
		summary: summary,
	}

	same := bytes.Equal(req.Payload, opts.OriginalRequest)
	expanded, err := expandDevinCompactionHistory(req.Payload, state.scope)
	if err != nil {
		return nil, devinRequestError(err)
	}
	req.Payload = expanded
	if same {
		opts.OriginalRequest = req.Payload
	} else if opts.OriginalRequest, err = expandDevinCompactionHistory(opts.OriginalRequest, state.scope); err != nil {
		return nil, devinRequestError(err)
	}
	if !summary {
		return state, nil
	}

	payload := req.Payload
	if len(payload) == 0 ||
		(!helps.HasResponsesCompactionTrigger(payload) && helps.HasResponsesCompactionTrigger(opts.OriginalRequest)) {
		payload = opts.OriginalRequest
	}
	if devinResponseFormat(*opts) != sdktranslator.FormatOpenAIResponse ||
		strings.TrimSpace(gjson.GetBytes(payload, "previous_response_id").String()) != "" {
		return nil, devinRequestError(errors.New("compaction requires complete inline Responses history"))
	}
	req.Payload = helps.PrepareAntigravityCompactionSummaryPayload(payload, model)
	opts.OriginalRequest = req.Payload
	opts.Stream = false
	return state, nil
}

func hasDevinLocalCompaction(payload []byte) bool {
	for _, item := range gjson.GetBytes(payload, "input").Array() {
		if item.Get("type").String() == "compaction" &&
			strings.HasPrefix(item.Get("encrypted_content").String(), responsesCompactionCapsulePrefix) {
			return true
		}
	}
	return false
}

func expandDevinCompactionHistory(payload []byte, scope helps.AntigravityCompactionScope) ([]byte, error) {
	if !helps.HasResponsesCompactionItem(payload) {
		return payload, nil
	}
	input := gjson.GetBytes(payload, "input").Array()
	items := make([]string, 0, len(input))
	for _, item := range input {
		if item.Get("type").String() == "compaction" {
			capsule := item.Get("encrypted_content").String()
			if !strings.HasPrefix(capsule, responsesCompactionCapsulePrefix) {
				continue // Devin cannot consume another provider's opaque history.
			}
			if len(capsule) > responsesCompactionCapsuleMaxBytes {
				return nil, errors.New("compaction capsule exceeds the size limit")
			}
		}
		items = append(items, item.Raw)
	}
	if len(items) != len(input) {
		var err error
		payload, err = sjson.SetRawBytes(payload, "input", []byte("["+strings.Join(items, ",")+"]"))
		if err != nil {
			return nil, err
		}
	}
	return helps.ExpandAntigravityCompactionCapsules(payload, scope)
}

func buildDevinCompactionResponse(translated []byte, scope helps.AntigravityCompactionScope) ([]byte, error) {
	root := gjson.ParseBytes(translated)
	if root.Get("status").String() != "completed" {
		return nil, devinProtocolError("compaction summary did not complete")
	}
	for _, item := range root.Get("output").Array() {
		switch item.Get("type").String() {
		case "message", "reasoning":
		default:
			return nil, devinProtocolError("compaction summary contained a non-text response item")
		}
	}
	text, err := helps.ExtractAntigravitySummaryText(translated)
	if err != nil || strings.TrimSpace(text) == "" {
		return nil, devinProtocolError("compaction summary contained no text")
	}
	if len(text) > responsesCompactionSummaryMaxBytes {
		return nil, devinProtocolError("compaction summary exceeds the size limit")
	}
	capsule, err := helps.SealAntigravityCompaction(text, scope)
	if err != nil {
		return nil, devinProtocolError("compaction summary could not be sealed")
	}
	if len(capsule) > responsesCompactionCapsuleMaxBytes {
		return nil, devinProtocolError("compaction capsule exceeds the size limit")
	}
	result := helps.BuildAntigravityCompactionResponse(scope.Model, capsule, 0, 0, 0)
	return responsesCompactionUsage(result, "usage", root.Get("usage"))
}
