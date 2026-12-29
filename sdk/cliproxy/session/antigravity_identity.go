package session

import (
	"strings"

	"github.com/tidwall/gjson"
)

func googleSessionLabel(root, request sessionObject, nested bool, key string) string {
	id := NormalizeExplicitID(root.Get("labels").Get(key).Str)
	if id == "" && nested {
		id = NormalizeExplicitID(request.Get("labels").Get(key).Str)
	}
	return id
}

// Direct Gemini requests can carry the conversation ID only in the system instructions.
func antigravityInstructionID(root, request sessionObject, nested bool) string {
	roots := []sessionObject{root}
	if nested {
		roots = append(roots, request)
	}
	var id string
	for _, obj := range roots {
		for _, field := range []string{"systemInstruction", "system_instruction", "instructions", "system"} {
			node := obj.fields[field]
			if !strings.Contains(node.Raw, "Conversation ID:") && !strings.Contains(node.Raw, `\u`) {
				continue
			}
			var consistent bool
			id, consistent = antigravitySystemConversation(node, id)
			if !consistent {
				return ""
			}
		}
	}
	return strings.Clone(id)
}

// The three markers must occur in one instruction field within 20 lines of each other.
func antigravitySystemConversation(node gjson.Result, id string) (string, bool) {
	if parts := node.Get("parts"); parts.IsArray() {
		node = parts
	}
	var line, appLine, idLine, pathLine int
	var app, conversation, artifact string
	for _, part := range node.Array() {
		if part.IsObject() {
			part = part.Get("text")
		}
		if part.Type != gjson.String {
			continue
		}
		for text := range strings.SplitSeq(part.Str, "\n") {
			line++
			key, value, ok := strings.Cut(strings.TrimSpace(text), ":")
			if !ok {
				continue
			}
			value = strings.TrimSpace(value)
			switch key {
			case "App Data Directory":
				app, appLine = value, line
			case "Conversation ID":
				conversation, idLine = value, line
			case "Artifact Directory Path":
				path := strings.TrimRight(strings.ReplaceAll(value, `\`, "/"), "/")
				artifact, pathLine = strings.ToLower(path), line
			default:
				continue
			}
			if app == "" || line-min(appLine, idLine, pathLine) > 20 ||
				!canonicalUUIDPattern.MatchString(
					conversation,
				) || !strings.HasSuffix(artifact, "/brain/"+strings.ToLower(conversation)) {
				continue
			}
			conversation = strings.ToLower(conversation)
			if id != "" && id != conversation {
				return "", false
			}
			id = conversation
		}
	}
	return id, true
}
