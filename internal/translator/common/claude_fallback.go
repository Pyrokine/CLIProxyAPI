package common

import (
	"slices"
	"strings"
	"unicode"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// claudeResponseModelID reads a bounded model ID from the Claude wire format.
func claudeResponseModelID(value gjson.Result) string {
	model := strings.TrimSpace(value.Str)
	if value.Type != gjson.String || model == "" || len(model) > 128 || strings.ContainsFunc(model, unicode.IsControl) {
		return ""
	}
	return model
}

func ClaudeFallbackBlockModel(block gjson.Result) string {
	if block.Get("type").Str == "fallback" {
		return claudeResponseModelID(block.Get("to.model"))
	}
	return ""
}

func ClaudeFallbackIterationModel(usage gjson.Result) string {
	if iterations := usage.Get("iterations"); iterations.IsArray() {
		for _, entry := range slices.Backward(iterations.Array()) {
			if entry.Get("type").Str == "fallback_message" {
				if model := claudeResponseModelID(entry.Get("model")); model != "" {
					return model
				}
			}
		}
	}
	return ""
}

// ClaudeFallbacks tracks the upstream model and its confirmed fallback stages for one message.
type ClaudeFallbacks struct {
	sent, initial, active string
	stages                [][]byte
	latest                int
}

func (f *ClaudeFallbacks) Start(request []byte, model gjson.Result) {
	initial := claudeResponseModelID(model)
	*f = ClaudeFallbacks{
		sent: claudeResponseModelID(gjson.GetBytes(request, "model")), initial: initial, active: initial,
	}
}

func (f *ClaudeFallbacks) Model(original string) string {
	if f.active != "" && (len(f.stages) > 0 || f.sent != "" && !sameClaudeModel(f.sent, f.active)) {
		return f.active
	}
	return original
}

func sameClaudeModel(a, b string) bool {
	a = strings.TrimSuffix(strings.ToLower(a), "-latest")
	b = strings.TrimSuffix(strings.ToLower(b), "-latest")
	if a == b {
		return true
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	suffix, ok := strings.CutPrefix(b, a+"-")
	if len(suffix) == 10 && suffix[4] == '-' && suffix[7] == '-' {
		suffix = suffix[:4] + suffix[5:7] + suffix[8:]
	}
	return ok && (len(suffix) == 8 || len(suffix) == 3) && strings.Trim(suffix, "0123456789") == ""
}

func (f *ClaudeFallbacks) Block(block gjson.Result, boundary string, offset int) bool {
	to := ClaudeFallbackBlockModel(block)
	if to == "" {
		return false
	}
	from := claudeResponseModelID(block.Get("from.model"))
	if from == "" {
		from = f.active
		if from == "" || sameClaudeModel(to, from) {
			from = f.sent
		}
	}
	return f.record(from, to, block.Get("trigger"), boundary, offset, true)
}

func (f *ClaudeFallbacks) Usage(usage gjson.Result, firstBoundary string) bool {
	iterations := usage.Get("iterations")
	if !iterations.IsArray() {
		return false
	}
	from := f.sent
	if from == "" {
		from = f.initial
	}
	previousModel := f.active
	var changed bool
	for _, entry := range iterations.Array() {
		model := claudeResponseModelID(entry.Get("model"))
		if model == "" {
			continue
		}
		switch entry.Get("type").Str {
		case "message":
			from = model
		case "fallback_message":
			boundary := ""
			if len(f.stages) == 0 && sameClaudeModel(f.initial, model) {
				boundary = firstBoundary
			}
			changed = f.record(from, model, gjson.Result{}, boundary, 0, false) || changed
			from = model
		}
	}
	return changed || previousModel != f.active
}

func (f *ClaudeFallbacks) record(from, to string, trigger gjson.Result, boundary string, offset int, block bool) bool {
	f.active = to
	f.latest = len(f.stages)
	for i, previous := range f.stages {
		if observed := gjson.GetBytes(previous, "to.model").Str; sameClaudeModel(observed, to) {
			f.latest = i
			if !block {
				if observed == to {
					return false
				}
				f.stages[i], _ = sjson.SetBytes(previous, "to.model", to)
				return true
			}
			break
		}
	}
	stage := []byte(`{}`)
	if from != "" && !sameClaudeModel(from, to) {
		stage, _ = sjson.SetBytes(stage, "from.model", from)
	}
	stage, _ = sjson.SetBytes(stage, "to.model", to)
	for _, key := range []string{"type", "category"} {
		if value := trigger.Get(key); value.Type == gjson.String {
			stage, _ = sjson.SetBytes(stage, "trigger."+key, value.Str)
		}
	}
	if boundary != "" {
		stage, _ = sjson.SetBytes(stage, boundary, offset)
	}
	if f.latest == len(f.stages) {
		f.stages = append(f.stages, stage)
	} else {
		f.stages[f.latest] = stage
	}
	return true
}

func (f *ClaudeFallbacks) WriteMetadata(payload []byte, prefix string) []byte {
	if len(f.stages) > 0 {
		payload, _ = sjson.SetRawBytes(payload, prefix+"fallback", f.stages[f.latest])
		payload, _ = sjson.SetRawBytes(payload, prefix+"fallbacks", JoinRawArray(f.stages))
	}
	return payload
}
