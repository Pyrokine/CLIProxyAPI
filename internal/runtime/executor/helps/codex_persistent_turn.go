package helps

import (
	"context"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const persistentTimestamp = "2006-01-02 15:04:05 UTC"
const persistentReminder = "<current_time_reminder>It is " + persistentTimestamp + ".</current_time_reminder>"

type persistentHistory struct {
	items          []gjson.Result
	prefix, user   int
	mode, reminder bool
	budget         time.Time
}

func persistentFinalAnswer(item gjson.Result) bool {
	return item.Get("role").Str == "assistant" && item.Get("phase").Str != "commentary"
}

func standaloneReminder(content gjson.Result) bool {
	if content.IsArray() && content.Get("#").Int() == 1 && content.Get("0.type").Str == "input_text" {
		content = content.Get("0.text")
	}
	if !strings.HasPrefix(content.Str, "<current_time_reminder>It is ") {
		return false
	}
	_, err := time.Parse(persistentReminder, content.Str)
	return err == nil
}

func (turn *CodexPersistentTurn) history(items []gjson.Result) persistentHistory {
	h := persistentHistory{user: -1, items: items[:0]}
	layout := strings.ReplaceAll(turn.deadlineFormat, "{{ deadline }}", persistentTimestamp)
	var pending time.Time
	newTurn := true
	for _, item := range items {
		role := item.Get("role").Str
		if role == "developer" && standaloneReminder(item.Get("content")) {
			continue
		}
		index := len(h.items)
		h.items = append(h.items, item)
		h.reminder = false
		if index == h.prefix && (role == "developer" || role == "system") {
			h.prefix++
		}
		if persistentFinalAnswer(item) {
			newTurn = true
		}
		if role == "user" && newTurn {
			h.user, h.budget, newTurn = index, pending, false
			pending = time.Time{}
		}
		if role != "developer" {
			continue
		}
		content := item.Get("content")
		for _, part := range content.Array() {
			text := strings.TrimSpace(part.Str)
			if part.IsObject() {
				text = strings.TrimSpace(part.Get("text").Str)
			}
			switch {
			case strings.HasPrefix(text, "<persistent_mode>") && strings.HasSuffix(text, "</persistent_mode>"):
				h.mode = true
			case strings.HasPrefix(text, "<current_time_reminder>") &&
				strings.HasSuffix(text, "</current_time_reminder>"):
				h.reminder = true
			case strings.HasPrefix(text, "<developer_instructions>"):
				_, stamp, ok := strings.Cut(text, "</developer_instructions>\n\n")
				if cutoff, err := time.Parse(layout, stamp); ok && err == nil {
					if newTurn {
						pending = cutoff
					} else {
						h.budget = cutoff
					}
				}
			}
		}
	}
	if !pending.IsZero() {
		h.budget = pending
	}
	return h
}

func (turn *CodexPersistentTurn) instructions(tools gjson.Result) (string, string) {
	names := make(map[string]bool)
	for _, tool := range tools.Array() {
		names[tool.Get("name").Str] = true
	}
	async := "commentary"
	if names["send_message_to_user_async"] {
		async = "`send_message_to_user_async`"
	}
	mode := strings.NewReplacer(
		"{{ approval_request_channel }}", "", "{{ async_message_tool }}", async,
		"`functions.send_message_to_user_async`", async,
	).Replace(turn.mode)
	var paragraphs []string
	for paragraph := range strings.SplitSeq(mode, "\n\n") {
		if strings.Contains(paragraph, "update_up_next") && !names["update_up_next"] {
			continue
		}
		if strings.HasPrefix(paragraph, "The system-provided deadline refreshes") {
			paragraph = "The 24-hour deadline stays fixed through tool calls, waiting time and mid-turn instructions."
		}
		paragraphs = append(paragraphs, paragraph)
	}
	budget := turn.budget
	if !names["clock.curr_time"] {
		budget = strings.ReplaceAll(budget, "clock.curr_time", "the current UTC time reminder")
	}
	return strings.Join(paragraphs, "\n\n"), budget
}

// Apply adds mode and budget messages before payload rules. Counting may read but never start a turn.
func (turn *CodexPersistentTurn) Apply(
	ctx context.Context,
	body []byte,
	owner, session string,
	countOnly bool,
	now time.Time,
) ([]byte, error) {
	now = now.UTC().Truncate(time.Second)
	h := turn.history(util.GetGJSONBytesNoCopy(body, "input").Array())
	key := turn.clockKey(owner, session, h.items, h.user)
	if !h.budget.IsZero() {
		turn.deadline = h.budget
	} else {
		if turn.deadline.IsZero() || turn.deadline.After(now.Add(persistentWindow)) {
			turn.deadline = now.Add(persistentWindow)
		}
		var err error
		turn.deadline, err = codexClock.resolve(ctx, key, now, turn.deadline, countOnly)
		if err != nil {
			return nil, err
		}
	}
	mode, budget := turn.instructions(util.GetGJSONBytesNoCopy(body, "tools"))
	out := make([]string, 0, len(h.items)+3)
	add := func(text string) error {
		const message = `{"type":"message","role":"developer","content":[{"type":"input_text"}]}`
		item, err := sjson.Set(message, "content.0.text", text)
		out = append(out, item)
		return err
	}
	if h.user < 0 {
		h.user = h.prefix
	}
	for i := 0; i <= len(h.items); i++ {
		if !h.mode && i == h.prefix {
			if err := add("<persistent_mode>\n" + mode + "\n</persistent_mode>"); err != nil {
				return nil, err
			}
		}
		if h.budget.IsZero() && i == h.user {
			deadline := strings.ReplaceAll(
				turn.deadlineFormat,
				"{{ deadline }}",
				turn.deadline.Format(persistentTimestamp),
			)
			if err := add(
				"<developer_instructions>" + budget + "</developer_instructions>\n\n" +
					deadline,
			); err != nil {
				return nil, err
			}
		}
		if i < len(h.items) {
			out = append(out, h.items[i].Raw)
		}
	}
	if !h.reminder {
		if err := add(now.Format(persistentReminder)); err != nil {
			return nil, err
		}
	}
	return sjson.SetRawBytes(body, "input", []byte("["+strings.Join(out, ",")+"]"))
}
