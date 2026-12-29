package helps

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

const (
	persistentWindow     = 24 * time.Hour
	persistentClockLimit = 4096
)

// The retention period starts on receipt, even for an SDK deadline already in the past.
type persistentDeadline struct {
	cutoff, expiry time.Time
}

type persistentTurnClock struct {
	mu        sync.Mutex
	deadlines map[string]persistentDeadline
}

var codexClock persistentTurnClock

func (clock *persistentTurnClock) resolve(
	ctx context.Context,
	key string,
	now, candidate time.Time,
	readOnly bool,
) (time.Time, error) {
	if key == "" {
		return candidate, nil
	}
	client, shared, err := home.KVClientFromContext(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if shared {
		if !readOnly {
			value := strconv.AppendInt(nil, candidate.Unix(), 10)
			won, err := client.KVSet(ctx, key, value, home.KVSetOptions{NX: true, EX: 2 * persistentWindow})
			if err != nil || won {
				return candidate, err
			}
		}
		raw, found, err := client.KVGet(ctx, key)
		if err != nil || (!found && readOnly) {
			return candidate, err
		}
		seconds, err := strconv.ParseInt(string(raw), 10, 64)
		if !found || err != nil {
			return time.Time{}, fmt.Errorf("missing or invalid Codex turn deadline")
		}
		return time.Unix(seconds, 0).UTC(), nil
	}
	clock.mu.Lock()
	defer clock.mu.Unlock()
	if previous, ok := clock.deadlines[key]; ok && now.Before(previous.expiry) {
		return previous.cutoff, nil
	}
	if readOnly {
		return candidate, nil
	}
	if clock.deadlines == nil {
		clock.deadlines = make(map[string]persistentDeadline)
	}
	if len(clock.deadlines) >= persistentClockLimit {
		var oldest string
		for id, entry := range clock.deadlines {
			if !now.Before(entry.expiry) {
				delete(clock.deadlines, id)
			} else if oldest == "" || entry.expiry.Before(clock.deadlines[oldest].expiry) {
				oldest = id
			}
		}
		if len(clock.deadlines) >= persistentClockLimit {
			delete(clock.deadlines, oldest)
		}
	}
	clock.deadlines[key] = persistentDeadline{cutoff: candidate, expiry: now.Add(2 * persistentWindow)}
	return candidate, nil
}

func persistentCallID(items []gjson.Result) string {
	for _, item := range items {
		switch item.Get("type").Str {
		case "function_call", "custom_tool_call", "computer_call", "shell_call", "apply_patch_call":
			if id := item.Get("call_id").Str; id != "" {
				return id
			}
		}
	}
	return ""
}

func (turn *CodexPersistentTurn) clockKey(owner, session string, items []gjson.Result, user int) string {
	if owner == "" || user < 0 {
		return ""
	}
	const prefix = "cpa:codex:persistent:v1:"
	if session == "" {
		// Stateless SDK requests are linked only by an actual upstream tool call.
		turn.callScope = prefix + "call:" + owner + ":"
		if call := persistentCallID(items[user+1:]); call != "" {
			return turn.callScope + home.HashKeyPart(call)
		}
		return ""
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s:%q", owner, session)
	for _, item := range items[:user+1] {
		if item.Get("role").Str != "user" {
			continue
		}
		content := item.Get("content")
		if content.IsArray() && content.Get("#").Int() == 1 && content.Get("0.type").Str == "input_text" {
			content = content.Get("0.text")
		}
		text := content.Raw
		if content.Type == gjson.String {
			text = content.Str
		}
		_, _ = fmt.Fprintf(h, ":%d:%d:", content.Type, len(text))
		_, _ = h.Write([]byte(text))
	}
	return fmt.Sprintf("%sturn:%x", prefix, h.Sum(nil))
}

// RememberToolCall associates a completed response with the existing deadline, not its completion time.
func (turn *CodexPersistentTurn) RememberToolCall(ctx context.Context, payload []byte) {
	if turn == nil || turn.callScope == "" || turn.deadline.IsZero() {
		return
	}
	id := persistentCallID(gjson.GetBytes(payload, "response.output").Array())
	if id == "" {
		return
	}
	key := turn.callScope + home.HashKeyPart(id)
	if _, err := codexClock.resolve(ctx, key, time.Now(), turn.deadline, false); err != nil {
		log.Warn("Codex tool completed but its persistent deadline could not be saved")
	}
}
