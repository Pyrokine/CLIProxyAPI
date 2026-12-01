package chat_completions

import (
	"math"
	"strconv"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const codexUnknownTextIndex = -1

type codexChatTextKey struct {
	itemID       string
	outputIndex  int64
	contentIndex int64
}

type codexChatTextPart struct {
	itemID       string
	offset       int64
	emittedBytes int
}

func codexChatTextIndex(value gjson.Result) int64 {
	if value.Type == gjson.Number {
		if index, err := strconv.ParseInt(value.Raw, 10, 64); err == nil && index >= 0 {
			return index
		}
	}
	return codexUnknownTextIndex
}

func (params *convertCliToOpenAIParams) textPart(
	event gjson.Result,
	contentIndex int64,
	create bool,
) *codexChatTextPart {
	id := event.Get("item_id").Str
	if id == "" {
		id = event.Get("item.id").Str
	}
	output := codexChatTextIndex(event.Get("output_index"))
	byID := codexChatTextKey{id, codexUnknownTextIndex, contentIndex}
	byIndex := codexChatTextKey{"", output, contentIndex}
	var part *codexChatTextPart
	if id != "" {
		part = params.textParts[byID]
	}
	if part == nil && (output >= 0 || id == "") {
		candidate := params.textParts[byIndex]
		if candidate != nil && (id == "" || candidate.itemID == "" || id == candidate.itemID) {
			part = candidate
		}
	}
	if part == nil {
		if !create {
			return nil
		}
		part = &codexChatTextPart{offset: params.emittedTextRunes}
	}
	if params.textParts == nil {
		params.textParts = make(map[codexChatTextKey]*codexChatTextPart)
	}
	if id != "" {
		part.itemID = id
		params.textParts[byID] = part
	}
	if output >= 0 || id == "" {
		params.textParts[byIndex] = part
	}
	return part
}

func (params *convertCliToOpenAIParams) hasUnlocatedText(event gjson.Result, contentIndex int64) bool {
	return params.textPart(event, codexUnknownTextIndex, false) != nil ||
		params.textParts[codexChatTextKey{"", codexUnknownTextIndex, contentIndex}] != nil ||
		params.textParts[codexChatTextKey{"", codexUnknownTextIndex, codexUnknownTextIndex}] != nil
}

func codexChatURLCitations(value gjson.Result, offset int64, seen map[string]struct{}) [][]byte {
	var annotations []gjson.Result
	if value.IsArray() {
		annotations = value.Array()
	} else if value.IsObject() {
		annotations = []gjson.Result{value}
	}
	var citations [][]byte
	for _, annotation := range annotations {
		if annotation.Get("type").String() != "url_citation" {
			continue
		}
		startValue, endValue := annotation.Get("start_index"), annotation.Get("end_index")
		if startValue.Type != gjson.Number || endValue.Type != gjson.Number {
			continue
		}
		start, end := startValue.Int(), endValue.Int()
		if offset < 0 || start < 0 || end < start || end > math.MaxInt64-offset {
			continue
		}
		start += offset
		end += offset
		url := annotation.Get("url").String()
		if url == "" {
			continue
		}
		key := url + "\x00" + strconv.FormatInt(start, 10) + "\x00" + strconv.FormatInt(end, 10)
		if _, exists := seen[key]; exists {
			continue
		}
		citation := []byte(`{"type":"url_citation","url":"","title":"","start_index":0,"end_index":0}`)
		citation, _ = sjson.SetBytes(citation, "url", url)
		citation, _ = sjson.SetBytes(citation, "title", annotation.Get("title").String())
		citation, _ = sjson.SetBytes(citation, "start_index", start)
		citation, _ = sjson.SetBytes(citation, "end_index", end)
		if seen != nil {
			seen[key] = struct{}{}
		}
		citations = append(citations, citation)
	}
	return citations
}

func codexStreamURLCitations(event gjson.Result, params *convertCliToOpenAIParams) [][]byte {
	var citations [][]byte
	appendAt := func(value gjson.Result, contentIndex int64) {
		var offset int64
		if part := params.textPart(event, contentIndex, false); part != nil {
			offset = part.offset
		}
		citations = append(citations, codexChatURLCitations(value, offset, params.citationKeys)...)
	}
	contentIndex := codexChatTextIndex(event.Get("content_index"))
	for _, path := range []string{"annotation", "annotations", "part.annotations", "item.annotations"} {
		appendAt(event.Get(path), contentIndex)
	}
	for index, content := range event.Get("item.content").Array() {
		appendAt(content.Get("annotations"), int64(index))
	}
	return citations
}
