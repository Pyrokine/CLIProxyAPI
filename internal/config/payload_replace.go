package config

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// PayloadReplaceRule edits existing strings after parameter overrides.
type PayloadReplaceRule struct {
	Models       []PayloadModelRule   `yaml:"models" json:"models"`
	Target       PayloadReplaceTarget `yaml:"target" json:"target"`
	Replacements []PayloadReplacement `yaml:"replacements" json:"replacements"`
}

// PayloadReplaceTarget selects JSON paths or one-based message positions for a role.
type PayloadReplaceTarget struct {
	Role      string   `yaml:"role,omitempty" json:"role,omitempty"`
	Positions []int    `yaml:"positions,omitempty" json:"positions,omitempty"`
	All       bool     `yaml:"all,omitempty" json:"all,omitempty"`
	Paths     []string `yaml:"paths,omitempty" json:"paths,omitempty"`
}

func (t *PayloadReplaceTarget) UnmarshalYAML(node *yaml.Node) error {
	type wireTarget PayloadReplaceTarget
	var value wireTarget
	if err := node.Decode(&value); err != nil || node.Kind != yaml.MappingNode {
		return fmt.Errorf(
			("payload replacement target must be a mapping with a string role, boolean all, integer positions, " +
				"or string paths"),
		)
	}
	for i := 0; i < len(node.Content); i += 2 {
		key, field := node.Content[i].Value, node.Content[i+1]
		switch key {
		case "paths", "positions":
			tag := "!!str"
			if key == "positions" {
				tag = "!!int"
			}
			if field.Kind != yaml.SequenceNode {
				return fmt.Errorf("payload replacement target.%s must be a sequence", key)
			}
			for _, item := range field.Content {
				if item.Kind != yaml.ScalarNode || item.Tag != tag {
					return fmt.Errorf("payload replacement target.%s has an invalid value type", key)
				}
			}
		}
	}
	*t = PayloadReplaceTarget(value)
	return nil
}

// PayloadReplacement is a literal string mapping or a pattern/replacement pair.
type PayloadReplacement map[string]string

func (r *PayloadReplacement) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("payload replacement must be a mapping")
	}
	for _, item := range node.Content {
		if item.Kind == yaml.AliasNode {
			item = item.Alias
		}
		if item == nil || item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
			return fmt.Errorf("payload replacement keys and values must be strings")
		}
	}
	var fields map[string]string
	if err := node.Decode(&fields); err != nil {
		return fmt.Errorf("payload replacement must use unique string keys")
	}
	*r = fields
	return nil
}

func (r *PayloadReplacement) UnmarshalJSON(data []byte) error {
	var fields map[string]*string
	if err := json.Unmarshal(data, &fields); err != nil {
		return fmt.Errorf("payload replacement must be a string mapping")
	}
	values := make(PayloadReplacement, len(fields))
	for key, value := range fields {
		if value == nil {
			return fmt.Errorf("payload replacement values must be strings")
		}
		values[key] = *value
	}
	*r = values
	return nil
}

func (r PayloadReplacement) Resolve() (source, replacement string, isRegex bool, err error) {
	if len(r) == 1 {
		for from, to := range r {
			if from != "" {
				return from, to, false, nil
			}
		}
	} else if len(r) == 2 {
		pattern, hasPattern := r["pattern"]
		value, hasValue := r["replacement"]
		if hasPattern && hasValue {
			return pattern, value, true, nil
		}
	}
	return "", "", false, fmt.Errorf("replacement must be a non-empty source mapping or use pattern and replacement")
}

// HasInvalidRegex checks a regex replacement without exposing its expression in an error.
func (r PayloadReplacement) HasInvalidRegex() bool {
	pattern, _, isRegex, err := r.Resolve()
	if err != nil || !isRegex {
		return false
	}
	if pattern == "" {
		return true
	}
	_, err = regexp.Compile(pattern)
	return err != nil
}

func (r PayloadReplaceRule) Validate() error {
	target := r.Target
	if target.Paths != nil {
		if len(target.Paths) == 0 || target.Role != "" || target.All || len(target.Positions) != 0 {
			return fmt.Errorf("target.paths requires non-empty paths without a role selector")
		}
		for _, path := range target.Paths {
			if strings.TrimSpace(path) == "" {
				return fmt.Errorf("target.paths must contain string paths that are not empty")
			}
		}
	} else {
		switch target.Role {
		case "system", "developer", "user":
		default:
			return fmt.Errorf("target.role must be system, developer, or user")
		}
		if target.All == (len(target.Positions) != 0) {
			return fmt.Errorf("choose target.all or target.positions")
		}
		for _, position := range target.Positions {
			if position < 1 {
				return fmt.Errorf("target.positions must use one-based indices")
			}
		}
	}
	if len(r.Replacements) == 0 {
		return fmt.Errorf("replacements must not be empty")
	}
	for i, replacement := range r.Replacements {
		if _, _, _, err := replacement.Resolve(); err != nil {
			return fmt.Errorf("replacements[%d]: %w", i, err)
		}
	}
	return nil
}

func (cfg *Config) validatePayloadReplace() error {
	for i, rule := range cfg.Payload.Replace {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("payload.replace[%d]: %w", i, err)
		}
	}
	return nil
}
