package responses

import (
	"context"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/interfaces"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/translator"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func init() {
	translator.Register(
		constant.OpenaiResponse,
		constant.Claude,
		convertOpenAIResponsesRequestToClaudeDefault,
		interfaces.TranslateResponse{
			Stream:    convertClaudeResponseToOpenAIResponses,
			NonStream: convertClaudeResponseToOpenAIResponsesNonStream,
		},
	)
	sdktranslator.RegisterRequestEnvelope(
		sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude,
		func(ctx context.Context, req sdktranslator.RequestEnvelope) sdktranslator.RequestEnvelope {
			req.Body, req.Err = convertOpenAIResponsesRequestToClaudeChecked(
				ctx, req.Model, req.Body, req.Stream, false,
			)
			return req
		},
	)

}
