package chat_completions

import (
	"math"
	"strconv"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const codexUnknownTextIndex = -1

func codexChatTextIndex(value gjson.Result) int64 {
	if value.Type == gjson.Number {
		if index, err := strconv.ParseInt(value.Raw, 10, 64); err == nil && index >= 0 {
			return index
		}
	}
	return codexUnknownTextIndex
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
