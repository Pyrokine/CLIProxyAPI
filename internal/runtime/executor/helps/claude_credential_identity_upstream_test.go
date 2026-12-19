package helps

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

func TestClaudeUpstreamSessionUUIDCredentialAndCallerIsolation(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"hello"}]}`)
	session := func(credential, caller string) string {
		return ClaudeAgentSessionUUIDForRequest(
			nil, body, body, false, credential,
			map[string]any{"execution_session_id": "same-session", "caller_scope": caller},
		)
	}
	base := session("credential-a", "caller-a")
	parsed, err := uuid.Parse(base)
	if err != nil || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 {
		t.Fatalf("session is not RFC4122 UUIDv4: %q", base)
	}
	if base != session("credential-a", "caller-a") || base == session(
		"credential-b", "caller-a",
	) || base == session("credential-a", "caller-b") {
		t.Fatal("session identity is not stable and isolated")
	}
	native := "018c09e3-1100-4000-8000-000000000001"
	if actual := ClaudeAgentSessionUUIDForRequest(
		http.Header{"X-Claude-Code-Session-Id": {native}}, body, body, true, "credential-a",
	); actual != native {
		t.Fatalf("native session=%q", actual)
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(
			func() {
				if actual := session("credential-a", "caller-a"); actual != base {
					t.Errorf("concurrent session=%q", actual)
				}
			},
		)
	}
	wg.Wait()
}

func TestClaudeUpstreamBillingCommitsOnlyCompletedGenerations(t *testing.T) {
	ResetClaudeDiagnosticsForTest()
	t.Cleanup(ResetClaudeDiagnosticsForTest)
	key, seq, _, _, prompt := BeginClaudeContinuity("credential", "conversation", true, "")
	first := NextClaudeBillingTurn(key, true, "sdk-ts")
	if first.PromptIndex != 0 || first.TurnIndex != 1 || first.Origin != "sdk" {
		t.Fatalf("first=%+v", first)
	}
	// A failed attempt leaves the committed counters unchanged.
	if next := NextClaudeBillingTurn(key, true, "cli"); next.PromptIndex != 0 || next.TurnIndex != 1 {
		t.Fatalf("uncommitted=%+v", next)
	}
	CommitClaudeContinuityTurn(key, seq, "", "req_first", prompt, first)
	_, later, _, _, same := BeginClaudeContinuity("credential", "conversation", false, "")
	continuation := NextClaudeBillingTurn(key, false, "cli")
	if same != prompt || continuation.PromptIndex != 0 || continuation.TurnIndex != 2 {
		t.Fatalf("continuation=%+v prompt=%q", continuation, same)
	}
	CommitClaudeContinuityTurn(key, later, "msg_later", "req_later", same, continuation)
	CommitClaudeContinuityTurn(key, seq, "msg_stale", "req_stale", prompt, first)
	_, _, previous, _, _ := BeginClaudeContinuity("credential", "conversation", true, "")
	next := NextClaudeBillingTurn(key, true, "cli")
	if previous != "msg_later" || next.PromptIndex != 1 || next.TurnIndex != 1 {
		t.Fatalf("late commit changed state: %q %+v", previous, next)
	}
}

func TestClaudeUpstreamBillingPartialExplicitCounters(t *testing.T) {
	ResetClaudeDiagnosticsForTest()
	t.Cleanup(ResetClaudeDiagnosticsForTest)
	body := []byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: ` +
		`cc_prompt_index=4; cc_turn_index=8;"}],` +
		`"messages":[{"role":"user","content":"hello"}]}`)
	key, sequence, _, _, prompt := BeginClaudeContinuity("credential", "explicit-counter-session", true, "")
	turn := NextClaudeBillingTurn(key, true, "cli", body)
	if turn.PromptIndex != 4 || turn.TurnIndex != 8 {
		t.Fatalf("explicit counters=%+v", turn)
	}
	CommitClaudeContinuityTurn(key, sequence, "msg_first", "req_first", prompt, turn)
	continuation := []byte(`{"messages":[{"role":"user","content":"hello"},` +
		`{"role":"assistant","content":"tool"},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool_1","content":"done"}]}]}`)
	turn = NextClaudeBillingTurn(key, false, "cli", continuation)
	if turn.PromptIndex != 4 || turn.TurnIndex != 9 {
		t.Fatalf("continuation counters=%+v", turn)
	}
	partial := []byte(strings.Replace(string(body), " cc_turn_index=8;", "", 1))
	result := InjectClaudeBillingTags(partial, "", uuid.NewString(), turn)
	billing := gjson.GetBytes(result, "system.0.text").String()
	if !strings.Contains(billing, "cc_prompt_index=4;") || !strings.Contains(billing, "cc_turn_index=9;") {
		t.Fatalf("partial counters=%s", billing)
	}
}

func TestClaudeUpstreamCalendarMigratesAcrossCredentialSessions(t *testing.T) {
	ResetClaudeDiagnosticsForTest()
	t.Cleanup(ResetClaudeDiagnosticsForTest)
	legacy, _, _ := BeginClaudeDiagnostics("credential-a", "canonical-session")
	if actual := PinClaudeSessionDate(legacy, "2026-12-04"); actual != "2026-12-04" {
		t.Fatal(actual)
	}
	calendar, _, _ := BeginClaudeDiagnostics("calendar", "canonical-session")
	if actual := PinClaudeSessionDate(calendar, "2026-12-05", legacy); actual != "2026-12-04" {
		t.Fatalf("migration=%q", actual)
	}
	if actual := PinClaudeSessionDate(calendar, "2026-12-06"); actual != "2026-12-04" {
		t.Fatalf("date changed=%q", actual)
	}
	claudeDiagnosticsState.Lock()
	entry := claudeDiagnosticsState.entries[calendar]
	entry.expiresAt = time.Now().Add(-time.Second)
	claudeDiagnosticsState.entries[calendar] = entry
	claudeDiagnosticsState.Unlock()
	calendar, _, _ = BeginClaudeDiagnostics("calendar", "canonical-session")
	if actual := PinClaudeSessionDate(calendar, "2026-12-06"); actual != "2026-12-06" {
		t.Fatalf("expired date survived=%q", actual)
	}
}

func TestClaudeUpstreamBillingTagsPreserveExplicitAndStripHelpers(t *testing.T) {
	body := []byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: ` +
		`cc_entrypoint=cli; cc_turn_origin=client; cc_prompt_index=4; cc_turn_index=8;"}],` +
		`"messages":[{"role":"user","content":"hello"}]}`)
	output := InjectClaudeBillingTags(
		body, "req_a", uuid.NewString(), ClaudeBillingTurn{PromptIndex: 1, TurnIndex: 2, Origin: "sdk"},
	)
	billing := gjson.GetBytes(output, "system.0.text").String()
	for _, value := range []string{"cc_turn_origin=client;", "cc_prompt_index=4;", "cc_turn_index=8;"} {
		if !strings.Contains(billing, value) {
			t.Fatalf("explicit tag changed: %s", billing)
		}
	}
	stripped := gjson.GetBytes(StripClaudeBillingTags(output), "system.0.text").String()
	for _, value := range []string{
		"cc_turn_origin=", "cc_prompt_index=", "cc_turn_index=", "cc_prompt_id=", "cc_prev_req=",
	} {
		if strings.Contains(stripped, value) {
			t.Fatalf("tag survived: %s", stripped)
		}
	}
}
