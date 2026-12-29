package common

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// UnsupportedPartError rejects a user turn whose attachment cannot reach the provider.
type UnsupportedPartError struct {
	Type string
}

func (e *UnsupportedPartError) Error() string {
	if e == nil || e.Type == "" {
		return "unsupported content part"
	}
	return fmt.Sprintf("unsupported content part: %s", e.Type)
}

func (*UnsupportedPartError) StatusCode() int { return 400 }

func (*UnsupportedPartError) IsRequestScoped() bool { return true }

// UserTurnDrops remembers an attachment that leaves any individual user turn empty.
type UserTurnDrops struct {
	turn  string
	first string
}

func (d *UserTurnDrops) Drop(partType string) {
	if d.turn == "" {
		d.turn = partType
	}
}

func (d *UserTurnDrops) EndTurn(sendable int) {
	if d.turn != "" && sendable == 0 && d.first == "" {
		d.first = d.turn
	}
	d.turn = ""
}

func (d *UserTurnDrops) Err() error {
	if d.first == "" {
		return nil
	}
	return &UnsupportedPartError{Type: d.first}
}

// RejectDroppedInteractionsUserAttachments checks each consecutive user run against its target part converter.
// preferNativeParts matches targets that consume parts instead of content when both are present.
func RejectDroppedInteractionsUserAttachments(
	input gjson.Result,
	preferNativeParts bool,
	convertPart func(gjson.Result, bool) []byte,
) error {
	var drops UserTurnDrops
	sendable := 0
	endTurn := func() {
		drops.EndTurn(sendable)
		sendable = 0
	}
	var visit func(gjson.Result, string)
	visit = func(step gjson.Result, defaultRole string) {
		if step.IsArray() {
			for _, item := range step.Array() {
				visit(item, defaultRole)
			}
			return
		}
		if step.Type == gjson.String {
			if defaultRole == "user" && strings.TrimSpace(step.String()) != "" {
				sendable++
			} else if defaultRole != "user" {
				endTurn()
			}
			return
		}
		if !step.IsObject() {
			return
		}
		role := defaultRole
		explicitRole := strings.ToLower(strings.TrimSpace(step.Get("role").String()))
		if explicitRole != "" {
			role = explicitRole
		}
		stepType := strings.ToLower(strings.TrimSpace(step.Get("type").String()))
		if stepType == "developer" || stepType == "system" {
			role = "developer"
		}
		if role != "user" {
			endTurn()
		}
		if steps := step.Get("steps"); steps.IsArray() {
			for _, item := range steps.Array() {
				visit(item, role)
			}
			return
		}
		switch stepType {
		case "model_output", "assistant", "thought", "reasoning", "function_call":
			endTurn()
			return
		case "function_result", "function_call_output":
			if preferNativeParts && stepType == "function_result" {
				for _, item := range step.Get("result").Array() {
					if mimeType, data, _ := geminiToolMediaFields(item); data != "" && !validGeminiMIME(mimeType) {
						drops.Drop(interactionsAttachmentType(item))
						drops.EndTurn(0)
						return
					}
				}
			}
			if role == "user" {
				sendable++
			}
			return
		}
		if role != "user" {
			return
		}
		originalContent := step.Get("content")
		parts := step.Get("parts")
		content := originalContent
		native := parts.Exists() && (preferNativeParts || !originalContent.Exists())
		if native {
			content = parts
		}
		turnSendable := 0
		check := func(part gjson.Result) {
			partType := interactionsAttachmentType(part)
			if !native || parts.IsArray() {
				converted := convertPart(part, native)
				if len(converted) > 0 {
					if text := gjson.GetBytes(
						converted, "text",
					); !text.Exists() || strings.TrimSpace(text.String()) != "" {
						turnSendable++
						return
					}
				}
			}
			if partType != "" {
				drops.Drop(partType)
			}
		}
		switch {
		case content.IsArray():
			for _, part := range content.Array() {
				check(part)
			}
		case content.IsObject():
			check(content)
		case content.Type == gjson.String && strings.TrimSpace(content.String()) != "":
			turnSendable++
		}
		if !preferNativeParts && parts.Exists() && originalContent.Exists() && turnSendable == 0 {
			if parts.IsArray() {
				for _, part := range parts.Array() {
					if partType := interactionsAttachmentType(part); partType != "" {
						drops.Drop(partType)
					}
				}
			} else if partType := interactionsAttachmentType(parts); partType != "" {
				drops.Drop(partType)
			}
		}
		if !originalContent.Exists() && !preferNativeParts && strings.TrimSpace(step.Get("text").String()) != "" {
			turnSendable++
		}
		if !content.Exists() && interactionsAttachmentType(step) != "" {
			drops.Drop(interactionsAttachmentType(step))
		}
		sendable += turnSendable
	}
	visit(input, "user")
	endTurn()
	return drops.Err()
}

// OpenAIImageToInteractions prefers a data URL, then inline data, then a remote image URL.
func OpenAIImageToInteractions(
	part gjson.Result, imageURL string, parseDataURL func(string) (string, string, bool),
) []byte {
	out := []byte(`{"type":"image"}`)
	if mimeType, data, ok := parseDataURL(imageURL); ok {
		out, _ = sjson.SetBytes(out, "mime_type", mimeType)
		out, _ = sjson.SetBytes(out, "data", data)
	} else if data := part.Get("data").String(); data != "" {
		out, _ = sjson.SetBytes(out, "data", data)
		if mimeType := part.Get("mime_type").String(); mimeType != "" {
			out, _ = sjson.SetBytes(out, "mime_type", mimeType)
		}
	} else if imageURL != "" {
		out, _ = sjson.SetBytes(out, "image_url", imageURL)
	}
	return out
}

// GeminiPartIsSendable reports whether a Gemini part contains nonblank text or another sendable item.
func GeminiPartIsSendable(part []byte) bool {
	parsed := gjson.ParseBytes(part)
	text := parsed.Get("text")
	if text.Type == gjson.String && strings.TrimSpace(text.Str) != "" {
		return true
	}
	for _, key := range []string{
		"functionCall", "function_call", "functionResponse", "function_response",
		"inlineData", "inline_data", "fileData", "file_data", "executableCode", "executable_code",
		"codeExecutionResult", "code_execution_result",
	} {
		if parsed.Get(key).IsObject() {
			return true
		}
	}
	return false
}

// CountSendableGeminiParts counts items the provider can read in a user turn.
func CountSendableGeminiParts(parts [][]byte) int {
	count := 0
	for _, part := range parts {
		if GeminiPartIsSendable(part) {
			count++
		}
	}
	return count
}

func interactionsAttachmentType(part gjson.Result) string {
	partType := strings.ToLower(strings.TrimSpace(part.Get("type").String()))
	if partType != "" && partType != "text" {
		return partType
	}
	switch {
	case part.Get("inline_data").Exists(), part.Get("inlineData").Exists():
		return "inline_data"
	case part.Get("file_data").Exists(), part.Get("fileData").Exists():
		return "file_data"
	}
	return ""
}

// AppendGeminiInteractionInput gives native parts precedence over content, even when the array is empty.
func AppendGeminiInteractionInput(
	out []byte, path, role string, step gjson.Result, convertPart func(gjson.Result, bool) []byte,
) []byte {
	content := step.Get("parts")
	native := content.Exists()
	if !native {
		content = step.Get("content")
	}
	var text gjson.Result
	switch {
	case step.Type == gjson.String:
		text = step
	case native && !content.IsArray():
		return out
	case content.Type == gjson.String:
		text = content
	case !content.Exists():
		if kind := step.Get("type").String(); kind == "user_input" || kind == "" {
			return out
		}
		text = step.Get("text")
	}
	var parts [][]byte
	if text.Exists() {
		part, _ := sjson.SetBytes([]byte(`{}`), "text", text.String())
		parts = append(parts, part)
	} else if content.IsArray() || content.IsObject() {
		for _, item := range content.Array() {
			if part := convertPart(item, native); len(part) > 0 {
				parts = append(parts, part)
			}
		}
	}
	if len(parts) == 0 {
		return out
	}
	turn, _ := sjson.SetBytes([]byte(`{"role":"","parts":[]}`), "role", role)
	turn = SetRawArrayItems(turn, "parts", parts)
	out, _ = sjson.SetRawBytes(out, path, turn)
	return out
}

// PrepareGeminiInteractionsInput groups adjacent bare parts and validates each resulting user turn.
func PrepareGeminiInteractionsInput(input gjson.Result, convertPart func(gjson.Result, bool) []byte) (
	gjson.Result,
	error,
) {
	validate := func(input gjson.Result) error {
		return RejectDroppedInteractionsUserAttachments(input, true, convertPart)
	}
	isBare := func(item gjson.Result) bool {
		switch strings.ToLower(strings.TrimSpace(item.Get("type").String())) {
		case "text", "image", "audio", "video", "document", "image_url", "input_audio", "file":
			return !item.Get("role").Exists() && !item.Get("content").Exists() && !item.Get("steps").Exists() &&
				!item.Get("parts").Exists()
		}
		return false
	}
	wrapSteps := func(raw []byte) gjson.Result {
		steps, _ := sjson.SetRawBytes([]byte(`{"steps":[]}`), "steps", raw)
		return gjson.ParseBytes(steps)
	}
	if !input.IsArray() {
		return input, validate(input)
	}
	items := input.Array()
	if !slices.ContainsFunc(items, isBare) {
		if err := validate(input); err != nil {
			return gjson.Result{}, err
		}
		return wrapSteps([]byte(input.Raw)), nil
	}
	steps := make([][]byte, 0, len(items))
	for i := 0; i < len(items); {
		bare := isBare(items[i])
		parts := [][]byte{[]byte(items[i].Raw)}
		for i++; i < len(items) && isBare(items[i]) == bare; i++ {
			parts = append(parts, []byte(items[i].Raw))
		}
		segment := JoinRawArray(parts)
		if bare {
			segment, _ = sjson.SetRawBytes([]byte(`{"type":"user_input"}`), "content", segment)
			parts = [][]byte{segment}
		}
		// Validate bare turns apart from surrounding history so attachments cannot be silently dropped.
		if err := validate(gjson.ParseBytes(segment)); err != nil {
			return gjson.Result{}, err
		}
		steps = append(steps, parts...)
	}
	return wrapSteps(JoinRawArray(steps)), nil
}
