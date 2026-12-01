package executor

import (
	"context"
	"crypto/sha256"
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
)

func prepareMetaCompaction(
	ctx context.Context, auth *cliproxyauth.Auth, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options,
) (*openAICompatCompaction, error) {
	if opts.SourceFormat != sdktranslator.FormatOpenAIResponse {
		return nil, nil
	}
	summary := openAICompatCompactionTrigger(*req, *opts)
	if !summary && !hasDevinLocalCompaction(req.Payload) && !hasDevinLocalCompaction(opts.OriginalRequest) {
		return nil, nil
	}
	endpoint, key := metaCredentials(auth)
	caller := usage.APIKeyIdentityFromContext(ctx)
	if caller == "" {
		caller = metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	session := antigravityCompactionSessionID(*req, *opts)
	for _, metadata := range []map[string]any{opts.Metadata, req.Metadata} {
		if id := metadataString(metadata, cliproxyexecutor.DerivedSessionIDMetadataKey); id != "" &&
			session == cliproxysession.BoundSessionIdentity("derived:"+id) {
			session = ""
		}
	}
	if auth == nil || strings.TrimSpace(auth.ID) == "" || key == "" || caller == "" || session == "" {
		return nil, openAICompatCompactionRequestError(
			"compaction requires a selected credential, caller and stable session",
		)
	}
	if summary && (cliproxyexecutor.ResponseFormatOrSource(*opts) != sdktranslator.FormatOpenAIResponse ||
		strings.TrimSpace(gjson.GetBytes(req.Payload, "previous_response_id").String()) != "" ||
		strings.TrimSpace(gjson.GetBytes(opts.OriginalRequest, "previous_response_id").String()) != "") {
		return nil, openAICompatCompactionRequestError("compaction requires complete inline Responses history")
	}
	model := thinking.ParseSuffix(req.Model).ModelName
	owner := sha256.Sum256(
		fmt.Appendf(
			nil, "%q:%d:%q:%q:%q", auth.ID, auth.Generation, strings.TrimRight(endpoint, "/"), caller, key,
		),
	)
	state := &openAICompatCompaction{
		scope: helps.AntigravityCompactionScope{
			Provider: "meta", Owner: fmt.Sprintf("%x", owner), Session: session, Model: model,
		},
		summary: summary,
	}
	var err error
	if req.Payload, err = state.expand(req.Payload, true); err != nil {
		return nil, err
	}
	if opts.OriginalRequest, err = state.expand(opts.OriginalRequest, true); err != nil {
		return nil, err
	}
	if summary {
		payload := req.Payload
		if !helps.HasResponsesCompactionTrigger(payload) {
			payload = opts.OriginalRequest
		}
		req.Payload = helps.PrepareAntigravityCompactionSummaryPayload(payload, model)
		opts.OriginalRequest = req.Payload
	}
	return state, nil
}
