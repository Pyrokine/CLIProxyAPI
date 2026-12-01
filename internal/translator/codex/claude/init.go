package claude

import (
	"context"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/interfaces"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/translator"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func init() {
	translator.Register(
		constant.Claude,
		constant.Codex,
		ConvertClaudeRequestToCodex,
		interfaces.TranslateResponse{
			Stream:     ConvertCodexResponseToClaude,
			NonStream:  ConvertCodexResponseToClaudeNonStream,
			TokenCount: tokenCount,
		},
	)
	sdktranslator.RegisterRequestEnvelope(
		sdktranslator.FormatClaude, sdktranslator.FormatCodex,
		func(ctx context.Context, req sdktranslator.RequestEnvelope) sdktranslator.RequestEnvelope {
			return ConvertClaudeRequestToCodexEnvelope(ctx, req, false)
		},
	)
}

func ConvertClaudeRequestToCodexEnvelope(
	ctx context.Context, req sdktranslator.RequestEnvelope, preserveCompatThinkingBlocks bool,
) sdktranslator.RequestEnvelope {
	req.Body, req.Err = convertClaudeRequestToCodexWithContext(ctx, req.Model, req.Body, preserveCompatThinkingBlocks)
	return req
}
