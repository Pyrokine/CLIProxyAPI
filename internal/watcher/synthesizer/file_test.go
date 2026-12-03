package synthesizer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestFileSynthesizerQuotaMaterialIdentity(t *testing.T) {
	dir := t.TempDir()
	ctx := &SynthesisContext{
		Config: &config.Config{}, AuthDir: dir, Now: time.Now(), IDGenerator: NewStableIDGenerator(),
	}
	var previous string
	for _, serial := range []string{"7", "9007199254740992", "9007199254740993"} {
		raw := []byte(
			(`{"type":"codex","access_token":"synthetic","priority":7,` +
				`"request-retry":1,"credential_serial":`) +
				serial +
				`}`,
		)
		auths, err := SynthesizeAuthFile(ctx, filepath.Join(dir, "codex-material.json"), raw)
		if err != nil || len(auths) != 1 {
			t.Fatalf("synthesize exact source: count=%d err=%v", len(auths), err)
		}
		auth := auths[0]
		revision, equivalent, err := coreauth.QuotaCredentialRevisions(auth)
		if err != nil || revision == previous || slices.Contains(
			equivalent, auth.Attributes[coreauth.PersistedSHA256Attribute],
		) != (serial == "7") {
			t.Fatalf("source material or numeric legacy isolation changed: %v", err)
		}
		var expected any = json.Number(serial)
		if serial == "7" {
			expected = float64(7)
		}
		if auth.Metadata["credential_serial"] != expected || auth.Attributes["priority"] != "7" {
			t.Fatal("synthesized numeric material or priority changed")
		}
		previous = revision
	}
}

func TestNewFileSynthesizer(t *testing.T) {
	synth := NewFileSynthesizer()
	if synth == nil {
		t.Fatal("expected non-nil synthesizer")
	}
}

func TestFileSynthesizer_Synthesize_NilContext(t *testing.T) {
	synth := NewFileSynthesizer()
	auths, err := synth.Synthesize(nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(auths) != 0 {
		t.Fatalf("expected empty auths, got %d", len(auths))
	}
}

func TestFileSynthesizer_Synthesize_EmptyAuthDir(t *testing.T) {
	synth := NewFileSynthesizer()
	ctx := &SynthesisContext{
		Config:      &config.Config{},
		AuthDir:     "",
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}
	auths, err := synth.Synthesize(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(auths) != 0 {
		t.Fatalf("expected empty auths, got %d", len(auths))
	}
}

func TestFileSynthesizer_Synthesize_NonExistentDir(t *testing.T) {
	synth := NewFileSynthesizer()
	ctx := &SynthesisContext{
		Config:      &config.Config{},
		AuthDir:     "/non/existent/path",
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}
	auths, err := synth.Synthesize(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(auths) != 0 {
		t.Fatalf("expected empty auths, got %d", len(auths))
	}
}

func TestFileSynthesizer_Synthesize_ValidAuthFile(t *testing.T) {
	tempDir := t.TempDir()

	// Create a valid auth file
	authData := map[string]any{
		"type":            "claude",
		"email":           "test@example.com",
		"proxy_url":       "http://proxy.local",
		"prefix":          "test-prefix",
		"disable_cooling": true,
		"request_retry":   2,
		"headers": map[string]any{
			"X-Test": "value",
		},
	}
	data, _ := json.Marshal(authData)
	err := os.WriteFile(filepath.Join(tempDir, "claude-auth.json"), data, 0644)
	if err != nil {
		t.Fatalf("failed to write auth file: %v", err)
	}

	synth := NewFileSynthesizer()
	ctx := &SynthesisContext{
		Config:      &config.Config{},
		AuthDir:     tempDir,
		Now:         time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		IDGenerator: NewStableIDGenerator(),
	}

	auths, err := synth.Synthesize(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(auths) != 1 {
		t.Fatalf("expected 1 auth, got %d", len(auths))
	}

	if auths[0].Provider != "claude" {
		t.Errorf("expected provider claude, got %s", auths[0].Provider)
	}
	if auths[0].Label != "test@example.com" {
		t.Errorf("expected label test@example.com, got %s", auths[0].Label)
	}
	if auths[0].Prefix != "test-prefix" {
		t.Errorf("expected prefix test-prefix, got %s", auths[0].Prefix)
	}
	if auths[0].ProxyURL != "http://proxy.local" {
		//goland:noinspection HttpUrlsUsage
		t.Errorf("expected proxy_url http://proxy.local, got %s", auths[0].ProxyURL)
	}
	if v, ok := auths[0].Metadata["disable_cooling"].(bool); !ok || !v {
		t.Errorf("expected disable_cooling true, got %v", auths[0].Metadata["disable_cooling"])
	}
	if auths[0].Metadata["request_retry"] != float64(2) {
		t.Errorf("expected request_retry 2, got %v", auths[0].Metadata["request_retry"])
	}
	if retry, specified := auths[0].RequestRetryOverride(); !specified || retry != 2 {
		t.Errorf("numeric retry override = %d, specified=%v", retry, specified)
	}
	if auths[0].Status != coreauth.StatusActive {
		t.Errorf("expected status active, got %s", auths[0].Status)
	}
	if auths[0].Attributes["header:X-Test"] != "value" {
		t.Errorf("expected custom header to be applied, got %q", auths[0].Attributes["header:X-Test"])
	}
	if digest := auths[0].Attributes[coreauth.PersistedSHA256Attribute]; len(digest) != 64 {
		t.Fatalf("synthesized persisted digest = %q", digest)
	}
}

func TestFileSynthesizerSeparatesKimiServiceCredentials(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"kimi-domestic.json":      `{"type":"kimi","domain":"kimi.com","access_token":"test-domestic"}`,
		"kimi-international.json": `{"type":"kimi-ai","domain":"kimi.ai","access_token":"test-international"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	auths, err := NewFileSynthesizer().Synthesize(
		&SynthesisContext{
			Config: &config.Config{}, AuthDir: dir, Now: time.Now(),
		},
	)
	if err != nil || len(auths) != 2 {
		t.Fatalf("Kimi credentials: auths=%#v error=%v", auths, err)
	}
	byProvider := map[string]*coreauth.Auth{}
	for _, auth := range auths {
		byProvider[auth.Provider] = auth
	}
	for provider, wantURL := range map[string]string{
		"kimi": "https://api.kimi.com/coding", "kimi-ai": "https://api.kimi.ai/coding",
	} {
		auth := byProvider[provider]
		if auth == nil || auth.Attributes["base_url"] != wantURL || auth.Attributes["domain"] == "" {
			t.Fatalf("%s credential = %#v", provider, auth)
		}
	}
	if byProvider["kimi"].EnsureIndex() == byProvider["kimi-ai"].EnsureIndex() {
		t.Fatal("Kimi domestic and international credentials share an auth index")
	}
}

func TestFileSynthesizer_Synthesize_RejectsRestrictedHeader(t *testing.T) {
	tempDir := t.TempDir()

	authData := map[string]any{
		"type":  "claude",
		"email": "test@example.com",
		"headers": map[string]any{
			"Authorization": "Bearer custom",
		},
	}
	data, _ := json.Marshal(authData)
	if err := os.WriteFile(filepath.Join(tempDir, "claude-auth.json"), data, 0644); err != nil {
		t.Fatalf("failed to write auth file: %v", err)
	}

	synth := NewFileSynthesizer()
	ctx := &SynthesisContext{
		Config:      &config.Config{},
		AuthDir:     tempDir,
		Now:         time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		IDGenerator: NewStableIDGenerator(),
	}

	if _, err := synth.Synthesize(ctx); err == nil {
		t.Fatal("expected restricted header error")
	}
}

func TestFileSynthesizer_Synthesize_GeminiProviderMapping(t *testing.T) {
	tempDir := t.TempDir()

	// Gemini type should be mapped to gemini-cli
	authData := map[string]any{
		"type":  "gemini",
		"email": "gemini@example.com",
	}
	data, _ := json.Marshal(authData)
	err := os.WriteFile(filepath.Join(tempDir, "gemini-auth.json"), data, 0644)
	if err != nil {
		t.Fatalf("failed to write auth file: %v", err)
	}

	synth := NewFileSynthesizer()
	ctx := &SynthesisContext{
		Config:      &config.Config{},
		AuthDir:     tempDir,
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}

	auths, err := synth.Synthesize(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(auths) != 1 {
		t.Fatalf("expected 1 auth, got %d", len(auths))
	}

	if auths[0].Provider != "gemini-cli" {
		t.Errorf("gemini should be mapped to gemini-cli, got %s", auths[0].Provider)
	}
}

func TestSynthesizeGeminiVirtualAuthInheritsCredentialAliasesAndRules(t *testing.T) {
	ctx := &SynthesisContext{Config: &config.Config{}, AuthDir: t.TempDir(), Now: time.Now()}
	data := []byte((`{"type":"gemini","project_id":"first,second","model-aliases":[{"name":"gemini-2.5-pro","` +
		`alias":"project-pro","fork":true}],"request-scoped-errors":[{"status":429,"match":["quota"],"action"` +
		`:"stop"}]}`))
	auths, err := SynthesizeAuthFile(ctx, filepath.Join(ctx.AuthDir, "gemini.json"), data)
	if err != nil || len(auths) != 3 {
		t.Fatalf("auths = %#v error = %v", auths, err)
	}
	for _, auth := range auths {
		aliases := coreauth.OAuthModelAliasesFromAttributes(auth.Attributes)
		if len(aliases) != 1 || aliases[0].Alias != "project-pro" {
			t.Fatalf("credential %s aliases = %#v", auth.ID, aliases)
		}
		if _, ok := auth.Metadata["request_scoped_errors"]; !ok {
			t.Fatalf("credential %s lost request rules", auth.ID)
		}
	}
}

func TestSynthesizeAuthFileRejectsInvalidCredentialAliases(t *testing.T) {
	ctx := &SynthesisContext{Config: &config.Config{}, AuthDir: t.TempDir(), Now: time.Now()}
	_, err := SynthesizeAuthFile(
		ctx, filepath.Join(ctx.AuthDir, "invalid.json"),
		[]byte(`{"type":"claude","model_aliases":[{"name":"claude-sonnet-5-5"}]}`),
	)
	if err == nil || !strings.Contains(err.Error(), "model_aliases") {
		t.Fatalf("invalid credential aliases: %v", err)
	}
}

func TestFileSynthesizer_Synthesize_ReportsInvalidFiles(t *testing.T) {
	tempDir := t.TempDir()

	validData, _ := json.Marshal(map[string]any{"type": "claude", "email": "valid@example.com"})
	_ = os.WriteFile(filepath.Join(tempDir, "a-valid.json"), validData, 0o644)
	_ = os.WriteFile(filepath.Join(tempDir, "z-invalid.json"), []byte("not valid json"), 0o644)

	synth := NewFileSynthesizer()
	ctx := &SynthesisContext{
		Config:      &config.Config{},
		AuthDir:     tempDir,
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}

	auths, err := synth.Synthesize(ctx)
	if err == nil || !strings.Contains(err.Error(), "z-invalid.json") {
		t.Fatalf("Synthesize() error = %v", err)
	}
	if len(auths) != 1 || auths[0].Label != "valid@example.com" {
		t.Fatalf("partial valid auths = %#v", auths)
	}
}

func TestFileSynthesizer_Synthesize_SkipsDirectories(t *testing.T) {
	tempDir := t.TempDir()

	// Create a subdirectory with a JSON file inside
	subDir := filepath.Join(tempDir, "subdir.json")
	err := os.Mkdir(subDir, 0755)
	if err != nil {
		t.Fatalf("failed to create subdir: %v", err)
	}

	// Create a valid file in root
	validData, _ := json.Marshal(map[string]any{"type": "claude"})
	_ = os.WriteFile(filepath.Join(tempDir, "valid.json"), validData, 0644)

	synth := NewFileSynthesizer()
	ctx := &SynthesisContext{
		Config:      &config.Config{},
		AuthDir:     tempDir,
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}

	auths, err := synth.Synthesize(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(auths) != 1 {
		t.Fatalf("expected 1 auth, got %d", len(auths))
	}
}

func TestFileSynthesizer_Synthesize_RelativeID(t *testing.T) {
	tempDir := t.TempDir()

	authData := map[string]any{"type": "claude"}
	data, _ := json.Marshal(authData)
	err := os.WriteFile(filepath.Join(tempDir, "my-auth.json"), data, 0644)
	if err != nil {
		t.Fatalf("failed to write auth file: %v", err)
	}

	synth := NewFileSynthesizer()
	ctx := &SynthesisContext{
		Config:      &config.Config{},
		AuthDir:     tempDir,
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}

	auths, err := synth.Synthesize(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(auths) != 1 {
		t.Fatalf("expected 1 auth, got %d", len(auths))
	}

	// ID should be relative path
	if auths[0].ID != "my-auth.json" {
		t.Errorf("expected ID my-auth.json, got %s", auths[0].ID)
	}
	if auths[0].FileName != "my-auth.json" {
		t.Errorf("expected FileName my-auth.json, got %s", auths[0].FileName)
	}
	if auths[0].EnsureIndex() == "" {
		t.Fatal("expected synthesized auth to produce a stable auth index")
	}
}

func TestFileSynthesizer_Synthesize_PrefixValidation(t *testing.T) {
	//goland:noinspection SpellCheckingInspection
	tests := []struct {
		name       string
		prefix     string
		wantPrefix string
	}{
		{"valid prefix", "myprefix", "myprefix"},
		{"prefix with slashes trimmed", "/myprefix/", "myprefix"},
		{"prefix with spaces trimmed", "  myprefix  ", "myprefix"},
		{"prefix with internal slash rejected", "my/prefix", ""},
		{"empty prefix", "", ""},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				tempDir := t.TempDir()
				authData := map[string]any{
					"type":   "claude",
					"prefix": tt.prefix,
				}
				data, _ := json.Marshal(authData)
				_ = os.WriteFile(filepath.Join(tempDir, "auth.json"), data, 0644)

				synth := NewFileSynthesizer()
				ctx := &SynthesisContext{
					Config:      &config.Config{},
					AuthDir:     tempDir,
					Now:         time.Now(),
					IDGenerator: NewStableIDGenerator(),
				}

				auths, err := synth.Synthesize(ctx)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(auths) != 1 {
					t.Fatalf("expected 1 auth, got %d", len(auths))
				}
				if auths[0].Prefix != tt.wantPrefix {
					t.Errorf("expected prefix %q, got %q", tt.wantPrefix, auths[0].Prefix)
				}
			},
		)
	}
}

func TestFileSynthesizer_Synthesize_PriorityParsing(t *testing.T) {
	tests := []struct {
		name     string
		priority any
		want     string
		hasValue bool
	}{
		{
			name:     "string with spaces",
			priority: " 10 ",
			want:     "10",
			hasValue: true,
		},
		{
			name:     "number",
			priority: 8,
			want:     "8",
			hasValue: true,
		},
		{
			name:     "invalid string",
			priority: "1x",
			hasValue: false,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				tempDir := t.TempDir()
				authData := map[string]any{
					"type":     "claude",
					"priority": tt.priority,
				}
				data, _ := json.Marshal(authData)
				errWriteFile := os.WriteFile(filepath.Join(tempDir, "auth.json"), data, 0644)
				if errWriteFile != nil {
					t.Fatalf("failed to write auth file: %v", errWriteFile)
				}

				synth := NewFileSynthesizer()
				ctx := &SynthesisContext{
					Config:      &config.Config{},
					AuthDir:     tempDir,
					Now:         time.Now(),
					IDGenerator: NewStableIDGenerator(),
				}

				auths, errSynthesize := synth.Synthesize(ctx)
				if errSynthesize != nil {
					t.Fatalf("unexpected error: %v", errSynthesize)
				}
				if len(auths) != 1 {
					t.Fatalf("expected 1 auth, got %d", len(auths))
				}

				value, ok := auths[0].Attributes["priority"]
				if tt.hasValue {
					if !ok {
						t.Fatal("expected priority attribute to be set")
					}
					if value != tt.want || auths[0].Attributes[coreauth.AttributeFilePriority] != "true" {
						t.Fatalf("file priority = %#v, want %q with file marker", auths[0].Attributes, tt.want)
					}
					return
				}
				if ok || auths[0].Attributes[coreauth.AttributeFilePriority] != "" {
					t.Fatalf("invalid priority should not be inherited: %#v", auths[0].Attributes)
				}
			},
		)
	}
}

func codexPlanJWT(t *testing.T, planType string) string {
	t.Helper()
	claims, errMarshal := json.Marshal(
		map[string]any{
			"https://api.openai.com/auth": map[string]any{
				"chatgpt_plan_type": planType,
			},
		},
	)
	if errMarshal != nil {
		t.Fatalf("marshal JWT claims: %v", errMarshal)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." +
		base64.RawURLEncoding.EncodeToString(claims) + ".signature"
}

func TestFileSynthesizerCodexPlanTypeMetadataThenJWT(t *testing.T) {
	tests := []struct {
		name     string
		metadata map[string]any
		want     string
	}{
		{
			name: "explicit metadata wins",
			metadata: map[string]any{
				"type":      "codex",
				"plan_type": " team ",
				"id_token":  codexPlanJWT(t, "free"),
			},
			want: "team",
		},
		{
			name: "JWT fallback",
			metadata: map[string]any{
				"type":     "codex",
				"id_token": codexPlanJWT(t, "plus"),
			},
			want: "plus",
		},
		{
			name: "JWT fallback preserves Promax",
			metadata: map[string]any{
				"type":     "codex",
				"id_token": codexPlanJWT(t, "promax"),
			},
			want: "promax",
		},
		{
			name: "invalid JWT defaults to free",
			metadata: map[string]any{
				"type":     "codex",
				"id_token": "invalid",
			},
			want: "free",
		},
		{
			name:     "missing plan defaults to free",
			metadata: map[string]any{"type": "codex"},
			want:     "free",
		},
	}
	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				raw, errMarshal := json.Marshal(test.metadata)
				if errMarshal != nil {
					t.Fatalf("marshal auth metadata: %v", errMarshal)
				}
				authDir := t.TempDir()
				auths, errSynthesize := SynthesizeAuthFile(
					&SynthesisContext{
						Config:  &config.Config{},
						AuthDir: authDir,
						Now:     time.Now(),
					},
					filepath.Join(authDir, "codex.json"),
					raw,
				)
				if errSynthesize != nil {
					t.Fatalf("SynthesizeAuthFile() error = %v", errSynthesize)
				}
				if len(auths) != 1 {
					t.Fatalf("SynthesizeAuthFile() auth count = %d, want 1", len(auths))
				}
				got, present := auths[0].Attributes["plan_type"]
				if !present || got != test.want {
					t.Fatalf("plan_type = %q present=%t, want %q", got, present, test.want)
				}
			},
		)
	}
}

func TestFileSynthesizer_Synthesize_OAuthExcludedModelsMerged(t *testing.T) {
	tempDir := t.TempDir()
	authData := map[string]any{
		"type":            "claude",
		"excluded_models": []string{"custom-model", "MODEL-B"},
	}
	data, _ := json.Marshal(authData)
	errWriteFile := os.WriteFile(filepath.Join(tempDir, "auth.json"), data, 0644)
	if errWriteFile != nil {
		t.Fatalf("failed to write auth file: %v", errWriteFile)
	}

	synth := NewFileSynthesizer()
	ctx := &SynthesisContext{
		Config: &config.Config{
			OAuthExcludedModels: map[string][]string{
				"claude": {"shared", "model-b"},
			},
		},
		AuthDir:     tempDir,
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}

	auths, errSynthesize := synth.Synthesize(ctx)
	if errSynthesize != nil {
		t.Fatalf("unexpected error: %v", errSynthesize)
	}
	if len(auths) != 1 {
		t.Fatalf("expected 1 auth, got %d", len(auths))
	}

	got := auths[0].Attributes["excluded_models"]
	want := "custom-model,model-b,shared"
	if got != want {
		t.Fatalf("expected excluded_models %q, got %q", want, got)
	}
}

func TestSynthesizeGeminiVirtualAuths_NilInputs(t *testing.T) {
	now := time.Now()

	if synthesizeGeminiVirtualAuths(nil, nil, now) != nil {
		t.Error("expected nil for nil primary")
	}
	if synthesizeGeminiVirtualAuths(&coreauth.Auth{}, nil, now) != nil {
		t.Error("expected nil for nil metadata")
	}
	if synthesizeGeminiVirtualAuths(nil, map[string]any{}, now) != nil {
		t.Error("expected nil for nil primary with metadata")
	}
}

func TestSynthesizeGeminiVirtualAuths_SingleProject(t *testing.T) {
	now := time.Now()
	primary := &coreauth.Auth{
		ID:       "test-id",
		Provider: "gemini-cli",
		Label:    "test@example.com",
	}
	metadata := map[string]any{
		"project_id": "single-project",
		"email":      "test@example.com",
		"type":       "gemini",
	}

	virtualAuths := synthesizeGeminiVirtualAuths(primary, metadata, now)
	if virtualAuths != nil {
		t.Error("single project should not create virtual auths")
	}
}

func TestSynthesizeGeminiVirtualAuths_MultiProject(t *testing.T) {
	now := time.Now()
	primary := &coreauth.Auth{
		ID:       "primary-id",
		Provider: "gemini-cli",
		Label:    "test@example.com",
		Prefix:   "test-prefix",
		ProxyURL: "http://proxy.local",
		Attributes: map[string]string{
			"source": "test-source",
			"path":   "/path/to/auth",
		},
	}
	metadata := map[string]any{
		"project_id":      "project-a, project-b, project-c",
		"email":           "test@example.com",
		"type":            "gemini",
		"request_retry":   2,
		"disable_cooling": true,
	}

	virtualAuths := synthesizeGeminiVirtualAuths(primary, metadata, now)

	if len(virtualAuths) != 3 {
		t.Fatalf("expected 3 virtual auths, got %d", len(virtualAuths))
	}

	// Check primary is disabled
	if !primary.Disabled {
		t.Error("expected primary to be disabled")
	}
	if primary.Status != coreauth.StatusDisabled {
		t.Errorf("expected primary status disabled, got %s", primary.Status)
	}
	if primary.Attributes["gemini_virtual_primary"] != "true" {
		t.Error("expected gemini_virtual_primary=true")
	}
	if !strings.Contains(primary.Attributes["virtual_children"], "project-a") {
		t.Error("expected virtual_children to contain project-a")
	}

	// Check virtual auths
	projectIDs := []string{"project-a", "project-b", "project-c"}
	for i, v := range virtualAuths {
		if v.Provider != "gemini-cli" {
			t.Errorf("expected provider gemini-cli, got %s", v.Provider)
		}
		if v.Status != coreauth.StatusActive {
			t.Errorf("expected status active, got %s", v.Status)
		}
		if v.Prefix != "test-prefix" {
			t.Errorf("expected prefix test-prefix, got %s", v.Prefix)
		}
		if v.ProxyURL != "http://proxy.local" {
			//goland:noinspection HttpUrlsUsage
			t.Errorf("expected proxy_url http://proxy.local, got %s", v.ProxyURL)
		}
		if vv, ok := v.Metadata["disable_cooling"].(bool); !ok || !vv {
			t.Errorf("expected disable_cooling true, got %v", v.Metadata["disable_cooling"])
		}
		if vv, ok := v.Metadata["request_retry"].(int); !ok || vv != 2 {
			t.Errorf("expected request_retry 2, got %v", v.Metadata["request_retry"])
		}
		if v.Attributes["runtime_only"] != "true" {
			t.Error("expected runtime_only=true")
		}
		if v.Attributes["gemini_virtual_parent"] != "primary-id" {
			t.Errorf("expected gemini_virtual_parent=primary-id, got %s", v.Attributes["gemini_virtual_parent"])
		}
		if v.Attributes["gemini_virtual_project"] != projectIDs[i] {
			t.Errorf(
				"expected gemini_virtual_project=%s, got %s",
				projectIDs[i],
				v.Attributes["gemini_virtual_project"],
			)
		}
		if !strings.Contains(v.Label, "["+projectIDs[i]+"]") {
			t.Errorf("expected label to contain [%s], got %s", projectIDs[i], v.Label)
		}
	}
}

func TestSynthesizeGeminiVirtualAuths_EmptyProviderAndLabel(t *testing.T) {
	now := time.Now()
	// Test with empty Provider and Label to cover fallback branches
	primary := &coreauth.Auth{
		ID:         "primary-id",
		Provider:   "", // empty provider - should default to gemini-cli
		Label:      "", // empty label - should default to provider
		Attributes: map[string]string{},
	}
	metadata := map[string]any{
		"project_id": "proj-a, proj-b",
		"email":      "user@example.com",
		"type":       "gemini",
	}

	virtualAuths := synthesizeGeminiVirtualAuths(primary, metadata, now)

	if len(virtualAuths) != 2 {
		t.Fatalf("expected 2 virtual auths, got %d", len(virtualAuths))
	}

	// Check that empty provider defaults to gemini-cli
	if virtualAuths[0].Provider != "gemini-cli" {
		t.Errorf("expected provider gemini-cli (default), got %s", virtualAuths[0].Provider)
	}
	// Check that empty label defaults to provider
	if !strings.Contains(virtualAuths[0].Label, "gemini-cli") {
		t.Errorf("expected label to contain gemini-cli, got %s", virtualAuths[0].Label)
	}
}

func TestSynthesizeGeminiVirtualAuths_NilPrimaryAttributes(t *testing.T) {
	now := time.Now()
	primary := &coreauth.Auth{
		ID:         "primary-id",
		Provider:   "gemini-cli",
		Label:      "test@example.com",
		Attributes: nil, // nil attributes
	}
	metadata := map[string]any{
		"project_id": "proj-a, proj-b",
		"email":      "test@example.com",
		"type":       "gemini",
	}

	virtualAuths := synthesizeGeminiVirtualAuths(primary, metadata, now)

	if len(virtualAuths) != 2 {
		t.Fatalf("expected 2 virtual auths, got %d", len(virtualAuths))
	}
	// Nil attributes should be initialized
	if primary.Attributes == nil {
		t.Error("expected primary.Attributes to be initialized")
	}
	if primary.Attributes["gemini_virtual_primary"] != "true" {
		t.Error("expected gemini_virtual_primary=true")
	}
}

func TestSplitGeminiProjectIDs(t *testing.T) {
	tests := []struct {
		name     string
		metadata map[string]any
		want     []string
	}{
		{
			name:     "single project",
			metadata: map[string]any{"project_id": "proj-a"},
			want:     []string{"proj-a"},
		},
		{
			name:     "multiple projects",
			metadata: map[string]any{"project_id": "proj-a, proj-b, proj-c"},
			want:     []string{"proj-a", "proj-b", "proj-c"},
		},
		{
			name:     "with duplicates",
			metadata: map[string]any{"project_id": "proj-a, proj-b, proj-a"},
			want:     []string{"proj-a", "proj-b"},
		},
		{
			name:     "with empty parts",
			metadata: map[string]any{"project_id": "proj-a, , proj-b, "},
			want:     []string{"proj-a", "proj-b"},
		},
		{
			name:     "empty project_id",
			metadata: map[string]any{"project_id": ""},
			want:     nil,
		},
		{
			name:     "no project_id",
			metadata: map[string]any{},
			want:     nil,
		},
		{
			name:     "whitespace only",
			metadata: map[string]any{"project_id": "   "},
			want:     nil,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				got := splitGeminiProjectIDs(tt.metadata)
				if len(got) != len(tt.want) {
					t.Fatalf("expected %v, got %v", tt.want, got)
				}
				for i := range got {
					if got[i] != tt.want[i] {
						t.Errorf("expected %v, got %v", tt.want, got)
						break
					}
				}
			},
		)
	}
}

func TestFileSynthesizer_Synthesize_MultiProjectGemini(t *testing.T) {
	tempDir := t.TempDir()

	// Create a Gemini auth file with multiple projects
	authData := map[string]any{
		"type":       "gemini",
		"email":      "multi@example.com",
		"project_id": "project-a, project-b, project-c",
		"priority":   " 10 ",
		"note":       " shared account ",
	}
	data, _ := json.Marshal(authData)
	err := os.WriteFile(filepath.Join(tempDir, "gemini-multi.json"), data, 0644)
	if err != nil {
		t.Fatalf("failed to write auth file: %v", err)
	}

	synth := NewFileSynthesizer()
	ctx := &SynthesisContext{
		Config:      &config.Config{},
		AuthDir:     tempDir,
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}

	auths, err := synth.Synthesize(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Should have 4 auths: 1 primary (disabled) + 3 virtual auths
	if len(auths) != 4 {
		t.Fatalf("expected 4 auths (1 primary + 3 virtual auths), got %d", len(auths))
	}

	// First auth should be the primary (disabled)
	primary := auths[0]
	if !primary.Disabled {
		t.Error("expected primary to be disabled")
	}
	if primary.Status != coreauth.StatusDisabled {
		t.Errorf("expected primary status disabled, got %s", primary.Status)
	}
	if gotPriority := primary.Attributes["priority"]; gotPriority != "10" {
		t.Errorf("expected primary priority 10, got %q", gotPriority)
	}

	// Remaining auths should be virtual auths
	for i := 1; i < 4; i++ {
		v := auths[i]
		if v.Status != coreauth.StatusActive {
			t.Errorf("expected virtual %d to be active, got %s", i, v.Status)
		}
		if v.Attributes["gemini_virtual_parent"] != primary.ID {
			t.Errorf(
				"expected virtual %d parent to be %s, got %s",
				i,
				primary.ID,
				v.Attributes["gemini_virtual_parent"],
			)
		}
		if gotPriority := v.Attributes["priority"]; gotPriority != "10" {
			t.Errorf("expected virtual %d priority 10, got %q", i, gotPriority)
		}
		if gotNote := v.Metadata["note"]; gotNote != "shared account" {
			t.Errorf("expected virtual %d note shared account, got %#v", i, gotNote)
		}
	}
}

func TestBuildGeminiVirtualID(t *testing.T) {
	tests := []struct {
		name      string
		baseID    string
		projectID string
		want      string
	}{
		{
			name:      "basic",
			baseID:    "auth.json",
			projectID: "my-project",
			want:      "auth.json::my-project",
		},
		{
			name:      "with slashes",
			baseID:    "path/to/auth.json",
			projectID: "project/with/slashes",
			want:      "path/to/auth.json::project_with_slashes",
		},
		{
			name:      "with spaces",
			baseID:    "auth.json",
			projectID: "my project",
			want:      "auth.json::my_project",
		},
		{
			name:      "empty project",
			baseID:    "auth.json",
			projectID: "",
			want:      "auth.json::project",
		},
		{
			name:      "whitespace project",
			baseID:    "auth.json",
			projectID: "   ",
			want:      "auth.json::project",
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				got := buildGeminiVirtualID(tt.baseID, tt.projectID)
				if got != tt.want {
					t.Errorf("expected %q, got %q", tt.want, got)
				}
			},
		)
	}
}

type multiAuthParserFunc func(
	context.Context,
	pluginapi.AuthParseRequest,
) ([]*coreauth.Auth, bool, error)

func (f multiAuthParserFunc) ParseAuth(
	context.Context,
	pluginapi.AuthParseRequest,
) (*coreauth.Auth, bool, error) {
	return nil, false, nil
}

func (f multiAuthParserFunc) ParseAuths(
	ctx context.Context,
	req pluginapi.AuthParseRequest,
) ([]*coreauth.Auth, bool, error) {
	return f(ctx, req)
}

func TestSynthesizeAuthFileRejectsInvalidSourceWeightBeforePluginParser(t *testing.T) {
	called := false
	ctx := &SynthesisContext{
		Config:  &config.Config{},
		AuthDir: t.TempDir(),
		Now:     time.Now(),
		PluginAuthParser: multiAuthParserFunc(
			func(
				context.Context,
				pluginapi.AuthParseRequest,
			) ([]*coreauth.Auth, bool, error) {
				called = true
				return []*coreauth.Auth{{ID: "plugin-a", Provider: "plugin"}}, true, nil
			},
		),
	}
	fullPath := filepath.Join(ctx.AuthDir, "plugin.json")

	if _, errSynthesize := SynthesizeAuthFile(
		ctx,
		fullPath,
		[]byte(`{"type":"plugin","weight":1.5}`),
	); errSynthesize == nil {
		t.Fatal("SynthesizeAuthFile() error = nil, want invalid source weight error")
	}
	if called {
		t.Fatal("plugin parser called for invalid source weight")
	}
}

func TestSynthesizeAuthFileFiltersInvalidPluginChildWeight(t *testing.T) {
	tempDir := t.TempDir()
	fullPath := filepath.Join(tempDir, "plugin.json")
	ctx := &SynthesisContext{
		Config:  &config.Config{},
		AuthDir: tempDir,
		Now:     time.Now(),
		PluginAuthParser: multiAuthParserFunc(
			func(
				context.Context,
				pluginapi.AuthParseRequest,
			) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{
					{ID: "invalid", Provider: "plugin", Metadata: map[string]any{"weight": 1.5}},
					{ID: "valid", Provider: "plugin"},
				}, true, nil
			},
		),
	}

	auths, errSynthesize := SynthesizeAuthFile(
		ctx,
		fullPath,
		[]byte(`{"type":"plugin","weight":4}`),
	)
	if errSynthesize != nil || len(auths) != 1 {
		t.Fatalf("SynthesizeAuthFile() len=%d err=%v", len(auths), errSynthesize)
	}
	if auths[0].ID != "valid" || auths[0].Attributes[coreauth.AttributeWeight] != "4" {
		t.Fatalf("filtered auth = %#v, want valid child with source weight", auths[0])
	}
}

type filePriorityTestStorage struct{ metadata map[string]any }

func (*filePriorityTestStorage) SaveTokenToFile(string) error { return nil }

func (storage *filePriorityTestStorage) SetMetadata(metadata map[string]any) {
	storage.metadata = metadata
}

func TestSynthesizeAuthFileOriginalPluginMultiAuthInputs(t *testing.T) {
	for _, tc := range []struct {
		name, provider, fileName, raw string
		disabled, empty               bool
	}{
		{
			"expanded", "gemini-cli", "geminicli.json",
			`{"type":"gemini-cli","excluded_models":["model-a"],"headers":{"X-Test":"value"}}`, false, false,
		},
		{"source disabled", "gemini-cli", "geminicli.json", `{"type":"gemini-cli","disabled":true}`, true, false},
		{"handled empty", "codex", "codex.json", `{"type":"codex","access_token":"token"}`, false, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				authDir := t.TempDir()
				path := filepath.Join(authDir, tc.fileName)
				ctx := &SynthesisContext{
					Config: &config.Config{}, AuthDir: authDir,
					Now: time.Date(2026, 6, 21, 0, 0, 0, 0, time.UTC),
					PluginAuthParser: multiAuthParserFunc(
						func(
							_ context.Context, req pluginapi.AuthParseRequest,
						) ([]*coreauth.Auth, bool, error) {
							if req.Provider != tc.provider || req.Path != path || req.FileName != tc.fileName ||
								string(req.RawJSON) != tc.raw {
								t.Fatalf("file context changed: %#v", req)
							}
							if tc.empty {
								return nil, true, nil
							}
							return []*coreauth.Auth{
								{
									ID: "geminicli.json", Provider: "gemini-cli", Metadata: map[string]any{
										"type": "gemini-cli", "headers": map[string]any{"X-Test": "value"},
									},
								},
								nil,
								{
									ID: "geminicli-project-a.json", Provider: "gemini-cli", Metadata: map[string]any{
										"type": "gemini-cli", "project_id": "project-a",
										"headers": map[string]any{"X-Test": "value"},
									},
								},
							}, true, nil
						},
					),
				}
				auths, err := SynthesizeAuthFile(ctx, path, []byte(tc.raw))
				if err != nil {
					t.Fatal(err)
				}
				if tc.empty {
					if len(auths) != 0 {
						t.Fatalf("handled empty fell back to built-in parsing: %#v", auths)
					}
					return
				}
				if len(auths) != 2 {
					t.Fatalf("expanded auth count = %d", len(auths))
				}
				for _, auth := range auths {
					if !coreauth.IsPluginVirtualAuth(auth) ||
						auth.Attributes[coreauth.AttributeVirtualSource] !=
							path ||
						auth.Attributes[coreauth.AttributePath] != path ||
						auth.Attributes[coreauth.AttributeSource] != path ||
						auth.Attributes["header:X-Test"] != "value" ||
						auth.Attributes["auth_kind"] != "oauth" {
						t.Fatalf("auth %s source/header context = %#v", auth.ID, auth.Attributes)
					}
					if tc.disabled &&
						(!auth.Disabled ||
							auth.Status !=
								coreauth.StatusDisabled ||
							auth.Metadata["disabled"] !=
								true) {
						t.Fatalf("auth %s disabled state = %#v", auth.ID, auth)
					}
				}
				if auths[0].EnsureIndex() == "" || auths[0].EnsureIndex() == auths[1].EnsureIndex() ||
					auths[1].ID != "geminicli-project-a.json" || auths[1].Metadata["project_id"] != "project-a" {
					t.Fatalf("expanded identity/project changed: %#v", auths)
				}
			},
		)
	}
}

func TestSynthesizeAuthFileExpandsPluginMultiAuths(t *testing.T) {
	tempDir := t.TempDir()
	fullPath := filepath.Join(tempDir, "plugin.json")
	raw := []byte((`{"type":"plugin","priority":11,"excluded_models":["model-a"],"proxy-ur` +
		`l":"http://proxy.test","headers":{"X-Test":"value"},"model_aliases":[{` +
		`"name":"real","alias":"short","fork":true}],"request_scoped_errors":[{` +
		`"status":429,"match":["quota"],"action":"stop"}]}`))
	storage := &filePriorityTestStorage{}
	ctx := &SynthesisContext{
		Config:  &config.Config{},
		AuthDir: tempDir,
		Now:     time.Date(2026, 6, 21, 0, 0, 0, 0, time.UTC),
		PluginAuthParser: multiAuthParserFunc(
			func(
				_ context.Context,
				req pluginapi.AuthParseRequest,
			) ([]*coreauth.Auth, bool, error) {
				if req.Provider != "plugin" || req.Path != fullPath || req.FileName != "plugin.json" {
					t.Fatalf("ParseAuths request = %#v", req)
				}
				return []*coreauth.Auth{
					{
						ID:       "plugin-a",
						Provider: "plugin",
						FileName: req.FileName,
						Storage:  storage,
						Attributes: map[string]string{
							"priority":      "3",
							"model_aliases": `[{"name":"real","alias":"plugin-default"}]`,
						},
						Metadata: map[string]any{
							"type": "plugin", "request-retry": 2,
							"headers": map[string]any{"X-Test": "value"},
						},
					},
					nil,
					{
						ID:       "plugin-b",
						Provider: "plugin",
						FileName: req.FileName,
						Metadata: map[string]any{
							"type": "plugin", "account": "b", "headers": map[string]any{"X-Test": "value"},
						},
					},
				}, true, nil
			},
		),
	}

	auths, errSynthesize := SynthesizeAuthFile(ctx, fullPath, raw)
	if errSynthesize != nil {
		t.Fatal(errSynthesize)
	}
	if len(auths) != 2 {
		t.Fatalf("SynthesizeAuthFile() len = %d, want 2", len(auths))
	}
	for _, auth := range auths {
		if !coreauth.IsPluginVirtualAuth(auth) {
			t.Fatalf("auth %s missing plugin virtual marker", auth.ID)
		}
		if auth.Attributes[coreauth.AttributeVirtualSource] != fullPath ||
			auth.Attributes[coreauth.AttributePath] != fullPath ||
			auth.Attributes[coreauth.AttributeSource] != fullPath {
			t.Fatalf("auth %s source attributes = %#v", auth.ID, auth.Attributes)
		}
		if auth.Attributes[coreauth.PersistedSHA256Attribute] == "" ||
			auth.Attributes[coreauth.PersistedReadAtAttribute] == "" {
			t.Fatalf("auth %s missing persisted source identity: %#v", auth.ID, auth.Attributes)
		}
		aliases := coreauth.OAuthModelAliasesFromAttributes(auth.Attributes)
		if len(aliases) != 1 || aliases[0].Alias != "short" {
			t.Fatalf("plugin %s model aliases = %#v", auth.ID, aliases)
		}
		if auth.ID == "plugin-a" {
			defaults := coreauth.PluginOAuthModelAliasDefaults(auth)
			if len(defaults) != 1 || defaults[0].Alias != "plugin-default" {
				t.Fatalf("plugin default aliases = %#v", defaults)
			}
		}
		if _, present := auth.Metadata["request_scoped_errors"]; !present {
			t.Fatalf("plugin %s lost source request rules", auth.ID)
		}
		if auth.Attributes["header:X-Test"] != "value" || auth.Attributes["auth_kind"] != "oauth" ||
			auth.ProxyURL != "http://proxy.test" {
			t.Fatalf(
				"auth %s inherited values: attributes=%#v proxy=%q",
				auth.ID,
				auth.Attributes,
				auth.ProxyURL,
			)
		}
	}
	for _, auth := range auths {
		if auth.Attributes["priority"] != "11" || auth.Attributes[coreauth.AttributeFilePriority] != "true" {
			t.Fatalf("plugin %s did not inherit file priority: %#v", auth.ID, auth.Attributes)
		}
	}
	if storage.metadata["priority"] != float64(11) {
		t.Fatalf("plugin storage did not receive file priority: %#v", storage.metadata)
	}
	if auths[0].EnsureIndex() == "" || auths[0].EnsureIndex() == auths[1].EnsureIndex() {
		t.Fatalf("plugin indexes = %q/%q", auths[0].EnsureIndex(), auths[1].EnsureIndex())
	}
	if auths[0].Metadata["request_retry"] != 2 {
		t.Fatalf("canonical child metadata = %#v", auths[0].Metadata)
	}
	if _, legacy := auths[0].Metadata["request-retry"]; legacy {
		t.Fatalf("legacy child metadata was retained: %#v", auths[0].Metadata)
	}
}

func TestSynthesizeAuthFileAppliesSourceDisabledToPluginMultiAuths(t *testing.T) {
	tempDir := t.TempDir()
	fullPath := filepath.Join(tempDir, "plugin.json")
	ctx := &SynthesisContext{
		Config:  &config.Config{},
		AuthDir: tempDir,
		Now:     time.Date(2026, 6, 21, 0, 0, 0, 0, time.UTC),
		PluginAuthParser: multiAuthParserFunc(
			func(
				context.Context,
				pluginapi.AuthParseRequest,
			) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{
					{ID: "plugin-a", Provider: "plugin", Metadata: map[string]any{"type": "plugin"}},
					{ID: "plugin-b", Provider: "plugin", Metadata: map[string]any{"type": "plugin"}},
				}, true, nil
			},
		),
	}
	auths, errSynthesize := SynthesizeAuthFile(ctx, fullPath, []byte(`{"type":"plugin","disabled":true}`))
	if errSynthesize != nil {
		t.Fatal(errSynthesize)
	}
	if len(auths) != 2 {
		t.Fatalf("SynthesizeAuthFile() len = %d, want 2", len(auths))
	}
	for _, auth := range auths {
		if !auth.Disabled || auth.Status != coreauth.StatusDisabled {
			t.Fatalf("auth %s disabled/status = %t/%s", auth.ID, auth.Disabled, auth.Status)
		}
		if disabled, _ := auth.Metadata["disabled"].(bool); !disabled {
			t.Fatalf("auth %s metadata disabled = %#v", auth.ID, auth.Metadata["disabled"])
		}
	}
}

func TestSynthesizeAuthFilePluginHandledEmptyAndDuplicateIDs(t *testing.T) {
	tempDir := t.TempDir()
	fullPath := filepath.Join(tempDir, "plugin.json")
	raw := []byte(`{"type":"plugin"}`)

	emptyContext := &SynthesisContext{
		Config:  &config.Config{},
		AuthDir: tempDir,
		Now:     time.Now(),
		PluginAuthParser: multiAuthParserFunc(
			func(
				context.Context,
				pluginapi.AuthParseRequest,
			) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{}, true, nil
			},
		),
	}
	auths, errSynthesize := SynthesizeAuthFile(emptyContext, fullPath, raw)
	if errSynthesize != nil || len(auths) != 0 {
		t.Fatalf("handled empty auths = %#v err=%v", auths, errSynthesize)
	}

	duplicateContext := &SynthesisContext{
		Config:  &config.Config{},
		AuthDir: tempDir,
		Now:     time.Now(),
		PluginAuthParser: multiAuthParserFunc(
			func(
				context.Context,
				pluginapi.AuthParseRequest,
			) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{
					{ID: "duplicate", Provider: "plugin"},
					{ID: "duplicate", Provider: "plugin"},
				}, true, nil
			},
		),
	}
	if _, errSynthesize = SynthesizeAuthFile(duplicateContext, fullPath, raw); errSynthesize == nil ||
		!strings.Contains(errSynthesize.Error(), "duplicate auth id") {
		t.Fatalf("duplicate IDs error = %v", errSynthesize)
	}
}
