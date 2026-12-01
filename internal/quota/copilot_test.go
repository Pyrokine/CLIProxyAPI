package quota

import (
	"bytes"
	"testing"
	"time"
)

func TestCopilotQuotaResultPreservesUnknownAndUpstreamPercent(t *testing.T) {
	now := time.Now().UTC()
	result, err := CopilotQuotaResult(
		[]byte(
			(`{"login":"private","quota_snapshots":{"premium_interactions":{"percent_remaining":"36.75",` +
				`"quota_remaining":null,"entitlement":100,"unlimited":false,"extra":"private"}}}`),
		),
		now,
	)
	if err != nil || !result.ObservedAt.Equal(now) || result.Source != "copilot" || result.AuthoritativeEmpty {
		t.Fatalf("unexpected snapshot: %#v %v", result, err)
	}
	if want := []byte(`{"percent_remaining":36.75,"remaining":null,"entitlement":100,"unlimited":false}`); !bytes.Equal(
		result.Data, want,
	) {
		t.Fatalf("snapshot did not preserve upstream values: %s", result.Data)
	}
	result, err = CopilotQuotaResult(
		[]byte(
			(`{"quota_snapshots":{"premium_interactions":{"percent_remaining":101,"quota_remaining":12,` +
				`"entitlement":40}}}`),
		),
		now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(result.Data, []byte(`"percent_remaining":null`)) {
		t.Fatalf("invalid percentage should remain unknown: %s", result.Data)
	}
	if result, err := CopilotQuotaResult(
		[]byte(`{"quota_snapshots":{}}`), now,
	); err != nil || !result.AuthoritativeEmpty {
		t.Fatalf("authoritative no quota was lost: %#v %v", result, err)
	}
	if _, err = CopilotQuotaResult([]byte(`{"quota_snapshots":null}`), now); err == nil {
		t.Fatalf("unexpected active quota for missing provider snapshot")
	}
}

func TestCopilotQuotaBindingRejectsReplacementAndDisable(t *testing.T) {
	scheduler := NewSchedulerWithResult(DefaultConfig(), nil)
	fileName, authIndex := "copilot-fixture.json", "copilot-index"
	scheduler.RegisterBinding(fileName, TypeCopilot, authIndex, "revision-a")
	key := BindingEntryKey(TypeCopilot, fileName, authIndex)
	current := scheduler.entries[key]
	target := &Entry{FileName: fileName, AuthIndex: authIndex, Type: TypeCopilot, Generation: current.Generation}
	if !scheduler.CopilotBindingMatches(target, "revision-a") || scheduler.CopilotBindingMatches(target, "revision-b") {
		t.Fatalf("current quota revision was not checked")
	}
	scheduler.SetBindingDisabled(fileName, TypeCopilot, authIndex, true)
	if scheduler.CopilotBindingMatches(target, "revision-a") {
		t.Fatal("disabled credential still matched")
	}
	scheduler.SetBindingDisabled(fileName, TypeCopilot, authIndex, false)
	scheduler.RegisterBinding(fileName, TypeCopilot, authIndex, "revision-b")
	if scheduler.CopilotBindingMatches(target, "revision-b") {
		t.Fatal("stale attempt matched replaced credential")
	}
}
