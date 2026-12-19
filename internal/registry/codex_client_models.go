package registry

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	log "github.com/sirupsen/logrus"
)

//go:embed models/codex_client_models.source.json
var embeddedCodexClientModelsSource []byte

var embeddedCodexClientModelsJSON, embeddedCodexClientModelsErr = DecodeCatalogSource(embeddedCodexClientModelsSource)

const CodexClientDefaultTemplateSlug = "gpt-5.5"

// EmbeddedCodexClientDefaultTemplate returns a private template for custom client entries.
func EmbeddedCodexClientDefaultTemplate() map[string]any {
	if embeddedCodexClientModelsErr != nil {
		return nil
	}
	var payload codexClientModelsPayload
	if err := json.Unmarshal(embeddedCodexClientModelsJSON, &payload); err != nil {
		log.Errorf("read the built-in Codex client template: %v", err)
		return nil
	}
	for _, model := range payload.Models {
		if model["slug"] == CodexClientDefaultTemplateSlug {
			return model
		}
	}
	log.Error("built-in Codex client default template is missing")
	return nil
}

type codexClientModelsPayload struct {
	Models []map[string]any `json:"models"`
}

func init() {
	err := embeddedCodexClientModelsErr
	if err == nil {
		_, err = loadCodexClientModelsFromBytes(embeddedCodexClientModelsJSON, "embed")
	}
	if err != nil {
		log.Warnf(
			"registry: built-in Codex client catalog is unavailable until a valid refresh: %v",
			err,
		)
	}
}

// GetCodexClientModelsJSON returns the current Codex client model catalog.
func GetCodexClientModelsJSON() []byte {
	data, _ := GetCodexClientModelsSnapshot()
	return data
}

// GetCodexClientModelsSnapshot returns a consistent catalog copy and revision.
// The revision changes only when validated catalog content changes.
func GetCodexClientModelsSnapshot() ([]byte, uint64) {
	store := modelsCatalogStore
	store.mu.RLock()
	defer store.mu.RUnlock()
	return bytes.Clone(store.codexData), store.codexRevision
}

// GetCodexClientModelsRevision returns the current validated catalog revision.
func GetCodexClientModelsRevision() uint64 {
	store := modelsCatalogStore
	store.mu.RLock()
	defer store.mu.RUnlock()
	return store.codexRevision
}

// The returned flag indicates a change to routable plans, not a template-only revision.
func loadCodexClientModelsFromBytes(data []byte, source string) (bool, error) {
	updates, err := validateCodexClientModelsJSON(data)
	if err != nil {
		return false, fmt.Errorf("%s: %w", source, err)
	}

	store := modelsCatalogStore
	store.mu.Lock()
	defer store.mu.Unlock()
	if bytes.Equal(store.codexData, data) {
		return false, nil
	}
	store.codexData = bytes.Clone(data)
	store.codexRevision++
	store.effortUpdates = updates
	if _, hasDefault := updates[CodexClientDefaultTemplateSlug]; !hasDefault {
		log.Info("Codex client catalog uses the built-in template for custom model entries")
	}
	if store.data == nil {
		return false, nil
	}
	next := *store.data
	if !next.applyCodexEffortUpdates(updates) {
		return false, nil
	}
	store.data = &next
	return true, nil
}

// Readers retain prior snapshots after releasing the lock. Copy only changed plans and models.
func (catalog *staticModelsJSON) applyCodexEffortUpdates(updates map[string]bool) bool {
	changed := false
	for _, plan := range []*[]*ModelInfo{
		&catalog.CodexFree, &catalog.CodexTeam, &catalog.CodexPlus, &catalog.CodexPro,
	} {
		var next []*ModelInfo
		for i, model := range *plan {
			if model == nil {
				continue
			}
			enabled := updates[strings.TrimSpace(model.ID)]
			if model.SupportConfigurationUpdate == enabled {
				continue
			}
			if next == nil {
				next = slices.Clone(*plan)
			}
			entry := *model
			entry.SupportConfigurationUpdate = enabled
			next[i] = &entry
		}
		if next != nil {
			*plan = next
			changed = true
		}
	}
	return changed
}

// ValidateCodexClientModelsJSON validates the fields required to serve a
// complete Codex client model catalog.
func ValidateCodexClientModelsJSON(data []byte) error {
	_, err := validateCodexClientModelsJSON(data)
	return err
}

func validateCodexClientModelsJSON(data []byte) (map[string]bool, error) {
	var payload codexClientModelsPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("decode Codex client model catalog: %w", err)
	}
	if len(payload.Models) == 0 {
		return nil, fmt.Errorf("codex client model catalog has no models")
	}

	updates := make(map[string]bool, len(payload.Models))
	for i, model := range payload.Models {
		slug, err := requiredCodexClientModelString(model, "slug")
		if err != nil {
			return nil, fmt.Errorf("codex client model catalog models[%d]: %w", i, err)
		}
		if _, exists := updates[slug]; exists {
			return nil, fmt.Errorf("codex client model catalog contains duplicate slug %q", slug)
		}
		if err = validateCodexClientModel(model); err != nil {
			return nil, fmt.Errorf("codex client model catalog model %q: %w", slug, err)
		}
		const field = "supports_reasoning_effort_updates"
		raw, present := model[field]
		enabled, valid := raw.(bool)
		if present && !valid {
			return nil, fmt.Errorf("codex client model catalog model %q: field %q must be a boolean", slug, field)
		}
		updates[slug] = enabled
	}
	return updates, nil
}

func validateCodexClientModel(model map[string]any) error {
	for _, field := range []string{
		"display_name",
		"description",
		"base_instructions",
		"minimal_client_version",
		"visibility",
		"default_reasoning_level",
	} {
		if _, err := requiredCodexClientModelString(model, field); err != nil {
			return err
		}
	}

	contextWindow, err := requiredCodexClientModelInteger(model, "context_window", true)
	if err != nil {
		return err
	}
	maxContextWindow, err := requiredCodexClientModelInteger(model, "max_context_window", true)
	if err != nil {
		return err
	}
	if contextWindow > maxContextWindow {
		return fmt.Errorf("context_window %d exceeds max_context_window %d", contextWindow, maxContextWindow)
	}
	if _, err = requiredCodexClientModelInteger(model, "priority", false); err != nil {
		return err
	}

	levels, ok := model["supported_reasoning_levels"].([]any)
	if !ok || len(levels) == 0 {
		return fmt.Errorf("field %q must be a non-empty array", "supported_reasoning_levels")
	}
	seenLevels := make(map[string]struct{}, len(levels))
	for i, rawLevel := range levels {
		level, ok := rawLevel.(map[string]any)
		if !ok {
			return fmt.Errorf("field %q entry %d must be an object", "supported_reasoning_levels", i)
		}
		effort, errEffort := requiredCodexClientModelString(level, "effort")
		if errEffort != nil {
			return fmt.Errorf("field %q entry %d: %w", "supported_reasoning_levels", i, errEffort)
		}
		if _, exists := seenLevels[effort]; exists {
			return fmt.Errorf("field %q contains duplicate effort %q", "supported_reasoning_levels", effort)
		}
		seenLevels[effort] = struct{}{}
	}
	defaultLevel, _ := requiredCodexClientModelString(model, "default_reasoning_level")
	if _, ok = seenLevels[defaultLevel]; !ok {
		return fmt.Errorf("default_reasoning_level %q is not listed in supported_reasoning_levels", defaultLevel)
	}
	return nil
}

func requiredCodexClientModelString(model map[string]any, field string) (string, error) {
	value, ok := model[field].(string)
	value = strings.TrimSpace(value)
	if !ok || value == "" {
		return "", fmt.Errorf("field %q must be a non-empty string", field)
	}
	return value, nil
}

func requiredCodexClientModelInteger(model map[string]any, field string, positive bool) (int64, error) {
	value, ok := model[field].(float64)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) || math.Trunc(value) != value || value >= 1<<63 {
		return 0, fmt.Errorf("field %q must be an integer", field)
	}
	if positive && value <= 0 {
		return 0, fmt.Errorf("field %q must be positive", field)
	}
	if !positive && value < 0 {
		return 0, fmt.Errorf("field %q must not be negative", field)
	}
	return int64(value), nil
}
