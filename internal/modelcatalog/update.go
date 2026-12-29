package modelcatalog

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

type fieldChange struct {
	Current any `json:"current,omitempty"`
	Default any `json:"default,omitempty"`
}

type defaultUpdateChange struct {
	ID       string                 `json:"id"`
	Name     string                 `json:"name"`
	Type     string                 `json:"type"`
	Current  *Model                 `json:"current,omitempty"`
	Default  *Model                 `json:"default,omitempty"`
	Fields   map[string]fieldChange `json:"fields,omitempty"`
	Unpriced bool                   `json:"unpriced,omitempty"`
	Custom   bool                   `json:"custom,omitempty"`
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
type DefaultUpdatePreview struct {
	CurrentDefaultsVersion string                `json:"current_defaults_version"`
	LatestDefaultsVersion  string                `json:"latest_defaults_version"`
	Revision               string                `json:"revision"`
	Changes                []defaultUpdateChange `json:"changes"`
	Selective              bool                  `json:"selective"`
}

type ApplyDecision struct {
	Name   string `json:"name"`
	Action string `json:"action"`
}

type ApplyResult struct {
	Status     string `json:"status"`
	BackupPath string `json:"backup_path,omitempty"`
	Applied    int    `json:"applied"`
}

func PreviewDefaultUpdate(configPath string, cfg ...*config.Config) (DefaultUpdatePreview, error) {
	var snapshot *config.Config
	if len(cfg) > 0 {
		snapshot = cfg[0]
	}
	current, err := LoadOrInit(configPath, snapshot)
	if err != nil {
		return DefaultUpdatePreview{}, err
	}
	defaults := DefaultFile()
	revision, err := defaultUpdateRevision(current, defaults)
	if err != nil {
		return DefaultUpdatePreview{}, err
	}
	return DefaultUpdatePreview{
		CurrentDefaultsVersion: current.DefaultsVersion,
		LatestDefaultsVersion:  defaults.DefaultsVersion,
		Revision:               revision,
		Changes:                diffDefaults(current, defaults),
		Selective:              true,
	}, nil
}

// ReadForPricingPreview skips recovery, initialization and schema rewrites.
func ReadForPricingPreview(configPath string) (File, error) {
	storeMu.RLock()
	defer storeMu.RUnlock()
	doc, _, err := readCurrentDocumentUnlocked(Path(configPath))
	return doc, err
}

func DefaultUpdateRevision(current File) (string, error) {
	// Match the serialized catalog even when a mutation appended a model out of sort order.
	current.Sanitize()
	return defaultUpdateRevision(current, DefaultFile())
}

func defaultUpdateRevision(current, defaults File) (string, error) {
	data, err := json.Marshal(
		struct {
			Catalog  File
			Baseline File
		}{current, defaults},
	)
	if err != nil {
		return "", fmt.Errorf("encode model catalog revision: %w", err)
	}
	return fmt.Sprintf(`"%x"`, sha256.Sum256(data)), nil
}

func applyDefaultUpdate(configPath string, decisions []ApplyDecision) (ApplyResult, error) {
	applied := 0
	_, backupPath, err := update(
		configPath,
		nil,
		updateOptions{Backup: true},
		func(doc *File) error {
			var errApply error
			applied, errApply = ApplyDefaultDecisions(doc, decisions)
			return errApply
		},
	)
	if err != nil {
		return ApplyResult{}, err
	}
	return ApplyResult{Status: "ok", BackupPath: backupPath, Applied: applied}, nil
}

func ApplyDefaultDecisions(current *File, decisions []ApplyDecision) (int, error) {
	if current == nil {
		return 0, fmt.Errorf("model catalog is nil")
	}
	defaults := DefaultFile()
	applied := 0
	for _, decision := range decisions {
		name := normalizeModelName(decision.Name)
		if name == "" {
			continue
		}
		action := strings.ToLower(strings.TrimSpace(decision.Action))
		defaultModel, hasDefaultModel := defaults.Find(name)
		defaultPrice, hasDefaultPrice := defaults.Price(name)
		switch action {
		case "use_price":
			if !hasDefaultPrice {
				return 0, fmt.Errorf("no default price for %q", name)
			}
			current.SetPrice(name, defaultPrice)
			applied++
		case "remove_definition":
			existing, ok := current.Find(name)
			if hasDefaultModel || !ok || existing.UserCreated {
				return 0, fmt.Errorf("no retired definition for %q", name)
			}
			price, priced := current.Price(name)
			current.RemoveModel(name, defaults)
			if priced {
				current.SetPrice(name, price)
			}
			applied++
		case "use_definition", "use_default", "restore", "adopt":
			if action == "use_definition" && !hasDefaultModel {
				return 0, fmt.Errorf("no default definition for %q", name)
			}
			if !hasDefaultModel && !hasDefaultPrice {
				changed := current.RemoveModel(name, defaults)
				changed = current.DeletePrice(name) || changed
				if changed {
					applied++
				}
				continue
			}
			if hasDefaultModel {
				if existing, ok := current.Find(name); ok {
					enabled, speed := existing.Enabled, existing.Speed
					*existing = *defaultModel
					existing.Enabled = enabled
					existing.Speed = speed
				} else {
					current.Models = append(current.Models, *defaultModel)
				}
				current.RemovedDefaultModels = removeString(current.RemovedDefaultModels, name)
			}
			if action != "use_definition" {
				if hasDefaultPrice {
					current.SetPrice(name, defaultPrice)
				} else {
					current.DeletePrice(name)
				}
			}
			applied++
		case "remove_default":
			changed := current.RemoveModel(name, defaults)
			if hasDefaultPrice {
				current.SetPrice(name, defaultPrice)
			} else {
				changed = current.DeletePrice(name) || changed
			}
			if changed {
				applied++
			}
		case "keep_current", "skip", "":
			continue
		default:
			return 0, fmt.Errorf("unknown default update action %q", decision.Action)
		}
	}
	current.DefaultsVersion = defaults.DefaultsVersion
	current.Sanitize()
	return applied, nil
}

func diffDefaults(current, defaults File) []defaultUpdateChange {
	changes := make([]defaultUpdateChange, 0)
	priceChangesHandled := make(map[string]struct{})
	removed := make(map[string]struct{}, len(current.RemovedDefaultModels))
	for _, name := range current.RemovedDefaultModels {
		removed[modelKey(name)] = struct{}{}
	}
	for _, defaultModel := range defaults.Models {
		name := defaultModel.Name
		key := modelKey(name)
		currentModel, exists := current.Find(name)
		if _, wasRemoved := removed[key]; wasRemoved || !exists {
			id, changeType := "new:"+key, "new_default"
			if wasRemoved {
				id, changeType = "restore:"+key, "restore_removed_default"
			}
			if exists {
				defaultModel.Enabled, defaultModel.Speed = currentModel.Enabled, currentModel.Speed
			}
			fields := make(map[string]fieldChange)
			appendPriceFieldChange(fields, current, defaults, name)
			changes = append(
				changes, defaultUpdateChange{
					ID: id, Name: name, Type: changeType, Current: currentModel, Default: &defaultModel, Fields: fields,
				},
			)
			continue
		}
		fields := changedDefaultFields(*currentModel, defaultModel)
		if currentModel.UserCreated {
			// User-created definitions stay independent even when a new default shares their name.
			clear(fields)
		}
		appendPriceFieldChange(fields, current, defaults, name)
		if len(fields) > 0 {
			currentCopy := *currentModel
			defaultCopy := defaultModel
			changes = append(
				changes, defaultUpdateChange{
					ID:      "changed:" + key,
					Name:    name,
					Type:    "changed_default",
					Current: &currentCopy,
					Default: &defaultCopy,
					Fields:  fields,
				},
			)
		}
	}
	for _, currentModel := range current.Models {
		if currentModel.UserCreated {
			continue
		}
		if _, ok := defaults.Find(currentModel.Name); ok {
			continue
		}
		currentCopy := currentModel
		fields := make(map[string]fieldChange)
		appendPriceFieldChange(fields, current, defaults, currentModel.Name)
		priceChangesHandled[modelKey(currentModel.Name)] = struct{}{}
		changes = append(
			changes, defaultUpdateChange{
				ID:      "removed:" + modelKey(currentModel.Name),
				Name:    currentModel.Name,
				Type:    "default_removed_upstream",
				Current: &currentCopy,
				Fields:  fields,
			},
		)
	}

	priceOnlyNames := make([]string, 0, len(defaults.Prices))
	for name := range defaults.Prices {
		if _, ok := defaults.Find(name); !ok {
			priceOnlyNames = append(priceOnlyNames, name)
		}
	}
	sort.Slice(
		priceOnlyNames, func(i, j int) bool {
			return strings.ToLower(priceOnlyNames[i]) < strings.ToLower(priceOnlyNames[j])
		},
	)
	for _, name := range priceOnlyNames {
		if _, handled := priceChangesHandled[modelKey(name)]; handled {
			continue
		}
		fields := make(map[string]fieldChange)
		appendPriceFieldChange(fields, current, defaults, name)
		if len(fields) == 0 {
			continue
		}
		changeType := "changed_default"
		if _, ok := current.Price(name); !ok {
			changeType = "new_default"
		}
		changes = append(
			changes, defaultUpdateChange{
				ID:     "price:" + modelKey(name),
				Name:   name,
				Type:   changeType,
				Fields: fields,
			},
		)
	}
	for i := range changes {
		change := &changes[i]
		price, priced := current.Price(change.Name)
		change.Unpriced = !priced || price.EffectiveStatus() == PriceStatusUnpriced
		model, present := current.Find(change.Name)
		change.Custom = present && model.UserCreated
		for field, values := range change.Fields {
			if field != "price" || values.Current != nil {
				change.Custom = true
				break
			}
		}
	}
	return changes
}

func changedDefaultFields(current, defaults Model) map[string]fieldChange {
	fields := make(map[string]fieldChange)
	compare := func(name string, currentValue, defaultValue any) {
		if !reflect.DeepEqual(currentValue, defaultValue) {
			fields[name] = fieldChange{Current: currentValue, Default: defaultValue}
		}
	}
	compare("provider", current.Provider, defaults.Provider)
	compare("channel", current.Channel, defaults.Channel)
	compare("group", current.Group, defaults.Group)
	compare("display_name", current.DisplayName, defaults.DisplayName)
	compare("aliases", current.Aliases, defaults.Aliases)
	return fields
}

func appendPriceFieldChange(fields map[string]fieldChange, current, defaults File, name string) {
	currentPrice, hasCurrent := current.Price(name)
	defaultPrice, hasDefault := defaults.Price(name)
	if hasCurrent == hasDefault && (!hasCurrent || currentPrice.Equal(defaultPrice)) {
		return
	}
	var currentValue, defaultValue any
	if hasCurrent {
		currentValue = currentPrice
	}
	if hasDefault {
		defaultValue = defaultPrice
	}
	fields["price"] = fieldChange{Current: currentValue, Default: defaultValue}
}

func removeString(values []string, name string) []string {
	key := modelKey(name)
	out := values[:0]
	for _, value := range values {
		if modelKey(value) == key {
			continue
		}
		out = append(out, value)
	}
	return uniqueStrings(out)
}
