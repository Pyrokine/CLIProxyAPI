package chat_completions

import (
	"context"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/interfaces"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/translator"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func init() {
	translator.Register(
		constant.OpenAI,
		constant.Claude,
		convertOpenAIRequestToClaudeDefault,
		interfaces.TranslateResponse{
			Stream:    convertClaudeResponseToOpenAI,
			NonStream: convertClaudeResponseToOpenAINonStream,
		},
	)
	sdktranslator.RegisterRequestEnvelope(
		sdktranslator.FormatOpenAI, sdktranslator.FormatClaude,
		func(ctx context.Context, req sdktranslator.RequestEnvelope) sdktranslator.RequestEnvelope {
			req.Body, req.Err = convertOpenAIRequestToClaudeChecked(
				ctx, req.Model, req.Body, req.Stream, false, req.ModelInfo,
			)
			return req
		},
	)

}
