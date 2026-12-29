package usage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

func TestAPIKeyBalancesUseReservationEvidenceWithoutWrites(t *testing.T) {
	store := openTestStore(t)
	p := &Persister{store: store}
	ctx := context.Background()
	now := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Hour)
	req := apiKeyReservationRequest(
		now, "preview",
		coreusage.APIKeyPolicyLimit{Window: time.Hour, Requests: 3, Tokens: 100, CostMicro: 1000},
		coreusage.APIKeyPolicyLimit{Window: 2 * time.Hour, Tokens: 9007199254740993},
	)
	read := func(at time.Time) APIKeyWindowBalance {
		t.Helper()
		got, err := p.APIKeyBalances(ctx, req.KeyIdentity, req.PolicyProfile, req.Limits, at)
		if err != nil || len(got) != 2 {
			t.Fatalf("read windows: %v, %v", got, err)
		}
		encoded, err := json.Marshal(got[1])
		if err != nil || !strings.Contains(string(encoded), `"limit":"9007199254740993"`) || got[1].Requests != nil {
			t.Fatalf("second window: %s, %v", encoded, err)
		}
		return got[0]
	}
	if b := read(now.Add(time.Hour)); b.CostMicro.Available != 1000 || b.Exhausted {
		t.Fatal(b)
	}
	reservation, err := p.ReserveAPIKey(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	b := read(now.Add(-time.Hour))
	if !b.StartsAt.Equal(now) || !b.EndsAt.Equal(now.Add(time.Hour)) || !b.Exhausted ||
		b.Requests.Reserved != 1 || b.Tokens.Reserved != 100 || b.CostMicro.Reserved != 1000 {
		t.Fatalf("pending: %+v", b)
	}
	if err = p.MarkAPIKeyReservationUnknown(ctx, reservation.ID, "unknown"); err != nil {
		t.Fatal(err)
	}
	if b = read(now); b.CostMicro.Uncertain != 1000 || b.CostMicro.Reserved != 0 {
		t.Fatalf("unknown: %+v", b.CostMicro)
	}
	b = read(now.Add(2 * time.Hour))
	if b.Exhausted || readAPIKeyReservationState(t, store, reservation.ID) != "unknown" {
		t.Fatal("preview advanced reservation state")
	}
	persistAPIKeyReservationUsage(
		t, store, FlatDetail{
			Timestamp: now, Model: "canonical-model", ReservationID: reservation.ID,
			Tokens: tokenStats{TotalTokens: 25}, CostStatus: costStatusPartial, CostReason: "missing cache rate",
			costMicro: 200, costTrusted: true,
		},
	)
	b = read(now)
	if b.CostMicro.Used != 200 || b.CostMicro.MissingPrice != 800 || b.CostMicro.Available != 0 ||
		b.CostMicro.Uncertain != 0 || b.CostMicro.Reserved != 0 || b.Tokens.Available != 75 || b.Requests.Used != 1 {
		t.Fatalf("partial cost = %+v, tokens = %+v, requests = %+v", b.CostMicro, b.Tokens, b.Requests)
	}
	req.LogicalRequestID = "second"
	_, err = p.ReserveAPIKey(ctx, req)
	limit, ok := errors.AsType[*coreusage.APIKeyLimitExceededError](err)
	if !ok || !limit.RetryAt.Equal(b.EndsAt) {
		t.Fatalf("reservation retry time differs from preview: %v", err)
	}
	req.PolicyProfile = "another"
	if b = read(now); b.Exhausted || b.CostMicro.Available != 1000 {
		t.Fatal("profile mixed")
	}
}
