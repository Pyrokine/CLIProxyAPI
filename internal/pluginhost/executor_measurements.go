package pluginhost

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

// Callbacks may finish before ExecuteStream returns its initial values.
type executorMeasurements struct {
	mu       sync.Mutex
	pluginID string
	items    []pluginapi.UsageMeasurement
	final    bool
}

type executorMeasurementsKey struct{}

func measurementsFromContext(ctx context.Context) *executorMeasurements {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(executorMeasurementsKey{}).(*executorMeasurements)
	return m
}

func (m *executorMeasurements) observe(items []pluginapi.UsageMeasurement, initial bool) bool {
	if len(items) == 0 {
		return true
	}
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.final {
		return false
	}
	if !validPluginID(m.pluginID) {
		return true
	}
	prefix := m.pluginID + ":"
	previous := len(m.items)
	for _, item := range items {
		if item.Value == nil || math.IsNaN(*item.Value) || math.IsInf(*item.Value, 0) {
			continue
		}
		metric := strings.TrimPrefix(strings.TrimSpace(item.Name), prefix)
		item.Unit = strings.TrimSpace(item.Unit)
		if metric == "" || len(metric) > 128 || strings.Contains(metric, ":") ||
			strings.Trim(metric, ".") != metric || strings.Contains(metric, "..") ||
			!utf8.ValidString(metric) || strings.ContainsFunc(metric, unicode.IsSpace) ||
			strings.ContainsFunc(metric, unicode.IsControl) || len(item.Unit) > 64 ||
			!utf8.ValidString(item.Unit) || strings.ContainsFunc(item.Unit, unicode.IsControl) {
			continue
		}
		item.Name = prefix + metric
		i := slices.IndexFunc(m.items, func(old pluginapi.UsageMeasurement) bool { return old.Name == item.Name })
		if i < 0 {
			if len(m.items) >= 32 {
				continue
			}
			i = len(m.items)
			m.items = append(m.items, pluginapi.UsageMeasurement{})
		} else if initial && i < previous {
			continue
		}
		item.Value = new(*item.Value)
		m.items[i] = item
	}
	return true
}

func (m *executorMeasurements) finish() *[]pluginapi.UsageMeasurement {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.final = true
	if len(m.items) == 0 {
		return nil
	}
	return &m.items
}
