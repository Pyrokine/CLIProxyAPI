package helps

import (
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ShouldUseMaxCompletionTokensForModel resolves the upstream model before the client alias.
func ShouldUseMaxCompletionTokensForModel(
	compat *config.OpenAICompatibility,
	upstreamModel, requestedModel string,
) bool {
	model := OpenAICompatibilityModelFor(compat, upstreamModel, requestedModel)
	return model != nil && model.UseMaxCompletionTokens
}

// OpenAICompatibilityModelFor resolves options from the selected upstream before the client alias.
func OpenAICompatibilityModelFor(
	compat *config.OpenAICompatibility, upstreamModel, requestedModel string,
) *config.OpenAICompatibilityModel {
	if compat == nil {
		return nil
	}
	for _, candidate := range []string{upstreamModel, requestedModel} {
		model := normalizeOpenAICompatibilityModelName(candidate)
		if model == "" {
			continue
		}
		var alias *config.OpenAICompatibilityModel
		for i := range compat.Models {
			entry := &compat.Models[i]
			if strings.EqualFold(model, normalizeOpenAICompatibilityModelName(entry.Name)) {
				return entry
			}
			if alias == nil && strings.EqualFold(model, normalizeOpenAICompatibilityModelName(entry.Alias)) {
				alias = entry
			}
		}
		if alias != nil {
			return alias
		}
	}
	return nil
}

// NormalizeOpenAIMaxTokens selects the token limit field accepted by the upstream model.
func NormalizeOpenAIMaxTokens(payload []byte, useMaxCompletionTokens bool) ([]byte, error) {
	if len(payload) == 0 {
		return payload, nil
	}
	preferred, other := "max_tokens", "max_completion_tokens"
	if useMaxCompletionTokens {
		preferred, other = other, preferred
	}
	if gjson.GetBytes(payload, other).Exists() {
		if !gjson.GetBytes(payload, preferred).Exists() {
			value := gjson.GetBytes(payload, other)
			var err error
			payload, err = sjson.SetRawBytes(payload, preferred, []byte(value.Raw))
			if err != nil {
				return nil, fmt.Errorf("set %s: %w", preferred, err)
			}
		}
		var err error
		payload, err = sjson.DeleteBytes(payload, other)
		if err != nil {
			return nil, fmt.Errorf("remove %s: %w", other, err)
		}
	}
	return payload, nil
}
