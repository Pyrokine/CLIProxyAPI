package usage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

func TestSpeedObservationsUseOnlyCompletedGenerationsAndActualOutboundSpeed(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for i, d := range []FlatDetail{
		{SentServiceTier: "priority", ResponseServiceTier: "default", RequestedServiceTier: "default"},
		{SentServiceTier: "priority", ResponseServiceTier: "priority"},
		{SentServiceTier: "priority"},
		{SentServiceTier: "priority", ResponseServiceTier: "undefined-value"},
		{SentServiceTier: "ultrafast", ResponseServiceTier: "priority"},
		{Provider: "claude", RequestSpeed: "fast", ResponseSpeed: "fast"},
		{
			Provider: "claude", RequestSpeed: "standard", ResponseSpeed: "fast",
			Diagnosis: &coreusage.RequestDiagnosis{
				Attempts: []coreusage.RequestAttempt{
					{SentSpeed: "standard"}, {SentSpeed: "fast"},
				},
			},
		},
		{SentServiceTier: "default", RequestedServiceTier: "priority"},
		{RequestedServiceTier: "priority", ResponseServiceTier: "priority"},
		{SentServiceTier: "priority", Failed: true},
		{SentServiceTier: "priority", Model: "other"},
		{SentServiceTier: "priority", Timestamp: end},
		{SentServiceTier: "priority", Timestamp: start.Add(-1)},
		{SentServiceTier: "priority", generateRecorded: true, Generate: false},
		{SentServiceTier: "priority", RequestID: "incomplete"},
	} {
		if d.Provider == "" {
			d.Provider = "codex"
		}
		if d.Model == "" {
			d.Model = "example"
		}
		if !d.generateRecorded {
			d.Generate = true
		}
		d.Completed = d.RequestID != "incomplete" && !d.Failed
		if d.Timestamp.IsZero() {
			d.Timestamp = start.Add(time.Duration(i) * time.Second)
		}
		d.RequestID = fmt.Sprintf("observation-%d", i)
		d.Tokens = tokenStats{InputTokens: 1, TotalTokens: 1}
		if _, err := persistEvent(ctx, tx, store, &d, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	p := &Persister{store: store}
	groups, err := p.SpeedObservations(ctx, "example", start, end)
	if err != nil {
		t.Fatal(err)
	}
	want := []SpeedObservation{
		{Provider: "claude", Speed: "fast", Sent: 1, Confirmed: 1},
		{Provider: "codex", Speed: "fast", Sent: 4, Confirmed: 1, Different: 1, Missing: 1, Unrecognized: 1},
		{Provider: "codex", Speed: "ultrafast", Sent: 1, Different: 1},
	}
	if !slices.Equal(groups, want) {
		t.Fatalf("observations = %+v, want %+v", groups, want)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.SpeedObservations(cancelled, "example", start, end); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled = %v", err)
	}
}

func TestSpeedObservationsReferenceIsSeparateFromConfirmation(t *testing.T) {
	s := openTestStore(t)
	d := speedPricingDetail()
	d.Provider, d.SentServiceTier, d.ResponseServiceTier = "codex", "priority", "default"
	d.Generate, d.Completed = true, true
	pricing := pricingSnapshot{
		detailedPriceFn: func(string, time.Time) (detailedPrice, bool) {
			return speedPricingPrice(), true
		},
	}
	_, receipt, err := buildPricingReceipt(&d, pricing, d.Timestamp)
	if err != nil {
		t.Fatal(err)
	}
	d.PricingReceipt = receipt
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = persistEventWithPricing(t.Context(), tx, s, &d, pricing); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	p := &Persister{store: s}
	got, err := p.SpeedObservations(t.Context(), d.Model, d.Timestamp, d.Timestamp.Add(time.Second))
	want := SpeedObservation{
		Provider:      "codex",
		Speed:         "fast",
		Sent:          1,
		Different:     1,
		Reference:     1,
		MinMultiplier: 2,
		MaxMultiplier: 2,
	}
	if err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("observations = %+v, %v; want %+v", got, err, want)
	}
}
