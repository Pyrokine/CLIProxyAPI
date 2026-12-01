package helps

import (
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// SetStringIfDifferent updates path only when its value is not already the
// canonical JSON string. Values with another JSON type are still normalized.
func SetStringIfDifferent(payload []byte, path, value string) []byte {
	current := util.GetGJSONBytesNoCopy(payload, path)
	if current.Type == gjson.String && current.String() == value {
		return payload
	}
	updated, errSet := sjson.SetBytes(payload, path, value)
	if errSet != nil {
		return payload
	}
	return updated
}

// SetBoolIfDifferent updates path only when its value is not already the
// canonical JSON boolean. Values with another JSON type are still normalized.
func SetBoolIfDifferent(payload []byte, path string, value bool) []byte {
	current := util.GetGJSONBytesNoCopy(payload, path)
	if value && current.Type == gjson.True || !value && current.Type == gjson.False {
		return payload
	}
	updated, errSet := sjson.SetBytes(payload, path, value)
	if errSet != nil {
		return payload
	}
	return updated
}

// RewriteRawJSONArray replaces selected elements while preserving all untouched bytes.
func RewriteRawJSONArray(array gjson.Result, rewrite func(gjson.Result) ([]byte, bool)) ([]byte, bool) {
	if !array.IsArray() {
		return nil, false
	}
	var updated []byte
	offset := 0
	array.ForEach(
		func(_, item gjson.Result) bool {
			replacement, changed := rewrite(item)
			if !changed {
				return true
			}
			if updated == nil {
				updated = make([]byte, 0, len(array.Raw))
			}
			start := item.Index - array.Index
			updated = append(updated, array.Raw[offset:start]...)
			updated = append(updated, replacement...)
			offset = start + len(item.Raw)
			return true
		},
	)
	if updated == nil {
		return nil, false
	}
	return append(updated, array.Raw[offset:]...), true
}

// JoinRawJSONArray joins validated raw JSON array items without re-encoding them.
func JoinRawJSONArray(items [][]byte) []byte {
	size := len(items) + 1
	for _, item := range items {
		size += len(item)
	}
	out := make([]byte, 0, size)
	out = append(out, '[')
	for index, item := range items {
		if index > 0 {
			out = append(out, ',')
		}
		out = append(out, item...)
	}
	return append(out, ']')
}

// JoinRawJSONStrings joins raw JSON array items held as strings.
func JoinRawJSONStrings(items []string) []byte {
	size := len(items) + 1
	for _, item := range items {
		size += len(item)
	}
	out := make([]byte, 0, size)
	out = append(out, '[')
	for index, item := range items {
		if index > 0 {
			out = append(out, ',')
		}
		out = append(out, item...)
	}
	return append(out, ']')
}
