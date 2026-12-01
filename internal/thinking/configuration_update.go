package thinking

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// normalizeNativeResponsesEffort keeps the target's update timeline intact.
func normalizeNativeResponsesEffort(
	body []byte,
	model *registry.ModelInfo,
	applier ProviderApplier,
	from, to string,
	skipBaseline bool,
) ([]byte, error) {
	if model == nil || model.Thinking == nil || IsUserDefinedModel(model) || !gjson.ValidBytes(body) {
		return body, nil
	}
	var paths []string
	if !skipBaseline {
		paths = append(paths, "reasoning.effort")
	}
	if input := gjson.GetBytes(body, "input"); input.IsArray() {
		for i, item := range input.Array() {
			if item.Get("type").String() == "configuration_update" {
				paths = append(paths, "input."+strconv.Itoa(i)+".reasoning.effort")
			}
		}
	}
	out := body
	for _, path := range paths {
		raw := gjson.GetBytes(body, path)
		if raw.Type != gjson.String || strings.TrimSpace(raw.String()) == "" || strings.EqualFold(
			strings.TrimSpace(raw.String()), string(LevelNone),
		) || HasLevel(model.Thinking.Levels, raw.String()) {
			continue
		}
		config, err := validateConfig(
			Config{
				Mode: ModeLevel, Level: Level(strings.ToLower(strings.TrimSpace(raw.String()))),
			}, model, from, to, false,
		)
		if err != nil {
			return body, err
		}
		normalized, err := applier.Apply([]byte(`{}`), *config, model)
		if err != nil {
			return body, err
		}
		if effort := gjson.GetBytes(
			normalized, "reasoning.effort",
		); effort.Type == gjson.String && effort.String() != raw.String() {
			out, err = sjson.SetRawBytes(out, path, []byte(effort.Raw))
			if err != nil {
				return body, err
			}
		}
	}
	return out, nil
}

// stripConfigurationUpdates removes Responses input items the selected model cannot accept.
func stripConfigurationUpdates(body []byte) ([]byte, error) {
	if !gjson.ValidBytes(body) {
		return body, nil
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body, nil
	}
	kept := make([]string, 0, len(input.Array()))
	removed := false
	input.ForEach(
		func(_, item gjson.Result) bool {
			if item.Get("type").String() == "configuration_update" {
				removed = true
			} else {
				kept = append(kept, item.Raw)
			}
			return true
		},
	)
	if !removed {
		return body, nil
	}
	result, err := sjson.SetRawBytes(body, "input", []byte("["+strings.Join(kept, ",")+"]"))
	if err != nil {
		return body, fmt.Errorf("remove unsupported configuration updates: %w", err)
	}
	return result, nil
}

func stripResponsesEffort(body []byte) ([]byte, error) {
	if !gjson.ValidBytes(body) || !gjson.GetBytes(body, "reasoning.effort").Exists() {
		return body, nil
	}
	result, err := sjson.DeleteBytes(body, "reasoning.effort")
	if err != nil {
		return body, fmt.Errorf("remove unsupported reasoning effort: %w", err)
	}
	if reasoning := gjson.GetBytes(result, "reasoning"); reasoning.IsObject() && len(reasoning.Map()) == 0 {
		result, err = sjson.DeleteBytes(result, "reasoning")
		if err != nil {
			return body, fmt.Errorf("remove empty reasoning config: %w", err)
		}
	}
	return result, nil
}
