package quota

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestGoogleUltraUsageProjectionAndScheduling(t *testing.T) {
	for _, fixture := range []struct {
		body  string
		pct   float64
		reset bool
	}{
		{`{"remainingPercentage":0}`, 0, false},
		{`{"resetTime":"2030-01-01T00:00:00Z"}`, 0, true},
		{`{"remaining_percentage":25.5,"reset_time":"2030-01-01T10:00:00+10:00","private":"ignored"}`, 25.5, true},
		{`{"remainingPercentage":100}`, 100, false},
	} {
		result, err := ParseGoogleUltraUsage([]byte(fixture.body))
		if err != nil || result.RemainingPercentage != fixture.pct || (result.ResetTime != nil) != fixture.reset {
			t.Fatalf("parse %s: %+v %v", fixture.body, result, err)
		}
		encoded, err := json.Marshal(result)
		if err != nil || strings.Contains(string(encoded), "private") ||
			!strings.Contains(string(encoded), "remainingPercentage") {
			t.Fatalf("projection %s: %v", encoded, err)
		}
		window, err := parseSchedulingWindow(TypeGoogleUltra, encoded, "gemini", time.Now())
		if err != nil || window.headroom != fixture.pct/100 || (window.resetAt != nil) != fixture.reset {
			t.Fatalf("routing %s: %+v %v", encoded, window, err)
		}
	}
	for _, body := range []string{
		`{}`, `[]`, `null`, `{"remainingPercentage":"0"}`, `{"remainingPercentage":-1}`,
		`{"remainingPercentage":101}`, `{"resetTime":"invalid"}`, `{"resetTime":false}`,
		`{"remainingPercentage":1e500}`,
		`{"remainingPercentage":50,"remaining_percentage":0}`, `{"resetTime":null}`,
	} {
		if _, err := ParseGoogleUltraUsage([]byte(body)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}
