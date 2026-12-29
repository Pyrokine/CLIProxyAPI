package helps

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/tidwall/gjson"
)

func TestCodexPersistentTurnHistory(t *testing.T) {
	const user = `{"role":"user","content":"same question"}`
	const call = `{"type":"function_call","name":"check","call_id":"one","arguments":"{}"}`
	const done = `{"type":"function_call_output","call_id":"one","output":"ok"}`
	const first = `{"role":"user","content":[{"type":"input_text","text":"same question"}]}`
	const steering = `{"role":"assistant","phase":"commentary","content":"checking"},` +
		`{"role":"user","content":"more detail"}`
	const next = `{"role":"assistant","phase":"final_answer","content":"answer"},` + user
	template := CodexPersistentTurn{
		mode:           "mode",
		budget:         "fixed",
		deadlineFormat: "The task deadline is {{ deadline }}.",
	}
	start := time.Date(2026, 3, 31, 19, 5, 2, 0, time.FixedZone("UTC+8", 8*60*60))
	for _, session := range []string{"session-id", ""} {
		t.Run(
			"session="+session, func(t *testing.T) {
				client := &scopedClaudeIDKV{newFakeClaudeDeviceProfileKVClient()}
				ctx := home.WithClientScope(t.Context(), home.ClientScope{Client: client, Enabled: true})
				apply := func(
					items, owner, sessionID string, age time.Duration, count bool, want string,
				) (*CodexPersistentTurn, []byte) {
					t.Helper()
					turn := template
					payload := []byte(`{"input":[` + items + `]}`)
					out, err := turn.Apply(ctx, payload, owner, sessionID, count, start.Add(age))
					if err != nil || !strings.Contains(string(out), "The task deadline is "+want+" UTC.") ||
						strings.Count(string(out), "The task deadline is ") != 1 ||
						!strings.HasPrefix(gjson.GetBytes(out, "input.0.content.0.text").Str, "<persistent_mode>") {
						t.Fatalf("turn %s: %s (%v)", want, out, err)
					}
					reminder := gjson.GetBytes(out, "input.@reverse.0.content.0.text").Str
					if reminder != start.Add(age).UTC().Format(persistentReminder) {
						t.Fatalf("stale reminder: %s", reminder)
					}
					return &turn, out
				}
				apply(first, "owner", session, -time.Hour, true, "2026-04-01 10:05:02")
				if client.setNXCount != 0 || len(client.values) != 0 {
					t.Fatal("count started a turn")
				}
				turn, _ := apply(first, "owner", session, 0, false, "2026-04-01 11:05:02")
				turn.RememberToolCall(ctx, []byte(`{"response":{"output":[`+call+`]}}`))
				if client.setNXCount != 1 || client.lastSetNXTTL != 48*time.Hour {
					t.Fatal("missing fixed deadline")
				}
				for key, value := range client.values {
					if strings.Contains(key, "same question") || strings.Contains(key, "session-id") ||
						string(value) != fmt.Sprint(start.Add(24*time.Hour).Unix()) {
						t.Fatalf("unexpected clock data %q=%q", key, value)
					}
				}
				follow := user + "," + call + "," + done + "," + steering
				apply(follow, "owner", session, 13*time.Hour, true, "2026-04-01 11:05:02")
				if client.setNXCount != 1 {
					t.Fatal("count wrote to an existing turn")
				}
				_, out := apply(follow, "owner", session, 25*time.Hour, false, "2026-04-01 11:05:02")
				if !strings.Contains(string(out), call+","+done) {
					t.Fatal("tool replay changed")
				}
				apply(follow, "different-owner", session, 25*time.Hour, false, "2026-04-02 12:05:02")
				apply(follow, "owner", "other-session", 26*time.Hour, false, "2026-04-02 13:05:02")
				apply(follow+","+next, "owner", session, 27*time.Hour, false, "2026-04-02 14:05:02")
			},
		)
	}
}

func TestCodexPersistentDeveloperReplay(t *testing.T) {
	const budget = `{"role":"developer","content":"<developer_instructions>keep</developer_instructions>` +
		`\n\nThe task deadline is 2026-04-22 03:00:00 UTC."}`
	const user = `{"role":"user","content":"<persistent_mode>user text</persistent_mode>"}`
	const update = `{"type":"configuration_update","text":{"format":{"type":"text"}}}`
	const stale = `{"role":"developer","content":"<current_time_reminder>` +
		`It is 2026-04-21 03:00:00 UTC.</current_time_reminder>"}`
	const final = `{"role":"assistant","content":"ok"}`
	now := time.Date(2026, 4, 21, 6, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		input     string
		deadlines int
	}{
		{budget + "," + update + "," + user, 1},
		{user + "," + budget + "," + update + "," + user, 1},
		{user + "," + budget + "," + final + "," + user, 2},
		{user + "," + final + "," + budget + "," + update + "," + user, 1},
	} {
		turn := &CodexPersistentTurn{
			mode:           "policy",
			budget:         "budget",
			deadlineFormat: "The task deadline is {{ deadline }}.",
		}
		input := []byte(`{"input":[` + test.input + "," + stale + `]}`)
		for i := range 2 {
			var err error
			input, err = turn.Apply(t.Context(), input, "", "", false, now.Add(time.Duration(i)*time.Hour))
			if err != nil || !strings.Contains(string(input), budget) || strings.Contains(string(input), stale) ||
				strings.Count(
					string(input),
					"The task deadline is ",
				) != test.deadlines || strings.Count(string(input), "policy") != 1 ||
				strings.Count(string(input), "<current_time_reminder>") != 1 || !strings.Contains(string(input), user) {
				t.Fatalf("replay %d: %s (%v)", i, input, err)
			}
		}
	}
}

func TestCodexPersistentClockChoice(t *testing.T) {
	for _, choice := range []string{
		`"required"`, `{"type":"clock"}`, `{"type":"allowed_tools","tools":[{"type":"clock"}]}`,
	} {
		body := []byte(`{"tools":[{"type":"clock"}],"tool_choice":` + choice + `}`)
		out, found, err := removePersistentClock(body)
		if err != nil || !found || gjson.GetBytes(out, "tool_choice").Exists() {
			t.Fatalf("orphan clock choice: %s (%v)", out, err)
		}
	}
	const body = `{"tools":[{"type":"clock"},{"type":"function","name":"clock"}],"tool_choice":{"type":"clock"}}`
	out, _, err := removePersistentClock([]byte(body))
	if err != nil || gjson.GetBytes(out, "tool_choice").Str != "none" ||
		gjson.GetBytes(out, "tools.0.name").Str != "clock" {
		t.Fatalf("client function changed eligibility: %s (%v)", out, err)
	}
}

func TestCodexPersistentClockScopeAndFailures(t *testing.T) {
	var clock persistentTurnClock
	now := time.Now().UTC().Truncate(time.Second)
	local := home.WithClientScope(t.Context(), home.ClientScope{})
	key := "test-turn"
	resolve := func(ctx context.Context, candidate time.Time) (time.Time, error) {
		return clock.resolve(ctx, key, now, candidate, false)
	}
	var wg sync.WaitGroup
	results := make(chan time.Time, 12)
	for i := range cap(results) {
		wg.Go(func() {
			deadline, err := resolve(local, now.Add(time.Duration(1+i)*time.Hour))
			if err != nil {
				t.Error(err)
			}
			results <- deadline
		})
	}
	wg.Wait()
	close(results)
	first := <-results
	for other := range results {
		if other != first {
			t.Fatalf("concurrent starts diverged: %v, %v", first, other)
		}
	}
	if deadline, err := clock.resolve(local, key, now.Add(49*time.Hour), now.Add(73*time.Hour), false); err != nil ||
		deadline != now.Add(73*time.Hour) {
		t.Fatalf("clock entry did not expire: %v %v", deadline, err)
	}
	oldDeadline := now.Add(-2 * persistentWindow)
	if _, err := clock.resolve(local, "late", now, oldDeadline, false); err != nil {
		t.Fatal(err)
	}
	if got, err := clock.resolve(local, "late", now, now.Add(persistentWindow), false); err != nil ||
		got != oldDeadline {
		t.Fatalf("late replay acquired a new deadline: %v %v", got, err)
	}
	client := &scopedClaudeIDKV{newFakeClaudeDeviceProfileKVClient()}
	remote := home.WithClientScope(t.Context(), home.ClientScope{Client: client, Enabled: true})
	client.setNXErr = errors.New("synthetic clock failure")
	if _, err := resolve(remote, now); !errors.Is(err, client.setNXErr) {
		t.Fatalf("clock storage error lost: %v", err)
	}
	client.setNXErr = nil
	client.values[key] = []byte("not a timestamp")
	if _, err := resolve(remote, now); err == nil {
		t.Fatal("corrupt shared clock started a new turn")
	}
}
