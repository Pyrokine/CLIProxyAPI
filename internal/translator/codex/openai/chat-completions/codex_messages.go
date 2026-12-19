package chat_completions

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

type codexChatSpacing struct {
	written  bool
	trailing int
}

// An item can end with two newlines split across different frames.
func (s *codexChatSpacing) prefix(first bool, text string) string {
	prefix := ""
	if first && s.written {
		prefix = "\n\n"[s.trailing:]
	}
	s.written = true
	if strings.HasSuffix(text, "\n\n") || text == "\n" && (s.trailing > 0 || prefix != "") {
		s.trailing = 2
	} else if strings.HasSuffix(text, "\n") {
		s.trailing = 1
	} else {
		s.trailing = 0
	}
	return prefix
}

type codexChatDelta struct {
	visible, reasoning strings.Builder
	citations          [][]byte
}

type codexChatMessages struct {
	items              []*codexChatMessage
	active             *codexChatMessage
	visible, reasoning codexChatSpacing
	afterCommentary    bool
	runes              int64
}

type codexChatMessage struct {
	id                                        string
	index                                     int64
	known, commentary, started, closed, dirty bool
	parts                                     []*codexChatPart
}

type codexChatPart struct {
	index, offset int64
	bytes         int
	pending       strings.Builder
	annotations   []gjson.Result
}

func (m *codexChatMessage) part(index int64) *codexChatPart {
	m.dirty = true
	for _, part := range m.parts {
		if part.index == index {
			return part
		}
	}
	part := &codexChatPart{index: index, offset: -1}
	m.parts = append(m.parts, part)
	return part
}

func (p *codexChatPart) update(text string, complete bool, annotations gjson.Result) {
	if annotations.Exists() {
		p.annotations = append(p.annotations, annotations)
	}
	if complete {
		if len(text) <= p.bytes || !utf8.RuneStart(text[p.bytes]) {
			return
		}
		text = text[p.bytes:]
	}
	p.bytes += len(text)
	p.pending.WriteString(text)
}

func (s *codexChatMessages) message(event, item gjson.Result, kind string) *codexChatMessage {
	id := item.Get("id").Str
	if id == "" {
		id = event.Get("item_id").Str
	}
	index := codexChatTextIndex(event.Get("output_index"))
	var msg, unkeyed *codexChatMessage
	terminal := kind == "response.completed" || kind == "response.done" || kind == "response.incomplete"
	for _, candidate := range slices.Backward(s.items) {
		if id != "" && candidate.id != "" && id != candidate.id {
			continue
		}
		if id != "" && id == candidate.id || index >= 0 && index == candidate.index {
			msg = candidate
			break
		}
		if terminal && candidate.closed && candidate.id == "" && candidate.index < 0 {
			// Unkeyed item.done events acquire their positions from the final output in arrival order.
			unkeyed = candidate
		}
		// An unkeyed open item may acquire its identity on the first delta or snapshot.
		if kind != "response.output_item.added" && !candidate.closed &&
			(id == "" && index < 0 || candidate.id == "" && candidate.index < 0) {
			msg = candidate
			break
		}
	}
	if msg == nil {
		msg = unkeyed
	}
	if msg == nil {
		msg = &codexChatMessage{index: index, known: id == "" && index < 0}
		s.items = append(s.items, msg)
	}
	if id != "" {
		msg.id = id
	}
	if index >= 0 {
		msg.index = index
	}
	if item.Get("type").Str == "message" {
		msg.known = true
		if phase := item.Get("phase").Str; phase != "" {
			msg.commentary = phase == "commentary"
		}
	}
	return msg
}

func (s *codexChatMessages) receive(event, item gjson.Result, kind string) {
	msg := s.message(event, item, kind)
	index := max(codexChatTextIndex(event.Get("content_index")), 0)
	switch kind {
	case "response.output_item.added":
		return
	case "response.output_text.delta", "response.refusal.delta":
		msg.part(index).update(event.Get("delta").Str, false, gjson.Result{})
	case "response.output_text.annotation.added":
		msg.part(index).update("", true, event.Get("annotation"))
	case "response.content_part.done":
		part := event.Get("part")
		msg.part(index).update(codexChatMessageText(part), true, part.Get("annotations"))
	case "response.output_text.done", "response.refusal.done":
		msg.part(index).update(codexChatRefusalText(event), true, event.Get("annotations"))
	default:
		msg.closed = true
		for i, part := range item.Get("content").Array() {
			msg.part(int64(i)).update(codexChatMessageText(part), true, part.Get("annotations"))
		}
		if annotations := item.Get("annotations"); annotations.Exists() {
			msg.part(index).update("", true, annotations)
		}
	}
}

// Keep interleaved deltas together, and wait for a keyed message's phase before publishing text.
func (s *codexChatMessages) flush(out *codexChatDelta, seen map[string]struct{}, terminal bool) {
	if s.active != nil && s.active.closed {
		s.active = nil
	}
	for _, msg := range s.items {
		if !msg.dirty || !terminal && (!msg.known || s.active != nil && s.active != msg && !msg.started) {
			continue
		}
		msg.dirty = false
		for _, part := range msg.parts {
			if text := part.pending.String(); text != "" {
				if msg.commentary {
					out.reasoning.WriteString(s.reasoning.prefix(!msg.started, text))
					out.reasoning.WriteString(text)
					s.afterCommentary = true
				} else {
					separator := s.visible.prefix(!msg.started, text)
					out.visible.WriteString(separator)
					s.runes += int64(len(separator))
					if part.offset < 0 {
						part.offset = s.runes
					}
					out.visible.WriteString(text)
					s.runes += int64(utf8.RuneCountInString(text))
				}
				part.pending.Reset()
				msg.started = true
				if !msg.closed {
					s.active = msg
				}
			}
			if msg.commentary {
				part.annotations = nil
			} else if part.offset >= 0 {
				for _, annotations := range part.annotations {
					out.citations = append(out.citations, codexChatURLCitations(annotations, part.offset, seen)...)
				}
				part.annotations = nil
			}
		}
	}
}
