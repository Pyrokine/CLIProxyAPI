package gemini

import (
	"bytes"
	"context"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
)

type nativeGeminiStream struct {
	finished, emitted bool
	model, id         string
	preview           []byte
}

// A preview becomes final only after an actual finish and a clean end with no native usage.
func passthroughGeminiResponseStream(ctx context.Context, _ string, _, _, rawJSON []byte, param *any) [][]byte {
	if payload, ok := bytes.CutPrefix(rawJSON, []byte("data:")); ok {
		rawJSON = bytes.TrimSpace(payload)
	}
	var state *nativeGeminiStream
	if param != nil && (ctx == nil || util.AltValue(ctx) == "") {
		if *param == nil {
			*param = &nativeGeminiStream{}
		}
		state, _ = (*param).(*nativeGeminiStream)
	}
	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		if state == nil || !state.finished || state.emitted || len(state.preview) == 0 {
			return nil
		}
		state.emitted = true
		out, _ := sjson.SetRawBytes([]byte(`{}`), "usageMetadata", state.preview)
		if state.model != "" {
			out, _ = sjson.SetBytes(out, "modelVersion", state.model)
		}
		if state.id != "" {
			out, _ = sjson.SetBytes(out, "responseId", state.id)
		}
		return [][]byte{out}
	}
	if state != nil && !state.emitted {
		root := gjson.ParseBytes(rawJSON)
		state.finished = state.finished || translatorcommon.GeminiTerminalFinish(root) != ""
		if response := root.Get("response"); response.IsObject() {
			root = response
		}
		text := func(v gjson.Result) bool { return v.Type == gjson.String && v.Str != "" }
		if state.model == "" {
			state.model = strings.Clone(translatorcommon.GeminiField(root, text, "modelVersion", "model_version").Str)
		}
		if state.id == "" {
			state.id = strings.Clone(translatorcommon.GeminiField(root, text, "responseId", "response_id").Str)
		}
		if root.Get("usageMetadata").IsObject() || root.Get("usage_metadata").IsObject() {
			state.preview, state.emitted = nil, true
		} else if usage := translatorcommon.GeminiField(
			root, gjson.Result.IsObject, "cpaUsageMetadata", "cpa_usage_metadata",
		); usage.Exists() && gjson.Valid(usage.Raw) {
			state.preview = append(state.preview[:0], usage.Raw...)
		}
	}
	return [][]byte{rawJSON}
}

func passthroughGeminiResponseNonStream(_ context.Context, _ string, _, _, rawJSON []byte, _ *any) []byte {
	return rawJSON
}

func tokenCount(_ context.Context, count int64) []byte {
	return translatorcommon.GeminiTokenCountJSON(count)
}
