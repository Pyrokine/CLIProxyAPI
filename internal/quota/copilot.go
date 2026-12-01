package quota

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

const TypeCopilot CredentialType = "copilot"

// CopilotQuotaResult publishes only the fields needed to present the selected account's quota.
func CopilotQuotaResult(body []byte, observedAt time.Time) (FetchResult, error) {
	var wire *struct {
		Snapshots map[string]*struct {
			Percent     json.RawMessage `json:"percent_remaining"`
			Remaining   json.RawMessage `json:"quota_remaining"`
			Entitlement json.RawMessage `json:"entitlement"`
			Unlimited   *bool           `json:"unlimited"`
		} `json:"quota_snapshots"`
	}
	if err := json.Unmarshal(body, &wire); err != nil || wire == nil || wire.Snapshots == nil {
		return FetchResult{}, errors.New("copilot: invalid quota response")
	}
	quota, found := wire.Snapshots["premium_interactions"]
	if !found || quota == nil {
		return FetchResult{
			Source: "copilot", ObservedAt: observedAt, Completeness: FetchComplete, AuthoritativeEmpty: true,
		}, nil
	}
	percent := copilotQuotaAmount(quota.Percent, 100)
	remaining := copilotQuotaAmount(quota.Remaining, 0)
	entitlement := copilotQuotaAmount(quota.Entitlement, 0)
	data, err := json.Marshal(
		struct {
			Percent     *float64 `json:"percent_remaining"`
			Remaining   *float64 `json:"remaining"`
			Entitlement *float64 `json:"entitlement"`
			Unlimited   *bool    `json:"unlimited"`
		}{percent, remaining, entitlement, quota.Unlimited},
	)
	if err != nil {
		return FetchResult{}, err
	}
	return FetchResult{
		Data: data, Source: "copilot", ObservedAt: observedAt, Completeness: FetchComplete,
	}, nil
}

func copilotQuotaAmount(raw json.RawMessage, maximum float64) *float64 {
	var literal string
	if len(raw) != 0 && raw[0] == '"' {
		if err := json.Unmarshal(raw, &literal); err != nil {
			return nil
		}
	} else {
		literal = string(raw)
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(literal), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || maximum > 0 && value > maximum {
		return nil
	}
	return &value
}

func (s *Scheduler) CopilotBindingMatches(target *Entry, revision string) bool {
	if s == nil || target == nil || target.Type != TypeCopilot || revision == "" {
		return false
	}
	key := BindingEntryKey(TypeCopilot, target.FileName, target.AuthIndex)
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry := s.entries[key]
	if entry == nil {
		return false
	}
	entry.mu.RLock()
	defer entry.mu.RUnlock()
	return !entry.Disabled && entry.Generation == target.Generation && entry.AuthIndex == target.AuthIndex &&
		entry.credentialRevision == revision
}
