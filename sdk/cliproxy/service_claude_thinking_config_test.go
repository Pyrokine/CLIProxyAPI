package cliproxy

import (
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	internalconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestConfiguredClaudeThinkingDisableTypeReachesRequest(t *testing.T) {
	const sonnet55, sonnet5, alias = "claude-sonnet-5-5", "claude-sonnet-5", "configured-thinking"
	levels := []string{"high", "none"}
	for _, tc := range []struct {
		name, catalogDisable string
		models               []internalconfig.ClaudeModel
		wantEffort           map[string]string
	}{
		{
			name: "catalog defaults", catalogDisable: "between_tools",
			models:     []internalconfig.ClaudeModel{{Name: sonnet55, Alias: alias}},
			wantEffort: map[string]string{sonnet55: "high"},
		},
		{
			name: "partial override", catalogDisable: "between_tools",
			models: []internalconfig.ClaudeModel{
				{Name: sonnet55, Alias: alias, Thinking: &registry.ThinkingSupport{Levels: levels}},
			},
			wantEffort: map[string]string{sonnet55: "high"},
		},
		{
			name: "explicit override", catalogDisable: "disabled",
			models: []internalconfig.ClaudeModel{
				{
					Name: sonnet55, Alias: alias,
					Thinking: &registry.ThinkingSupport{Levels: levels, DisableType: "disabled"},
				},
			},
			wantEffort: map[string]string{sonnet55: ""},
		},
		{
			name: "alias pool uses the selected model",
			models: []internalconfig.ClaudeModel{
				{Name: sonnet5, Alias: alias, Thinking: &registry.ThinkingSupport{Levels: levels}},
				{Name: sonnet55, Alias: alias, Thinking: &registry.ThinkingSupport{Levels: levels}},
			},
			wantEffort: map[string]string{sonnet5: "", sonnet55: "high"},
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				cfg := &internalconfig.Config{
					ClaudeKey: []internalconfig.ClaudeKey{
						{
							APIKey: "synthetic-claude-thinking", BaseURL: "https://claude-thinking.invalid",
							Models: tc.models,
						},
					},
				}
				auths, err := synthesizer.NewConfigSynthesizer().Synthesize(
					&synthesizer.SynthesisContext{
						Config: cfg, IDGenerator: synthesizer.NewStableIDGenerator(),
					},
				)
				if err != nil || len(auths) != 1 {
					t.Fatalf("synthesize Claude credential: %v (got %d)", err, len(auths))
				}
				auth := auths[0]
				manager := coreauth.NewManager(nil, nil, nil)
				manager.SetConfig(cfg)
				manager.SetRetryConfig(0, 0, 0)
				svc := &Service{cfg: cfg, coreManager: manager}
				svc.ensureExecutorsForAuth(auth)
				svc.registerModelsForAuthWithConfig(auth, cfg)
				catalog := registry.GetGlobalRegistry()
				t.Cleanup(func() { catalog.UnregisterClient(auth.ID) })
				if _, err := manager.Register(coreauth.WithSkipPersist(t.Context()), auth); err != nil {
					t.Fatal(err)
				}
				if info := catalog.GetModelInfoForClient(auth.ID, alias); info == nil || info.Thinking == nil {
					t.Error("configured model has no thinking metadata")
				} else if info.Thinking.DisableType != tc.catalogDisable ||
					(tc.models[0].Thinking != nil && !reflect.DeepEqual(info.Thinking.Levels, levels)) {
					t.Errorf(
						"registered thinking = %+v, want disable type %q and configured levels intact", info.Thinking,
						tc.catalogDisable,
					)
				}

				seen := make(map[string]int, len(tc.wantEffort))
				manager.SetRoundTripperProvider(
					configuredProviderTransportSource{
						transport: &configuredProviderTransport{
							respond: func(req *http.Request) (*http.Response, error) {
								body, err := io.ReadAll(req.Body)
								if err != nil {
									return nil, err
								}
								model := gjson.GetBytes(body, "model").String()
								seen[model]++
								typ := "disabled"
								if model == sonnet55 {
									typ = "between_tools"
								}
								if effort, ok := tc.wantEffort[model]; !ok || gjson.GetBytes(
									body, "thinking.type",
								).String() != typ ||
									gjson.GetBytes(body, "output_config.effort").String() != effort {
									t.Errorf(
										"model %q: want thinking %q and effort %q, got %s", model, typ, effort, body,
									)
								}
								return &http.Response{
									StatusCode: http.StatusOK,
									Header:     http.Header{"Content-Type": {"application/json"}},
									Body: io.NopCloser(
										strings.NewReader(
											`{"id":"msg-synthetic","type":"message","role":"assistant",` +
												`"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`,
										),
									),
									Request: req,
								}, nil
							},
						},
					},
				)
				request := cliproxyexecutor.Request{
					Model: alias, Payload: []byte(
						`{"max_tokens":64,"messages":[{"role":"user","content":"hello"}],` +
							`"thinking":{"type":"disabled"},"output_config":{"effort":"high"}}`,
					),
				}
				options := cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude,
				}
				for range tc.wantEffort {
					if _, err := manager.Execute(t.Context(), []string{"claude"}, request, options); err != nil {
						t.Fatal(err)
					}
				}
				for model := range tc.wantEffort {
					if seen[model] != 1 {
						t.Errorf("upstream %q received %d requests, want 1", model, seen[model])
					}
				}
			},
		)
	}
}
