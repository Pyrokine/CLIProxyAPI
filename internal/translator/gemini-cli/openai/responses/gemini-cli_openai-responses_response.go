package responses

import (
	"context"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	geminiresp "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/openai/responses"
	"github.com/tidwall/gjson"
)

func convertGeminiCLIResponseToOpenAIResponses(
	ctx context.Context,
	modelName string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
) [][]byte {
	rawJSON = translatorcommon.SSEFramePayload(rawJSON)
	responseResult := gjson.GetBytes(rawJSON, "response")
	if responseResult.Exists() {
		rawJSON = []byte(responseResult.Raw)
	}
	return geminiresp.ConvertGeminiResponseToOpenAIResponses(
		ctx, modelName, originalRequestRawJSON, requestRawJSON, rawJSON, param,
	)
}

func convertGeminiCLIResponseToOpenAIResponsesNonStream(
	ctx context.Context,
	modelName string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
) []byte {
	responseResult := gjson.GetBytes(rawJSON, "response")
	if responseResult.Exists() {
		rawJSON = []byte(responseResult.Raw)
	}

	requestResult := gjson.GetBytes(originalRequestRawJSON, "request")
	if requestResult.Exists() {
		originalRequestRawJSON = []byte(requestResult.Raw)
	}

	requestResult = gjson.GetBytes(requestRawJSON, "request")
	if requestResult.Exists() {
		requestRawJSON = []byte(requestResult.Raw)
	}

	return geminiresp.ConvertGeminiResponseToOpenAIResponsesNonStream(
		ctx, modelName, originalRequestRawJSON, requestRawJSON, rawJSON, param,
	)
}
