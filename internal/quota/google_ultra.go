package quota

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
)

// GoogleUltraUsage is the complete management projection of a monthly allowance.
type GoogleUltraUsage struct {
	RemainingPercentage float64    `json:"remainingPercentage"`
	ResetTime           *time.Time `json:"resetTime,omitempty"`
}

var errGoogleUltraUsage = errors.New("google-ultra: invalid monthly quota response")

func ParseGoogleUltraUsage(data []byte) (GoogleUltraUsage, error) {
	var raw struct {
		Remaining      *float64 `json:"remainingPercentage"`
		RemainingAlias *float64 `json:"remaining_percentage"`
		Reset          *string  `json:"resetTime"`
		ResetAlias     *string  `json:"reset_time"`
	}
	if err := json.Unmarshal(data, &raw); err != nil ||
		raw.Remaining != nil && raw.RemainingAlias != nil || raw.Reset != nil && raw.ResetAlias != nil {
		return GoogleUltraUsage{}, errGoogleUltraUsage
	}
	if raw.Reset == nil {
		raw.Reset = raw.ResetAlias
	}
	if raw.Remaining == nil {
		raw.Remaining = raw.RemainingAlias
	}
	var result GoogleUltraUsage
	if raw.Reset != nil {
		at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*raw.Reset))
		if err != nil || at.IsZero() {
			return GoogleUltraUsage{}, errGoogleUltraUsage
		}
		result.ResetTime = &at
	}
	// Proto3 omits a zero scalar. A valid reset is required to distinguish it from an empty response.
	if raw.Remaining != nil {
		value := *raw.Remaining
		if value < 0 || value > 100 || math.IsNaN(value) || math.IsInf(value, 0) {
			return GoogleUltraUsage{}, errGoogleUltraUsage
		}
		result.RemainingPercentage = value
	} else if result.ResetTime == nil {
		return GoogleUltraUsage{}, errGoogleUltraUsage
	}
	return result, nil
}
