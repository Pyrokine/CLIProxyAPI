package pluginhost

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coresession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func mayContainCompaction(payload []byte) bool {
	return bytes.Contains(payload, []byte("compaction")) || bytes.Contains(payload, []byte(`\u`))
}

func (a *executorAdapter) needsCompactionSummary(req coreexecutor.Request, opts coreexecutor.Options) bool {
	const responses = sdktranslator.FormatOpenAIResponse
	if executorInputFormat(req, opts) != responses ||
		executorFormatContains(a.inputFormats, responses) && executorFormatContains(a.outputFormats, responses) {
		return false
	}
	return opts.Alt == "responses/compact" ||
		mayContainCompaction(req.Payload) && helps.HasResponsesCompactionTrigger(req.Payload) ||
		mayContainCompaction(opts.OriginalRequest) && helps.HasResponsesCompactionTrigger(opts.OriginalRequest)
}

// Only the selected plugin may process the summary. The host owns the capsule and validates replay before translation.
func (a *executorAdapter) prepareCompaction(
	ctx context.Context, auth *coreauth.Auth, req *coreexecutor.Request, opts *coreexecutor.Options,
	summary bool, inputFormat sdktranslator.Format,
) (*helps.AntigravityCompactionScope, error) {
	var local bool
	for _, payload := range [][]byte{req.Payload, opts.OriginalRequest} {
		if !mayContainCompaction(payload) {
			continue
		}
		for _, item := range gjson.GetBytes(payload, "input").Array() {
			if item.Get("type").String() != "compaction" {
				continue
			}
			capsule := item.Get("encrypted_content").String()
			if !strings.HasPrefix(capsule, "cpa-ag-compact-v1:") {
				if inputFormat != sdktranslator.FormatOpenAIResponse || summary {
					return nil, coreauth.NewRequestScopedError("native compaction requires a Responses plugin", 400)
				}
				continue
			}
			if len(capsule) > 1<<20 {
				return nil, coreauth.NewRequestScopedError("compaction capsule exceeds the size limit", 400)
			}
			local = true
		}
	}
	if !summary && !local {
		return nil, nil
	}
	caller := usage.APIKeyIdentityFromContext(ctx)
	if caller == "" {
		caller, _ = opts.Metadata[coreexecutor.CallerScopeMetadataKey].(string)
	}
	session := helps.AntigravitySessionIdentity(opts.Metadata, req.Metadata)
	if session == "" {
		for _, key := range []string{"Session-Id", "Session_id"} {
			if id := coresession.NormalizeExplicitID(opts.Headers.Get(key)); id != "" {
				session = coresession.BoundSessionIdentity("codex:" + id)
				break
			}
		}
	}
	if auth == nil || strings.TrimSpace(auth.ID) == "" || strings.TrimSpace(caller) == "" || session == "" {
		return nil, coreauth.NewRequestScopedError("compaction requires a credential, caller and stable session", 400)
	}
	scope := &helps.AntigravityCompactionScope{
		Provider: "plugin:" + a.pluginID + ":" + a.provider, Model: req.Model, Session: session,
		Owner: fmt.Sprintf("%q:%d:%q", auth.ID, auth.Generation, caller),
	}
	if local {
		for _, payload := range []*[]byte{&req.Payload, &opts.OriginalRequest} {
			expanded, err := helps.ExpandAntigravityCompactionCapsules(*payload, *scope)
			if err != nil {
				return nil, coreauth.NewRequestScopedError("invalid compaction capsule for this request", 400)
			}
			*payload = expanded
		}
	}
	if !summary {
		return nil, nil
	}
	if executorRequestedFormat(*req, *opts) != sdktranslator.FormatOpenAIResponse ||
		gjson.GetBytes(req.Payload, "previous_response_id").String() != "" ||
		gjson.GetBytes(req.Payload, "type").String() == "response.append" || !hasPluginSummaryInput(req.Payload) {
		return nil, coreauth.NewRequestScopedError("compaction requires complete inline Responses history", 400)
	}
	req.Payload = helps.PrepareAntigravityCompactionSummaryPayload(req.Payload, req.Model)
	opts.OriginalRequest = req.Payload
	opts.Alt = ""
	opts.Stream = false
	return scope, nil
}

func hasPluginSummaryInput(payload []byte) bool {
	input := gjson.GetBytes(payload, "input")
	if input.Type == gjson.String {
		return strings.TrimSpace(input.String()) != ""
	}
	for _, item := range input.Array() {
		if item.Get("type").String() == "compaction_trigger" {
			continue
		}
		content := item.Get("content")
		if content.Type == gjson.String && strings.TrimSpace(content.String()) != "" ||
			content.IsArray() && len(content.Array()) > 0 {
			return true
		}
	}
	return false
}

func pluginSummaryResponse(scope *helps.AntigravityCompactionScope, payload, native []byte) ([]byte, error) {
	if choices := gjson.GetBytes(native, "choices"); choices.IsArray() &&
		(len(choices.Array()) != 1 || choices.Get("0.finish_reason").String() != "stop") {
		return nil, coreauth.NewRequestScopedError("plugin summary did not finish", http.StatusBadGateway)
	}
	if gjson.GetBytes(payload, "status").String() != "completed" {
		return nil, coreauth.NewRequestScopedError("incomplete plugin summary", http.StatusBadGateway)
	}
	for _, item := range gjson.GetBytes(payload, "output").Array() {
		switch item.Get("type").String() {
		case "message", "reasoning":
		default:
			return nil, coreauth.NewRequestScopedError("unexpected plugin summary output", http.StatusBadGateway)
		}
	}
	text, err := helps.ExtractAntigravitySummaryText(payload)
	if err != nil || strings.TrimSpace(text) == "" || len(text) > 128<<10 {
		return nil, coreauth.NewRequestScopedError("invalid plugin summary text", http.StatusBadGateway)
	}
	capsule, err := helps.SealAntigravityCompaction(text, *scope)
	if err != nil {
		return nil, coreauth.NewRequestScopedError("cannot seal plugin summary", http.StatusBadGateway)
	}
	result := helps.BuildAntigravityCompactionResponse(scope.Model, capsule, 0, 0, 0)
	return setPluginSummaryUsage(result, "usage", gjson.GetBytes(payload, "usage"))
}

func setPluginSummaryUsage(payload []byte, path string, stats gjson.Result) ([]byte, error) {
	if stats.IsObject() {
		return sjson.SetRawBytes(payload, path, []byte(stats.Raw))
	}
	return sjson.DeleteBytes(payload, path)
}

func pluginSummaryStream(resp coreexecutor.Response) (*coreexecutor.StreamResult, error) {
	model := gjson.GetBytes(resp.Payload, "model").String()
	capsule := gjson.GetBytes(resp.Payload, "output.0.encrypted_content").String()
	frames := helps.BuildAntigravityCompactionStreamChunks(model, capsule, 0, 0, 0)
	out := make(chan coreexecutor.StreamChunk, len(frames))
	for _, frame := range frames {
		if bytes.HasPrefix(frame, []byte("event: response.completed\n")) {
			data, _ := executorSSEData(frame)
			updated, err := setPluginSummaryUsage(data, "response.usage", gjson.GetBytes(resp.Payload, "usage"))
			if err != nil {
				return nil, err
			}
			frame = append(append([]byte("event: response.completed\ndata: "), updated...), '\n', '\n')
		}
		out <- coreexecutor.StreamChunk{Payload: frame}
	}
	close(out)
	headers := resp.Headers
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	return &coreexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}
