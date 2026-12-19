package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	internallogging "github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	sdkaccess "github.com/Pyrokine/CLIProxyAPI/v6/sdk/access"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func testRefreshCommitGuardCurrent(guard coreauth.RefreshCommitGuard) bool {
	validator, ok := guard.(interface{ Current() bool })
	return ok && validator.Current()
}

func TestPluginModelInfoToRegistryModelInfoClonesThinkingAndSlices(t *testing.T) {
	model := pluginapi.ModelInfo{
		ID:                         "model-1",
		Object:                     "model",
		Created:                    123,
		OwnedBy:                    "owner",
		Type:                       "plugin",
		DisplayName:                "Model One",
		Name:                       "provider-model",
		Version:                    "v1",
		Description:                "desc",
		InputTokenLimit:            100,
		OutputTokenLimit:           200,
		SupportedGenerationMethods: []string{"generate"},
		ContextLength:              300,
		MaxCompletionTokens:        400,
		SupportedParameters:        []string{"temperature"},
		SupportedInputModalities:   []string{"text"},
		SupportedOutputModalities:  []string{"image"},
		Thinking: &pluginapi.ThinkingSupport{
			Min:            1,
			Max:            2,
			ZeroAllowed:    true,
			DynamicAllowed: true,
			Levels:         []string{"low", "high"},
		},
		UserDefined: true,
	}

	got := pluginModelInfoToRegistryModelInfo(model)
	if got.ID !=
		model.ID ||
		got.Object !=
			model.Object ||
		got.Created !=
			model.Created ||
		got.OwnedBy !=
			model.OwnedBy ||
		got.Type !=
			model.Type ||
		got.DisplayName !=
			model.DisplayName ||
		got.CatalogName !=
			model.Name ||
		got.Name !=
			model.Name ||
		got.Version !=
			model.Version ||
		got.Description !=
			model.Description ||
		got.InputTokenLimit != int(
			model.InputTokenLimit,
		) || got.OutputTokenLimit != int(model.OutputTokenLimit) ||
		got.ContextLength != int(model.ContextLength) ||
		got.MaxCompletionTokens != int(model.MaxCompletionTokens) ||
		!got.UserDefined {
		t.Fatalf("converted model = %#v, want fields copied from %#v", got, model)
	}
	if got.Thinking == nil {
		t.Fatal("Thinking = nil, want converted thinking support")
	}
	if got.Thinking.Min != 1 || got.Thinking.Max != 2 || !got.Thinking.ZeroAllowed ||
		!got.Thinking.DynamicAllowed ||
		fmt.Sprint(got.Thinking.Levels) != "[low high]" {
		t.Fatalf("Thinking = %#v, want copied thinking support", got.Thinking)
	}

	model.SupportedGenerationMethods[0] = "mutated"
	model.SupportedParameters[0] = "mutated"
	model.SupportedInputModalities[0] = "mutated"
	model.SupportedOutputModalities[0] = "mutated"
	model.Thinking.Levels[0] = "mutated"
	if got.SupportedGenerationMethods[0] != "generate" || got.SupportedParameters[0] != "temperature" ||
		got.SupportedInputModalities[0] != "text" || got.SupportedOutputModalities[0] != "image" ||
		got.Thinking.Levels[0] != "low" {
		t.Fatalf("converted model kept aliases to plugin slices: %#v", got)
	}
}

func TestExecutorNativeStreamResponseTranslatorExistsRequiresStreamTransform(t *testing.T) {
	outputFormat := sdktranslator.Format("plugin-output-non-stream-only")
	requestedFormat := sdktranslator.Format("client-output-non-stream-only")
	sdktranslator.Register(
		requestedFormat, outputFormat, nil, sdktranslator.ResponseTransform{
			NonStream: func(
				ctx context.Context,
				model string,
				originalRequestRawJSON, requestRawJSON, rawJSON []byte,
				param *any,
			) []byte {
				return rawJSON
			},
		},
	)

	if executorNativeStreamResponseTranslatorExists(outputFormat, requestedFormat) {
		t.Fatal("non-stream-only response transformer was accepted for stream executor output")
	}

	streamOutputFormat := sdktranslator.Format("plugin-output-stream")
	streamRequestedFormat := sdktranslator.Format("client-output-stream")
	sdktranslator.Register(
		streamRequestedFormat, streamOutputFormat, nil, sdktranslator.ResponseTransform{
			Stream: func(
				ctx context.Context,
				model string,
				originalRequestRawJSON, requestRawJSON, rawJSON []byte,
				param *any,
			) [][]byte {
				return [][]byte{rawJSON}
			},
		},
	)

	if !executorNativeStreamResponseTranslatorExists(streamOutputFormat, streamRequestedFormat) {
		t.Fatal("stream response transformer was not accepted for stream executor output")
	}
}

func TestRegisterModelsRegistersProviderModelsAndClientID(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	host := newHostWithRecords(
		capabilityRecord{
			id:   "alpha",
			meta: pluginapi.Metadata{Name: "Alpha", Version: "1.0.0"},
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: modelRegistrarFunc(
						func(
							ctx context.Context,
							req pluginapi.ModelRegistrationRequest,
						) (pluginapi.ModelRegistrationResponse, error) {
							if req.Plugin.Name != "Alpha" || req.Plugin.Version != "1.0.0" {
								t.Fatalf("RegisterModels request plugin = %#v, want Alpha metadata", req.Plugin)
							}
							return pluginapi.ModelRegistrationResponse{
								Provider: "  MixedProvider  ",
								Models: []pluginapi.ModelInfo{
									{
										ID:                         " model-1 ",
										Object:                     "model",
										Created:                    123,
										OwnedBy:                    "owner",
										Type:                       "chat",
										DisplayName:                "Model One",
										Name:                       "native-model-1",
										Version:                    "v1",
										Description:                "description",
										InputTokenLimit:            100,
										OutputTokenLimit:           200,
										SupportedGenerationMethods: []string{"generate"},
										ContextLength:              300,
										MaxCompletionTokens:        400,
										SupportedParameters:        []string{"temperature"},
										SupportedInputModalities:   []string{"text"},
										SupportedOutputModalities:  []string{"text"},
										Thinking: &pluginapi.ThinkingSupport{
											Min:            1,
											Max:            2,
											ZeroAllowed:    true,
											DynamicAllowed: true,
											Levels:         []string{"low"},
										},
										UserDefined: true,
									},
								},
							}, nil
						},
					),
				},
			},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)

	//goland:noinspection SpellCheckingInspection
	reg := modelRegistry.clients["plugin:alpha:mixedprovider"]
	if reg == nil {
		//goland:noinspection SpellCheckingInspection
		t.Fatal("plugin:alpha:mixedprovider was not registered")
	}
	//goland:noinspection SpellCheckingInspection
	if reg.provider != "mixedprovider" {
		//goland:noinspection SpellCheckingInspection
		t.Fatalf("registered provider = %q, want mixedprovider", reg.provider)
	}
	if len(reg.models) != 1 {
		t.Fatalf("registered model count = %d, want 1", len(reg.models))
	}
	model := reg.models[0]
	if model.ID !=
		"model-1" ||
		model.Object !=
			"model" ||
		model.Created !=
			123 ||
		model.OwnedBy !=
			"owner" ||
		model.Type !=
			"chat" ||
		model.DisplayName !=
			("Model "+
				"One") ||
		model.Name !=
			"native-model-1" ||
		model.Version !=
			"v1" ||
		model.Description !=
			"description" ||
		model.InputTokenLimit !=
			100 ||
		model.OutputTokenLimit !=
			200 ||
		model.ContextLength !=
			300 ||
		model.MaxCompletionTokens !=
			400 ||
		model.SupportedGenerationMethods[0] != "generate" || model.SupportedParameters[0] != "temperature" ||
		model.SupportedInputModalities[0] != "text" ||
		model.SupportedOutputModalities[0] != "text" ||
		!model.UserDefined {
		t.Fatalf("registered model = %#v, want converted fields", model)
	}
	if model.Thinking == nil || model.Thinking.Min != 1 || model.Thinking.Max != 2 || !model.Thinking.ZeroAllowed ||
		!model.Thinking.DynamicAllowed ||
		model.Thinking.Levels[0] != "low" {
		t.Fatalf("registered thinking = %#v, want converted thinking", model.Thinking)
	}
}

func TestRegisterModelsUsesModelProviderStaticModels(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	called := false
	host := newHostWithRecords(
		capabilityRecord{
			id:   "alpha",
			meta: pluginapi.Metadata{Name: "Alpha", Version: "1.0.0"},
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelProvider: modelProviderFunc{
						staticModels: func(
							ctx context.Context,
							req pluginapi.StaticModelRequest,
						) (pluginapi.ModelResponse, error) {
							called = true
							if req.Plugin.Name != "Alpha" || req.Plugin.Version != "1.0.0" {
								t.Fatalf("StaticModels request plugin = %#v, want Alpha metadata", req.Plugin)
							}
							if req.Host.AuthDir != "/tmp/plugin-auth" ||
								req.Host.ProxyURL != "http://proxy.local" ||
								!req.Host.ForceModelPrefix {
								t.Fatalf("StaticModels host = %#v, want configured summary", req.Host)
							}
							if len(req.Host.OAuthModelAlias["plugin-provider"]) != 1 ||
								req.Host.OAuthModelAlias["plugin-provider"][0].Alias != "alias-model" {
								t.Fatalf(
									"StaticModels OAuthModelAlias = %#v, want configured alias",
									req.Host.OAuthModelAlias,
								)
							}
							if len(req.Host.ExcludedModels["plugin-provider"]) != 1 ||
								req.Host.ExcludedModels["plugin-provider"][0] != "hidden-model" {
								t.Fatalf(
									"StaticModels ExcludedModels = %#v, want configured exclusion",
									req.Host.ExcludedModels,
								)
							}
							return pluginapi.ModelResponse{
								Provider: "  Plugin-Provider  ",
								Models: []pluginapi.ModelInfo{
									{
										ID:          " model-static ",
										Object:      "model",
										DisplayName: "Static Model",
									},
								},
							}, nil
						},
					},
					ModelRegistrar: staticModelRegistrar("legacy-provider", "legacy-model"),
				},
			},
		},
	)
	host.runtimeConfig = &config.Config{
		ProxyURL:         "http://proxy.local",
		ForceModelPrefix: true,
		AuthDir:          "/tmp/plugin-auth",
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			"plugin-provider": {{Name: "upstream-model", Alias: "alias-model"}},
		},
		OAuthExcludedModels: map[string][]string{
			"plugin-provider": {"hidden-model"},
		},
	}

	host.RegisterModels(context.Background(), modelRegistry)

	if !called {
		t.Fatal("ModelProvider.StaticModels was not called")
	}
	reg := modelRegistry.clients["plugin:alpha:plugin-provider"]
	if reg == nil {
		t.Fatal("plugin:alpha:plugin-provider was not registered")
	}
	if reg.provider != "plugin-provider" {
		t.Fatalf("registered provider = %q, want plugin-provider", reg.provider)
	}
	if len(reg.models) != 1 || reg.models[0].ID != "model-static" ||
		reg.models[0].DisplayName != "Static Model" {
		t.Fatalf("registered models = %#v, want static model", reg.models)
	}
	if _, okLegacy := modelRegistry.clients["plugin:alpha:legacy-provider"]; okLegacy {
		t.Fatal("legacy ModelRegistrar path was used despite ModelProvider.StaticModels")
	}
}

func TestRegisterModelsPreservesStaticModelsUntilCompleteReplacement(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	response := pluginapi.ModelResponse{
		Provider: "provider",
		Models:   []pluginapi.ModelInfo{{ID: "model-v1"}},
		Outcome:  pluginapi.ModelDiscoveryComplete,
	}
	var responseErr error
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelProvider: modelProviderFunc{
						staticModels: func(
							context.Context,
							pluginapi.StaticModelRequest,
						) (pluginapi.ModelResponse, error) {
							return response, responseErr
						},
					},
				},
			},
		},
	)
	assertModel := func(wantID string, wantOutcome pluginapi.ModelDiscoveryOutcome) {
		t.Helper()
		client := modelRegistry.clients["plugin:alpha:provider"]
		if client == nil || len(client.models) != 1 || client.models[0].ID != wantID {
			t.Fatalf("registered client = %#v, want model %q", client, wantID)
		}
		registration := host.modelRegistration("alpha")
		if registration.outcome != wantOutcome {
			t.Fatalf("registration outcome = %q, want %q", registration.outcome, wantOutcome)
		}
	}

	host.RegisterModels(context.Background(), modelRegistry)
	assertModel("model-v1", pluginapi.ModelDiscoveryComplete)

	response = pluginapi.ModelResponse{
		Provider: "provider",
		Models:   []pluginapi.ModelInfo{{ID: "partial-model"}},
		Outcome:  pluginapi.ModelDiscoveryPartial,
	}
	host.RegisterModels(context.Background(), modelRegistry)
	assertModel("model-v1", pluginapi.ModelDiscoveryComplete)

	response = pluginapi.ModelResponse{
		Provider: "provider",
		Outcome:  pluginapi.ModelDiscoveryInconclusive,
	}
	host.RegisterModels(context.Background(), modelRegistry)
	assertModel("model-v1", pluginapi.ModelDiscoveryComplete)

	responseErr = errors.New("discovery failed")
	host.RegisterModels(context.Background(), modelRegistry)
	assertModel("model-v1", pluginapi.ModelDiscoveryComplete)
	responseErr = nil

	response = pluginapi.ModelResponse{
		Provider: "provider",
		Models:   []pluginapi.ModelInfo{{ID: "unknown-model"}},
		Outcome:  "unknown",
	}
	host.RegisterModels(context.Background(), modelRegistry)
	assertModel("model-v1", pluginapi.ModelDiscoveryComplete)

	response = pluginapi.ModelResponse{
		Provider: "provider",
		Models:   []pluginapi.ModelInfo{{ID: " "}},
		Outcome:  pluginapi.ModelDiscoveryComplete,
	}
	host.RegisterModels(context.Background(), modelRegistry)
	assertModel("model-v1", pluginapi.ModelDiscoveryComplete)

	response = pluginapi.ModelResponse{
		Provider: "provider",
		Models:   []pluginapi.ModelInfo{{ID: "model-v2"}},
		Outcome:  pluginapi.ModelDiscoveryComplete,
	}
	host.RegisterModels(context.Background(), modelRegistry)
	assertModel("model-v2", pluginapi.ModelDiscoveryComplete)

	response = pluginapi.ModelResponse{
		Provider: "provider",
		Outcome:  pluginapi.ModelDiscoveryComplete,
	}
	host.RegisterModels(context.Background(), modelRegistry)
	if _, okClient := modelRegistry.clients["plugin:alpha:provider"]; okClient {
		t.Fatal("authoritative empty response retained the old client")
	}
	if registration := host.modelRegistration("alpha"); registration.pluginID != "" {
		t.Fatalf("authoritative empty response retained registration %#v", registration)
	}

	response = pluginapi.ModelResponse{
		Provider: "provider",
		Models:   []pluginapi.ModelInfo{{ID: "partial-model"}},
		Outcome:  pluginapi.ModelDiscoveryPartial,
	}
	host.RegisterModels(context.Background(), modelRegistry)
	assertModel("partial-model", pluginapi.ModelDiscoveryPartial)

	response = pluginapi.ModelResponse{
		Provider: "provider",
		Outcome:  pluginapi.ModelDiscoveryInconclusive,
	}
	host.RegisterModels(context.Background(), modelRegistry)
	assertModel("partial-model", pluginapi.ModelDiscoveryPartial)
}

func TestRegisterModelsSkipsErrorEmptyAndInvalidModels(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	host := newHostWithRecords(
		capabilityRecord{
			id: "error",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: modelRegistrarFunc(
						func(
							ctx context.Context,
							req pluginapi.ModelRegistrationRequest,
						) (pluginapi.ModelRegistrationResponse, error) {
							return pluginapi.ModelRegistrationResponse{}, errors.New("register failed")
						},
					),
				},
			},
		},
		capabilityRecord{
			id: "empty-provider",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: modelRegistrarFunc(
						func(
							ctx context.Context,
							req pluginapi.ModelRegistrationRequest,
						) (pluginapi.ModelRegistrationResponse, error) {
							return pluginapi.ModelRegistrationResponse{
								Provider: " ", Models: []pluginapi.ModelInfo{{ID: "model"}},
							}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id: "empty-models",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: modelRegistrarFunc(
						func(
							ctx context.Context,
							req pluginapi.ModelRegistrationRequest,
						) (pluginapi.ModelRegistrationResponse, error) {
							return pluginapi.ModelRegistrationResponse{Provider: "provider"}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id: "invalid-models",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: modelRegistrarFunc(
						func(
							ctx context.Context,
							req pluginapi.ModelRegistrationRequest,
						) (pluginapi.ModelRegistrationResponse, error) {
							return pluginapi.ModelRegistrationResponse{
								Provider: "provider", Models: []pluginapi.ModelInfo{{ID: " "}},
							}, nil
						},
					),
				},
			},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)

	if len(modelRegistry.clients) != 0 {
		t.Fatalf("registered clients = %#v, want none", modelRegistry.clients)
	}
}

func TestRegisterModelsPrunesStaleClientAfterSnapshotChange(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: staticModelRegistrar("provider-a", "model-a"),
				},
			},
		},
	)
	host.RegisterModels(context.Background(), modelRegistry)

	host.snapshot.Store(
		&Snapshot{
			enabled: true, records: []capabilityRecord{
				{
					id: "bravo",
					plugin: pluginapi.Plugin{
						Capabilities: pluginapi.Capabilities{
							ModelRegistrar: staticModelRegistrar("provider-b", "model-b"),
						},
					},
				},
			},
		},
	)
	host.RegisterModels(context.Background(), modelRegistry)

	if _, okClient := modelRegistry.clients["plugin:alpha:provider-a"]; okClient {
		t.Fatal("stale alpha client is still registered")
	}
	if modelRegistry.unregisters[0] != "plugin:alpha:provider-a" {
		t.Fatalf("unregistered clients = %#v, want alpha client first", modelRegistry.unregisters)
	}
	if _, okClient := modelRegistry.clients["plugin:bravo:provider-b"]; !okClient {
		t.Fatal("bravo client was not registered")
	}
}

func TestRegisterModelsDropsResultsAfterRuntimeInvalidation(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	host := New()
	oldSnap := &Snapshot{
		enabled: true, records: []capabilityRecord{
			{
				id: "alpha",
				plugin: pluginapi.Plugin{
					Capabilities: pluginapi.Capabilities{
						ModelRegistrar: modelRegistrarFunc(
							func(
								ctx context.Context,
								req pluginapi.ModelRegistrationRequest,
							) (pluginapi.ModelRegistrationResponse, error) {
								host.InvalidateRuntime()
								return pluginapi.ModelRegistrationResponse{
									Provider: "provider-a",
									Models: []pluginapi.ModelInfo{
										{
											ID: "model-a",
										},
									},
								}, nil
							},
						),
					},
				},
			},
		},
	}
	host.snapshot.Store(oldSnap)
	host.modelProviders["alpha"] = "existing-provider"

	host.RegisterModels(context.Background(), modelRegistry)

	if len(modelRegistry.clients) != 0 {
		t.Fatalf("registered clients = %#v, want none after stale snapshot", modelRegistry.clients)
	}
	if len(modelRegistry.unregisters) != 0 {
		t.Fatalf("unregistered clients = %#v, want none after stale snapshot", modelRegistry.unregisters)
	}
	if host.modelProvider("alpha") != "existing-provider" {
		t.Fatalf("model provider = %q, want existing-provider", host.modelProvider("alpha"))
	}
}

func TestRegisterModelsPanicFusesPluginAndSkipsLaterCalls(t *testing.T) {
	calls := 0
	modelRegistry := newFakeModelRegistry()
	host := newHostWithRecords(
		capabilityRecord{
			id: "panic-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: modelRegistrarFunc(
						func(
							ctx context.Context,
							req pluginapi.ModelRegistrationRequest,
						) (pluginapi.ModelRegistrationResponse, error) {
							calls++
							panic("register models panic")
						},
					),
				},
			},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterModels(context.Background(), modelRegistry)

	if calls != 1 {
		t.Fatalf("RegisterModels calls = %d, want 1", calls)
	}
	if !host.isPluginFused("panic-plugin") {
		t.Fatal("panic-plugin was not fused")
	}
	if len(modelRegistry.clients) != 0 {
		t.Fatalf("registered clients = %#v, want none", modelRegistry.clients)
	}
}

func TestUnloadPluginRevokesModelAndExecutorPublications(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()
	host := newHostWithRecords(
		capabilityRecord{
			id: "model-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: staticModelRegistrar("model-provider", "model-only"),
				},
			},
		},
		capabilityRecord{
			id: "executor-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: staticModelRegistrar("executor-provider", "executor-model"),
					Executor:       &fakeExecutor{identifier: "executor-provider"},
				},
			},
		},
	)
	host.mu.Lock()
	host.loaded["model-plugin"] = &loadedPlugin{id: "model-plugin"}
	host.loaded["executor-plugin"] = &loadedPlugin{id: "executor-plugin"}
	host.mu.Unlock()

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)
	if modelRegistry.clients["plugin:model-plugin:model-provider"] == nil {
		t.Fatal("model plugin client was not published")
	}
	if modelRegistry.clients["plugin:executor-plugin:executor-provider:executor"] == nil {
		t.Fatal("executor model client was not published")
	}
	if _, okExecutor := manager.Executor("executor-provider"); !okExecutor {
		t.Fatal("plugin executor was not published")
	}

	if !host.UnloadPlugin("model-plugin") {
		t.Fatal("UnloadPlugin(model-plugin) = false, want true")
	}
	if modelRegistry.clients["plugin:model-plugin:model-provider"] != nil {
		t.Fatal("model plugin client remains after unload")
	}
	if _, okExecutor := manager.Executor("executor-provider"); !okExecutor {
		t.Fatal("unloading model plugin removed another plugin executor")
	}

	if !host.UnloadPlugin("executor-plugin") {
		t.Fatal("UnloadPlugin(executor-plugin) = false, want true")
	}
	if modelRegistry.clients["plugin:executor-plugin:executor-provider:executor"] != nil {
		t.Fatal("executor model client remains after unload")
	}
	if _, okExecutor := manager.Executor("executor-provider"); okExecutor {
		t.Fatal("plugin executor remains after unload")
	}
}

func TestRegisterExecutorsDoesNotOverwriteExistingExecutor(t *testing.T) {
	manager := newFakeExecutorManager()
	existing := &fakeProviderExecutor{provider: "provider"}
	manager.RegisterExecutor(existing)
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					Executor: &fakeExecutor{identifier: "provider"},
				},
			},
		},
	)

	host.RegisterExecutors(manager, nil)

	if manager.registerCalls != 1 {
		t.Fatalf("RegisterExecutor calls = %d, want only existing registration", manager.registerCalls)
	}
	got, _ := manager.Executor("provider")
	if got != existing {
		t.Fatalf("registered executor = %#v, want existing executor", got)
	}
}

func TestRegisterExecutorsReusesEquivalentAdapter(t *testing.T) {
	manager := newFakeExecutorManager()
	executor := &fakeExecutor{identifier: "provider"}
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{Executor: executor},
			},
		},
	)
	host.RegisterExecutors(manager, nil)
	first, okFirst := manager.executors["provider"].(*executorAdapter)
	if !okFirst || first == nil {
		t.Fatalf("first executor = %#v, want executorAdapter", manager.executors["provider"])
	}

	host.RegisterExecutors(manager, nil)
	second, okSecond := manager.executors["provider"].(*executorAdapter)
	if !okSecond || second != first {
		t.Fatalf("second executor = %#v, want reused adapter %#v", second, first)
	}
	if manager.registerCalls != 1 {
		t.Fatalf("RegisterExecutor calls = %d, want 1", manager.registerCalls)
	}
}

func TestRegisterExecutorsSameProviderKeepsFirstSnapshotCandidate(t *testing.T) {
	manager := newFakeExecutorManager()
	first := &fakeExecutor{identifier: "provider"}
	second := &fakeExecutor{identifier: "provider"}
	host := newHostWithRecords(
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					Executor: second,
				},
			},
		},
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					Executor: first,
				},
			},
		},
	)

	host.RegisterExecutors(manager, nil)

	if manager.registerCalls != 1 {
		t.Fatalf("RegisterExecutor calls = %d, want 1", manager.registerCalls)
	}
	adapter, okAdapter := manager.executors["provider"].(*executorAdapter)
	if !okAdapter {
		t.Fatalf("registered executor = %#v, want executorAdapter", manager.executors["provider"])
	}
	if adapter.pluginID != "high" || adapter.executor != first {
		t.Fatalf("registered adapter = %#v, want high priority executor", adapter)
	}
}

func TestRegisterExecutorsIdentifierPanicFusesPlugin(t *testing.T) {
	manager := newFakeExecutorManager()
	host := newHostWithRecords(
		capabilityRecord{
			id: "panic-identifier",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					Executor: &fakeExecutor{panicIdentifier: true},
				},
			},
		},
	)

	host.RegisterExecutors(manager, nil)

	if !host.isPluginFused("panic-identifier") {
		t.Fatal("panic-identifier was not fused")
	}
	if manager.registerCalls != 0 {
		t.Fatalf("RegisterExecutor calls = %d, want 0", manager.registerCalls)
	}
}

func TestRegisterExecutorsSelectsHighestPriorityPluginExecutorPerModel(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()
	host := newHostWithRecords(
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: staticModelRegistrar("low-provider", "shared-model"),
					Executor:       &fakeExecutor{identifier: "low-provider"},
				},
			},
		},
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: staticModelRegistrar("high-provider", "shared-model"),
					Executor:       &fakeExecutor{identifier: "high-provider"},
				},
			},
		},
	)
	host.RegisterModels(context.Background(), modelRegistry)

	host.RegisterExecutors(manager, modelRegistry)

	if _, okLow := manager.executors["low-provider"]; okLow {
		t.Fatal("low priority executor was registered for shared-model")
	}
	if _, okHigh := manager.executors["high-provider"]; !okHigh {
		t.Fatal("high priority executor was not registered for shared-model")
	}
	if got := host.ModelsForProvider("low-provider"); len(got) != 0 {
		t.Fatalf("low provider models = %#v, want none", got)
	}
	got := host.ModelsForProvider("high-provider")
	if len(got) != 1 || got[0].ID != "shared-model" {
		t.Fatalf("high provider models = %#v, want shared-model", got)
	}
}

func TestRegisterExecutorsKeepsPluginModelsForNativeProviderWithoutOverwritingExecutor(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()
	native := &fakeProviderExecutor{provider: "native-provider"}
	manager.RegisterExecutor(native)
	host := newHostWithRecords(
		capabilityRecord{
			id:       "native-extension",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: staticModelRegistrar("native-provider", "native-extension-model"),
					Executor:       &fakeExecutor{identifier: "native-provider"},
				},
			},
		},
	)
	host.RegisterModels(context.Background(), modelRegistry)

	host.RegisterExecutors(manager, modelRegistry)

	if manager.registerCalls != 1 {
		t.Fatalf("RegisterExecutor calls = %d, want only native registration", manager.registerCalls)
	}
	gotExecutor, _ := manager.Executor("native-provider")
	if gotExecutor != native {
		t.Fatalf("native provider executor = %#v, want native executor", gotExecutor)
	}
	gotModels := host.ModelsForProvider("native-provider")
	if len(gotModels) != 1 || gotModels[0].ID != "native-extension-model" {
		t.Fatalf("native provider plugin models = %#v, want native-extension-model", gotModels)
	}
}

func TestRegisterExecutorsSkipsPluginModelWhenModelAlreadyHasNativeExecutor(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	modelRegistry.RegisterClient("native-auth", "native-provider", []*registry.ModelInfo{{ID: "shared-model"}})
	manager := newFakeExecutorManager()
	manager.RegisterExecutor(&fakeProviderExecutor{provider: "native-provider"})
	host := newHostWithRecords(
		capabilityRecord{
			id:       "plugin-executor",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: staticModelRegistrar("plugin-provider", "shared-model"),
					Executor:       &fakeExecutor{identifier: "plugin-provider"},
				},
			},
		},
	)
	host.RegisterModels(context.Background(), modelRegistry)

	host.RegisterExecutors(manager, modelRegistry)

	if _, okPlugin := manager.executors["plugin-provider"]; okPlugin {
		t.Fatal("plugin executor was registered for a model that already has a native executor")
	}
	if got := host.ModelsForProvider("plugin-provider"); len(got) != 0 {
		t.Fatalf("plugin provider models = %#v, want none", got)
	}
}

func TestRegisterExecutorsUsesRegisteredModelProviderBeforeFallback(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()
	exec := &fakeExecutor{identifier: "fallback-provider"}
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: staticModelRegistrar("registered-provider", "model"),
					Executor:       exec,
				},
			},
		},
	)
	host.RegisterModels(context.Background(), modelRegistry)

	host.RegisterExecutors(manager, modelRegistry)

	adapter, okAdapter := manager.executors["registered-provider"].(*executorAdapter)
	if !okAdapter {
		t.Fatalf("registered executor = %#v, want executorAdapter", manager.executors["registered-provider"])
	}
	if adapter.provider != "registered-provider" || adapter.executor != exec {
		t.Fatalf("adapter = %#v, want registered provider executor", adapter)
	}
	if _, okFallback := manager.executors["fallback-provider"]; okFallback {
		t.Fatal("fallback provider was registered despite model provider cache")
	}
}

func TestRegisterExecutorsExposesExecutorModelsForUserAuthBinding(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()
	exec := &fakeExecutor{identifier: "plugin-provider"}
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: staticModelRegistrar("plugin-provider", "plugin-model"),
					Executor:       exec,
				},
			},
		},
	)
	host.RegisterModels(context.Background(), modelRegistry)

	if len(modelRegistry.clients) != 0 {
		t.Fatalf(
			"registered model clients = %#v, want none until a matching auth binds provider models",
			modelRegistry.clients,
		)
	}

	host.RegisterExecutors(manager, modelRegistry)

	if _, okExecutor := manager.executors["plugin-provider"]; !okExecutor {
		t.Fatal("plugin provider executor was not registered")
	}
	models := host.ModelsForProvider("plugin-provider")
	if len(models) != 1 || models[0].ID != "plugin-model" {
		t.Fatalf("provider models = %#v, want plugin-model for user auth binding", models)
	}
	clientID := pluginExecutorModelClientID("alpha", "plugin-provider")
	reg := modelRegistry.clients[clientID]
	if reg == nil {
		t.Fatalf("executor model client %s was not registered", clientID)
	}
	if reg.provider != "plugin-provider" || len(reg.models) != 1 || reg.models[0].ID != "plugin-model" {
		t.Fatalf("executor model registry client = %#v, want plugin-provider/plugin-model", reg)
	}
	if providers := modelRegistry.GetModelProviders("plugin-model"); len(providers) != 1 ||
		providers[0] != "plugin-provider" {
		t.Fatalf("providers for plugin-model = %#v, want plugin-provider", providers)
	}
}

func TestRegisterExecutorsOAuthScopeSkipsStaticModelClientButRegistersExecutor(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()
	staticCalled := false
	host := newHostWithRecords(
		capabilityRecord{
			id: "qoder",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider: fakeAuthProvider{identifier: "qoder"},
					ModelProvider: modelProviderFunc{
						staticModels: func(
							ctx context.Context,
							req pluginapi.StaticModelRequest,
						) (pluginapi.ModelResponse, error) {
							staticCalled = true
							return pluginapi.ModelResponse{
								Provider: "qoder",
								Models:   []pluginapi.ModelInfo{{ID: "static-model"}},
							}, nil
						},
						modelsForAuth: func(
							ctx context.Context,
							req pluginapi.AuthModelRequest,
						) (pluginapi.ModelResponse, error) {
							return pluginapi.ModelResponse{
								Provider: "qoder",
								Models:   []pluginapi.ModelInfo{{ID: "oauth-model"}},
							}, nil
						},
					},
					Executor:           &fakeExecutor{identifier: "qoder"},
					ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
				},
			},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)

	if staticCalled {
		t.Fatal("StaticModels was called for an OAuth-only executor")
	}
	if _, okExecutor := manager.executors["qoder"]; !okExecutor {
		t.Fatal("OAuth-only executor was not registered")
	}
	if _, okClient := modelRegistry.clients[pluginExecutorModelClientID("qoder", "qoder")]; okClient {
		t.Fatal("OAuth-only executor registered a static model client")
	}
	if got := host.ModelsForProvider("qoder"); len(got) != 0 {
		t.Fatalf("OAuth-only provider models = %#v, want none", got)
	}

	result := host.ModelsForAuth(
		context.Background(), &coreauth.Auth{
			ID:       "qoder-auth",
			Provider: "qoder",
		},
	)
	if !result.Handled || result.Provider != "qoder" || len(result.Models) != 1 ||
		result.Models[0].ID != "oauth-model" {
		t.Fatalf("OAuth model result = %#v, want oauth-model", result)
	}
	if result.Outcome != pluginapi.ModelDiscoveryComplete {
		t.Fatalf("OAuth model outcome = %q, want complete", result.Outcome)
	}
}

func TestModelsForAuthPreservesPartialOutcome(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "partial",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider: fakeAuthProvider{identifier: "partial-provider"},
					ModelProvider: modelProviderFunc{
						modelsForAuth: func(
							context.Context,
							pluginapi.AuthModelRequest,
						) (pluginapi.ModelResponse, error) {
							return pluginapi.ModelResponse{
								Provider: "partial-provider",
								Models:   []pluginapi.ModelInfo{{ID: "partial-model"}},
								Outcome:  pluginapi.ModelDiscoveryPartial,
							}, nil
						},
					},
					ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
				},
			},
		},
	)

	result := host.ModelsForAuth(
		context.Background(),
		&coreauth.Auth{ID: "partial-auth", Provider: "partial-provider"},
	)
	if !result.Handled || result.Err != nil || result.Outcome != pluginapi.ModelDiscoveryPartial ||
		len(result.Models) != 1 || result.Models[0].ID != "partial-model" {
		t.Fatalf("partial model result = %#v", result)
	}
}

func TestModelsForAuthRejectsUnknownOutcome(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "invalid-outcome",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider: fakeAuthProvider{identifier: "invalid-provider"},
					ModelProvider: modelProviderFunc{
						modelsForAuth: func(
							context.Context,
							pluginapi.AuthModelRequest,
						) (pluginapi.ModelResponse, error) {
							return pluginapi.ModelResponse{
								Provider: "invalid-provider",
								Outcome:  "unknown",
							}, nil
						},
					},
					ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
				},
			},
		},
	)

	result := host.ModelsForAuth(
		context.Background(),
		&coreauth.Auth{ID: "invalid-auth", Provider: "invalid-provider"},
	)
	if !result.Handled || result.Err == nil {
		t.Fatalf("invalid model result = %#v, want handled error", result)
	}
}

func TestModelsForAuthCompleteEmptyAndInconclusiveRemainHandled(t *testing.T) {
	outcome := pluginapi.ModelDiscoveryComplete
	host := newHostWithRecords(
		capabilityRecord{
			id: "empty",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider: fakeAuthProvider{identifier: "empty-provider"},
					ModelProvider: modelProviderFunc{
						modelsForAuth: func(
							context.Context,
							pluginapi.AuthModelRequest,
						) (pluginapi.ModelResponse, error) {
							return pluginapi.ModelResponse{
								Provider: "empty-provider",
								Outcome:  outcome,
							}, nil
						},
					},
					ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
				},
			},
		},
	)
	auth := &coreauth.Auth{ID: "empty-auth", Provider: "empty-provider"}

	result := host.ModelsForAuth(context.Background(), auth)
	if !result.Handled || result.Err != nil || result.Outcome != pluginapi.ModelDiscoveryComplete ||
		len(result.Models) != 0 {
		t.Fatalf("complete empty result = %#v", result)
	}

	outcome = pluginapi.ModelDiscoveryInconclusive
	result = host.ModelsForAuth(context.Background(), auth)
	if !result.Handled || result.Err != nil || result.Outcome != pluginapi.ModelDiscoveryInconclusive ||
		len(result.Models) != 0 {
		t.Fatalf("inconclusive result = %#v", result)
	}
}

func TestModelsForAuthProviderMismatchIsHandledProtocolError(t *testing.T) {
	backupCalls := 0
	host := newHostWithRecords(
		capabilityRecord{
			id:       "primary",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider: fakeAuthProvider{identifier: "expected-provider"},
					ModelProvider: modelProviderFunc{
						modelsForAuth: func(
							context.Context,
							pluginapi.AuthModelRequest,
						) (pluginapi.ModelResponse, error) {
							return pluginapi.ModelResponse{Provider: "wrong-provider"}, nil
						},
					},
					ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
				},
			},
		},
		capabilityRecord{
			id: "backup",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider: fakeAuthProvider{identifier: "expected-provider"},
					ModelProvider: modelProviderFunc{
						modelsForAuth: func(
							context.Context,
							pluginapi.AuthModelRequest,
						) (pluginapi.ModelResponse, error) {
							backupCalls++
							return pluginapi.ModelResponse{
								Provider: "expected-provider",
								Models:   []pluginapi.ModelInfo{{ID: "backup-model"}},
							}, nil
						},
					},
					ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
				},
			},
		},
	)

	result := host.ModelsForAuth(
		context.Background(),
		&coreauth.Auth{ID: "provider-mismatch", Provider: "expected-provider"},
	)
	if !result.Handled || result.Err == nil {
		t.Fatalf("provider mismatch result = %#v, want handled protocol error", result)
	}
	if backupCalls != 0 {
		t.Fatalf("backup model providers called = %d, want 0", backupCalls)
	}
}

func TestModelsForAuthRejectsAuthUpdateIdentityChanges(t *testing.T) {
	tests := []struct {
		name   string
		update pluginapi.AuthData
	}{
		{
			name:   "provider",
			update: pluginapi.AuthData{Provider: "other-provider", Metadata: map[string]any{"token": "new"}},
		},
		{
			name:   "id",
			update: pluginapi.AuthData{ID: "other-auth", Metadata: map[string]any{"token": "new"}},
		},
	}
	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				host := newHostWithRecords(
					capabilityRecord{
						id: "identity",
						plugin: pluginapi.Plugin{
							Capabilities: pluginapi.Capabilities{
								AuthProvider: fakeAuthProvider{identifier: "identity-provider"},
								ModelProvider: modelProviderFunc{
									modelsForAuth: func(
										context.Context,
										pluginapi.AuthModelRequest,
									) (pluginapi.ModelResponse, error) {
										return pluginapi.ModelResponse{
											Provider:   "identity-provider",
											AuthUpdate: test.update,
										}, nil
									},
								},
								ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
							},
						},
					},
				)
				result := host.ModelsForAuth(
					context.Background(),
					&coreauth.Auth{ID: "identity-auth", Provider: "identity-provider"},
				)
				if !result.Handled || result.Err == nil || result.Auth != nil {
					t.Fatalf("identity-changing auth update result = %#v", result)
				}
			},
		)
	}
}

func TestModelsForAuthRestrictsAuthUpdateAndDeepClonesMetadata(t *testing.T) {
	requestMetadata := map[string]any{
		"request_map":   map[string]any{"value": "original"},
		"request_slice": []any{map[string]any{"value": "original"}},
		"request_bytes": []byte{1, 2},
		"inherited_map": map[string]any{"value": "original"},
	}
	responseMetadata := map[string]any{
		"response_map":   map[string]any{"value": "plugin"},
		"response_slice": []any{map[string]any{"value": "plugin"}},
		"response_bytes": []byte{3, 4},
	}
	nextRefresh := time.Now().Add(time.Hour).UTC()
	host := newHostWithRecords(
		capabilityRecord{
			id: "clone",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider: fakeAuthProvider{identifier: "clone-provider"},
					ModelProvider: modelProviderFunc{
						modelsForAuth: func(
							_ context.Context,
							req pluginapi.AuthModelRequest,
						) (pluginapi.ModelResponse, error) {
							req.Metadata["request_map"].(map[string]any)["value"] = "request-mutated"
							req.Metadata["request_slice"].([]any)[0].(map[string]any)["value"] = "request-mutated"
							req.Metadata["request_bytes"].([]byte)[0] = 9
							return pluginapi.ModelResponse{
								Provider: "clone-provider",
								Models:   []pluginapi.ModelInfo{{ID: "clone-model"}},
								AuthUpdate: pluginapi.AuthData{
									Provider:         "clone-provider",
									ID:               "clone-auth",
									FileName:         "changed.json",
									Label:            "changed-label",
									Prefix:           "changed-prefix",
									ProxyURL:         "http://changed.example",
									Disabled:         true,
									StorageJSON:      []byte(`{"access_token":"new"}`),
									Metadata:         responseMetadata,
									Attributes:       map[string]string{"immutable": "changed"},
									NextRefreshAfter: nextRefresh,
								},
							}, nil
						},
					},
					ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
				},
			},
		},
	)
	auth := &coreauth.Auth{
		ID:         "clone-auth",
		Index:      "clone-index",
		Provider:   "clone-provider",
		FileName:   "original.json",
		Label:      "original-label",
		Prefix:     "original-prefix",
		ProxyURL:   "http://original.example",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"immutable": "original", "path": "/tmp/original.json"},
		Metadata:   requestMetadata,
		Generation: 7,
	}

	result := host.ModelsForAuth(context.Background(), auth)
	if !result.Handled || result.Err != nil || result.Auth == nil {
		t.Fatalf("model auth update result = %#v", result)
	}
	updated := result.Auth
	if updated.ID != auth.ID || updated.Index != auth.Index || updated.Provider != auth.Provider ||
		updated.FileName != auth.FileName || updated.Label != auth.Label || updated.Prefix != auth.Prefix ||
		updated.ProxyURL != auth.ProxyURL || updated.Disabled != auth.Disabled || updated.Status != auth.Status ||
		updated.Generation != auth.Generation || updated.Attributes["immutable"] != "original" {
		t.Fatalf("model auth update changed immutable auth identity: %#v", updated)
	}
	if !updated.NextRefreshAfter.Equal(nextRefresh) {
		t.Fatalf("NextRefreshAfter = %v, want %v", updated.NextRefreshAfter, nextRefresh)
	}
	if requestMetadata["request_map"].(map[string]any)["value"] != "original" ||
		requestMetadata["request_slice"].([]any)[0].(map[string]any)["value"] != "original" ||
		requestMetadata["request_bytes"].([]byte)[0] != 1 {
		t.Fatalf("plugin request mutated source metadata: %#v", requestMetadata)
	}
	responseMetadata["response_map"].(map[string]any)["value"] = "plugin-mutated"
	responseMetadata["response_slice"].([]any)[0].(map[string]any)["value"] = "plugin-mutated"
	responseMetadata["response_bytes"].([]byte)[0] = 8
	if updated.Metadata["response_map"].(map[string]any)["value"] != "plugin" ||
		updated.Metadata["response_slice"].([]any)[0].(map[string]any)["value"] != "plugin" ||
		updated.Metadata["response_bytes"].([]byte)[0] != 3 {
		t.Fatalf("plugin response metadata aliases returned auth: %#v", updated.Metadata)
	}
	updated.Metadata["inherited_map"].(map[string]any)["value"] = "result-mutated"
	if requestMetadata["inherited_map"].(map[string]any)["value"] != "original" {
		t.Fatalf("returned auth metadata aliases source auth: %#v", requestMetadata)
	}
	updated.Metadata["response_map"].(map[string]any)["value"] = "result-mutated"
	if responseMetadata["response_map"].(map[string]any)["value"] != "plugin-mutated" {
		t.Fatalf("returned auth metadata aliases plugin response: %#v", responseMetadata)
	}
}

func TestModelsForAuthOAuthScopeFallsBackToExecutorIdentifier(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelProvider: modelProviderFunc{
						modelsForAuth: func(
							ctx context.Context,
							req pluginapi.AuthModelRequest,
						) (pluginapi.ModelResponse, error) {
							return pluginapi.ModelResponse{
								Provider: "plugin-provider",
								Models:   []pluginapi.ModelInfo{{ID: "oauth-model"}},
							}, nil
						},
					},
					Executor:           &fakeExecutor{identifier: "plugin-provider"},
					ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
				},
			},
		},
	)

	result := host.ModelsForAuth(
		context.Background(), &coreauth.Auth{
			ID:       "plugin-auth",
			Provider: "plugin-provider",
		},
	)

	if !result.Handled || result.Provider != "plugin-provider" || len(result.Models) != 1 ||
		result.Models[0].ID != "oauth-model" {
		t.Fatalf("OAuth model result = %#v, want executor-identifier match", result)
	}
}

func TestRegisterExecutorsStaticScopeSkipsModelsForAuth(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()
	modelsForAuthCalled := false
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider: fakeAuthProvider{identifier: "plugin-provider"},
					ModelProvider: modelProviderFunc{
						staticModels: func(
							ctx context.Context,
							req pluginapi.StaticModelRequest,
						) (pluginapi.ModelResponse, error) {
							return pluginapi.ModelResponse{
								Provider: "plugin-provider",
								Models:   []pluginapi.ModelInfo{{ID: "static-model"}},
							}, nil
						},
						modelsForAuth: func(
							ctx context.Context,
							req pluginapi.AuthModelRequest,
						) (pluginapi.ModelResponse, error) {
							modelsForAuthCalled = true
							return pluginapi.ModelResponse{
								Provider: "plugin-provider",
								Models:   []pluginapi.ModelInfo{{ID: "oauth-model"}},
							}, nil
						},
					},
					Executor:           &fakeExecutor{identifier: "plugin-provider"},
					ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
				},
			},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)

	clientID := pluginExecutorModelClientID("alpha", "plugin-provider")
	reg := modelRegistry.clients[clientID]
	if reg == nil || reg.provider != "plugin-provider" || len(reg.models) != 1 ||
		reg.models[0].ID != "static-model" {
		t.Fatalf("static executor model client = %#v, want static-model", reg)
	}
	result := host.ModelsForAuth(
		context.Background(), &coreauth.Auth{
			ID:       "plugin-auth",
			Provider: "plugin-provider",
		},
	)
	if result.Handled {
		t.Fatalf("static-only executor handled per-auth models: %#v", result)
	}
	if modelsForAuthCalled {
		t.Fatal("ModelsForAuth was called for a static-only executor")
	}
}

func TestRegisterExecutorsBothScopeKeepsStaticAndOAuthModels(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider: fakeAuthProvider{identifier: "plugin-provider"},
					ModelProvider: modelProviderFunc{
						staticModels: func(
							ctx context.Context,
							req pluginapi.StaticModelRequest,
						) (pluginapi.ModelResponse, error) {
							return pluginapi.ModelResponse{
								Provider: "plugin-provider",
								Models:   []pluginapi.ModelInfo{{ID: "static-model"}},
							}, nil
						},
						modelsForAuth: func(
							ctx context.Context,
							req pluginapi.AuthModelRequest,
						) (pluginapi.ModelResponse, error) {
							return pluginapi.ModelResponse{
								Provider: "plugin-provider",
								Models:   []pluginapi.ModelInfo{{ID: "oauth-model"}},
							}, nil
						},
					},
					Executor:           &fakeExecutor{identifier: "plugin-provider"},
					ExecutorModelScope: pluginapi.ExecutorModelScopeBoth,
				},
			},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)

	clientID := pluginExecutorModelClientID("alpha", "plugin-provider")
	reg := modelRegistry.clients[clientID]
	if reg == nil || reg.provider != "plugin-provider" || len(reg.models) != 1 ||
		reg.models[0].ID != "static-model" {
		t.Fatalf("both-scope static model client = %#v, want static-model", reg)
	}
	result := host.ModelsForAuth(
		context.Background(), &coreauth.Auth{
			ID:       "plugin-auth",
			Provider: "plugin-provider",
		},
	)
	if !result.Handled || result.Provider != "plugin-provider" || len(result.Models) != 1 ||
		result.Models[0].ID != "oauth-model" {
		t.Fatalf("both-scope OAuth model result = %#v, want oauth-model", result)
	}
}

func TestRegisterExecutorsDropsResultsAfterRuntimeInvalidation(t *testing.T) {
	manager := newFakeExecutorManager()
	host := New()
	staleExecutor := &executorAdapter{
		host:     host,
		pluginID: "stale",
		provider: "stale-provider",
	}
	manager.executors["stale-provider"] = staleExecutor
	host.executorProviders["stale-provider"] = struct{}{}

	invalidated := false
	exec := &fakeExecutor{
		identifierFunc: func() string {
			if !invalidated {
				invalidated = true
				host.InvalidateRuntime()
			}
			return "provider-a"
		},
	}
	host.snapshot.Store(
		&Snapshot{
			enabled: true, records: []capabilityRecord{
				{
					id: "alpha",
					plugin: pluginapi.Plugin{
						Capabilities: pluginapi.Capabilities{
							Executor: exec,
						},
					},
				},
			},
		},
	)

	host.RegisterExecutors(manager, nil)

	if manager.registerCalls != 0 {
		t.Fatalf("RegisterExecutor calls = %d, want none for stale snapshot", manager.registerCalls)
	}
	if _, okProvider := manager.executors["provider-a"]; okProvider {
		t.Fatal("provider-a executor was registered from a stale snapshot")
	}
	if manager.executors["stale-provider"] != staleExecutor {
		t.Fatalf(
			"stale-provider executor = %#v, want existing executor preserved",
			manager.executors["stale-provider"],
		)
	}
	if _, okProvider := host.executorProviders["stale-provider"]; okProvider {
		t.Fatal("runtime invalidation retained stale-provider ownership")
	}
}

func TestRegisterExecutorsFallbackUsesExecutorIdentifier(t *testing.T) {
	//goland:noinspection SpellCheckingInspection
	const normalizedProvider = "fallbackprovider"
	manager := newFakeExecutorManager()
	exec := &fakeExecutor{identifier: "  FallbackProvider  "}
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					Executor: exec,
				},
			},
		},
	)

	host.RegisterExecutors(manager, nil)

	adapter, okAdapter := manager.executors[normalizedProvider].(*executorAdapter)
	if !okAdapter {
		t.Fatalf("registered executor = %#v, want fallback executorAdapter", manager.executors[normalizedProvider])
	}
	if adapter.provider != normalizedProvider || adapter.executor != exec {
		t.Fatalf("adapter = %#v, want fallback provider executor", adapter)
	}
}

func TestRegisterExecutorsPrunesStaleProviderAfterMigration(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()
	exec := &fakeExecutor{identifier: "fallback-provider"}
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRegistrar: staticModelRegistrar("provider-a", "plugin-model"),
					Executor:       exec,
				},
			},
		},
	)
	host.modelProviders["alpha"] = "provider-a"
	host.modelRegistrations["alpha"] = pluginModelRegistration{
		pluginID:    "alpha",
		provider:    "provider-a",
		models:      []*registry.ModelInfo{{ID: "plugin-model"}},
		hasExecutor: true,
	}
	host.RegisterExecutors(manager, modelRegistry)

	host.modelProviders["alpha"] = "provider-b"
	host.modelRegistrations["alpha"] = pluginModelRegistration{
		pluginID:    "alpha",
		provider:    "provider-b",
		models:      []*registry.ModelInfo{{ID: "plugin-model"}},
		hasExecutor: true,
	}
	host.RegisterExecutors(manager, modelRegistry)

	if _, okProvider := manager.executors["provider-a"]; okProvider {
		t.Fatal("provider-a executor is still registered")
	}
	if manager.unregisters[0] != "provider-a" {
		t.Fatalf("unregistered providers = %#v, want provider-a", manager.unregisters)
	}
	adapter, okAdapter := manager.executors["provider-b"].(*executorAdapter)
	if !okAdapter {
		t.Fatalf("provider-b executor = %#v, want executorAdapter", manager.executors["provider-b"])
	}
	if adapter.executor != exec {
		t.Fatalf("provider-b adapter executor = %#v, want migrated executor", adapter.executor)
	}
	if _, okClient := modelRegistry.clients[pluginExecutorModelClientID("alpha", "provider-a")]; okClient {
		t.Fatal("provider-a executor model client is still registered")
	}
	if _, okClient := modelRegistry.clients[pluginExecutorModelClientID("alpha", "provider-b")]; !okClient {
		t.Fatal("provider-b executor model client was not registered")
	}
}

func TestRegisterExecutorsDoesNotUnregisterStaleProviderOwnedExternally(t *testing.T) {
	manager := newFakeExecutorManager()
	exec := &fakeExecutor{identifier: "fallback-provider"}
	host := newHostWithRecords(
		capabilityRecord{
			id: "alpha",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					Executor: exec,
				},
			},
		},
	)
	host.modelProviders["alpha"] = "provider-a"
	host.RegisterExecutors(manager, nil)

	external := &fakeProviderExecutor{provider: "provider-a"}
	manager.executors["provider-a"] = external
	host.modelProviders["alpha"] = "provider-b"
	host.RegisterExecutors(manager, nil)

	if len(manager.unregisters) != 0 {
		t.Fatalf("unregistered providers = %#v, want none for external owner", manager.unregisters)
	}
	if manager.executors["provider-a"] != external {
		t.Fatalf("provider-a executor = %#v, want external executor", manager.executors["provider-a"])
	}
	if _, okProvider := manager.executors["provider-b"]; !okProvider {
		t.Fatal("provider-b executor was not registered")
	}
}

func TestNormalizeRequestChainsByPriority(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestNormalizer: requestNormalizerFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{Body: append(req.Body, []byte("|high")...)}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestNormalizer: requestNormalizerFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{Body: append(req.Body, []byte("|low")...)}, nil
						},
					),
				},
			},
		},
	)

	got := host.NormalizeRequest(
		context.Background(),
		sdktranslator.FormatOpenAI,
		sdktranslator.FormatClaude,
		"model",
		[]byte("start"),
		false,
	)
	if string(got) != "start|high|low" {
		t.Fatalf("NormalizeRequest() = %q, want %q", got, "start|high|low")
	}
}

func TestTranslateRequestStopsAtFirstSuccessfulCandidate(t *testing.T) {
	calls := make([]string, 0, 2)
	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestTranslator: requestTranslatorFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							calls = append(calls, "high")
							return pluginapi.PayloadResponse{Body: []byte("translated-high")}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestTranslator: requestTranslatorFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							calls = append(calls, "low")
							return pluginapi.PayloadResponse{Body: []byte("translated-low")}, nil
						},
					),
				},
			},
		},
	)

	got, ok := host.TranslateRequest(
		context.Background(),
		sdktranslator.FormatOpenAI,
		sdktranslator.FormatClaude,
		"model",
		[]byte("input"),
		false,
	)
	if !ok {
		t.Fatal("TranslateRequest() ok = false, want true")
	}
	if string(got) != "translated-high" {
		t.Fatalf("TranslateRequest() = %q, want %q", got, "translated-high")
	}
	if fmt.Sprint(calls) != "[high]" {
		t.Fatalf("calls = %v, want [high]", calls)
	}
}

func TestAdaptersKeepPayloadOrTryNextOnErrorAndEmptyBody(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id:       "normalizer-error",
			priority: 30,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestNormalizer: requestNormalizerFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, fmt.Errorf("normalize failed")
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "normalizer-empty",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestNormalizer: requestNormalizerFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "normalizer-success",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestNormalizer: requestNormalizerFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{Body: []byte("kept-then-success")}, nil
						},
					),
				},
			},
		},
	)

	normalized := host.NormalizeRequest(
		context.Background(),
		sdktranslator.FormatOpenAI,
		sdktranslator.FormatClaude,
		"model",
		[]byte("original"),
		false,
	)
	if string(normalized) != "kept-then-success" {
		t.Fatalf("NormalizeRequest() = %q, want %q", normalized, "kept-then-success")
	}

	translatorHost := newHostWithRecords(
		capabilityRecord{
			id:       "translator-error",
			priority: 30,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestTranslator: requestTranslatorFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, fmt.Errorf("translate failed")
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "translator-empty",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestTranslator: requestTranslatorFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "translator-success",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestTranslator: requestTranslatorFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{Body: []byte("translated")}, nil
						},
					),
				},
			},
		},
	)

	translated, ok := translatorHost.TranslateRequest(
		context.Background(),
		sdktranslator.FormatOpenAI,
		sdktranslator.FormatClaude,
		"model",
		[]byte("original"),
		false,
	)
	if !ok {
		t.Fatal("TranslateRequest() ok = false, want true")
	}
	if string(translated) != "translated" {
		t.Fatalf("TranslateRequest() = %q, want %q", translated, "translated")
	}
}

func TestTranslatorPanicFusesPlugin(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id:       "panic-plugin",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestNormalizer: requestNormalizerFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							panic("normalize panic")
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "next-plugin",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestNormalizer: requestNormalizerFunc(
						func(ctx context.Context, req pluginapi.RequestTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{Body: append(req.Body, []byte("|next")...)}, nil
						},
					),
				},
			},
		},
	)

	got := host.NormalizeRequest(
		context.Background(),
		sdktranslator.FormatOpenAI,
		sdktranslator.FormatClaude,
		"model",
		[]byte("original"),
		false,
	)
	if string(got) != "original|next" {
		t.Fatalf("NormalizeRequest() = %q, want %q", got, "original|next")
	}
	if !host.isPluginFused("panic-plugin") {
		t.Fatal("panic-plugin was not fused")
	}
}

func TestTranslatorPanicFusesEveryHookPath(t *testing.T) {
	cases := []struct {
		name     string
		pluginID string
		call     func(*Host) ([]byte, bool)
	}{
		{
			name:     "request translator",
			pluginID: "request-translator-panic",
			call: func(host *Host) ([]byte, bool) {
				host.snapshot.Store(
					&Snapshot{
						enabled: true, records: []capabilityRecord{
							{
								id:       "request-translator-panic",
								priority: 10,
								plugin: pluginapi.Plugin{
									Capabilities: pluginapi.Capabilities{
										RequestTranslator: requestTranslatorFunc(
											func(
												ctx context.Context,
												req pluginapi.RequestTransformRequest,
											) (pluginapi.PayloadResponse, error) {
												panic("request translator panic")
											},
										),
									},
								},
							},
						},
					},
				)
				return host.TranslateRequest(
					context.Background(), sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, "model",
					[]byte("body"), false,
				)
			},
		},
		{
			name:     "response before normalizer",
			pluginID: "response-before-panic",
			call: func(host *Host) ([]byte, bool) {
				host.snapshot.Store(
					&Snapshot{
						enabled: true, records: []capabilityRecord{
							{
								id:       "response-before-panic",
								priority: 10,
								plugin: pluginapi.Plugin{
									Capabilities: pluginapi.Capabilities{
										ResponseBeforeTranslator: responseNormalizerFunc(
											func(
												ctx context.Context,
												req pluginapi.ResponseTransformRequest,
											) (pluginapi.PayloadResponse, error) {
												panic("response before panic")
											},
										),
									},
								},
							},
						},
					},
				)
				return host.NormalizeResponseBefore(
					context.Background(),
					sdktranslator.FormatOpenAI,
					sdktranslator.FormatClaude,
					"model",
					nil,
					nil,
					[]byte("body"),
					false,
				), false
			},
		},
		{
			name:     "response translator",
			pluginID: "response-translator-panic",
			call: func(host *Host) ([]byte, bool) {
				host.snapshot.Store(
					&Snapshot{
						enabled: true, records: []capabilityRecord{
							{
								id:       "response-translator-panic",
								priority: 10,
								plugin: pluginapi.Plugin{
									Capabilities: pluginapi.Capabilities{
										ResponseTranslator: responseTranslatorFunc(
											func(
												ctx context.Context,
												req pluginapi.ResponseTransformRequest,
											) (pluginapi.PayloadResponse, error) {
												panic("response translator panic")
											},
										),
									},
								},
							},
						},
					},
				)
				return host.TranslateResponse(
					context.Background(),
					sdktranslator.FormatOpenAI,
					sdktranslator.FormatClaude,
					"model",
					nil,
					nil,
					[]byte("body"),
					false,
				)
			},
		},
		{
			name:     "response after normalizer",
			pluginID: "response-after-panic",
			call: func(host *Host) ([]byte, bool) {
				host.snapshot.Store(
					&Snapshot{
						enabled: true, records: []capabilityRecord{
							{
								id:       "response-after-panic",
								priority: 10,
								plugin: pluginapi.Plugin{
									Capabilities: pluginapi.Capabilities{
										ResponseAfterTranslator: responseNormalizerFunc(
											func(
												ctx context.Context,
												req pluginapi.ResponseTransformRequest,
											) (pluginapi.PayloadResponse, error) {
												panic("response after panic")
											},
										),
									},
								},
							},
						},
					},
				)
				return host.NormalizeResponseAfter(
					context.Background(),
					sdktranslator.FormatOpenAI,
					sdktranslator.FormatClaude,
					"model",
					nil,
					nil,
					[]byte("body"),
					false,
				), false
			},
		},
	}

	for _, tt := range cases {
		t.Run(
			tt.name, func(t *testing.T) {
				host := New()
				got, _ := tt.call(host)
				if string(got) != "body" {
					t.Fatalf("hook result = %q, want original body", got)
				}
				if !host.isPluginFused(tt.pluginID) {
					t.Fatalf("%s was not fused", tt.pluginID)
				}
			},
		)
	}
}

func TestResponseNormalizersChainByPriority(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseBeforeTranslator: responseNormalizerFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{
								Body: append(req.Body, []byte("|before-high")...),
							}, nil
						},
					),
					ResponseAfterTranslator: responseNormalizerFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{
								Body: append(req.Body, []byte("|after-high")...),
							}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseBeforeTranslator: responseNormalizerFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{
								Body: append(req.Body, []byte("|before-low")...),
							}, nil
						},
					),
					ResponseAfterTranslator: responseNormalizerFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{
								Body: append(req.Body, []byte("|after-low")...),
							}, nil
						},
					),
				},
			},
		},
	)

	before := host.NormalizeResponseBefore(
		context.Background(), sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, "model",
		[]byte("original-request"), []byte("translated-request"), []byte("body"), true,
	)
	if string(before) != "body|before-high|before-low" {
		t.Fatalf("NormalizeResponseBefore() = %q, want %q", before, "body|before-high|before-low")
	}
	after := host.NormalizeResponseAfter(
		context.Background(), sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, "model",
		[]byte("original-request"), []byte("translated-request"), []byte("body"), true,
	)
	if string(after) != "body|after-high|after-low" {
		t.Fatalf("NormalizeResponseAfter() = %q, want %q", after, "body|after-high|after-low")
	}
}

func TestTranslateResponseStopsAtFirstSuccessfulCandidate(t *testing.T) {
	calls := make([]string, 0, 2)
	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseTranslator: responseTranslatorFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							calls = append(calls, "high")
							return pluginapi.PayloadResponse{Body: []byte("response-high")}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseTranslator: responseTranslatorFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							calls = append(calls, "low")
							return pluginapi.PayloadResponse{Body: []byte("response-low")}, nil
						},
					),
				},
			},
		},
	)

	got, ok := host.TranslateResponse(
		context.Background(), sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, "model", nil, nil,
		[]byte("input"), false,
	)
	if !ok {
		t.Fatal("TranslateResponse() ok = false, want true")
	}
	if string(got) != "response-high" {
		t.Fatalf("TranslateResponse() = %q, want %q", got, "response-high")
	}
	if fmt.Sprint(calls) != "[high]" {
		t.Fatalf("calls = %v, want [high]", calls)
	}
}

func TestInterceptRequestChainsByPriorityAndHeaders(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							ctx context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							if req.SourceFormat != "openai" || req.Model != "normalized" ||
								req.RequestedModel != "requested" {
								t.Fatalf("unexpected request context: %#v", req)
							}
							return pluginapi.RequestInterceptResponse{
								Headers: http.Header{"X-Plugin": []string{"high"}},
								Body:    append(req.Body, []byte("|high")...),
							}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							ctx context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							return pluginapi.RequestInterceptResponse{
								Headers:      http.Header{"X-Plugin": []string{"low"}, "X-Low": []string{"1"}},
								Body:         append(req.Body, []byte("|low")...),
								ClearHeaders: []string{"X-Remove"},
							}, nil
						},
					),
				},
			},
		},
	)
	headers := http.Header{"X-Remove": []string{"yes"}}

	got := host.InterceptRequestBeforeAuth(
		context.Background(), pluginapi.RequestInterceptRequest{
			SourceFormat:   "openai",
			Model:          "normalized",
			RequestedModel: "requested",
			Stream:         false,
			Headers:        headers,
			Body:           []byte("start"),
		},
	)

	if string(got.Body) != "start|high|low" {
		t.Fatalf("body = %q, want %q", got.Body, "start|high|low")
	}
	if got.Headers.Get("X-Plugin") != "low" || got.Headers.Get("X-Low") != "1" ||
		got.Headers.Get("X-Remove") != "" {
		t.Fatalf("headers = %#v", got.Headers)
	}
	if headers.Get("X-Plugin") != "" {
		t.Fatalf("input headers were mutated: %#v", headers)
	}
}

func TestInterceptRequestWithoutBodyChangePreservesOriginalBody(t *testing.T) {
	body := []byte("original")
	host := newHostWithRecords(
		capabilityRecord{
			id:       "headers-only",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							_ context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							if string(req.Body) != "original" {
								t.Fatalf("body = %q, want original", req.Body)
							}
							req.Body[0] = 'X'
							return pluginapi.RequestInterceptResponse{
								Headers: http.Header{"X-Plugin": []string{"yes"}},
							}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "observer",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							_ context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							if string(req.Body) != "original" || req.Headers.Get("X-Plugin") != "yes" {
								t.Fatalf(
									"unexpected next request: body = %q, headers = %#v",
									req.Body,
									req.Headers,
								)
							}
							return pluginapi.RequestInterceptResponse{}, nil
						},
					),
				},
			},
		},
	)

	got := host.InterceptRequestAfterAuth(
		context.Background(), pluginapi.RequestInterceptRequest{
			Body: body,
		},
	)
	if got.Body != nil || string(body) != "original" || got.Headers.Get("X-Plugin") != "yes" {
		t.Fatalf("unexpected response: body = %q, headers = %#v, original = %q", got.Body, got.Headers, body)
	}
}

func TestInterceptRequestAfterAuthPassesTargetFormat(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "after",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							ctx context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							if req.SourceFormat != "openai" || req.ToFormat != "codex" {
								t.Fatalf(
									"request formats = %q -> %q, want openai -> codex",
									req.SourceFormat,
									req.ToFormat,
								)
							}
							return pluginapi.RequestInterceptResponse{
								Body: append(req.Body, []byte("|after")...),
							}, nil
						},
					),
				},
			},
		},
	)

	got := host.InterceptRequestAfterAuth(
		context.Background(), pluginapi.RequestInterceptRequest{
			SourceFormat: "openai",
			ToFormat:     "codex",
			Model:        "gpt-5.4",
			Body:         []byte("body"),
		},
	)

	if string(got.Body) != "body|after" {
		t.Fatalf("body = %q, want body|after", got.Body)
	}
}

func TestInterceptRequestChainsPathWithoutMutatingInput(t *testing.T) {
	metadata := map[string]any{coreexecutor.RequestPathMetadataKey: "/v1/chat/completions"}
	host := newHostWithRecords(
		capabilityRecord{
			id: "first", priority: 20, plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							_ context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							if req.Metadata[coreexecutor.RequestPathMetadataKey] != "/v1/chat/completions" {
								t.Fatalf("initial interceptor metadata = %#v", req.Metadata)
							}
							return pluginapi.RequestInterceptResponse{Path: " /v1/images/generations "}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id: "second", priority: 10, plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							_ context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							if req.Metadata[coreexecutor.RequestPathMetadataKey] != "/v1/images/generations" {
								t.Fatalf("path not propagated to next interceptor: %#v", req.Metadata)
							}
							req.Metadata[coreexecutor.RequestPathMetadataKey] = "/mutated"
							return pluginapi.RequestInterceptResponse{Path: "/v1/images/edits"}, nil
						},
					),
				},
			},
		},
	)
	result := host.InterceptRequestBeforeAuth(
		context.Background(), pluginapi.RequestInterceptRequest{Metadata: metadata},
	)
	if result.Path != "/v1/images/edits" || result.Body != nil ||
		metadata[coreexecutor.RequestPathMetadataKey] != "/v1/chat/completions" {
		t.Fatalf("interceptor path = %q, body = %q, input metadata = %#v", result.Path, result.Body, metadata)
	}
}

func TestInterceptorsSkipExceptedPlugin(t *testing.T) {
	originCalls := 0
	otherCalls := 0
	host := newHostWithRecords(
		capabilityRecord{
			id:       "origin",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							ctx context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							originCalls++
							return pluginapi.RequestInterceptResponse{
								Body: append(
									req.Body, []byte("|origin-request")...,
								),
							}, nil
						},
					),
					ResponseInterceptor: responseInterceptorFunc{
						interceptResponse: func(
							ctx context.Context,
							req pluginapi.ResponseInterceptRequest,
						) (pluginapi.ResponseInterceptResponse, error) {
							originCalls++
							return pluginapi.ResponseInterceptResponse{
								Body: append(
									req.Body, []byte("|origin-response")...,
								),
							}, nil
						},
					},
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(
							ctx context.Context,
							req pluginapi.StreamChunkInterceptRequest,
						) (pluginapi.StreamChunkInterceptResponse, error) {
							originCalls++
							return pluginapi.StreamChunkInterceptResponse{
								Body: append(
									req.Body, []byte("|origin-stream")...,
								),
							}, nil
						},
					},
				},
			},
		},
		capabilityRecord{
			id:       "other",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							ctx context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							otherCalls++
							return pluginapi.RequestInterceptResponse{
								Body: append(
									req.Body, []byte("|other-request")...,
								),
							}, nil
						},
					),
					ResponseInterceptor: responseInterceptorFunc{
						interceptResponse: func(
							ctx context.Context,
							req pluginapi.ResponseInterceptRequest,
						) (pluginapi.ResponseInterceptResponse, error) {
							otherCalls++
							return pluginapi.ResponseInterceptResponse{
								Body: append(
									req.Body, []byte("|other-response")...,
								),
							}, nil
						},
					},
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(
							ctx context.Context,
							req pluginapi.StreamChunkInterceptRequest,
						) (pluginapi.StreamChunkInterceptResponse, error) {
							otherCalls++
							return pluginapi.StreamChunkInterceptResponse{
								Body: append(
									req.Body, []byte("|other-stream")...,
								),
							}, nil
						},
					},
				},
			},
		},
	)

	reqOut := host.InterceptRequestBeforeAuthExcept(
		context.Background(), pluginapi.RequestInterceptRequest{Body: []byte("body")}, "origin",
	)
	afterOut := host.InterceptRequestAfterAuthExcept(
		context.Background(), pluginapi.RequestInterceptRequest{Body: []byte("body")}, "origin",
	)
	respOut := host.InterceptResponseExcept(
		context.Background(), pluginapi.ResponseInterceptRequest{Body: []byte("body")}, "origin",
	)
	streamOut := host.InterceptStreamChunkExcept(
		context.Background(), pluginapi.StreamChunkInterceptRequest{Body: []byte("body")}, "origin",
	)

	if originCalls != 0 {
		t.Fatalf("origin plugin calls = %d, want 0", originCalls)
	}
	if otherCalls != 4 {
		t.Fatalf("other plugin calls = %d, want 4", otherCalls)
	}
	if string(reqOut.Body) != "body|other-request" {
		t.Fatalf("request body = %q, want body|other-request", reqOut.Body)
	}
	if string(afterOut.Body) != "body|other-request" {
		t.Fatalf("after-auth request body = %q, want body|other-request", afterOut.Body)
	}
	if string(respOut.Body) != "body|other-response" {
		t.Fatalf("response body = %q, want body|other-response", respOut.Body)
	}
	if string(streamOut.Body) != "body|other-stream" {
		t.Fatalf("stream body = %q, want body|other-stream", streamOut.Body)
	}
}

func TestResponseInterceptorsChainAndStreamHistory(t *testing.T) {
	var seenHistory [][]byte
	var sawSecondResponse bool
	var sawSecondStream bool
	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseInterceptor: responseInterceptorFunc{
						interceptResponse: func(
							ctx context.Context,
							req pluginapi.ResponseInterceptRequest,
						) (pluginapi.ResponseInterceptResponse, error) {
							return pluginapi.ResponseInterceptResponse{
								Headers: http.Header{"X-Response": []string{"high"}},
								Body:    append(req.Body, []byte("|high")...),
							}, nil
						},
					},
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(
							ctx context.Context,
							req pluginapi.StreamChunkInterceptRequest,
						) (pluginapi.StreamChunkInterceptResponse, error) {
							seenHistory = req.HistoryChunks
							return pluginapi.StreamChunkInterceptResponse{
								Headers: http.Header{"X-Stream": []string{"high"}},
								Body:    append(req.Body, []byte("|high")...),
							}, nil
						},
					},
				},
			},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseInterceptor: responseInterceptorFunc{
						interceptResponse: func(
							ctx context.Context,
							req pluginapi.ResponseInterceptRequest,
						) (pluginapi.ResponseInterceptResponse, error) {
							if string(req.Body) != "body|high" {
								t.Fatalf("second response interceptor body = %q, want body|high", req.Body)
							}
							if req.ResponseHeaders.Get("X-Response") != "high" {
								t.Fatalf(
									"second response interceptor headers = %#v, want high header",
									req.ResponseHeaders,
								)
							}
							sawSecondResponse = true
							return pluginapi.ResponseInterceptResponse{
								Headers: http.Header{
									"X-Response": []string{"low"},
									"X-Low":      []string{"1"},
								},
								ClearHeaders: []string{"X-Remove"},
								Body:         append(req.Body, []byte("|low")...),
							}, nil
						},
					},
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(
							ctx context.Context,
							req pluginapi.StreamChunkInterceptRequest,
						) (pluginapi.StreamChunkInterceptResponse, error) {
							if string(req.Body) != "chunk|high" {
								t.Fatalf("second stream interceptor body = %q, want chunk|high", req.Body)
							}
							if req.ResponseHeaders.Get("X-Stream") != "high" {
								t.Fatalf(
									"second stream interceptor headers = %#v, want high header",
									req.ResponseHeaders,
								)
							}
							if len(req.HistoryChunks) != 1 || string(req.HistoryChunks[0]) != "first" {
								t.Fatalf("second stream interceptor history = %#v", req.HistoryChunks)
							}
							seenHistory = req.HistoryChunks
							sawSecondStream = true
							return pluginapi.StreamChunkInterceptResponse{
								Headers:      http.Header{"X-Stream": []string{"low"}, "X-Low": []string{"1"}},
								ClearHeaders: []string{"X-Remove"},
								Body:         append(req.Body, []byte("|low")...),
							}, nil
						},
					},
				},
			},
		},
	)

	nonStream := host.InterceptResponse(
		context.Background(), pluginapi.ResponseInterceptRequest{
			SourceFormat:   "openai",
			Model:          "normalized",
			RequestedModel: "requested",
			ResponseHeaders: http.Header{
				"Content-Type": []string{"application/json"},
				"X-Remove":     []string{"yes"},
			},
			Body:       []byte("body"),
			StatusCode: http.StatusOK,
		},
	)
	if string(nonStream.Body) != "body|high|low" || nonStream.Headers.Get("X-Response") != "low" ||
		nonStream.Headers.Get("X-Low") != "1" {
		t.Fatalf("non-stream result = %#v", nonStream)
	}
	if nonStream.Headers.Get("X-Remove") != "" {
		t.Fatalf("non-stream headers kept cleared value: %#v", nonStream.Headers)
	}
	if !sawSecondResponse {
		t.Fatal("second response interceptor was not called")
	}

	stream := host.InterceptStreamChunk(
		context.Background(), pluginapi.StreamChunkInterceptRequest{
			SourceFormat:   "openai",
			Model:          "normalized",
			RequestedModel: "requested",
			ResponseHeaders: http.Header{
				"Content-Type": []string{"text/event-stream"},
				"X-Remove":     []string{"yes"},
			},
			Body:          []byte("chunk"),
			HistoryChunks: [][]byte{[]byte("first")},
			ChunkIndex:    1,
		},
	)
	if string(stream.Body) != "chunk|high|low" || stream.Headers.Get("X-Stream") != "low" ||
		stream.Headers.Get("X-Low") != "1" {
		t.Fatalf("stream result = %#v", stream)
	}
	if stream.Headers.Get("X-Remove") != "" {
		t.Fatalf("stream headers kept cleared value: %#v", stream.Headers)
	}
	if len(seenHistory) != 1 || string(seenHistory[0]) != "first" {
		t.Fatalf("history = %#v", seenHistory)
	}
	if !sawSecondStream {
		t.Fatal("second stream interceptor was not called")
	}
}

func TestStreamChunkSchemaPayloadAndHeaderContracts(t *testing.T) {
	for schemaVersion := uint32(0); schemaVersion <= pluginabi.SchemaVersion; schemaVersion++ {
		t.Run(
			fmt.Sprintf("schema-%d", schemaVersion), func(t *testing.T) {
				originalRequest := []byte("original")
				requestBody := []byte("request")
				history := [][]byte{[]byte("history")}
				var captured []pluginapi.StreamChunkInterceptRequest
				interceptor := responseInterceptorFunc{
					interceptStreamChunk: func(
						_ context.Context,
						req pluginapi.StreamChunkInterceptRequest,
					) (pluginapi.StreamChunkInterceptResponse, error) {
						captured = append(captured, req)
						if len(req.OriginalRequest) > 0 {
							req.OriginalRequest[0] = 'X'
						}
						if len(req.RequestBody) > 0 {
							req.RequestBody[0] = 'X'
						}
						if len(req.HistoryChunks) > 0 && len(req.HistoryChunks[0]) > 0 {
							req.HistoryChunks[0][0] = 'X'
						}
						return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
					},
				}
				host := newHostWithRecords(
					capabilityRecord{
						id: "stream",
						plugin: pluginapi.Plugin{
							SchemaVersion: schemaVersion,
							Capabilities:  pluginapi.Capabilities{StreamChunkInterceptor: interceptor},
						},
					},
				)

				baseRequest := pluginapi.StreamChunkInterceptRequest{
					OriginalRequest: originalRequest,
					RequestBody:     requestBody,
					Body:            []byte("chunk"),
					HistoryChunks:   history,
				}
				payloadRequest := baseRequest
				payloadRequest.ChunkIndex = 0
				host.InterceptStreamChunk(context.Background(), payloadRequest)
				headerRequest := baseRequest
				headerRequest.ChunkIndex = pluginapi.StreamChunkHeaderInitIndex
				host.InterceptStreamChunk(context.Background(), headerRequest)

				if len(captured) != 2 {
					t.Fatalf("interceptor calls = %d, want 2", len(captured))
				}
				normalizedSchema := normalizedPluginSchemaVersion(schemaVersion)
				payload := captured[0]
				if got, want := len(payload.OriginalRequest) >
					0, normalizedSchema <
					pluginabi.SchemaVersionStreamChunkOmitRequestBody; got !=
					want {
					t.Fatalf("payload OriginalRequest present = %t, want %t", got, want)
				}
				if got, want := len(payload.RequestBody) >
					0, normalizedSchema <
					pluginabi.SchemaVersionStreamChunkOmitRequestBody; got !=
					want {
					t.Fatalf("payload RequestBody present = %t, want %t", got, want)
				}
				if got, want := len(payload.HistoryChunks) >
					0, normalizedSchema <
					pluginabi.SchemaVersionStreamChunkOmitHistory; got !=
					want {
					t.Fatalf("payload HistoryChunks present = %t, want %t", got, want)
				}
				header := captured[1]
				if len(header.OriginalRequest) == 0 || len(header.RequestBody) == 0 ||
					len(header.HistoryChunks) == 0 {
					t.Fatalf("header-init request omitted retained fields: %#v", header)
				}
				if string(originalRequest) != "original" || string(requestBody) != "request" ||
					string(history[0]) != "history" {
					t.Fatalf(
						"interceptor mutated caller input: original=%q request=%q history=%q", originalRequest,
						requestBody, history[0],
					)
				}
			},
		)
	}
}

func TestStreamChunkSchemaClonesAreIsolatedPerLegacyPlugin(t *testing.T) {
	var secondOriginal string
	var secondRequest string
	var secondHistory string
	first := responseInterceptorFunc{
		interceptStreamChunk: func(
			_ context.Context,
			req pluginapi.StreamChunkInterceptRequest,
		) (pluginapi.StreamChunkInterceptResponse, error) {
			req.OriginalRequest[0] = 'X'
			req.RequestBody[0] = 'X'
			req.HistoryChunks[0][0] = 'X'
			return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
		},
	}
	second := responseInterceptorFunc{
		interceptStreamChunk: func(
			_ context.Context,
			req pluginapi.StreamChunkInterceptRequest,
		) (pluginapi.StreamChunkInterceptResponse, error) {
			secondOriginal = string(req.OriginalRequest)
			secondRequest = string(req.RequestBody)
			secondHistory = string(req.HistoryChunks[0])
			return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id:       "first",
			priority: 20,
			plugin: pluginapi.Plugin{
				SchemaVersion: 1,
				Capabilities:  pluginapi.Capabilities{StreamChunkInterceptor: first},
			},
		},
		capabilityRecord{
			id:       "second",
			priority: 10,
			plugin: pluginapi.Plugin{
				SchemaVersion: 1,
				Capabilities:  pluginapi.Capabilities{StreamChunkInterceptor: second},
			},
		},
	)
	req := pluginapi.StreamChunkInterceptRequest{
		OriginalRequest: []byte("original"),
		RequestBody:     []byte("request"),
		Body:            []byte("chunk"),
		HistoryChunks:   [][]byte{[]byte("history")},
		ChunkIndex:      0,
	}
	host.InterceptStreamChunk(context.Background(), req)
	if secondOriginal != "original" || secondRequest != "request" || secondHistory != "history" {
		t.Fatalf(
			"second plugin observed mutation: original=%q request=%q history=%q", secondOriginal, secondRequest,
			secondHistory,
		)
	}
	if string(req.OriginalRequest) != "original" || string(req.RequestBody) != "request" ||
		string(req.HistoryChunks[0]) != "history" {
		t.Fatalf("caller request was mutated: %#v", req)
	}
}

func TestStreamChunkPayloadPolicyReflectsMixedPluginSchemas(t *testing.T) {
	interceptor := responseInterceptorFunc{
		interceptStreamChunk: func(
			_ context.Context,
			req pluginapi.StreamChunkInterceptRequest,
		) (pluginapi.StreamChunkInterceptResponse, error) {
			return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "legacy",
			plugin: pluginapi.Plugin{
				SchemaVersion: 0,
				Capabilities:  pluginapi.Capabilities{StreamChunkInterceptor: interceptor},
			},
		},
		capabilityRecord{
			id: "modern",
			plugin: pluginapi.Plugin{
				SchemaVersion: pluginabi.SchemaVersion,
				Capabilities:  pluginapi.Capabilities{StreamChunkInterceptor: interceptor},
			},
		},
	)
	if !host.StreamChunkPayloadIncludesRequestBody() || !host.StreamChunkPayloadIncludesHistory() {
		t.Fatal("mixed schemas must retain payload request bodies and history for legacy plugin")
	}
	if !host.HasStreamInterceptorsExcept("legacy") || host.StreamChunkPayloadIncludesRequestBodyExcept("legacy") ||
		!host.StreamChunkPayloadIncludesRequestBodyExcept("modern") || host.HasResponseInterceptorsExcept("") {
		t.Fatal("skipped plugins must not affect stream snapshots or activate response interception")
	}
	host.mu.Lock()
	host.fused["legacy"] = "test"
	host.mu.Unlock()
	if host.StreamChunkPayloadIncludesRequestBody() || host.StreamChunkPayloadIncludesHistory() {
		t.Fatal("fused legacy plugin must not keep payload request bodies or history enabled")
	}

	schemaThree := newHostWithRecords(
		capabilityRecord{
			id: "schema-three",
			plugin: pluginapi.Plugin{
				SchemaVersion: pluginabi.SchemaVersionStreamChunkOmitRequestBody,
				Capabilities:  pluginapi.Capabilities{StreamChunkInterceptor: interceptor},
			},
		},
	)
	if schemaThree.StreamChunkPayloadIncludesRequestBody() || !schemaThree.StreamChunkPayloadIncludesHistory() {
		t.Fatal("schema 3 should omit payload request bodies and retain history")
	}
}

func TestWebSocketObserversCloneSanitizeSkipAndFuse(t *testing.T) {
	originCalls := 0
	secondCalls := 0
	var secondEvent pluginapi.WebSocketResponseEvent
	origin := webSocketObserverFunc(
		func(context.Context, pluginapi.WebSocketResponseEvent) error {
			originCalls++
			return nil
		},
	)
	mutating := webSocketObserverFunc(
		func(_ context.Context, event pluginapi.WebSocketResponseEvent) error {
			event.Payload[0] = 'X'
			event.Metadata["safe"] = "mutated"
			event.Metadata["nested"].(map[string]any)["value"] = "mutated"
			return nil
		},
	)
	second := webSocketObserverFunc(
		func(_ context.Context, event pluginapi.WebSocketResponseEvent) error {
			secondCalls++
			secondEvent = event
			return nil
		},
	)
	panicking := webSocketObserverFunc(
		func(context.Context, pluginapi.WebSocketResponseEvent) error {
			panic("observer panic")
		},
	)
	host := newHostWithRecords(
		capabilityRecord{
			id: "origin", priority: 40,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{WebSocketResponseObserver: origin}},
		},
		capabilityRecord{
			id: "mutating", priority: 30,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{WebSocketResponseObserver: mutating}},
		},
		capabilityRecord{
			id: "panic", priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{WebSocketResponseObserver: panicking},
			},
		},
		capabilityRecord{
			id: "second", priority: 10,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{WebSocketResponseObserver: second}},
		},
	)
	event := pluginapi.WebSocketResponseEvent{
		RequestID: "request",
		Payload:   []byte("payload"),
		Metadata: map[string]any{
			"safe":          "original",
			"token":         "secret",
			"authorization": "Bearer secret",
			"nested": map[string]any{
				"value":      "original",
				"api_secret": "secret",
			},
		},
	}
	host.ObserveWebSocketResponseEventExcept(context.Background(), event, "origin")
	if originCalls != 0 {
		t.Fatalf("initiating observer calls = %d, want 0", originCalls)
	}
	if secondCalls != 1 || string(secondEvent.Payload) != "payload" ||
		secondEvent.Metadata["safe"] != "original" ||
		secondEvent.Metadata["nested"].(map[string]any)["value"] != "original" {
		t.Fatalf("second observer event = %#v, calls=%d", secondEvent, secondCalls)
	}
	if _, ok := secondEvent.Metadata["token"]; ok {
		t.Fatalf("observer metadata retained token: %#v", secondEvent.Metadata)
	}
	if _, ok := secondEvent.Metadata["authorization"]; ok {
		t.Fatalf("observer metadata retained authorization: %#v", secondEvent.Metadata)
	}
	if _, ok := secondEvent.Metadata["nested"].(map[string]any)["api_secret"]; ok {
		t.Fatalf("observer metadata retained nested secret: %#v", secondEvent.Metadata)
	}
	if string(event.Payload) != "payload" || event.Metadata["safe"] != "original" ||
		event.Metadata["nested"].(map[string]any)["value"] != "original" {
		t.Fatalf("observer mutated caller event: %#v", event)
	}
	if !host.isPluginFused("panic") {
		t.Fatal("panicking websocket observer was not fused")
	}
}

func TestWebSocketResponseCallbackExpiresOnCloseAndRequestCancellation(t *testing.T) {
	calls := 0
	host := newHostWithRecords(
		capabilityRecord{
			id: "observer",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					WebSocketResponseObserver: webSocketObserverFunc(
						func(context.Context, pluginapi.WebSocketResponseEvent) error {
							calls++
							return nil
						},
					),
				},
			},
		},
	)
	ctx, cancel := context.WithCancel(context.Background())
	callback, closeCallback := host.OpenWebSocketResponseCallback(ctx, "")
	if callback == nil {
		t.Fatal("OpenWebSocketResponseCallback() returned nil callback")
	}
	callback(pluginapi.WebSocketResponseEvent{Payload: []byte("first")})
	closeCallback()
	closeCallback()
	callback(pluginapi.WebSocketResponseEvent{Payload: []byte("after-close")})
	if calls != 1 {
		t.Fatalf("observer calls after close = %d, want 1", calls)
	}

	callback, closeCallback = host.OpenWebSocketResponseCallback(ctx, "")
	cancel()
	callback(pluginapi.WebSocketResponseEvent{Payload: []byte("after-cancel")})
	closeCallback()
	if calls != 1 {
		t.Fatalf("observer calls after request cancellation = %d, want 1", calls)
	}
}

func TestRPCWebSocketObserverRequiresSchemaFourAndSanitizesEvent(t *testing.T) {
	plugin := validTestPlugin("rpc-websocket")
	plugin.Capabilities.WebSocketResponseObserver = webSocketObserverFunc(
		func(context.Context, pluginapi.WebSocketResponseEvent) error { return nil },
	)
	legacyLookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
	legacyLookup.schemaVersion = pluginabi.SchemaVersionStreamChunkOmitRequestBody
	legacy, errLegacy := registerRPCPlugin(
		context.Background(), New(), "rpc-websocket", legacyLookup, pluginabi.MethodPluginRegister, nil,
	)
	if errLegacy != nil {
		t.Fatalf("legacy registerRPCPlugin() error = %v", errLegacy)
	}
	if legacy.Capabilities.WebSocketResponseObserver != nil {
		t.Fatal("schema 3 unexpectedly enabled websocket observer")
	}

	lookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
	lookup.schemaVersion = pluginabi.SchemaVersionWebSocketResponseObserver
	var captured rpcWebSocketResponseEvent
	lookup.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
		pluginabi.MethodWebSocketResponseEvent: func(_ context.Context, raw []byte) ([]byte, error) {
			if errUnmarshal := json.Unmarshal(raw, &captured); errUnmarshal != nil {
				return nil, errUnmarshal
			}
			return marshalRPCResult(rpcEmptyResponse{})
		},
	}
	registered, errRegister := registerRPCPlugin(
		context.Background(), New(), "rpc-websocket", lookup, pluginabi.MethodPluginRegister, nil,
	)
	if errRegister != nil {
		t.Fatalf("registerRPCPlugin() error = %v", errRegister)
	}
	observer := registered.Capabilities.WebSocketResponseObserver
	if observer == nil {
		t.Fatal("schema 4 websocket observer = nil")
	}
	if errObserve := observer.ObserveWebSocketResponseEvent(
		context.Background(), pluginapi.WebSocketResponseEvent{
			Payload:  []byte("payload"),
			Metadata: map[string]any{"safe": "value", "token": "secret"},
		},
	); errObserve != nil {
		t.Fatalf("ObserveWebSocketResponseEvent() error = %v", errObserve)
	}
	if captured.HostCallbackID == "" || string(captured.Payload) != "payload" ||
		captured.Metadata["safe"] != "value" {
		t.Fatalf("RPC websocket event = %#v", captured)
	}
	if _, ok := captured.Metadata["token"]; ok {
		t.Fatalf("RPC websocket metadata retained token: %#v", captured.Metadata)
	}
}

func TestQuotaResponseSummaryIsNotAliased(t *testing.T) {
	response := pluginapi.QuotaFetchResponse{
		Summary: []pluginapi.QuotaMetric{{Key: "credits_used", Value: 1740.28}},
	}
	copied := cloneQuotaFetchResponse(response)
	copied.Summary[0].Value = 0
	if response.Summary[0].Value != 1740.28 {
		t.Fatalf("quota response summary was mutated: %#v", response.Summary)
	}
}

func TestQuotaProviderListFetchResetAndUnsupportedContracts(t *testing.T) {
	sharedResponse := pluginapi.QuotaFetchResponse{
		Subscription: &pluginapi.QuotaSubscription{Plan: "pro", TierName: "Pro"},
		Groups: []pluginapi.QuotaGroup{
			{
				DisplayName: "Requests",
				Buckets: []pluginapi.QuotaBucket{
					{
						Window: "daily", RemainingFraction: 0.75,
					},
				},
			},
		},
	}
	fetchCalls := 0
	resetCalls := 0
	provider := quotaProviderStub{
		identifier: "quota-plugin",
		describe: func(context.Context, pluginapi.QuotaDescribeRequest) (pluginapi.QuotaDescribeResponse, error) {
			return pluginapi.QuotaDescribeResponse{
				SupportedProviders: []string{" OpenAI ", "openai", "Claude"},
				DisplayName:        "Quota Plugin",
				SupportsReset:      true,
			}, nil
		},
		fetch: func(_ context.Context, req pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
			fetchCalls++
			if req.Provider != "openai" || req.HTTPClient == nil || req.Host.AuthDir != "/tmp/auth" {
				t.Fatalf("FetchQuota request = %#v", req)
			}
			req.StorageJSON[0] = 'X'
			req.Metadata["nested"].(map[string]any)["value"] = "mutated"
			req.Attributes["region"] = "mutated"
			return sharedResponse, nil
		},
		reset: func(_ context.Context, req pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error) {
			resetCalls++
			if req.Provider != "openai" || req.HTTPClient == nil {
				t.Fatalf("ResetQuota request = %#v", req)
			}
			return pluginapi.QuotaResetResponse{Success: true, Message: "reset"}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id:   "quota-plugin",
			meta: pluginapi.Metadata{Name: "Metadata Name"},
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{QuotaProvider: provider},
			},
		},
	)
	host.runtimeConfig = &config.Config{AuthDir: "/tmp/auth"}

	providers := host.QuotaProviders(context.Background())
	if len(providers) != 1 || providers[0].PluginID != "quota-plugin" ||
		providers[0].Provider != "quota-plugin" || providers[0].DisplayName != "Quota Plugin" ||
		!providers[0].SupportsReset || !reflect.DeepEqual(
		providers[0].SupportedProviders, []string{"claude", "openai"},
	) {
		t.Fatalf("QuotaProviders() = %#v", providers)
	}
	if identifiers := host.QuotaProviderIdentifiers(); !reflect.DeepEqual(
		identifiers,
		[]string{"quota-plugin"},
	) {
		t.Fatalf("QuotaProviderIdentifiers() = %#v", identifiers)
	}
	if !host.HasQuotaProvider("openai") || !host.HasQuotaProviderForPlugin("quota-plugin") {
		t.Fatal("quota provider lookup did not match declared provider and plugin ID")
	}

	request := pluginapi.QuotaFetchRequest{
		Provider:    " OpenAI ",
		StorageJSON: []byte(`{"token":"secret"}`),
		Metadata:    map[string]any{"nested": map[string]any{"value": "original"}},
		Attributes:  map[string]string{"region": "original"},
	}
	response, handled, errFetch := host.FetchQuota(context.Background(), request)
	if errFetch != nil || !handled || fetchCalls != 1 || response.Subscription == nil ||
		response.Subscription.Plan != "pro" || response.Groups[0].Buckets[0].RemainingFraction != 0.75 {
		t.Fatalf(
			"FetchQuota() response=%#v handled=%t calls=%d error=%v",
			response,
			handled,
			fetchCalls,
			errFetch,
		)
	}
	if request.StorageJSON[0] != '{' || request.Metadata["nested"].(map[string]any)["value"] != "original" ||
		request.Attributes["region"] != "original" {
		t.Fatalf("FetchQuota() mutated caller request: %#v", request)
	}
	response.Subscription.Plan = "mutated"
	response.Groups[0].Buckets[0].RemainingFraction = 0
	if sharedResponse.Subscription.Plan != "pro" ||
		sharedResponse.Groups[0].Buckets[0].RemainingFraction != 0.75 {
		t.Fatalf("FetchQuota() returned aliased plugin response: %#v", sharedResponse)
	}

	reset, resetHandled, errReset := host.ResetQuota(
		context.Background(), pluginapi.QuotaResetRequest{Provider: "openai"},
	)
	if errReset != nil || !resetHandled || resetCalls != 1 || !reset.Success || reset.Message != "reset" {
		t.Fatalf(
			"ResetQuota() response=%#v handled=%t calls=%d error=%v",
			reset,
			resetHandled,
			resetCalls,
			errReset,
		)
	}

	unsupported := quotaProviderStub{
		identifier: "unsupported",
		describe: func(context.Context, pluginapi.QuotaDescribeRequest) (pluginapi.QuotaDescribeResponse, error) {
			return pluginapi.QuotaDescribeResponse{}, pluginapi.ErrQuotaUnsupported
		},
		fetch: func(context.Context, pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
			return pluginapi.QuotaFetchResponse{}, pluginapi.ErrQuotaUnsupported
		},
		reset: func(context.Context, pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error) {
			return pluginapi.QuotaResetResponse{}, pluginapi.ErrQuotaUnsupported
		},
	}
	unsupportedHost := newHostWithRecords(
		capabilityRecord{
			id: "unsupported",
			plugin: pluginapi.Plugin{
				Metadata:     pluginapi.Metadata{Name: "Unsupported"},
				Capabilities: pluginapi.Capabilities{QuotaProvider: unsupported},
			},
		},
	)
	if listed := unsupportedHost.QuotaProviders(context.Background()); len(listed) != 1 ||
		listed[0].Provider != "unsupported" {
		t.Fatalf("unsupported provider list = %#v, want identifier fallback", listed)
	}
	if _, unsupportedHandled, errUnsupported := unsupportedHost.FetchQuota(
		context.Background(), pluginapi.QuotaFetchRequest{Provider: "unsupported"},
	); errUnsupported != nil || unsupportedHandled {
		t.Fatalf("unsupported FetchQuota() handled=%t error=%v", unsupportedHandled, errUnsupported)
	}
	if _, unsupportedHandled, errUnsupported := unsupportedHost.ResetQuota(
		context.Background(), pluginapi.QuotaResetRequest{Provider: "unsupported"},
	); errUnsupported != nil || unsupportedHandled {
		t.Fatalf("unsupported ResetQuota() handled=%t error=%v", unsupportedHandled, errUnsupported)
	}
}

func TestQuotaProviderPluginIDFallbackDoesNotRequireIdentifier(t *testing.T) {
	fetchCalls := 0
	provider := quotaProviderStub{
		fetch: func(context.Context, pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
			fetchCalls++
			return pluginapi.QuotaFetchResponse{}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "quota-no-identifier",
			plugin: pluginapi.Plugin{
				Metadata:     pluginapi.Metadata{Name: "Quota without identifier"},
				Capabilities: pluginapi.Capabilities{QuotaProvider: provider},
			},
		},
	)
	if providers := host.QuotaProviders(context.Background()); len(providers) != 1 ||
		providers[0].Provider != "quota-no-identifier" {
		t.Fatalf("QuotaProviders() = %#v, want plugin ID fallback", providers)
	}
	if !host.HasQuotaProvider("quota-no-identifier") {
		t.Fatal("HasQuotaProvider() = false for plugin ID fallback")
	}
	if _, handled, errFetch := host.FetchQuota(
		context.Background(), pluginapi.QuotaFetchRequest{Provider: "quota-no-identifier"},
	); errFetch != nil || !handled || fetchCalls != 1 {
		t.Fatalf("FetchQuota() handled=%t calls=%d error=%v", handled, fetchCalls, errFetch)
	}
}

func TestQuotaPluginSelectorMatchesReadOnlyDispatch(t *testing.T) {
	ctx := context.Background()
	describeCalls := make(map[string]int)
	fetchCalls := 0
	plugin := func(id, identifier string, priority int, supported ...string) capabilityRecord {
		return capabilityRecord{
			id: id, priority: priority,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					QuotaProvider: quotaProviderStub{
						identifier: identifier,
						describe: func(
							context.Context,
							pluginapi.QuotaDescribeRequest,
						) (pluginapi.QuotaDescribeResponse, error) {
							describeCalls[id]++
							return pluginapi.QuotaDescribeResponse{SupportedProviders: supported}, nil
						},
						fetch: func(_ context.Context, req pluginapi.QuotaFetchRequest) (
							pluginapi.QuotaFetchResponse,
							error,
						) {
							fetchCalls++
							return pluginapi.QuotaFetchResponse{
								Subscription: &pluginapi.QuotaSubscription{Plan: id + "/" + req.AuthIndex},
							}, nil
						},
					},
				},
			},
		}
	}
	described := plugin("fixture-described", "descriptor", 30, "copilot", "shared", "also-shared")
	direct := plugin("fixture-direct", "copilot", 20)
	direct.plugin.Capabilities.AuthProvider = fakeAuthProvider{identifier: "auth-alias"}
	other := plugin("fixture-other", "copilot", 10, "shared")
	host := newHostWithRecords(described, direct, other)
	selectPlugin := host.QuotaPluginSelector(ctx)
	cases := []struct{ provider, pluginID string }{
		{" Copilot ", "fixture-direct"}, {"auth-alias", "fixture-direct"},
		{"fixture-direct", "fixture-direct"}, {"shared", "fixture-described"},
		{"also-shared", "fixture-described"}, {"missing", ""}, {"shared", "fixture-described"},
	}
	for _, tc := range cases {
		if got := selectPlugin(tc.provider); got != tc.pluginID {
			t.Fatalf("plugin for %q = %q, want %q", tc.provider, got, tc.pluginID)
		}
	}
	if fetchCalls != 0 || !reflect.DeepEqual(
		describeCalls, map[string]int{
			"fixture-direct": 1, "fixture-described": 1, "fixture-other": 1,
		},
	) {
		t.Fatalf("listing called fetch %d times or repeated describe: %v", fetchCalls, describeCalls)
	}
	for _, tc := range cases {
		req := pluginapi.QuotaFetchRequest{Provider: tc.provider, AuthIndex: "fixture-index"}
		response, handled, err := host.FetchQuota(ctx, req)
		if tc.pluginID == "" {
			if handled || err != nil {
				t.Fatalf("missing provider: handled=%v err=%v", handled, err)
			}
			continue
		}
		if !handled || err != nil || response.Subscription == nil ||
			response.Subscription.Plan != tc.pluginID+"/fixture-index" {
			t.Fatalf("legacy fetch for %q: response=%#v handled=%v err=%v", tc.provider, response, handled, err)
		}
	}
	host.fused["fixture-direct"] = "synthetic unavailable plugin"
	if got := host.QuotaPluginSelector(ctx)("copilot"); got != "fixture-other" {
		t.Fatalf("plugin after fusion = %q, want fixture-other", got)
	}
	req := pluginapi.QuotaFetchRequest{Provider: "copilot", AuthIndex: "fixture-index"}
	if _, handled, err := host.FetchQuotaByPlugin(ctx, "fixture-direct", req); handled || err != nil {
		t.Fatalf("unavailable explicit fetch: handled=%v err=%v", handled, err)
	}
	if response, handled, err := host.FetchQuota(ctx, req); !handled || err != nil || response.Subscription == nil ||
		response.Subscription.Plan != "fixture-other/fixture-index" {
		t.Fatalf("fallback fetch: response=%#v handled=%v err=%v", response, handled, err)
	}
}

func TestQuotaProviderRPCContract(t *testing.T) {
	plugin := validTestPlugin("rpc-quota")
	plugin.Capabilities.QuotaProvider = quotaProviderStub{identifier: "rpc-quota"}
	lookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
	lookup.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
		pluginabi.MethodQuotaIdentifier: func(context.Context, []byte) ([]byte, error) {
			return marshalRPCResult(rpcIdentifierResponse{Identifier: "rpc-quota"})
		},
		pluginabi.MethodQuotaDescribe: func(_ context.Context, raw []byte) ([]byte, error) {
			var req pluginapi.QuotaDescribeRequest
			if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
				return nil, errUnmarshal
			}
			return marshalRPCResult(
				pluginapi.QuotaDescribeResponse{
					SupportedProviders: []string{"openai"}, SupportsReset: true,
				},
			)
		},
		pluginabi.MethodQuotaFetch: func(_ context.Context, raw []byte) ([]byte, error) {
			var req rpcQuotaFetchRequest
			if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
				return nil, errUnmarshal
			}
			if req.Provider != "openai" || req.HostCallbackID == "" || req.HTTPClient != nil {
				t.Fatalf("RPC FetchQuota request = %#v", req)
			}
			return marshalRPCResult(
				pluginapi.QuotaFetchResponse{
					Groups: []pluginapi.QuotaGroup{
						{Buckets: []pluginapi.QuotaBucket{{RemainingFraction: 0.5}}},
					},
				},
			)
		},
		pluginabi.MethodQuotaReset: func(_ context.Context, raw []byte) ([]byte, error) {
			var req rpcQuotaResetRequest
			if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
				return nil, errUnmarshal
			}
			if req.Provider != "openai" || req.HostCallbackID == "" || req.HTTPClient != nil {
				t.Fatalf("RPC ResetQuota request = %#v", req)
			}
			return marshalRPCResult(pluginapi.QuotaResetResponse{Success: true})
		},
	}
	registered, errRegister := registerRPCPlugin(
		context.Background(), New(), "rpc-quota", lookup, pluginabi.MethodPluginRegister, nil,
	)
	if errRegister != nil {
		t.Fatalf("registerRPCPlugin() error = %v", errRegister)
	}
	provider := registered.Capabilities.QuotaProvider
	if provider == nil || provider.Identifier() != "rpc-quota" {
		t.Fatalf("registered quota provider = %#v", provider)
	}
	description, errDescribe := provider.DescribeQuota(context.Background(), pluginapi.QuotaDescribeRequest{})
	if errDescribe != nil || !description.SupportsReset || !reflect.DeepEqual(
		description.SupportedProviders, []string{"openai"},
	) {
		t.Fatalf("DescribeQuota() = %#v, error=%v", description, errDescribe)
	}
	response, errFetch := provider.FetchQuota(
		context.Background(),
		pluginapi.QuotaFetchRequest{Provider: "openai", HTTPClient: New().newHTTPClient(nil)},
	)
	if errFetch != nil || response.Groups[0].Buckets[0].RemainingFraction != 0.5 {
		t.Fatalf("FetchQuota() = %#v, error=%v", response, errFetch)
	}
	reset, errReset := provider.ResetQuota(
		context.Background(),
		pluginapi.QuotaResetRequest{Provider: "openai", HTTPClient: New().newHTTPClient(nil)},
	)
	if errReset != nil || !reset.Success {
		t.Fatalf("ResetQuota() = %#v, error=%v", reset, errReset)
	}
}

func TestQuotaProviderRPCExplicitUnsupportedAllowsFallback(t *testing.T) {
	plugin := validTestPlugin("rpc-quota-unsupported")
	plugin.Capabilities.QuotaProvider = quotaProviderStub{identifier: "rpc-quota-unsupported"}
	lookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
	lookup.methodHandlers = map[string]func(context.Context, []byte) ([]byte, error){
		pluginabi.MethodQuotaDescribe: func(context.Context, []byte) ([]byte, error) {
			return marshalRPCError("method_not_found", "describe unsupported"), nil
		},
		pluginabi.MethodQuotaFetch: func(context.Context, []byte) ([]byte, error) {
			return marshalRPCError("unsupported_method", "fetch unsupported"), nil
		},
		pluginabi.MethodQuotaReset: func(context.Context, []byte) ([]byte, error) {
			return marshalRPCError("unknown_method", "reset unsupported"), nil
		},
	}
	registered, errRegister := registerRPCPlugin(
		context.Background(), New(), "rpc-quota-unsupported", lookup, pluginabi.MethodPluginRegister, nil,
	)
	if errRegister != nil {
		t.Fatalf("registerRPCPlugin() error = %v", errRegister)
	}
	host := newHostWithRecords(capabilityRecord{id: "rpc-quota-unsupported", plugin: registered})
	if _, handled, errDescribe := host.DescribeQuota(
		context.Background(), "rpc-quota-unsupported",
	); errDescribe != nil || handled {
		t.Fatalf("DescribeQuota() handled=%t error=%v", handled, errDescribe)
	}
	if _, handled, errFetch := host.FetchQuotaByPlugin(
		context.Background(), "rpc-quota-unsupported", pluginapi.QuotaFetchRequest{},
	); errFetch != nil || handled {
		t.Fatalf("FetchQuotaByPlugin() handled=%t error=%v", handled, errFetch)
	}
	if _, handled, errReset := host.ResetQuotaByPlugin(
		context.Background(), "rpc-quota-unsupported", pluginapi.QuotaResetRequest{},
	); errReset != nil || handled {
		t.Fatalf("ResetQuotaByPlugin() handled=%t error=%v", handled, errReset)
	}
}

func TestInterceptorsSkipErrorsAndFusePanics(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id:       "error",
			priority: 30,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							ctx context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							return pluginapi.RequestInterceptResponse{}, fmt.Errorf("request failed")
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "panic",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							ctx context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							panic("request panic")
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "success",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							ctx context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							return pluginapi.RequestInterceptResponse{
								Body: append(
									req.Body, []byte("|success")...,
								),
							}, nil
						},
					),
				},
			},
		},
	)

	got := host.InterceptRequestBeforeAuth(
		context.Background(), pluginapi.RequestInterceptRequest{Body: []byte("body")},
	)
	if string(got.Body) != "body|success" {
		t.Fatalf("body = %q, want body|success", got.Body)
	}
	if !host.isPluginFused("panic") {
		t.Fatal("panic plugin was not fused")
	}
}

func TestStreamInterceptorsDropChunkStopsChain(t *testing.T) {
	var lowCalled bool
	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(
							ctx context.Context,
							req pluginapi.StreamChunkInterceptRequest,
						) (pluginapi.StreamChunkInterceptResponse, error) {
							return pluginapi.StreamChunkInterceptResponse{
								Headers:      http.Header{"X-Stream": []string{"high"}},
								Body:         append(req.Body, []byte("|high")...),
								DropChunk:    true,
								ClearHeaders: nil,
							}, nil
						},
					},
				},
			},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(
							ctx context.Context,
							req pluginapi.StreamChunkInterceptRequest,
						) (pluginapi.StreamChunkInterceptResponse, error) {
							lowCalled = true
							return pluginapi.StreamChunkInterceptResponse{
								Headers: http.Header{"X-Stream": []string{"low"}},
								Body:    append(req.Body, []byte("|low")...),
							}, nil
						},
					},
				},
			},
		},
	)

	got := host.InterceptStreamChunk(
		context.Background(), pluginapi.StreamChunkInterceptRequest{
			SourceFormat:   "openai",
			Model:          "normalized",
			RequestedModel: "requested",
			Body:           []byte("chunk"),
		},
	)
	if lowCalled {
		t.Fatal("low-priority stream interceptor should not be called after DropChunk")
	}
	if !got.DropChunk {
		t.Fatal("DropChunk = false, want true")
	}
	if string(got.Body) != "chunk|high" {
		t.Fatalf("body = %q, want chunk|high", got.Body)
	}
	if got.Headers.Get("X-Stream") != "high" {
		t.Fatalf("headers = %#v, want high header", got.Headers)
	}
}

func TestHasStreamInterceptorsReflectsActiveStreamInterceptors(t *testing.T) {
	requestOnly := newHostWithRecords(
		capabilityRecord{
			id: "request",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							ctx context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							return pluginapi.RequestInterceptResponse{Body: req.Body}, nil
						},
					),
				},
			},
		},
	)
	if requestOnly.HasStreamInterceptors() {
		t.Fatal("HasStreamInterceptors() = true, want false for request-only plugins")
	}

	responseOnly := newHostWithRecords(
		capabilityRecord{
			id: "response",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseInterceptor: responseInterceptorFunc{
						interceptResponse: func(
							ctx context.Context,
							req pluginapi.ResponseInterceptRequest,
						) (pluginapi.ResponseInterceptResponse, error) {
							return pluginapi.ResponseInterceptResponse{Body: req.Body}, nil
						},
					},
				},
			},
		},
	)
	if responseOnly.HasStreamInterceptors() {
		t.Fatal("HasStreamInterceptors() = true, want false for response-only plugins")
	}

	streamHost := newHostWithRecords(
		capabilityRecord{
			id: "stream",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					StreamChunkInterceptor: responseInterceptorFunc{
						interceptStreamChunk: func(
							ctx context.Context,
							req pluginapi.StreamChunkInterceptRequest,
						) (pluginapi.StreamChunkInterceptResponse, error) {
							return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
						},
					},
				},
			},
		},
	)
	if !streamHost.HasStreamInterceptors() {
		t.Fatal("HasStreamInterceptors() = false, want true for stream interceptors")
	}
	streamHost.mu.Lock()
	streamHost.fused["stream"] = "test fused"
	streamHost.mu.Unlock()
	if streamHost.HasStreamInterceptors() {
		t.Fatal("HasStreamInterceptors() = true, want false after interceptor plugin is fused")
	}
}

func TestHasRequestInterceptorsReflectsActiveRequestInterceptors(t *testing.T) {
	responseOnly := newHostWithRecords(
		capabilityRecord{
			id: "response",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseInterceptor: responseInterceptorFunc{
						interceptResponse: func(
							ctx context.Context,
							req pluginapi.ResponseInterceptRequest,
						) (pluginapi.ResponseInterceptResponse, error) {
							return pluginapi.ResponseInterceptResponse{Body: req.Body}, nil
						},
					},
				},
			},
		},
	)
	if responseOnly.HasRequestInterceptors() {
		t.Fatal("HasRequestInterceptors() = true, want false for response-only plugins")
	}

	requestHost := newHostWithRecords(
		capabilityRecord{
			id: "request",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: requestInterceptorFunc(
						func(
							ctx context.Context,
							req pluginapi.RequestInterceptRequest,
						) (pluginapi.RequestInterceptResponse, error) {
							return pluginapi.RequestInterceptResponse{Body: req.Body}, nil
						},
					),
				},
			},
		},
	)
	if !requestHost.HasRequestInterceptors() {
		t.Fatal("HasRequestInterceptors() = false, want true for request interceptors")
	}
	requestHost.mu.Lock()
	requestHost.fused["request"] = "test fused"
	requestHost.mu.Unlock()
	if requestHost.HasRequestInterceptors() {
		t.Fatal("HasRequestInterceptors() = true, want false after request plugin is fused")
	}
}

func TestInterceptorsDoNotMutateInputs(t *testing.T) {
	t.Run(
		"request", func(t *testing.T) {
			headers := http.Header{"X-Request": []string{"input"}}
			metadata := map[string]any{
				"nested":    map[string]any{"value": "original"},
				"items":     []any{map[string]any{"value": "original"}},
				"strings":   []string{"original"},
				"bytes":     []byte("original"),
				"labels":    map[string]string{"name": "original"},
				"values":    url.Values{"name": []string{"original"}},
				"mapSlice":  map[string][]string{"name": {"original"}},
				"sliceMap":  []map[string]string{{"name": "original"}},
				"aliasMap":  stringSliceAlias{"original"},
				"aliasList": mapSliceAlias{{"name": "original"}},
				"key":       "value",
			}
			body := []byte("request-body")
			host := newHostWithRecords(
				capabilityRecord{
					id: "request",
					plugin: pluginapi.Plugin{
						Capabilities: pluginapi.Capabilities{
							RequestInterceptor: requestInterceptorFunc(
								func(
									ctx context.Context,
									req pluginapi.RequestInterceptRequest,
								) (pluginapi.RequestInterceptResponse, error) {
									req.Headers.Set("X-Request", "mutated")
									req.Body[0] = 'R'
									req.Metadata["key"] = "mutated"
									req.Metadata["nested"].(map[string]any)["value"] = "mutated"
									req.Metadata["items"].([]any)[0].(map[string]any)["value"] = "mutated"
									req.Metadata["strings"].([]string)[0] = "mutated"
									req.Metadata["bytes"].([]byte)[0] = 'M'
									req.Metadata["labels"].(map[string]string)["name"] = "mutated"
									req.Metadata["values"].(url.Values)["name"][0] = "mutated"
									req.Metadata["mapSlice"].(map[string][]string)["name"][0] = "mutated"
									req.Metadata["sliceMap"].([]map[string]string)[0]["name"] = "mutated"
									req.Metadata["aliasMap"].(stringSliceAlias)[0] = "mutated"
									req.Metadata["aliasList"].(mapSliceAlias)[0]["name"] = "mutated"
									return pluginapi.RequestInterceptResponse{
										Body: append(
											req.Body, []byte("|ok")...,
										),
									}, nil
								},
							),
						},
					},
				},
			)

			got := host.InterceptRequestBeforeAuth(
				context.Background(), pluginapi.RequestInterceptRequest{
					Headers:  headers,
					Body:     body,
					Metadata: metadata,
				},
			)
			if headers.Get("X-Request") != "input" {
				t.Fatalf("request headers mutated: %#v", headers)
			}
			if string(body) != "request-body" {
				t.Fatalf("request body mutated: %q", body)
			}
			if metadata["key"] != "value" {
				t.Fatalf("request metadata mutated: %#v", metadata)
			}
			if metadata["nested"].(map[string]any)["value"] != "original" ||
				metadata["items"].([]any)[0].(map[string]any)["value"] != "original" {
				t.Fatalf("request nested metadata mutated: %#v", metadata)
			}
			if metadata["strings"].([]string)[0] != "original" ||
				string(metadata["bytes"].([]byte)) != "original" ||
				metadata["labels"].(map[string]string)["name"] != "original" {
				t.Fatalf("request nested metadata aliases mutated: %#v", metadata)
			}
			if metadata["values"].(url.Values)["name"][0] != "original" ||
				metadata["mapSlice"].(map[string][]string)["name"][0] != "original" {
				t.Fatalf("request map/slice metadata mutated: %#v", metadata)
			}
			if metadata["sliceMap"].([]map[string]string)[0]["name"] != "original" ||
				metadata["aliasMap"].(stringSliceAlias)[0] != "original" ||
				metadata["aliasList"].(mapSliceAlias)[0]["name"] != "original" {
				t.Fatalf("request alias metadata mutated: %#v", metadata)
			}
			if !strings.HasSuffix(string(got.Body), "|ok") {
				t.Fatalf("request result body = %q", got.Body)
			}
		},
	)

	t.Run(
		"response", func(t *testing.T) {
			requestHeaders := http.Header{"X-Request": []string{"input"}}
			responseHeaders := http.Header{"X-Response": []string{"input"}}
			originalRequest := []byte("original")
			requestBody := []byte("request")
			body := []byte("body")
			metadata := map[string]any{
				"nested":    map[string]any{"value": "original"},
				"items":     []any{map[string]any{"value": "original"}},
				"strings":   []string{"original"},
				"bytes":     []byte("original"),
				"labels":    map[string]string{"name": "original"},
				"values":    url.Values{"name": []string{"original"}},
				"mapSlice":  map[string][]string{"name": {"original"}},
				"sliceMap":  []map[string]string{{"name": "original"}},
				"aliasMap":  stringSliceAlias{"original"},
				"aliasList": mapSliceAlias{{"name": "original"}},
				"key":       "value",
			}
			host := newHostWithRecords(
				capabilityRecord{
					id: "response",
					plugin: pluginapi.Plugin{
						Capabilities: pluginapi.Capabilities{
							ResponseInterceptor: responseInterceptorFunc{
								interceptResponse: func(
									ctx context.Context,
									req pluginapi.ResponseInterceptRequest,
								) (pluginapi.ResponseInterceptResponse, error) {
									req.RequestHeaders.Set("X-Request", "mutated")
									req.ResponseHeaders.Set("X-Response", "mutated")
									req.OriginalRequest[0] = 'O'
									req.RequestBody[0] = 'R'
									req.Body[0] = 'B'
									req.Metadata["key"] = "mutated"
									req.Metadata["nested"].(map[string]any)["value"] = "mutated"
									req.Metadata["items"].([]any)[0].(map[string]any)["value"] = "mutated"
									req.Metadata["strings"].([]string)[0] = "mutated"
									req.Metadata["bytes"].([]byte)[0] = 'M'
									req.Metadata["labels"].(map[string]string)["name"] = "mutated"
									req.Metadata["values"].(url.Values)["name"][0] = "mutated"
									req.Metadata["mapSlice"].(map[string][]string)["name"][0] = "mutated"
									req.Metadata["sliceMap"].([]map[string]string)[0]["name"] = "mutated"
									req.Metadata["aliasMap"].(stringSliceAlias)[0] = "mutated"
									req.Metadata["aliasList"].(mapSliceAlias)[0]["name"] = "mutated"
									return pluginapi.ResponseInterceptResponse{
										Body: append(
											req.Body, []byte("|ok")...,
										),
									}, nil
								},
							},
						},
					},
				},
			)

			got := host.InterceptResponse(
				context.Background(), pluginapi.ResponseInterceptRequest{
					RequestHeaders:  requestHeaders,
					ResponseHeaders: responseHeaders,
					OriginalRequest: originalRequest,
					RequestBody:     requestBody,
					Body:            body,
					Metadata:        metadata,
				},
			)
			if requestHeaders.Get("X-Request") != "input" {
				t.Fatalf("request headers mutated: %#v", requestHeaders)
			}
			if responseHeaders.Get("X-Response") != "input" {
				t.Fatalf("response headers mutated: %#v", responseHeaders)
			}
			if string(originalRequest) != "original" {
				t.Fatalf("original request mutated: %q", originalRequest)
			}
			if string(requestBody) != "request" {
				t.Fatalf("request body mutated: %q", requestBody)
			}
			if string(body) != "body" {
				t.Fatalf("response body mutated: %q", body)
			}
			if metadata["key"] != "value" {
				t.Fatalf("response metadata mutated: %#v", metadata)
			}
			if metadata["nested"].(map[string]any)["value"] != "original" ||
				metadata["items"].([]any)[0].(map[string]any)["value"] != "original" {
				t.Fatalf("response nested metadata mutated: %#v", metadata)
			}
			if metadata["strings"].([]string)[0] != "original" ||
				string(metadata["bytes"].([]byte)) != "original" ||
				metadata["labels"].(map[string]string)["name"] != "original" {
				t.Fatalf("response nested metadata aliases mutated: %#v", metadata)
			}
			if metadata["values"].(url.Values)["name"][0] != "original" ||
				metadata["mapSlice"].(map[string][]string)["name"][0] != "original" {
				t.Fatalf("response map/slice metadata mutated: %#v", metadata)
			}
			if metadata["sliceMap"].([]map[string]string)[0]["name"] != "original" ||
				metadata["aliasMap"].(stringSliceAlias)[0] != "original" ||
				metadata["aliasList"].(mapSliceAlias)[0]["name"] != "original" {
				t.Fatalf("response alias metadata mutated: %#v", metadata)
			}
			if !strings.HasSuffix(string(got.Body), "|ok") {
				t.Fatalf("response result body = %q", got.Body)
			}
		},
	)

	t.Run(
		"stream", func(t *testing.T) {
			requestHeaders := http.Header{"X-Request": []string{"input"}}
			responseHeaders := http.Header{"X-Response": []string{"input"}}
			originalRequest := []byte("original")
			requestBody := []byte("request")
			body := []byte("chunk")
			history := [][]byte{[]byte("first")}
			metadata := map[string]any{
				"nested":    map[string]any{"value": "original"},
				"items":     []any{map[string]any{"value": "original"}},
				"strings":   []string{"original"},
				"bytes":     []byte("original"),
				"labels":    map[string]string{"name": "original"},
				"values":    url.Values{"name": []string{"original"}},
				"mapSlice":  map[string][]string{"name": {"original"}},
				"sliceMap":  []map[string]string{{"name": "original"}},
				"aliasMap":  stringSliceAlias{"original"},
				"aliasList": mapSliceAlias{{"name": "original"}},
				"key":       "value",
			}
			host := newHostWithRecords(
				capabilityRecord{
					id: "stream",
					plugin: pluginapi.Plugin{
						Capabilities: pluginapi.Capabilities{
							StreamChunkInterceptor: responseInterceptorFunc{
								interceptStreamChunk: func(
									ctx context.Context,
									req pluginapi.StreamChunkInterceptRequest,
								) (pluginapi.StreamChunkInterceptResponse, error) {
									req.RequestHeaders.Set("X-Request", "mutated")
									req.ResponseHeaders.Set("X-Response", "mutated")
									req.OriginalRequest[0] = 'O'
									req.RequestBody[0] = 'R'
									req.Body[0] = 'C'
									req.HistoryChunks[0][0] = 'F'
									req.Metadata["key"] = "mutated"
									req.Metadata["nested"].(map[string]any)["value"] = "mutated"
									req.Metadata["items"].([]any)[0].(map[string]any)["value"] = "mutated"
									req.Metadata["strings"].([]string)[0] = "mutated"
									req.Metadata["bytes"].([]byte)[0] = 'M'
									req.Metadata["labels"].(map[string]string)["name"] = "mutated"
									req.Metadata["values"].(url.Values)["name"][0] = "mutated"
									req.Metadata["mapSlice"].(map[string][]string)["name"][0] = "mutated"
									req.Metadata["sliceMap"].([]map[string]string)[0]["name"] = "mutated"
									req.Metadata["aliasMap"].(stringSliceAlias)[0] = "mutated"
									req.Metadata["aliasList"].(mapSliceAlias)[0]["name"] = "mutated"
									return pluginapi.StreamChunkInterceptResponse{
										Body: append(
											req.Body, []byte("|ok")...,
										),
									}, nil
								},
							},
						},
					},
				},
			)

			got := host.InterceptStreamChunk(
				context.Background(), pluginapi.StreamChunkInterceptRequest{
					RequestHeaders:  requestHeaders,
					ResponseHeaders: responseHeaders,
					OriginalRequest: originalRequest,
					RequestBody:     requestBody,
					Body:            body,
					HistoryChunks:   history,
					Metadata:        metadata,
				},
			)
			if requestHeaders.Get("X-Request") != "input" {
				t.Fatalf("request headers mutated: %#v", requestHeaders)
			}
			if responseHeaders.Get("X-Response") != "input" {
				t.Fatalf("response headers mutated: %#v", responseHeaders)
			}
			if string(originalRequest) != "original" {
				t.Fatalf("original request mutated: %q", originalRequest)
			}
			if string(requestBody) != "request" {
				t.Fatalf("request body mutated: %q", requestBody)
			}
			if string(body) != "chunk" {
				t.Fatalf("stream body mutated: %q", body)
			}
			if string(history[0]) != "first" {
				t.Fatalf("history mutated: %#v", history)
			}
			if metadata["key"] != "value" {
				t.Fatalf("stream metadata mutated: %#v", metadata)
			}
			if metadata["nested"].(map[string]any)["value"] != "original" ||
				metadata["items"].([]any)[0].(map[string]any)["value"] != "original" {
				t.Fatalf("stream nested metadata mutated: %#v", metadata)
			}
			if metadata["strings"].([]string)[0] != "original" ||
				string(metadata["bytes"].([]byte)) != "original" ||
				metadata["labels"].(map[string]string)["name"] != "original" {
				t.Fatalf("stream nested metadata aliases mutated: %#v", metadata)
			}
			if metadata["values"].(url.Values)["name"][0] != "original" ||
				metadata["mapSlice"].(map[string][]string)["name"][0] != "original" {
				t.Fatalf("stream map/slice metadata mutated: %#v", metadata)
			}
			if metadata["sliceMap"].([]map[string]string)[0]["name"] != "original" ||
				metadata["aliasMap"].(stringSliceAlias)[0] != "original" ||
				metadata["aliasList"].(mapSliceAlias)[0]["name"] != "original" {
				t.Fatalf("stream alias metadata mutated: %#v", metadata)
			}
			if !strings.HasSuffix(string(got.Body), "|ok") {
				t.Fatalf("stream result body = %q", got.Body)
			}
		},
	)

	t.Run(
		"pointers-and-cycle", func(t *testing.T) {
			type pointerMetadata struct {
				Value string
				Items []string
			}

			structValue := &pointerMetadata{Value: "original", Items: []string{"original"}}
			mapValue := &map[string][]string{"names": {"original"}}
			sliceValue := &[]string{"original"}
			aliasMapValue := &mapSliceAlias{{"name": "original"}}
			var interfaceValue any = &pointerMetadata{Value: "original", Items: []string{"original"}}
			//goland:noinspection SpellCheckingInspection
			const interfacePointerKey = "iface_ptr"
			cycle := map[string]any{}
			cycle["self"] = cycle

			metadata := map[string]any{
				"struct_ptr":        structValue,
				"map_ptr":           mapValue,
				"slice_ptr":         sliceValue,
				"alias_ptr":         aliasMapValue,
				interfacePointerKey: interfaceValue,
				"cycle":             cycle,
			}

			host := newHostWithRecords(
				capabilityRecord{
					id: "pointer",
					plugin: pluginapi.Plugin{
						Capabilities: pluginapi.Capabilities{
							RequestInterceptor: requestInterceptorFunc(
								func(
									ctx context.Context,
									req pluginapi.RequestInterceptRequest,
								) (pluginapi.RequestInterceptResponse, error) {
									req.Metadata["struct_ptr"].(*pointerMetadata).Value = "mutated"
									req.Metadata["struct_ptr"].(*pointerMetadata).Items[0] = "mutated"
									(*req.Metadata["map_ptr"].(*map[string][]string))["names"][0] = "mutated"
									(*req.Metadata["slice_ptr"].(*[]string))[0] = "mutated"
									(*req.Metadata["alias_ptr"].(*mapSliceAlias))[0]["name"] = "mutated"
									req.Metadata[interfacePointerKey].(*pointerMetadata).Value = "mutated"
									if clonedCycle, ok := req.Metadata["cycle"].(map[string]any); ok {
										clonedCycle["marker"] = "mutated"
										clonedCycle["self"] = "mutated"
									}
									return pluginapi.RequestInterceptResponse{Body: []byte("ok")}, nil
								},
							),
						},
					},
				},
			)

			_ = host.InterceptRequestBeforeAuth(
				context.Background(), pluginapi.RequestInterceptRequest{Metadata: metadata},
			)

			if structValue.Value != "original" || structValue.Items[0] != "original" {
				t.Fatalf("struct pointer metadata mutated: %#v", structValue)
			}
			if (*mapValue)["names"][0] != "original" {
				t.Fatalf("map pointer metadata mutated: %#v", mapValue)
			}
			if (*sliceValue)[0] != "original" {
				t.Fatalf("slice pointer metadata mutated: %#v", sliceValue)
			}
			if (*aliasMapValue)[0]["name"] != "original" {
				t.Fatalf("alias pointer metadata mutated: %#v", aliasMapValue)
			}
			if interfaceStruct, ok := interfaceValue.(*pointerMetadata); !ok || interfaceStruct.Value != "original" ||
				interfaceStruct.Items[0] != "original" {
				t.Fatalf("interface pointer metadata mutated: %#v", interfaceValue)
			}
			if _, ok := cycle["self"].(map[string]any); !ok {
				t.Fatalf("cycle metadata structure changed unexpectedly: %#v", cycle)
			}
			if _, ok := cycle["marker"]; ok {
				t.Fatalf("cycle metadata mutated: %#v", cycle)
			}
		},
	)
}

func TestResponseHooksKeepPayloadOrTryNextOnErrorAndEmptyBody(t *testing.T) {
	normalizerHost := newHostWithRecords(
		capabilityRecord{
			id:       "before-error",
			priority: 30,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseBeforeTranslator: responseNormalizerFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, fmt.Errorf("before failed")
						},
					),
					ResponseAfterTranslator: responseNormalizerFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, fmt.Errorf("after failed")
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "before-empty",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseBeforeTranslator: responseNormalizerFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, nil
						},
					),
					ResponseAfterTranslator: responseNormalizerFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "before-success",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseBeforeTranslator: responseNormalizerFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{Body: []byte("before-success")}, nil
						},
					),
					ResponseAfterTranslator: responseNormalizerFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{Body: []byte("after-success")}, nil
						},
					),
				},
			},
		},
	)

	before := normalizerHost.NormalizeResponseBefore(
		context.Background(), sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, "model", nil, nil,
		[]byte("original"), false,
	)
	if string(before) != "before-success" {
		t.Fatalf("NormalizeResponseBefore() = %q, want %q", before, "before-success")
	}
	after := normalizerHost.NormalizeResponseAfter(
		context.Background(), sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, "model", nil, nil,
		[]byte("original"), false,
	)
	if string(after) != "after-success" {
		t.Fatalf("NormalizeResponseAfter() = %q, want %q", after, "after-success")
	}

	translatorHost := newHostWithRecords(
		capabilityRecord{
			id:       "translator-error",
			priority: 30,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseTranslator: responseTranslatorFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, fmt.Errorf("translate failed")
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "translator-empty",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseTranslator: responseTranslatorFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, nil
						},
					),
				},
			},
		},
		capabilityRecord{
			id:       "translator-success",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseTranslator: responseTranslatorFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{Body: []byte("response-translated")}, nil
						},
					),
				},
			},
		},
	)

	translated, ok := translatorHost.TranslateResponse(
		context.Background(), sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, "model", nil, nil,
		[]byte("original"), false,
	)
	if !ok {
		t.Fatal("TranslateResponse() ok = false, want true")
	}
	if string(translated) != "response-translated" {
		t.Fatalf("TranslateResponse() = %q, want %q", translated, "response-translated")
	}
}

func TestUsageAdapterSeparatesExecutionIDAndHTTPTraceID(t *testing.T) {
	var captured pluginapi.UsageRecord
	plugin := usagePluginFunc(func(_ context.Context, record pluginapi.UsageRecord) { captured = record })
	host := newHostWithRecords(
		capabilityRecord{
			id: "usage-identity", plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{UsagePlugin: plugin}},
		},
	)
	record := coreusage.Record{
		ExecutionID: "b5db448b-3d6d-495c-9c71-f925b68926cb",
		RequestID:   "http-parent-1",
		Provider:    "codex",
		Model:       "gpt-6-luna",
	}
	adapter := &usageAdapter{host: host, pluginID: "usage-identity", plugin: plugin}
	adapter.HandleUsage(context.Background(), record)
	if captured.RequestID != record.ExecutionID || captured.TraceID != record.RequestID ||
		captured.RequestID == captured.TraceID || record.RequestID != "http-parent-1" {
		t.Fatalf("usage identity = %#v, original HTTP request ID = %q", captured, record.RequestID)
	}
}

func TestUsageAdapterPropagatesServiceTiers(t *testing.T) {
	tests := []struct {
		name         string
		contextTier  string
		record       coreusage.Record
		wantRequest  string
		wantResponse string
	}{
		{
			name:        "context tier",
			contextTier: "priority",
			record: coreusage.Record{
				Detail: coreusage.Detail{TotalTokens: 1},
			},
			wantRequest: "priority",
		},
		{
			name: "legacy service tier",
			record: coreusage.Record{
				ServiceTier: "flex",
				Detail:      coreusage.Detail{TotalTokens: 1},
			},
			wantRequest: "flex",
		},
		{
			name: "request service tier",
			record: coreusage.Record{
				RequestServiceTier: "priority",
				Detail:             coreusage.Detail{TotalTokens: 1},
			},
			wantRequest: "priority",
		},
		{
			name: "top level response tier",
			record: coreusage.Record{
				RequestServiceTier:   "flex",
				RequestedServiceTier: "auto",
				SentServiceTier:      " flex ",
				ResponseServiceTier:  "priority",
				Detail: coreusage.Detail{
					TotalTokens:         1,
					ResponseServiceTier: "default",
				},
			},
			wantRequest:  "flex",
			wantResponse: "priority",
		},
		{
			name: "detail response tier",
			record: coreusage.Record{
				RequestServiceTier: "flex",
				Detail: coreusage.Detail{
					TotalTokens:         1,
					ResponseServiceTier: "default",
				},
			},
			wantRequest:  "flex",
			wantResponse: "default",
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				var captured pluginapi.UsageRecord
				plugin := usagePluginFunc(
					func(_ context.Context, record pluginapi.UsageRecord) {
						captured = record
					},
				)
				host := newHostWithRecords(
					capabilityRecord{
						id: "usage-tier",
						plugin: pluginapi.Plugin{
							Capabilities: pluginapi.Capabilities{UsagePlugin: plugin},
						},
					},
				)
				adapter := &usageAdapter{host: host, pluginID: "usage-tier", plugin: plugin}
				ctx := context.Background()
				if tt.contextTier != "" {
					ctx = coreusage.WithServiceTier(ctx, tt.contextTier)
				}

				adapter.HandleUsage(ctx, tt.record)

				if captured.ServiceTier != tt.wantRequest || captured.RequestServiceTier != tt.wantRequest ||
					captured.ResponseServiceTier != tt.wantResponse {
					t.Fatalf(
						"captured tiers = (%q, %q, %q), want (%q, %q, %q)",
						captured.ServiceTier,
						captured.RequestServiceTier,
						captured.ResponseServiceTier,
						tt.wantRequest,
						tt.wantRequest,
						tt.wantResponse,
					)
				}
				if captured.RequestedServiceTier != strings.TrimSpace(tt.record.RequestedServiceTier) ||
					captured.SentServiceTier != strings.TrimSpace(tt.record.SentServiceTier) ||
					captured.EffectiveServiceTier != tt.wantResponse {
					t.Fatalf(
						"usage tier observations = (%q, %q, %q)", captured.RequestedServiceTier,
						captured.SentServiceTier, captured.EffectiveServiceTier,
					)
				}
				if captured.Detail.ResponseServiceTier != tt.wantResponse {
					t.Fatalf(
						"captured detail response tier = %q, want %q",
						captured.Detail.ResponseServiceTier,
						tt.wantResponse,
					)
				}
			},
		)
	}
}

func TestUsageAdapterPropagatesDeliveryTarget(t *testing.T) {
	var captured pluginapi.UsageRecord
	plugin := usagePluginFunc(
		func(_ context.Context, record pluginapi.UsageRecord) {
			captured = record
		},
	)
	adapter := &usageAdapter{pluginID: "usage-target", plugin: plugin}

	adapter.HandleUsage(
		context.Background(), coreusage.Record{
			BaseURL: "https://upstream.example/v1",
			Stream:  true,
		},
	)

	if captured.BaseURL != "https://upstream.example/v1" || !captured.Stream {
		t.Fatalf("captured target = baseURL:%q stream:%t", captured.BaseURL, captured.Stream)
	}
}

func TestUsageAdapterPreservesResponseModel(t *testing.T) {
	var captured pluginapi.UsageRecord
	plugin := usagePluginFunc(
		func(_ context.Context, record pluginapi.UsageRecord) {
			captured = record
		},
	)
	adapter := &usageAdapter{pluginID: "usage-response-model", plugin: plugin}

	adapter.HandleUsage(
		context.Background(), coreusage.Record{
			Model:         "client-model",
			ResponseModel: "provider-model",
		},
	)
	if captured.Model != "client-model" || captured.ResponseModel != "provider-model" {
		t.Fatalf("captured models = (%q, %q)", captured.Model, captured.ResponseModel)
	}

	adapter.HandleUsage(context.Background(), coreusage.Record{Model: "client-model"})
	if captured.ResponseModel != "" {
		t.Fatalf("missing upstream response model = %q, want empty", captured.ResponseModel)
	}
}

func TestUsageAdapterPropagatesSessionHierarchy(t *testing.T) {
	var captured pluginapi.UsageRecord
	plugin := usagePluginFunc(
		func(_ context.Context, record pluginapi.UsageRecord) {
			captured = record
		},
	)
	adapter := &usageAdapter{pluginID: "usage-session", plugin: plugin}
	ctx := internallogging.WithClientRequestMetadata(
		context.Background(), internallogging.ClientRequestMetadata{
			SessionID:       "session:child",
			ParentSessionID: "session:parent",
		},
	)

	adapter.HandleUsage(ctx, coreusage.Record{})
	if captured.SessionID != "session:child" || captured.ParentSessionID != "session:parent" {
		t.Fatalf("context session hierarchy = (%q, %q)", captured.SessionID, captured.ParentSessionID)
	}

	adapter.HandleUsage(ctx, coreusage.Record{SessionID: "session:independent"})
	if captured.SessionID != "session:independent" || captured.ParentSessionID != "" {
		t.Fatalf("independent record hierarchy = (%q, %q)", captured.SessionID, captured.ParentSessionID)
	}

	adapter.HandleUsage(ctx, coreusage.Record{SessionID: "session:self", ParentSessionID: "session:self"})
	if captured.SessionID != "session:self" || captured.ParentSessionID != "" {
		t.Fatalf("self-referential record hierarchy = (%q, %q)", captured.SessionID, captured.ParentSessionID)
	}
}

func TestUsageAdapterDeliveryContextPreservesValuesAfterRequestCancellation(t *testing.T) {
	type contextKey struct{}
	var capturedValue string
	var capturedErr error
	plugin := usagePluginFunc(
		func(ctx context.Context, _ pluginapi.UsageRecord) {
			capturedValue, _ = ctx.Value(contextKey{}).(string)
			capturedErr = ctx.Err()
		},
	)
	host := New()
	adapter := &usageAdapter{host: host, pluginID: "usage", plugin: plugin}
	requestCtx, cancelRequest := context.WithCancel(
		context.WithValue(context.Background(), contextKey{}, "preserved"),
	)
	cancelRequest()
	adapter.HandleUsage(requestCtx, coreusage.Record{})
	if capturedValue != "preserved" || capturedErr != nil {
		t.Fatalf("delivery context value=%q error=%v", capturedValue, capturedErr)
	}
}

func TestUsageAdapterDeliveryStopsOnHostShutdown(t *testing.T) {
	started := make(chan struct{})
	finished := make(chan error, 1)
	plugin := usagePluginFunc(
		func(ctx context.Context, _ pluginapi.UsageRecord) {
			close(started)
			<-ctx.Done()
			finished <- ctx.Err()
		},
	)
	host := New()
	adapter := &usageAdapter{host: host, pluginID: "usage", plugin: plugin}
	deliveryDone := make(chan struct{})
	go func() {
		adapter.HandleUsage(context.Background(), coreusage.Record{})
		close(deliveryDone)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("usage delivery did not start")
	}
	if errShutdown := host.ShutdownAllContext(context.Background()); errShutdown != nil {
		t.Fatalf("ShutdownAllContext() error = %v", errShutdown)
	}
	select {
	case errDelivery := <-finished:
		if !errors.Is(errDelivery, context.Canceled) {
			t.Fatalf("delivery context error = %v, want canceled", errDelivery)
		}
	case <-time.After(time.Second):
		t.Fatal("host shutdown did not cancel usage delivery")
	}
	select {
	case <-deliveryDone:
	case <-time.After(time.Second):
		t.Fatal("usage adapter did not return after host shutdown")
	}
}

func TestUsageAdapterDeliveryDeadlineStopsBlockingPlugin(t *testing.T) {
	previousTimeout := pluginUsageDeliveryTimeout
	pluginUsageDeliveryTimeout = 20 * time.Millisecond
	defer func() {
		pluginUsageDeliveryTimeout = previousTimeout
	}()
	var deliveryErr error
	plugin := usagePluginFunc(
		func(ctx context.Context, _ pluginapi.UsageRecord) {
			<-ctx.Done()
			deliveryErr = ctx.Err()
		},
	)
	adapter := &usageAdapter{host: New(), pluginID: "usage", plugin: plugin}
	adapter.HandleUsage(context.Background(), coreusage.Record{})
	if !errors.Is(deliveryErr, context.DeadlineExceeded) {
		t.Fatalf("delivery context error = %v, want deadline exceeded", deliveryErr)
	}
}

func TestUsageAdapterPanicFusesAndUnregistersPlugin(t *testing.T) {
	plugin := usagePluginFunc(
		func(ctx context.Context, record pluginapi.UsageRecord) {
			panic("usage panic")
		},
	)
	host := newHostWithRecords(
		capabilityRecord{
			id: "usage-panic",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{UsagePlugin: plugin},
			},
		},
	)
	t.Cleanup(
		func() {
			host.refreshUsagePlugins(nil)
			host.waitAllUsageRetirements()
		},
	)
	host.registerUsagePlugins()
	key := host.usagePluginKey("usage-panic")
	if _, ok := host.usagePluginKeys[key]; !ok {
		t.Fatalf("usage plugin key %q was not registered", key)
	}
	adapter := &usageAdapter{
		host:     host,
		pluginID: "usage-panic",
		plugin:   plugin,
	}

	adapter.HandleUsage(context.Background(), coreusage.Record{Provider: "plugin-provider"})
	if !host.isPluginFused("usage-panic") {
		t.Fatal("usage-panic was not fused")
	}
	if _, ok := host.usagePluginKeys[key]; ok {
		t.Fatalf("fused usage plugin key %q remains registered", key)
	}
}

func TestUsageManagerRegisterNamedReplacesWithoutDuplicateDispatch(t *testing.T) {
	manager := coreusage.NewManager(0)
	defer manager.Stop()

	calls := make(chan string, 2)
	manager.RegisterNamed(
		"plugin:alpha", coreUsagePluginFunc(
			func(ctx context.Context, record coreusage.Record) {
				calls <- "first"
			},
		),
	)
	manager.RegisterNamed(
		"plugin:alpha", coreUsagePluginFunc(
			func(ctx context.Context, record coreusage.Record) {
				calls <- "second"
			},
		),
	)

	if errPublish := manager.Publish(context.Background(), coreusage.Record{Provider: "provider"}); errPublish != nil {
		t.Fatalf("publish usage record: %v", errPublish)
	}

	select {
	case got := <-calls:
		if got != "second" {
			t.Fatalf("first dispatch = %q, want second", got)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("timed out waiting for usage dispatch")
	}
	select {
	case got := <-calls:
		t.Fatalf("unexpected duplicate dispatch from %q", got)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestUsageRetirementTrackingSkipsDrainedGenerations(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "usage-active",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					UsagePlugin: usagePluginFunc(func(context.Context, pluginapi.UsageRecord) {}),
				},
			},
		},
	)
	t.Cleanup(
		func() {
			host.refreshUsagePlugins(nil)
			host.waitAllUsageRetirements()
		},
	)

	for range 4 {
		host.registerUsagePlugins()
	}

	host.usageMu.Lock()
	pending := len(host.usageRetirements["usage-active"])
	trackedPlugins := len(host.usageRetirements)
	host.usageMu.Unlock()
	if pending != 0 || trackedPlugins != 0 {
		t.Fatalf("drained retirements pending=%d plugins=%d, want 0/0", pending, trackedPlugins)
	}
}

func TestRegisterFrontendAuthProvidersPrunesStaleKeys(t *testing.T) {
	const key = "plugin:auth-active:custom-auth"
	sdkaccess.UnregisterProvider(key)
	defer sdkaccess.UnregisterProvider(key)

	host := newHostWithRecords(
		capabilityRecord{
			id: "auth-active",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProvider: frontendAuthProviderFunc{
						identifier: "custom-auth",
						authenticate: func(
							ctx context.Context,
							req pluginapi.FrontendAuthRequest,
						) (pluginapi.FrontendAuthResponse, error) {
							return pluginapi.FrontendAuthResponse{Authenticated: true}, nil
						},
					},
				},
			},
		},
	)

	host.RegisterFrontendAuthProviders()
	if !registeredProviderIdentifier(key) {
		t.Fatalf("registered providers did not include %q", key)
	}

	host.snapshot.Store(&Snapshot{enabled: true})
	host.RegisterFrontendAuthProviders()
	if registeredProviderIdentifier(key) {
		t.Fatalf("registered providers still included stale key %q", key)
	}
}

func TestRegisterFrontendAuthProvidersDropsResultsAfterRuntimeInvalidation(t *testing.T) {
	const key = "plugin:stale-auth:custom-auth"
	sdkaccess.UnregisterProvider(key)
	defer sdkaccess.UnregisterProvider(key)

	host := New()
	provider := frontendAuthProviderFunc{
		identifierFunc: func() string {
			host.InvalidateRuntime()
			return "custom-auth"
		},
	}
	host.snapshot.Store(
		&Snapshot{
			enabled: true,
			records: []capabilityRecord{
				{
					id: "stale-auth",
					plugin: pluginapi.Plugin{
						Capabilities: pluginapi.Capabilities{FrontendAuthProvider: provider},
					},
				},
			},
		},
	)

	host.RegisterFrontendAuthProviders()

	if registeredProviderIdentifier(key) {
		t.Fatalf("stale frontend auth provider %q was published after runtime invalidation", key)
	}
}

func TestUnloadPluginRefreshesLiveAccessManager(t *testing.T) {
	const pluginID = "auth-live-unload"
	const pluginKey = "plugin:" + pluginID + ":custom-auth"
	const nativeKey = "native-live-auth"
	sdkaccess.UnregisterProvider(pluginKey)
	sdkaccess.UnregisterProvider(nativeKey)
	sdkaccess.ClearExclusiveProvider()
	sdkaccess.RegisterProvider(nativeKey, staticAccessProvider{identifier: nativeKey})
	defer sdkaccess.UnregisterProvider(pluginKey)
	defer sdkaccess.UnregisterProvider(nativeKey)
	defer sdkaccess.ClearExclusiveProvider()

	plugin := validTestPlugin(pluginID)
	plugin.Capabilities.FrontendAuthProvider = frontendAuthProviderFunc{
		identifier: "custom-auth",
		authenticate: func(
			context.Context,
			pluginapi.FrontendAuthRequest,
		) (pluginapi.FrontendAuthResponse, error) {
			return pluginapi.FrontendAuthResponse{Authenticated: true}, nil
		},
	}
	plugin.Capabilities.FrontendAuthProviderExclusive = true
	host := newHostWithRecords(capabilityRecord{id: pluginID, plugin: plugin})
	host.loaded[pluginID] = &loadedPlugin{
		id:     pluginID,
		client: newGuardedPluginClient(newTestSymbolLookup(&testPlugin{})),
	}
	manager := sdkaccess.NewManager()
	host.SetAccessManager(manager)
	host.RegisterFrontendAuthProviders()
	providers := manager.Providers()
	if len(providers) != 1 || providers[0].Identifier() != pluginKey {
		t.Fatalf("exclusive live providers = %#v, want only %q", providers, pluginKey)
	}

	if !host.UnloadPlugin(pluginID) {
		t.Fatal("UnloadPlugin() = false, want true")
	}
	providers = manager.Providers()
	foundNative := false
	for _, provider := range providers {
		if provider == nil {
			continue
		}
		if provider.Identifier() == pluginKey {
			t.Fatalf("live access manager retained unloaded provider %q", pluginKey)
		}
		if provider.Identifier() == nativeKey {
			foundNative = true
		}
	}
	if !foundNative {
		t.Fatalf("live access manager did not restore native provider: %#v", providers)
	}
}

func TestUnloadPluginUnregistersFrontendAuthProvider(t *testing.T) {
	const pluginID = "auth-unload"
	const key = "plugin:" + pluginID + ":custom-auth"
	sdkaccess.UnregisterProvider(key)
	defer sdkaccess.UnregisterProvider(key)

	plugin := validTestPlugin(pluginID)
	plugin.Capabilities.FrontendAuthProvider = frontendAuthProviderFunc{identifier: "custom-auth"}
	host := newHostWithRecords(
		capabilityRecord{id: pluginID, plugin: plugin},
	)
	host.loaded[pluginID] = &loadedPlugin{
		id:     pluginID,
		client: newGuardedPluginClient(newTestSymbolLookup(&testPlugin{})),
	}
	host.RegisterFrontendAuthProviders()
	if !registeredProviderIdentifier(key) {
		t.Fatalf("registered providers did not include %q", key)
	}

	if !host.UnloadPlugin(pluginID) {
		t.Fatal("UnloadPlugin() = false, want true")
	}
	if registeredProviderIdentifier(key) {
		t.Fatalf("registered providers still included unloaded key %q", key)
	}
}

func TestRegisterFrontendAuthProvidersIdentifierPanicFusesPlugin(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "auth-identifier-panic",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProvider: panicFrontendAuthProvider{},
				},
			},
		},
	)

	host.RegisterFrontendAuthProviders()

	if !host.isPluginFused("auth-identifier-panic") {
		t.Fatal("auth-identifier-panic was not fused")
	}
}

func TestRegisterFrontendAuthProvidersSelectsHighestPriorityExclusiveProvider(t *testing.T) {
	lowKey := "plugin:exclusive-low:custom-auth"
	highKey := "plugin:exclusive-high:custom-auth"
	normalKey := "plugin:normal-auth:custom-auth"
	for _, key := range []string{lowKey, highKey, normalKey} {
		sdkaccess.UnregisterProvider(key)
		t.Cleanup(func() { sdkaccess.UnregisterProvider(key) })
	}
	sdkaccess.ClearExclusiveProvider()
	defer sdkaccess.ClearExclusiveProvider()

	host := newHostWithRecords(
		capabilityRecord{
			id:       "exclusive-low",
			priority: 1,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProvider:          frontendAuthProviderFunc{identifier: "custom-auth"},
					FrontendAuthProviderExclusive: true,
				},
			},
		},
		capabilityRecord{
			id:       "exclusive-high",
			priority: 10,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProvider:          frontendAuthProviderFunc{identifier: "custom-auth"},
					FrontendAuthProviderExclusive: true,
				},
			},
		},
		capabilityRecord{
			id:       "normal-auth",
			priority: 20,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProvider: frontendAuthProviderFunc{identifier: "custom-auth"},
				},
			},
		},
	)

	host.RegisterFrontendAuthProviders()

	providers := sdkaccess.RegisteredProviders()
	if len(providers) != 1 {
		t.Fatalf("RegisteredProviders() len = %d, want 1", len(providers))
	}
	if providers[0].Identifier() != highKey {
		t.Fatalf("exclusive provider = %q, want %q", providers[0].Identifier(), highKey)
	}
}

func TestRegisterFrontendAuthProvidersSelectsExclusiveProviderByPluginIDWhenPriorityTies(t *testing.T) {
	alphaKey := "plugin:alpha-auth:custom-auth"
	betaKey := "plugin:beta-auth:custom-auth"
	for _, key := range []string{alphaKey, betaKey} {
		sdkaccess.UnregisterProvider(key)
		t.Cleanup(func() { sdkaccess.UnregisterProvider(key) })
	}
	sdkaccess.ClearExclusiveProvider()
	defer sdkaccess.ClearExclusiveProvider()

	host := newHostWithRecords(
		capabilityRecord{
			id:       "beta-auth",
			priority: 5,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProvider:          frontendAuthProviderFunc{identifier: "custom-auth"},
					FrontendAuthProviderExclusive: true,
				},
			},
		},
		capabilityRecord{
			id:       "alpha-auth",
			priority: 5,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProvider:          frontendAuthProviderFunc{identifier: "custom-auth"},
					FrontendAuthProviderExclusive: true,
				},
			},
		},
	)

	host.RegisterFrontendAuthProviders()

	providers := sdkaccess.RegisteredProviders()
	if len(providers) != 1 {
		t.Fatalf("RegisteredProviders() len = %d, want 1", len(providers))
	}
	if providers[0].Identifier() != alphaKey {
		t.Fatalf("exclusive provider = %q, want %q", providers[0].Identifier(), alphaKey)
	}
}

func TestRegisterFrontendAuthProvidersClearsExclusiveProviderWhenExclusivePluginRemoved(t *testing.T) {
	exclusiveKey := "plugin:exclusive-auth:custom-auth"
	normalKey := "plugin:normal-auth:custom-auth"
	for _, key := range []string{exclusiveKey, normalKey} {
		sdkaccess.UnregisterProvider(key)
		t.Cleanup(func() { sdkaccess.UnregisterProvider(key) })
	}
	sdkaccess.ClearExclusiveProvider()
	defer sdkaccess.ClearExclusiveProvider()

	host := newHostWithRecords(
		capabilityRecord{
			id: "exclusive-auth",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProvider:          frontendAuthProviderFunc{identifier: "custom-auth"},
					FrontendAuthProviderExclusive: true,
				},
			},
		},
		capabilityRecord{
			id: "normal-auth",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProvider: frontendAuthProviderFunc{identifier: "custom-auth"},
				},
			},
		},
	)

	host.RegisterFrontendAuthProviders()
	if got := sdkaccess.RegisteredProviders(); len(got) != 1 || got[0].Identifier() != exclusiveKey {
		t.Fatalf("exclusive RegisteredProviders() = %#v, want only %q", got, exclusiveKey)
	}

	host.snapshot.Store(
		&Snapshot{
			enabled: true, records: []capabilityRecord{
				{
					id: "normal-auth",
					plugin: pluginapi.Plugin{
						Capabilities: pluginapi.Capabilities{
							FrontendAuthProvider: frontendAuthProviderFunc{identifier: "custom-auth"},
						},
					},
				},
			},
		},
	)
	host.RegisterFrontendAuthProviders()

	providers := sdkaccess.RegisteredProviders()
	if len(providers) != 1 {
		t.Fatalf("RegisteredProviders() len = %d, want 1", len(providers))
	}
	if providers[0].Identifier() != normalKey {
		t.Fatalf("restored provider = %q, want %q", providers[0].Identifier(), normalKey)
	}
}

func TestRegisterFrontendAuthProvidersIgnoresExclusiveWithoutFrontendAuthProvider(t *testing.T) {
	normalKey := "plugin:normal-auth:custom-auth"
	sdkaccess.UnregisterProvider(normalKey)
	sdkaccess.ClearExclusiveProvider()
	defer sdkaccess.UnregisterProvider(normalKey)
	defer sdkaccess.ClearExclusiveProvider()

	host := newHostWithRecords(
		capabilityRecord{
			id: "exclusive-without-provider",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProviderExclusive: true,
				},
			},
		},
		capabilityRecord{
			id: "normal-auth",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					FrontendAuthProvider: frontendAuthProviderFunc{identifier: "custom-auth"},
				},
			},
		},
	)

	host.RegisterFrontendAuthProviders()

	providers := sdkaccess.RegisteredProviders()
	if len(providers) != 1 {
		t.Fatalf("RegisteredProviders() len = %d, want 1", len(providers))
	}
	if providers[0].Identifier() != normalKey {
		t.Fatalf("provider = %q, want %q", providers[0].Identifier(), normalKey)
	}
}

func TestUsageAdapterUsesCapturedGenerationCapability(t *testing.T) {
	oldCalls := 0
	newCalls := 0
	oldPlugin := usagePluginFunc(
		func(ctx context.Context, record pluginapi.UsageRecord) {
			oldCalls++
		},
	)
	newPlugin := usagePluginFunc(
		func(ctx context.Context, record pluginapi.UsageRecord) {
			newCalls++
		},
	)
	host := newHostWithRecords(
		capabilityRecord{
			id: "usage-active",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					UsagePlugin: oldPlugin,
				},
			},
		},
	)
	adapter := &usageAdapter{
		host:     host,
		pluginID: "usage-active",
		plugin:   oldPlugin,
	}
	host.snapshot.Store(
		&Snapshot{
			enabled: true, records: []capabilityRecord{
				{
					id: "usage-active",
					plugin: pluginapi.Plugin{
						Capabilities: pluginapi.Capabilities{
							UsagePlugin: newPlugin,
						},
					},
				},
			},
		},
	)

	adapter.HandleUsage(context.Background(), coreusage.Record{Provider: "provider"})

	if oldCalls != 1 {
		t.Fatalf("old usage plugin calls = %d, want 1", oldCalls)
	}
	if newCalls != 0 {
		t.Fatalf("new usage plugin calls = %d, want 0", newCalls)
	}
}

func TestRegisterUsagePluginsPrunesRemovedCapability(t *testing.T) {
	calls := make(chan pluginapi.UsageRecord, 1)
	plugin := usagePluginFunc(
		func(ctx context.Context, record pluginapi.UsageRecord) {
			calls <- record
		},
	)
	host := newHostWithRecords(
		capabilityRecord{
			id: "usage-active",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					UsagePlugin: plugin,
				},
			},
		},
	)
	t.Cleanup(
		func() {
			host.refreshUsagePlugins(nil)
			host.waitAllUsageRetirements()
		},
	)

	host.registerUsagePlugins()
	key := host.usagePluginKey("usage-active")
	if _, ok := host.usagePluginKeys[key]; !ok {
		t.Fatalf("usage plugin key %q was not registered", key)
	}

	host.snapshot.Store(&Snapshot{enabled: true})
	host.registerUsagePlugins()
	if _, ok := host.usagePluginKeys[key]; ok {
		t.Fatalf("removed usage plugin key %q remains registered", key)
	}
	if errPublish := coreusage.PublishRecord(
		context.Background(), coreusage.Record{Provider: "provider"},
	); errPublish != nil {
		t.Fatalf("publish usage record: %v", errPublish)
	}
	select {
	case got := <-calls:
		t.Fatalf("removed usage plugin received record: %#v", got)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestUsagePluginRegistrationKeysAreScopedToHost(t *testing.T) {
	firstCalls := make(chan pluginapi.UsageRecord, 1)
	secondCalls := make(chan pluginapi.UsageRecord, 1)
	firstHost := newHostWithRecords(
		capabilityRecord{
			id: "shared-id",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					UsagePlugin: usagePluginFunc(
						func(ctx context.Context, record pluginapi.UsageRecord) {
							firstCalls <- record
						},
					),
				},
			},
		},
	)
	secondHost := newHostWithRecords(
		capabilityRecord{
			id: "shared-id",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					UsagePlugin: usagePluginFunc(
						func(ctx context.Context, record pluginapi.UsageRecord) {
							secondCalls <- record
						},
					),
				},
			},
		},
	)
	t.Cleanup(
		func() {
			firstHost.refreshUsagePlugins(nil)
			secondHost.refreshUsagePlugins(nil)
			firstHost.waitAllUsageRetirements()
			secondHost.waitAllUsageRetirements()
		},
	)

	firstHost.registerUsagePlugins()
	secondHost.registerUsagePlugins()
	if firstHost.usagePluginKey("shared-id") == secondHost.usagePluginKey("shared-id") {
		t.Fatal("different hosts generated the same usage plugin registration key")
	}
	if errPublish := coreusage.PublishRecord(
		context.Background(), coreusage.Record{Provider: "provider"},
	); errPublish != nil {
		t.Fatalf("publish usage record: %v", errPublish)
	}
	for name, calls := range map[string]<-chan pluginapi.UsageRecord{
		"first":  firstCalls,
		"second": secondCalls,
	} {
		select {
		case <-calls:
		case <-time.After(time.Second):
			t.Fatalf("%s host did not receive the usage record", name)
		}
	}
}

func TestShutdownAllUnregistersUsagePlugins(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "usage-shutdown",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					UsagePlugin: usagePluginFunc(func(context.Context, pluginapi.UsageRecord) {}),
				},
			},
		},
	)
	host.registerUsagePlugins()
	key := host.usagePluginKey("usage-shutdown")
	if _, ok := host.usagePluginKeys[key]; !ok {
		t.Fatalf("usage plugin key %q was not registered", key)
	}

	host.shutdownAll()
	if _, ok := host.usagePluginKeys[key]; ok {
		t.Fatalf("usage plugin key %q remains after ShutdownAll", key)
	}
}

func TestUnloadPluginUnregistersUsagePlugin(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{
			id: "usage-unload",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					UsagePlugin: usagePluginFunc(func(context.Context, pluginapi.UsageRecord) {}),
				},
			},
		},
	)
	host.loaded["usage-unload"] = &loadedPlugin{
		id:     "usage-unload",
		client: newTestSymbolLookup(&testPlugin{}),
	}
	host.registerUsagePlugins()
	key := host.usagePluginKey("usage-unload")
	if _, ok := host.usagePluginKeys[key]; !ok {
		t.Fatalf("usage plugin key %q was not registered", key)
	}

	if !host.UnloadPlugin("usage-unload") {
		t.Fatal("UnloadPlugin() = false, want true")
	}
	if _, ok := host.usagePluginKeys[key]; ok {
		t.Fatalf("usage plugin key %q remains after UnloadPlugin", key)
	}
}

func TestAccessAdapterUnauthenticatedReturnsNotHandled(t *testing.T) {
	host := New()
	adapter := &accessAdapter{
		host:     host,
		pluginID: "auth-plugin",
		provider: frontendAuthProviderFunc{
			identifier: "custom-auth",
			authenticate: func(ctx context.Context, req pluginapi.FrontendAuthRequest) (
				pluginapi.FrontendAuthResponse,
				error,
			) {
				return pluginapi.FrontendAuthResponse{Authenticated: false}, nil
			},
		},
	}
	req, errNewRequest := http.NewRequest(http.MethodGet, "http://example.test/v1/models", nil)
	if errNewRequest != nil {
		t.Fatalf("NewRequest() error = %v", errNewRequest)
	}

	result, authErr := adapter.Authenticate(context.Background(), req)
	if result != nil {
		t.Fatalf("Authenticate() result = %#v, want nil", result)
	}
	if !sdkaccess.IsAuthErrorCode(authErr, sdkaccess.AuthErrorCodeNotHandled) {
		t.Fatalf("Authenticate() error = %v, want not handled", authErr)
	}
}

func TestAccessAdapterPanicFusesAndReturnsNotHandled(t *testing.T) {
	host := New()
	adapter := &accessAdapter{
		host:     host,
		pluginID: "auth-panic",
		provider: frontendAuthProviderFunc{
			identifier: "custom-auth",
			authenticate: func(ctx context.Context, req pluginapi.FrontendAuthRequest) (
				pluginapi.FrontendAuthResponse,
				error,
			) {
				panic("auth panic")
			},
		},
	}
	req, errNewRequest := http.NewRequest(http.MethodGet, "http://example.test/v1/models", nil)
	if errNewRequest != nil {
		t.Fatalf("NewRequest() error = %v", errNewRequest)
	}

	result, authErr := adapter.Authenticate(context.Background(), req)
	if result != nil {
		t.Fatalf("Authenticate() result = %#v, want nil", result)
	}
	if !sdkaccess.IsAuthErrorCode(authErr, sdkaccess.AuthErrorCodeNotHandled) {
		t.Fatalf("Authenticate() error = %v, want not handled", authErr)
	}
	if !host.isPluginFused("auth-panic") {
		t.Fatal("auth-panic was not fused")
	}
}

func TestAccessAdapterBodyReadFailureReturnsInternalError(t *testing.T) {
	host := New()
	called := false
	adapter := &accessAdapter{
		host:     host,
		pluginID: "auth-plugin",
		provider: frontendAuthProviderFunc{
			identifier: "custom-auth",
			authenticate: func(ctx context.Context, req pluginapi.FrontendAuthRequest) (
				pluginapi.FrontendAuthResponse,
				error,
			) {
				called = true
				return pluginapi.FrontendAuthResponse{Authenticated: true}, nil
			},
		},
	}
	req, errNewRequest := http.NewRequest(http.MethodPost, "http://example.test/v1/chat", nil)
	if errNewRequest != nil {
		t.Fatalf("NewRequest() error = %v", errNewRequest)
	}
	req.Body = failingReadCloser{}

	result, authErr := adapter.Authenticate(context.Background(), req)
	if result != nil {
		t.Fatalf("Authenticate() result = %#v, want nil", result)
	}
	if !sdkaccess.IsAuthErrorCode(authErr, sdkaccess.AuthErrorCodeInternal) {
		t.Fatalf("Authenticate() error = %v, want internal auth error", authErr)
	}
	if called {
		t.Fatal("plugin provider was called after body read failure")
	}
}

func TestAccessAdapterErrorReturnsNotHandledAndRestoresBody(t *testing.T) {
	host := New()
	adapter := &accessAdapter{
		host:     host,
		pluginID: "auth-plugin",
		provider: frontendAuthProviderFunc{
			identifier: "custom-auth",
			authenticate: func(ctx context.Context, req pluginapi.FrontendAuthRequest) (
				pluginapi.FrontendAuthResponse,
				error,
			) {
				if string(req.Body) != "request-body" {
					t.Fatalf("plugin request body = %q, want %q", req.Body, "request-body")
				}
				return pluginapi.FrontendAuthResponse{}, fmt.Errorf("not mine")
			},
		},
	}
	req, errNewRequest := http.NewRequest(
		http.MethodPost, "http://example.test/v1/chat?x=1", bytes.NewBufferString("request-body"),
	)
	if errNewRequest != nil {
		t.Fatalf("NewRequest() error = %v", errNewRequest)
	}

	result, authErr := adapter.Authenticate(context.Background(), req)
	if result != nil {
		t.Fatalf("Authenticate() result = %#v, want nil", result)
	}
	if !sdkaccess.IsAuthErrorCode(authErr, sdkaccess.AuthErrorCodeNotHandled) {
		t.Fatalf("Authenticate() error = %v, want not handled", authErr)
	}
	restored, errReadAll := io.ReadAll(req.Body)
	if errReadAll != nil {
		t.Fatalf("ReadAll(restored body) error = %v", errReadAll)
	}
	if string(restored) != "request-body" {
		t.Fatalf("restored body = %q, want %q", restored, "request-body")
	}
}

func TestExecutorAdapterRefreshRejectsInvalidatedPluginResult(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	authProvider := fakeAuthProvider{
		identifier: "plugin-provider",
		refreshAuth: func(context.Context, pluginapi.AuthRefreshRequest) (
			pluginapi.AuthRefreshResponse,
			error,
		) {
			close(started)
			<-release
			return pluginapi.AuthRefreshResponse{
				Auth: pluginapi.AuthData{Metadata: map[string]any{"token": "stale"}},
			}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "auth-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{AuthProvider: authProvider},
			},
		},
	)
	adapter := &executorAdapter{
		host:     host,
		pluginID: "auth-plugin",
		provider: "plugin-provider",
		executor: &fakeExecutor{identifier: "plugin-provider"},
	}
	result := make(chan error, 1)
	go func() {
		_, errRefresh := adapter.Refresh(
			context.Background(),
			&coreauth.Auth{ID: "auth-1", Provider: "plugin-provider"},
		)
		result <- errRefresh
	}()
	<-started
	host.InvalidateRuntime()
	close(release)
	if errRefresh := <-result; !errors.Is(errRefresh, context.Canceled) {
		t.Fatalf("Refresh() error = %v, want canceled stale result", errRefresh)
	}
}

func TestExecutorAdapterRefreshErrorCarriesOwnerGuard(t *testing.T) {
	authProvider := fakeAuthProvider{
		identifier: "plugin-provider",
		refreshAuth: func(context.Context, pluginapi.AuthRefreshRequest) (
			pluginapi.AuthRefreshResponse,
			error,
		) {
			return pluginapi.AuthRefreshResponse{}, errors.New("refresh failed")
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "auth-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{AuthProvider: authProvider},
			},
		},
	)
	adapter := &executorAdapter{
		host: host, pluginID: "auth-plugin", provider: "plugin-provider",
		executor: &fakeExecutor{identifier: "plugin-provider"},
	}
	refreshed, errRefresh := adapter.Refresh(
		context.Background(),
		&coreauth.Auth{ID: "auth-1", Provider: "plugin-provider"},
	)
	if errRefresh == nil || refreshed == nil || refreshed.RefreshCommit == nil ||
		!testRefreshCommitGuardCurrent(refreshed.RefreshCommit) {
		t.Fatalf("Refresh() = (%#v, %v), want current guarded error", refreshed, errRefresh)
	}
	host.InvalidateRuntime()
	if refreshed.RefreshCommit.CommitRefresh(func() bool { return true }) {
		t.Fatal("invalidated plugin refresh error retained publication ownership")
	}
}

func TestExecutorAdapterRefreshRejectsAuthIdentityChanges(t *testing.T) {
	for _, test := range []struct {
		name string
		auth pluginapi.AuthData
	}{
		{name: "id", auth: pluginapi.AuthData{ID: "auth-2", Metadata: map[string]any{"token": "new"}}},
		{
			name: "provider",
			auth: pluginapi.AuthData{Provider: "other-provider", Metadata: map[string]any{"token": "new"}},
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				authProvider := fakeAuthProvider{
					identifier: "plugin-provider",
					refreshAuth: func(context.Context, pluginapi.AuthRefreshRequest) (
						pluginapi.AuthRefreshResponse,
						error,
					) {
						return pluginapi.AuthRefreshResponse{Auth: test.auth}, nil
					},
				}
				host := newHostWithRecords(
					capabilityRecord{
						id: "auth-plugin",
						plugin: pluginapi.Plugin{
							Capabilities: pluginapi.Capabilities{AuthProvider: authProvider},
						},
					},
				)
				adapter := &executorAdapter{
					host: host, pluginID: "auth-plugin", provider: "plugin-provider",
					executor: &fakeExecutor{identifier: "plugin-provider"},
				}
				if _, errRefresh := adapter.Refresh(
					context.Background(),
					&coreauth.Auth{ID: "auth-1", Provider: "plugin-provider"},
				); errRefresh == nil {
					t.Fatal("Refresh() accepted plugin-owned auth identity change")
				}
			},
		)
	}
}

func TestExecutorAdapterRefreshPreservesHostRuntimeState(t *testing.T) {
	authProvider := fakeAuthProvider{
		identifier: "plugin-provider",
		refreshAuth: func(context.Context, pluginapi.AuthRefreshRequest) (
			pluginapi.AuthRefreshResponse,
			error,
		) {
			return pluginapi.AuthRefreshResponse{
				Auth: pluginapi.AuthData{
					StorageJSON: []byte(`{"token":"new"}`),
					Metadata:    map[string]any{"token": "new"},
				},
			}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "auth-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{AuthProvider: authProvider},
			},
		},
	)
	adapter := &executorAdapter{
		host: host, pluginID: "auth-plugin", provider: "plugin-provider",
		executor: &fakeExecutor{identifier: "plugin-provider"},
	}
	retryAfter := time.Now().Add(time.Minute)
	original := &coreauth.Auth{
		ID:            "auth-1",
		Index:         "home-index",
		Provider:      "plugin-provider",
		Status:        coreauth.StatusError,
		StatusMessage: "rate limited",
		Unavailable:   true,
		Quota:         coreauth.QuotaState{Exceeded: true, Reason: "rate limited", NextRecoverAt: retryAfter},
		LastError: &coreauth.Error{
			Code: "rate_limit", Message: "rate limited", HTTPStatus: http.StatusTooManyRequests,
		},
		NextRetryAfter: retryAfter,
		ModelStates: map[string]*coreauth.ModelState{
			"model-a": {
				Status:         coreauth.StatusError,
				StatusMessage:  "rate limited",
				Unavailable:    true,
				NextRetryAfter: retryAfter,
				Quota: coreauth.QuotaState{
					Exceeded:      true,
					Reason:        "rate limited",
					NextRecoverAt: retryAfter,
				},
			},
		},
		Metadata: map[string]any{"token": "old"},
	}
	refreshed, errRefresh := adapter.Refresh(context.Background(), original)
	if errRefresh != nil {
		t.Fatalf("Refresh() error = %v", errRefresh)
	}
	if refreshed == nil || refreshed.Index != original.Index || refreshed.Status != original.Status ||
		refreshed.StatusMessage != original.StatusMessage || refreshed.Unavailable != original.Unavailable ||
		!reflect.DeepEqual(
			refreshed.Quota,
			original.Quota,
		) || refreshed.NextRetryAfter != original.NextRetryAfter ||
		refreshed.LastError == nil || refreshed.LastError.Code != original.LastError.Code {
		t.Fatalf("Refresh() lost host runtime state: %#v", refreshed)
	}
	modelState := refreshed.ModelStates["model-a"]
	if modelState == nil || !modelState.Unavailable || modelState.Quota.Reason != "rate limited" ||
		modelState.NextRetryAfter != retryAfter {
		t.Fatalf("Refresh() model state = %#v, want preserved cooldown", modelState)
	}
	if refreshed.Metadata["token"] != "new" || !bytes.Contains(
		storageJSONFromAuth(refreshed), []byte(`"token":"new"`),
	) {
		t.Fatalf(
			"Refresh() provider state = metadata %#v storage %s",
			refreshed.Metadata,
			storageJSONFromAuth(refreshed),
		)
	}
}

func TestExecutorAdapterRefreshPersistenceDoesNotBlockRuntimeInvalidation(t *testing.T) {
	authProvider := fakeAuthProvider{
		identifier: "plugin-provider",
		refreshAuth: func(context.Context, pluginapi.AuthRefreshRequest) (
			pluginapi.AuthRefreshResponse,
			error,
		) {
			return pluginapi.AuthRefreshResponse{
				Auth: pluginapi.AuthData{Metadata: map[string]any{"token": "new"}},
			}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "auth-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{AuthProvider: authProvider},
			},
		},
	)
	adapter := &executorAdapter{
		host: host, pluginID: "auth-plugin", provider: "plugin-provider",
		executor: &fakeExecutor{identifier: "plugin-provider"},
	}
	refreshed, errRefresh := adapter.Refresh(
		context.Background(),
		&coreauth.Auth{ID: "auth-1", Provider: "plugin-provider"},
	)
	if errRefresh != nil || refreshed == nil || refreshed.RefreshCommit == nil {
		t.Fatalf("Refresh() = (%#v, %v), want guarded result", refreshed, errRefresh)
	}
	if !testRefreshCommitGuardCurrent(refreshed.RefreshCommit) {
		t.Fatal("refresh owner is not current before invalidation")
	}
	invalidateDone := make(chan struct{})
	go func() {
		host.InvalidateRuntime()
		close(invalidateDone)
	}()
	select {
	case <-invalidateDone:
	case <-time.After(time.Second):
		t.Fatal("runtime invalidation waited for external refresh persistence")
	}
	if refreshed.RefreshCommit.CommitRefresh(func() bool { return true }) {
		t.Fatal("invalidated refresh owner committed stale credentials")
	}
}

func TestExecutorAdapterRefreshCommitSurvivesFailedConfigApply(t *testing.T) {
	authProvider := fakeAuthProvider{
		identifier: "plugin-provider",
		refreshAuth: func(context.Context, pluginapi.AuthRefreshRequest) (
			pluginapi.AuthRefreshResponse,
			error,
		) {
			return pluginapi.AuthRefreshResponse{
				Auth: pluginapi.AuthData{Metadata: map[string]any{"token": "new"}},
			}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "auth-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{AuthProvider: authProvider},
			},
		},
	)
	adapter := &executorAdapter{
		host: host, pluginID: "auth-plugin", provider: "plugin-provider",
		executor: &fakeExecutor{identifier: "plugin-provider"},
	}
	refreshed, errRefresh := adapter.Refresh(
		context.Background(),
		&coreauth.Auth{ID: "auth-1", Provider: "plugin-provider"},
	)
	if errRefresh != nil || refreshed == nil || refreshed.RefreshCommit == nil {
		t.Fatalf("Refresh() = (%#v, %v), want guarded result", refreshed, errRefresh)
	}
	blockedRoot := filepath.Join(t.TempDir(), "plugins")
	if errWrite := os.WriteFile(blockedRoot, []byte("not a directory"), 0o600); errWrite != nil {
		t.Fatalf("WriteFile() error = %v", errWrite)
	}
	if errApply := host.ApplyConfig(
		context.Background(),
		&config.Config{Plugins: config.PluginsConfig{Enabled: true, Dir: blockedRoot}},
	); errApply == nil {
		t.Fatal("ApplyConfig() error = nil")
	}
	if !refreshed.RefreshCommit.CommitRefresh(func() bool { return true }) {
		t.Fatal("failed config apply invalidated the unchanged plugin refresh owner")
	}
}

func TestExecutorAdapterRefreshCommitDoesNotAcquireHostMutex(t *testing.T) {
	authProvider := fakeAuthProvider{
		identifier: "plugin-provider",
		refreshAuth: func(context.Context, pluginapi.AuthRefreshRequest) (
			pluginapi.AuthRefreshResponse,
			error,
		) {
			return pluginapi.AuthRefreshResponse{
				Auth: pluginapi.AuthData{Metadata: map[string]any{"token": "new"}},
			}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "auth-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{AuthProvider: authProvider},
			},
		},
	)
	adapter := &executorAdapter{
		host: host, pluginID: "auth-plugin", provider: "plugin-provider",
		executor: &fakeExecutor{identifier: "plugin-provider"},
	}
	refreshed, errRefresh := adapter.Refresh(
		context.Background(),
		&coreauth.Auth{ID: "auth-1", Provider: "plugin-provider"},
	)
	if errRefresh != nil || refreshed == nil || refreshed.RefreshCommit == nil {
		t.Fatalf("Refresh() = (%#v, %v), want guarded result", refreshed, errRefresh)
	}

	host.mu.Lock()
	commitDone := make(chan bool, 1)
	go func() {
		commitDone <- refreshed.RefreshCommit.CommitRefresh(func() bool { return true })
	}()
	select {
	case committed := <-commitDone:
		if !committed {
			t.Fatal("current refresh owner was rejected")
		}
	case <-time.After(time.Second):
		host.mu.Unlock()
		t.Fatal("refresh commit waited for Host.mu")
	}
	host.mu.Unlock()
}

func TestExecutorAdapterRefreshCommitRejectsFusedPlugin(t *testing.T) {
	authProvider := fakeAuthProvider{
		identifier: "plugin-provider",
		refreshAuth: func(context.Context, pluginapi.AuthRefreshRequest) (
			pluginapi.AuthRefreshResponse,
			error,
		) {
			return pluginapi.AuthRefreshResponse{
				Auth: pluginapi.AuthData{Metadata: map[string]any{"token": "new"}},
			}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "auth-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{AuthProvider: authProvider},
			},
		},
	)
	adapter := &executorAdapter{
		host: host, pluginID: "auth-plugin", provider: "plugin-provider",
		executor: &fakeExecutor{identifier: "plugin-provider"},
	}
	refreshed, errRefresh := adapter.Refresh(
		context.Background(),
		&coreauth.Auth{ID: "auth-1", Provider: "plugin-provider"},
	)
	if errRefresh != nil || refreshed == nil || refreshed.RefreshCommit == nil {
		t.Fatalf("Refresh() = (%#v, %v), want guarded result", refreshed, errRefresh)
	}
	if refreshed.RefreshCommit.CommitRefresh(
		func() bool {
			host.fusePlugin("auth-plugin", "test", "panic")
			return true
		},
	) {
		t.Fatal("plugin fused during final publication committed stale credentials")
	}
}

func TestExecutorAdapterMethods(t *testing.T) {
	streamChunks := make(chan pluginapi.ExecutorStreamChunk, 2)
	streamErr := errors.New("stream failed")
	streamChunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("stream-1")}
	streamChunks <- pluginapi.ExecutorStreamChunk{Err: streamErr}
	close(streamChunks)

	pluginHTTPBody := []byte("http-response")
	pluginHTTPHeaders := http.Header{"X-Http": []string{"1"}}
	authProvider := fakeAuthProvider{
		identifier: "plugin-provider",
		refreshAuth: func(ctx context.Context, req pluginapi.AuthRefreshRequest) (
			pluginapi.AuthRefreshResponse,
			error,
		) {
			if req.AuthID != "auth-1" || req.AuthProvider != "plugin-provider" ||
				req.Metadata["old"] != "value" {
				t.Fatalf("refresh request = %#v, want auth metadata", req)
			}
			if req.HTTPClient == nil {
				t.Fatal("refresh request HTTPClient = nil, want host HTTP bridge")
			}
			return pluginapi.AuthRefreshResponse{
				Auth: pluginapi.AuthData{
					Metadata: map[string]any{"token": "new"},
				},
			}, nil
		},
	}
	host := newHostWithRecords(
		capabilityRecord{
			id: "auth-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider: authProvider,
				},
			},
		},
	)

	exec := &fakeExecutor{
		identifier: "ignored-by-adapter",
		execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			assertExecutorRequest(t, req)
			return pluginapi.ExecutorResponse{
				Payload: []byte("execute-response"),
				Headers: http.Header{"X-Execute": []string{"1"}},
				Metadata: map[string]any{
					"phase": "execute",
				},
			}, nil
		},
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (
			pluginapi.ExecutorStreamResponse,
			error,
		) {
			assertExecutorRequest(t, req)
			return pluginapi.ExecutorStreamResponse{
				Headers: http.Header{"X-Stream": []string{"1"}},
				Chunks:  streamChunks,
			}, nil
		},
		countTokens: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			assertExecutorRequest(t, req)
			return pluginapi.ExecutorResponse{Payload: []byte(`{"total_tokens":3}`)}, nil
		},
		httpRequest: func(ctx context.Context, req pluginapi.ExecutorHTTPRequest) (
			pluginapi.ExecutorHTTPResponse,
			error,
		) {
			if req.AuthID != "auth-1" || req.AuthProvider != "plugin-provider" ||
				req.Method != http.MethodPatch ||
				req.URL !=
					("http://example.test/v1/"+
						"raw?x=1") ||
				req.Headers.Get("X-Raw") !=
					"yes" ||
				string(req.Body) !=
					"raw-body" {
				t.Fatalf("http request = %#v, want mapped raw HTTP request", req)
			}
			if req.HTTPClient == nil {
				t.Fatal("http request HTTPClient = nil, want host HTTP bridge")
			}
			return pluginapi.ExecutorHTTPResponse{
				StatusCode: http.StatusAccepted,
				Headers:    pluginHTTPHeaders,
				Body:       pluginHTTPBody,
			}, nil
		},
	}
	adapter := &executorAdapter{
		host:          host,
		pluginID:      "executor-plugin",
		provider:      "plugin-provider",
		executor:      exec,
		inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAI},
		outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAI},
	}
	auth := &coreauth.Auth{
		ID:       "auth-1",
		Provider: "plugin-provider",
		Metadata: map[string]any{"old": "value"},
	}
	req := coreexecutor.Request{
		Model:   "model-1",
		Format:  sdktranslator.FormatOpenAI,
		Payload: []byte("payload"),
		Metadata: map[string]any{
			"req": "metadata",
		},
	}
	opts := coreexecutor.Options{
		Stream:          true,
		Alt:             "alt",
		Headers:         http.Header{"X-Request": []string{"yes"}},
		OriginalRequest: []byte("original"),
		SourceFormat:    sdktranslator.FormatOpenAI,
		Metadata: map[string]any{
			"opt": "metadata",
		},
	}

	if adapter.Identifier() != "plugin-provider" {
		t.Fatalf("Identifier() = %q, want %q", adapter.Identifier(), "plugin-provider")
	}
	resp, errExecute := adapter.Execute(context.Background(), auth, req, opts)
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if string(resp.Payload) != "execute-response" || resp.Headers.Get("X-Execute") != "1" ||
		resp.Metadata["phase"] != "execute" {
		t.Fatalf("Execute() = %#v, want mapped response", resp)
	}

	stream, errExecuteStream := adapter.ExecuteStream(context.Background(), auth, req, opts)
	if errExecuteStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecuteStream)
	}
	if stream.Headers.Get("X-Stream") != "1" {
		t.Fatalf("ExecuteStream() headers = %#v, want X-Stream", stream.Headers)
	}
	first := <-stream.Chunks
	if string(first.Payload) != "stream-1" || first.Err != nil {
		t.Fatalf("first stream chunk = %#v, want payload chunk", first)
	}
	second := <-stream.Chunks
	if !errors.Is(second.Err, streamErr) {
		t.Fatalf("second stream chunk err = %v, want %v", second.Err, streamErr)
	}
	if _, ok := <-stream.Chunks; ok {
		t.Fatal("stream chunks channel still open, want closed")
	}

	if !adapter.ShouldRefreshAfterUnauthorized(auth) {
		t.Fatal("ShouldRefreshAfterUnauthorized() = false, want plugin AuthProvider capability")
	}
	refreshed, errRefresh := adapter.Refresh(context.Background(), auth)
	if errRefresh != nil {
		t.Fatalf("Refresh() error = %v", errRefresh)
	}
	if refreshed == auth {
		t.Fatal("Refresh() returned original auth pointer, want clone")
	}
	if refreshed.Metadata["token"] != "new" {
		t.Fatalf("Refresh() metadata = %#v, want token=new", refreshed.Metadata)
	}

	count, errCountTokens := adapter.CountTokens(context.Background(), auth, req, opts)
	if errCountTokens != nil {
		t.Fatalf("CountTokens() error = %v", errCountTokens)
	}
	if string(count.Payload) != `{"total_tokens":3}` {
		t.Fatalf("CountTokens() payload = %q, want token payload", count.Payload)
	}

	rawReq, errNewRawRequest := http.NewRequest(
		http.MethodPatch, "http://example.test/v1/raw?x=1", bytes.NewBufferString("raw-body"),
	)
	if errNewRawRequest != nil {
		t.Fatalf("NewRequest(raw) error = %v", errNewRawRequest)
	}
	rawReq.Header.Set("X-Raw", "yes")
	httpResp, errHTTPRequest := adapter.HttpRequest(context.Background(), auth, rawReq)
	if errHTTPRequest != nil {
		t.Fatalf("HttpRequest() error = %v", errHTTPRequest)
	}
	if httpResp.StatusCode != http.StatusAccepted || httpResp.Status != "202 Accepted" ||
		httpResp.Header.Get("X-Http") != "1" {
		t.Fatalf("HttpRequest() response = %#v, want mapped status/header", httpResp)
	}
	pluginHTTPBody[0] = 'X'
	pluginHTTPHeaders.Set("X-Http", "mutated")
	body, errReadBody := io.ReadAll(httpResp.Body)
	if errReadBody != nil {
		t.Fatalf("ReadAll(HttpRequest body) error = %v", errReadBody)
	}
	if string(body) != "http-response" || httpResp.Header.Get("X-Http") != "1" {
		t.Fatalf(
			"HttpRequest() response aliases plugin data: body=%q header=%q",
			body,
			httpResp.Header.Get("X-Http"),
		)
	}
	restoredRawBody, errReadRawBody := io.ReadAll(rawReq.Body)
	if errReadRawBody != nil {
		t.Fatalf("ReadAll(restored raw request body) error = %v", errReadRawBody)
	}
	if string(restoredRawBody) != "raw-body" {
		t.Fatalf("restored raw request body = %q, want raw-body", restoredRawBody)
	}

	nilResp, errNilRequest := adapter.HttpRequest(context.Background(), auth, nil)
	if nilResp != nil {
		t.Fatalf("HttpRequest(nil) response = %#v, want nil", nilResp)
	}
	if errNilRequest == nil || !strings.Contains(errNilRequest.Error(), "nil HTTP request") {
		t.Fatalf("HttpRequest(nil) error = %v, want nil request error", errNilRequest)
	}
}

func registerExecutorUsageCapture(t *testing.T) <-chan coreusage.Record {
	t.Helper()
	records := make(chan coreusage.Record, 4)
	coreusage.RegisterNamedPlugin(
		t.Name(), coreUsagePluginFunc(
			func(_ context.Context, record coreusage.Record) {
				records <- record
			},
		),
	)
	t.Cleanup(func() { coreusage.UnregisterNamedPlugin(t.Name()).Wait() })
	return records
}

func readExecutorUsageRecord(t *testing.T, records <-chan coreusage.Record) coreusage.Record {
	t.Helper()
	select {
	case record := <-records:
		return record
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for plugin executor usage")
		return coreusage.Record{}
	}
}

func assertNoSecondExecutorUsage(t *testing.T, records <-chan coreusage.Record) {
	t.Helper()
	select {
	case record := <-records:
		t.Fatalf("plugin executor published a second usage record: %#v", record)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestExecutorAdapterManagerEmptyStreamPublishesOneFailedRecord(t *testing.T) {
	const requestedFormat sdktranslator.Format = "pluginhost-empty-stream-request"
	const nativeFormat sdktranslator.Format = "pluginhost-empty-stream-native"
	sdktranslator.Register(
		requestedFormat, nativeFormat, nil, sdktranslator.ResponseTransform{
			Stream: func(context.Context, string, []byte, []byte, []byte, *any) [][]byte {
				return nil
			},
		},
	)

	for _, testCase := range []struct {
		name       string
		translated bool
		input      func() <-chan pluginapi.ExecutorStreamChunk
	}{
		{name: "nil channel", input: func() <-chan pluginapi.ExecutorStreamChunk { return nil }},
		{
			name: "closed channel", input: func() <-chan pluginapi.ExecutorStreamChunk {
				chunks := make(chan pluginapi.ExecutorStreamChunk)
				close(chunks)
				return chunks
			},
		},
		{
			name: "translated empty", translated: true, input: func() <-chan pluginapi.ExecutorStreamChunk {
				chunks := make(chan pluginapi.ExecutorStreamChunk, 1)
				chunks <- pluginapi.ExecutorStreamChunk{
					Payload: []byte(("data: {\"usage\":{\"input_tokens\":" +
						"3,\"output_tokens\":" +
						"4}}\n\n")),
				}
				close(chunks)
				return chunks
			},
		},
	} {
		t.Run(
			testCase.name, func(t *testing.T) {
				records := registerExecutorUsageCapture(t)
				model := "plugin-usage-empty-" + strings.ReplaceAll(testCase.name, " ", "-")
				auth := &coreauth.Auth{
					ID: "selected-" + model, Provider: "plugin-provider", Status: coreauth.StatusActive,
				}
				format := sdktranslator.FormatOpenAI
				adapter := &executorAdapter{host: New(), pluginID: "empty-stream", provider: auth.Provider}
				if testCase.translated {
					format = requestedFormat
					adapter.inputFormats = []sdktranslator.Format{requestedFormat}
					adapter.outputFormats = []sdktranslator.Format{nativeFormat}
				} else {
					adapter.inputFormats = []sdktranslator.Format{format}
					adapter.outputFormats = []sdktranslator.Format{format}
				}
				calls := 0
				adapter.executor = &fakeExecutor{
					executeStream: func(
						_ context.Context,
						req pluginapi.ExecutorRequest,
					) (pluginapi.ExecutorStreamResponse, error) {
						calls++
						if req.AuthID != auth.ID {
							t.Fatalf("executor auth = %q, want %q", req.AuthID, auth.ID)
						}
						return pluginapi.ExecutorStreamResponse{Chunks: testCase.input()}, nil
					},
				}
				manager := coreauth.NewManager(nil, nil, nil)
				manager.SetRetryConfig(0, 0, 1)
				manager.RegisterExecutor(adapter)
				if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
					t.Fatalf("register selected credential: %v", errRegister)
				}
				registry.GetGlobalRegistry().
					RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

				result, errExecute := manager.ExecuteStream(
					context.Background(),
					[]string{auth.Provider},
					coreexecutor.Request{
						Model:   model,
						Format:  format,
						Payload: []byte(`{"model":"` + model + `"}`),
					},
					coreexecutor.Options{Stream: true, SourceFormat: format, ResponseFormat: format},
				)
				if errExecute != nil || result == nil || result.Chunks == nil {
					t.Fatalf("Manager.ExecuteStream() = %#v, %v", result, errExecute)
				}
				select {
				case chunk, ok := <-result.Chunks:
					var bootstrapErr *coreauth.Error
					if !ok || !errors.As(chunk.Err, &bootstrapErr) || bootstrapErr.Code != "empty_stream" {
						t.Fatalf("manager empty stream result = %#v, want empty_stream", chunk)
					}
				case <-time.After(time.Second):
					t.Fatal("manager did not return empty_stream")
				}
				if calls != 1 {
					t.Fatalf("plugin called %d times, want one selected attempt", calls)
				}
				selected, found := manager.GetByID(auth.ID)
				if !found || selected == nil {
					t.Fatal("selected credential missing after stream attempt")
				}
				record := readExecutorUsageRecord(t, records)
				if !record.Failed || !record.Stream || record.AuthID != auth.ID ||
					record.AuthIndex != selected.Index {
					t.Fatalf(
						"empty stream usage = %#v, want one failed record attributed to selected auth",
						record,
					)
				}
				if testCase.translated && (record.Detail.InputTokens != 3 || record.Detail.OutputTokens != 4) {
					t.Fatalf("translated empty stream discarded native usage: %#v", record.Detail)
				}
				assertNoSecondExecutorUsage(t, records)
			},
		)
	}
}

func TestExecutorAdapterPublishesSelectedAuthResponsesUsage(t *testing.T) {
	records := registerExecutorUsageCapture(t)
	auth := &coreauth.Auth{ID: "selected-credential", Provider: "plugin-provider", Index: "selected-index"}
	adapter := &executorAdapter{
		host: New(), pluginID: "usage-plugin", provider: "plugin-provider",
		executor: &fakeExecutor{
			execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				if req.AuthID != auth.ID {
					t.Fatalf("plugin received auth %q, want %q", req.AuthID, auth.ID)
				}
				return pluginapi.ExecutorResponse{
					Payload: []byte((`{"usage":{"input_tokens":7,"output_tokens":9,"output_tokens_details":{` +
						`"reasoning_tokens":2}},"service_tier":"priority"}`)),
				}, nil
			},
		},
		inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
		outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
	}
	req := coreexecutor.Request{
		Model: "model-1", Format: sdktranslator.FormatOpenAIResponse,
		Payload: []byte(`{"model":"model-1","service_tier":"flex"}`),
	}
	resp, err := adapter.Execute(context.Background(), auth, req, coreexecutor.Options{})
	if err != nil || len(resp.Payload) == 0 {
		t.Fatalf("Execute() = %#v, %v", resp, err)
	}
	record := readExecutorUsageRecord(t, records)
	if record.Provider != "plugin-provider" || record.AuthID != auth.ID || record.AuthIndex != auth.Index ||
		record.Stream ||
		record.Failed {
		t.Fatalf("usage identity/outcome = %#v", record)
	}
	if record.Detail.InputTokens != 7 || record.Detail.OutputTokens != 9 ||
		record.Detail.ReasoningTokens != 2 ||
		record.Detail.TotalTokens != 16 {
		t.Fatalf("usage detail = %#v, want 7 input and 9 output tokens", record.Detail)
	}
	if record.RequestServiceTier != "flex" || record.ResponseServiceTier != "priority" {
		t.Fatalf(
			"usage service tiers = %q/%q, want flex/priority",
			record.RequestServiceTier,
			record.ResponseServiceTier,
		)
	}
	assertNoSecondExecutorUsage(t, records)
}

func TestExecutorAdapterPublishesStreamUsageAcrossChunks(t *testing.T) {
	records := registerExecutorUsageCapture(t)
	chunks := make(chan pluginapi.ExecutorStreamChunk, 4)
	chunks <- pluginapi.ExecutorStreamChunk{
		Payload: []byte((`data: {"type":"response.completed","usage":` +
			`{"input_tokens":`)),
	}
	chunks <- pluginapi.ExecutorStreamChunk{
		Payload: []byte(("5,\"output_tokens\":8},\"service_tier\":" +
			"\"priority\"}\n\n")),
	}
	close(chunks)
	adapter := &executorAdapter{
		host: New(), pluginID: "stream-usage", provider: "plugin-provider",
		executor: &fakeExecutor{
			executeStream: func(_ context.Context, _ pluginapi.ExecutorRequest) (
				pluginapi.ExecutorStreamResponse,
				error,
			) {
				return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
			},
		},
		inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
		outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
	}
	auth := &coreauth.Auth{ID: "stream-selected", Provider: "plugin-provider", Index: "stream-index"}
	result, err := adapter.ExecuteStream(
		context.Background(), auth,
		coreexecutor.Request{
			Model: "model-1", Format: sdktranslator.FormatOpenAIResponse, Payload: []byte(`{"model":"model-1"}`),
		},
		coreexecutor.Options{Stream: true},
	)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var delivered []byte
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream error: %v", chunk.Err)
		}
		delivered = append(delivered, chunk.Payload...)
	}
	if !bytes.Contains(delivered, []byte(`"input_tokens":5`)) {
		t.Fatalf("stream delivered = %q, missing split usage event", delivered)
	}
	record := readExecutorUsageRecord(t, records)
	if record.AuthID != auth.ID || record.AuthIndex != auth.Index || !record.Stream || record.Failed ||
		record.Detail.InputTokens !=
			5 ||
		record.Detail.OutputTokens !=
			8 ||
		record.Detail.TotalTokens !=
			13 ||
		record.ResponseServiceTier !=
			"priority" {
		t.Fatalf("stream usage = %#v, want selected credential and upstream token usage", record)
	}
	assertNoSecondExecutorUsage(t, records)
}

func TestExecutorAdapterPublishesPartialStreamUsageOnError(t *testing.T) {
	records := registerExecutorUsageCapture(t)
	streamErr := errors.New("plugin stream failed")
	chunks := make(chan pluginapi.ExecutorStreamChunk, 3)
	chunks <- pluginapi.ExecutorStreamChunk{
		Payload: []byte(("data: {\"usage\":{\"input_tokens\":3," +
			"\"output_tokens\":4},\"service_tier\":" +
			"\"flex\"}\n\n")),
	}
	chunks <- pluginapi.ExecutorStreamChunk{Err: streamErr}
	close(chunks)
	adapter := &executorAdapter{
		host: New(), pluginID: "stream-failure", provider: "plugin-provider",
		executor: &fakeExecutor{
			executeStream: func(_ context.Context, _ pluginapi.ExecutorRequest) (
				pluginapi.ExecutorStreamResponse,
				error,
			) {
				return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
			},
		},
		inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
		outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
	}
	auth := &coreauth.Auth{ID: "failure-selected", Provider: "plugin-provider", Index: "failure-index"}
	result, err := adapter.ExecuteStream(
		context.Background(), auth,
		coreexecutor.Request{
			Model: "model-1", Format: sdktranslator.FormatOpenAIResponse, Payload: []byte(`{"model":"model-1"}`),
		},
		coreexecutor.Options{Stream: true},
	)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var gotErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			gotErr = chunk.Err
		}
	}
	if !errors.Is(gotErr, streamErr) {
		t.Fatalf("stream error = %v, want %v", gotErr, streamErr)
	}
	record := readExecutorUsageRecord(t, records)
	if record.AuthID != auth.ID || record.AuthIndex != auth.Index || !record.Stream || !record.Failed ||
		record.Detail.InputTokens != 3 || record.Detail.OutputTokens != 4 || record.ResponseServiceTier != "flex" {
		t.Fatalf("failed stream usage = %#v, want partial tokens and failed outcome", record)
	}
	assertNoSecondExecutorUsage(t, records)
}

func TestExecutorAdapterPublishesCanceledStreamUsage(t *testing.T) {
	records := registerExecutorUsageCapture(t)
	chunks := make(chan pluginapi.ExecutorStreamChunk)
	adapter := &executorAdapter{
		host: New(), pluginID: "stream-cancellation", provider: "plugin-provider",
		executor: &fakeExecutor{
			executeStream: func(_ context.Context, _ pluginapi.ExecutorRequest) (
				pluginapi.ExecutorStreamResponse,
				error,
			) {
				return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
			},
		},
		inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
		outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAIResponse},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	auth := &coreauth.Auth{ID: "cancel-selected", Provider: "plugin-provider", Index: "cancel-index"}
	result, err := adapter.ExecuteStream(
		ctx, auth,
		coreexecutor.Request{
			Model: "model-1", Format: sdktranslator.FormatOpenAIResponse, Payload: []byte(`{"model":"model-1"}`),
		},
		coreexecutor.Options{Stream: true},
	)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	cancel()
	select {
	case <-result.Chunks:
	case <-time.After(time.Second):
		t.Fatal("canceled stream did not close")
	}
	record := readExecutorUsageRecord(t, records)
	if record.AuthID != auth.ID || !record.Stream || !record.Failed {
		t.Fatalf("canceled stream usage = %#v, want selected auth failed", record)
	}
	assertNoSecondExecutorUsage(t, records)
}

func TestExecutorAdapterPublishesSelectedAuthFailure(t *testing.T) {
	records := registerExecutorUsageCapture(t)
	execErr := errors.New("plugin execution failed")
	adapter := &executorAdapter{
		host: New(), pluginID: "usage-failure", provider: "plugin-provider",
		executor: &fakeExecutor{
			execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				return pluginapi.ExecutorResponse{}, execErr
			},
		},
		inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAI},
		outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAI},
	}
	auth := &coreauth.Auth{ID: "failed-selected", Provider: "plugin-provider", Index: "failed-index"}
	_, err := adapter.Execute(
		context.Background(), auth,
		coreexecutor.Request{
			Model: "model-1", Format: sdktranslator.FormatOpenAI, Payload: []byte(`{"model":"model-1"}`),
		},
		coreexecutor.Options{},
	)
	if !errors.Is(err, execErr) {
		t.Fatalf("Execute() error = %v, want %v", err, execErr)
	}
	record := readExecutorUsageRecord(t, records)
	if record.AuthID != auth.ID || record.AuthIndex != auth.Index || !record.Failed ||
		record.Detail.TotalTokens != 0 {
		t.Fatalf("failed executor usage = %#v, want failed selected credential", record)
	}
	assertNoSecondExecutorUsage(t, records)
}

func TestExecutorAdapterReturnsCheckedRequestTranslationFailure(t *testing.T) {
	const source sdktranslator.Format = "pluginhost-checked-error-source"
	const target sdktranslator.Format = "pluginhost-checked-error-target"
	rejected := errors.New("unsupported request content")
	sdktranslator.RegisterCheckedRequest(
		source, target, func(string, []byte, bool) ([]byte, error) {
			return nil, rejected
		},
	)
	called := false
	adapter := &executorAdapter{
		host: New(), pluginID: "checked-translation", provider: "test",
		inputFormats: []sdktranslator.Format{target}, outputFormats: []sdktranslator.Format{target},
		executor: &fakeExecutor{
			execute: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				called = true
				return pluginapi.ExecutorResponse{}, nil
			},
		},
	}
	req := coreexecutor.Request{Model: "m", Format: source, Payload: []byte(`{"input":[]}`)}
	opts := coreexecutor.Options{SourceFormat: source, ResponseFormat: target}
	if _, err := adapter.Execute(context.Background(), nil, req, opts); !errors.Is(err, rejected) || called {
		t.Fatalf("Execute() error = %v, executor called = %v; want translation rejection", err, called)
	}
}

func TestExecutorAdapterUsesResponseFormatForOutputTranslation(t *testing.T) {
	claudeResponse := []byte(`{"id":"msg_1","type":"message","model":"claude-test","role":"assistant",` +
		`"content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	openAIRequest := []byte(`{"model":"model-1","messages":[{"role":"user","content":"hi"}]}`)

	var captured pluginapi.ExecutorRequest
	adapter := &executorAdapter{
		host:          New(),
		pluginID:      "executor-plugin",
		provider:      "plugin-provider",
		inputFormats:  []sdktranslator.Format{sdktranslator.FormatClaude},
		outputFormats: []sdktranslator.Format{sdktranslator.FormatClaude},
		executor: &fakeExecutor{
			execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				captured = req
				return pluginapi.ExecutorResponse{Payload: claudeResponse}, nil
			},
		},
	}

	resp, errExecute := adapter.Execute(
		context.Background(), &coreauth.Auth{}, coreexecutor.Request{
			Model:   "model-1",
			Format:  sdktranslator.FormatOpenAI,
			Payload: openAIRequest,
		}, coreexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatClaude,
		},
	)
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if captured.SourceFormat != sdktranslator.FormatClaude.String() {
		t.Fatalf("executor SourceFormat = %q, want %q", captured.SourceFormat, sdktranslator.FormatClaude)
	}
	if captured.Format != sdktranslator.FormatClaude.String() {
		t.Fatalf("executor Format = %q, want %q", captured.Format, sdktranslator.FormatClaude)
	}
	if bytes.Equal(captured.Payload, openAIRequest) ||
		!bytes.Contains(captured.Payload, []byte(`"max_tokens":32000`)) {
		t.Fatalf("executor payload = %s, want translated Claude request", captured.Payload)
	}
	if !bytes.Equal(resp.Payload, claudeResponse) {
		t.Fatalf("Execute() payload = %s, want Claude response payload %s", resp.Payload, claudeResponse)
	}
}

func TestExecutorAdapterSelectsCustomOutputWithHostResponseTranslator(t *testing.T) {
	customOutputFormat := sdktranslator.Format("plugin-custom-output")
	requestedFormat := sdktranslator.FormatOpenAI
	body := []byte("plugin-body")
	translatedBody := []byte("translated-body")
	var captured pluginapi.ResponseTransformRequest

	host := newHostWithRecords(
		capabilityRecord{
			id: "response-translator",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseTranslator: responseTranslatorFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							captured = req
							return pluginapi.PayloadResponse{Body: translatedBody}, nil
						},
					),
				},
			},
		},
	)
	sdktranslator.SetPluginHooks(host)
	t.Cleanup(
		func() {
			sdktranslator.SetPluginHooks(nil)
		},
	)

	adapter := &executorAdapter{
		host:          host,
		pluginID:      "executor-plugin",
		provider:      "plugin-provider",
		inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAI},
		outputFormats: []sdktranslator.Format{customOutputFormat},
		executor: &fakeExecutor{
			execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				if req.Format != customOutputFormat.String() {
					t.Fatalf("executor Format = %q, want %q", req.Format, customOutputFormat)
				}
				return pluginapi.ExecutorResponse{Payload: body}, nil
			},
		},
	}

	resp, errExecute := adapter.Execute(
		context.Background(), &coreauth.Auth{}, coreexecutor.Request{
			Model:   "model-1",
			Format:  sdktranslator.FormatOpenAI,
			Payload: []byte(`{"model":"model-1"}`),
		}, coreexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: requestedFormat,
		},
	)
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if !bytes.Equal(resp.Payload, translatedBody) {
		t.Fatalf("Execute() payload = %q, want %q", resp.Payload, translatedBody)
	}
	if captured.FromFormat != customOutputFormat.String() || captured.ToFormat != requestedFormat.String() {
		t.Fatalf(
			"translator formats = %q -> %q, want %q -> %q",
			captured.FromFormat,
			captured.ToFormat,
			customOutputFormat,
			requestedFormat,
		)
	}
	if captured.Stream {
		t.Fatal("translator Stream = true, want false")
	}
	if !bytes.Equal(captured.Body, body) {
		t.Fatalf("translator body = %q, want %q", captured.Body, body)
	}
}

func TestExecutorAdapterConsumesTranslatedStreamChunksWithoutOutput(t *testing.T) {
	adapter := &executorAdapter{}
	//goland:noinspection SpellCheckingInspection
	const model = "qmodel_latest"
	request := []byte(`{"model":"` + model + `","stream":true,"tool_choice":"auto","parallel_tool_calls":true}`)
	prepared := preparedExecutorCall{
		req: coreexecutor.Request{
			Model:   model,
			Payload: request,
		},
		opts: coreexecutor.Options{
			OriginalRequest: request,
		},
		requestedFormat: sdktranslator.FormatOpenAIResponse,
		outputFormat:    sdktranslator.FormatOpenAI,
	}
	var param any

	startPayload := []byte(`{"choices":[{"delta":{"content":"","tool_calls":[{"function":` +
		`{"arguments":"","name":"get_weather"},"id":"call_69755759d70640e3b7a42805","index":0,"type":"function"}]},` +
		`"index":0}],"created":1780767281,"id":"chatcmpl-ba492ed2-2901-9d1f-80e7-b6dfe97fefaa",` +
		`"model":"auto","object":"chat.completion.chunk"}`)
	if got := adapter.translateExecutorStreamPayload(
		context.Background(), prepared, startPayload, &param,
	); len(got) == 0 {
		t.Fatal("tool call start payload was not translated")
	}

	emptyArgumentsPayload := []byte(`{"choices":[{"delta":{"content":"","tool_calls":[{"function":{"arguments":""},` +
		`"id":"","index":0,"type":"function"}]},"index":0}],"created":1780767281,` +
		`"id":"chatcmpl-ba492ed2-2901-9d1f-80e7-b6dfe97fefaa","model":"auto","object":"chat.completion.chunk"}`)
	if got := adapter.translateExecutorStreamPayload(
		context.Background(), prepared, emptyArgumentsPayload, &param,
	); len(got) != 0 {
		t.Fatalf("empty arguments payload leaked through translation fallback: %q", got[0])
	}

	finishPayload := []byte(`{"choices":[{"delta":{},"finish_reason":"tool_calls","index":0}],"created":1780767281,` +
		`"id":"chatcmpl-ba492ed2-2901-9d1f-80e7-b6dfe97fefaa","model":"auto","object":"chat.completion.chunk"}`)
	if got := adapter.translateExecutorStreamPayload(
		context.Background(), prepared, finishPayload, &param,
	); len(got) == 0 {
		t.Fatal("finish payload was not translated")
	}

	usagePayload := []byte(`{"choices":[],"created":1780767281,"id":"chatcmpl-ba492ed2-2901-9d1f-80e7-b6dfe97fefaa",` +
		`"model":"auto","object":"chat.completion.chunk","usage":{"completion_tokens":179,` +
		`"completion_tokens_details":{"reasoning_tokens":121},"prompt_tokens":331,` +
		`"prompt_tokens_details":{"cached_tokens":0},"total_tokens":510}}`)
	if got := adapter.translateExecutorStreamPayload(
		context.Background(), prepared, usagePayload, &param,
	); len(got) != 0 {
		t.Fatalf("usage-only payload leaked through translation fallback: %q", got[0])
	}

	donePayload := []byte(`data: [DONE]`)
	doneFrames := adapter.translateExecutorStreamPayload(context.Background(), prepared, donePayload, &param)
	if len(doneFrames) != 1 {
		t.Fatalf("done payload translated to %d frames, want 1", len(doneFrames))
	}
	if !bytes.Contains(doneFrames[0], []byte("response.completed")) {
		t.Fatalf("done payload did not produce response.completed: %q", doneFrames[0])
	}
	if !bytes.Contains(doneFrames[0], []byte(`"input_tokens":331`)) ||
		!bytes.Contains(doneFrames[0], []byte(`"output_tokens":179`)) ||
		!bytes.Contains(doneFrames[0], []byte(`"reasoning_tokens":121`)) ||
		!bytes.Contains(doneFrames[0], []byte(`"total_tokens":510`)) {
		t.Fatalf("completed payload did not preserve usage: %q", doneFrames[0])
	}
}

func TestExecutorAdapterClosedStreamEmitsSuccessTail(t *testing.T) {
	adapter := &executorAdapter{}
	request := []byte(`{"model":"model-1","stream":true}`)
	prepared := preparedExecutorCall{
		req: coreexecutor.Request{Model: "model-1", Payload: request},
		opts: coreexecutor.Options{
			OriginalRequest: request,
		},
		requestedFormat: sdktranslator.FormatOpenAIResponse,
		outputFormat:    sdktranslator.FormatOpenAI,
	}
	input := make(chan pluginapi.ExecutorStreamChunk, 1)
	input <- pluginapi.ExecutorStreamChunk{
		Payload: []byte((`{"choices":[{"delta":{"content":"hello"},"index":0}],"model":` +
			`"model-1","object":"chat.completion.chunk"}`)),
	}
	close(input)

	var output bytes.Buffer
	for chunk := range adapter.translateExecutorStreamChunks(context.Background(), prepared, input) {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		output.Write(chunk.Payload)
	}
	if !bytes.Contains(output.Bytes(), []byte("response.completed")) {
		t.Fatalf("closed stream did not emit response.completed: %q", output.Bytes())
	}
}

func TestExecutorAdapterTerminalStreamErrorDoesNotEmitSuccessTail(t *testing.T) {
	adapter := &executorAdapter{}
	request := []byte(`{"model":"model-1","stream":true}`)
	prepared := preparedExecutorCall{
		req: coreexecutor.Request{Model: "model-1", Payload: request},
		opts: coreexecutor.Options{
			OriginalRequest: request,
		},
		requestedFormat: sdktranslator.FormatOpenAIResponse,
		outputFormat:    sdktranslator.FormatOpenAI,
	}
	input := make(chan pluginapi.ExecutorStreamChunk, 2)
	input <- pluginapi.ExecutorStreamChunk{
		Payload: []byte(`{"choices":[{"delta":{"content":"hello"},"index":0}],"model":"model-1"}`),
	}
	input <- pluginapi.ExecutorStreamChunk{Err: errors.New("terminal boom")}
	close(input)

	sawError := false
	for chunk := range adapter.translateExecutorStreamChunks(context.Background(), prepared, input) {
		if chunk.Err != nil {
			sawError = true
			continue
		}
		if sawError {
			t.Fatalf("payload emitted after terminal error: %q", chunk.Payload)
		}
		if bytes.Contains(chunk.Payload, []byte("response.completed")) {
			t.Fatalf("success tail emitted before terminal error: %q", chunk.Payload)
		}
	}
	if !sawError {
		t.Fatal("terminal stream error was not forwarded")
	}
}

func TestExecutorAdapterKeepsRawStreamFallbackWithOnlyHostResponseTranslator(t *testing.T) {
	customOutputFormat := sdktranslator.Format("plugin-custom-stream-output")
	requestedFormat := sdktranslator.FormatOpenAI
	payload := []byte(`{"custom":"chunk"}`)
	host := newHostWithRecords(
		capabilityRecord{
			id: "empty-response-translator",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ResponseTranslator: responseTranslatorFunc(
						func(ctx context.Context, req pluginapi.ResponseTransformRequest) (
							pluginapi.PayloadResponse,
							error,
						) {
							return pluginapi.PayloadResponse{}, nil
						},
					),
				},
			},
		},
	)
	sdktranslator.SetPluginHooks(host)
	t.Cleanup(
		func() {
			sdktranslator.SetPluginHooks(nil)
		},
	)
	adapter := &executorAdapter{
		host: host,
	}
	prepared := preparedExecutorCall{
		req: coreexecutor.Request{
			Model:   "model-1",
			Payload: []byte(`{"model":"model-1"}`),
		},
		opts: coreexecutor.Options{
			OriginalRequest: []byte(`{"model":"model-1","stream":true}`),
		},
		requestedFormat: requestedFormat,
		outputFormat:    customOutputFormat,
	}
	var param any

	frames := adapter.translateExecutorStreamPayload(context.Background(), prepared, payload, &param)
	if len(frames) != 1 {
		t.Fatalf("translated stream frame count = %d, want 1", len(frames))
	}
	if !bytes.Equal(frames[0], payload) {
		t.Fatalf("translated stream frame = %q, want raw payload %q", frames[0], payload)
	}
}

func TestExecutorAdapterPanicFusesAndReturnsError(t *testing.T) {
	host := New()
	calls := 0
	adapter := &executorAdapter{
		host:          host,
		pluginID:      "executor-panic",
		provider:      "plugin-provider",
		inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAI},
		outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAI},
		executor: &fakeExecutor{
			execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				calls++
				panic("execute panic")
			},
			countTokens: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				calls++
				return pluginapi.ExecutorResponse{Payload: []byte("should-not-run")}, nil
			},
		},
	}

	resp, errExecute := adapter.Execute(
		context.Background(), &coreauth.Auth{}, coreexecutor.Request{}, coreexecutor.Options{},
	)
	if errExecute == nil {
		t.Fatal("Execute() error = nil, want panic converted to error")
	}
	// Execute returns a zero response when a plugin panic is converted to an error.
	// noinspection GoDfaErrorMayBeNotNil
	if len(resp.Payload) != 0 {
		t.Fatalf("Execute() response = %#v, want zero response", resp)
	}
	if !host.isPluginFused("executor-panic") {
		t.Fatal("executor-panic was not fused")
	}
	if calls != 1 {
		t.Fatalf("plugin calls after first Execute() = %d, want 1", calls)
	}

	count, errCountTokens := adapter.CountTokens(
		context.Background(), &coreauth.Auth{}, coreexecutor.Request{}, coreexecutor.Options{},
	)
	if errCountTokens == nil {
		t.Fatal("CountTokens() error after fuse = nil, want unavailable error")
	}
	// CountTokens returns a zero response when the plugin has already been fused.
	// noinspection GoDfaErrorMayBeNotNil
	if len(count.Payload) != 0 {
		t.Fatalf("CountTokens() response after fuse = %#v, want zero response", count)
	}
	if calls != 1 {
		t.Fatalf("plugin calls after fused CountTokens() = %d, want 1", calls)
	}
}

func TestMapExecutorStreamChunksExitsWhenContextCanceledWithoutDownstreamConsumer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	in := make(chan pluginapi.ExecutorStreamChunk)
	out := mapExecutorStreamChunks(ctx, in)
	sent := make(chan struct{})

	go func() {
		in <- pluginapi.ExecutorStreamChunk{Payload: []byte("chunk")}
		close(sent)
	}()

	select {
	case <-sent:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("input chunk was not accepted by bridge")
	}
	cancel()
	time.Sleep(10 * time.Millisecond)

	select {
	case chunk, ok := <-out:
		if ok {
			t.Fatalf("output channel produced chunk after cancel: %#v", chunk)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("output channel was not closed after context cancellation")
	}
}

func newHostWithRecords(records ...capabilityRecord) *Host {
	host := New()
	sortRecords(records)
	host.applyGeneration = 1
	host.snapshot.Store(&Snapshot{enabled: true, records: records})
	return host
}

type stringSliceAlias []string

type mapSliceAlias []map[string]string

type requestNormalizerFunc func(context.Context, pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error)

func (f requestNormalizerFunc) NormalizeRequest(
	ctx context.Context,
	req pluginapi.RequestTransformRequest,
) (pluginapi.PayloadResponse, error) {
	return f(ctx, req)
}

type requestTranslatorFunc func(context.Context, pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error)

func (f requestTranslatorFunc) TranslateRequest(
	ctx context.Context,
	req pluginapi.RequestTransformRequest,
) (pluginapi.PayloadResponse, error) {
	return f(ctx, req)
}

type responseNormalizerFunc func(context.Context, pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error)

func (f responseNormalizerFunc) NormalizeResponse(
	ctx context.Context,
	req pluginapi.ResponseTransformRequest,
) (pluginapi.PayloadResponse, error) {
	return f(ctx, req)
}

type responseTranslatorFunc func(context.Context, pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error)

func (f responseTranslatorFunc) TranslateResponse(
	ctx context.Context,
	req pluginapi.ResponseTransformRequest,
) (pluginapi.PayloadResponse, error) {
	return f(ctx, req)
}

type webSocketObserverFunc func(context.Context, pluginapi.WebSocketResponseEvent) error

func (f webSocketObserverFunc) ObserveWebSocketResponseEvent(
	ctx context.Context,
	event pluginapi.WebSocketResponseEvent,
) error {
	return f(ctx, event)
}

type quotaProviderStub struct {
	identifier string
	describe   func(context.Context, pluginapi.QuotaDescribeRequest) (pluginapi.QuotaDescribeResponse, error)
	fetch      func(context.Context, pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error)
	reset      func(context.Context, pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error)
}

func (p quotaProviderStub) Identifier() string {
	return p.identifier
}

func (p quotaProviderStub) DescribeQuota(
	ctx context.Context,
	req pluginapi.QuotaDescribeRequest,
) (pluginapi.QuotaDescribeResponse, error) {
	if p.describe == nil {
		return pluginapi.QuotaDescribeResponse{}, pluginapi.ErrQuotaUnsupported
	}
	return p.describe(ctx, req)
}

func (p quotaProviderStub) FetchQuota(
	ctx context.Context,
	req pluginapi.QuotaFetchRequest,
) (pluginapi.QuotaFetchResponse, error) {
	if p.fetch == nil {
		return pluginapi.QuotaFetchResponse{}, pluginapi.ErrQuotaUnsupported
	}
	return p.fetch(ctx, req)
}

func (p quotaProviderStub) ResetQuota(
	ctx context.Context,
	req pluginapi.QuotaResetRequest,
) (pluginapi.QuotaResetResponse, error) {
	if p.reset == nil {
		return pluginapi.QuotaResetResponse{}, pluginapi.ErrQuotaUnsupported
	}
	return p.reset(ctx, req)
}

type usagePluginFunc func(context.Context, pluginapi.UsageRecord)

func (f usagePluginFunc) HandleUsage(ctx context.Context, record pluginapi.UsageRecord) {
	f(ctx, record)
}

type coreUsagePluginFunc func(context.Context, coreusage.Record)

func (f coreUsagePluginFunc) HandleUsage(ctx context.Context, record coreusage.Record) {
	f(ctx, record)
}

type staticAccessProvider struct {
	identifier string
}

func (p staticAccessProvider) Identifier() string {
	return p.identifier
}

func (staticAccessProvider) Authenticate(
	context.Context,
	*http.Request,
) (*sdkaccess.Result, *sdkaccess.AuthError) {
	return nil, sdkaccess.NewNoCredentialsError()
}

type frontendAuthProviderFunc struct {
	identifier     string
	identifierFunc func() string
	authenticate   func(context.Context, pluginapi.FrontendAuthRequest) (pluginapi.FrontendAuthResponse, error)
}

func (f frontendAuthProviderFunc) Identifier() string {
	if f.identifierFunc != nil {
		return f.identifierFunc()
	}
	return f.identifier
}

func (f frontendAuthProviderFunc) Authenticate(
	ctx context.Context,
	req pluginapi.FrontendAuthRequest,
) (pluginapi.FrontendAuthResponse, error) {
	return f.authenticate(ctx, req)
}

type panicFrontendAuthProvider struct{}

func (panicFrontendAuthProvider) Identifier() string {
	panic("identifier panic")
}

func (panicFrontendAuthProvider) Authenticate(
	_ context.Context,
	_ pluginapi.FrontendAuthRequest,
) (pluginapi.FrontendAuthResponse, error) {
	return pluginapi.FrontendAuthResponse{}, nil
}

type fakeAuthProvider struct {
	identifier  string
	parseAuth   func(context.Context, pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error)
	startLogin  func(context.Context, pluginapi.AuthLoginStartRequest) (pluginapi.AuthLoginStartResponse, error)
	pollLogin   func(context.Context, pluginapi.AuthLoginPollRequest) (pluginapi.AuthLoginPollResponse, error)
	refreshAuth func(context.Context, pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error)
}

func (p fakeAuthProvider) Identifier() string {
	return p.identifier
}

func (p fakeAuthProvider) ParseAuth(ctx context.Context, req pluginapi.AuthParseRequest) (
	pluginapi.AuthParseResponse,
	error,
) {
	if p.parseAuth == nil {
		return pluginapi.AuthParseResponse{}, nil
	}
	return p.parseAuth(ctx, req)
}

func (p fakeAuthProvider) StartLogin(
	ctx context.Context,
	req pluginapi.AuthLoginStartRequest,
) (pluginapi.AuthLoginStartResponse, error) {
	if p.startLogin == nil {
		return pluginapi.AuthLoginStartResponse{}, nil
	}
	return p.startLogin(ctx, req)
}

func (p fakeAuthProvider) PollLogin(
	ctx context.Context,
	req pluginapi.AuthLoginPollRequest,
) (pluginapi.AuthLoginPollResponse, error) {
	if p.pollLogin == nil {
		return pluginapi.AuthLoginPollResponse{}, nil
	}
	return p.pollLogin(ctx, req)
}

func (p fakeAuthProvider) RefreshAuth(
	ctx context.Context,
	req pluginapi.AuthRefreshRequest,
) (pluginapi.AuthRefreshResponse, error) {
	if p.refreshAuth == nil {
		return pluginapi.AuthRefreshResponse{}, nil
	}
	return p.refreshAuth(ctx, req)
}

type modelRegistrarFunc func(context.Context, pluginapi.ModelRegistrationRequest) (
	pluginapi.ModelRegistrationResponse,
	error,
)

func (f modelRegistrarFunc) RegisterModels(
	ctx context.Context,
	req pluginapi.ModelRegistrationRequest,
) (pluginapi.ModelRegistrationResponse, error) {
	return f(ctx, req)
}

type modelProviderFunc struct {
	staticModels  func(context.Context, pluginapi.StaticModelRequest) (pluginapi.ModelResponse, error)
	modelsForAuth func(context.Context, pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error)
}

func (f modelProviderFunc) StaticModels(ctx context.Context, req pluginapi.StaticModelRequest) (
	pluginapi.ModelResponse,
	error,
) {
	if f.staticModels == nil {
		return pluginapi.ModelResponse{}, nil
	}
	return f.staticModels(ctx, req)
}

func (f modelProviderFunc) ModelsForAuth(ctx context.Context, req pluginapi.AuthModelRequest) (
	pluginapi.ModelResponse,
	error,
) {
	if f.modelsForAuth == nil {
		return pluginapi.ModelResponse{}, nil
	}
	return f.modelsForAuth(ctx, req)
}

func staticModelRegistrar(provider, modelID string) pluginapi.ModelRegistrar {
	return modelRegistrarFunc(
		func(ctx context.Context, req pluginapi.ModelRegistrationRequest) (pluginapi.ModelRegistrationResponse, error) {
			return pluginapi.ModelRegistrationResponse{
				Provider: provider,
				Models: []pluginapi.ModelInfo{
					{
						ID: modelID,
					},
				},
			}, nil
		},
	)
}

func registeredProviderIdentifier(identifier string) bool {
	for _, provider := range sdkaccess.RegisteredProviders() {
		if provider != nil && provider.Identifier() == identifier {
			return true
		}
	}
	return false
}

type fakeModelRegistry struct {
	clients     map[string]*fakeModelClient
	unregisters []string
}

type fakeModelClient struct {
	provider string
	models   []*registry.ModelInfo
}

func newFakeModelRegistry() *fakeModelRegistry {
	return &fakeModelRegistry{
		clients: make(map[string]*fakeModelClient),
	}
}

func (r *fakeModelRegistry) RegisterClient(clientID, clientProvider string, models []*registry.ModelInfo) {
	r.clients[clientID] = &fakeModelClient{
		provider: clientProvider,
		models:   models,
	}
}

func (r *fakeModelRegistry) UnregisterClient(clientID string) {
	delete(r.clients, clientID)
	r.unregisters = append(r.unregisters, clientID)
}

func (r *fakeModelRegistry) GetModelProviders(modelID string) []string {
	counts := make(map[string]int)
	for _, client := range r.clients {
		if client == nil || client.provider == "" {
			continue
		}
		for _, model := range client.models {
			if model != nil && model.ID == modelID {
				counts[client.provider]++
			}
		}
	}
	providers := make([]string, 0, len(counts))
	for provider := range counts {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	return providers
}

type fakeExecutorManager struct {
	executors     map[string]coreauth.ProviderExecutor
	registerCalls int
	unregisters   []string
}

func newFakeExecutorManager() *fakeExecutorManager {
	return &fakeExecutorManager{
		executors: make(map[string]coreauth.ProviderExecutor),
	}
}

func (m *fakeExecutorManager) Executor(provider string) (coreauth.ProviderExecutor, bool) {
	executor, okExecutor := m.executors[provider]
	return executor, okExecutor
}

func (m *fakeExecutorManager) RegisterExecutor(executor coreauth.ProviderExecutor) {
	m.registerCalls++
	m.executors[executor.Identifier()] = executor
}

func (m *fakeExecutorManager) RegisterExecutorIfAbsent(executor coreauth.ProviderExecutor) bool {
	if _, exists := m.executors[executor.Identifier()]; exists {
		return false
	}
	m.RegisterExecutor(executor)
	return true
}

func (m *fakeExecutorManager) ReplaceExecutorIfSame(
	expected,
	replacement coreauth.ProviderExecutor,
) bool {
	provider := replacement.Identifier()
	if m.executors[provider] != expected {
		return false
	}
	m.RegisterExecutor(replacement)
	return true
}

func (m *fakeExecutorManager) UnregisterExecutor(provider string) {
	delete(m.executors, provider)
	m.unregisters = append(m.unregisters, provider)
}

func (m *fakeExecutorManager) UnregisterExecutorIfSame(
	provider string,
	expected coreauth.ProviderExecutor,
) bool {
	if m.executors[provider] != expected {
		return false
	}
	m.UnregisterExecutor(provider)
	return true
}

type fakeProviderExecutor struct {
	provider string
}

func (e *fakeProviderExecutor) Identifier() string {
	return e.provider
}

func (e *fakeProviderExecutor) Execute(
	_ context.Context,
	_ *coreauth.Auth,
	_ coreexecutor.Request,
	_ coreexecutor.Options,
) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *fakeProviderExecutor) ExecuteStream(
	_ context.Context,
	_ *coreauth.Auth,
	_ coreexecutor.Request,
	_ coreexecutor.Options,
) (*coreexecutor.StreamResult, error) {
	return nil, nil
}

func (e *fakeProviderExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *fakeProviderExecutor) CountTokens(
	_ context.Context,
	_ *coreauth.Auth,
	_ coreexecutor.Request,
	_ coreexecutor.Options,
) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *fakeProviderExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (
	*http.Response,
	error,
) {
	return nil, nil
}

type fakeExecutor struct {
	identifier      string
	identifierFunc  func() string
	panicIdentifier bool
	execute         func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error)
	executeStream   func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error)
	countTokens     func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error)
	httpRequest     func(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error)
}

func (e *fakeExecutor) Identifier() string {
	if e.panicIdentifier {
		panic("identifier panic")
	}
	if e.identifierFunc != nil {
		return e.identifierFunc()
	}
	return e.identifier
}

func (e *fakeExecutor) Execute(
	ctx context.Context,
	req pluginapi.ExecutorRequest,
) (pluginapi.ExecutorResponse, error) {
	return e.execute(ctx, req)
}

func (e *fakeExecutor) ExecuteStream(
	ctx context.Context,
	req pluginapi.ExecutorRequest,
) (pluginapi.ExecutorStreamResponse, error) {
	return e.executeStream(ctx, req)
}

func (e *fakeExecutor) CountTokens(ctx context.Context, req pluginapi.ExecutorRequest) (
	pluginapi.ExecutorResponse,
	error,
) {
	return e.countTokens(ctx, req)
}

func (e *fakeExecutor) HttpRequest(
	ctx context.Context,
	req pluginapi.ExecutorHTTPRequest,
) (pluginapi.ExecutorHTTPResponse, error) {
	if e.httpRequest == nil {
		return pluginapi.ExecutorHTTPResponse{}, nil
	}
	return e.httpRequest(ctx, req)
}

func assertExecutorRequest(t *testing.T, req pluginapi.ExecutorRequest) {
	t.Helper()
	if req.AuthID !=
		"auth-1" ||
		req.AuthProvider !=
			"plugin-provider" ||
		req.Model !=
			"model-1" ||
		req.Format !=
			sdktranslator.FormatOpenAI.String() ||
		!req.Stream ||
		req.Alt !=
			"alt" ||
		req.Headers.Get("X-Request") !=
			"yes" ||
		string(req.OriginalRequest) !=
			"original" ||
		req.SourceFormat != sdktranslator.FormatOpenAI.String() ||
		string(req.Payload) != "payload" ||
		req.Metadata["req"] != "metadata" ||
		req.Metadata["opt"] != "metadata" {
		t.Fatalf("executor request = %#v, want mapped request", req)
	}
}

type failingReadCloser struct{}

func (failingReadCloser) Read(p []byte) (int, error) {
	copy(p, "partial")
	return len("partial"), errors.New("read failed")
}

func (failingReadCloser) Close() error {
	return nil
}

func TestHasAuthModelProviderDoesNotRunDiscovery(t *testing.T) {
	for _, mode := range []string{
		"auth", "executor", "registered", "static-only", "fused", "unloaded", "no-model-provider",
	} {
		t.Run(
			mode, func(t *testing.T) {
				calls := 0
				caps := pluginapi.Capabilities{
					ModelProvider: modelProviderFunc{
						staticModels: func(context.Context, pluginapi.StaticModelRequest) (
							pluginapi.ModelResponse,
							error,
						) {
							t.Error("ownership lookup called StaticModels")
							return pluginapi.ModelResponse{}, nil
						},
						modelsForAuth: func(context.Context, pluginapi.AuthModelRequest) (
							pluginapi.ModelResponse,
							error,
						) {
							calls++
							return pluginapi.ModelResponse{
								Provider: "antigravity", Models: []pluginapi.ModelInfo{{ID: "plugin-model"}},
								AuthUpdate: pluginapi.AuthData{
									Metadata: map[string]any{"access_token": "rotated"},
								},
							}, nil
						},
					},
				}
				switch mode {
				case "executor", "static-only":
					caps.Executor = &fakeExecutor{identifier: "antigravity"}
					caps.ExecutorModelScope = pluginapi.ExecutorModelScopeOAuth
					if mode == "static-only" {
						caps.ExecutorModelScope = pluginapi.ExecutorModelScopeStatic
					}
				case "registered":
				default:
					caps.AuthProvider = fakeAuthProvider{identifier: "antigravity"}
				}
				if mode == "no-model-provider" {
					caps.ModelProvider = nil
				}
				host := newHostWithRecords(
					capabilityRecord{
						id: "ownership", plugin: pluginapi.Plugin{Capabilities: caps},
					},
				)
				if mode == "registered" {
					host.modelProviders["ownership"] = "antigravity"
				}
				if mode == "fused" {
					host.fused["ownership"] = "test"
				}
				if mode == "unloaded" {
					host.snapshot.Store(emptySnapshot())
				}
				want := mode == "auth" || mode == "executor" || mode == "registered"
				for range 100 {
					if got := host.HasOAuthModelProvider(" ANTIGRAVITY "); got != want {
						t.Fatalf("ownership=%v, want %v", got, want)
					}
				}
				if calls != 0 || host.HasOAuthModelProvider("claude") || host.HasOAuthModelProvider("") {
					t.Fatal("ownership lookup executed discovery or matched an unrelated provider")
				}
				// The normal registration path must still consume discovery and auth updates.
				result := host.ModelsForAuth(
					t.Context(),
					&coreauth.Auth{ID: "account", Provider: "antigravity"},
				)
				if result.Handled != want {
					t.Fatal("ownership lookup disagrees with per-auth dispatch")
				}
				if want &&
					(calls !=
						1 ||
						result.Auth ==
							nil ||
						result.Auth.Metadata["access_token"] !=
							"rotated" ||
						len(result.Models) !=
							1) {
					t.Fatal("normal discovery lost model or credential updates")
				}
			},
		)
	}
	var host *Host
	if host.HasOAuthModelProvider("antigravity") {
		t.Fatal("nil host claims model ownership")
	}
}

// noinspection GoTypeAssertionOnErrors
func TestExecutorAdapterResponseTranslationOutcome(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		stream   bool
		original bool
	}{
		{name: "nonstream", original: true},
		{name: "stream", stream: true, original: true},
		{name: "nonstream-original-omitted"},
		{name: "stream-original-omitted", stream: true},
	} {
		stream, mode := testCase.stream, testCase.name
		for _, valid := range []bool{false, true} {
			name := mode + "/invalid"
			arguments := `{"input":42}`
			if valid {
				name = mode + "/valid"
				arguments = `{"input":"*** Begin Patch\n*** End Patch"}`
			}
			t.Run(
				name, func(t *testing.T) {
					records := registerExecutorUsageCapture(t)
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					request := []byte(
						(`{"model":"model-1","input":[{"role":"user","content":"synthetic"}],` +
							`"tools":[{"type":"custom","name":` +
							`"apply_patch"}]}`),
					)
					auth := &coreauth.Auth{
						ID: "synthetic-translation", Provider: "plugin-provider", Index: "synthetic-index",
					}
					function := map[string]any{"name": "apply_patch", "arguments": arguments}
					message := map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{"id": "call_1", "type": "function", "function": function},
						},
					}
					usage := map[string]any{"prompt_tokens": 3, "completion_tokens": 4, "total_tokens": 7}
					payload, err := json.Marshal(
						map[string]any{
							"id": "chatcmpl_synthetic", "model": "model-1", "choices": []any{
								map[string]any{
									"index": 0, "message": message, "finish_reason": "tool_calls",
								},
							}, "usage": usage,
						},
					)
					if err != nil {
						t.Fatal(err)
					}
					var producerContext context.Context
					adapter := &executorAdapter{
						host: New(), pluginID: "synthetic-translation", provider: auth.Provider,
						inputFormats:  []sdktranslator.Format{sdktranslator.FormatOpenAI},
						outputFormats: []sdktranslator.Format{sdktranslator.FormatOpenAI},
						executor: &fakeExecutor{
							execute: func(context.Context, pluginapi.ExecutorRequest) (
								pluginapi.ExecutorResponse,
								error,
							) {
								return pluginapi.ExecutorResponse{Payload: payload}, nil
							},
							executeStream: func(
								sourceCtx context.Context,
								_ pluginapi.ExecutorRequest,
							) (pluginapi.ExecutorStreamResponse, error) {
								producerContext = sourceCtx
								chunks := make(chan pluginapi.ExecutorStreamChunk, 3)
								call := map[string]any{
									"index": 0, "id": "call_1", "type": "function", "function": function,
								}
								first, errMarshal := json.Marshal(
									map[string]any{
										"id": "chatcmpl_synthetic", "model": "model-1", "choices": []any{
											map[string]any{
												"index": 0,
												"delta": map[string]any{
													"role":       "assistant",
													"tool_calls": []any{call},
												},
												"finish_reason": nil,
											},
										}, "usage": usage,
									},
								)
								if errMarshal != nil {
									t.Fatal(errMarshal)
								}
								last, errMarshal := json.Marshal(
									map[string]any{
										"id": "chatcmpl_synthetic", "model": "model-1", "choices": []any{
											map[string]any{
												"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls",
											},
										}, "usage": usage,
									},
								)
								if errMarshal != nil {
									t.Fatal(errMarshal)
								}
								chunks <- pluginapi.ExecutorStreamChunk{
									Payload: append(
										append(
											[]byte("data: "), first...,
										), '\n', '\n',
									),
								}
								chunks <- pluginapi.ExecutorStreamChunk{
									Payload: append(
										append(
											[]byte("data: "), last...,
										), '\n', '\n',
									),
								}
								chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: [DONE]\n\n")}
								close(chunks)
								return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
							},
						},
					}
					req := coreexecutor.Request{
						Model: "model-1", Format: sdktranslator.FormatOpenAIResponse, Payload: request,
					}
					opts := coreexecutor.Options{
						Stream: stream, SourceFormat: sdktranslator.FormatOpenAIResponse,
						ResponseFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: request,
					}
					if !testCase.original {
						opts.OriginalRequest = nil
					}
					var executionErr error
					if stream {
						result, errExecute := adapter.ExecuteStream(ctx, auth, req, opts)
						executionErr = errExecute
						if errExecute == nil {
							for chunk := range result.Chunks {
								if chunk.Err != nil {
									executionErr = chunk.Err
								}
							}
						}
					} else {
						_, executionErr = adapter.Execute(ctx, auth, req, opts)
					}
					if stream {
						select {
						case <-producerContext.Done():
						case <-time.After(time.Second):
							t.Error("plugin source context remains active after stream completion")
						}
						if ctx.Err() != nil {
							t.Errorf("stream completion canceled caller context: %v", ctx.Err())
						}
					}
					if valid && executionErr != nil {
						t.Errorf("valid translated response failed: %v", executionErr)
					}
					if !valid {
						statusError, ok := executionErr.(interface{ StatusCode() int })
						if !ok || statusError.StatusCode() != http.StatusBadGateway {
							t.Errorf("invalid tool translation error = %v, want SDK 502", executionErr)
						}
						if scoped, ok := executionErr.(coreexecutor.RequestScopedError); !ok ||
							!scoped.IsRequestScoped() {
							t.Errorf("translation error can affect credential availability: %v", executionErr)
						}
					}
					record := readExecutorUsageRecord(t, records)
					if record.Failed == valid || record.AuthID != auth.ID || record.Stream != stream {
						t.Errorf("translation usage outcome = %#v, valid=%v stream=%v", record, valid, stream)
					}
					if record.Detail.InputTokens != 3 || record.Detail.OutputTokens != 4 {
						t.Errorf("translation discarded observed usage: %#v", record.Detail)
					}
					assertNoSecondExecutorUsage(t, records)
				},
			)
		}
	}
}

// noinspection GoDfaErrorMayBeNotNil,GoTypeAssertionOnErrors
func TestExecutorAdapterCountReturnsResponseTranslationFailure(t *testing.T) {
	const requested sdktranslator.Format = "plugin-count-translation-client"
	const native sdktranslator.Format = "plugin-count-translation-native"
	sdktranslator.Register(
		requested, native, nil, sdktranslator.ResponseTransform{
			NonStream: func(_ context.Context, _ string, _, _, _ []byte, param *any) []byte {
				if param != nil {
					*param = executorResponseFailureState{}
				}
				return []byte(`{"count":7}`)
			},
		},
	)
	adapter := &executorAdapter{
		host: New(), pluginID: "synthetic-count-translation", provider: "plugin-provider",
		inputFormats: []sdktranslator.Format{requested}, outputFormats: []sdktranslator.Format{native},
		executor: &fakeExecutor{
			countTokens: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				return pluginapi.ExecutorResponse{Payload: []byte(`{"count":7}`)}, nil
			},
		},
	}
	response, err := adapter.CountTokens(
		context.Background(), &coreauth.Auth{},
		coreexecutor.Request{Model: "model-1", Payload: []byte(`{"input":"synthetic"}`)},
		coreexecutor.Options{SourceFormat: requested, ResponseFormat: requested},
	)
	status, ok := err.(interface{ StatusCode() int })
	if !ok || status.StatusCode() != http.StatusBadGateway || len(response.Payload) != 0 {
		t.Fatalf("count translation result = %#v, %v; want empty response and SDK 502", response, err)
	}
	if scoped, ok := err.(coreexecutor.RequestScopedError); !ok || !scoped.IsRequestScoped() {
		t.Fatalf("count translation error can affect credential availability: %v", err)
	}
}

type executorResponseFailureState struct{}

func (executorResponseFailureState) ResponseTranslationError() error {
	return errors.New("synthetic response translation failed")
}
