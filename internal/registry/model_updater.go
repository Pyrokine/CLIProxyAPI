package registry

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	modelsFetchTimeout           = 30 * time.Second
	defaultModelsRefreshInterval = 3 * time.Hour
)

var configuredRefreshInterval = defaultModelsRefreshInterval

func modelRefreshInterval(refreshHours int) (time.Duration, bool) {
	if refreshHours <= 0 {
		return 0, false
	}
	return time.Duration(refreshHours) * time.Hour, true
}

var modelsURLs = []string{
	"https://raw.githubusercontent.com/router-for-me/models/refs/heads/main/models.json",
	"https://models.router-for.me/models.json",
}

//go:embed models/models.source.json
var embeddedModelsSource []byte

var embeddedModelsJSON, embeddedModelsErr = DecodeCatalogSource(embeddedModelsSource)

// staticModelsJSON mirrors the top-level structure of models.json.
type staticModelsJSON struct {
	Claude      []*ModelInfo            `json:"claude"`
	Gemini      []*ModelInfo            `json:"gemini"`
	Vertex      []*ModelInfo            `json:"vertex"`
	GeminiCLI   []*ModelInfo            `json:"gemini-cli"`
	GoogleUltra []*ModelInfo            `json:"google-ultra"`
	AIStudio    []*ModelInfo            `json:"aistudio"`
	CodexFree   []*ModelInfo            `json:"codex-free"`
	CodexTeam   []*ModelInfo            `json:"codex-team"`
	CodexPlus   []*ModelInfo            `json:"codex-plus"`
	CodexPro    []*ModelInfo            `json:"codex-pro"`
	Qwen        []*ModelInfo            `json:"qwen"`
	IFlow       []*ModelInfo            `json:"iflow"`
	Kimi        []*ModelInfo            `json:"kimi"`
	Antigravity []*ModelInfo            `json:"antigravity"`
	XAI         []*ModelInfo            `json:"xai"`
	Devin       []*ModelInfo            `json:"devin"`
	Meta        []*ModelInfo            `json:"meta"`
	Legacy      map[string][]*ModelInfo `json:"legacy,omitempty"`
}

// Both refresh paths publish plan capabilities and the client manifest under this lock.
type modelStore struct {
	mu            sync.RWMutex
	data          *staticModelsJSON
	codexData     []byte
	codexRevision uint64
	effortUpdates map[string]bool
}

var modelsCatalogStore = &modelStore{}

// CatalogMeta describes the current state of the model catalog so the management UI
// can show where the data came from and when the next refresh is due.
type CatalogMeta struct {
	LastRefreshAt time.Time `json:"last_refresh_at"`
	NextRefreshAt time.Time `json:"next_refresh_at"`
	IntervalHours int       `json:"interval_hours"`
	Source        string    `json:"source"`
	LastError     string    `json:"last_error,omitempty"`
	Sources       []string  `json:"sources"`
}

type catalogMetaStore struct {
	mu   sync.RWMutex
	meta CatalogMeta
}

var modelsCatalogMetaStore = &catalogMetaStore{
	meta: CatalogMeta{Source: "embed"},
}

var updaterOnce sync.Once

// ModelRefreshCallback is invoked when startup or periodic model refresh detects changes.
// changedProviders contains the provider names whose model definitions changed.
type ModelRefreshCallback func(changedProviders []string)

var (
	refreshCallbackMu     sync.Mutex
	refreshCallback       ModelRefreshCallback
	pendingRefreshChanges []string
)

// SetModelRefreshCallback registers a callback that is invoked when startup or
// periodic model refresh detects changes. Only one callback is supported;
// subsequent calls replace the previous callback.
// noinspection GoUnusedExportedFunction — public API for external integrations.
func SetModelRefreshCallback(cb ModelRefreshCallback) {
	refreshCallbackMu.Lock()
	refreshCallback = cb
	var pending []string
	if cb != nil && len(pendingRefreshChanges) > 0 {
		pending = append([]string(nil), pendingRefreshChanges...)
		pendingRefreshChanges = nil
	}
	refreshCallbackMu.Unlock()

	if cb != nil && len(pending) > 0 {
		cb(pending)
	}
}

// embeddedModelsCatalog returns shared read-only metadata; callers clone before modifying it.
var embeddedModelsCatalog = sync.OnceValue(
	func() *staticModelsJSON {
		if embeddedModelsErr != nil {
			return nil
		}
		var parsed staticModelsJSON
		if err := json.Unmarshal(embeddedModelsJSON, &parsed); err != nil {
			log.Warnf("registry: failed to parse embedded model catalog: %v", err)
			return nil
		}
		updates, err := validateCodexClientModelsJSON(embeddedCodexClientModelsJSON)
		if err != nil {
			log.Warnf("registry: embedded Codex effort updates unavailable: %v", err)
		}
		parsed.applyCodexEffortUpdates(updates)
		return &parsed
	},
)

func init() {
	// Load embedded data as fallback on startup.
	err := embeddedModelsErr
	if err == nil {
		err = loadModelsFromBytes(embeddedModelsJSON, "embed")
	}
	if err != nil {
		log.Warnf("registry: built-in models are unavailable until a valid refresh: %v", err)
	}
	modelsCatalogMetaStore.mu.Lock()
	modelsCatalogMetaStore.meta.Sources = append([]string(nil), modelsURLs...)
	modelsCatalogMetaStore.meta.IntervalHours = int(defaultModelsRefreshInterval / time.Hour)
	modelsCatalogMetaStore.mu.Unlock()
}

// StartModelsUpdater starts a background updater that fetches models
// immediately on startup and then refreshes the model catalog periodically.
// refreshHours sets the interval in hours; 0 or negative disables periodic refresh.
// Safe to call multiple times; only one updater will run.
func StartModelsUpdater(ctx context.Context, refreshHours int) {
	interval, enabled := modelRefreshInterval(refreshHours)
	if !enabled {
		configuredRefreshInterval = 0
		modelsCatalogMetaStore.mu.Lock()
		modelsCatalogMetaStore.meta.NextRefreshAt = time.Time{}
		modelsCatalogMetaStore.meta.IntervalHours = 0
		modelsCatalogMetaStore.mu.Unlock()
		return
	}
	StartDevinModelsUpdater(ctx, refreshHours)
	updaterOnce.Do(
		func() {
			configuredRefreshInterval = interval
			go runModelsUpdater(ctx)
		},
	)
}

func runModelsUpdater(ctx context.Context) {
	tryStartupRefresh(ctx)
	periodicRefresh(ctx)
}

func periodicRefresh(ctx context.Context) {
	ticker := time.NewTicker(configuredRefreshInterval)
	defer ticker.Stop()
	log.Infof("periodic model refresh started (interval=%s)", configuredRefreshInterval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tryPeriodicRefresh(ctx)
		}
	}
}

// tryPeriodicRefresh fetches models from remote, compares with the current
// catalog, and notifies the registered callback if any provider changed.
func tryPeriodicRefresh(ctx context.Context) {
	_, _ = tryRefreshModels(ctx, "periodic model refresh")
}

// tryStartupRefresh fetches models from remote in the background during
// process startup. It uses the same change detection as periodic refresh so
// existing auth registrations can be updated after the callback is registered.
func tryStartupRefresh(ctx context.Context) {
	_, _ = tryRefreshModels(ctx, "startup model refresh")
}

func tryRefreshModels(ctx context.Context, label string) (string, error) {
	unlock, err := generalCatalogRefreshGate.lock(ctx)
	if err != nil {
		return "", err
	}
	var changed []string
	defer func() {
		unlock()
		if len(changed) > 0 {
			notifyModelRefresh(changed)
		}
	}()
	ctx = context.WithValue(ctx, catalogSourcesKey{}, catalogSourcesSnapshot(ctx))
	oldData := getModels()

	parsed, url, errFetch := fetchModelsFromRemote(ctx, oldData)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if errFetch != nil {
		log.Warnf("%s: %v; keeping current data", label, errFetch)
		updateCatalogMetaAfterRefresh(ctx, "", errFetch.Error())
		return url, errFetch
	}

	// A concurrent client refresh may have changed the active Codex plans during the fetch.
	previous := publishModels(parsed)
	changed = detectChangedProviders(previous, parsed)

	updateCatalogMetaAfterRefresh(ctx, url, "")

	if len(changed) == 0 {
		log.Infof("%s completed, no changes detected", label)
	} else {
		log.Infof("%s completed, changes detected for providers: %v", label, changed)
	}
	return url, nil
}

func updateCatalogMetaAfterRefresh(ctx context.Context, source, errMsg string) {
	now := time.Now()
	interval := configuredRefreshInterval
	modelsCatalogMetaStore.mu.Lock()
	modelsCatalogMetaStore.meta.LastRefreshAt = now
	if interval > 0 {
		modelsCatalogMetaStore.meta.NextRefreshAt = now.Add(interval)
		modelsCatalogMetaStore.meta.IntervalHours = int(interval / time.Hour)
	} else {
		modelsCatalogMetaStore.meta.NextRefreshAt = time.Time{}
		modelsCatalogMetaStore.meta.IntervalHours = 0
	}
	if source != "" {
		modelsCatalogMetaStore.meta.Source = source
	}
	modelsCatalogMetaStore.meta.LastError = errMsg
	modelsCatalogMetaStore.meta.Sources = append(
		modelsCatalogMetaStore.meta.Sources[:0], catalogSourceURLs(catalogSourcesSnapshot(ctx).Models, modelsURLs)...,
	)
	modelsCatalogMetaStore.mu.Unlock()
}

// GetCatalogMeta returns a snapshot of the current model catalog refresh state.
func GetCatalogMeta() CatalogMeta {
	modelsCatalogMetaStore.mu.RLock()
	defer modelsCatalogMetaStore.mu.RUnlock()
	snapshot := modelsCatalogMetaStore.meta
	snapshot.Sources = append([]string(nil), modelsCatalogMetaStore.meta.Sources...)
	return snapshot
}

// triggerCatalogRefresh 同步刷新目录，返回当前元数据快照和本次发布结果
func triggerCatalogRefresh(ctx context.Context) (CatalogMeta, error) {
	_, err := tryRefreshModels(ctx, "manual model refresh")
	return GetCatalogMeta(), err
}

func catalogHTTPClient(proxyURL string) (*http.Client, error) {
	transport := http.DefaultTransport
	configured, _, err := proxyutil.BuildHTTPTransport(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("invalid catalog proxy configuration")
	}
	if configured != nil {
		transport = configured
	}
	return &http.Client{
		Timeout:   modelsFetchTimeout,
		Transport: proxyutil.PublicHostTransport(transport),
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 catalog redirects")
			}
			return proxyutil.ValidatePublicHTTPURL(request.URL.String())
		},
	}, nil
}

// fetchModelsFromRemote tries all remote URLs and returns the parsed model catalog
// along with the source and a sanitized failure if no source succeeds.
func fetchModelsFromRemote(ctx context.Context, current *staticModelsJSON) (*staticModelsJSON, string, error) {
	sources := catalogSourcesSnapshot(ctx)
	var lastErr error
	for _, source := range catalogSourceURLs(sources.Models, modelsURLs) {
		data, err := readCatalogSource(ctx, source, sources.ProxyURL, 10<<20)
		if err != nil {
			lastErr = err
			continue
		}
		parsed, err := mergeRemoteModelsCatalog(data, current)
		if err != nil {
			lastErr = fmt.Errorf("models catalog rejected: %w", err)
			continue
		}
		return parsed, source, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no model catalog sources configured")
	}
	return nil, strings.TrimSpace(sources.Models), lastErr
}

var modelCatalogSectionNames = []string{
	"claude", "gemini", "vertex", "gemini-cli", "google-ultra", "aistudio",
	"codex-free", "codex-team", "codex-plus", "codex-pro",
	"qwen", "iflow", "kimi", "antigravity", "xai", "devin", "meta",
}

func mergeRemoteModelsCatalog(data []byte, current *staticModelsJSON) (*staticModelsJSON, error) {
	var remote map[string]json.RawMessage
	if err := json.Unmarshal(data, &remote); err != nil {
		return nil, fmt.Errorf("decode remote models catalog: %w", err)
	}

	if current == nil {
		current = embeddedModelsCatalog()
	}
	var parsed staticModelsJSON
	if current != nil {
		parsed = *current
		parsed.Legacy = maps.Clone(current.Legacy)
		for channel, models := range parsed.Legacy {
			if len(models) > 0 {
				parsed.Legacy[channel] = cloneModelInfos(models)
			}
		}
	}
	sections := map[string]*[]*ModelInfo{
		"claude": &parsed.Claude, "gemini": &parsed.Gemini, "vertex": &parsed.Vertex,
		"gemini-cli": &parsed.GeminiCLI, "google-ultra": &parsed.GoogleUltra, "aistudio": &parsed.AIStudio,
		"codex-free": &parsed.CodexFree, "codex-team": &parsed.CodexTeam,
		"codex-plus": &parsed.CodexPlus, "codex-pro": &parsed.CodexPro,
		"qwen": &parsed.Qwen, "iflow": &parsed.IFlow, "kimi": &parsed.Kimi,
		"antigravity": &parsed.Antigravity, "xai": &parsed.XAI,
		"devin": &parsed.Devin, "meta": &parsed.Meta,
	}
	for _, models := range sections {
		*models = cloneModelInfos(*models)
	}

	accepted := 0
	for _, section := range modelCatalogSectionNames {
		raw, exists := remote[section]
		if !exists {
			continue
		}
		var models []*ModelInfo
		if err := json.Unmarshal(raw, &models); err != nil {
			log.Warnf("models catalog: %s section decode failed, keeping current section: %v", section, err)
			continue
		}
		if len(models) == 0 {
			log.Debugf("models catalog: %s section is empty, keeping current section", section)
			continue
		}
		if err := validateModelSection(section, models); err != nil {
			log.Warnf("models catalog: %s section rejected, keeping current section: %v", section, err)
			continue
		}
		*sections[section] = models
		accepted++
	}
	if accepted == 0 {
		return nil, fmt.Errorf("remote catalog has no valid populated provider sections")
	}

	if err := validateModelsCatalog(&parsed); err != nil {
		return nil, fmt.Errorf("validate merged models catalog: %w", err)
	}
	return &parsed, nil
}

// detectChangedProviders compares two model catalogs and returns provider names
// whose model definitions differ. Codex tiers (free/team/plus/pro) are grouped
// under a single "codex" provider.
func detectChangedProviders(oldData, newData *staticModelsJSON) []string {
	if oldData == nil || newData == nil {
		return nil
	}

	type section struct {
		provider string
		oldList  []*ModelInfo
		newList  []*ModelInfo
	}

	sections := []section{
		{"claude", oldData.Claude, newData.Claude},
		{"gemini", oldData.Gemini, newData.Gemini},
		{"gemini-interactions", oldData.Gemini, newData.Gemini},
		{"vertex", oldData.Vertex, newData.Vertex},
		{"gemini-cli", oldData.GeminiCLI, newData.GeminiCLI},
		{"google-ultra", oldData.GoogleUltra, newData.GoogleUltra},
		{"aistudio", oldData.AIStudio, newData.AIStudio},
		{"codex", oldData.CodexFree, newData.CodexFree},
		{"codex", oldData.CodexTeam, newData.CodexTeam},
		{"codex", oldData.CodexPlus, newData.CodexPlus},
		{"codex", oldData.CodexPro, newData.CodexPro},
		{"qwen", oldData.Qwen, newData.Qwen},
		{"iflow", oldData.IFlow, newData.IFlow},
		{"kimi", oldData.Kimi, newData.Kimi},
		{"kimi-ai", oldData.Kimi, newData.Kimi},
		{"kimi.ai", oldData.Kimi, newData.Kimi},
		{"kimi.com", oldData.Kimi, newData.Kimi},
		{"antigravity", oldData.Antigravity, newData.Antigravity},
		{"xai", oldData.XAI, newData.XAI},
		{"devin", oldData.Devin, newData.Devin},
		{"meta", oldData.Meta, newData.Meta},
	}

	seen := make(map[string]bool, len(sections))
	var changed []string
	for _, s := range sections {
		if seen[s.provider] {
			continue
		}
		if modelSectionChanged(s.oldList, s.newList) {
			changed = append(changed, s.provider)
			seen[s.provider] = true
		}
	}
	return changed
}

// modelSectionChanged reports whether two model slices differ, including
// internal metadata that is intentionally omitted from normal JSON responses.
func modelSectionChanged(a, b []*ModelInfo) bool {
	if len(a) != len(b) {
		return true
	}
	if len(a) == 0 {
		return false
	}
	for i := range a {
		if a[i] != nil && b[i] != nil &&
			(!reflect.DeepEqual(a[i].NativeCapabilities, b[i].NativeCapabilities) ||
				a[i].SupportConfigurationUpdate != b[i].SupportConfigurationUpdate) {
			return true
		}
	}
	aj, err1 := json.Marshal(a)
	bj, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return true
	}
	return string(aj) != string(bj)
}

func notifyModelRefresh(changedProviders []string) {
	if len(changedProviders) == 0 {
		return
	}

	refreshCallbackMu.Lock()
	cb := refreshCallback
	if cb == nil {
		pendingRefreshChanges = mergeProviderNames(pendingRefreshChanges, changedProviders)
		refreshCallbackMu.Unlock()
		return
	}
	refreshCallbackMu.Unlock()
	cb(changedProviders)
}

func mergeProviderNames(existing, incoming []string) []string {
	if len(incoming) == 0 {
		return existing
	}
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	merged := make([]string, 0, len(existing)+len(incoming))
	for _, provider := range existing {
		name := strings.ToLower(strings.TrimSpace(provider))
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		merged = append(merged, name)
	}
	for _, provider := range incoming {
		name := strings.ToLower(strings.TrimSpace(provider))
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		merged = append(merged, name)
	}
	return merged
}

func loadModelsFromBytes(data []byte, source string) error {
	var parsed staticModelsJSON
	if err := json.Unmarshal(data, &parsed); err != nil {
		return fmt.Errorf("%s: decode models catalog: %w", source, err)
	}
	if err := validateModelsCatalog(&parsed); err != nil {
		return fmt.Errorf("%s: validate models catalog: %w", source, err)
	}

	publishModels(&parsed)
	return nil
}

func publishModels(parsed *staticModelsJSON) *staticModelsJSON {
	// Include active fallback plans in client-driven capability changes and notifications.
	if defaults := embeddedModelsCatalog(); defaults != nil {
		if len(parsed.CodexFree) == 0 {
			parsed.CodexFree = defaults.CodexFree
		}
		if len(parsed.CodexTeam) == 0 {
			parsed.CodexTeam = defaults.CodexTeam
		}
		if len(parsed.CodexPlus) == 0 {
			parsed.CodexPlus = defaults.CodexPlus
		}
		if len(parsed.CodexPro) == 0 {
			parsed.CodexPro = defaults.CodexPro
		}
	}
	store := modelsCatalogStore
	store.mu.Lock()
	defer store.mu.Unlock()
	previous := store.data
	parsed.applyCodexEffortUpdates(store.effortUpdates)
	store.data = parsed
	return previous
}

func getModels() *staticModelsJSON {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.data
}

func validateModelsCatalog(data *staticModelsJSON) error {
	if data == nil {
		return fmt.Errorf("catalog is nil")
	}

	sections := []struct {
		name   string
		models []*ModelInfo
	}{
		{name: "claude", models: data.Claude},
		{name: "gemini", models: data.Gemini},
		{name: "vertex", models: data.Vertex},
		{name: "gemini-cli", models: data.GeminiCLI},
		{name: "google-ultra", models: data.GoogleUltra},
		{name: "aistudio", models: data.AIStudio},
		{name: "codex-free", models: data.CodexFree},
		{name: "codex-team", models: data.CodexTeam},
		{name: "codex-plus", models: data.CodexPlus},
		{name: "codex-pro", models: data.CodexPro},
		{name: "qwen", models: data.Qwen},
		{name: "iflow", models: data.IFlow},
		{name: "kimi", models: data.Kimi},
		{name: "antigravity", models: data.Antigravity},
		{name: "xai", models: data.XAI},
		{name: "devin", models: data.Devin},
		{name: "meta", models: data.Meta},
	}

	// Upstream occasionally ships a catalog with some providers removed (e.g. qwen
	// was dropped, then restored). Rejecting the whole catalog for a missing
	// section forces the server onto the embedded fallback and surfaces
	// "fetch failed from all URLs" every interval — even though the rest of the
	// catalog is valid. Accept the catalog as long as it is not fully empty and
	// every populated section passes structural validation.
	nonEmpty := 0
	for _, section := range sections {
		if len(section.models) == 0 {
			log.Debugf("models catalog: %s section is empty (accepted)", section.name)
			continue
		}
		if err := validateModelSection(section.name, section.models); err != nil {
			return err
		}
		nonEmpty++
	}
	if nonEmpty == 0 {
		return fmt.Errorf("catalog has no populated provider sections")
	}
	return nil
}

func validateModelSection(section string, models []*ModelInfo) error {
	seen := make(map[string]struct{}, len(models))
	for i, model := range models {
		if model == nil {
			return fmt.Errorf("%s[%d] is null", section, i)
		}
		modelID := strings.TrimSpace(model.ID)
		if modelID == "" {
			return fmt.Errorf("%s[%d] has empty id", section, i)
		}
		if _, exists := seen[modelID]; exists {
			return fmt.Errorf("%s contains duplicate model id %q", section, modelID)
		}
		seen[modelID] = struct{}{}
	}
	return nil
}
