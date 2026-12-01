package responses

import (
	"crypto/sha256"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type geminiResponseImageSnapshot struct {
	format string
	digest [sha256.Size]byte
}

type geminiResponseImageSnapshots map[[2]int]geminiResponseImageSnapshot

func (images *geminiResponseImageSnapshots) item(part gjson.Result, id string, candidate, index int) ([]byte, bool) {
	inline := part.Get("inlineData")
	if !inline.Exists() {
		inline = part.Get("inline_data")
	}
	mime := inline.Get("mimeType").String()
	if mime == "" {
		mime = inline.Get("mime_type").String()
	}
	data := inline.Get("data")
	format, isImage := strings.CutPrefix(strings.ToLower(strings.TrimSpace(mime)), "image/")
	if !isImage || format == "" || data.Type != gjson.String || data.Str == "" || part.Get("thought").Bool() {
		return nil, false
	}
	switch format {
	case "svg+xml":
		format = "svg"
	case "jpg":
		format = "jpeg"
	}
	key := [2]int{candidate, index}
	snapshot := geminiResponseImageSnapshot{format, sha256.Sum256([]byte(data.Str))}
	if prior, ok := (*images)[key]; ok && prior == snapshot {
		return nil, true
	}
	if *images == nil {
		*images = make(geminiResponseImageSnapshots)
	}
	(*images)[key] = snapshot
	item := []byte(`{"type":"image_generation_call","id":"","status":"completed","result":"","output_format":""}`)
	item, _ = sjson.SetBytes(item, "id", id)
	item, _ = sjson.SetRawBytes(item, "result", []byte(data.Raw))
	item, _ = sjson.SetBytes(item, "output_format", format)
	if signature := firstNonEmptyMediaValue(
		part.Get("thoughtSignature").String(), part.Get("thought_signature").String(),
	); signature != "" {
		item, _ = sjson.SetBytes(item, "thought_signature", signature)
	}
	return item, true
}
