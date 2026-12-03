package claude

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestAntigravityClaudeDoesNotInventWebSearch(t *testing.T) {
	original := []byte(`{"tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	request := []byte(`{"request":{"tools":[{"googleSearch":{}}]}}`)
	response := []byte(
		`{"response":{"candidates":[{"content":{"parts":[{"text":"visible"}]},"finishReason":` +
			`"STOP","groundingMetadata":{"webSearchQueries":[null," "]}}]}}`,
	)
	out := convertAntigravityResponseToClaudeNonStream(t.Context(), "gemini-test", original, request, response, nil)
	if gjson.GetBytes(out, "content.0.text").Str != "visible" || gjson.GetBytes(out, "usage.server_tool_use").Exists() {
		t.Fatalf("empty grounding was translated to a search: %s", out)
	}
}

func TestAntigravityClaudeGroundingOnlyCitesVisibleUTF8Text(t *testing.T) {
	root := gjson.Parse(
		`{"response":{"candidates":[{"content":{"parts":[{"text":"hidden","thought":true},` +
			`{"text":"tool","functionCall":{"name":"test"}},{"text":"京abc"}]}}]}}`,
	)
	text := antigravityTextContent(root)
	if text != "京abc" {
		t.Fatalf("groundable text = %q", text)
	}
	metadata := gjson.Parse(
		`{"groundingChunks":[{"web":{"uri":"https://example.test"}}],"groundingSupports":[
		{"segment":{"startIndex":3,"endIndex":5},"groundingChunkIndices":[0]},
		{"segment":{"startIndex":0,"endIndex":3},"groundingChunkIndices":[0]},
		{"segment":{"startIndex":1,"endIndex":2},"groundingChunkIndices":[0]}]}`,
	)
	blocks := buildWebSearchCitedTextBlocks(text, parseWebSearchGroundingSupports(metadata))
	if len(blocks) != 3 || blocks[0].Text != "京" || blocks[1].Text != "ab" || blocks[2].Text != "c" ||
		len(blocks[0].Citations) != 1 || len(blocks[1].Citations) != 1 {
		t.Fatalf("unexpected citation blocks: %+v", blocks)
	}
}

func TestAntigravityClaudeNativeToolIDsPreserveFirstAndDisambiguate(t *testing.T) {
	body := []byte(`{"response":{"candidates":[{"content":{"parts":[
		{"functionCall":{"id":"native_id","name":"lookup","args":{}}},
		{"functionCall":{"id":"native_id","name":"lookup","args":{}}},
		{"functionCall":{"name":"lookup","args":{}}}
	]},"finishReason":"STOP"}]}}`)
	out := convertAntigravityResponseToClaudeNonStream(t.Context(), "claude-sonnet-4-6", nil, nil, body, nil)
	first := gjson.GetBytes(out, "content.0.id").Str
	second := gjson.GetBytes(out, "content.1.id").Str
	third := gjson.GetBytes(out, "content.2.id").Str
	if first != "native_id" || !strings.HasPrefix(second, "toolu_") || !strings.HasPrefix(third, "toolu_") ||
		second == third {
		t.Fatalf("tool IDs were not preserved and disambiguated: %s", out)
	}
}

func TestAntigravityClaudeRejectsInvalidAttachmentEncoding(t *testing.T) {
	body := []byte(
		`{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64",` +
			`"media_type":"image/png","data":"not*base64"}}]}]}`,
	)
	if out, err := convertClaudeRequestToAntigravityChecked(t.Context(), "gemini-test", body, false); err == nil ||
		out != nil {
		t.Fatalf("invalid attachment was not rejected: %s, %v", out, err)
	}
}
