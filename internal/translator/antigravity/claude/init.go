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
		constant.Antigravity,
		convertClaudeRequestToAntigravity,
		interfaces.TranslateResponse{
			Stream:     convertAntigravityResponseToClaude,
			NonStream:  convertAntigravityResponseToClaudeNonStream,
			TokenCount: tokenCount,
		},
	)
	sdktranslator.RegisterRequestEnvelope(
		sdktranslator.FormatClaude, sdktranslator.FormatAntigravity,
		func(ctx context.Context, req sdktranslator.RequestEnvelope) sdktranslator.RequestEnvelope {
			req.Body, req.Err = convertClaudeRequestToAntigravityChecked(
				ctx, req.Model, req.Body, req.Stream, req.ModelInfo,
			)
			return req
		},
	)
}
