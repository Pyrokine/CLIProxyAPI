package helps

import (
	"strings"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var emptyGeminiUserTurnJSON = []byte(`{"role":"user","parts":[{"text":""}]}`)

// EnsureGeminiLeadingUserContent ensures that the contents array at path starts with a user turn.
func EnsureGeminiLeadingUserContent(payload []byte, path string) []byte {
	role := gjson.GetBytes(payload, path+".0.role").String()
	if role != "model" && role != "assistant" {
		return payload
	}
	contents := util.GetGJSONBytesNoCopy(payload, path)
	if !contents.IsArray() {
		return payload
	}
	contentArray := contents.Array()
	if len(contentArray) == 0 {
		return payload
	}

	contentItems := make([][]byte, 0, len(contentArray)+1)
	contentItems = append(contentItems, emptyGeminiUserTurnJSON)
	for _, content := range contentArray {
		contentItems = append(contentItems, []byte(content.Raw))
	}

	out, errSet := sjson.SetRawBytes(payload, path, translatorcommon.JoinRawArray(contentItems))
	if errSet != nil {
		return payload
	}
	return out
}

func geminiFunctionResponseContent(content gjson.Result) (result, media bool) {
	for _, part := range content.Get("parts").Array() {
		for _, field := range []string{"functionResponse", "function_response"} {
			response := part.Get(field)
			result = result || response.Exists()
			for _, nested := range response.Get("parts").Array() {
				if nested.Get("inlineData").IsObject() || nested.Get("inline_data").IsObject() ||
					nested.Get("fileData").IsObject() || nested.Get("file_data").IsObject() {
					return true, true
				}
			}
		}
	}
	return result, false
}

// DropGeminiTrailingThoughtOnlyContent removes a replayed reasoning tail while preserving business content.
func DropGeminiTrailingThoughtOnlyContent(payload []byte, path string) []byte {
	contents := gjson.GetBytes(payload, path).Array()
	keep := len(contents)
	for keep > 1 {
		content := contents[keep-1]
		role := content.Get("role").String()
		if role != "model" && role != "assistant" {
			break
		}
		parts := content.Get("parts").Array()
		if len(parts) == 0 {
			break
		}
		thoughtOnly := true
		for _, part := range parts {
			if part.Get("thought").Type != gjson.True {
				thoughtOnly = false
				break
			}
			part.ForEach(
				func(key, _ gjson.Result) bool {
					switch key.Str {
					case "thought", "text", "thoughtSignature", "thought_signature":
						return true
					default:
						thoughtOnly = false
						return false
					}
				},
			)
			if !thoughtOnly {
				break
			}
		}
		if !thoughtOnly {
			break
		}
		keep--
	}
	if keep == len(contents) {
		return payload
	}
	items := make([][]byte, keep)
	for i, content := range contents[:keep] {
		items[i] = []byte(content.Raw)
	}
	out, err := sjson.SetRawBytes(payload, path, translatorcommon.JoinRawArray(items))
	if err != nil {
		return payload
	}
	return out
}

// EnsureGeminiTrailingUserContent adds the user boundary for model turns carrying nested tool-result media.
func EnsureGeminiTrailingUserContent(payload []byte, path string) []byte {
	contents := util.GetGJSONBytesNoCopy(payload, path)
	if !contents.IsArray() {
		return payload
	}
	contentArray := contents.Array()
	if len(contentArray) == 0 {
		return payload
	}
	lastContent := contentArray[len(contentArray)-1]
	lastRole := strings.ToLower(strings.TrimSpace(lastContent.Get("role").String()))
	if lastRole != "model" && lastRole != "assistant" {
		return payload
	}
	if result, media := geminiFunctionResponseContent(lastContent); result && !media {
		return payload
	}

	contentItems := make([][]byte, 0, len(contentArray)+1)
	for _, content := range contentArray {
		contentItems = append(contentItems, []byte(content.Raw))
	}
	contentItems = append(contentItems, emptyGeminiUserTurnJSON)

	out, errSet := sjson.SetRawBytes(payload, path, translatorcommon.JoinRawArray(contentItems))
	if errSet != nil {
		return payload
	}
	return out
}

// ensureGeminiBoundaryUserContent ensures that the contents array at path starts and ends with a user turn.
func ensureGeminiBoundaryUserContent(payload []byte, path string) []byte {
	payload = EnsureGeminiLeadingUserContent(payload, path)
	return EnsureGeminiTrailingUserContent(payload, path)
}
