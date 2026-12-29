package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/home"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func replayClientError(client home.KVClient) error {
	if client == nil {
		return fmt.Errorf("home kv store unavailable: %w", home.ErrNotConnected)
	}
	if !client.Enabled() {
		return fmt.Errorf("home kv store unavailable: %w", home.ErrDisabled)
	}
	if !client.HeartbeatOK() {
		return fmt.Errorf("home kv store unavailable: %w", home.ErrNotConnected)
	}
	return nil
}

func currentReplayClient[T any]() (T, bool, error) {
	var zero T
	client := home.Current()
	if client == nil {
		return zero, false, nil
	}
	if err := replayClientError(client); err != nil {
		return zero, true, err
	}
	providerClient, ok := any(client).(T)
	if !ok {
		return zero, true, home.ErrCompareAndSwapUnsupported
	}
	return providerClient, true, nil
}

func replayRuntime[T any](
	ctx context.Context, current func() (T, bool, error), unsupported error,
) (client T, homeMode bool, scopeID string, err error) {
	if scope, ok := home.ClientScopeFromContext(ctx); ok {
		scopeID = strings.TrimSpace(scope.ID)
		if !scope.Enabled {
			return client, false, scopeID, nil
		}
		if err = replayClientError(scope.Client); err != nil {
			return client, true, scopeID, err
		}
		client, ok = scope.Client.(T)
		if !ok {
			return client, true, scopeID, unsupported
		}
		return client, true, scopeID, nil
	}

	client, homeMode, err = current()
	if scoped, ok := any(client).(interface{ RuntimeScopeID() string }); ok {
		scopeID = strings.TrimSpace(scoped.RuntimeScopeID())
	}
	return client, homeMode, scopeID, err
}

type replayCandidate struct {
	key       string
	timestamp time.Time
}

func oldestReplayEntries[T any](entries map[string]T, count int, timestamp func(T) time.Time) []replayCandidate {
	if count <= 0 || len(entries) == 0 {
		return nil
	}
	candidates := make([]replayCandidate, 0, len(entries))
	for key, entry := range entries {
		candidates = append(candidates, replayCandidate{key: key, timestamp: timestamp(entry)})
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].timestamp.Before(candidates[j].timestamp)
	})
	return candidates[:min(count, len(candidates))]
}

type reasoningReplayEntry struct {
	Items     [][]byte
	Timestamp time.Time
}

func readReasoningReplayLocked(
	entries map[string]reasoningReplayEntry, key string, now time.Time, ttl time.Duration,
) ([][]byte, bool) {
	entry, ok := entries[key]
	if !ok {
		return nil, false
	}
	if now.Sub(entry.Timestamp) > ttl {
		delete(entries, key)
		return nil, false
	}
	entry.Timestamp = now
	entries[key] = entry
	return cloneReplayItems(entry.Items), true
}

func cloneReplayItems(items [][]byte) [][]byte {
	cloned := make([][]byte, len(items))
	for i, item := range items {
		cloned[i] = append([]byte(nil), item...)
	}
	return cloned
}

func normalizeReplayFunctionCall(item gjson.Result, namespace string) ([]byte, bool) {
	callID := strings.TrimSpace(item.Get("call_id").String())
	name := strings.TrimSpace(item.Get("name").String())
	arguments := item.Get("arguments")
	if callID == "" || name == "" || arguments.Type != gjson.String {
		return nil, false
	}
	normalized := []byte(`{"type":"function_call"}`)
	normalized, _ = sjson.SetBytes(normalized, "call_id", callID)
	normalized, _ = sjson.SetBytes(normalized, "name", name)
	if namespace != "" {
		normalized, _ = sjson.SetBytes(normalized, "namespace", namespace)
	}
	normalized, _ = sjson.SetBytes(normalized, "arguments", arguments.String())
	return normalized, true
}

func decodeThinkingReplayValue(raw []byte, maxBytes int, value any) bool {
	return len(raw) > 0 && len(raw) <= maxBytes && gjson.ValidBytes(raw) && json.Unmarshal(raw, value) == nil
}

func validThinkingReplayBlocks(content []byte, maxBytes, maxBlocks int) bool {
	if len(content) == 0 || len(content) > maxBytes || !gjson.ValidBytes(content) {
		return false
	}
	root := gjson.ParseBytes(content)
	if !root.IsArray() {
		return false
	}
	blocks := root.Array()
	if len(blocks) == 0 || len(blocks) > maxBlocks {
		return false
	}
	for _, block := range blocks {
		if !block.IsObject() || block.Get("type").Type != gjson.String ||
			strings.TrimSpace(block.Get("type").String()) == "" {
			return false
		}
	}
	return true
}

func (snapshot KimiThinkingReplaySnapshot) compareAndSwap(
	ctx context.Context, client kimiThinkingReplayKVClient, key string, value []byte, ttl time.Duration,
) (bool, error) {
	return client.KVCompareAndSwap(ctx, key, snapshot.raw, snapshot.found, value, ttl)
}

func refreshThinkingReplayTTL(
	ctx context.Context, client kimiThinkingReplayKVClient, key string, ttl time.Duration, provider string,
) error {
	refreshed, err := client.KVExpire(ctx, key, ttl)
	if err != nil {
		return err
	}
	if !refreshed {
		return fmt.Errorf("%s thinking replay state expired during read", provider)
	}
	return nil
}
