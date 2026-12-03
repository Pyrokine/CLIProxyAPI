package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// Model carries only the account-level fields consumed when building a route.
type Model struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	DefaultEffort string   `json:"default_reasoning_effort"`
	Endpoints     []string `json:"supported_endpoints"`
	Picker        *bool    `json:"model_picker_enabled"`
	Policy        struct {
		State string `json:"state"`
	} `json:"policy"`
	Capabilities struct {
		Type     string `json:"type"`
		Supports struct {
			Tools     *bool           `json:"tool_calls"`
			Vision    *bool           `json:"vision"`
			Thinking  *bool           `json:"thinking"`
			Adaptive  json.RawMessage `json:"adaptive_thinking"`
			Effort    json.RawMessage `json:"reasoning_effort"`
			MinBudget int             `json:"min_thinking_budget"`
			MaxBudget int             `json:"max_thinking_budget"`
		} `json:"supports"`
		Limits struct {
			Context      int `json:"max_context_window_tokens"`
			Input        int `json:"max_prompt_tokens"`
			Output       int `json:"max_output_tokens"`
			NonStreaming int `json:"max_non_streaming_output_tokens"`
		} `json:"limits"`
	} `json:"capabilities"`
}

// FetchModels returns the raw model directory from the credential's trusted inference origin.
func FetchModels(ctx context.Context, client *http.Client, base, accessToken string) (json.RawMessage, error) {
	if !TrustedAPI(base) {
		return nil, errors.New("copilot: untrusted model discovery origin")
	}
	var raw json.RawMessage
	if err := getJSON(ctx, client, strings.TrimSuffix(base, "/")+"/models", accessToken, &raw); err != nil {
		return nil, err
	}
	if !gjson.GetBytes(raw, "data").IsArray() {
		return nil, errors.New("the Copilot response does not contain a model directory")
	}
	return raw, nil
}

func FetchCatalog(ctx context.Context, client *http.Client, base, accessToken string) ([]Model, error) {
	raw, err := FetchModels(ctx, client, base, accessToken)
	if err != nil {
		return nil, err
	}
	var wire struct {
		Models []Model `json:"data"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.Models == nil {
		return nil, errors.New("copilot: invalid model directory")
	}
	return wire.Models, nil
}
