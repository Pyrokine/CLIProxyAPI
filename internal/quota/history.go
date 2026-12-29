package quota

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const historyLimit = 32

// QueryState is stored with the credential generation. No provider response or account identity is copied to history.
type QueryState struct {
	QueryIssue          string        `json:"query_issue,omitempty"`
	VerifiedRestriction bool          `json:"verified_restriction,omitempty"`
	History             []Observation `json:"history,omitempty"`
}

type Observation struct {
	At      time.Time                `json:"at"`
	Break   bool                     `json:"break,omitempty"`
	Windows map[string]WindowReading `json:"windows"`
}

type WindowReading struct {
	Remaining float64 `json:"remaining"`
	ResetAt   int64   `json:"reset_at_ms,omitempty"`
}

func (state QueryState) clone() QueryState {
	state.History = slices.Clone(state.History[max(0, len(state.History)-historyLimit):])
	for i := range state.History {
		state.History[i].Windows = maps.Clone(state.History[i].Windows)
	}
	return state
}

func (e *Entry) recordObservation(fetched FetchResult) {
	at := fetched.ObservedAt
	if at.IsZero() {
		return
	}
	last := len(e.History) - 1
	if last >= 0 && !at.After(e.History[last].At) {
		// An asynchronous subscription lookup enriches the same observation.
		return
	}
	windows := observationWindows(e.Type, fetched.Data, at)
	if len(windows) == 0 && last < 0 {
		return
	}
	point := Observation{At: at, Windows: windows, Break: e.FailureCount != 0}
	if last >= 0 && !point.Break {
		point.Break = quotaPlan(e.Data) != quotaPlan(fetched.Data)
	}
	if len(e.History) >= historyLimit {
		e.History = e.History[1:]
	}
	e.History = append(e.History, point)
}

func codexMeterName(limit map[string]any) string {
	return quotaString(firstQuotaValue(limit, "limit_name", "limitName", "metered_feature", "meteredFeature"))
}

func quotaPlan(data []byte) string {
	value, err := decodeQuotaJSON(data)
	if err != nil {
		return ""
	}
	root := quotaMap(value)
	org := quotaMap(quotaMap(root["profile"])["organization"])
	account := quotaMap(quotaMap(root["profile"])["account"])
	billing := quotaMap(root["normalized"])
	assist := quotaMap(root["codeAssist"])
	pro, _ := quotaBool(account["has_claude_pro"])
	maxPlan, _ := quotaBool(account["has_claude_max"])
	parts := []string{
		quotaString(firstQuotaValue(root, "plan_type", "planType")),
		quotaString(firstQuotaValue(org, "rate_limit_tier", "rateLimitTier")), quotaString(org["organization_type"]),
		quotaString(billing["plan_code"]), quotaString(billing["plan_tier"]),
		quotaString(quotaMap(firstQuotaValue(assist, "paidTier", "paid_tier"))["id"]),
		quotaString(quotaMap(firstQuotaValue(assist, "currentTier", "current_tier"))["id"]),
	}
	if pro {
		parts = append(parts, "pro")
	}
	if maxPlan {
		parts = append(parts, "max")
	}
	for _, raw := range quotaSlice(firstQuotaValue(root, "additional_rate_limits", "additionalRateLimits")) {
		limit := quotaMap(raw)
		parts = append(parts, codexMeterName(limit))
	}
	for _, raw := range quotaSlice(root["limits"]) {
		item := quotaMap(raw)
		window := quotaMap(item["window"])
		duration, _ := quotaNumber(window["duration"])
		unit := quotaString(firstQuotaValue(window, "timeUnit", "time_unit"))
		parts = append(parts, unit, strconv.FormatFloat(duration, 'g', -1, 64))
	}
	return strings.Join(parts, "\x00")
}

func observationWindows(kind CredentialType, data []byte, at time.Time) map[string]WindowReading {
	out := make(map[string]WindowReading)
	value, err := decodeQuotaJSON(data)
	if err != nil {
		return out
	}
	root := quotaMap(value)
	add := func(id string, remaining float64, reset *time.Time) {
		if remaining < 0 || remaining > 100 || len(id) > 128 || len(out) >= 16 {
			return
		}
		reading := WindowReading{Remaining: remaining}
		if reset != nil {
			reading.ResetAt = reset.UnixMilli()
		}
		if previous, ok := out[id]; !ok || previous.Remaining > remaining {
			out[id] = reading
		}
	}
	used := func(id string, raw, reset any) {
		if percent, ok := quotaNumber(raw); ok && percent >= 0 {
			add(id, max(0, 100-percent), quotaAbsoluteTime(reset))
		}
	}
	switch kind {
	case TypeClaude:
		usage := quotaMap(root["usage"])
		for _, id := range []string{
			"five_hour", "seven_day", "seven_day_oauth_apps", "seven_day_opus", "seven_day_sonnet", "seven_day_cowork",
		} {
			w := quotaMap(usage[id])
			used(strings.ReplaceAll(id, "_", "-"), w["utilization"], w["resets_at"])
		}
	case TypeCodex:
		observeLimit := func(id string, raw any) {
			limit := quotaMap(raw)
			for _, name := range []string{"primary", "secondary"} {
				w := quotaMap(firstQuotaValue(limit, name+"_window", name+"Window"))
				if percent, ok := quotaNumber(firstQuotaValue(w, "used_percent", "usedPercent")); ok && percent >= 0 {
					add(id+"-"+name, max(0, 100-percent), codexWindowReset(w, at))
				}
			}
		}
		observeLimit("main", firstQuotaValue(root, "rate_limit", "rateLimit"))
		observeLimit("cr", firstQuotaValue(root, "code_review_rate_limit", "codeReviewRateLimit"))
		for i, raw := range quotaSlice(firstQuotaValue(root, "additional_rate_limits", "additionalRateLimits")) {
			limit := quotaMap(raw)
			if codexMeterName(limit) != "" {
				observeLimit("add-"+strconv.Itoa(i), firstQuotaValue(limit, "rate_limit", "rateLimit"))
			}
		}
	case TypeDevin:
		for _, name := range []string{"daily", "weekly"} {
			present, _ := quotaBool(root[name+"_quota_present"])
			if remaining, ok := quotaNumber(root[name+"_quota_remaining_percent"]); ok && present {
				add("devin-"+name, remaining, quotaAbsoluteTime(root[name+"_quota_reset_at"]))
			}
		}
	case TypeGoogleUltra:
		if monthly, err := ParseGoogleUltraUsage(data); err == nil {
			add("google-ultra-monthly", monthly.RemainingPercentage, monthly.ResetTime)
		}
	case TypeCopilot:
		if remaining, ok := quotaNumber(root["percent_remaining"]); ok && root["unlimited"] != true {
			add("copilot-premium", remaining, nil)
		}
	case TypeKimi:
		for i, raw := range quotaSlice(root["limits"]) {
			item := quotaMap(raw)
			if detail := quotaMap(item["detail"]); detail != nil {
				item = detail
			}
			if window, ok := kimiQuotaWindow(item, at); ok {
				add("limit-"+strconv.Itoa(i), window.headroom*100, window.resetAt)
			}
		}
		if window, ok := kimiQuotaWindow(quotaMap(root["usage"]), at); ok {
			add("summary", window.headroom*100, window.resetAt)
		}
		monthly := quotaMap(quotaMap(root["usages"])["limit_month_total"])
		if ratio, ok := quotaNumber(monthly["used_ratio"]); ok && ratio >= 0 {
			add("monthly", max(0, 100-ratio*100), quotaAbsoluteTime(monthly["reset_time"]))
		}
	case TypeXAI:
		normalized := quotaMap(root["normalized"])
		if weekly := quotaMap(normalized["weekly"]); weekly["period_type"] == "weekly" {
			used("xai-weekly", weekly["usage_percent"], weekly["period_end"])
		}
		if monthly := quotaMap(normalized["monthly"]); monthly["period_type"] == "monthly" && !unifiedXAI(root) {
			used("xai-monthly-credits", monthly["usage_percent"], monthly["period_end"])
		}
	case TypeAntigravity, TypeGeminiCli:
		q := quotaMap(root["quota"])
		for _, group := range append(quotaSlice(q["groups"]), q) {
			for _, raw := range quotaSlice(quotaMap(group)["buckets"]) {
				bucket := quotaMap(raw)
				id := quotaString(firstQuotaValue(bucket, "bucketId", "bucket_id", "id"))
				if id == "" {
					model := quotaString(firstQuotaValue(bucket, "modelId", "model_id"))
					token := quotaString(firstQuotaValue(bucket, "tokenType", "token_type"))
					if model == "" {
						continue
					}
					if token == "" {
						token = "unknown"
					}
					id = model + "-" + token
				}
				if fraction, ok := quotaNumber(firstQuotaValue(bucket, "remainingFraction", "remaining_fraction")); ok {
					add(id, fraction*100, quotaAbsoluteTime(firstQuotaValue(bucket, "resetTime", "reset_time")))
				}
			}
		}
	}
	return out
}

func credentialExhaustion(kind CredentialType, data []byte, at time.Time) (exhausted, known bool) {
	// An empty model excludes model-specific meters. Never promote one shared group to an account restriction.
	window, err := parseSchedulingWindow(kind, data, "", at)
	if err == nil && (window.resetAt == nil || window.resetAt.After(at)) {
		switch kind {
		case TypeCodex, TypeClaude, TypeDevin, TypeGoogleUltra:
			return window.headroom == 0, true
		default:
			return false, window.headroom > 0
		}
	}
	if kind == TypeCodex {
		value, err := decodeQuotaJSON(data)
		if err == nil {
			limit := quotaMap(firstQuotaValue(quotaMap(value), "rate_limit", "rateLimit"))
			for _, pair := range [][2]string{
				{"primary_window", "primaryWindow"}, {"secondary_window", "secondaryWindow"},
			} {
				window := quotaMap(firstQuotaValue(limit, pair[0], pair[1]))
				if raw := firstQuotaValue(window, "used_percent", "usedPercent"); raw != nil {
					if percent, valid := quotaNumber(raw); !valid || percent < 0 {
						return false, false
					}
				}
			}
			allowed, ok := quotaBool(limit["allowed"])
			return false, ok && allowed
		}
	}
	return false, false
}
