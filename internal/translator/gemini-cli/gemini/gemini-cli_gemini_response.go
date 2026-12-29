package gemini

import (
	"bytes"
	"context"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
)

type cliResponseArray struct {
	started, done bool
}

// convertGeminiCliResponseToGemini unwraps SSE responses and emits a single array for JSON streams.
func convertGeminiCliResponseToGemini(ctx context.Context, _ string, _, _, rawJSON []byte, param *any) [][]byte {
	rawJSON = bytes.TrimSpace(bytes.TrimPrefix(rawJSON, []byte("data:")))
	if util.AltValue(ctx) == "" {
		var chunk []byte
		if response := gjson.GetBytes(rawJSON, "response"); response.Exists() {
			chunk = []byte(response.Raw)
		}
		return [][]byte{chunk}
	}

	// The CLI executor sends one array element per call, followed by [DONE].
	var state cliResponseArray
	if param != nil {
		state, _ = (*param).(cliResponseArray)
		if state.done {
			return nil
		}
	}
	var chunk []byte
	state.done = bytes.Equal(rawJSON, []byte("[DONE]"))
	if !state.done {
		root := gjson.ParseBytes(rawJSON)
		state.done = root.IsArray() || param == nil
		for _, item := range root.Array() {
			response := item.Get("response")
			if !response.Exists() {
				continue
			}
			if state.started {
				chunk = append(chunk, ',')
			} else {
				chunk = append(chunk, '[')
				state.started = true
			}
			chunk = append(chunk, response.Raw...)
		}
	}
	if state.done {
		if !state.started {
			chunk = append(chunk, '[')
		}
		chunk = append(chunk, ']')
	}
	if param != nil {
		*param = state
	}
	if len(chunk) == 0 {
		return nil
	}
	return [][]byte{chunk}
}

// convertGeminiCliResponseToGeminiNonStream retains the original payload when the response is unwrapped.
func convertGeminiCliResponseToGeminiNonStream(
	_ context.Context,
	_ string,
	_, _, rawJSON []byte,
	_ *any,
) []byte {
	responseResult := gjson.GetBytes(rawJSON, "response")
	if responseResult.Exists() {
		return []byte(responseResult.Raw)
	}
	return rawJSON
}

func tokenCount(_ context.Context, count int64) []byte {
	return translatorcommon.GeminiTokenCountJSON(count)
}
