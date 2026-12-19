package executor

import (
	"context"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (e *codexExecutor) withCodexCommentary(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
	model, baseURL string,
) context.Context {
	if opts.SourceFormat != sdktranslator.FormatClaude || auth == nil ||
		!strings.EqualFold(strings.TrimSpace(auth.Provider), e.Identifier()) {
		return ctx
	}
	if !sdktranslator.Default().HasRequestTransformer(sdktranslator.FormatClaude, sdktranslator.FormatCodex) {
		return ctx
	}
	visible := e.cfg != nil && e.cfg.Client.Claude.ShowCodexCommentary &&
		cliproxyexecutor.ResponseFormatOrSource(opts) == sdktranslator.FormatClaude
	caller := metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	if caller == "" {
		caller = cliproxysession.CallerScope(apiKeyFromContext(ctx))
	}
	session, _ := helps.ClaudeCodeExecutionScope(ctx, req.Payload, opts.Headers)
	if session == "" {
		if executionID := executionSessionIDFromOptions(opts); executionID != "" {
			session = "execution:" + executionID
		}
	}
	if caller == "" || session == "" || auth.ID == "" || model == "" || baseURL == "" {
		return translatorcommon.WithCodexCommentary(ctx, visible)
	}
	return translatorcommon.WithCodexCommentary(
		ctx, visible, caller, session, auth.ID, model, strings.TrimRight(baseURL, "/"),
	)
}

func codexCommentaryAfterModelSelection(ctx context.Context, selectedModel string, body []byte) context.Context {
	policy := translatorcommon.CodexCommentaryFromContext(ctx)
	if policy.CanReplay() && gjson.GetBytes(body, "model").Str != selectedModel {
		return translatorcommon.WithCodexCommentary(ctx, policy.Visible)
	}
	return ctx
}

type codexCommentaryPhase struct{ itemID, phase string }

type codexCommentaryWirePhases struct {
	items     map[string]string
	positions map[int64]codexCommentaryPhase
}

func codexCommentaryPhases(ctx context.Context, opts cliproxyexecutor.Options) *codexCommentaryWirePhases {
	format := cliproxyexecutor.ResponseFormatOrSource(opts)
	if format == sdktranslator.FormatOpenAI ||
		(format == sdktranslator.FormatClaude && translatorcommon.CodexCommentaryFromContext(ctx).Selected) {
		return &codexCommentaryWirePhases{
			items: make(map[string]string), positions: make(map[int64]codexCommentaryPhase),
		}
	}
	return nil
}

// patch carries an observed phase into a snapshot of the same upstream message.
func (p *codexCommentaryWirePhases) patch(payload []byte) []byte {
	if p == nil {
		return payload
	}
	root := gjson.ParseBytes(payload)
	switch root.Get("type").Str {
	case "response.output_item.added", "response.output_item.done":
		item := root.Get("item")
		index := root.Get("output_index")
		if phase, observed := p.phase(item, index.Int(), index.Type == gjson.Number); !observed && phase != "" {
			payload, _ = sjson.SetBytes(payload, "item.phase", phase)
		}
	case "response.completed", "response.incomplete":
		for index, item := range root.Get("response.output").Array() {
			if phase, observed := p.phase(item, int64(index), true); !observed && phase != "" {
				payload, _ = sjson.SetBytes(payload, "response.output."+strconv.Itoa(index)+".phase", phase)
			}
		}
	}
	return payload
}

func (p *codexCommentaryWirePhases) phase(item gjson.Result, index int64, positioned bool) (
	phase string,
	observed bool,
) {
	if role := item.Get("role").Str; item.Get("type").Str != "message" || (role != "assistant" && role != "") {
		return "", false
	}
	id := item.Get("id").Str
	if phase = item.Get("phase").Str; phase != "" {
		if id != "" {
			p.items[id] = phase
		}
		if positioned {
			p.positions[index] = codexCommentaryPhase{id, phase}
		}
		return phase, true
	}
	if phase = p.items[id]; phase != "" {
		return phase, false
	}
	if saved, ok := p.positions[index]; positioned && ok && (id == "" || saved.itemID == "" || id == saved.itemID) {
		return saved.phase, false
	}
	return "", false
}
