package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// CodexWebSearchResultCacheConfig 控制 Codex Responses 转 Claude 时的进程内搜索回放
type CodexWebSearchResultCacheConfig struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	TTL     string `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	Limit   int    `yaml:"limit,omitempty" json:"limit,omitempty"`
}

func (c CodexWebSearchResultCacheConfig) Bounds() (time.Duration, int, error) {
	const maxTTL = 24 * time.Hour
	const maxEntries = 1024
	limit := c.Limit
	if limit == 0 {
		limit = maxEntries
	}
	if limit < 1 || limit > maxEntries {
		return 0, 0, fmt.Errorf("client.codex.web-search-result-cache.limit must be between 0 and %d", maxEntries)
	}
	value := strings.TrimSpace(c.TTL)
	if value == "" || value == "0" {
		return maxTTL, limit, nil
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds < 0 || seconds > int64(maxTTL/time.Second) {
			return 0, 0, fmt.Errorf("client.codex.web-search-result-cache.ttl must be between 0 and 24h")
		}
		if seconds == 0 {
			return maxTTL, limit, nil
		}
		return time.Duration(seconds) * time.Second, limit, nil
	}
	ttl, err := time.ParseDuration(value)
	if err != nil || ttl < 0 || ttl > maxTTL {
		return 0, 0, fmt.Errorf(
			"client.codex.web-search-result-cache.ttl must be a duration or integer seconds between 0 and 24h",
		)
	}
	if ttl == 0 {
		ttl = maxTTL
	}
	return ttl, limit, nil
}

func (c *CodexWebSearchResultCacheConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("client.codex.web-search-result-cache must be a mapping")
	}
	var next CodexWebSearchResultCacheConfig
	seen := make(map[string]bool, 3)
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		if seen[key] {
			return fmt.Errorf("client.codex.web-search-result-cache: duplicate field %q", key)
		}
		seen[key] = true
		isNull := value.Tag == "!!null"
		switch key {
		case "enabled":
			if isNull {
				continue
			}
			if value.Tag != "!!bool" {
				return fmt.Errorf("client.codex.web-search-result-cache.enabled must be a boolean")
			}
			if err := value.Decode(&next.Enabled); err != nil {
				return err
			}
		case "ttl":
			if isNull {
				continue
			}
			if value.Tag != "!!str" && value.Tag != "!!int" {
				return fmt.Errorf("client.codex.web-search-result-cache.ttl must be a duration or integer seconds")
			}
			next.TTL = value.Value
		case "limit":
			if isNull {
				continue
			}
			if value.Tag != "!!int" {
				return fmt.Errorf("client.codex.web-search-result-cache.limit must be an integer")
			}
			if err := value.Decode(&next.Limit); err != nil {
				return err
			}
		default:
			return fmt.Errorf("client.codex.web-search-result-cache: unknown field %q", key)
		}
	}
	if _, _, err := next.Bounds(); err != nil {
		return err
	}
	*c = next
	return nil
}

func (c *CodexWebSearchResultCacheConfig) UnmarshalJSON(data []byte) error {
	var raw struct {
		Enabled bool            `json:"enabled"`
		TTL     json.RawMessage `json:"ttl"`
		Limit   int             `json:"limit"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return err
	}
	next := CodexWebSearchResultCacheConfig{Enabled: raw.Enabled, Limit: raw.Limit}
	if len(raw.TTL) > 0 && !bytes.Equal(raw.TTL, []byte("null")) {
		if raw.TTL[0] == '"' {
			if err := json.Unmarshal(raw.TTL, &next.TTL); err != nil {
				return err
			}
		} else {
			var seconds int64
			if err := json.Unmarshal(raw.TTL, &seconds); err != nil {
				return fmt.Errorf("client.codex.web-search-result-cache.ttl must be a duration or integer seconds")
			}
			next.TTL = strconv.FormatInt(seconds, 10)
		}
	}
	if _, _, err := next.Bounds(); err != nil {
		return err
	}
	*c = next
	return nil
}
