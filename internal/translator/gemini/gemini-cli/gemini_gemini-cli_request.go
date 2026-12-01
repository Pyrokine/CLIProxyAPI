// Package geminiCLI provides request translation from Gemini CLI to Gemini format.
// It handles parsing and transforming Claude API requests into the internal client format,
// extracting model information, system instructions, message contents, and tool declarations.
// The package also performs JSON data cleaning and transformation to ensure compatibility
// between Claude API format and the internal client's expected format.
package geminiCLI

import (
	"fmt"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/gemini/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
)

// convertGeminiCLIRequestToGemini transforms a Gemini CLI request into Gemini API format.
// It extracts the model name, system instruction, message contents, and tool declarations
// from the raw JSON request and returns them in the format expected by the Gemini API.
func convertGeminiCLIRequestToGemini(_ string, inputRawJSON []byte, _ bool) []byte {
	rawJSON := translatorcommon.UnwrapGeminiCLIRequest(inputRawJSON, gjson.GetBytes(inputRawJSON, "model").String())

	toolsResult := gjson.GetBytes(rawJSON, "tools")
	if toolsResult.Exists() && toolsResult.IsArray() {
		toolResults := toolsResult.Array()
		for i := range toolResults {
			functionDeclarationsResult := gjson.GetBytes(rawJSON, fmt.Sprintf("tools.%d.function_declarations", i))
			if functionDeclarationsResult.Exists() && functionDeclarationsResult.IsArray() {
				functionDeclarationsResults := functionDeclarationsResult.Array()
				for j := range functionDeclarationsResults {
					parametersResult := gjson.GetBytes(
						rawJSON, fmt.Sprintf("tools.%d.function_declarations.%d.parameters", i, j),
					)
					if parametersResult.Exists() {
						strJson, _ := util.RenameKey(
							string(rawJSON), fmt.Sprintf("tools.%d.function_declarations.%d.parameters", i, j),
							fmt.Sprintf("tools.%d.function_declarations.%d.parametersJsonSchema", i, j),
						)
						rawJSON = []byte(strJson)
					}
				}
			}
		}
	}

	rawJSON = translatorcommon.ReplayGeminiCLIModelSignatures(rawJSON, "contents")

	rawJSON = common.CleanToolSchemas(rawJSON)
	return common.AttachDefaultSafetySettings(rawJSON, "safetySettings")
}
