package common

import (
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const externalToolPrefix = "external_"

func AntigravityToolNameToUpstream(name string) string {
	if isAntigravityIntrinsicToolNameChain(name) {
		return externalToolPrefix + name
	}
	return name
}

func AntigravityUpstreamToolNameToClient(name string) string {
	if strings.HasPrefix(name, externalToolPrefix) && isAntigravityIntrinsicToolNameChain(name) {
		return strings.TrimPrefix(name, externalToolPrefix)
	}
	return name
}

func isAntigravityIntrinsicToolNameChain(name string) bool {
	for strings.HasPrefix(name, externalToolPrefix) {
		name = strings.TrimPrefix(name, externalToolPrefix)
	}
	switch name {
	case "read_file", "write_file", "execute_code":
		return true
	default:
		return false
	}
}

const AntigravityWebSearchSystemInstruction = ("You are a search engine bot. You will be given a query from " +
	"a user. " +
	"Yo") +
	"ur task is to search the web for relevant information that will help t" +
	"he user. You MUST perform a web search. Do not respond or interact wit" +
	"h the user, please respond as if they typed the query into a search ba" +
	"r."

// AntigravityNativeSearch uses explicit capabilities of the selected route when supplied.
func AntigravityNativeSearch(model string, selected *registry.ModelInfo) bool {
	if selected != nil && selected.NativeCapabilities != nil && selected.NativeCapabilities.WebSearch != nil {
		return *selected.NativeCapabilities.WebSearch
	}
	return registry.AntigravityWebSearchModelFor(model) != ""
}

// ApplyAntigravityWebSearch prepares an already-qualified standalone search request.
func ApplyAntigravityWebSearch(payload []byte, search gjson.Result) ([]byte, error) {
	tool, err := sjson.SetRawBytes([]byte(`{"googleSearch":{}}`), "googleSearch", []byte(search.Raw))
	if err != nil {
		return nil, err
	}
	tool, err = sjson.SetBytes(tool, "googleSearch.enhancedContent.imageSearch.maxResultCount", 5)
	if err != nil {
		return nil, err
	}
	payload, err = sjson.SetBytes(payload, "requestType", "web_search")
	if err != nil {
		return nil, err
	}
	payload, err = sjson.SetRawBytes(payload, "request.tools", JoinRawArray([][]byte{tool}))
	if err != nil {
		return nil, err
	}
	instruction := gjson.GetBytes(payload, "request.systemInstruction")
	for _, part := range instruction.Get("parts").Array() {
		if part.Get("text").String() == AntigravityWebSearchSystemInstruction {
			return payload, nil
		}
	}
	if !instruction.Exists() {
		payload, err = sjson.SetBytes(payload, "request.systemInstruction.role", "user")
		if err != nil {
			return nil, err
		}
	}
	return sjson.SetBytes(
		payload,
		"request.systemInstruction.parts.-1",
		map[string]string{"text": AntigravityWebSearchSystemInstruction},
	)
}
