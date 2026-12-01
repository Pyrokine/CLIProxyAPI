// Package geminiCLI provides request translation functionality for Gemini to OpenAI API.
// It handles parsing and transforming Gemini API requests into OpenAI Chat Completions API format,
// extracting model information, generation config, message contents, and tool declarations.
// The package performs JSON data transformation to ensure compatibility
// between Gemini API format and OpenAI API's expected format.
package geminiCLI

import (
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	oagemini "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/openai/gemini"
)

// convertGeminiCLIRequestToOpenAI parses and transforms a Gemini API request into OpenAI Chat Completions API format.
// It extracts the model name, generation config, message contents, and tool declarations
// from the raw JSON request and returns them in the format expected by the OpenAI API.
func convertGeminiCLIRequestToOpenAI(modelName string, inputRawJSON []byte, stream bool) []byte {
	rawJSON := translatorcommon.UnwrapGeminiCLIRequest(inputRawJSON, modelName)

	return oagemini.ConvertGeminiRequestToOpenAI(modelName, rawJSON, stream)
}
