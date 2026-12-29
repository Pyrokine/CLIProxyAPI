package diff

import (
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
)

func TestBuildConfigChangeDetailsClientCodexEnableApplyPatch(t *testing.T) {
	oldCfg, newCfg := &config.Config{}, &config.Config{}
	newCfg.Client.Codex.EnableApplyPatch = true
	for _, tc := range []struct {
		old, new *config.Config
		want     string
	}{
		{oldCfg, newCfg, "client.codex.enable-apply-patch: false -> true"},
		{newCfg, oldCfg, "client.codex.enable-apply-patch: true -> false"},
	} {
		changes := BuildConfigChangeDetails(tc.old, tc.new)
		if len(changes) != 1 || changes[0] != tc.want {
			t.Fatalf("changes = %v, want [%s]", changes, tc.want)
		}
	}
	if changes := BuildConfigChangeDetails(newCfg, newCfg); len(changes) != 0 {
		t.Fatalf("unchanged client setting produced changes: %v", changes)
	}
}

func TestConfigDiffClaudeServerSideFallback(t *testing.T) {
	for _, initial := range []string{"", "claude:\n  server-side-fallback: false\n"} {
		off, err := config.ParseConfigBytes([]byte("port: 8317\n" + initial))
		if err != nil || off.Claude.ServerSideFallback {
			t.Fatalf("default/false config %#v, parse error %v", off, err)
		}
		on, err := config.ParseConfigBytes([]byte("port: 8317\nclaude:\n  server-side-fallback: true\n"))
		if err != nil || !on.Claude.ServerSideFallback {
			t.Fatalf("true config %#v, parse error %v", on, err)
		}
		expectContains(t, BuildConfigChangeDetails(off, on), "claude.server-side-fallback: false -> true")
		expectContains(t, BuildConfigChangeDetails(on, off), "claude.server-side-fallback: true -> false")
		if changes := BuildConfigChangeDetails(off, off); len(changes) != 0 {
			t.Fatalf("unchanged config reported %v", changes)
		}
	}
}

func TestConfigDiffClaudeNativeToolSearch(t *testing.T) {
	const key = "synthetic-diff-key"
	const baseline = "claude-api-key:\n  - api-key: " + key + "\n"
	oldCfg, err := config.ParseConfigBytes([]byte(baseline))
	if err != nil {
		t.Fatal(err)
	}
	newCfg, err := config.ParseConfigBytes(
		[]byte(baseline + "    native-tool-search: false\nclaude:\n  tool-search: true\n"),
	)
	if err != nil {
		t.Fatal(err)
	}
	changes := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, changes, "claude.tool-search: false -> true")
	expectContains(t, changes, "claude[0].native-tool-search: inherit -> false")
	if strings.Contains(strings.Join(changes, "\n"), key) {
		t.Fatal("tool search change log exposed the credential")
	}
}

func TestBuildConfigChangeDetailsIncludesPayloadChanges(t *testing.T) {
	oldCfg := &config.Config{}
	newCfg := &config.Config{
		Payload: config.PayloadConfig{
			Default: []config.PayloadRule{{Params: map[string]any{"temperature": 0.1}}},
			Filter:  []config.PayloadFilterRule{{Params: []string{"tools"}}},
		},
	}

	changes := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, changes, "payload.default: updated (0 -> 1 rules)")
	expectContains(t, changes, "payload.filter: updated (0 -> 1 rules)")
}

func TestBuildConfigChangeDetails(t *testing.T) {
	//goland:noinspection SpellCheckingInspection
	oldCfg := &config.Config{
		Port:    8080,
		AuthDir: "/tmp/auth-old",
		GeminiKey: []config.GeminiKey{
			{APIKey: "old", BaseURL: "http://old", ExcludedModels: []string{"old-model"}},
		},
		RemoteManagement: config.RemoteManagement{
			AllowRemote:           false,
			SecretKey:             "old",
			DisableControlPanel:   false,
			PanelGitHubRepository: "repo-old",
		},
		OAuthExcludedModels: map[string][]string{
			"providerA": {"m1"},
		},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name: "compat-a",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{
					{APIKey: "k1"},
				},
				Models: []config.OpenAICompatibilityModel{{Name: "m1"}},
			},
		},
	}

	//goland:noinspection SpellCheckingInspection
	newCfg := &config.Config{
		Port:    9090,
		AuthDir: "/tmp/auth-new",
		GeminiKey: []config.GeminiKey{
			{APIKey: "old", BaseURL: "http://old", ExcludedModels: []string{"old-model", "extra"}},
		},
		RemoteManagement: config.RemoteManagement{
			AllowRemote:           true,
			SecretKey:             "new",
			DisableControlPanel:   true,
			PanelGitHubRepository: "repo-new",
		},
		OAuthExcludedModels: map[string][]string{
			"providerA": {"m1", "m2"},
			"providerB": {"x"},
		},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name: "compat-a",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{
					{APIKey: "k1"},
				},
				Models: []config.OpenAICompatibilityModel{{Name: "m1"}, {Name: "m2"}},
			},
			{
				Name: "compat-b",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{
					{APIKey: "k2"},
				},
			},
		},
	}

	details := BuildConfigChangeDetails(oldCfg, newCfg)

	expectContains(t, details, "port: 8080 -> 9090")
	expectContains(t, details, "auth-dir: /tmp/auth-old -> /tmp/auth-new")
	expectContains(t, details, "gemini[0].excluded-models: updated (1 -> 2 entries)")
	expectContains(t, details, "remote-management.allow-remote: false -> true")
	expectContains(t, details, "remote-management.secret-key: updated")
	expectContains(t, details, "oauth-excluded-models[providera]: updated (1 -> 2 entries)")
	expectContains(t, details, "oauth-excluded-models[providerb]: added (1 entries)")
	expectContains(t, details, "openai-compatibility:")
	expectContains(t, details, "  provider added: compat-b (api-keys=1, models=0)")
	expectContains(t, details, "  provider updated: compat-a (models 1 -> 2)")
}

func TestBuildConfigChangeDetails_NoChanges(t *testing.T) {
	cfg := &config.Config{
		Port: 8080,
	}
	if details := BuildConfigChangeDetails(cfg, cfg); len(details) != 0 {
		t.Fatalf("expected no change entries, got %v", details)
	}
}

func TestBuildConfigChangeDetailsCodexLiveMediaRelay(t *testing.T) {
	oldCfg := &config.Config{
		Codex: config.CodexConfig{
			LiveMediaRelay: config.CodexLiveMediaRelayConfig{
				Enabled:     false,
				MaxSessions: 16,
				ICEServers: []config.CodexLiveICEServer{
					{
						URLs:       []string{"turn:old.example.com"},
						Username:   "old-user",
						Credential: "old-secret",
					},
				},
			},
		},
	}
	newCfg := &config.Config{
		Codex: config.CodexConfig{
			LiveMediaRelay: config.CodexLiveMediaRelayConfig{
				Enabled:                 true,
				MaxSessions:             32,
				DisablePrivateRemoteIPs: true,
				PublicIP:                "203.0.113.10",
				UDPPortMin:              40000,
				UDPPortMax:              40063,
				ICEServers: []config.CodexLiveICEServer{
					{
						URLs:       []string{"turn:new.example.com"},
						Username:   "new-user",
						Credential: "new-secret",
					},
				},
			},
		},
	}

	details := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, details, "codex.live-media-relay.enabled: false -> true")
	expectContains(t, details, "codex.live-media-relay.max-sessions: 16 -> 32")
	expectContains(t, details, "codex.live-media-relay.disable-private-remote-ips: false -> true")
	expectContains(t, details, "codex.live-media-relay.public-ip: <none> -> 203.0.113.10")
	expectContains(t, details, "codex.live-media-relay.udp-port-min: 0 -> 40000")
	expectContains(t, details, "codex.live-media-relay.udp-port-max: 0 -> 40063")
	expectContains(t, details, "codex.live-media-relay.ice-servers: updated (1 -> 1 entries, credentials redacted)")
	joined := strings.Join(details, "\n")
	for _, secret := range []string{"old-secret", "new-secret", "old-user", "new-user"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("config change details leaked %q: %s", secret, joined)
		}
	}
}

func TestBuildConfigChangeDetailsRedactsEndpointURLs(t *testing.T) {
	oldCfg := &config.Config{
		GeminiKey: []config.GeminiKey{{BaseURL: "https://old-user:old-pass@old.example/v1?token=old-token"}},
		RemoteManagement: config.RemoteManagement{
			PanelGitHubRepository: "https://old-user:old-pass@old-panel.example/private?token=old-token",
			CPAGitHubRepository:   "https://old-user:old-pass@old-cpa.example/private?token=old-token",
		},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				BaseURL: "https://old-user:old-pass@old-compat.example/v1?token=old-token",
			},
		},
	}
	newCfg := &config.Config{
		GeminiKey: []config.GeminiKey{{BaseURL: "https://new-user:new-pass@new.example/v1?token=new-token"}},
		RemoteManagement: config.RemoteManagement{
			PanelGitHubRepository: "https://new-user:new-pass@new-panel.example/private?token=new-token",
			CPAGitHubRepository:   "https://new-user:new-pass@new-cpa.example/private?token=new-token",
		},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				BaseURL: "https://new-user:new-pass@new-compat.example/v1?token=new-token",
			},
		},
	}

	details := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, details, "  provider removed: https://old-compat.example (api-keys=0, models=0)")
	expectContains(t, details, "  provider added: https://new-compat.example (api-keys=0, models=0)")
	expectContains(t, details, "gemini[0].base-url: https://old.example -> https://new.example")
	expectContains(
		t,
		details,
		"remote-management.panel-github-repository: https://old-panel.example -> https://new-panel.example",
	)
	expectContains(
		t,
		details,
		"remote-management.cpa-github-repository: https://old-cpa.example -> https://new-cpa.example",
	)
	joined := strings.Join(details, "\n")
	for _, sensitive := range []string{
		"old-user", "new-user", "old-pass", "new-pass", "old-token", "new-token", "/private", "/v1",
	} {
		if strings.Contains(joined, sensitive) {
			t.Fatalf("config change details leaked %q: %s", sensitive, joined)
		}
	}
}

func TestBuildConfigChangeDetails_GeminiVertexHeadersAndForceMappings(t *testing.T) {
	oldCfg := &config.Config{
		GeminiKey: []config.GeminiKey{
			{APIKey: "g1", Headers: map[string]string{"H": "1"}, ExcludedModels: []string{"a"}},
		},
		VertexCompatAPIKey: []config.VertexCompatKey{
			{APIKey: "v1", BaseURL: "http://v-old", Models: []config.VertexCompatModel{{Name: "m1"}}},
		},
	}
	newCfg := &config.Config{
		GeminiKey: []config.GeminiKey{
			{APIKey: "g1", Headers: map[string]string{"H": "2"}, ExcludedModels: []string{"a", "b"}},
		},
		VertexCompatAPIKey: []config.VertexCompatKey{
			{APIKey: "v1", BaseURL: "http://v-new", Models: []config.VertexCompatModel{{Name: "m1"}, {Name: "m2"}}},
		},
	}

	details := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, details, "gemini[0].headers: updated")
	expectContains(t, details, "gemini[0].excluded-models: updated (1 -> 2 entries)")
}

func TestBuildConfigChangeDetails_ModelPrefixes(t *testing.T) {
	//goland:noinspection HttpUrlsUsage
	oldCfg := &config.Config{
		GeminiKey: []config.GeminiKey{
			{APIKey: "g1", Prefix: "old-g", BaseURL: "http://g", ProxyURL: "http://gp"},
		},
		ClaudeKey: []config.ClaudeKey{
			{APIKey: "c1", Prefix: "old-c", BaseURL: "http://c", ProxyURL: "http://cp"},
		},
		CodexKey: []config.CodexKey{
			{APIKey: "x1", Prefix: "old-x", BaseURL: "http://x", ProxyURL: "http://xp"},
		},
		VertexCompatAPIKey: []config.VertexCompatKey{
			{APIKey: "v1", Prefix: "old-v", BaseURL: "http://v", ProxyURL: "http://vp"},
		},
	}
	//goland:noinspection HttpUrlsUsage
	newCfg := &config.Config{
		GeminiKey: []config.GeminiKey{
			{APIKey: "g1", Prefix: "new-g", BaseURL: "http://g", ProxyURL: "http://gp"},
		},
		ClaudeKey: []config.ClaudeKey{
			{APIKey: "c1", Prefix: "new-c", BaseURL: "http://c", ProxyURL: "http://cp"},
		},
		CodexKey: []config.CodexKey{
			{APIKey: "x1", Prefix: "new-x", BaseURL: "http://x", ProxyURL: "http://xp"},
		},
		VertexCompatAPIKey: []config.VertexCompatKey{
			{APIKey: "v1", Prefix: "new-v", BaseURL: "http://v", ProxyURL: "http://vp"},
		},
	}

	changes := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, changes, "gemini[0].prefix: old-g -> new-g")
	expectContains(t, changes, "claude[0].prefix: old-c -> new-c")
	expectContains(t, changes, "codex[0].prefix: old-x -> new-x")
	expectContains(t, changes, "vertex[0].prefix: old-v -> new-v")
}

func TestBuildConfigChangeDetails_NilSafe(t *testing.T) {
	if details := BuildConfigChangeDetails(nil, &config.Config{}); len(details) != 0 {
		t.Fatalf("expected empty change list when old nil, got %v", details)
	}
	if details := BuildConfigChangeDetails(&config.Config{}, nil); len(details) != 0 {
		t.Fatalf("expected empty change list when new nil, got %v", details)
	}
}

func TestBuildConfigChangeDetails_SecretsAndCounts(t *testing.T) {
	oldCfg := &config.Config{
		APIKeys: []string{"a"},
		RemoteManagement: config.RemoteManagement{
			SecretKey: "",
		},
	}
	newCfg := &config.Config{
		APIKeys: []string{"a", "b", "c"},
		RemoteManagement: config.RemoteManagement{
			SecretKey: "new-secret",
		},
	}

	details := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, details, "api-keys count: 1 -> 3")
	expectContains(t, details, "remote-management.secret-key: created")
}

func TestBuildConfigChangeDetailsOAuthSettingsRedacted(t *testing.T) {
	oldCfg := &config.Config{
		OAuthSettings: map[string][]config.OAuthModelSetting{
			"codex": {{Name: "internal-model", Alias: "public-alias", MaxContextLength: 8192}},
		},
	}
	newCfg := &config.Config{
		OAuthSettings: map[string][]config.OAuthModelSetting{
			"codex": {{Name: "internal-model", Alias: "private-alias", MaxContextLength: 16384}},
		},
	}
	changes := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, changes, "oauth-settings[codex]: updated (1 -> 1 entries)")
	if strings.Contains(strings.Join(changes, " "), "private-alias") {
		t.Fatal("OAuth settings diff disclosed a model alias")
	}
}

func TestBuildConfigChangeDetailsMetaKeysRedacted(t *testing.T) {
	oldCfg := &config.Config{MetaKey: []config.MetaKey{{APIKey: "LLM|old-secret"}}}
	newCfg := &config.Config{MetaKey: []config.MetaKey{{APIKey: "LLM|new-secret"}}}
	changes := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, changes, "meta-api-key entries: updated")
	if strings.Contains(strings.Join(changes, " "), "secret") {
		t.Fatal("Meta key diff disclosed API key material")
	}

	newCfg.MetaKey = append(newCfg.MetaKey, config.MetaKey{APIKey: "LLM|another-secret"})
	changes = BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, changes, "meta-api-key count: 1 -> 2")
}

func TestBuildConfigChangeDetails_FlagsAndKeys(t *testing.T) {
	oldCfg := &config.Config{
		Port:                   1000,
		AuthDir:                "/old",
		Debug:                  false,
		LoggingToFile:          false,
		UsageStatisticsEnabled: false,
		DisableCooling:         false,
		RequestRetry:           1,
		MaxRetryCredentials:    1,
		MaxRetryInterval:       1,
		WebsocketAuth:          false,
		QuotaExceeded:          config.QuotaExceeded{SwitchProject: false, SwitchPreviewModel: false},
		ClaudeKey:              []config.ClaudeKey{{APIKey: "c1"}},
		CodexKey:               []config.CodexKey{{APIKey: "x1"}},
		RemoteManagement: config.RemoteManagement{
			DisableControlPanel:   false,
			PanelGitHubRepository: "old/repo",
			SecretKey:             "old-secret",
		},
		RequestLog:                 false,
		ProxyURL:                   "http://old-proxy",
		APIKeys:                    []string{"key-1"},
		ForceModelPrefix:           false,
		NonStreamKeepAliveInterval: 0,
	}
	//goland:noinspection HttpUrlsUsage
	newCfg := &config.Config{
		Port:                   2000,
		AuthDir:                "/new",
		Debug:                  true,
		LoggingToFile:          true,
		UsageStatisticsEnabled: true,
		DisableCooling:         true,
		RequestRetry:           2,
		MaxRetryCredentials:    3,
		MaxRetryInterval:       3,
		WebsocketAuth:          true,
		QuotaExceeded:          config.QuotaExceeded{SwitchProject: true, SwitchPreviewModel: true},
		ClaudeKey: []config.ClaudeKey{
			{
				APIKey: "c1", BaseURL: "http://new", ProxyURL: "http://p", Headers: map[string]string{"H": "1"},
				ExcludedModels: []string{"a"},
			},
			{APIKey: "c2"},
		},
		CodexKey: []config.CodexKey{
			{
				APIKey: "x1", BaseURL: "http://x", ProxyURL: "http://px", Headers: map[string]string{"H": "2"},
				ExcludedModels: []string{"b"},
			},
			{APIKey: "x2"},
		},
		RemoteManagement: config.RemoteManagement{
			DisableControlPanel:   true,
			PanelGitHubRepository: "new/repo",
			SecretKey:             "",
		},
		RequestLog:                 true,
		ProxyURL:                   "http://new-proxy",
		APIKeys:                    []string{" key-1 ", "key-2"},
		ForceModelPrefix:           true,
		NonStreamKeepAliveInterval: 5,
		ClaudeCode: sdkconfig.ClaudeCodeConfig{
			DisableCloakingModelList: true,
			GPTNativeCompaction:      true,
		},
	}

	details := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, details, "debug: false -> true")
	expectContains(t, details, "logging-to-file: false -> true")
	expectContains(t, details, "usage-statistics-enabled: false -> true")
	expectContains(t, details, "disable-cooling: false -> true")
	expectContains(t, details, "request-log: false -> true")
	expectContains(t, details, "request-retry: 1 -> 2")
	expectContains(t, details, "max-retry-credentials: 1 -> 3")
	expectContains(t, details, "max-retry-interval: 1 -> 3")
	expectContains(t, details, "proxy-url: http://old-proxy -> http://new-proxy")
	expectContains(t, details, "ws-auth: false -> true")
	expectContains(t, details, "force-model-prefix: false -> true")
	expectContains(t, details, "nonstream-keepalive-interval: 0 -> 5")
	expectContains(t, details, "claude-code.disable-cloaking-model-list: false -> true")
	expectContains(t, details, "claude-code.gpt-native-compaction: false -> true")
	expectContains(t, details, "quota-exceeded.switch-project: false -> true")
	expectContains(t, details, "quota-exceeded.switch-preview-model: false -> true")
	expectContains(t, details, "api-keys count: 1 -> 2")
	expectContains(t, details, "claude-api-key count: 1 -> 2")
	expectContains(t, details, "codex-api-key count: 1 -> 2")
	expectContains(t, details, "remote-management.disable-control-panel: false -> true")
	expectContains(t, details, "remote-management.panel-github-repository: old -> new")
	expectContains(t, details, "remote-management.secret-key: deleted")
}

func TestBuildConfigChangeDetails_RemoteManagementUpdateFields(t *testing.T) {
	oldCfg := &config.Config{
		RemoteManagement: config.RemoteManagement{
			CPAGitHubRepository: "old/cpa",
			AutoCheckUpdate:     false,
			AutoUpdateCPA:       false,
			CheckInterval:       180,
		},
	}
	newCfg := &config.Config{
		RemoteManagement: config.RemoteManagement{
			CPAGitHubRepository: "new/cpa",
			AutoCheckUpdate:     true,
			AutoUpdateCPA:       true,
			CheckInterval:       60,
		},
	}

	details := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, details, "remote-management.cpa-github-repository: old -> new")
	expectContains(t, details, "remote-management.auto-check-update: false -> true")
	expectContains(t, details, "remote-management.auto-update-cpa: false -> true")
	expectContains(t, details, "remote-management.check-interval: 180 -> 60")
}

func TestBuildConfigChangeDetails_AllBranches(t *testing.T) {
	oldCfg := &config.Config{
		Port:                   1,
		AuthDir:                "/a",
		Debug:                  false,
		LoggingToFile:          false,
		UsageStatisticsEnabled: false,
		DisableCooling:         false,
		RequestRetry:           1,
		MaxRetryCredentials:    1,
		MaxRetryInterval:       1,
		WebsocketAuth:          false,
		QuotaExceeded:          config.QuotaExceeded{SwitchProject: false, SwitchPreviewModel: false},
		GeminiKey: []config.GeminiKey{
			{APIKey: "g-old", BaseURL: "http://g-old", ProxyURL: "http://gp-old", Headers: map[string]string{"A": "1"}},
		},
		ClaudeKey: []config.ClaudeKey{
			{
				APIKey: "c-old", BaseURL: "http://c-old", ProxyURL: "http://cp-old",
				Headers: map[string]string{"H": "1"}, ExcludedModels: []string{"x"},
			},
		},
		CodexKey: []config.CodexKey{
			{
				APIKey: "x-old", BaseURL: "http://x-old", ProxyURL: "http://xp-old",
				Headers: map[string]string{"H": "1"}, ExcludedModels: []string{"x"},
			},
		},
		VertexCompatAPIKey: []config.VertexCompatKey{
			{
				APIKey: "v-old", BaseURL: "http://v-old", ProxyURL: "http://vp-old",
				Headers: map[string]string{"H": "1"}, Models: []config.VertexCompatModel{{Name: "m1"}},
			},
		},
		RemoteManagement: config.RemoteManagement{
			AllowRemote:           false,
			DisableControlPanel:   false,
			PanelGitHubRepository: "old/repo",
			SecretKey:             "old",
		},
		RequestLog:          false,
		ProxyURL:            "http://old-proxy",
		APIKeys:             []string{" keyA "},
		OAuthExcludedModels: map[string][]string{"p1": {"a"}},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name: "prov-old",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{
					{APIKey: "k1"},
				},
				Models: []config.OpenAICompatibilityModel{{Name: "m1"}},
			},
		},
	}
	newCfg := &config.Config{
		Port:                   2,
		AuthDir:                "/b",
		Debug:                  true,
		LoggingToFile:          true,
		UsageStatisticsEnabled: true,
		DisableCooling:         true,
		RequestRetry:           2,
		MaxRetryCredentials:    3,
		MaxRetryInterval:       3,
		WebsocketAuth:          true,
		QuotaExceeded:          config.QuotaExceeded{SwitchProject: true, SwitchPreviewModel: true},
		GeminiKey: []config.GeminiKey{
			{
				APIKey: "g-new", BaseURL: "http://g-new", ProxyURL: "http://gp-new",
				Headers: map[string]string{"A": "2"}, ExcludedModels: []string{"x", "y"},
			},
		},
		ClaudeKey: []config.ClaudeKey{
			{
				APIKey: "c-new", BaseURL: "http://c-new", ProxyURL: "http://cp-new",
				Headers: map[string]string{"H": "2"}, ExcludedModels: []string{"x", "y"},
			},
		},
		CodexKey: []config.CodexKey{
			{
				APIKey: "x-new", BaseURL: "http://x-new", ProxyURL: "http://xp-new",
				Headers: map[string]string{"H": "2"}, ExcludedModels: []string{"x", "y"},
			},
		},
		VertexCompatAPIKey: []config.VertexCompatKey{
			{
				APIKey: "v-new", BaseURL: "http://v-new", ProxyURL: "http://vp-new",
				Headers: map[string]string{"H": "2"}, Models: []config.VertexCompatModel{{Name: "m1"}, {Name: "m2"}},
			},
		},
		RemoteManagement: config.RemoteManagement{
			AllowRemote:           true,
			DisableControlPanel:   true,
			PanelGitHubRepository: "new/repo",
			SecretKey:             "",
		},
		RequestLog:          true,
		ProxyURL:            "http://new-proxy",
		APIKeys:             []string{"keyB"},
		OAuthExcludedModels: map[string][]string{"p1": {"b", "c"}, "p2": {"d"}},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name: "prov-old",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{
					{APIKey: "k1"},
					{APIKey: "k2"},
				},
				Models: []config.OpenAICompatibilityModel{{Name: "m1"}, {Name: "m2"}},
			},
			{
				Name:          "prov-new",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "k3"}},
			},
		},
	}

	changes := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, changes, "port: 1 -> 2")
	expectContains(t, changes, "auth-dir: /a -> /b")
	expectContains(t, changes, "debug: false -> true")
	expectContains(t, changes, "logging-to-file: false -> true")
	expectContains(t, changes, "usage-statistics-enabled: false -> true")
	expectContains(t, changes, "disable-cooling: false -> true")
	expectContains(t, changes, "request-retry: 1 -> 2")
	expectContains(t, changes, "max-retry-credentials: 1 -> 3")
	expectContains(t, changes, "max-retry-interval: 1 -> 3")
	expectContains(t, changes, "proxy-url: http://old-proxy -> http://new-proxy")
	expectContains(t, changes, "ws-auth: false -> true")
	expectContains(t, changes, "quota-exceeded.switch-project: false -> true")
	expectContains(t, changes, "quota-exceeded.switch-preview-model: false -> true")
	expectContains(t, changes, "api-keys: values updated (count unchanged, redacted)")
	expectContains(t, changes, "gemini[0].base-url: http://g-old -> http://g-new")
	expectContains(t, changes, "gemini[0].proxy-url: http://gp-old -> http://gp-new")
	expectContains(t, changes, "gemini[0].api-key: updated")
	expectContains(t, changes, "gemini[0].headers: updated")
	expectContains(t, changes, "gemini[0].excluded-models: updated (0 -> 2 entries)")
	expectContains(t, changes, "claude[0].base-url: http://c-old -> http://c-new")
	expectContains(t, changes, "claude[0].proxy-url: http://cp-old -> http://cp-new")
	expectContains(t, changes, "claude[0].api-key: updated")
	expectContains(t, changes, "claude[0].headers: updated")
	expectContains(t, changes, "claude[0].excluded-models: updated (1 -> 2 entries)")
	expectContains(t, changes, "codex[0].base-url: http://x-old -> http://x-new")
	expectContains(t, changes, "codex[0].proxy-url: http://xp-old -> http://xp-new")
	expectContains(t, changes, "codex[0].api-key: updated")
	expectContains(t, changes, "codex[0].headers: updated")
	expectContains(t, changes, "codex[0].excluded-models: updated (1 -> 2 entries)")
	expectContains(t, changes, "vertex[0].base-url: http://v-old -> http://v-new")
	expectContains(t, changes, "vertex[0].proxy-url: http://vp-old -> http://vp-new")
	expectContains(t, changes, "vertex[0].api-key: updated")
	expectContains(t, changes, "vertex[0].models: updated (1 -> 2 entries)")
	expectContains(t, changes, "vertex[0].headers: updated")
	expectContains(t, changes, "oauth-excluded-models[p1]: updated (1 -> 2 entries)")
	expectContains(t, changes, "oauth-excluded-models[p2]: added (1 entries)")
	expectContains(t, changes, "remote-management.allow-remote: false -> true")
	expectContains(t, changes, "remote-management.disable-control-panel: false -> true")
	expectContains(t, changes, "remote-management.panel-github-repository: old -> new")
	expectContains(t, changes, "remote-management.secret-key: deleted")
	expectContains(t, changes, "openai-compatibility:")
}

func TestFormatProxyURL(t *testing.T) {
	//goland:noinspection HttpUrlsUsage
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: "<none>"},
		{name: "invalid", in: "http://[::1", want: "<redacted>"},
		{
			name: "fullURLRedactsUserinfoAndPath", in: "http://user:pass@example.com:8080/path?x=1#frag",
			want: "http://example.com:8080",
		},
		{
			name: "socks5RedactsUserinfoAndPath", in: "socks5://user:pass@192.168.1.1:1080/path?x=1",
			want: "socks5://192.168.1.1:1080",
		},
		{name: "socks5HostPort", in: "socks5://proxy.example.com:1080/", want: "socks5://proxy.example.com:1080"},
		{name: "hostPortNoScheme", in: "example.com:1234/path?x=1", want: "example.com:1234"},
		{name: "relativePathRedacted", in: "/just/path", want: "<redacted>"},
		{name: "schemeAndHost", in: "https://example.com", want: "https://example.com"},
	}
	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				if got := formatProxyURL(tt.in); got != tt.want {
					t.Fatalf("expected %q, got %q", tt.want, got)
				}
			},
		)
	}
}

func TestBuildConfigChangeDetails_SecretAndUpstreamUpdates(t *testing.T) {
	oldCfg := &config.Config{
		RemoteManagement: config.RemoteManagement{
			SecretKey: "old",
		},
	}
	newCfg := &config.Config{
		RemoteManagement: config.RemoteManagement{
			SecretKey: "new",
		},
	}

	changes := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, changes, "remote-management.secret-key: updated")
}

func TestBuildConfigChangeDetailsIncludesAntigravitySensitiveWords(t *testing.T) {
	changes := BuildConfigChangeDetails(
		&config.Config{Antigravity: config.AntigravityConfig{SensitiveWords: []string{"API"}}},
		&config.Config{Antigravity: config.AntigravityConfig{SensitiveWords: []string{"API", "proxy"}}},
	)
	expectContains(t, changes, "antigravity.sensitive-words: 1 -> 2")
}

func TestBuildConfigChangeDetailsIncludesAntigravityPoolAndCodexOrphanSettings(t *testing.T) {
	disabled := false
	zero := 0
	oldCfg := &config.Config{}
	newCfg := &config.Config{
		Antigravity: config.AntigravityConfig{
			ConnectionPool: config.AntigravityConnectionPoolConfig{
				Enabled:             &disabled,
				IdleConnTimeout:     "30s",
				MaxIdleConnsPerHost: &zero,
			},
		},
		Codex: config.CodexConfig{OrphanDelegationCompatibility: true},
	}
	changes := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, changes, "antigravity.connection-pool.enabled: inherit -> false")
	expectContains(t, changes, `antigravity.connection-pool.idle-conn-timeout: "" -> "30s"`)
	expectContains(t, changes, "antigravity.connection-pool.max-idle-conns-per-host: inherit -> 0")
	expectContains(t, changes, "codex.orphan-delegation-compatibility: false -> true")

	negative := -3
	changedCfg := *newCfg
	changedCfg.Antigravity.ConnectionPool.MaxIdleConnsPerHost = &negative
	changes = BuildConfigChangeDetails(newCfg, &changedCfg)
	expectContains(t, changes, "antigravity.connection-pool.max-idle-conns-per-host: 0 -> -3")
}

func TestBuildConfigChangeDetailsIncludesDevinSensitiveWords(t *testing.T) {
	changes := BuildConfigChangeDetails(
		&config.Config{Devin: config.DevinConfig{SensitiveWords: []string{"old"}}},
		&config.Config{Devin: config.DevinConfig{SensitiveWords: []string{"old", "new"}}},
	)
	expectContains(t, changes, "devin.sensitive-words: 1 -> 2")
}

func TestBuildConfigChangeDetailsIncludesXAIInjectXSearch(t *testing.T) {
	changes := BuildConfigChangeDetails(
		&config.Config{},
		&config.Config{XAI: config.XAIConfig{InjectXSearch: true}},
	)
	expectContains(t, changes, "xai.inject-x-search: false -> true")
}

func TestBuildConfigChangeDetails_CountBranches(t *testing.T) {
	oldCfg := &config.Config{}
	newCfg := &config.Config{
		GeminiKey: []config.GeminiKey{{APIKey: "g"}},
		ClaudeKey: []config.ClaudeKey{{APIKey: "c"}},
		CodexKey:  []config.CodexKey{{APIKey: "x"}},
		XAIKey:    []config.XAIKey{{APIKey: "xai", BaseURL: "https://api.x.ai/v1"}},
		VertexCompatAPIKey: []config.VertexCompatKey{
			{APIKey: "v", BaseURL: "http://v"},
		},
	}

	changes := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, changes, "gemini-api-key count: 0 -> 1")
	expectContains(t, changes, "claude-api-key count: 0 -> 1")
	expectContains(t, changes, "codex-api-key count: 0 -> 1")
	expectContains(t, changes, "xai-api-key count: 0 -> 1")
	expectContains(t, changes, "vertex-api-key count: 0 -> 1")
}

func TestTrimStrings(t *testing.T) {
	out := trimStrings([]string{" a ", "b", "  c"})
	if len(out) != 3 || out[0] != "a" || out[1] != "b" || out[2] != "c" {
		t.Fatalf("unexpected trimmed strings: %v", out)
	}
}

func TestCredentialConnectionPoolDiffRedactsConfiguration(t *testing.T) {
	const key = "synthetic-unlogged-key"
	const malformedTimeout = "synthetic-unlogged-value"
	const endpoint = "https://unlogged-endpoint.invalid/v1"
	before := &config.Config{
		VertexCompatAPIKey: []config.VertexCompatKey{{APIKey: key, BaseURL: endpoint}},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name: "fixture", BaseURL: endpoint,
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: key}},
			},
		},
	}
	after, err := config.Clone(before)
	if err != nil {
		t.Fatal(err)
	}
	after.VertexCompatAPIKey[0].ConnectionPool = &config.ProxyConnectionPoolConfig{IdleConnTimeout: malformedTimeout}
	after.OpenAICompatibility[0].ConnectionPool = &config.ProxyConnectionPoolConfig{IdleConnTimeout: "21s"}
	after.OpenAICompatibility[0].APIKeyEntries[0].ConnectionPool = &config.ProxyConnectionPoolConfig{
		Enabled: new(false),
	}
	changes := strings.Join(BuildConfigChangeDetails(before, after), "\n")
	for _, want := range []string{
		"vertex[0].connection-pool: omitted -> configured (idle=invalid, max-idle-per-host=default)",
		"connection-pool: omitted -> configured (idle=21s, max-idle-per-host=default)",
		"api-key-entry[0].connection-pool: omitted -> opted out",
	} {
		if !strings.Contains(changes, want) {
			t.Fatalf("missing %q in %q", want, changes)
		}
	}
	for _, secret := range []string{key, endpoint, malformedTimeout} {
		if strings.Contains(changes, secret) {
			t.Fatal("configuration diff logged raw pool data")
		}
	}
}
