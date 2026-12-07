package usage

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

const claudeExecutorType = "ClaudeExecutor"

var errInvalidRequestSpeedFilter = errors.New("usage: invalid request speed filter")

// parseRequestSpeedFilter accepts one actual speed or an empty all-speeds filter.
func parseRequestSpeedFilter(value string) (string, error) {
	speed := strings.ToLower(strings.TrimSpace(value))
	switch speed {
	case "", "standard", "fast", "ultrafast", "flex", "batch", "unknown":
		return speed, nil
	default:
		return "", fmt.Errorf("%w: %q", errInvalidRequestSpeedFilter, value)
	}
}

// ParseRequestSpeedFilters validates repeated speed values and keeps the first occurrence of each speed.
func ParseRequestSpeedFilters(values []string) ([]string, error) {
	var speeds []string
	for _, value := range values {
		speed, err := parseRequestSpeedFilter(value)
		if err != nil {
			return nil, err
		}
		if speed == "" {
			if len(values) > 1 {
				return nil, fmt.Errorf("%w: blank speed in repeated parameters", errInvalidRequestSpeedFilter)
			}
			return nil, nil
		}
		if !slices.Contains(speeds, speed) {
			speeds = append(speeds, speed)
		}
	}
	return speeds, nil
}

func asciiEqualFold(value, want string) bool {
	if len(value) != len(want) {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != want[i] {
			return false
		}
	}
	return true
}

// normalizeServiceTierSpeed maps service_tier values onto the speed vocabulary.
// Only ASCII aliases map so Unicode case tricks cannot impersonate a tier.
func normalizeServiceTierSpeed(value string) string {
	tier := strings.TrimSpace(value)
	if asciiEqualFold(tier, "default") {
		return "standard"
	}
	if asciiEqualFold(tier, "priority") {
		return "fast"
	}
	return strings.ToLower(tier)
}

func usesClaudeSpeedDetail(detail *FlatDetail) bool {
	return strings.EqualFold(strings.TrimSpace(detail.Provider), "claude") ||
		strings.EqualFold(strings.TrimSpace(detail.ExecutorType), claudeExecutorType) ||
		strings.TrimSpace(detail.RequestSpeed) != "" || strings.TrimSpace(detail.ResponseSpeed) != ""
}

// requestedRequestSpeed returns the speed the client asked for or CPA sent upstream.
func requestedRequestSpeed(detail *FlatDetail) (speed string, source string) {
	if detail == nil {
		return "unknown", "unknown"
	}
	for _, candidate := range []struct {
		value  string
		source string
		tier   bool
	}{
		{detail.RequestSpeed, "request_speed", false},
		{detail.SentServiceTier, "sent_service_tier", true},
		{detail.RequestedServiceTier, "requested_service_tier", true},
	} {
		value := strings.ToLower(strings.TrimSpace(candidate.value))
		if candidate.tier {
			value = normalizeServiceTierSpeed(candidate.value)
		}
		value, err := parseRequestSpeedFilter(value)
		if err != nil || value == "" || value == "unknown" {
			continue
		}
		return value, candidate.source
	}
	return "unknown", "unknown"
}

// codexTierConflict reports an upstream "default" that contradicts a fast or ultrafast request on Codex OAuth.
func codexTierConflict(detail *FlatDetail, responseSpeed string) bool {
	if !strings.EqualFold(strings.TrimSpace(detail.Provider), "codex") || responseSpeed != "standard" {
		return false
	}
	requested, _ := requestedRequestSpeed(detail)
	return requested == "fast" || requested == "ultrafast"
}

// ObservedRequestSpeed derives the actual speed from upstream response evidence.
func ObservedRequestSpeed(detail *FlatDetail) (speed string, source string) {
	if detail == nil {
		return "unknown", "unknown"
	}
	raw, source := detail.ResponseServiceTier, "response_service_tier"
	if usesClaudeSpeedDetail(detail) {
		raw, source = detail.ResponseSpeed, "response_speed"
	} else {
		raw = normalizeServiceTierSpeed(raw)
		if codexTierConflict(detail, raw) {
			return "unknown", "unknown"
		}
	}
	speed, err := parseRequestSpeedFilter(raw)
	if err != nil || speed == "" || speed == "unknown" {
		return "unknown", "unknown"
	}
	return speed, source
}

// SQLite trim needs the same whitespace characters as strings.TrimSpace.
const sqliteSpeedWhitespace = (" \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006" +
	"\u2007\u2008\u2009\u200a\u2028\u2029") +
	"\u202f\u205f\u3000"

func sqliteNormalizedValue(expression string) string {
	return "lower(trim(COALESCE(" + expression + ", ''), '" + sqliteSpeedWhitespace + "'))"
}

func sqliteMetadataSpeedValue(path string) string {
	return sqliteNormalizedValue(
		"CASE WHEN json_valid(events.metadata) THEN json_extract(events.metadata, '$." + path + "') END",
	)
}

func sqliteCanonicalSpeed(value string) string {
	return "CASE " + value +
		" WHEN 'standard' THEN 'standard' WHEN 'fast' THEN 'fast' WHEN 'ultrafast' THEN 'ultrafast'" +
		" WHEN 'flex' THEN 'flex' WHEN 'batch' THEN 'batch' ELSE 'unknown' END"
}

func sqliteServiceTierSpeed(value string) string {
	return sqliteCanonicalSpeed(
		"CASE " + value + " WHEN 'default' THEN 'standard' WHEN 'priority' THEN 'fast' ELSE " + value + " END",
	)
}

// sqliteRequestedSpeedMetadataSQL reads the request-side tier straight from raw event metadata.
func sqliteRequestedSpeedMetadataSQL() string {
	requestSpeed := sqliteMetadataSpeedValue("request_speed")
	sentTier := sqliteMetadataSpeedValue("sent_service_tier")
	serviceTier := sqliteMetadataSpeedValue("service_tier")
	clientTier := sqliteMetadataSpeedValue("request_service_tier")
	return "CASE WHEN " + requestSpeed + " <> '' THEN " + sqliteCanonicalSpeed(requestSpeed) +
		" WHEN " + sentTier + " <> '' THEN " + sqliteServiceTierSpeed(sentTier) +
		" WHEN " + serviceTier + " <> '' THEN " + sqliteServiceTierSpeed(serviceTier) +
		" WHEN " + clientTier + " <> '' THEN " + sqliteServiceTierSpeed(clientTier) +
		" ELSE 'unknown' END"
}

// requestedSpeedColumnsSQL works on both event_fields and the legacy projection.
func requestedSpeedColumnsSQL(prefix string) string {
	requestSpeed := sqliteNormalizedValue(prefix + "request_speed")
	serviceTier := sqliteNormalizedValue(prefix + "service_tier")
	clientTier := sqliteNormalizedValue(prefix + "request_service_tier")
	return "CASE WHEN " + requestSpeed + " <> '' THEN " + sqliteCanonicalSpeed(requestSpeed) +
		" WHEN " + serviceTier + " <> '' THEN " + sqliteServiceTierSpeed(serviceTier) +
		" WHEN " + clientTier + " <> '' THEN " + sqliteServiceTierSpeed(clientTier) +
		" ELSE 'unknown' END"
}

// effectiveObservedSpeedSQL applies the Codex request/response conflict to stored observations.
func effectiveObservedSpeedSQL(prefix string) string {
	provider := sqliteNormalizedValue("(SELECT name FROM dim_provider WHERE id = " + prefix + "provider_id)")
	return "CASE WHEN " + provider + " = 'codex' AND " +
		sqliteNormalizedValue(prefix+"observed_speed") + " = 'standard' AND " +
		requestedSpeedColumnsSQL(prefix) + " IN ('fast','ultrafast') THEN 'unknown' ELSE " +
		prefix + "observed_speed END"
}

func observedRequestSpeedSQL() string {
	provider := sqliteNormalizedValue("(SELECT name FROM dim_provider WHERE id = events.provider_id)")
	fromClaude := provider + " = 'claude' OR " +
		sqliteMetadataSpeedValue("executor_type") + " = '" + strings.ToLower(claudeExecutorType) + "' OR " +
		sqliteMetadataSpeedValue("request_speed") + " <> '' OR " +
		sqliteMetadataSpeedValue("response_speed") + " <> ''"
	tier := sqliteMetadataSpeedValue("response_service_tier")
	response := sqliteServiceTierSpeed(tier)
	observed := "CASE WHEN " + fromClaude + " THEN " + sqliteMetadataSpeedValue("response_speed") +
		" ELSE " + response + " END"
	conflict := "CASE WHEN " + provider + " = 'codex' AND (" + observed + ") = 'standard' AND " +
		sqliteRequestedSpeedMetadataSQL() + " IN ('fast','ultrafast') THEN 'unknown' ELSE " + observed + " END"
	return sqliteCanonicalSpeed(conflict)
}
