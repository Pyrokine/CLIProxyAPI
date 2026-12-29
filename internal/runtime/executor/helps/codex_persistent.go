package helps

import (
	"bytes"
	"errors"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const persistentSetting = "reasoning.experimental.persistent"

// CodexPersistentTurn belongs to one execution attempt, never to the caller's request metadata.
type CodexPersistentTurn struct {
	mode, budget, deadlineFormat string
	deadline                     time.Time
	callScope                    string
}

// MayHaveCodexPersistent also recognizes escaped SDK field and item names.
func MayHaveCodexPersistent(body []byte) bool {
	return bytes.Contains(body, []byte(`"persistent"`)) || bytes.Contains(body, []byte(`"reasoning_deadline"`)) ||
		bytes.Contains(body, []byte(`\u`))
}

// PrepareCodexPersistent consumes SDK fields before thinking folds unsupported configuration updates.
func PrepareCodexPersistent(
	body []byte,
	req cliproxyexecutor.Request,
	auth *cliproxyauth.Auth,
	compact bool,
) ([]byte, *CodexPersistentTurn, error) {
	if !MayHaveCodexPersistent(body) {
		return body, nil, nil
	}
	settings := persistentSettings{}
	updated, err := settings.normalize(body)
	if err != nil {
		return nil, nil, err
	}
	var deadline gjson.Result
	var history, changed bool
	input := util.GetGJSONBytesNoCopy(updated, "input")
	if input.IsArray() {
		var kept []string
		for _, item := range input.Array() {
			switch item.Get("type").Str {
			case "configuration_update":
				normalized, err := settings.normalize([]byte(item.Raw))
				if err != nil {
					return nil, nil, err
				}
				changed = changed || string(normalized) != item.Raw
				kept = append(kept, string(normalized))
				continue
			case "reasoning_deadline":
				deadline, history, changed = item, true, true
				continue
			case "clock_call", "clock_call_output":
				changed = true
				continue
			case "compaction_trigger":
				compact = true
			}
			if persistentFinalAnswer(item) {
				deadline = gjson.Result{}
			}
			kept = append(kept, item.Raw)
		}
		if !settings.seen && !history {
			return body, nil, nil
		}
		if changed {
			updated, err = sjson.SetRawBytes(updated, "input", []byte("["+strings.Join(kept, ",")+"]"))
			if err != nil {
				return nil, nil, err
			}
		}
	} else if !settings.seen {
		return body, nil, nil
	}
	updated, clock, err := removePersistentClock(updated)
	if err != nil || !settings.active || compact || thinking.ParseSuffix(req.Model).HasSuffix {
		return updated, nil, err
	}
	if !clock {
		return nil, nil, errors.New("persistent reasoning requires a hosted clock tool")
	}
	turn, err := persistentTemplate(req, auth)
	if err != nil {
		return nil, nil, err
	}
	if deadline.Exists() {
		const invalidDeadline = "reasoning_deadline.deadline must be a UTC RFC 3339 timestamp"
		cutoff, err := time.Parse(time.RFC3339, deadline.Get("deadline").Str)
		if err != nil {
			return nil, nil, errors.New(invalidDeadline)
		}
		if _, offset := cutoff.Zone(); offset != 0 || cutoff.IsZero() {
			return nil, nil, errors.New(invalidDeadline)
		}
		turn.deadline = cutoff.UTC()
	}
	return updated, turn, nil
}

type persistentSettings struct{ seen, active bool }

func (s *persistentSettings) normalize(body []byte) ([]byte, error) {
	reasoning := util.GetGJSONBytesNoCopy(body, "reasoning")
	setting := reasoning.Get("experimental.persistent")
	effort := reasoning.Get("effort")
	if !setting.Exists() {
		if strings.TrimSpace(effort.Str) != "" {
			s.active = false
		}
		return body, nil
	}
	if setting.Get("deadline").Str != "24h" {
		return nil, errors.New("reasoning.experimental.persistent.deadline must be 24h")
	}
	if effort.Type != gjson.Null {
		return nil, errors.New("omit reasoning.effort or set it to null for persistent reasoning")
	}
	s.seen, s.active = true, true
	path := persistentSetting
	if len(reasoning.Get("experimental").Map()) == 1 {
		path = "reasoning.experimental"
	}
	out, err := sjson.DeleteBytes(body, path)
	if err != nil {
		return nil, err
	}
	return sjson.SetBytes(out, "reasoning.effort", "disabled")
}

func withoutHostedClock(body []byte, path string) ([]byte, bool, error) {
	tools := util.GetGJSONBytesNoCopy(body, path)
	if !tools.IsArray() {
		return body, false, nil
	}
	items := tools.Array()
	kept := make([]string, 0, len(items))
	for _, tool := range items {
		if tool.Get("type").Str != "clock" {
			kept = append(kept, tool.Raw)
		}
	}
	if len(kept) == len(items) {
		return body, false, nil
	}
	out, err := sjson.SetRawBytes(body, path, []byte("["+strings.Join(kept, ",")+"]"))
	return out, true, err
}

func removePersistentClock(body []byte) ([]byte, bool, error) {
	out, found, err := withoutHostedClock(body, "tools")
	if err != nil {
		return nil, false, err
	}
	choice := gjson.GetBytes(out, "tool_choice")
	clockOnly := choice.Get("type").Str == "clock"
	if choice.Get("type").Str == "allowed_tools" {
		var removed bool
		out, removed, err = withoutHostedClock(out, "tool_choice.tools")
		if err != nil {
			return nil, false, err
		}
		clockOnly = removed && gjson.GetBytes(out, "tool_choice.tools.#").Int() == 0
	}
	hasTools := gjson.GetBytes(out, "tools.#").Int() > 0
	if clockOnly && hasTools {
		// Removing an exclusive choice must not authorize other declared tools.
		out, err = sjson.SetBytes(out, "tool_choice", "none")
	} else if clockOnly || (found && !hasTools && choice.Str == "required") {
		out, err = sjson.DeleteBytes(out, "tool_choice")
	}
	return out, found, err
}

func persistentTemplate(req cliproxyexecutor.Request, auth *cliproxyauth.Auth) (*CodexPersistentTurn, error) {
	model := thinking.ParseSuffix(req.Model).ModelName
	info, bound := cliproxyauth.ResolvedModelInfo(req)
	if !bound && auth != nil {
		models := registry.GetGlobalRegistry().GetModelsForClient(auth.ID)
		if len(models) == 0 {
			models = registry.GetCodexModelsForPlan(auth.Attributes["plan_type"], false)
		}
		for _, candidate := range models {
			if candidate != nil && strings.EqualFold(candidate.ID, model) {
				info = candidate
				break
			}
		}
	}
	if info == nil || info.Thinking == nil || !thinking.HasLevel(info.Thinking.Modes, "persistent") {
		return nil, errors.New("selected Codex model does not support persistent reasoning")
	}
	slug := strings.TrimSpace(info.CatalogName)
	if slug == "" {
		slug = model
	} else {
		slug = thinking.ParseSuffix(slug).ModelName
	}
	var turn CodexPersistentTurn
	util.GetGJSONBytesNoCopy(registry.GetCodexClientModelsJSON(), "models").ForEach(
		func(_, entry gjson.Result) bool {
			if !strings.EqualFold(entry.Get("slug").Str, slug) {
				return true
			}
			messages := entry.Get("model_messages")
			budget := messages.Get("persistent_turn_budget")
			turn.mode = strings.TrimSpace(messages.Get("persistent_instructions").Str)
			turn.budget = strings.TrimSpace(budget.Get("instructions").Str)
			turn.deadlineFormat = strings.TrimSpace(budget.Get("deadline_template").Str)
			return false
		},
	)
	if turn.mode == "" || turn.budget == "" || !strings.Contains(turn.deadlineFormat, "{{ deadline }}") {
		return nil, errors.New("selected Codex model has no complete persistent template")
	}
	return &turn, nil
}
