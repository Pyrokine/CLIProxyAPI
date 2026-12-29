package signature

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// CodexCommentaryMarker identifies a local Claude history carrier, not a provider signature.
const CodexCommentaryMarker = "cpa:commentary:v1"

func IsCodexCommentaryMarker(value string) bool {
	value = strings.TrimSpace(value)
	return value == CodexCommentaryMarker || strings.HasPrefix(value, CodexCommentaryMarker+":")
}

// StripCodexCommentaryMarkers preserves visible text and genuine provider thinking.
func StripCodexCommentaryMarkers(payload []byte) []byte {
	if !bytes.Contains(payload, []byte(CodexCommentaryMarker)) && !bytes.Contains(payload, []byte(`\u`)) {
		return payload
	}
	return stripClaudeMessageBlocks(
		payload, func(part gjson.Result) bool {
			return part.Get("type").Str == "thinking" && IsCodexCommentaryMarker(part.Get("signature").Str)
		},
	)
}

// StripEmptyClaudeTextBlocks leaves whitespace and nested tool data intact.
func StripEmptyClaudeTextBlocks(payload []byte) []byte {
	if !bytes.Contains(payload, []byte(`""`)) {
		return payload
	}
	return stripClaudeMessageBlocks(
		payload, func(part gjson.Result) bool {
			return part.Get("type").Str == "text" && part.Get("text").Raw == `""`
		},
	)
}

func stripClaudeMessageBlocks(payload []byte, drop func(gjson.Result) bool) []byte {
	messages := gjson.GetBytes(payload, "messages")
	if !messages.IsArray() {
		return payload
	}
	var changed bool
	var history []string
	for _, message := range messages.Array() {
		content := message.Get("content")
		if !content.IsArray() {
			history = append(history, message.Raw)
			continue
		}
		parts := content.Array()
		kept := make([]string, 0, len(parts))
		for _, part := range parts {
			if !drop(part) {
				kept = append(kept, part.Raw)
			}
		}
		if len(kept) == len(parts) {
			history = append(history, message.Raw)
			continue
		}
		changed = true
		if len(kept) != 0 {
			updated, _ := sjson.SetRaw(message.Raw, "content", "["+strings.Join(kept, ",")+"]")
			history = append(history, updated)
		}
	}
	if !changed {
		return payload
	}
	updated, _ := sjson.SetRawBytes(payload, "messages", []byte("["+strings.Join(history, ",")+"]"))
	return updated
}

func sanitizeClaudeMessagesSignaturesForModel(payload []byte, targetModel string) ([]byte, SanitizeReport) {
	return sanitizeClaudeMessagesSignaturesForTarget(
		payload, claudeMessagesSanitizeOptions{
			TargetProvider:    ProviderFromModelName(targetModel),
			TargetModel:       targetModel,
			DropEmptyMessages: true,
		},
	)
}

func SanitizeClaudeMessagesForClaudeUpstream(
	payload []byte,
	targetModel string,
	preserveThinkingBlocks ...bool,
) ([]byte, SanitizeReport) {
	preserveThinking := len(preserveThinkingBlocks) > 0 && preserveThinkingBlocks[0]
	return sanitizeClaudeMessagesSignaturesForTarget(
		StripCodexCommentaryMarkers(payload), claudeMessagesSanitizeOptions{
			TargetProvider:                ProviderClaude,
			TargetModel:                   targetModel,
			DropEmptyMessages:             true,
			DropToolSignatures:            true,
			DropEmptyThinkingPlaceholders: !preserveThinking,
			PreserveThinkingBlocks:        preserveThinking,
		},
	)
}

func sanitizeClaudeMessagesSignaturesForTarget(payload []byte, opts claudeMessagesSanitizeOptions) (
	[]byte,
	SanitizeReport,
) {
	targetProvider := normalizeTargetProvider(opts.TargetProvider)
	if targetProvider == providerUnknown && opts.TargetModel != "" {
		targetProvider = ProviderFromModelName(opts.TargetModel)
	}
	report := SanitizeReport{TargetProvider: targetProvider}

	messages := gjson.GetBytes(payload, "messages")
	if !messages.IsArray() {
		return payload, report
	}

	messageResults := messages.Array()
	keptMessages := make([]string, 0, len(messageResults))
	modified := false
	for i, message := range messageResults {
		content := message.Get("content")
		if !content.IsArray() {
			keptMessages = append(keptMessages, message.Raw)
			continue
		}

		contentResults := content.Array()
		keptParts := make([]string, 0, len(contentResults))
		messageModified := false
		for j, part := range contentResults {
			partType := part.Get("type").String()
			if partType == "tool_use" {
				if opts.DropToolSignatures {
					updatedPart, changed := stripClaudeToolUseSignatureFields(part)
					if changed {
						messageModified = true
						report.DroppedSignatures++
					}
					keptParts = append(keptParts, updatedPart)
					continue
				}
				updatedPart, changed, decisions := sanitizeClaudeToolUseSignature(part, targetProvider, i, j)
				report.Decisions = append(report.Decisions, decisions...)
				if changed {
					messageModified = true
				}
				for _, decision := range decisions {
					switch decision.Action {
					case actionPreserve:
						report.Preserved++
					case actionReplaceWithGeminiBypass:
						report.ReplacedSignatures++
					default:
						report.DroppedSignatures++
					}
				}
				keptParts = append(keptParts, updatedPart)
				continue
			}

			if partType != "thinking" {
				keptParts = append(keptParts, part.Raw)
				continue
			}
			if targetProvider == ProviderClaude && isEmptyClaudeThinkingPlaceholder(part) &&
				!opts.DropEmptyThinkingPlaceholders {
				keptParts = append(keptParts, part.Raw)
				continue
			}

			rawSignature := part.Get("signature").String()
			if opts.PreserveThinkingBlocks {
				report.Preserved++
				keptParts = append(keptParts, part.Raw)
				continue
			}
			decision := decideCompatibility(targetProvider, rawSignature, BlockKindClaudeThinking)
			decision.Reason = fmt.Sprintf("messages[%d].content[%d]: %s", i, j, decision.Reason)
			report.Decisions = append(report.Decisions, decision)
			switch decision.Action {
			case actionPreserve:
				report.Preserved++
				if decision.NormalizedSignature != "" && decision.NormalizedSignature != rawSignature {
					updated, _ := sjson.Set(part.Raw, "signature", decision.NormalizedSignature)
					keptParts = append(keptParts, updated)
					messageModified = true
					continue
				}
				keptParts = append(keptParts, part.Raw)
			case actionReplaceWithGeminiBypass:
				report.ReplacedSignatures++
				updated, _ := sjson.Set(part.Raw, "signature", decision.ReplacementSignature)
				keptParts = append(keptParts, updated)
				messageModified = true
			case actionDropSignature:
				report.DroppedSignatures++
				updated, _ := sjson.Delete(part.Raw, "signature")
				keptParts = append(keptParts, updated)
				messageModified = true
			default:
				report.DroppedBlocks++
				messageModified = true
			}
		}

		if messageModified {
			modified = true
			if len(keptParts) == 0 && opts.DropEmptyMessages {
				continue
			}
			updated, _ := sjson.SetRaw(message.Raw, "content", "["+strings.Join(keptParts, ",")+"]")
			keptMessages = append(keptMessages, updated)
			continue
		}
		keptMessages = append(keptMessages, message.Raw)
	}

	if !modified {
		return payload, report
	}
	output, _ := sjson.SetRawBytes(payload, "messages", []byte("["+strings.Join(keptMessages, ",")+"]"))
	return output, report
}

func stripClaudeToolUseSignatureFields(part gjson.Result) (string, bool) {
	updated := part.Raw
	changed := false
	for _, sigPath := range claudeToolUseProvenancePaths() {
		if !gjson.Get(updated, sigPath).Exists() {
			continue
		}
		updated, _ = sjson.Delete(updated, sigPath)
		changed = true
	}
	if cleaned, ok := deleteEmptyJSONObjectPath(updated, "extra_content.google"); ok {
		updated = cleaned
		changed = true
	}
	if cleaned, ok := deleteEmptyJSONObjectPath(updated, "extra_content"); ok {
		updated = cleaned
		changed = true
	}
	return updated, changed
}

func sanitizeClaudeToolUseSignature(part gjson.Result, targetProvider Provider, messageIdx, partIdx int) (
	string,
	bool,
	[]CompatibilityDecision,
) {
	updated := part.Raw
	changed := false
	var decisions []CompatibilityDecision
	for _, sigPath := range claudeToolUseSignaturePaths() {
		sigResult := part.Get(sigPath)
		if !sigResult.Exists() {
			continue
		}
		blockKind := BlockKindGeminiFunctionCall
		if targetProvider == ProviderClaude {
			blockKind = BlockKindClaudeThinking
		} else if targetProvider == ProviderGPT {
			blockKind = BlockKindGPTReasoning
		}
		decision := decideCompatibility(targetProvider, sigResult.String(), blockKind)
		decision.Reason = fmt.Sprintf("messages[%d].content[%d].%s: %s", messageIdx, partIdx, sigPath, decision.Reason)
		decisions = append(decisions, decision)
		switch decision.Action {
		case actionPreserve:
			if decision.NormalizedSignature != "" && decision.NormalizedSignature != sigResult.String() {
				updated, _ = sjson.Set(updated, sigPath, decision.NormalizedSignature)
				changed = true
			}
		case actionReplaceWithGeminiBypass:
			updated, _ = sjson.Set(updated, sigPath, decision.ReplacementSignature)
			changed = true
		default:
			updated, _ = sjson.Delete(updated, sigPath)
			changed = true
		}
	}
	if cleaned, ok := deleteEmptyJSONObjectPath(updated, "extra_content.google"); ok {
		updated = cleaned
		changed = true
	}
	if cleaned, ok := deleteEmptyJSONObjectPath(updated, "extra_content"); ok {
		updated = cleaned
		changed = true
	}
	return updated, changed, decisions
}

func claudeToolUseSignaturePaths() []string {
	return []string{"signature", "thoughtSignature", "thought_signature", "extra_content.google.thought_signature"}
}

func claudeToolUseProvenancePaths() []string {
	return append(claudeToolUseSignaturePaths(), "model")
}

func deleteEmptyJSONObjectPath(raw, path string) (string, bool) {
	result := gjson.Get(raw, path)
	if !result.Exists() || !result.IsObject() || len(result.Map()) != 0 {
		return raw, false
	}
	updated, err := sjson.Delete(raw, path)
	if err != nil {
		return raw, false
	}
	return updated, true
}

func isEmptyClaudeThinkingPlaceholder(part gjson.Result) bool {
	if part.Get("signature").String() != "" {
		return false
	}
	for _, path := range []string{"thinking", "text"} {
		if strings.TrimSpace(part.Get(path).String()) != "" {
			return false
		}
	}
	return true
}
