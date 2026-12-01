package pluginhost

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginstore"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

type capabilityRecord struct {
	id       string
	path     string
	version  string
	priority int
	meta     pluginapi.Metadata
	plugin   pluginapi.Plugin
}

type Snapshot struct {
	enabled bool
	records []capabilityRecord
}

// RegisteredPluginInfo describes a plugin that is active in the current runtime snapshot.
type RegisteredPluginInfo struct {
	ID            string
	Priority      int
	Metadata      pluginapi.Metadata
	SupportsOAuth bool
	OAuthProvider string
	AuthProviders []pluginapi.AuthProviderEntry
	Menus         []RegisteredPluginMenu
}

// RegisteredPluginMenu describes a plugin-owned resource menu entry.
type RegisteredPluginMenu struct {
	Path        string
	Menu        string
	Description string
}

func emptySnapshot() *Snapshot {
	return &Snapshot{}
}

func (h *Host) activeRecords() []capabilityRecord {
	return h.activeRecordsFromSnapshot(h.Snapshot())
}

func (h *Host) activeRecordsFromSnapshot(snap *Snapshot) []capabilityRecord {
	if snap == nil || len(snap.records) == 0 {
		return nil
	}
	out := make([]capabilityRecord, 0, len(snap.records))
	for _, record := range snap.records {
		if h.recordCurrent(record) {
			out = append(out, record)
		}
	}
	return out
}

// RegisteredPlugins returns a stable copy of plugin metadata in the current runtime snapshot.
func (h *Host) RegisteredPlugins() []RegisteredPluginInfo {
	records := h.activeRecords()
	if len(records) == 0 {
		return nil
	}
	menusByPlugin := h.registeredPluginMenus()
	out := make([]RegisteredPluginInfo, 0, len(records))
	for _, record := range records {
		var entries []pluginapi.AuthProviderEntry
		seen := make(map[string]bool)
		for _, provider := range recordAuthProviders(record) {
			for _, entry := range h.authProviderEntries(record, provider) {
				if seen[entry.Identifier] {
					continue
				}
				seen[entry.Identifier] = true
				entries = append(entries, entry)
			}
		}
		primary := ""
		if len(entries) > 0 {
			primary = entries[0].Identifier
		}
		meta := clonePluginMetadata(record.meta)
		for i := range meta.ConfigFields {
			field := &meta.ConfigFields[i]
			if field.Default == nil {
				continue
			}
			raw, err := json.Marshal(field.Default)
			if err != nil || util.IsSensitiveFieldName(field.Name) || !bytes.Equal(
				raw, util.MaskSensitivePayload(raw),
			) {
				field.Default = nil
			}
		}
		out = append(
			out, RegisteredPluginInfo{
				ID:            record.id,
				Priority:      record.priority,
				Metadata:      meta,
				SupportsOAuth: len(entries) != 0 || record.plugin.Capabilities.AuthProvider != nil,
				OAuthProvider: primary,
				AuthProviders: entries,
				Menus:         menusByPlugin[record.id],
			},
		)
	}
	return out
}

func (h *Host) PluginRegistered(id string) bool {
	id = pluginstore.CanonicalPluginID(id)
	if h == nil || id == "" {
		return false
	}
	for _, info := range h.RegisteredPlugins() {
		if info.ID == id {
			return true
		}
	}
	return false
}

func (h *Host) registeredPluginMenus() map[string][]RegisteredPluginMenu {
	out := make(map[string][]RegisteredPluginMenu)
	if h == nil {
		return out
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, record := range h.resourceRoutes {
		menu := strings.TrimSpace(record.route.Menu)
		if menu == "" {
			continue
		}
		out[record.pluginID] = append(
			out[record.pluginID], RegisteredPluginMenu{
				Path:        strings.TrimSpace(record.route.Path),
				Menu:        menu,
				Description: strings.TrimSpace(record.route.Description),
			},
		)
	}
	for pluginID := range out {
		sort.SliceStable(
			out[pluginID], func(i, j int) bool {
				return out[pluginID][i].Path < out[pluginID][j].Path
			},
		)
	}
	return out
}

func sortRecords(records []capabilityRecord) {
	sort.SliceStable(
		records, func(i, j int) bool {
			if records[i].priority == records[j].priority {
				return records[i].id < records[j].id
			}
			return records[i].priority > records[j].priority
		},
	)
}

func clonePluginMetadata(meta pluginapi.Metadata) pluginapi.Metadata {
	if len(meta.ConfigFields) == 0 {
		return meta
	}
	meta.ConfigFields = cloneConfigFields(meta.ConfigFields)
	return meta
}

func cloneConfigFields(fields []pluginapi.ConfigField) []pluginapi.ConfigField {
	if len(fields) == 0 {
		return nil
	}
	out := make([]pluginapi.ConfigField, len(fields))
	copy(out, fields)
	for index := range out {
		out[index].EnumValues = append([]string(nil), fields[index].EnumValues...)
		if fields[index].Default != nil {
			out[index].Default = cloneInterceptorMetadata(map[string]any{"value": fields[index].Default})["value"]
		}
	}
	return out
}
