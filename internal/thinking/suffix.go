// Package thinking provides unified thinking configuration processing.
//
// This file implements suffix parsing functionality for extracting
// thinking configuration from model names in the format model(value).
package thinking

import (
	"strconv"
	"strings"
)

const context1MTag = "[1m]"

func stripTrailingContext1MTag(model string) (string, bool) {
	trimmed := strings.TrimSpace(model)
	if len(trimmed) <= len(context1MTag) {
		return model, false
	}
	if !strings.EqualFold(trimmed[len(trimmed)-len(context1MTag):], context1MTag) {
		return model, false
	}
	base := strings.TrimSpace(trimmed[:len(trimmed)-len(context1MTag)])
	if base == "" {
		return model, false
	}
	return base, true
}

func HasContext1MTag(model string) bool {
	if _, ok := stripTrailingContext1MTag(model); ok {
		return true
	}
	trimmed := strings.TrimSpace(model)
	lastOpen := strings.LastIndex(trimmed, "(")
	if lastOpen == -1 || !strings.HasSuffix(trimmed, ")") {
		return false
	}
	_, ok := stripTrailingContext1MTag(trimmed[:lastOpen])
	return ok
}

func PreserveRequestModelDecorations(resolved, requested string) string {
	resolved = strings.TrimSpace(resolved)
	if resolved == "" {
		return ""
	}
	requestResult := ParseSuffix(requested)
	resolvedResult := ParseSuffix(resolved)
	baseModel := strings.TrimSpace(resolvedResult.ModelName)
	if baseModel == "" {
		baseModel = resolved
	}
	if HasContext1MTag(requested) || HasContext1MTag(resolved) {
		baseModel += context1MTag
	}
	if resolvedResult.HasSuffix {
		return baseModel + "(" + resolvedResult.RawSuffix + ")"
	}
	if requestResult.HasSuffix && requestResult.RawSuffix != "" {
		return baseModel + "(" + requestResult.RawSuffix + ")"
	}
	return baseModel
}

// ParseSuffix extracts thinking suffix from a model name.
//
// The suffix format is: model-name(value)
// Examples:
//   - "claude-sonnet-4-5(16384)" -> ModelName="claude-sonnet-4-5", RawSuffix="16384"
//   - "gpt-5.2(high)" -> ModelName="gpt-5.2", RawSuffix="high"
//   - "gemini-2.5-pro" -> ModelName="gemini-2.5-pro", HasSuffix=false
//
// This function only extracts the suffix; it does not validate or interpret
// the suffix content. Use parseNumericSuffix, parseLevelSuffix, etc. for
// content interpretation.
func ParseSuffix(model string) SuffixResult {
	// Find the last opening parenthesis
	lastOpen := strings.LastIndex(model, "(")
	if lastOpen == -1 {
		modelName, _ := stripTrailingContext1MTag(model)
		return SuffixResult{ModelName: modelName, HasSuffix: false}
	}

	// Check if the string ends with a closing parenthesis
	if !strings.HasSuffix(model, ")") {
		modelName, _ := stripTrailingContext1MTag(model)
		return SuffixResult{ModelName: modelName, HasSuffix: false}
	}

	// Extract components
	modelName := model[:lastOpen]
	modelName, _ = stripTrailingContext1MTag(modelName)
	rawSuffix := model[lastOpen+1 : len(model)-1]

	return SuffixResult{
		ModelName: modelName,
		HasSuffix: true,
		RawSuffix: rawSuffix,
	}
}

// hasThinkingSuffix reports whether the parenthesized suffix contains a recognized thinking value.
func hasThinkingSuffix(model string) bool {
	suffix := ParseSuffix(model)
	if !suffix.HasSuffix {
		return false
	}
	if _, ok := parseSpecialSuffix(suffix.RawSuffix); ok {
		return true
	}
	if _, ok := parseLevelSuffix(suffix.RawSuffix); ok {
		return true
	}
	_, ok := parseNumericSuffix(suffix.RawSuffix)
	return ok
}

// parseNumericSuffix attempts to parse a raw suffix as a numeric budget value.
//
// This function parses the raw suffix content (from ParseSuffix.RawSuffix) as an integer.
// Only non-negative integers are considered valid numeric suffixes.
//
// Platform note: The budget value uses Go's int type, which is 32-bit on 32-bit
// systems and 64-bit on 64-bit systems. Values exceeding the platform's int range
// will return ok=false.
//
// Leading zeros are accepted: "08192" parses as 8192.
//
// Examples:
//   - "8192" -> budget=8192, ok=true
//   - "0" -> budget=0, ok=true (represents ModeNone)
//   - "08192" -> budget=8192, ok=true (leading zeros accepted)
//   - "-1" -> budget=0, ok=false (negative numbers are not valid numeric suffixes)
//   - "high" -> budget=0, ok=false (not a number)
//   - "9223372036854775808" -> budget=0, ok=false (overflow on 64-bit systems)
//
// For special handling of -1 as auto mode, use parseSpecialSuffix instead.
func parseNumericSuffix(rawSuffix string) (budget int, ok bool) {
	if rawSuffix == "" {
		return 0, false
	}

	value, err := strconv.Atoi(rawSuffix)
	if err != nil {
		return 0, false
	}

	// Negative numbers are not valid numeric suffixes
	// -1 should be handled by special value parsing as "auto"
	if value < 0 {
		return 0, false
	}

	return value, true
}

// parseSpecialSuffix attempts to parse a raw suffix as a special thinking mode value.
//
// This function handles special strings that represent a change in thinking mode:
//   - "none" -> ModeNone (disables thinking)
//   - "auto" -> ModeAuto (automatic/dynamic thinking)
//   - "-1"   -> ModeAuto (numeric representation of auto mode)
//
// String values are case-insensitive.
func parseSpecialSuffix(rawSuffix string) (mode mode, ok bool) {
	if rawSuffix == "" {
		return ModeBudget, false
	}

	// Case-insensitive matching
	switch strings.ToLower(rawSuffix) {
	case "none":
		return ModeNone, true
	case "auto", "-1":
		return ModeAuto, true
	default:
		return ModeBudget, false
	}
}

// parseLevelSuffix attempts to parse a raw suffix as a discrete thinking level.
//
// This function parses the raw suffix content (from ParseSuffix.RawSuffix) as a level.
// Only discrete effort levels are valid: minimal, low, medium, high, xhigh, max.
// Level matching is case-insensitive.
//
// Special values (none, auto) are NOT handled by this function; use parseSpecialSuffix
// instead. This separation allows callers to prioritize special value handling.
//
// Examples:
//   - "high" -> level=LevelHigh, ok=true
//   - "HIGH" -> level=LevelHigh, ok=true (case-insensitive)
//   - "medium" -> level=levelMedium, ok=true
//   - "none" -> level="", ok=false (special value, use parseSpecialSuffix)
//   - "auto" -> level="", ok=false (special value, use parseSpecialSuffix)
//   - "8192" -> level="", ok=false (numeric, use parseNumericSuffix)
//   - "ultra" -> level="", ok=false (unknown level)
func parseLevelSuffix(rawSuffix string) (level Level, ok bool) {
	if rawSuffix == "" {
		return "", false
	}

	// Case-insensitive matching
	switch strings.ToLower(rawSuffix) {
	case "minimal":
		return levelMinimal, true
	case "low":
		return levelLow, true
	case "medium":
		return levelMedium, true
	case "high":
		return LevelHigh, true
	case "xhigh":
		return LevelXHigh, true
	case "max":
		return LevelMax, true
	default:
		return "", false
	}
}
