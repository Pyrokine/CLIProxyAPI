package helps

import (
	"encoding/json"
	"strconv"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const unknownResponsesIndex = -1

type responsesOutputAddress struct {
	itemID       string
	outputIndex  int64
	contentIndex int64
	positional   bool
}

type responsesOutputSeen uint8

const (
	responsesItemAdded responsesOutputSeen = 1 << iota
	responsesItemDone
	responsesPartStarted
	responsesPartAdded
	responsesPartDelivered
)

// ResponsesTerminalMessages tracks the message frames received in one Responses stream.
type ResponsesTerminalMessages struct {
	seen         map[responsesOutputAddress]responsesOutputSeen
	nextSequence uint64
}

func responsesFrameIndex(value gjson.Result) int64 {
	if value.Type == gjson.Number {
		if index, err := strconv.ParseInt(value.Raw, 10, 64); err == nil && index >= 0 {
			return index
		}
	}
	return unknownResponsesIndex
}

func (t *ResponsesTerminalMessages) mark(id string, output, content int64, seen responsesOutputSeen) {
	if t.seen == nil {
		t.seen = make(map[responsesOutputAddress]responsesOutputSeen)
	}
	if id == "" {
		t.seen[responsesOutputAddress{"", output, content, false}] |= seen
		return
	}
	t.seen[responsesOutputAddress{id, unknownResponsesIndex, content, false}] |= seen
	if output >= 0 {
		t.seen[responsesOutputAddress{"", output, content, true}] |= seen
	}
}

func (t *ResponsesTerminalMessages) observed(id string, output, content int64) responsesOutputSeen {
	seen := t.seen[responsesOutputAddress{"", output, content, false}]
	if id != "" {
		seen |= t.seen[responsesOutputAddress{id, unknownResponsesIndex, content, false}]
	} else {
		seen |= t.seen[responsesOutputAddress{"", output, content, true}]
	}
	// Unlocated content can overlap any output; do not replay it.
	seen |= t.seen[responsesOutputAddress{
		"", unknownResponsesIndex, content, false,
	}] & (responsesItemDone | responsesPartDelivered)
	return seen
}

// Observe records starts and delivery separately so an empty start cannot hide terminal content.
func (t *ResponsesTerminalMessages) Observe(event gjson.Result) {
	if seq := responsesFrameIndex(event.Get("sequence_number")); seq >= 0 {
		t.nextSequence = max(t.nextSequence, uint64(seq)+1)
	}
	output := responsesFrameIndex(event.Get("output_index"))
	kind := event.Get("type").String()
	if kind == "response.output_item.added" || kind == "response.output_item.done" {
		item := event.Get("item")
		if item.Get("type").String() == "message" {
			seen := responsesItemAdded
			if kind == "response.output_item.done" {
				seen = responsesItemDone
			}
			id := item.Get("id").Str
			t.mark(id, output, unknownResponsesIndex, seen)
			if content := item.Get("content"); kind == "response.output_item.added" && content.IsArray() {
				for index, part := range content.Array() {
					if _, text := responsesTerminalPartText(part); text != "" {
						t.mark(id, output, int64(index), responsesPartAdded|responsesPartDelivered)
					}
				}
			}
		}
		return
	}

	var seen responsesOutputSeen
	switch kind {
	case "response.content_part.added", "response.content_part.done":
		part := event.Get("part")
		partType, text := responsesTerminalPartText(part)
		if partType == "" {
			return
		}
		seen = responsesPartAdded
		if text != "" || kind == "response.content_part.done" {
			seen |= responsesPartDelivered
		}
	case "response.output_text.delta", "response.refusal.delta":
		if delta := event.Get("delta"); delta.Type == gjson.String && delta.Str != "" {
			seen = responsesPartDelivered
		}
	case "response.output_text.done", "response.refusal.done":
		seen = responsesPartDelivered
	default:
		return
	}
	id := event.Get("item_id").Str
	t.mark(id, output, unknownResponsesIndex, responsesPartStarted)
	if seen != 0 {
		t.mark(id, output, responsesFrameIndex(event.Get("content_index")), seen)
	}
}

func responsesTerminalPartText(part gjson.Result) (kind, text string) {
	kind = part.Get("type").String()
	switch kind {
	case "output_text":
	case "refusal":
		if refusal := part.Get("refusal"); refusal.Type == gjson.String && refusal.Str != "" {
			return kind, refusal.Str
		}
	default:
		return "", ""
	}
	if value := part.Get("text"); value.Type == gjson.String {
		return kind, value.Str
	}
	return kind, ""
}

type responsesMessageFrame struct {
	Type         string          `json:"type"`
	Sequence     uint64          `json:"sequence_number"`
	OutputIndex  int             `json:"output_index"`
	ItemID       string          `json:"item_id,omitempty"`
	ContentIndex *int            `json:"content_index,omitempty"`
	Item         json.RawMessage `json:"item,omitempty"`
	Part         json.RawMessage `json:"part,omitempty"`
	Delta        string          `json:"delta,omitempty"`
	Text         string          `json:"text,omitempty"`
	Refusal      string          `json:"refusal,omitempty"`
}

// MissingFrames reads the upstream terminal snapshot before local output patching.
func (t *ResponsesTerminalMessages) MissingFrames(event gjson.Result, payload []byte) ([][]byte, []byte, error) {
	kind := event.Get("type").String()
	response := event.Get("response")
	output := response.Get("output")
	if (kind != "response.completed" && kind != "response.incomplete") || !output.IsArray() {
		return nil, payload, nil
	}
	if status := response.Get("status"); status.Exists() && kind != "response."+status.Str {
		return nil, payload, nil
	}
	var replay []responsesMessageFrame
	for outputIndex, item := range output.Array() {
		if item.Get("type").Str != "message" {
			continue
		}
		if role := item.Get("role"); role.Exists() && role.Str != "assistant" {
			continue
		}
		content := item.Get("content")
		if !content.IsArray() {
			continue
		}
		id, out := item.Get("id").Str, int64(outputIndex)
		itemSeen := t.observed(id, out, unknownResponsesIndex)
		if itemSeen&(responsesItemDone|responsesPartDelivered) != 0 {
			continue
		}
		firstFrame := len(replay)
		hasDeliveredPart := false
		parts := content.Array()
		for contentIndex, part := range parts {
			partSeen := t.observed(id, out, int64(contentIndex))
			if partSeen&responsesPartDelivered != 0 {
				hasDeliveredPart = true
				continue
			}
			partType, text := responsesTerminalPartText(part)
			if text == "" {
				continue
			}
			if len(replay) == firstFrame && itemSeen&(responsesItemAdded|responsesPartStarted) == 0 {
				added, err := sjson.SetRaw(item.Raw, "content", `[]`)
				if err != nil {
					return nil, payload, err
				}
				added, err = sjson.Set(added, "status", "in_progress")
				if err != nil {
					return nil, payload, err
				}
				replay = append(
					replay, responsesMessageFrame{
						Type: "response.output_item.added", OutputIndex: outputIndex, Item: json.RawMessage(added),
					},
				)
			}
			base := responsesMessageFrame{OutputIndex: outputIndex, ItemID: id, ContentIndex: &contentIndex}
			if partSeen&responsesPartAdded == 0 && (len(parts) != 1 || itemSeen&responsesPartAdded == 0) {
				added := base
				added.Type = "response.content_part.added"
				added.Part = json.RawMessage(`{"type":"output_text","text":"","annotations":[]}`)
				if partType == "refusal" {
					added.Part = json.RawMessage(`{"type":"refusal","refusal":""}`)
				}
				replay = append(replay, added)
			}
			delta, done, partDone := base, base, base
			delta.Type, delta.Delta = "response."+partType+".delta", text
			done.Type = "response." + partType + ".done"
			if partType == "refusal" {
				done.Refusal = text
			} else {
				done.Text = text
			}
			partDone.Type, partDone.Part = "response.content_part.done", json.RawMessage(part.Raw)
			replay = append(replay, delta, done, partDone)
		}
		if len(replay) > firstFrame && !hasDeliveredPart {
			replay = append(
				replay, responsesMessageFrame{
					Type: "response.output_item.done", OutputIndex: outputIndex, Item: json.RawMessage(item.Raw),
				},
			)
		}
	}
	if len(replay) == 0 {
		return nil, payload, nil
	}
	frames := make([][]byte, 0, len(replay))
	sequence := t.nextSequence
	for _, frame := range replay {
		frame.Sequence = sequence
		encoded, err := json.Marshal(frame)
		if err != nil {
			return nil, payload, err
		}
		frames = append(frames, encoded)
		sequence++
	}
	if seq := responsesFrameIndex(event.Get("sequence_number")); seq >= 0 && uint64(seq) < sequence {
		updated, err := sjson.SetBytes(payload, "sequence_number", sequence)
		return frames, updated, err
	}
	return frames, payload, nil
}
