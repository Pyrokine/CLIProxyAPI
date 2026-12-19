package registry

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCodexClientEffortFlagsControlAllPlans(t *testing.T) {
	preserveLookupTestCatalog(t)
	original := GetCodexClientModelsJSON()
	refreshCallbackMu.Lock()
	previous, pending := refreshCallback, pendingRefreshChanges
	var notifications []string
	refreshCallback = func(providers []string) { notifications = append(notifications, providers...) }
	pendingRefreshChanges = nil
	refreshCallbackMu.Unlock()
	t.Cleanup(
		func() {
			refreshCallbackMu.Lock()
			refreshCallback, pendingRefreshChanges = previous, pending
			refreshCallbackMu.Unlock()
			if _, err := loadCodexClientModelsFromBytes(original, "restore"); err != nil {
				t.Error(err)
			}
		},
	)
	plans := []byte(`{
		"codex-free":[{"id":"sample","support_configuration_update":true}],
		"codex-plus":[{"id":"sample","support_configuration_update":false}],
		"codex-team":[{"id":"sample"}], "codex-pro":[{"id":"sample"}]
	}`)
	if err := loadModelsFromBytes(plans, "plans"); err != nil {
		t.Fatal(err)
	}
	if getModels().CodexFree[0].SupportConfigurationUpdate {
		t.Fatal("a legacy plan flag enabled updates without a client template")
	}
	file := filepath.Join(t.TempDir(), "client.json")
	ctx := context.WithValue(t.Context(), catalogSourcesKey{}, CatalogSources{Codex: file})
	for i, test := range []struct {
		slug string
		flag *bool
		want bool
	}{
		{"sample", new(true), true}, {"sample", new(true), true}, {"sample", new(false), false},
		{"sample", new(true), true}, {"sample", nil, false}, {"SAMPLE", new(true), false},
		{"prefix/sample", new(true), false}, {"sample(high)", new(true), false},
	} {
		model := testCodexClientModel(test.slug, i)
		if test.flag != nil {
			model["supports_reasoning_effort_updates"] = *test.flag
		}
		if err := os.WriteFile(file, testCodexClientCatalog(t, model), 0o600); err != nil {
			t.Fatal(err)
		}
		before, rev := getModels(), GetCodexClientModelsRevision()
		wasEnabled := before.CodexFree[0].SupportConfigurationUpdate
		notifications = nil
		if _, err := tryRefreshCodexClientModels(ctx, "synthetic client"); err != nil {
			t.Fatal(err)
		}
		if GetCodexClientModelsRevision() != rev+1 || before.CodexFree[0].SupportConfigurationUpdate != wasEnabled {
			t.Fatal("client refresh lost a revision or changed the old snapshot")
		}
		var wantNotifications []string
		if wasEnabled != test.want {
			wantNotifications = []string{"codex"}
		}
		if !slices.Equal(notifications, wantNotifications) {
			t.Fatalf("refresh %d notified %v, want %v", i, notifications, wantNotifications)
		}
		if err := loadModelsFromBytes(plans, "reloaded plans"); err != nil {
			t.Fatal(err)
		}
		for _, plan := range []string{"free", "plus", "team", "pro"} {
			info := findModelByID(GetCodexModelsForPlan(plan, false), "sample")
			if info == nil || info.SupportConfigurationUpdate != test.want {
				t.Fatalf("refresh %d, %s plan: %+v", i, plan, info)
			}
		}
	}
}

func TestCodexPlanFallbackUsesActiveClientWhileDefaultsStayVersioned(t *testing.T) {
	preserveLookupTestCatalog(t)
	original := GetCodexClientModelsJSON()
	t.Cleanup(
		func() {
			if _, err := loadCodexClientModelsFromBytes(original, "restore"); err != nil {
				t.Error(err)
			}
		},
	)
	if err := loadModelsFromBytes([]byte(`{"gemini":[{"id":"other"}]}`), "partial"); err != nil {
		t.Fatal(err)
	}
	const id = "gpt-6.3-astra"
	if active := LookupStaticModelInfoByChannel(id, "codex"); active == nil || !active.SupportConfigurationUpdate {
		t.Fatal("the release client did not enable the fallback plan")
	}
	inFlight, err := mergeRemoteModelsCatalog([]byte(`{"gemini":[{"id":"updated"}]}`), getModels())
	if err != nil {
		t.Fatal(err)
	}
	client := testCodexClientCatalog(t, testCodexClientModel(id, 1))
	if changed, err := loadCodexClientModelsFromBytes(client, "missing flag"); err != nil || !changed {
		t.Fatalf("fallback plan change = %v, err=%v", changed, err)
	}
	previous := publishModels(inFlight)
	if slices.Contains(detectChangedProviders(previous, inFlight), "codex") {
		t.Fatal("an in-flight general refresh overwrote the latest client capability")
	}
	active := LookupStaticModelInfoByChannel(id, "codex")
	defaults := findModelByID(GetEmbeddedStaticModelDefinitionsByChannel("codex"), id)
	if active == nil || active.SupportConfigurationUpdate || defaults == nil || !defaults.SupportConfigurationUpdate {
		t.Fatal("a client refresh mixed the active and embedded catalogs")
	}
}

func TestInvalidCodexClientEffortKeepsPriorCatalog(t *testing.T) {
	const id = "gpt-6.3-astra"
	const field = "supports_reasoning_effort_updates"
	before, rev := GetCodexClientModelsSnapshot()
	for _, bad := range []any{nil, "true", 1, []string{}, map[string]bool{}} {
		model := testCodexClientModel(id, 1)
		model[field] = bad
		_, err := loadCodexClientModelsFromBytes(testCodexClientCatalog(t, model), "invalid")
		if err == nil || !strings.Contains(err.Error(), field) || !strings.Contains(err.Error(), id) {
			t.Fatalf("invalid %T flag: %v", bad, err)
		}
	}
	after, current := GetCodexClientModelsSnapshot()
	if !slices.Equal(before, after) || rev != current {
		t.Fatal("invalid client data replaced a valid snapshot")
	}
	for _, provider := range []string{"codex", "xai", "openai-compatibility"} {
		info := LookupModelInfo(id, provider)
		if info == nil || info.Thinking == nil || info.SupportConfigurationUpdate != (provider == "codex") {
			t.Fatalf("%s: incorrect configuration update support: %+v", provider, info)
		}
	}
}

func TestEmbeddedCodexClientModelsCatalogIsValid(t *testing.T) {
	data, revision := GetCodexClientModelsSnapshot()
	if revision == 0 {
		t.Fatal("embedded Codex client model catalog revision = 0, want non-zero")
	}
	if err := ValidateCodexClientModelsJSON(data); err != nil {
		t.Fatalf("embedded Codex client model catalog is invalid: %v", err)
	}

	data[0] ^= 0xff
	second, secondRevision := GetCodexClientModelsSnapshot()
	if secondRevision != revision {
		t.Fatalf("snapshot revision = %d, want %d", secondRevision, revision)
	}
	if err := ValidateCodexClientModelsJSON(second); err != nil {
		t.Fatalf("mutating returned snapshot changed stored catalog: %v", err)
	}
}

func TestLoadCodexClientModelsRejectsInvalidWithoutReplacing(t *testing.T) {
	original, _ := GetCodexClientModelsSnapshot()
	t.Cleanup(
		func() {
			if _, err := loadCodexClientModelsFromBytes(original, "test cleanup"); err != nil {
				t.Fatalf("restore original catalog: %v", err)
			}
		},
	)

	valid := testCodexClientCatalog(t, testCodexClientModel("live-only-model", 1))
	changed, err := loadCodexClientModelsFromBytes(valid, "test")
	if err != nil {
		t.Fatalf("load valid catalog: %v", err)
	}
	if !changed {
		t.Fatal("load valid catalog changed = false, want true")
	}
	beforeInvalid, revision := GetCodexClientModelsSnapshot()

	if _, err = loadCodexClientModelsFromBytes([]byte(`{"models":[]}`), "test invalid"); err == nil {
		t.Fatal("load invalid catalog error = nil, want error")
	}
	afterInvalid, afterRevision := GetCodexClientModelsSnapshot()
	if string(afterInvalid) != string(beforeInvalid) {
		t.Fatal("invalid catalog replaced current snapshot")
	}
	if afterRevision != revision {
		t.Fatalf("revision after invalid catalog = %d, want %d", afterRevision, revision)
	}
}

func TestFetchCodexClientModelsFallsBackToNextURL(t *testing.T) {
	invalidServer := newCatalogTestServer(
		t,
		http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-5.6-sol"}]}`))
			},
		),
	)
	defer invalidServer.Close()

	validCatalog := testCodexClientCatalog(t, testCodexClientModel("gpt-5.5", 1))
	validServer := newCatalogTestServer(
		t,
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("method = %s, want GET", r.Method)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(validCatalog)
			},
		),
	)
	defer validServer.Close()

	previousURLs := codexClientModelsURLs
	codexClientModelsURLs = []string{invalidServer.URL, validServer.URL}
	t.Cleanup(func() { codexClientModelsURLs = previousURLs })

	data, sourceURL, err := fetchCodexClientModelsFromRemote(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sourceURL != validServer.URL {
		t.Fatalf("source URL = %q, want %q", sourceURL, validServer.URL)
	}
	if string(data) != string(validCatalog) {
		t.Fatalf("catalog = %s, want %s", data, validCatalog)
	}
}

func TestEmbeddedCodexClientModelsIncludeGPT6Astra(t *testing.T) {
	var payload codexClientModelsPayload
	if err := json.Unmarshal(GetCodexClientModelsJSON(), &payload); err != nil {
		t.Fatalf("decode embedded catalog: %v", err)
	}
	var astra map[string]any
	for _, model := range payload.Models {
		if slug, _ := model["slug"].(string); slug == "gpt-6-astra" {
			astra = model
			break
		}
	}
	if astra == nil {
		t.Fatal("gpt-6-astra is missing from the Codex client manifest")
	}
	if astra["display_name"] != "GPT-6-Astra" || astra["minimal_client_version"] != "0.153.0" {
		t.Fatalf("Astra client identity = (%v, %v)", astra["display_name"], astra["minimal_client_version"])
	}
	if astra["context_window"] != float64(272000) || astra["max_context_window"] != float64(872000) ||
		astra["priority"] != float64(1) {
		t.Fatalf(
			"Astra client limits = (%v, %v), priority=%v",
			astra["context_window"],
			astra["max_context_window"],
			astra["priority"],
		)
	}
	if astra["supports_reasoning_effort_updates"] != true {
		t.Fatalf("Astra reasoning effort updates = %v, want true", astra["supports_reasoning_effort_updates"])
	}
	if astra["default_reasoning_level"] != "low" || astra["supported_in_api"] != true {
		t.Fatalf(
			"Astra client defaults = reasoning %v, supported_in_api %v",
			astra["default_reasoning_level"],
			astra["supported_in_api"],
		)
	}
	levels, ok := astra["supported_reasoning_levels"].([]any)
	if !ok {
		t.Fatalf("Astra reasoning levels = %T", astra["supported_reasoning_levels"])
	}
	wantLevels := []string{"low", "medium", "high", "xhigh", "max", "ultra"}
	if len(levels) != len(wantLevels) {
		t.Fatalf("Astra reasoning level count = %d, want %d", len(levels), len(wantLevels))
	}
	for i, want := range wantLevels {
		level, okLevel := levels[i].(map[string]any)
		if !okLevel || level["effort"] != want {
			t.Fatalf("Astra reasoning level %d = %#v, want %q", i, levels[i], want)
		}
	}
	baseInstructions, ok := astra["base_instructions"].(string)
	modelMessages, okMessages := astra["model_messages"].(map[string]any)
	if !ok || baseInstructions == "" || !okMessages || modelMessages["instructions_template"] != baseInstructions {
		t.Fatal("Astra client instructions are incomplete or inconsistent")
	}
}

func TestEmbeddedCodexClientModelsIncludeGPT6SolAndLuna(t *testing.T) {
	var payload codexClientModelsPayload
	if err := json.Unmarshal(GetCodexClientModelsJSON(), &payload); err != nil {
		t.Fatalf("decode embedded catalog: %v", err)
	}
	bySlug := make(map[string]map[string]any, len(payload.Models))
	for _, model := range payload.Models {
		slug, _ := model["slug"].(string)
		bySlug[slug] = model
	}
	if obsolete := bySlug["gpt-5.3-codex-spark"]; obsolete != nil {
		t.Fatalf("retired Spark entry remains in client manifest: %#v", obsolete)
	}

	tests := []struct {
		slug        string
		displayName string
		priority    float64
		levels      []string
	}{
		{
			slug:        "gpt-6-sol",
			displayName: "GPT-6-Sol",
			priority:    2,
			levels:      []string{"low", "medium", "high", "xhigh", "max", "ultra"},
		},
		{
			slug:        "gpt-6-luna",
			displayName: "GPT-6-Luna",
			priority:    3,
			levels:      []string{"low", "medium", "high", "xhigh", "max"},
		},
	}
	for _, test := range tests {
		t.Run(
			test.slug, func(t *testing.T) {
				model := bySlug[test.slug]
				if model == nil {
					t.Fatal("model missing from Codex client manifest")
				}
				if model["display_name"] != test.displayName || model["minimal_client_version"] != "0.155.0" {
					t.Fatalf("client identity = (%v, %v)", model["display_name"], model["minimal_client_version"])
				}
				if model["context_window"] != float64(272000) || model["max_context_window"] != float64(872000) ||
					model["priority"] != test.priority {
					t.Fatalf(
						"client limits = (%v, %v), priority=%v",
						model["context_window"],
						model["max_context_window"],
						model["priority"],
					)
				}
				if model["default_reasoning_level"] != "medium" || model["supported_in_api"] != true ||
					model["tool_mode"] != "code_mode_only" || model["multi_agent_version"] != "v2" ||
					model["use_responses_lite"] != true {
					t.Fatalf("client contract = %#v", model)
				}
				levels, ok := model["supported_reasoning_levels"].([]any)
				if !ok || len(levels) != len(test.levels) {
					t.Fatalf("reasoning levels = %#v, want %v", model["supported_reasoning_levels"], test.levels)
				}
				for index, want := range test.levels {
					level, okLevel := levels[index].(map[string]any)
					if !okLevel || level["effort"] != want {
						t.Fatalf("reasoning level %d = %#v, want %q", index, levels[index], want)
					}
				}
				baseInstructions, okInstructions := model["base_instructions"].(string)
				messages, okMessages := model["model_messages"].(map[string]any)
				if !okInstructions || baseInstructions == "" || !okMessages ||
					messages["instructions_template"] != baseInstructions {
					t.Fatal("client instructions are incomplete or inconsistent")
				}
			},
		)
	}
}

func TestEmbeddedCodexClientModelsExcludeObsoleteFields(t *testing.T) {
	var payload codexClientModelsPayload
	if err := json.Unmarshal(GetCodexClientModelsJSON(), &payload); err != nil {
		t.Fatalf("decode embedded catalog: %v", err)
	}
	for _, model := range payload.Models {
		for _, field := range []string{"instructions_variables", "approvals"} {
			if _, ok := model[field]; ok {
				t.Fatalf("model %q contains obsolete field %q", model["slug"], field)
			}
		}
	}
}

func testCodexClientModel(slug string, priority int) map[string]any {
	return map[string]any{
		"slug":                       slug,
		"display_name":               "Test " + slug,
		"description":                "Test model",
		"base_instructions":          "Test instructions",
		"minimal_client_version":     "0.144.0",
		"visibility":                 "list",
		"context_window":             372000,
		"max_context_window":         372000,
		"priority":                   priority,
		"default_reasoning_level":    "medium",
		"supported_reasoning_levels": []map[string]any{{"effort": "medium", "description": "Balanced"}},
	}
}

func testCodexClientCatalog(t *testing.T, models ...map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"models": models})
	if err != nil {
		t.Fatalf("marshal test Codex client catalog: %v", err)
	}
	return data
}
