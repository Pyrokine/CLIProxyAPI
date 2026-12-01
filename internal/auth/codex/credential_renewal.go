package codex

import (
	"reflect"
	"strings"
)

var outerRenewalFields = []string{
	"access_token", "refresh_token", "id_token", "account_id", "plan_type", "email", "expired", "last_refresh",
}

var siwcRenewalFields = []string{
	"access_token", "refresh_token", "id_token", "client_id", "device_id", "scope", "resource",
	"expired", "expires_at", "earliest_refresh_at", "last_refresh",
}

// ApplyFileRenewal updates only renewed partitions still owned by the original grant.
func ApplyFileRenewal(disk, before, after map[string]any) bool {
	provider, _ := disk["type"].(string)
	if !strings.EqualFold(strings.TrimSpace(provider), "codex") {
		return false
	}
	outer := applyRenewalFields(disk, before, after, outerRenewalFields)
	if !SIWCEnabled(before) || !SIWCEnabled(disk) {
		return outer
	}
	beforeID, _ := before["id_token"].(string)
	currentID, _ := disk["id_token"].(string)
	beforeOwner, _ := before["account_id"].(string)
	currentOwner, _ := disk["account_id"].(string)
	if beforeOwner != "" && currentOwner != "" && beforeOwner != currentOwner {
		return outer
	}
	beforeSubject, beforeAccount := siwcIdentity(beforeID)
	currentSubject, currentAccount := siwcIdentity(currentID)
	if !sameSIWCSubject(beforeID, currentID) ||
		beforeSubject != "" && currentSubject != "" && beforeSubject != currentSubject ||
		beforeAccount != "" && currentAccount != "" && beforeAccount != currentAccount {
		return outer
	}
	beforeSIWC, _ := before["siwc"].(map[string]any)
	afterSIWC, _ := after["siwc"].(map[string]any)
	diskSIWC, _ := disk["siwc"].(map[string]any)
	if len(beforeSIWC) == 0 || len(afterSIWC) == 0 || len(diskSIWC) == 0 ||
		!sameRenewalField(beforeSIWC, afterSIWC, "client_id") ||
		ValidateSIWCAccount(currentID, SIWCFromMetadata(after)) != nil {
		return outer
	}
	return applyRenewalFields(diskSIWC, beforeSIWC, afterSIWC, siwcRenewalFields) || outer
}

func applyRenewalFields(disk, before, after map[string]any, fields []string) bool {
	changed, matchesBefore, matchesAfter := false, true, true
	for _, key := range fields {
		changed = changed || !sameRenewalField(before, after, key)
		matchesBefore = matchesBefore && sameRenewalField(disk, before, key)
		matchesAfter = matchesAfter && sameRenewalField(disk, after, key)
	}
	if !changed || !matchesBefore {
		return changed && matchesAfter
	}
	for _, key := range fields {
		if sameRenewalField(before, after, key) {
			continue
		}
		if value, exists := after[key]; exists {
			disk[key] = value
		} else {
			delete(disk, key)
		}
	}
	return true
}

func sameRenewalField(left, right map[string]any, key string) bool {
	l, hasLeft := left[key]
	r, hasRight := right[key]
	return hasLeft == hasRight && reflect.DeepEqual(l, r)
}
