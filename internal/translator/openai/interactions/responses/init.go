package responses

import (
	"context"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/interfaces"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/translator"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func init() {
	translator.Register(
		constant.OpenaiResponse,
		constant.Interactions,
		convertOpenAIResponsesRequestToInteractions,
		interfaces.TranslateResponse{
			Stream:    convertInteractionsResponseToOpenAIResponses,
			NonStream: convertInteractionsResponseToOpenAIResponsesNonStream,
		},
	)
	sdktranslator.RegisterRequestEnvelope(
		sdktranslator.FormatOpenAIResponse,
		sdktranslator.FormatInteractions,
		func(ctx context.Context, req sdktranslator.RequestEnvelope) sdktranslator.RequestEnvelope {
			policy := translatorcommon.DevinResponsesReasoningFromContext(ctx)
			req.Body, req.Err = convertOpenAIResponsesRequestToInteractionsChecked(
				req.Model, req.Body, req.Stream, policy.ReplayType,
			)
			return req
		},
	)
	translator.Register(
		constant.Interactions,
		constant.OpenaiResponse,
		convertInteractionsRequestToOpenAIResponses,
		interfaces.TranslateResponse{
			Stream:    convertOpenAIResponsesResponseToInteractions,
			NonStream: convertOpenAIResponsesResponseToInteractionsNonStream,
		},
	)
}
