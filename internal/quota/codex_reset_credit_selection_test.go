package quota

import (
	"fmt"
	"testing"
	"time"
)

func TestValidateCodexSelectedResetCredit(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(time.Hour).Format(time.RFC3339Nano)
	past := now.Add(-time.Hour).Format(time.RFC3339Nano)
	credit := func(id, status, expiry string) string {
		return fmt.Sprintf(`{"id":%q,"reset_type":"codex_rate_limits","status":%q,"expires_at":%q}`, id, status, expiry)
	}
	for _, tc := range []struct {
		name, credits, id string
		valid             bool
	}{
		{"selected", credit("selected", "available", future), "selected", true},
		{"other remains", credit("other", "available", future), "selected", false},
		{"expired", credit("selected", "available", past), "selected", false},
		{"consumed", credit("selected", "consumed", future), "selected", false},
		{
			"missing expiry", `{"id":"selected","reset_type":"codex_rate_limits","status":"available"}`, "selected",
			false,
		},
		{
			"missing ID", `{"reset_type":"codex_rate_limits","status":"available","expires_at":"` + future + `"}`,
			"reset-credit-1", false,
		},
		{
			"duplicate", credit("selected", "available", future) + "," + credit("selected", "available", future),
			"selected", false,
		},
		{"original ID", credit("opaque+001", "available", future), "opaque+001", true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				payload := []byte(
					`{"rate_limit_reset_credits":{"available_count":2},` +
						`"rate_limit_reset_credits_details":{"credits":[` + tc.credits + `]}}`,
				)
				if err := ValidateCodexResetCredit(payload, tc.id, now); (err == nil) != tc.valid {
					t.Fatalf("valid=%v error=%v", tc.valid, err)
				}
			},
		)
	}
}
