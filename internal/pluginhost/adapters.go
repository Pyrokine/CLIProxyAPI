package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/httpwire"
	internallogging "github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginstore"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkaccess "github.com/Pyrokine/CLIProxyAPI/v6/sdk/access"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator/builtin"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type registryModelInfo = registry.ModelInfo

type modelRegistry interface {
	RegisterClient(clientID, clientProvider string, models []*registry.ModelInfo)
	UnregisterClient(clientID string)
}

type modelProviderRegistry interface {
	modelRegistry
	GetModelProviders(modelID string) []string
}

type pluginModelRegistration struct {
	pluginID    string
	provider    string
	priority    int
	models      []*registry.ModelInfo
	outcome     pluginapi.ModelDiscoveryOutcome
	hasExecutor bool
	multi       bool
	additional  []pluginModelRegistration
}

func normalizedExecutorModelScope(caps pluginapi.Capabilities) pluginapi.ExecutorModelScope {
	if caps.Executor == nil {
		return pluginapi.ExecutorModelScopeBoth
	}
	switch caps.ExecutorModelScope {
	case pluginapi.ExecutorModelScopeStatic,
		pluginapi.ExecutorModelScopeOAuth,
		pluginapi.ExecutorModelScopeBoth:
		return caps.ExecutorModelScope
	default:
		return pluginapi.ExecutorModelScopeBoth
	}
}

func executorScopeAllowsStaticModels(caps pluginapi.Capabilities) bool {
	if caps.Executor == nil {
		return true
	}
	scope := normalizedExecutorModelScope(caps)
	return scope == pluginapi.ExecutorModelScopeStatic || scope == pluginapi.ExecutorModelScopeBoth
}

func executorScopeAllowsOAuthModels(caps pluginapi.Capabilities) bool {
	if caps.Executor == nil {
		return true
	}
	scope := normalizedExecutorModelScope(caps)
	return scope == pluginapi.ExecutorModelScopeOAuth || scope == pluginapi.ExecutorModelScopeBoth
}

func normalizeExecutorFormats(raw []string) []sdktranslator.Format {
	if len(raw) == 0 {
		return nil
	}
	out := make([]sdktranslator.Format, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		format := normalizeExecutorFormatName(item)
		if format == "" {
			continue
		}
		key := format.String()
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, format)
	}
	return out
}

func normalizeExecutorFormatName(raw string) sdktranslator.Format {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none":
		return ""
	case "chat-completions", "chat_completions", "openai-chat-completions", "openai_chat_completions":
		return sdktranslator.FormatOpenAI
	case "responses", "openai-responses", "openai_responses":
		return sdktranslator.FormatOpenAIResponse
	case "anthropic":
		return sdktranslator.FormatClaude
	default:
		return sdktranslator.FromString(strings.TrimSpace(raw))
	}
}

func executorFormatContains(formats []sdktranslator.Format, target sdktranslator.Format) bool {
	if target == "" {
		return false
	}
	return slices.Contains(formats, target)
}

type AuthModelResult struct {
	Provider       string
	Models         []*registry.ModelInfo
	Outcome        pluginapi.ModelDiscoveryOutcome
	Auth           *coreauth.Auth
	Snapshot       *Snapshot
	operationToken pluginOperationToken
	Handled        bool
	Err            error
}

func normalizePluginModelDiscoveryOutcome(
	outcome pluginapi.ModelDiscoveryOutcome,
) (pluginapi.ModelDiscoveryOutcome, error) {
	switch pluginapi.ModelDiscoveryOutcome(strings.ToLower(strings.TrimSpace(string(outcome)))) {
	case "", pluginapi.ModelDiscoveryComplete:
		return pluginapi.ModelDiscoveryComplete, nil
	case pluginapi.ModelDiscoveryPartial:
		return pluginapi.ModelDiscoveryPartial, nil
	case pluginapi.ModelDiscoveryInconclusive:
		return pluginapi.ModelDiscoveryInconclusive, nil
	default:
		return "", fmt.Errorf("unsupported model discovery outcome %q", outcome)
	}
}

func pluginModelInfoToRegistryModelInfo(model pluginapi.ModelInfo) *registry.ModelInfo {
	return &registry.ModelInfo{
		ID:                         model.ID,
		Object:                     model.Object,
		Created:                    model.Created,
		OwnedBy:                    model.OwnedBy,
		Type:                       model.Type,
		DisplayName:                model.DisplayName,
		CatalogName:                model.Name,
		Name:                       model.Name,
		Version:                    model.Version,
		Description:                model.Description,
		InputTokenLimit:            int(model.InputTokenLimit),
		OutputTokenLimit:           int(model.OutputTokenLimit),
		SupportedGenerationMethods: cloneStringSlice(model.SupportedGenerationMethods),
		ContextLength:              int(model.ContextLength),
		MaxCompletionTokens:        int(model.MaxCompletionTokens),
		SupportedParameters:        cloneStringSlice(model.SupportedParameters),
		SupportedInputModalities:   cloneStringSlice(model.SupportedInputModalities),
		SupportedOutputModalities:  cloneStringSlice(model.SupportedOutputModalities),
		Thinking:                   pluginThinkingSupportToRegistryThinkingSupport(model.Thinking),
		UserDefined:                model.UserDefined,
	}
}

func pluginThinkingSupportToRegistryThinkingSupport(
	thinking *pluginapi.ThinkingSupport,
) *registry.ThinkingSupport {
	if thinking == nil {
		return nil
	}
	return &registry.ThinkingSupport{
		Min:            thinking.Min,
		Max:            thinking.Max,
		ZeroAllowed:    thinking.ZeroAllowed,
		DynamicAllowed: thinking.DynamicAllowed,
		DisableType:    thinking.DisableType,
		Levels:         cloneStringSlice(thinking.Levels),
	}
}

func registryModelInfoToPluginModelInfo(model *registry.ModelInfo) pluginapi.ModelInfo {
	if model == nil {
		return pluginapi.ModelInfo{}
	}
	return pluginapi.ModelInfo{
		ID:                         model.ID,
		Object:                     model.Object,
		Created:                    model.Created,
		OwnedBy:                    model.OwnedBy,
		Type:                       model.Type,
		DisplayName:                model.DisplayName,
		Name:                       model.Name,
		Version:                    model.Version,
		Description:                model.Description,
		InputTokenLimit:            int64(model.InputTokenLimit),
		OutputTokenLimit:           int64(model.OutputTokenLimit),
		SupportedGenerationMethods: cloneStringSlice(model.SupportedGenerationMethods),
		ContextLength:              int64(model.ContextLength),
		MaxCompletionTokens:        int64(model.MaxCompletionTokens),
		SupportedParameters:        cloneStringSlice(model.SupportedParameters),
		SupportedInputModalities:   cloneStringSlice(model.SupportedInputModalities),
		SupportedOutputModalities:  cloneStringSlice(model.SupportedOutputModalities),
		Thinking:                   registryThinkingSupportToPluginThinkingSupport(model.Thinking),
		UserDefined:                model.UserDefined,
	}
}

func registryThinkingSupportToPluginThinkingSupport(
	thinking *registry.ThinkingSupport,
) *pluginapi.ThinkingSupport {
	if thinking == nil {
		return nil
	}
	return &pluginapi.ThinkingSupport{
		Min:            thinking.Min,
		Max:            thinking.Max,
		ZeroAllowed:    thinking.ZeroAllowed,
		DynamicAllowed: thinking.DynamicAllowed,
		DisableType:    thinking.DisableType,
		Levels:         cloneStringSlice(thinking.Levels),
	}
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	return append([]string(nil), in...)
}

func cloneRegistryModels(in []*registry.ModelInfo) []*registry.ModelInfo {
	if len(in) == 0 {
		return nil
	}
	out := make([]*registry.ModelInfo, 0, len(in))
	for _, model := range in {
		if model == nil {
			continue
		}
		copyModel := *model
		copyModel.SupportedGenerationMethods = cloneStringSlice(model.SupportedGenerationMethods)
		copyModel.SupportedParameters = cloneStringSlice(model.SupportedParameters)
		copyModel.SupportedInputModalities = cloneStringSlice(model.SupportedInputModalities)
		copyModel.SupportedOutputModalities = cloneStringSlice(model.SupportedOutputModalities)
		if model.Thinking != nil {
			thinkingInfo := *model.Thinking
			thinkingInfo.Levels = cloneStringSlice(model.Thinking.Levels)
			copyModel.Thinking = &thinkingInfo
		}
		out = append(out, &copyModel)
	}
	return out
}

func (h *Host) RegisterModels(ctx context.Context, modelRegistry modelRegistry) {
	if h == nil || modelRegistry == nil {
		return
	}

	token := h.capturePublicationToken()
	records := h.activeRecordsFromSnapshot(token.snapshot)
	registrations := make([]modelClientRegistration, 0)
	nextClients := make(map[string]struct{})
	nextProviders := make(map[string]string)
	nextModelRegistrations := make(map[string]pluginModelRegistration)
	appendRegistration := func(
		record capabilityRecord,
		provider string,
		models []*registry.ModelInfo,
		outcome pluginapi.ModelDiscoveryOutcome,
		multi bool,
	) {
		provider = strings.ToLower(strings.TrimSpace(provider))
		models = cloneRegistryModels(models)
		if provider == "" || len(models) == 0 {
			return
		}
		if outcome == "" {
			outcome = pluginapi.ModelDiscoveryComplete
		}
		previous := nextModelRegistrations[record.id]
		reg := pluginModelRegistration{
			pluginID:    record.id,
			provider:    provider,
			priority:    record.priority,
			models:      cloneRegistryModels(models),
			outcome:     outcome,
			hasExecutor: record.plugin.Capabilities.Executor != nil && previous.provider == "",
			multi:       multi,
		}
		if previous.provider == "" {
			nextModelRegistrations[record.id] = reg
			nextProviders[record.id] = provider
		} else {
			previous.additional = append(previous.additional, reg)
			nextModelRegistrations[record.id] = previous
		}
		if record.plugin.Capabilities.Executor == nil && !multi {
			clientID := "plugin:" + record.id + ":" + provider
			registrations = append(
				registrations, modelClientRegistration{
					pluginID: record.id,
					clientID: clientID,
					provider: provider,
					models:   models,
				},
			)
			nextClients[clientID] = struct{}{}
		}
	}
	preserveRegistration := func(record capabilityRecord) bool {
		previous := h.modelRegistration(record.id)
		if previous.pluginID == "" || previous.provider == "" || len(previous.models) == 0 {
			return false
		}
		appendRegistration(record, previous.provider, previous.models, previous.outcome, previous.multi)
		for _, reg := range previous.additional {
			appendRegistration(record, reg.provider, reg.models, reg.outcome, true)
		}
		return true
	}

	for _, record := range records {
		modelProvider := record.plugin.Capabilities.ModelProvider
		registrar := record.plugin.Capabilities.ModelRegistrar
		if modelProvider == nil && registrar == nil {
			continue
		}
		if record.plugin.SchemaVersion < pluginabi.SchemaVersionMultiProviderModels &&
			!executorScopeAllowsStaticModels(record.plugin.Capabilities) {
			continue
		}

		var resp pluginapi.ModelRegistrationResponse
		outcome := pluginapi.ModelDiscoveryComplete
		var errRegisterModels error
		if modelProvider != nil {
			modelResp, errStaticModels := h.callModelProviderStaticModels(ctx, record, modelProvider)
			if errStaticModels != nil {
				errRegisterModels = errStaticModels
			} else {
				var errOutcome error
				outcome, errOutcome = normalizePluginModelDiscoveryOutcome(modelResp.Outcome)
				if errOutcome != nil {
					errRegisterModels = errOutcome
				} else {
					resp = pluginapi.ModelRegistrationResponse{
						Provider:      modelResp.Provider,
						Models:        modelResp.Models,
						Registrations: modelResp.Registrations,
					}
				}
			}
		} else {
			resp, errRegisterModels = h.callModelRegistrar(ctx, record, registrar)
		}
		if errRegisterModels != nil {
			log.Warnf("pluginhost: model registrar %s failed: %v", record.id, errRegisterModels)
			preserveRegistration(record)
			continue
		}
		if outcome == pluginapi.ModelDiscoveryInconclusive {
			preserveRegistration(record)
			continue
		}
		if outcome == pluginapi.ModelDiscoveryPartial && preserveRegistration(record) {
			continue
		}

		multi := record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiProviderModels &&
			len(resp.Registrations) > 0
		sets := resp.Registrations
		if !multi {
			sets = []pluginapi.ProviderModels{{Provider: resp.Provider, Models: resp.Models}}
		}
		seen := make(map[string]bool, len(sets))
		for _, set := range sets {
			provider := normalizeProviderID(set.Provider)
			if provider == "" || seen[provider] {
				log.Warnf("pluginhost: model registrar %s returned a missing or repeated provider", record.id)
				if !multi {
					preserveRegistration(record)
				}
				continue
			}
			seen[provider] = true
			models := make([]*registry.ModelInfo, 0, len(set.Models))
			for _, item := range set.Models {
				if item.ID = strings.TrimSpace(item.ID); item.ID != "" {
					models = append(models, pluginModelInfoToRegistryModelInfo(item))
				}
			}
			if len(models) == 0 {
				if !multi && (len(set.Models) != 0 || outcome != pluginapi.ModelDiscoveryComplete) {
					preserveRegistration(record)
				}
				continue
			}
			appendRegistration(record, provider, models, outcome, multi)
		}
	}
	h.commitModelClients(
		token,
		modelRegistry,
		registrations,
		nextClients,
		nextProviders,
		nextModelRegistrations,
	)
}

func (h *Host) HasOAuthModelProvider(provider string) bool {
	if h == nil {
		return false
	}
	provider = normalizeProviderID(provider)
	if provider == "" {
		return false
	}
	for _, record := range h.activeRecords() {
		if h.authModelProviderMatches(record, provider) {
			return true
		}
	}
	return false
}

func (h *Host) authModelProviderMatches(record capabilityRecord, provider string) bool {
	caps := record.plugin.Capabilities
	if caps.ModelProvider == nil || h.isPluginFused(record.id) || !executorScopeAllowsOAuthModels(caps) {
		return false
	}
	authProviders := recordAuthProviders(record)
	if len(authProviders) != 0 {
		return slices.ContainsFunc(
			authProviders, func(authProvider pluginapi.AuthProvider) bool {
				return slices.Contains(h.credentialProviderIDs(record, authProvider), provider)
			},
		)
	}
	registration := h.modelRegistration(record.id)
	if slices.ContainsFunc(
		registration.additional, func(additional pluginModelRegistration) bool {
			return additional.provider == provider
		},
	) {
		return true
	}
	candidate := normalizeProviderID(h.modelProvider(record.id))
	if candidate == "" && caps.Executor != nil {
		identifier, ok := h.executorProvider(record, caps.Executor)
		return ok && normalizeProviderID(identifier) == provider
	}
	return candidate == provider
}

func (h *Host) ModelsForAuth(ctx context.Context, auth *coreauth.Auth) AuthModelResult {
	if h == nil || auth == nil {
		return AuthModelResult{}
	}
	providerKey := normalizeProviderID(auth.Provider)
	if providerKey == "" {
		return AuthModelResult{}
	}
	snapshot := h.Snapshot()
	for _, record := range h.activeRecordsFromSnapshot(snapshot) {
		if !h.authModelProviderMatches(record, providerKey) {
			continue
		}
		modelProvider := record.plugin.Capabilities.ModelProvider
		operationToken, okToken := h.capturePluginOperationToken(record, h.currentApplyGeneration())
		if !okToken {
			continue
		}
		resp, errModels := h.callModelsForAuth(ctx, record, modelProvider, auth)
		if errModels != nil {
			log.Warnf("pluginhost: models for auth %s failed: %v", auth.ID, errModels)
			return AuthModelResult{
				Snapshot:       snapshot,
				operationToken: operationToken,
				Handled:        true,
				Err:            errModels,
			}
		}
		respProvider := normalizeProviderID(resp.Provider)
		if respProvider != "" && respProvider != providerKey {
			return AuthModelResult{
				Snapshot:       snapshot,
				operationToken: operationToken,
				Handled:        true,
				Err: fmt.Errorf(
					"model provider %s returned provider %q for %q",
					record.id,
					resp.Provider,
					auth.Provider,
				),
			}
		}
		if respProvider == "" {
			respProvider = providerKey
		}
		outcome, errOutcome := normalizePluginModelDiscoveryOutcome(resp.Outcome)
		if errOutcome != nil {
			return AuthModelResult{
				Snapshot:       snapshot,
				operationToken: operationToken,
				Handled:        true,
				Err:            errOutcome,
			}
		}
		if errAuthUpdate := validateModelAuthUpdate(resp.AuthUpdate, auth); errAuthUpdate != nil {
			return AuthModelResult{
				Snapshot:       snapshot,
				operationToken: operationToken,
				Handled:        true,
				Err:            errAuthUpdate,
			}
		}
		models := make([]*registry.ModelInfo, 0, len(resp.Models))
		for _, item := range resp.Models {
			model := pluginModelInfoToRegistryModelInfo(item)
			if model != nil {
				model.ID = strings.TrimSpace(model.ID)
			}
			if model != nil && model.ID != "" {
				models = append(models, model)
			}
		}
		path := ""
		if auth.Attributes != nil {
			path = auth.Attributes["path"]
		}
		var updated *coreauth.Auth
		if authModelUpdateHasValue(resp.AuthUpdate) {
			providerUpdate := h.authDataToCoreAuth(
				authDataWithDefaults(resp.AuthUpdate, auth),
				path,
				auth.FileName,
			)
			if providerUpdate == nil {
				return AuthModelResult{
					Snapshot:       snapshot,
					operationToken: operationToken,
					Handled:        true,
					Err:            fmt.Errorf("model provider %s returned invalid auth update", record.id),
				}
			}
			updated = auth.Clone()
			updated.Storage = providerUpdate.Storage
			updated.Metadata = providerUpdate.Metadata
			updated.NextRefreshAfter = providerUpdate.NextRefreshAfter
		}
		return AuthModelResult{
			Provider:       respProvider,
			Models:         models,
			Outcome:        outcome,
			Auth:           updated,
			Snapshot:       snapshot,
			operationToken: operationToken,
			Handled:        true,
		}
	}
	return AuthModelResult{Snapshot: snapshot}
}

func (h *Host) AuthModelResultCurrent(result AuthModelResult) bool {
	if h == nil || result.Snapshot == nil || h.Snapshot() != result.Snapshot {
		return false
	}
	if !result.Handled {
		return true
	}
	return result.operationToken.pluginID != "" && h.pluginOperationTokenCurrent(result.operationToken)
}

// PublishAuthModelsIfCurrent 将模型发布与插件失效按同一锁顺序串行执行
func (h *Host) PublishAuthModelsIfCurrent(result AuthModelResult, publish func() bool) bool {
	if h == nil || publish == nil {
		return false
	}
	h.publicationMu.Lock()
	defer h.publicationMu.Unlock()
	if !h.AuthModelResultCurrent(result) {
		return false
	}
	return publish()
}

func authModelUpdateHasValue(data pluginapi.AuthData) bool {
	return len(data.StorageJSON) > 0 || len(data.Metadata) > 0 || !data.NextRefreshAfter.IsZero()
}

func validateModelAuthUpdate(data pluginapi.AuthData, auth *coreauth.Auth) error {
	if auth == nil {
		return fmt.Errorf("model auth update has no source auth")
	}
	if provider := normalizeProviderID(data.Provider); provider != "" &&
		provider != normalizeProviderID(auth.Provider) {
		return fmt.Errorf("model auth update changed auth provider from %q to %q", auth.Provider, data.Provider)
	}
	if id := strings.TrimSpace(data.ID); id != "" && id != strings.TrimSpace(auth.ID) {
		return fmt.Errorf("model auth update changed auth id from %q to %q", auth.ID, data.ID)
	}
	return nil
}

func authDataWithDefaults(data pluginapi.AuthData, auth *coreauth.Auth) pluginapi.AuthData {
	if auth == nil {
		data.Metadata = cloneInterceptorMetadata(data.Metadata)
		data.Attributes = cloneStringMap(data.Attributes)
		data.StorageJSON = bytes.Clone(data.StorageJSON)
		return data
	}
	data.Provider = auth.Provider
	data.ID = auth.ID
	data.FileName = auth.FileName
	data.Label = auth.Label
	data.Prefix = auth.Prefix
	data.ProxyURL = auth.ProxyURL
	data.Disabled = auth.Disabled
	data.Attributes = cloneStringMap(auth.Attributes)

	metadata := cloneInterceptorMetadata(auth.Metadata)
	if metadata == nil && len(data.Metadata) > 0 {
		metadata = make(map[string]any, len(data.Metadata))
	}
	maps.Copy(metadata, cloneInterceptorMetadata(data.Metadata))
	data.Metadata = metadata
	if len(data.StorageJSON) == 0 {
		data.StorageJSON = storageJSONFromAuth(auth)
	} else {
		data.StorageJSON = bytes.Clone(data.StorageJSON)
	}
	if data.NextRefreshAfter.IsZero() {
		data.NextRefreshAfter = auth.NextRefreshAfter
	}
	return data
}

type modelClientRegistration struct {
	pluginID string
	clientID string
	provider string
	models   []*registry.ModelInfo
}

func (h *Host) callModelRegistrar(
	ctx context.Context,
	record capabilityRecord,
	registrar pluginapi.ModelRegistrar,
) (resp pluginapi.ModelRegistrationResponse, err error) {
	if h == nil || registrar == nil || h.isPluginFused(record.id) {
		return pluginapi.ModelRegistrationResponse{}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "ModelRegistrar.RegisterModels", recovered)
			resp = pluginapi.ModelRegistrationResponse{}
			err = fmt.Errorf("model registrar panic: %v", recovered)
		}
	}()
	return registrar.RegisterModels(
		ctx, pluginapi.ModelRegistrationRequest{
			Plugin:              record.meta,
			MultiProviderModels: record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiProviderModels,
		},
	)
}

func (h *Host) callModelProviderStaticModels(
	ctx context.Context,
	record capabilityRecord,
	provider pluginapi.ModelProvider,
) (resp pluginapi.ModelResponse, err error) {
	if h == nil || provider == nil || h.isPluginFused(record.id) {
		return pluginapi.ModelResponse{}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "ModelProvider.StaticModels", recovered)
			resp = pluginapi.ModelResponse{}
			err = fmt.Errorf("model provider panic: %v", recovered)
		}
	}()
	return provider.StaticModels(
		ctx, pluginapi.StaticModelRequest{
			Plugin:              record.meta,
			Host:                h.hostConfigSummary(),
			MultiProviderModels: record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiProviderModels,
		},
	)
}

func (h *Host) callModelsForAuth(
	ctx context.Context,
	record capabilityRecord,
	provider pluginapi.ModelProvider,
	auth *coreauth.Auth,
) (resp pluginapi.ModelResponse, err error) {
	if h == nil || provider == nil || auth == nil || h.isPluginFused(record.id) {
		return pluginapi.ModelResponse{}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "ModelProvider.ModelsForAuth", recovered)
			resp = pluginapi.ModelResponse{}
			err = fmt.Errorf("model provider per-auth models panic: %v", recovered)
		}
	}()
	return provider.ModelsForAuth(
		withPluginAuthModels(ctx, auth), pluginapi.AuthModelRequest{
			Plugin:       record.meta,
			AuthID:       auth.ID,
			AuthProvider: auth.Provider,
			StorageJSON:  storageJSONFromAuth(auth),
			Metadata:     cloneInterceptorMetadata(auth.Metadata),
			Attributes:   cloneStringMap(auth.Attributes),
			Host:         h.hostConfigSummary(),
			HTTPClient:   h.newHTTPClient(auth),
		},
	)
}

func (h *Host) callRequestInterceptor(
	ctx context.Context,
	pluginID, method string,
	call func(context.Context, pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error),
	req pluginapi.RequestInterceptRequest,
) (out pluginapi.RequestInterceptResponse, ok bool) {
	if h == nil || call == nil || h.isPluginFused(pluginID) {
		return pluginapi.RequestInterceptResponse{}, false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(pluginID, method, recovered)
			out = pluginapi.RequestInterceptResponse{}
			ok = false
		}
	}()
	resp, errIntercept := call(ctx, req)
	if errIntercept != nil {
		log.Warnf("pluginhost: request interceptor %s failed: %v", pluginID, errIntercept)
		return pluginapi.RequestInterceptResponse{}, false
	}
	return resp, true
}

func (h *Host) callResponseInterceptor(
	ctx context.Context,
	pluginID string,
	interceptor pluginapi.ResponseInterceptor,
	req pluginapi.ResponseInterceptRequest,
) (out pluginapi.ResponseInterceptResponse, ok bool) {
	if h == nil || interceptor == nil || h.isPluginFused(pluginID) {
		return pluginapi.ResponseInterceptResponse{}, false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(pluginID, "ResponseInterceptor.InterceptResponse", recovered)
			out = pluginapi.ResponseInterceptResponse{}
			ok = false
		}
	}()
	resp, errIntercept := interceptor.InterceptResponse(ctx, req)
	if errIntercept != nil {
		log.Warnf("pluginhost: response interceptor %s failed: %v", pluginID, errIntercept)
		return pluginapi.ResponseInterceptResponse{}, false
	}
	return resp, true
}

func (h *Host) callStreamChunkInterceptor(
	ctx context.Context,
	pluginID string,
	interceptor pluginapi.StreamChunkInterceptor,
	req pluginapi.StreamChunkInterceptRequest,
) (out pluginapi.StreamChunkInterceptResponse, ok bool) {
	if h == nil || interceptor == nil || h.isPluginFused(pluginID) {
		return pluginapi.StreamChunkInterceptResponse{}, false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(pluginID, "StreamChunkInterceptor.InterceptStreamChunk", recovered)
			out = pluginapi.StreamChunkInterceptResponse{}
			ok = false
		}
	}()
	resp, errIntercept := interceptor.InterceptStreamChunk(ctx, req)
	if errIntercept != nil {
		log.Warnf("pluginhost: stream chunk interceptor %s failed: %v", pluginID, errIntercept)
		return pluginapi.StreamChunkInterceptResponse{}, false
	}
	return resp, true
}

func (h *Host) InterceptRequestBeforeAuth(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
) pluginapi.RequestInterceptResponse {
	return h.InterceptRequestBeforeAuthExcept(ctx, req, "")
}

func (h *Host) InterceptRequestBeforeAuthExcept(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
	skipPluginID string,
) pluginapi.RequestInterceptResponse {
	return h.interceptRequest(
		ctx, req, "RequestInterceptor.InterceptRequestBeforeAuth", func(
			interceptor pluginapi.RequestInterceptor,
			ctx context.Context,
			req pluginapi.RequestInterceptRequest,
		) (pluginapi.RequestInterceptResponse, error) {
			return interceptor.InterceptRequestBeforeAuth(ctx, req)
		}, skipPluginID,
	)
}

func (h *Host) InterceptRequestAfterAuth(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
) pluginapi.RequestInterceptResponse {
	return h.InterceptRequestAfterAuthExcept(ctx, req, "")
}

func (h *Host) InterceptRequestAfterAuthExcept(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
	skipPluginID string,
) pluginapi.RequestInterceptResponse {
	return h.interceptRequest(
		ctx, req, "RequestInterceptor.InterceptRequestAfterAuth", func(
			interceptor pluginapi.RequestInterceptor,
			ctx context.Context,
			req pluginapi.RequestInterceptRequest,
		) (pluginapi.RequestInterceptResponse, error) {
			return interceptor.InterceptRequestAfterAuth(ctx, req)
		}, skipPluginID,
	)
}

func (h *Host) interceptRequest(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
	method string,
	invoke func(
		pluginapi.RequestInterceptor,
		context.Context,
		pluginapi.RequestInterceptRequest,
	) (pluginapi.RequestInterceptResponse, error),
	skipPluginID string,
) pluginapi.RequestInterceptResponse {
	current := pluginapi.RequestInterceptResponse{
		Headers: cloneHeader(req.Headers),
	}
	currentBody := req.Body
	before := method == "RequestInterceptor.InterceptRequestBeforeAuth"
	callerScope := strings.TrimSpace(req.CallerScope)
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, pluginCallerScopeKey{}, callerScope)
	skipPluginID = strings.TrimSpace(skipPluginID)
	for _, record := range h.activeRecords() {
		interceptor := record.plugin.Capabilities.RequestInterceptor
		if h.isPluginFused(record.id) || interceptor == nil || record.id == skipPluginID {
			continue
		}
		nextReq := req
		nextReq.Headers = cloneHeader(current.Headers)
		caps := record.plugin.Capabilities
		omitBody := record.plugin.SchemaVersion >= pluginabi.SchemaVersionRequestInterceptorOmitBody &&
			((before && caps.RequestInterceptorOmitBodyBefore) || (!before && caps.RequestInterceptorOmitBodyAfter))
		if omitBody {
			nextReq.Body = nil
		} else {
			if len(currentBody) > maxPluginRequestBodyBytes {
				return pluginBodyTooLargeResponse()
			}
			nextReq.Body = bytes.Clone(currentBody)
		}
		nextReq.CallerScope = callerScope
		nextReq.Metadata = cloneInterceptorMetadata(req.Metadata)
		delete(nextReq.Metadata, pluginapi.CallerScopeMetadataKey)
		if callerScope != "" {
			if nextReq.Metadata == nil {
				nextReq.Metadata = make(map[string]any, 1)
			}
			nextReq.Metadata[pluginapi.CallerScopeMetadataKey] = callerScope
		}
		if current.Path != "" {
			if nextReq.Metadata == nil {
				nextReq.Metadata = make(map[string]any, 1)
			}
			nextReq.Metadata[coreexecutor.RequestPathMetadataKey] = current.Path
		}
		if resp, ok := h.callRequestInterceptor(
			ctx, record.id, method, func(
				callCtx context.Context,
				callReq pluginapi.RequestInterceptRequest,
			) (pluginapi.RequestInterceptResponse, error) {
				return invoke(interceptor, callCtx, callReq)
			}, nextReq,
		); ok {
			current.Headers = mergeHeaders(current.Headers, resp.Headers, resp.ClearHeaders)
			if len(resp.Body) > 0 {
				if len(resp.Body) > maxPluginRequestBodyBytes {
					return pluginBodyTooLargeResponse()
				}
				currentBody = bytes.Clone(resp.Body)
				current.Body = currentBody
			}
			if path := strings.TrimSpace(resp.Path); path != "" {
				current.Path = path
			}
			if resp.Terminate {
				current.Terminate = true
				if !before && strings.EqualFold(strings.TrimSpace(resp.TerminateScope), "credential") {
					current.TerminateScope = "credential"
				}
				current.StatusCode = resp.StatusCode
				current.ResponseHeaders = cloneHeader(resp.ResponseHeaders)
				current.ResponseBody = bytes.Clone(resp.ResponseBody)
				break
			}
		}
	}
	return current
}

// CompleteRequest schedules terminal notifications without blocking response delivery.
func (h *Host) CompleteRequest(ctx context.Context, completion pluginapi.RequestCompletion) {
	h.CompleteRequestExcept(ctx, completion, "")
}

// CompleteRequestExcept notifies lifecycle plugins except the plugin that initiated a nested host execution.
func (h *Host) CompleteRequestExcept(
	ctx context.Context,
	completion pluginapi.RequestCompletion,
	skipPluginID string,
) {
	if h == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	} else {
		ctx = context.WithoutCancel(ctx)
	}
	skipPluginID = strings.TrimSpace(skipPluginID)
	for _, record := range h.activeRecords() {
		plugin := record.plugin.Capabilities.RequestLifecyclePlugin
		if h.isPluginFused(record.id) || plugin == nil || record.id == skipPluginID ||
			!h.recordCurrent(record) {
			continue
		}
		next := completion
		next.Metadata = cloneInterceptorMetadata(completion.Metadata)
		go func(
			record capabilityRecord,
			plugin pluginapi.RequestLifecyclePlugin,
			completion pluginapi.RequestCompletion,
		) {
			defer func() {
				if recovered := recover(); recovered != nil {
					h.fusePlugin(record.id, "RequestLifecyclePlugin.HandleRequestComplete", recovered)
				}
			}()
			if errComplete := plugin.HandleRequestComplete(ctx, completion); errComplete != nil {
				log.Warnf("pluginhost: request lifecycle plugin %s failed: %v", record.id, errComplete)
			}
		}(record, plugin, next)
	}
}

func (h *Host) InterceptResponse(
	ctx context.Context,
	req pluginapi.ResponseInterceptRequest,
) pluginapi.ResponseInterceptResponse {
	return h.InterceptResponseExcept(ctx, req, "")
}

func (h *Host) InterceptResponseExcept(
	ctx context.Context,
	req pluginapi.ResponseInterceptRequest,
	skipPluginID string,
) pluginapi.ResponseInterceptResponse {
	current := pluginapi.ResponseInterceptResponse{
		Headers: cloneHeader(req.ResponseHeaders),
		Body:    bytes.Clone(req.Body),
	}
	skipPluginID = strings.TrimSpace(skipPluginID)
	for _, record := range h.activeRecords() {
		interceptor := record.plugin.Capabilities.ResponseInterceptor
		if h.isPluginFused(record.id) || interceptor == nil || record.id == skipPluginID {
			continue
		}
		nextReq := req
		nextReq.RequestHeaders = cloneHeader(req.RequestHeaders)
		nextReq.ResponseHeaders = cloneHeader(current.Headers)
		if record.plugin.SchemaVersion >= pluginabi.SchemaVersionResponseInterceptorOmitRequestBodies &&
			omitResponseRequestBodies(record.plugin.Capabilities) {
			nextReq.OriginalRequest, nextReq.RequestBody = nil, nil
		} else {
			nextReq.OriginalRequest = bytes.Clone(req.OriginalRequest)
			nextReq.RequestBody = bytes.Clone(req.RequestBody)
		}
		nextReq.Body = bytes.Clone(current.Body)
		nextReq.Metadata = cloneInterceptorMetadata(req.Metadata)
		if resp, ok := h.callResponseInterceptor(ctx, record.id, interceptor, nextReq); ok {
			current.Headers = mergeHeaders(current.Headers, resp.Headers, resp.ClearHeaders)
			if len(resp.Body) > 0 {
				current.Body = bytes.Clone(resp.Body)
			}
		}
	}
	return current
}

func (h *Host) InterceptStreamChunk(
	ctx context.Context,
	req pluginapi.StreamChunkInterceptRequest,
) pluginapi.StreamChunkInterceptResponse {
	return h.InterceptStreamChunkExcept(ctx, req, "")
}

func (h *Host) InterceptStreamChunkExcept(
	ctx context.Context,
	req pluginapi.StreamChunkInterceptRequest,
	skipPluginID string,
) pluginapi.StreamChunkInterceptResponse {
	current := pluginapi.StreamChunkInterceptResponse{
		Headers: cloneHeader(req.ResponseHeaders),
		Body:    bytes.Clone(req.Body),
	}
	skipPluginID = strings.TrimSpace(skipPluginID)
	for _, record := range h.activeRecords() {
		interceptor := record.plugin.Capabilities.StreamChunkInterceptor
		if h.isPluginFused(record.id) || interceptor == nil || current.DropChunk || record.id == skipPluginID {
			continue
		}
		nextReq := req
		nextReq.RequestHeaders = cloneHeader(req.RequestHeaders)
		nextReq.ResponseHeaders = cloneHeader(current.Headers)
		schemaVersion := normalizedPluginSchemaVersion(record.plugin.SchemaVersion)
		includeBodies := schemaVersion < pluginabi.SchemaVersionStreamChunkOmitRequestBody
		if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
			includeBodies = schemaVersion < pluginabi.SchemaVersionStreamChunkHeaderInitOmitRequestBodies ||
				!omitStreamHeaderRequestBodies(record.plugin.Capabilities)
		} else if includeBodies && handlers.StreamChunkPayloadRequestBodiesUnavailable(ctx) {
			// A legacy plugin loaded after header initialization needs the next stream's body snapshot.
			continue
		}
		if includeBodies {
			nextReq.OriginalRequest = bytes.Clone(req.OriginalRequest)
			nextReq.RequestBody = bytes.Clone(req.RequestBody)
		} else {
			nextReq.OriginalRequest = nil
			nextReq.RequestBody = nil
		}
		nextReq.Body = bytes.Clone(current.Body)
		if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex ||
			schemaVersion < pluginabi.SchemaVersionStreamChunkOmitHistory {
			nextReq.HistoryChunks = cloneByteSlices(req.HistoryChunks)
		} else {
			nextReq.HistoryChunks = nil
		}
		nextReq.Metadata = cloneInterceptorMetadata(req.Metadata)
		if resp, ok := h.callStreamChunkInterceptor(ctx, record.id, interceptor, nextReq); ok {
			current.Headers = mergeHeaders(current.Headers, resp.Headers, resp.ClearHeaders)
			if len(resp.Body) > 0 {
				current.Body = bytes.Clone(resp.Body)
			}
			if resp.DropChunk {
				current.DropChunk = true
			}
		}
	}
	return current
}

// IsolatesInterceptorRequestBodies 表示宿主在每个插件回调前按其协议版本独立复制或省略请求正文
func (*Host) IsolatesInterceptorRequestBodies() bool { return true }

func (h *Host) HasResponseInterceptorsExcept(skip string) bool {
	skip = strings.TrimSpace(skip)
	for _, record := range h.activeRecords() {
		if record.id != skip && record.plugin.Capabilities.ResponseInterceptor != nil && !h.isPluginFused(record.id) {
			return true
		}
	}
	return false
}

func (h *Host) HasStreamInterceptors() bool {
	return h.HasStreamInterceptorsExcept("")
}

func (h *Host) HasStreamInterceptorsExcept(skip string) bool {
	skip = strings.TrimSpace(skip)
	for _, record := range h.activeRecords() {
		if record.id != skip && record.plugin.Capabilities.StreamChunkInterceptor != nil &&
			!h.isPluginFused(record.id) {
			return true
		}
	}
	return false
}

// StreamChunkPayloadIncludesRequestBody reports whether any active legacy interceptor
// still requires request bodies on every payload chunk.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (h *Host) StreamChunkPayloadIncludesRequestBody() bool {
	return h.StreamChunkPayloadIncludesRequestBodyExcept("")
}

func (h *Host) StreamChunkPayloadIncludesRequestBodyExcept(skip string) bool {
	return h.streamChunkPayloadRequiresSchemaBefore(pluginabi.SchemaVersionStreamChunkOmitRequestBody, skip)
}

// StreamChunkPayloadIncludesHistory reports whether any active legacy interceptor
// still requires history on every payload chunk.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (h *Host) StreamChunkPayloadIncludesHistory() bool {
	return h.streamChunkPayloadRequiresSchemaBefore(pluginabi.SchemaVersionStreamChunkOmitHistory, "")
}

func (h *Host) streamChunkPayloadRequiresSchemaBefore(schemaVersion uint32, skip string) bool {
	skip = strings.TrimSpace(skip)
	for _, record := range h.activeRecords() {
		if record.id == skip || record.plugin.Capabilities.StreamChunkInterceptor == nil || h.isPluginFused(record.id) {
			continue
		}
		if normalizedPluginSchemaVersion(record.plugin.SchemaVersion) < schemaVersion {
			return true
		}
	}
	return false
}

func (h *Host) HasRequestInterceptors() bool {
	if h == nil {
		return false
	}
	for _, record := range h.activeRecords() {
		if h.isPluginFused(record.id) {
			continue
		}
		if record.plugin.Capabilities.RequestInterceptor != nil {
			return true
		}
	}
	return false
}

func (h *Host) commitModelClients(
	token pluginPublicationToken,
	modelRegistry modelRegistry,
	registrations []modelClientRegistration,
	nextClients map[string]struct{},
	nextProviders map[string]string,
	nextModelRegistrations map[string]pluginModelRegistration,
) {
	if h == nil || modelRegistry == nil {
		return
	}

	nextOwners := make(map[string]string, len(registrations))
	for _, registration := range registrations {
		if registration.clientID != "" && registration.pluginID != "" {
			nextOwners[registration.clientID] = registration.pluginID
		}
	}
	staleClients := make([]string, 0)
	h.publicationMu.Lock()
	defer h.publicationMu.Unlock()
	h.mu.Lock()
	if !h.publicationTokenCurrentLocked(token) {
		h.mu.Unlock()
		return
	}
	for clientID := range h.modelClientIDs {
		if _, okClient := nextClients[clientID]; !okClient {
			staleClients = append(staleClients, clientID)
		}
	}
	h.modelClientIDs = nextClients
	h.modelClientOwners = nextOwners
	h.modelRegistry = modelRegistry
	h.modelProviders = nextProviders
	h.modelRegistrations = nextModelRegistrations
	h.mu.Unlock()

	for _, registration := range registrations {
		modelRegistry.RegisterClient(registration.clientID, registration.provider, registration.models)
	}
	for _, clientID := range staleClients {
		modelRegistry.UnregisterClient(clientID)
	}
}

type executorManager interface {
	Executor(provider string) (coreauth.ProviderExecutor, bool)
	RegisterExecutor(coreauth.ProviderExecutor)
	RegisterExecutorIfAbsent(coreauth.ProviderExecutor) bool
	ReplaceExecutorIfSame(coreauth.ProviderExecutor, coreauth.ProviderExecutor) bool
	UnregisterExecutor(provider string)
	UnregisterExecutorIfSame(provider string, expected coreauth.ProviderExecutor) bool
}

type executorRegistration struct {
	provider string
	adapter  *executorAdapter
}

func (h *Host) RegisterExecutors(manager executorManager, modelRegistry modelProviderRegistry) {
	if h == nil || manager == nil {
		return
	}

	token := h.capturePublicationToken()
	records := h.activeRecordsFromSnapshot(token.snapshot)
	registrations := h.snapshotModelRegistrations()
	selectedModels := make(map[string][]*registry.ModelInfo)
	providerModels := make(map[string][]*registry.ModelInfo)
	claimedModels := make(map[string]struct{})
	claimedProviders := make(map[string]string)
	for _, registration := range registrations {
		if !registration.hasExecutor {
			appendModelsForProvider(providerModels, registration.provider, registration.models)
		}
	}
	for _, record := range records {
		executor := record.plugin.Capabilities.Executor
		if executor == nil || h.isPluginFused(record.id) {
			continue
		}
		provider, okProvider := h.executorProvider(record, executor)
		if !okProvider {
			continue
		}
		registration := h.modelRegistration(record.id)
		if !pluginAllowsStaticPublication(record) {
			appendModelsForProvider(providerModels, provider, registration.models)
			continue
		}
		if h.providerHasNativeExecutor(manager, provider) {
			appendModelsForProvider(providerModels, provider, registration.models)
			continue
		}
		if len(registration.models) == 0 {
			continue
		}
		if owner := claimedProviders[provider]; owner != "" && owner != record.id {
			continue
		}
		for _, model := range registration.models {
			modelID := strings.TrimSpace(model.ID)
			if modelID == "" {
				continue
			}
			if _, claimed := claimedModels[modelID]; claimed {
				continue
			}
			if h.modelHasNativeExecutor(manager, modelRegistry, modelID) {
				continue
			}
			claimedModels[modelID] = struct{}{}
			claimedProviders[provider] = record.id
			selectedModels[record.id] = append(selectedModels[record.id], model)
		}
	}

	seenProviders := make(map[string]struct{})
	executorRegistrations := make([]executorRegistration, 0)
	modelClientRegistrations := make([]modelClientRegistration, 0)
	for _, record := range records {
		executor := record.plugin.Capabilities.Executor
		if executor == nil || h.isPluginFused(record.id) {
			continue
		}

		provider, okProvider := h.executorProvider(record, executor)
		if !okProvider {
			continue
		}
		registration := h.modelRegistration(record.id)
		if pluginAllowsStaticPublication(record) && len(registration.models) > 0 &&
			len(selectedModels[record.id]) == 0 {
			continue
		}
		if _, seenProvider := seenProviders[provider]; seenProvider {
			continue
		}
		seenProviders[provider] = struct{}{}
		if h.providerHasNativeExecutor(manager, provider) {
			continue
		}

		executorRegistration := newExecutorAdapterRegistration(h, record, provider, executor)
		if existing, okExecutor := manager.Executor(provider); okExecutor {
			if adapter, okAdapter := existing.(*executorAdapter); okAdapter &&
				executorAdaptersEquivalent(adapter, executorRegistration.adapter) {
				executorRegistration.adapter = adapter
			}
		}
		executorRegistrations = append(executorRegistrations, executorRegistration)
		appendModelsForProvider(providerModels, provider, selectedModels[record.id])
		if len(selectedModels[record.id]) > 0 {
			clientID := pluginExecutorModelClientID(record.id, provider)
			modelClientRegistrations = append(
				modelClientRegistrations, modelClientRegistration{
					pluginID: record.id,
					clientID: clientID,
					provider: provider,
					models:   selectedModels[record.id],
				},
			)
		}
	}
	h.commitExecutorState(
		token, manager, modelRegistry, providerModels, executorRegistrations, modelClientRegistrations,
	)
}

func pluginAllowsStaticPublication(record capabilityRecord) bool {
	caps := record.plugin.Capabilities
	if record.plugin.SchemaVersion >= pluginabi.SchemaVersionMultiProviderModels &&
		len(recordAuthProviders(record)) != 0 {
		return caps.ExecutorModelScope == pluginapi.ExecutorModelScopeStatic
	}
	return executorScopeAllowsStaticModels(caps)
}

func pluginExecutorModelClientID(pluginID, provider string) string {
	return "plugin:" + pluginID + ":" + provider + ":executor"
}

func (h *Host) commitExecutorState(
	token pluginPublicationToken,
	manager executorManager,
	modelRegistry modelProviderRegistry,
	providerModels map[string][]*registry.ModelInfo,
	registrations []executorRegistration,
	modelClientRegistrations []modelClientRegistration,
) {
	if h == nil || manager == nil {
		return
	}

	h.publicationMu.Lock()
	defer h.publicationMu.Unlock()
	h.mu.Lock()
	if !h.publicationTokenCurrentLocked(token) {
		h.mu.Unlock()
		return
	}

	previousProviders := maps.Clone(h.executorProviders)
	h.mu.Unlock()

	nextProviders := make(map[string]struct{}, len(registrations))
	nextProviderOwners := make(map[string]string, len(registrations))
	for _, registration := range registrations {
		if registration.adapter == nil || registration.provider == "" {
			continue
		}
		existing, okExecutor := manager.Executor(registration.provider)
		registered := false
		if !okExecutor || existing == nil {
			registered = manager.RegisterExecutorIfAbsent(registration.adapter)
		} else if existing == registration.adapter {
			registered = true
		} else if h.ownsExecutor(existing) {
			registered = manager.ReplaceExecutorIfSame(existing, registration.adapter)
		}
		if !registered {
			continue
		}
		nextProviders[registration.provider] = struct{}{}
		nextProviderOwners[registration.provider] = registration.adapter.pluginID
	}
	for provider := range previousProviders {
		if _, retained := nextProviders[provider]; retained {
			continue
		}
		existing, okExecutor := manager.Executor(provider)
		if !okExecutor || !h.ownsExecutor(existing) {
			continue
		}
		manager.UnregisterExecutorIfSame(provider, existing)
	}
	h.mu.Lock()

	h.providerModels = make(map[string][]*registryModelInfo, len(providerModels))
	for provider, models := range providerModels {
		h.providerModels[provider] = cloneRegistryModels(models)
	}

	h.executorProviders = nextProviders
	h.executorProviderOwners = nextProviderOwners
	h.executorManager = manager

	nextModelClients := make(map[string]struct{}, len(modelClientRegistrations))
	nextModelClientOwners := make(map[string]string, len(modelClientRegistrations))
	publishedModelClients := make([]modelClientRegistration, 0, len(modelClientRegistrations))
	for _, registration := range modelClientRegistrations {
		owner := nextProviderOwners[registration.provider]
		if owner == "" || owner != registration.pluginID || registration.clientID == "" {
			continue
		}
		nextModelClients[registration.clientID] = struct{}{}
		nextModelClientOwners[registration.clientID] = registration.pluginID
		publishedModelClients = append(publishedModelClients, registration)
	}
	staleModelClients := make([]string, 0)
	for clientID := range h.executorModelClientIDs {
		if _, okClient := nextModelClients[clientID]; !okClient {
			staleModelClients = append(staleModelClients, clientID)
		}
	}
	h.executorModelClientIDs = nextModelClients
	h.executorModelClientOwners = nextModelClientOwners
	h.executorModelRegistry = modelRegistry
	h.mu.Unlock()

	if modelRegistry == nil {
		return
	}
	for _, registration := range publishedModelClients {
		modelRegistry.RegisterClient(registration.clientID, registration.provider, registration.models)
	}
	for _, clientID := range staleModelClients {
		modelRegistry.UnregisterClient(clientID)
	}
}

func newExecutorAdapterRegistration(
	h *Host,
	record capabilityRecord,
	provider string,
	executor pluginapi.ProviderExecutor,
) executorRegistration {
	return executorRegistration{
		provider: provider,
		adapter: &executorAdapter{
			host:          h,
			pluginID:      record.id,
			provider:      provider,
			executor:      executor,
			inputFormats:  normalizeExecutorFormats(record.plugin.Capabilities.ExecutorInputFormats),
			outputFormats: normalizeExecutorFormats(record.plugin.Capabilities.ExecutorOutputFormats),
			schemaVersion: record.plugin.SchemaVersion,
		},
	}
}

func executorAdaptersEquivalent(left, right *executorAdapter) bool {
	if left == nil || right == nil || left.host != right.host || left.pluginID != right.pluginID ||
		left.provider != right.provider || left.schemaVersion != right.schemaVersion || !pluginExecutorIdentityEqual(
		left.executor, right.executor,
	) {
		return false
	}
	return reflect.DeepEqual(left.inputFormats, right.inputFormats) &&
		reflect.DeepEqual(left.outputFormats, right.outputFormats)
}

func pluginExecutorIdentityEqual(left, right pluginapi.ProviderExecutor) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	leftValue := reflect.ValueOf(left)
	rightValue := reflect.ValueOf(right)
	if leftValue.Type() != rightValue.Type() {
		return false
	}
	if leftValue.Type().Comparable() {
		return leftValue.Interface() == rightValue.Interface()
	}
	switch leftValue.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return leftValue.Pointer() == rightValue.Pointer()
	default:
		return false
	}
}

func (h *Host) snapshotModelRegistrations() []pluginModelRegistration {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	registrations := make([]pluginModelRegistration, 0, len(h.modelRegistrations))
	for _, registration := range h.modelRegistrations {
		registration.models = cloneRegistryModels(registration.models)
		registrations = append(registrations, registration)
		for _, extra := range registration.additional {
			extra.models = cloneRegistryModels(extra.models)
			registrations = append(registrations, extra)
		}
	}
	sort.SliceStable(
		registrations, func(i, j int) bool {
			if registrations[i].priority == registrations[j].priority {
				return registrations[i].pluginID < registrations[j].pluginID
			}
			return registrations[i].priority > registrations[j].priority
		},
	)
	return registrations
}

func (h *Host) modelRegistration(pluginID string) pluginModelRegistration {
	if h == nil {
		return pluginModelRegistration{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	registration := h.modelRegistrations[pluginID]
	registration.models = cloneRegistryModels(registration.models)
	registration.additional = slices.Clone(registration.additional)
	for i := range registration.additional {
		registration.additional[i].models = cloneRegistryModels(registration.additional[i].models)
	}
	return registration
}

func (h *Host) executorProvider(record capabilityRecord, executor pluginapi.ProviderExecutor) (string, bool) {
	provider := h.modelProvider(record.id)
	if provider == "" {
		identifier, okIdentifier := h.callExecutorIdentifier(record.id, executor)
		if !okIdentifier {
			return "", false
		}
		provider = identifier
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	return provider, provider != ""
}

func (h *Host) callExecutorIdentifier(
	pluginID string,
	executor pluginapi.ProviderExecutor,
) (provider string, ok bool) {
	if h == nil || executor == nil || h.isPluginFused(pluginID) {
		return "", false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(pluginID, "Executor.Identifier", recovered)
			provider = ""
			ok = false
		}
	}()
	return executor.Identifier(), true
}

func (h *Host) providerHasNativeExecutor(manager executorManager, provider string) bool {
	if h == nil || manager == nil {
		return false
	}
	existing, okExecutor := manager.Executor(provider)
	return okExecutor && existing != nil && !h.ownsExecutor(existing)
}

func (h *Host) modelHasNativeExecutor(
	manager executorManager,
	modelRegistry modelProviderRegistry,
	modelID string,
) bool {
	if h == nil || manager == nil || modelRegistry == nil {
		return false
	}
	for _, provider := range modelRegistry.GetModelProviders(modelID) {
		if h.providerHasNativeExecutor(manager, provider) {
			return true
		}
	}
	return false
}

func appendModelsForProvider(
	out map[string][]*registry.ModelInfo,
	provider string,
	models []*registry.ModelInfo,
) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" || len(models) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(out[provider])+len(models))
	for _, model := range out[provider] {
		if model != nil && strings.TrimSpace(model.ID) != "" {
			seen[strings.TrimSpace(model.ID)] = struct{}{}
		}
	}
	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := strings.TrimSpace(model.ID)
		if modelID == "" {
			continue
		}
		if _, exists := seen[modelID]; exists {
			continue
		}
		seen[modelID] = struct{}{}
		out[provider] = append(out[provider], cloneRegistryModels([]*registry.ModelInfo{model})...)
	}
}

func (h *Host) ModelsForProvider(provider string) []*registry.ModelInfo {
	if h == nil {
		return nil
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return cloneRegistryModels(h.providerModels[provider])
}

func (h *Host) HasExecutorCandidateProvider(provider string) bool {
	if h == nil {
		return false
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return false
	}
	for _, record := range h.activeRecords() {
		executor := record.plugin.Capabilities.Executor
		if executor == nil || h.isPluginFused(record.id) {
			continue
		}
		candidate, okCandidate := h.executorProvider(record, executor)
		if okCandidate && candidate == provider {
			return true
		}
	}
	return false
}

func (h *Host) ownsExecutor(executor coreauth.ProviderExecutor) bool {
	adapter, okAdapter := executor.(*executorAdapter)
	return okAdapter && adapter != nil && adapter.host == h
}

func (h *Host) modelProvider(pluginID string) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.modelProviders[pluginID]
}

func (h *Host) SetAccessManager(manager accessProviderManager) {
	if h == nil {
		return
	}
	h.publicationMu.Lock()
	h.mu.Lock()
	h.accessManager = manager
	h.mu.Unlock()
	if manager != nil {
		manager.SetProviders(sdkaccess.RegisteredProviders())
	}
	h.publicationMu.Unlock()
}

func (h *Host) syncAccessManagerProviders() {
	if h == nil {
		return
	}
	h.mu.Lock()
	manager := h.accessManager
	h.mu.Unlock()
	if manager != nil {
		manager.SetProviders(sdkaccess.RegisteredProviders())
	}
}

func (h *Host) RegisterFrontendAuthProviders() {
	if h == nil {
		return
	}

	type frontendAuthRegistration struct {
		key       string
		pluginID  string
		priority  int
		exclusive bool
		adapter   *accessAdapter
	}

	token := h.capturePublicationToken()
	registrations := make([]frontendAuthRegistration, 0)
	for _, record := range h.activeRecordsFromSnapshot(token.snapshot) {
		provider := record.plugin.Capabilities.FrontendAuthProvider
		if provider == nil || h.isPluginFused(record.id) {
			continue
		}
		adapter := &accessAdapter{
			host:     h,
			pluginID: record.id,
			provider: provider,
			schema:   record.plugin.SchemaVersion,
			omitBody: record.plugin.Capabilities.FrontendAuthProviderOmitBody ||
				record.plugin.Capabilities.FrontendAuthOmitBody,
		}
		key := strings.TrimSpace(adapter.Identifier())
		if key == "" {
			continue
		}
		registrations = append(
			registrations, frontendAuthRegistration{
				key:       key,
				pluginID:  record.id,
				priority:  record.priority,
				exclusive: record.plugin.Capabilities.FrontendAuthProviderExclusive,
				adapter:   adapter,
			},
		)
	}

	h.publicationMu.Lock()
	defer h.publicationMu.Unlock()
	h.mu.Lock()
	if !h.publicationTokenCurrentLocked(token) {
		h.mu.Unlock()
		return
	}
	nextKeys := make(map[string]string, len(registrations))
	exclusiveKey := ""
	exclusiveOwner := ""
	exclusivePriority := 0
	for _, registration := range registrations {
		nextKeys[registration.key] = registration.pluginID
		if registration.exclusive &&
			(exclusiveKey == "" || registration.priority > exclusivePriority ||
				(registration.priority == exclusivePriority && registration.pluginID < exclusiveOwner)) {
			exclusiveKey = registration.key
			exclusiveOwner = registration.pluginID
			exclusivePriority = registration.priority
		}
	}
	staleKeys := make([]string, 0)
	for key := range h.accessProviderKeys {
		if _, okKey := nextKeys[key]; !okKey {
			staleKeys = append(staleKeys, key)
		}
	}
	h.accessProviderKeys = nextKeys
	h.exclusiveAccessProviderKey = exclusiveKey
	h.exclusiveAccessProviderOwner = exclusiveOwner
	h.mu.Unlock()

	for _, registration := range registrations {
		sdkaccess.RegisterProvider(registration.key, registration.adapter)
	}
	for _, key := range staleKeys {
		sdkaccess.UnregisterProvider(key)
	}
	if exclusiveKey != "" {
		sdkaccess.SetExclusiveProvider(exclusiveKey)
	} else {
		sdkaccess.ClearExclusiveProvider()
	}
	h.syncAccessManagerProviders()
}

func (h *Host) clearAccessProvidersForPublication() {
	if h == nil {
		return
	}
	keys := make([]string, 0)
	h.mu.Lock()
	for key := range h.accessProviderKeys {
		keys = append(keys, key)
	}
	h.accessProviderKeys = make(map[string]string)
	h.exclusiveAccessProviderKey = ""
	h.exclusiveAccessProviderOwner = ""
	h.mu.Unlock()
	for _, key := range keys {
		sdkaccess.UnregisterProvider(key)
	}
	sdkaccess.ClearExclusiveProvider()
	h.syncAccessManagerProviders()
}

func (h *Host) unregisterAccessProviders(pluginID string) {
	if h == nil {
		return
	}
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return
	}
	removedKeys := make([]string, 0)
	clearExclusive := false
	h.mu.Lock()
	for key, owner := range h.accessProviderKeys {
		if owner != pluginID {
			continue
		}
		removedKeys = append(removedKeys, key)
		delete(h.accessProviderKeys, key)
	}
	if h.exclusiveAccessProviderOwner == pluginID {
		h.exclusiveAccessProviderKey = ""
		h.exclusiveAccessProviderOwner = ""
		clearExclusive = true
	}
	h.mu.Unlock()
	for _, key := range removedKeys {
		sdkaccess.UnregisterProvider(key)
	}
	if clearExclusive {
		sdkaccess.ClearExclusiveProvider()
	}
	h.syncAccessManagerProviders()
}

func (h *Host) registerUsagePlugins() {
	if h == nil {
		return
	}
	h.refreshUsagePlugins(h.activeRecords())
}

func (h *Host) refreshUsagePlugins(records []capabilityRecord) {
	if h == nil {
		return
	}

	h.usageMu.Lock()
	defer h.usageMu.Unlock()

	nextKeys := make(map[string]string)
	for _, record := range records {
		plugin := record.plugin.Capabilities.UsagePlugin
		if plugin == nil || h.isPluginFused(record.id) {
			continue
		}
		pluginID := strings.TrimSpace(record.id)
		key := h.usagePluginKey(pluginID)
		nextKeys[key] = pluginID
		if h.usageHolds[pluginID] != nil {
			continue
		}
		retirement := h.usageDispatcher().RegisterNamedWithRetirement(
			key, &usageAdapter{
				host:     h,
				pluginID: pluginID,
				plugin:   plugin,
			},
		)
		h.addUsageRetirementLocked(pluginID, retirement)
	}
	for key, pluginID := range h.usagePluginKeys {
		if _, ok := nextKeys[key]; !ok {
			h.addUsageRetirementLocked(pluginID, h.usageDispatcher().UnregisterNamed(key))
		}
	}
	h.usagePluginKeys = nextKeys
}

func (h *Host) unregisterUsagePlugin(pluginID string) {
	if h == nil {
		return
	}
	pluginID = strings.TrimSpace(pluginID)
	key := h.usagePluginKey(pluginID)
	h.usageMu.Lock()
	h.addUsageRetirementLocked(pluginID, h.usageDispatcher().UnregisterNamed(key))
	delete(h.usagePluginKeys, key)
	h.usageMu.Unlock()
}

func (h *Host) addUsageRetirementLocked(pluginID string, retirement *coreusage.Retirement) {
	if h == nil {
		return
	}
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return
	}
	pending := h.usageRetirements[pluginID]
	active := pending[:0]
	for _, existing := range pending {
		if existing != nil && !existing.Drained() {
			active = append(active, existing)
		}
	}
	if retirement != nil && !retirement.Drained() {
		active = append(active, retirement)
	}
	if len(active) == 0 {
		delete(h.usageRetirements, pluginID)
		return
	}
	if h.usageRetirements == nil {
		h.usageRetirements = make(map[string][]*coreusage.Retirement)
	}
	h.usageRetirements[pluginID] = active
}

func (h *Host) waitUsageRetirementsForTargets(
	ctx context.Context,
	targets []pluginUnloadTarget,
) error {
	if h == nil || len(targets) == 0 {
		return nil
	}
	pluginIDs := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		pluginID := strings.TrimSpace(target.id)
		if pluginID != "" {
			pluginIDs[pluginID] = struct{}{}
		}
	}
	return h.waitUsageRetirements(ctx, pluginIDs)
}

func (h *Host) waitAllUsageRetirements() {
	_ = h.waitAllUsageRetirementsContext(context.Background())
}

func (h *Host) waitAllUsageRetirementsContext(ctx context.Context) error {
	return h.waitUsageRetirements(ctx, nil)
}

func (h *Host) waitUsageRetirements(
	ctx context.Context,
	pluginIDs map[string]struct{},
) error {
	if h == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	retirements := make([]*coreusage.Retirement, 0)
	h.usageMu.Lock()
	if pluginIDs == nil {
		for pluginID, pending := range h.usageRetirements {
			retirements = append(retirements, pending...)
			delete(h.usageRetirements, pluginID)
		}
	} else {
		for pluginID := range pluginIDs {
			retirements = append(retirements, h.usageRetirements[pluginID]...)
			delete(h.usageRetirements, pluginID)
		}
	}
	h.usageMu.Unlock()
	var waitErrors []error
	for _, retirement := range retirements {
		if errWait := retirement.WaitContext(ctx); errWait != nil {
			waitErrors = append(waitErrors, errWait)
		}
	}
	return errors.Join(waitErrors...)
}

func (h *Host) usagePluginKey(pluginID string) string {
	return fmt.Sprintf("plugin:%p:%s", h, strings.TrimSpace(pluginID))
}

func (h *Host) refreshThinkingProviders(records []capabilityRecord) {
	if h == nil {
		thinking.ClearPluginProviders()
		return
	}
	type registration struct {
		record   capabilityRecord
		provider string
		applier  pluginapi.ThinkingApplier
	}
	registrations := make([]registration, 0, len(records))
	for _, record := range records {
		applier := record.plugin.Capabilities.ThinkingApplier
		if applier == nil || h.isPluginFused(record.id) {
			continue
		}
		provider, okProvider := h.callThinkingIdentifier(record, applier)
		if !okProvider {
			continue
		}
		registrations = append(
			registrations,
			registration{record: record, provider: provider, applier: applier},
		)
	}

	h.publicationMu.Lock()
	defer h.publicationMu.Unlock()
	thinking.ClearPluginProviders()
	for _, item := range registrations {
		if !h.recordCurrent(item.record) {
			continue
		}
		thinking.RegisterPluginProvider(
			item.record.id, item.provider, item.record.priority, &thinkingAdapter{
				host:     h,
				pluginID: item.record.id,
				provider: item.provider,
				applier:  item.applier,
			},
		)
	}
}

func (h *Host) clearThinkingProviders() {
	thinking.ClearPluginProviders()
}

func (h *Host) unregisterThinkingProvider(pluginID string) {
	thinking.UnregisterPluginProviders(strings.TrimSpace(pluginID))
}

func (h *Host) callThinkingIdentifier(record capabilityRecord, applier pluginapi.ThinkingApplier) (
	provider string,
	ok bool,
) {
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "ThinkingApplier.Identifier", recovered)
			provider = ""
			ok = false
		}
	}()
	provider = strings.ToLower(strings.TrimSpace(applier.Identifier()))
	if provider == "" {
		return "", false
	}
	return provider, true
}

func (h *Host) fusePlugin(id, method string, recovered any) {
	h.fuseCurrentPlugin(id, method, recovered, nil)
}

func (h *Host) fuseCurrentPlugin(id, method string, recovered any, owner *pluginOperationLease) {
	if h == nil {
		return
	}
	id = pluginstore.CanonicalPluginID(id)
	if id == "" {
		return
	}
	h.mu.Lock()
	if owner != nil && h.pluginOperationLeaseLocked(id) != owner {
		h.mu.Unlock()
		return
	}
	h.fused[id] = fmt.Sprintf("%s panic: %v", method, recovered)
	h.advancePluginOperationLocked(id)
	h.mu.Unlock()
	h.unregisterUsagePlugin(id)
	thinking.UnregisterPluginProviders(id)
	log.WithField("plugin_id", id).WithField("method", method).Errorf(
		"pluginhost: plugin panic recovered: %v\n%s", recovered, debug.Stack(),
	)
}

func (h *Host) isPluginFused(id string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	_, fused := h.fused[id]
	h.mu.Unlock()
	return fused
}

const maxPluginRequestBodyBytes = 50 << 20

var frontendAuthBodySlots = make(chan struct{}, 2)

type pluginCallerScopeKey struct{}

type frontendAuthBodyLease struct{ refs atomic.Int32 }
type frontendAuthBodyLeaseKey struct{}

func (l *frontendAuthBodyLease) release() {
	if l.refs.Add(-1) == 0 {
		<-frontendAuthBodySlots
	}
}

func pluginBodyTooLargeResponse() pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{
		Terminate: true, StatusCode: http.StatusRequestEntityTooLarge,
		ResponseBody: []byte(`{"error":{"type":"invalid_request_error","message":"Request body too large"}}`),
	}
}

type accessAdapter struct {
	host     *Host
	pluginID string
	provider pluginapi.FrontendAuthProvider
	schema   uint32
	omitBody bool
}

func (a *accessAdapter) Identifier() (identifier string) {
	if a == nil || a.provider == nil {
		return ""
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			if a.host != nil {
				a.host.fusePlugin(a.pluginID, "FrontendAuthProvider.Identifier", recovered)
			}
			identifier = ""
		}
	}()
	pluginID := strings.TrimSpace(a.pluginID)
	providerID := strings.TrimSpace(a.provider.Identifier())
	if pluginID == "" || providerID == "" {
		return ""
	}
	return "plugin:" + pluginID + ":" + providerID
}

func (h *Host) imageRouteDisabled(path string) bool {
	if h == nil || !strings.HasPrefix(path, "/v1/images/") {
		return false
	}
	h.mu.Lock()
	disabled := h.runtimeConfig != nil && h.runtimeConfig.DisableImageGeneration == config.DisableImageGenerationAll
	manager, _ := h.executorManager.(interface{ HasImageGenerationEnabledOverride() bool })
	h.mu.Unlock()
	return disabled && (manager == nil || !manager.HasImageGenerationEnabledOverride())
}

func (a *accessAdapter) Authenticate(ctx context.Context, r *http.Request) (
	result *sdkaccess.Result,
	authErr *sdkaccess.AuthError,
) {
	if a == nil || a.provider == nil || a.host.isPluginFused(a.pluginID) {
		return nil, sdkaccess.NewNotHandledError()
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "FrontendAuthProvider.Authenticate", recovered)
			result = nil
			authErr = sdkaccess.NewNotHandledError()
		}
	}()

	if r == nil || r.URL == nil {
		return nil, sdkaccess.NewNotHandledError()
	}
	if ctx == nil {
		ctx = r.Context()
	}
	req := pluginapi.FrontendAuthRequest{
		Method: r.Method, Path: r.URL.Path, Headers: cloneHeader(r.Header), Query: cloneValues(r.URL.Query()),
	}
	negotiated := a.schema >= pluginabi.SchemaVersionFrontendAuthOmitBody
	if r.Body != nil && r.Body != http.NoBody && !(negotiated && a.omitBody) {
		select {
		case frontendAuthBodySlots <- struct{}{}:
		case <-ctx.Done():
			return nil, sdkaccess.NewInternalAuthError("plugin auth request canceled", ctx.Err())
		}
		lease := &frontendAuthBodyLease{}
		lease.refs.Store(1)
		defer lease.release()
		ctx = context.WithValue(ctx, frontendAuthBodyLeaseKey{}, lease)
		if err := ctx.Err(); err != nil {
			return nil, sdkaccess.NewInternalAuthError("plugin auth request canceled", err)
		}
		body, err := readAndRestoreRequestBody(r)
		if err != nil {
			if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
				return nil, &sdkaccess.AuthError{
					Code:    sdkaccess.AuthErrorCodeInternal,
					Message: "Request body too large", StatusCode: http.StatusRequestEntityTooLarge, Cause: err,
				}
			}
			return nil, sdkaccess.NewInternalAuthError("failed to read plugin auth request body", err)
		}
		req.Body = bytes.Clone(body)
		encoding := strings.Join(r.Header.Values("Content-Encoding"), ",")
		if negotiated && encoding != "" && !strings.EqualFold(strings.TrimSpace(encoding), "identity") &&
			!a.host.imageRouteDisabled(r.URL.Path) {
			limit := int64(maxPluginRequestBodyBytes)
			if configured := httpwire.RequestBodyLimit(r.Context()); configured > 0 {
				limit = min(configured, limit)
			}
			req.DecodedBody, err = handlers.DecodeRequestBodyWithLimit(body, encoding, limit)
			if err != nil {
				status := handlers.RequestBodyErrorStatus(err)
				message := "Invalid encoded request body"
				if status == http.StatusRequestEntityTooLarge {
					message = "Request body too large"
				}
				return nil, &sdkaccess.AuthError{
					Code: sdkaccess.AuthErrorCodeInternal, Message: message, StatusCode: status,
				}
			}
		}
	}
	resp, errAuthenticate := a.provider.Authenticate(ctx, req)
	if errAuthenticate != nil || !resp.Authenticated {
		return nil, sdkaccess.NewNotHandledError()
	}
	providerID := a.Identifier()
	if providerID == "" {
		return nil, sdkaccess.NewNotHandledError()
	}
	return &sdkaccess.Result{
		Provider:  providerID,
		Principal: resp.Principal,
		Metadata:  cloneStringMap(resp.Metadata),
	}, nil
}

type executorAdapter struct {
	host          *Host
	pluginID      string
	provider      string
	executor      pluginapi.ProviderExecutor
	inputFormats  []sdktranslator.Format
	outputFormats []sdktranslator.Format
	schemaVersion uint32
}

type executorUsageDelegationKey struct{}

func withExecutorUsageDelegation(ctx context.Context) (context.Context, *atomic.Bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	delegated := new(atomic.Bool)
	return context.WithValue(ctx, executorUsageDelegationKey{}, delegated), delegated
}

func withDelegatedExecutorUsage(ctx context.Context) context.Context {
	if delegated, _ := ctx.Value(executorUsageDelegationKey{}).(*atomic.Bool); delegated != nil {
		return runtimeexecutor.WithPluginExecutorUsageDelegation(ctx, delegated)
	}
	return ctx
}

type pluginRefreshCommitGuard struct {
	host  *Host
	token pluginOperationToken
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (g *pluginRefreshCommitGuard) Current() bool {
	return g != nil && g.host != nil && g.host.pluginOperationTokenCurrent(g.token)
}

func (g *pluginRefreshCommitGuard) CommitRefresh(commit func() bool) bool {
	if !g.Current() || commit == nil {
		return false
	}
	return commit() && g.Current()
}

func (a *executorAdapter) Identifier() string {
	if a == nil {
		return ""
	}
	return a.provider
}

type preparedExecutorCall struct {
	compaction      *helps.AntigravityCompactionScope
	req             coreexecutor.Request
	opts            coreexecutor.Options
	inputRequested  sdktranslator.Format
	requestedFormat sdktranslator.Format
	inputFormat     sdktranslator.Format
	outputFormat    sdktranslator.Format
}

func (a *executorAdapter) prepareExecutorCall(
	ctx context.Context,
	auth *coreauth.Auth,
	req coreexecutor.Request,
	opts coreexecutor.Options,
	countTokens bool,
) (preparedExecutorCall, error) {
	inputRequested := executorInputFormat(req, opts)
	requestedFormat := executorRequestedFormat(req, opts)
	inputFormat, errInput := a.selectExecutorInputFormat(inputRequested)
	if errInput != nil {
		return preparedExecutorCall{}, errInput
	}
	outputFormat, errOutput := a.selectExecutorOutputFormat(requestedFormat, inputFormat, opts.Stream, countTokens)
	if errOutput != nil {
		return preparedExecutorCall{}, errOutput
	}

	var compaction *helps.AntigravityCompactionScope
	if inputRequested == sdktranslator.FormatOpenAIResponse {
		summary := !countTokens && a.needsCompactionSummary(req, opts)
		var err error
		compaction, err = a.prepareCompaction(ctx, auth, &req, &opts, summary, inputFormat)
		if err != nil {
			return preparedExecutorCall{}, err
		}
	}
	nativeReq := req
	nativeOpts := opts
	if len(nativeOpts.OriginalRequest) == 0 {
		nativeOpts.OriginalRequest = bytes.Clone(req.Payload)
	}
	if inputRequested != "" && inputRequested != inputFormat {
		translated, errTranslate := sdktranslator.TranslateRequestChecked(
			ctx, inputRequested, inputFormat, req.Model, req.Payload, opts.Stream,
		)
		if errTranslate != nil {
			return preparedExecutorCall{}, errTranslate
		}
		nativeReq.Payload = translated
	}
	baseModel := strings.TrimSpace(thinking.ParseSuffix(req.Model).ModelName)
	modelInfo := registry.LookupModelInfo(baseModel, a.provider)
	if modelInfo == nil {
		for _, model := range a.host.ModelsForProvider(a.provider) {
			if model.ID == baseModel || model.Name == baseModel {
				modelInfo = model
				break
			}
		}
	}
	if json.Valid(nativeReq.Payload) {
		adjusted, err := thinking.ApplyThinkingWithModelInfoAndSummary(
			nativeReq.Payload, nativeOpts.OriginalRequest,
			req.Model, inputRequested.String(), inputFormat.String(), a.provider, modelInfo,
			thinking.ExtractSummaryConfig(nativeOpts.OriginalRequest, inputRequested.String()),
		)
		if err != nil {
			return preparedExecutorCall{}, coreauth.NewRequestScopedError(err.Error(), http.StatusBadRequest)
		}
		requestedModel, _ := opts.Metadata[coreexecutor.RequestedModelMetadataKey].(string)
		path, _ := opts.Metadata[coreexecutor.RequestPathMetadataKey].(string)
		nativeReq.Payload = runtimeexecutor.ApplyPluginPayloadRules(
			a.host.currentRuntimeConfig(), baseModel,
			inputFormat.String(), inputRequested.String(), adjusted, nativeOpts.OriginalRequest, requestedModel, path,
			opts.Headers, a.provider,
		)
	}
	if compaction != nil {
		if model := gjson.GetBytes(nativeReq.Payload, "model").String(); model != "" &&
			model != compaction.Model && model != baseModel {
			return preparedExecutorCall{}, coreauth.NewRequestScopedError("plugin compaction model changed", 400)
		}
		// Payload rules may change a budget, but a summary must remain text-only.
		for _, field := range []string{
			"tools", "tool_choice", "functions", "function_call", "parallel_tool_calls", "n",
		} {
			var err error
			nativeReq.Payload, err = sjson.DeleteBytes(nativeReq.Payload, field)
			if err != nil {
				return preparedExecutorCall{}, err
			}
		}
		var err error
		nativeReq.Payload, err = sjson.SetBytes(nativeReq.Payload, "stream", false)
		if err != nil {
			return preparedExecutorCall{}, err
		}
	}
	nativeReq.Format = outputFormat
	nativeOpts.SourceFormat = inputFormat
	nativeOpts.ResponseFormat = outputFormat

	return preparedExecutorCall{
		compaction:      compaction,
		req:             nativeReq,
		opts:            nativeOpts,
		inputRequested:  inputRequested,
		requestedFormat: requestedFormat,
		inputFormat:     inputFormat,
		outputFormat:    outputFormat,
	}, nil
}

func (a *executorAdapter) RequestToFormat(
	req coreexecutor.Request,
	opts coreexecutor.Options,
) sdktranslator.Format {
	if a == nil {
		return ""
	}
	inputRequested := executorInputFormat(req, opts)
	inputFormat, errInput := a.selectExecutorInputFormat(inputRequested)
	if errInput != nil {
		return ""
	}
	return inputFormat
}

func executorInputFormat(req coreexecutor.Request, opts coreexecutor.Options) sdktranslator.Format {
	if opts.SourceFormat != "" {
		return normalizeExecutorFormatName(opts.SourceFormat.String())
	}
	if req.Format != "" {
		return normalizeExecutorFormatName(req.Format.String())
	}
	return sdktranslator.FormatOpenAI
}

func executorRequestedFormat(req coreexecutor.Request, opts coreexecutor.Options) sdktranslator.Format {
	if format := coreexecutor.ResponseFormatOrSource(opts); format != "" {
		return normalizeExecutorFormatName(format.String())
	}
	if req.Format != "" {
		return normalizeExecutorFormatName(req.Format.String())
	}
	return sdktranslator.FormatOpenAI
}

func (a *executorAdapter) selectExecutorInputFormat(
	requested sdktranslator.Format,
) (sdktranslator.Format, error) {
	if len(a.inputFormats) == 0 {
		return "", fmt.Errorf("plugin executor %s declares no input formats", a.Identifier())
	}
	if executorFormatContains(a.inputFormats, requested) {
		return requested, nil
	}
	for _, format := range a.inputFormats {
		if requested == "" || sdktranslator.HasRequestTransformer(requested, format) {
			return format, nil
		}
	}
	return "", fmt.Errorf("plugin executor %s does not support input format %q", a.Identifier(), requested)
}

func (a *executorAdapter) selectExecutorOutputFormat(
	requested, inputFormat sdktranslator.Format,
	stream, countTokens bool,
) (
	sdktranslator.Format,
	error,
) {
	if len(a.outputFormats) == 0 {
		return "", fmt.Errorf("plugin executor %s declares no output formats", a.Identifier())
	}
	if executorFormatContains(a.outputFormats, requested) {
		return requested, nil
	}
	if countTokens {
		if executorFormatContains(
			a.outputFormats, inputFormat,
		) && sdktranslator.HasTokenCountResponseTransformer(requested, inputFormat) {
			return inputFormat, nil
		}
		for _, format := range a.outputFormats {
			if sdktranslator.HasTokenCountResponseTransformer(requested, format) {
				return format, nil
			}
		}
	}
	if executorFormatContains(a.outputFormats, inputFormat) && a.executorResponseTranslationAvailable(
		inputFormat, requested, stream && !countTokens,
	) {
		return inputFormat, nil
	}
	for _, format := range a.outputFormats {
		if requested == "" || a.executorResponseTranslationAvailable(format, requested, stream && !countTokens) {
			return format, nil
		}
	}
	return "", fmt.Errorf("plugin executor %s does not support output format %q", a.Identifier(), requested)
}

func (a *executorAdapter) executorResponseTranslationAvailable(
	from, to sdktranslator.Format,
	stream bool,
) bool {
	if from == "" || to == "" || from == to {
		return true
	}
	if stream {
		if sdktranslator.HasStreamResponseTransformer(to, from) {
			return true
		}
	} else if sdktranslator.HasNonStreamResponseTransformer(to, from) {
		return true
	}
	return a != nil && a.host.hasResponseTranslator()
}

func (h *Host) hasResponseTranslator() bool {
	for _, record := range h.activeRecords() {
		if h.isPluginFused(record.id) || record.plugin.Capabilities.ResponseTranslator == nil {
			continue
		}
		return true
	}
	return false
}

func executorNativeStreamResponseTranslatorExists(from, to sdktranslator.Format) bool {
	if from == "" || to == "" || from == to {
		return true
	}
	return sdktranslator.HasStreamResponseTransformer(to, from)
}

func (a *executorAdapter) translateExecutorResponse(
	ctx context.Context,
	prepared preparedExecutorCall,
	payload []byte,
	stream bool,
	param *any,
) []byte {
	if prepared.requestedFormat == "" || prepared.outputFormat == prepared.requestedFormat {
		out := bytes.Clone(payload)
		if prepared.requestedFormat == sdktranslator.FormatOpenAIResponse ||
			prepared.requestedFormat == sdktranslator.FormatCodex {
			out = util.EnsureResponsesUsageDetails(out)
		}
		return out
	}
	originalRequest := prepared.opts.OriginalRequest
	if len(originalRequest) == 0 {
		originalRequest = prepared.req.Payload
	}
	if stream {
		frames := a.translateExecutorStreamPayload(ctx, prepared, payload, param)
		if len(frames) == 0 {
			return nil
		}
		if len(frames) == 1 {
			return bytes.Clone(frames[0])
		}
		return bytes.Join(frames, nil)
	}
	return sdktranslator.TranslateNonStream(
		ctx,
		prepared.outputFormat,
		prepared.requestedFormat,
		prepared.req.Model,
		originalRequest,
		prepared.req.Payload,
		payload,
		param,
	)
}

func (a *executorAdapter) translateExecutorStreamChunks(
	ctx context.Context,
	prepared preparedExecutorCall,
	in <-chan pluginapi.ExecutorStreamChunk,
) <-chan pluginapi.ExecutorStreamChunk {
	if prepared.requestedFormat == "" || (prepared.outputFormat == prepared.requestedFormat &&
		prepared.requestedFormat !=
			sdktranslator.FormatOpenAIResponse &&
		prepared.requestedFormat !=
			sdktranslator.FormatCodex) {
		return in
	}
	if in == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	out := make(chan pluginapi.ExecutorStreamChunk)
	go func() {
		defer close(out)
		var param any
		var sawFrame, sawTerminal, sawData bool
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-in:
				if !ok {
					if sawData && !sawFrame && !sawTerminal {
						a.emitTranslatedExecutorStreamTail(ctx, prepared, out, &param)
					}
					return
				}
				if chunk.Err != nil {
					_ = sendExecutorPluginStreamChunk(ctx, out, chunk)
					return
				}
				data, framed := executorSSEData(chunk.Payload)
				sawFrame = sawFrame || framed
				sawData = sawData || len(chunk.Payload) != 0
				if !framed {
					data = chunk.Payload
				}
				sawTerminal = sawTerminal || executorStreamTerminal(data)
				frames := a.translateExecutorStreamPayload(ctx, prepared, chunk.Payload, &param)
				if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil {
					_ = sendExecutorPluginStreamChunk(
						ctx, out, pluginapi.ExecutorStreamChunk{
							Err: coreauth.NewRequestScopedError(errTranslate.Error(), http.StatusBadGateway),
						},
					)
					return
				}
				for _, frame := range frames {
					if !sendExecutorPluginStreamChunk(ctx, out, pluginapi.ExecutorStreamChunk{Payload: frame}) {
						return
					}
				}
			}
		}
	}()
	return out
}

func (a *executorAdapter) translateExecutorStreamPayload(
	ctx context.Context,
	prepared preparedExecutorCall,
	payload []byte,
	param *any,
) [][]byte {
	if prepared.outputFormat == prepared.requestedFormat &&
		(prepared.requestedFormat ==
			sdktranslator.FormatOpenAIResponse ||
			prepared.requestedFormat ==
				sdktranslator.FormatCodex) {
		return [][]byte{util.EnsureResponsesUsageDetails(payload)}
	}
	originalRequest := prepared.opts.OriginalRequest
	if len(originalRequest) == 0 {
		originalRequest = prepared.req.Payload
	}
	if executorNativeStreamResponseTranslatorExists(prepared.outputFormat, prepared.requestedFormat) {
		if data, framed := executorSSEData(payload); framed {
			if len(data) == 0 {
				return nil
			}
			payload = append([]byte("data: "), data...)
		}
	}
	translate := func(translationPayload []byte) [][]byte {
		frames := sdktranslator.TranslateStream(
			ctx, prepared.outputFormat, prepared.requestedFormat, prepared.req.Model, originalRequest,
			prepared.req.Payload,
			translationPayload, param,
		)
		if executorStreamTranslationFellBack(prepared, translationPayload, frames) {
			return nil
		}
		return frames
	}
	if executorNativeStreamResponseTranslatorExists(prepared.outputFormat, prepared.requestedFormat) &&
		executorStreamPayloadIsDone(payload) {
		var frames [][]byte
		if tail := executorStreamDonePayload(prepared.outputFormat); len(tail) > 0 {
			frames = translate(tail)
		}
		return append(frames, translate(payload)...)
	}
	return translate(payload)
}

func executorStreamPayloadIsDone(payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		trimmed = bytes.TrimSpace(trimmed[len("data:"):])
	}
	return bytes.Equal(trimmed, []byte("[DONE]"))
}

func executorStreamTranslationFellBack(prepared preparedExecutorCall, payload []byte, frames [][]byte) bool {
	if prepared.requestedFormat == "" || prepared.outputFormat == "" ||
		prepared.outputFormat == prepared.requestedFormat {
		return false
	}
	if prepared.requestedFormat == sdktranslator.FormatOpenAIResponse ||
		prepared.requestedFormat == sdktranslator.FormatCodex {
		payload = util.EnsureResponsesUsageDetails(payload)
	}
	if len(frames) != 1 || !bytes.Equal(frames[0], payload) {
		return false
	}
	// A plugin executor only reaches this path after host-side response translation
	// has been selected. An unchanged single frame is the SDK registry fallback,
	// not a valid translated frame to send to the client.
	return executorNativeStreamResponseTranslatorExists(prepared.outputFormat, prepared.requestedFormat)
}

func (a *executorAdapter) emitTranslatedExecutorStreamTail(
	ctx context.Context,
	prepared preparedExecutorCall,
	out chan<- pluginapi.ExecutorStreamChunk,
	param *any,
) {
	if len(executorStreamDonePayload(prepared.outputFormat)) == 0 {
		return
	}
	frames := a.translateExecutorStreamPayload(ctx, prepared, []byte("data: [DONE]"), param)
	if errTranslate := sdktranslator.ResponseTranslationError(param); errTranslate != nil {
		_ = sendExecutorPluginStreamChunk(
			ctx, out, pluginapi.ExecutorStreamChunk{
				Err: coreauth.NewRequestScopedError(errTranslate.Error(), http.StatusBadGateway),
			},
		)
		return
	}
	for _, frame := range frames {
		if !sendExecutorPluginStreamChunk(ctx, out, pluginapi.ExecutorStreamChunk{Payload: frame}) {
			return
		}
	}
}

func executorStreamDonePayload(format sdktranslator.Format) []byte {
	switch format {
	case sdktranslator.FormatOpenAI:
		return []byte(`data: {"choices":[{"delta":{},"finish_reason":"stop","index":0}],` +
			`"created":0,"id":"","model":"","object":"chat.completion.chunk"}`)
	default:
		return nil
	}
}

func sendExecutorPluginStreamChunk(
	ctx context.Context,
	out chan<- pluginapi.ExecutorStreamChunk,
	chunk pluginapi.ExecutorStreamChunk,
) bool {
	select {
	case out <- pluginapi.ExecutorStreamChunk{Payload: bytes.Clone(chunk.Payload), Err: chunk.Err}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (a *executorAdapter) Execute(
	ctx context.Context,
	auth *coreauth.Auth,
	req coreexecutor.Request,
	opts coreexecutor.Options,
) (resp coreexecutor.Response, err error) {
	if a == nil || a.executor == nil || a.host.isPluginFused(a.pluginID) {
		return coreexecutor.Response{}, fmt.Errorf("plugin executor %s is unavailable", a.Identifier())
	}
	ctx, delegatedUsage := withExecutorUsageDelegation(internallogging.WithResponseTimingHolder(ctx))
	var reporter *runtimeexecutor.PluginExecutorUsageReporter
	var observedUsage coreusage.Detail
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "Executor.Execute", recovered)
			resp = coreexecutor.Response{}
			err = fmt.Errorf("plugin executor %s panic: %v", a.Identifier(), recovered)
		}
		if err != nil && !delegatedUsage.Load() {
			reporter.PublishFailureWithDetail(ctx, observedUsage, err)
		}
	}()

	modelName := strings.TrimSpace(thinking.ParseSuffix(req.Model).ModelName)
	if modelName == "" {
		modelName = req.Model
	}
	reporter = runtimeexecutor.NewPluginExecutorUsageReporter(ctx, a, modelName, auth)
	ctx = reporter.WithContext(ctx)
	prepared, errPrepare := a.prepareExecutorCall(ctx, auth, req, opts, false)
	if errPrepare != nil {
		return coreexecutor.Response{}, errPrepare
	}
	reporter.SetTranslatedReasoningEffort(prepared.req.Payload, prepared.inputFormat.String())
	pluginResp, errExecute := a.executor.Execute(
		withPluginAuthModels(ctx, auth), buildExecutorRequest(a.host, a.provider, auth, prepared.req, prepared.opts),
	)
	measurements := executorMeasurements{pluginID: a.pluginID}
	measurements.observe(pluginResp.UsageMeasurements, false)
	if errExecute != nil {
		observedUsage.Measurements = measurements.finish()
		return coreexecutor.Response{}, errExecute
	}
	reporter.ApplyPluginExecutorAttribution(a.pluginID, pluginResp.Attribution)
	internallogging.MarkFirstResponseByte(ctx)
	observedUsage = runtimeexecutor.ParsePluginExecutorResponseUsage(
		prepared.outputFormat.String(),
		pluginResp.Payload,
	)
	observedUsage.Measurements = measurements.finish()
	reporter.ObserveResponse(pluginResp.Payload)
	var param any
	payload := a.translateExecutorResponse(ctx, prepared, pluginResp.Payload, false, &param)
	if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil {
		return coreexecutor.Response{}, coreauth.NewRequestScopedError(
			errTranslate.Error(),
			http.StatusBadGateway,
		)
	}
	resp = coreexecutor.Response{
		Payload:  payload,
		Metadata: cloneAnyMap(pluginResp.Metadata),
		Headers:  cloneHeader(pluginResp.Headers),
	}
	if prepared.compaction != nil {
		if err := ctx.Err(); err != nil {
			return coreexecutor.Response{}, err
		}
		resp.Payload, err = pluginSummaryResponse(prepared.compaction, payload, pluginResp.Payload)
		if err != nil {
			return coreexecutor.Response{}, err
		}
		resp.Headers.Del("Content-Encoding")
		resp.Headers.Del("Content-Length")
	}
	if !delegatedUsage.Load() {
		reporter.Publish(ctx, observedUsage)
	}
	return resp, nil
}

func (a *executorAdapter) ExecuteStream(
	ctx context.Context,
	auth *coreauth.Auth,
	req coreexecutor.Request,
	opts coreexecutor.Options,
) (result *coreexecutor.StreamResult, err error) {
	if a == nil || a.executor == nil || a.host.isPluginFused(a.pluginID) {
		return nil, fmt.Errorf("plugin executor %s is unavailable", a.Identifier())
	}
	if a.needsCompactionSummary(req, opts) {
		opts.Stream = false
		resp, err := a.Execute(coreusage.WithStream(ctx, true), auth, req, opts)
		if err != nil {
			return nil, err
		}
		return pluginSummaryStream(resp)
	}
	ctx, delegatedUsage := withExecutorUsageDelegation(internallogging.WithResponseTimingHolder(ctx))
	var reporter *runtimeexecutor.PluginExecutorUsageReporter
	var cancelStream context.CancelFunc
	measurements := &executorMeasurements{pluginID: a.pluginID}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "Executor.ExecuteStream", recovered)
			result = nil
			err = fmt.Errorf("plugin executor %s stream panic: %v", a.Identifier(), recovered)
		}
		if err != nil {
			if cancelStream != nil {
				cancelStream()
			}
			detail := coreusage.Detail{Measurements: measurements.finish()}
			if !delegatedUsage.Load() {
				reporter.PublishFailureWithDetail(ctx, detail, err)
			}
		}
	}()

	modelName := strings.TrimSpace(thinking.ParseSuffix(req.Model).ModelName)
	if modelName == "" {
		modelName = req.Model
	}
	reporter = runtimeexecutor.NewPluginExecutorUsageReporter(ctx, a, modelName, auth)
	ctx = reporter.WithContext(ctx)
	prepared, errPrepare := a.prepareExecutorCall(ctx, auth, req, opts, false)
	if errPrepare != nil {
		return nil, errPrepare
	}
	reporter.SetTranslatedReasoningEffort(prepared.req.Payload, prepared.inputFormat.String())
	reporter.MarkStream()
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, executorMeasurementsKey{}, measurements)
	streamCtx, cancelStream := context.WithCancel(ctx)
	pluginResp, errExecuteStream := a.executor.ExecuteStream(
		withPluginAuthModels(streamCtx, auth),
		buildExecutorRequest(a.host, a.provider, auth, prepared.req, prepared.opts),
	)
	measurements.observe(pluginResp.UsageMeasurements, true)
	if errExecuteStream != nil {
		cancelStream()
		return nil, errExecuteStream
	}
	reporter.ApplyPluginExecutorAttribution(a.pluginID, pluginResp.Attribution)
	return &coreexecutor.StreamResult{
		Headers: cloneHeader(pluginResp.Headers),
		Chunks: a.observeAndTranslateExecutorStream(
			ctx, prepared, pluginResp.Chunks, reporter, cancelStream, delegatedUsage,
		),
	}, nil
}

func (a *executorAdapter) observeAndTranslateExecutorStream(
	ctx context.Context,
	prepared preparedExecutorCall,
	in <-chan pluginapi.ExecutorStreamChunk,
	reporter *runtimeexecutor.PluginExecutorUsageReporter,
	cancelStream context.CancelFunc,
	delegatedUsage *atomic.Bool,
) <-chan coreexecutor.StreamChunk {
	if ctx == nil {
		ctx = context.Background()
	}
	measurements := measurementsFromContext(ctx)
	if in == nil {
		cancelStream()
		detail := coreusage.Detail{Measurements: measurements.finish()}
		if !delegatedUsage.Load() {
			reporter.PublishFailureWithDetail(
				ctx, detail, fmt.Errorf("plugin executor %s stream closed before first payload", a.Identifier()),
			)
		}
		return mapExecutorStreamChunks(ctx, nil)
	}

	observationCtx, cancelObservation := context.WithCancel(ctx)
	observed := make(chan pluginapi.ExecutorStreamChunk)
	usage := runtimeexecutor.NewPluginExecutorStreamUsage(prepared.outputFormat.String())
	observedDone := make(chan struct{})
	var streamErr error
	in = deframeExecutorStream(
		observationCtx, in, prepared.outputFormat, a.schemaVersion >= pluginabi.SchemaVersionRequestInterceptorOmitBody,
	)
	go func() {
		defer close(observedDone)
		defer close(observed)
		var plainJSON []byte
		for {
			select {
			case <-observationCtx.Done():
				return
			case chunk, ok := <-in:
				if !ok {
					return
				}
				if chunk.Err != nil {
					streamErr = chunk.Err
				} else if len(chunk.Payload) > 0 {
					data, framed := executorSSEData(chunk.Payload)
					if framed {
						plainJSON = nil
					} else {
						data = bytes.TrimSpace(chunk.Payload)
						if len(plainJSON) != 0 ||
							(len(data) != 0 && (data[0] == '{' || data[0] == '[') && !json.Valid(data)) {
							if len(plainJSON)+len(chunk.Payload) > maxPluginSSEEventBytes {
								plainJSON = nil
								log.Warn("pluginhost: fragmented usage event exceeds the framing limit")
							} else {
								plainJSON = append(plainJSON, chunk.Payload...)
								if json.Valid(plainJSON) {
									data, plainJSON = plainJSON, nil
								} else {
									data = nil
								}
							}
						}
					}
					if len(bytes.TrimSpace(data)) > 0 {
						internallogging.MarkFirstResponseByte(ctx)
						usage.ObserveLine(data)
						reporter.ObserveResponse(data)
						if executorStreamTerminal(data) && !deliveredPluginTerminal(data) {
							streamErr = coreauth.NewRequestScopedError(
								"plugin response did not complete successfully", http.StatusBadGateway,
							)
						}
						if internallogging.GetFirstResponseTokenAt(ctx).IsZero() && executorStreamHasOutput(data) {
							internallogging.MarkFirstResponseToken(ctx)
						}
					}
				}
				select {
				case observed <- chunk:
				case <-observationCtx.Done():
					return
				}
				if streamErr != nil {
					return
				}
			}
		}
	}()

	mapped := mapExecutorStreamChunks(
		observationCtx, a.translateExecutorStreamChunks(observationCtx, prepared, observed),
	)
	out := make(chan coreexecutor.StreamChunk)
	deliveryAware := coreexecutor.StreamDeliveryAcknowledgement(ctx)
	legacyDelivery := !deliveryAware && coreusage.StreamDeliveryTracked(ctx)
	stopDelivery := func() {}
	if legacyDelivery {
		stopDelivery = coreusage.SupportStreamDelivery(ctx)
	}
	go func() {
		closeOutput := sync.OnceFunc(func() { close(out) })
		defer closeOutput()
		var hasPayload, terminalDelivered bool
		var mappedErr error
		var terminalWait <-chan time.Time
		var terminalTimer *time.Timer
		defer func() {
			if terminalTimer != nil {
				terminalTimer.Stop()
			}
			stopDelivery()
			var legacyErr error
			if legacyDelivery {
				closeOutput()
				legacyErr, _ = coreusage.WaitStreamDelivery(ctx)
				cancelStream()
				if mappedErr == nil && legacyErr == nil && ctx.Err() == nil {
					timer := time.NewTimer(time.Second)
				drain:
					for {
						select {
						case chunk, ok := <-mapped:
							if !ok {
								break drain
							}
							if chunk.Err != nil {
								mappedErr = chunk.Err
							}
						case <-timer.C:
							mappedErr = errors.New("plugin stream did not stop after its delivery receipt")
							break drain
						}
					}
					timer.Stop()
				}
			}
			cancelObservation()
			cancelStream()
			<-observedDone
			values := measurements.finish()
			if delegatedUsage.Load() {
				return
			}
			finalErr := streamErr
			if finalErr == nil {
				finalErr = mappedErr
			}
			if finalErr == nil {
				finalErr = context.Cause(ctx)
			}
			if legacyDelivery {
				if finalErr == nil || pluginStreamCancellation(finalErr) {
					finalErr = legacyErr
				}
			} else if terminalDelivered && pluginStreamCancellation(finalErr) {
				finalErr = nil
			}
			publishCtx := ctx
			if (deliveryAware && terminalDelivered) || (legacyDelivery && legacyErr == nil) {
				publishCtx = context.WithoutCancel(ctx)
			}
			detail, found := usage.Detail()
			detail.Measurements = values
			switch {
			case finalErr != nil:
				reporter.PublishFailureWithDetail(ctx, detail, finalErr)
			case !hasPayload:
				reporter.PublishFailureWithDetail(
					ctx,
					detail,
					fmt.Errorf("plugin executor %s stream closed before first payload", a.Identifier()),
				)
			case found || values != nil:
				reporter.Publish(publishCtx, detail)
			default:
				reporter.EnsurePublished(publishCtx)
			}
		}()

		for {
			select {
			case <-ctx.Done():
				return
			case <-terminalWait:
				mappedErr = errors.New("plugin stream did not stop after its delivery receipt")
				select {
				case out <- coreexecutor.StreamChunk{Err: mappedErr}:
				case <-ctx.Done():
				}
				return
			case chunk, ok := <-mapped:
				if !ok {
					return
				}
				mappedErr = chunk.Err
				hasChunkPayload := len(chunk.Payload) > 0
				terminal := !terminalDelivered && hasChunkPayload && chunk.Err == nil &&
					deliveredPluginTerminal(chunk.Payload)
				var delivered chan error
				if deliveryAware && terminal {
					delivered = make(chan error, 1)
					original := chunk.Acknowledge
					var once sync.Once
					chunk.Acknowledge = func(err error) {
						once.Do(
							func() {
								if original != nil {
									original(err)
								}
								delivered <- err
							},
						)
					}
				}
				if mappedErr != nil {
					stopDelivery()
				}
				select {
				case out <- chunk:
					hasPayload = hasPayload || hasChunkPayload
				case <-ctx.Done():
					return
				}
				if delivered != nil {
					select {
					case mappedErr = <-delivered:
					case <-ctx.Done():
						chunk.Acknowledge(ctx.Err())
						mappedErr = <-delivered
					}
					terminalDelivered = mappedErr == nil
					if !terminalDelivered {
						return
					}
					cancelStream()
					terminalTimer = time.NewTimer(time.Second)
					terminalWait = terminalTimer.C
					continue
				}
				terminalDelivered = terminalDelivered || (!legacyDelivery && terminal)
				if terminal && legacyDelivery || mappedErr != nil {
					return
				}
			}
		}
	}()
	return out
}

func pluginStreamCancellation(err error) bool {
	if err == context.Canceled {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !pluginStreamCancellation(cause) {
				return false
			}
		}
		return true
	}
	if cause := errors.Unwrap(err); cause != nil {
		return pluginStreamCancellation(cause)
	}
	return false
}

func deliveredPluginTerminal(payload []byte) bool {
	if data, framed := executorSSEData(payload); framed {
		payload = data
	}
	if executorStreamPayloadIsDone(payload) {
		return true
	}
	if !gjson.ValidBytes(payload) {
		return false
	}
	record := gjson.ParseBytes(payload)
	for _, path := range []string{
		"error", "response.error", "interaction.error",
		"incomplete_details", "response.incomplete_details", "interaction.incomplete_details",
	} {
		if field := record.Get(path); field.Exists() && field.Type != gjson.Null {
			return false
		}
	}
	for _, path := range []string{"status", "response.status", "interaction.status"} {
		switch record.Get(path).String() {
		case "failed", "incomplete", "cancelled", "canceled":
			return false
		}
	}
	for _, path := range []string{"type", "event_type"} {
		switch record.Get(path).String() {
		case "interaction.completed", "interaction.complete", "interaction.done":
			return true
		case "response.failed", "response.incomplete", "response.cancelled", "response.canceled", "error",
			"interaction.failed", "interaction.cancelled", "interaction.canceled":
			return false
		}
	}
	return executorStreamTerminal(payload)
}

func (a *executorAdapter) ShouldRefreshAfterUnauthorized(auth *coreauth.Auth) bool {
	if a == nil || a.host == nil || a.host.isPluginFused(a.pluginID) {
		return false
	}
	record := a.host.authProviderRecord(authProvider(auth))
	return record != nil && record.plugin.Capabilities.AuthProvider != nil
}

func (a *executorAdapter) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if auth == nil {
		return nil, fmt.Errorf("plugin executor refresh auth is nil")
	}
	if a == nil || a.executor == nil || a.host == nil || a.host.isPluginFused(a.pluginID) {
		return nil, fmt.Errorf("plugin executor %s is unavailable", a.Identifier())
	}
	refreshed, handled, errRefresh := a.host.refreshAuth(ctx, auth)
	if handled {
		return refreshed, errRefresh
	}
	return auth.Clone(), nil
}

func (a *executorAdapter) CountTokens(
	ctx context.Context,
	auth *coreauth.Auth,
	req coreexecutor.Request,
	opts coreexecutor.Options,
) (resp coreexecutor.Response, err error) {
	if a == nil || a.executor == nil || a.host.isPluginFused(a.pluginID) {
		return coreexecutor.Response{}, fmt.Errorf("plugin executor %s is unavailable", a.Identifier())
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "Executor.CountTokens", recovered)
			resp = coreexecutor.Response{}
			err = fmt.Errorf("plugin executor %s count tokens panic: %v", a.Identifier(), recovered)
		}
	}()

	prepared, errPrepare := a.prepareExecutorCall(ctx, auth, req, opts, true)
	if errPrepare != nil {
		return coreexecutor.Response{}, errPrepare
	}
	pluginResp, errCountTokens := a.executor.CountTokens(
		withPluginAuthModels(ctx, auth), buildExecutorRequest(a.host, a.provider, auth, prepared.req, prepared.opts),
	)
	if errCountTokens != nil {
		return coreexecutor.Response{}, errCountTokens
	}
	var payload []byte
	count, recognized, valid := pluginExecutorTokenCount(prepared.outputFormat, pluginResp.Payload)
	countTranslation := prepared.outputFormat != prepared.requestedFormat &&
		sdktranslator.HasTokenCountResponseTransformer(prepared.requestedFormat, prepared.outputFormat)
	switch {
	case recognized && !valid:
		return coreexecutor.Response{}, coreauth.NewRequestScopedError(
			"plugin returned an invalid token count", http.StatusBadGateway,
		)
	case countTranslation && recognized:
		payload = sdktranslator.TranslateTokenCount(
			ctx, prepared.outputFormat, prepared.requestedFormat, count, pluginResp.Payload,
		)
	case countTranslation && !a.executorResponseTranslationAvailable(
		prepared.outputFormat, prepared.requestedFormat, false,
	):
		return coreexecutor.Response{}, coreauth.NewRequestScopedError(
			"plugin response did not contain a token count", http.StatusBadGateway,
		)
	default:
		var param any
		payload = a.translateExecutorResponse(ctx, prepared, pluginResp.Payload, false, &param)
		if errTranslate := sdktranslator.ResponseTranslationError(&param); errTranslate != nil {
			return coreexecutor.Response{}, coreauth.NewRequestScopedError(errTranslate.Error(), http.StatusBadGateway)
		}
	}
	return coreexecutor.Response{
		Payload:  payload,
		Metadata: cloneAnyMap(pluginResp.Metadata),
		Headers:  cloneHeader(pluginResp.Headers),
	}, nil
}

func pluginExecutorTokenCount(format sdktranslator.Format, payload []byte) (count int64, recognized, valid bool) {
	if !gjson.ValidBytes(payload) {
		return 0, len(bytes.TrimSpace(payload)) != 0, false
	}
	for _, output := range []string{
		"choices", "content", "candidates", "output", "response.output", "steps", "interaction",
	} {
		if gjson.GetBytes(payload, output).Exists() {
			return 0, false, false
		}
	}
	paths := []string{
		"input_tokens", "usage.prompt_tokens", "response.usage.input_tokens", "total_tokens", "totalTokens",
	}
	switch format {
	case sdktranslator.FormatGemini, sdktranslator.FormatGeminiCLI:
		paths = []string{"totalTokens", "usageMetadata.promptTokenCount", "input_tokens", "total_tokens"}
	case sdktranslator.FormatInteractions:
		paths = []string{
			"totalTokens", "usageMetadata.promptTokenCount", "total_input_tokens", "usage.total_input_tokens",
			"input_tokens", "usage.input_tokens", "usage.prompt_tokens", "response.usage.input_tokens",
			"total_tokens", "usage.total_tokens",
		}
	}
	for _, path := range paths {
		value := gjson.GetBytes(payload, path)
		if !value.Exists() {
			continue
		}
		parsed, err := strconv.ParseInt(value.Raw, 10, 64)
		return parsed, true, value.Type == gjson.Number && err == nil && parsed >= 0
	}
	return 0, false, false
}

func (a *executorAdapter) HttpRequest(ctx context.Context, auth *coreauth.Auth, req *http.Request) (
	resp *http.Response,
	err error,
) {
	if a == nil || a.executor == nil || a.host.isPluginFused(a.pluginID) {
		return nil, fmt.Errorf("plugin executor %s is unavailable", a.Identifier())
	}
	if req == nil {
		return nil, fmt.Errorf("plugin executor %s received nil HTTP request", a.Identifier())
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "Executor.HttpRequest", recovered)
			resp = nil
			err = fmt.Errorf("plugin executor %s http request panic: %v", a.Identifier(), recovered)
		}
	}()
	body, errReadAll := readAndRestoreRequestBody(req)
	if errReadAll != nil {
		return nil, fmt.Errorf("read plugin http request body: %w", errReadAll)
	}
	pluginResp, errHTTPRequest := a.executor.HttpRequest(
		withPluginAuthModels(ctx, auth), pluginapi.ExecutorHTTPRequest{
			AuthID:       authID(auth),
			AuthProvider: authProvider(auth),
			Method:       req.Method,
			URL:          req.URL.String(),
			Headers:      cloneHeader(req.Header),
			Body:         bytes.Clone(body),
			StorageJSON:  storageJSONFromAuth(auth),
			Metadata:     cloneAnyMap(authMetadata(auth)),
			Attributes:   authAttributes(auth),
			HTTPClient:   a.host.newHTTPClient(auth, a.provider),
		},
	)
	if errHTTPRequest != nil {
		return nil, errHTTPRequest
	}
	status := pluginResp.StatusCode
	if status == 0 {
		status = http.StatusOK
	}
	resp = &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     cloneHeader(pluginResp.Headers),
		Body:       io.NopCloser(bytes.NewReader(bytes.Clone(pluginResp.Body))),
		Request:    req,
	}
	return resp, nil
}

var pluginUsageDeliveryTimeout = 15 * time.Second

type usageAdapter struct {
	host     *Host
	pluginID string
	plugin   pluginapi.UsagePlugin
}

type thinkingAdapter struct {
	host     *Host
	pluginID string
	provider string
	applier  pluginapi.ThinkingApplier
}

func (a *usageAdapter) HandleUsage(ctx context.Context, record coreusage.Record) {
	if a == nil || a.plugin == nil {
		return
	}
	ctx, cancelDelivery := usageDeliveryContext(a.host, ctx)
	defer cancelDelivery()
	plugin := a.plugin
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "UsagePlugin.HandleUsage", recovered)
		}
	}()
	requestServiceTier := strings.TrimSpace(record.RequestServiceTier)
	if requestServiceTier == "" {
		requestServiceTier = strings.TrimSpace(record.ServiceTier)
	}
	if requestServiceTier == "" {
		requestServiceTier = coreusage.ServiceTierFromContext(ctx)
	}
	responseServiceTier := strings.TrimSpace(record.ResponseServiceTier)
	if responseServiceTier == "" {
		responseServiceTier = strings.TrimSpace(record.Detail.ResponseServiceTier)
	}
	sessionID := strings.TrimSpace(record.SessionID)
	parentSessionID := strings.TrimSpace(record.ParentSessionID)
	clientMetadata := internallogging.GetClientRequestMetadata(ctx)
	if sessionID == "" {
		sessionID = strings.TrimSpace(clientMetadata.SessionID)
		parentSessionID = strings.TrimSpace(clientMetadata.ParentSessionID)
	} else if parentSessionID == "" && sessionID == strings.TrimSpace(clientMetadata.SessionID) {
		parentSessionID = strings.TrimSpace(clientMetadata.ParentSessionID)
	}
	if sessionID == "" || sessionID == parentSessionID {
		parentSessionID = ""
	}
	traceID := strings.TrimSpace(record.RequestID)
	if traceID == "" {
		traceID = strings.TrimSpace(internallogging.GetRequestID(ctx))
	}
	plugin.HandleUsage(
		ctx, pluginapi.UsageRecord{
			RequestID:            strings.TrimSpace(record.ExecutionID),
			TraceID:              traceID,
			SelectionID:          strings.TrimSpace(record.SelectionID),
			Provider:             record.Provider,
			BaseURL:              record.BaseURL,
			ExecutorType:         record.ExecutorType,
			Model:                record.Model,
			ResponseModel:        strings.TrimSpace(record.ResponseModel),
			Stream:               record.Stream,
			Alias:                record.Alias,
			APIKey:               record.APIKey,
			SessionID:            sessionID,
			ParentSessionID:      parentSessionID,
			AuthID:               record.AuthID,
			AuthIndex:            record.AuthIndex,
			AuthType:             record.AuthType,
			Source:               record.Source,
			ReasoningEffort:      record.ReasoningEffort,
			ServiceTier:          requestServiceTier,
			RequestServiceTier:   requestServiceTier,
			RequestedServiceTier: strings.TrimSpace(record.RequestedServiceTier),
			SentServiceTier:      strings.TrimSpace(record.SentServiceTier),
			ResponseServiceTier:  responseServiceTier,
			EffectiveServiceTier: responseServiceTier,
			Generate:             coreusage.GenerateEnabled(record.Generate),
			RequestedAt:          record.RequestedAt,
			Latency:              record.Latency,
			TTFT:                 time.Duration(record.TimeToFirstByteMs) * time.Millisecond,
			Failed:               record.Failed,
			Failure: pluginapi.UsageFailure{
				StatusCode: record.Fail.StatusCode,
				Body:       record.Fail.Body,
			},
			Detail:          pluginUsageDetail(record, responseServiceTier),
			ResponseHeaders: cloneHeader(record.ResponseHeaders),
		},
	)
}

func usageDeliveryContext(host *Host, requestCtx context.Context) (context.Context, context.CancelFunc) {
	if requestCtx == nil {
		requestCtx = context.Background()
	} else {
		requestCtx = context.WithoutCancel(requestCtx)
	}
	deliveryCtx, cancelDelivery := context.WithTimeout(requestCtx, pluginUsageDeliveryTimeout)
	if host == nil || host.shutdownContext == nil {
		return deliveryCtx, cancelDelivery
	}
	stopShutdownCancellation := context.AfterFunc(host.shutdownContext, cancelDelivery)
	return deliveryCtx, func() {
		stopShutdownCancellation()
		cancelDelivery()
	}
}

func (a *thinkingAdapter) Apply(body []byte, config thinking.Config, modelInfo *registry.ModelInfo) (
	out []byte,
	err error,
) {
	if a == nil || a.applier == nil || a.host == nil || a.host.isPluginFused(a.pluginID) {
		return bytes.Clone(body), nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "ThinkingApplier.ApplyThinking", recovered)
			out = bytes.Clone(body)
			err = nil
		}
	}()
	resp, errApply := a.applier.ApplyThinking(
		context.Background(), pluginapi.ThinkingApplyRequest{
			Provider: a.provider,
			Model:    registryModelInfoToPluginModelInfo(modelInfo),
			Config: pluginapi.ThinkingConfig{
				Mode:   config.Mode.String(),
				Budget: config.Budget,
				Level:  string(config.Level),
			},
			Body: bytes.Clone(body),
		},
	)
	if errApply != nil || len(resp.Body) == 0 {
		return bytes.Clone(body), nil
	}
	return bytes.Clone(resp.Body), nil
}

func (h *Host) NormalizeRequest(
	ctx context.Context,
	from, to sdktranslator.Format,
	model string,
	body []byte,
	stream bool,
) []byte {
	current := bytes.Clone(body)
	for _, record := range h.activeRecords() {
		if h.isPluginFused(record.id) || record.plugin.Capabilities.RequestNormalizer == nil {
			continue
		}
		if normalized, ok := h.callRequestNormalizer(ctx, record, from, to, model, current, stream); ok {
			current = normalized
		}
	}
	return current
}

func (h *Host) TranslateRequest(
	ctx context.Context,
	from, to sdktranslator.Format,
	model string,
	body []byte,
	stream bool,
) ([]byte, bool) {
	for _, record := range h.activeRecords() {
		if h.isPluginFused(record.id) || record.plugin.Capabilities.RequestTranslator == nil {
			continue
		}
		if translated, ok := h.callRequestTranslator(ctx, record, from, to, model, body, stream); ok {
			return translated, true
		}
	}
	return bytes.Clone(body), false
}

func (h *Host) NormalizeResponseBefore(
	ctx context.Context,
	from, to sdktranslator.Format,
	model string,
	originalRequestRawJSON, requestRawJSON, body []byte,
	stream bool,
) []byte {
	current := bytes.Clone(body)
	for _, record := range h.activeRecords() {
		normalizer := record.plugin.Capabilities.ResponseBeforeTranslator
		if h.isPluginFused(record.id) || normalizer == nil {
			continue
		}
		if normalized, ok := h.callResponseNormalizer(
			ctx, record.id, "ResponseBeforeTranslator.NormalizeResponse", normalizer, from, to, model,
			originalRequestRawJSON, requestRawJSON, current, stream,
		); ok {
			current = normalized
		}
	}
	return current
}

func (h *Host) TranslateResponse(
	ctx context.Context,
	from, to sdktranslator.Format,
	model string,
	originalRequestRawJSON, requestRawJSON, body []byte,
	stream bool,
) ([]byte, bool) {
	for _, record := range h.activeRecords() {
		translator := record.plugin.Capabilities.ResponseTranslator
		if h.isPluginFused(record.id) || translator == nil {
			continue
		}
		if translated, ok := h.callResponseTranslator(
			ctx, record.id, translator, from, to, model, originalRequestRawJSON, requestRawJSON, body, stream,
		); ok {
			return translated, true
		}
	}
	return bytes.Clone(body), false
}

func (h *Host) NormalizeResponseAfter(
	ctx context.Context,
	from, to sdktranslator.Format,
	model string,
	originalRequestRawJSON, requestRawJSON, body []byte,
	stream bool,
) []byte {
	current := bytes.Clone(body)
	for _, record := range h.activeRecords() {
		normalizer := record.plugin.Capabilities.ResponseAfterTranslator
		if h.isPluginFused(record.id) || normalizer == nil {
			continue
		}
		if normalized, ok := h.callResponseNormalizer(
			ctx, record.id, "ResponseAfterTranslator.NormalizeResponse", normalizer, from, to, model,
			originalRequestRawJSON, requestRawJSON, current, stream,
		); ok {
			current = normalized
		}
	}
	return current
}

func (h *Host) callRequestNormalizer(
	ctx context.Context,
	record capabilityRecord,
	from, to sdktranslator.Format,
	model string,
	body []byte,
	stream bool,
) (out []byte, ok bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "RequestNormalizer.NormalizeRequest", recovered)
			out = nil
			ok = false
		}
	}()
	resp, errNormalizeRequest := record.plugin.Capabilities.RequestNormalizer.NormalizeRequest(
		ctx, pluginapi.RequestTransformRequest{
			FromFormat: from.String(),
			ToFormat:   to.String(),
			Model:      model,
			Stream:     stream,
			Body:       bytes.Clone(body),
		},
	)
	if errNormalizeRequest != nil || len(resp.Body) == 0 {
		return nil, false
	}
	return bytes.Clone(resp.Body), true
}

func (h *Host) callRequestTranslator(
	ctx context.Context,
	record capabilityRecord,
	from, to sdktranslator.Format,
	model string,
	body []byte,
	stream bool,
) (out []byte, ok bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "RequestTranslator.TranslateRequest", recovered)
			out = nil
			ok = false
		}
	}()
	resp, errTranslateRequest := record.plugin.Capabilities.RequestTranslator.TranslateRequest(
		ctx, pluginapi.RequestTransformRequest{
			FromFormat: from.String(),
			ToFormat:   to.String(),
			Model:      model,
			Stream:     stream,
			Body:       bytes.Clone(body),
		},
	)
	if errTranslateRequest != nil || len(resp.Body) == 0 {
		return nil, false
	}
	return bytes.Clone(resp.Body), true
}

func (h *Host) callResponseNormalizer(
	ctx context.Context,
	pluginID, method string,
	normalizer pluginapi.ResponseNormalizer,
	from, to sdktranslator.Format,
	model string,
	originalRequestRawJSON, requestRawJSON, body []byte,
	stream bool,
) (out []byte, ok bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(pluginID, method, recovered)
			out = nil
			ok = false
		}
	}()
	resp, errNormalizeResponse := normalizer.NormalizeResponse(
		ctx, pluginapi.ResponseTransformRequest{
			FromFormat:        from.String(),
			ToFormat:          to.String(),
			Model:             model,
			Stream:            stream,
			OriginalRequest:   bytes.Clone(originalRequestRawJSON),
			TranslatedRequest: bytes.Clone(requestRawJSON),
			Body:              bytes.Clone(body),
		},
	)
	if errNormalizeResponse != nil || len(resp.Body) == 0 {
		return nil, false
	}
	return bytes.Clone(resp.Body), true
}

func (h *Host) callResponseTranslator(
	ctx context.Context,
	pluginID string,
	translator pluginapi.ResponseTranslator,
	from, to sdktranslator.Format,
	model string,
	originalRequestRawJSON, requestRawJSON, body []byte,
	stream bool,
) (out []byte, ok bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(pluginID, "ResponseTranslator.TranslateResponse", recovered)
			out = nil
			ok = false
		}
	}()
	resp, errTranslateResponse := translator.TranslateResponse(
		ctx, pluginapi.ResponseTransformRequest{
			FromFormat:        from.String(),
			ToFormat:          to.String(),
			Model:             model,
			Stream:            stream,
			OriginalRequest:   bytes.Clone(originalRequestRawJSON),
			TranslatedRequest: bytes.Clone(requestRawJSON),
			Body:              bytes.Clone(body),
		},
	)
	if errTranslateResponse != nil || len(resp.Body) == 0 {
		return nil, false
	}
	return bytes.Clone(resp.Body), true
}

func buildExecutorRequest(
	host *Host,
	provider string,
	auth *coreauth.Auth,
	req coreexecutor.Request,
	opts coreexecutor.Options,
) pluginapi.ExecutorRequest {
	return pluginapi.ExecutorRequest{
		AuthID:          authID(auth),
		AuthProvider:    authProvider(auth),
		Model:           req.Model,
		Format:          req.Format.String(),
		Stream:          opts.Stream,
		Alt:             opts.Alt,
		Headers:         cloneHeader(opts.Headers),
		Query:           cloneValues(opts.Query),
		OriginalRequest: bytes.Clone(opts.OriginalRequest),
		SourceFormat:    opts.SourceFormat.String(),
		Payload:         bytes.Clone(req.Payload),
		Metadata:        mergeExecutorMetadata(req.Metadata, opts.Metadata),
		StorageJSON:     storageJSONFromAuth(auth),
		AuthMetadata:    cloneAnyMap(authMetadata(auth)),
		AuthAttributes:  authAttributes(auth),
		HTTPClient:      host.newHTTPClientWithProxy(auth, opts.ProxyURL, provider),
	}
}

func storageJSONFromAuth(auth *coreauth.Auth) []byte {
	if auth == nil {
		return nil
	}
	if rawProvider, okRaw := auth.Storage.(interface{ RawJSON() []byte }); okRaw {
		return bytes.Clone(rawProvider.RawJSON())
	}
	if len(auth.Metadata) == 0 {
		return nil
	}
	data, errMarshal := json.Marshal(auth.Metadata)
	if errMarshal != nil {
		return nil
	}
	return data
}

func authAttributes(auth *coreauth.Auth) map[string]string {
	if auth == nil {
		return nil
	}
	return cloneStringMap(auth.Attributes)
}

func mergeExecutorMetadata(reqMetadata, optsMetadata map[string]any) map[string]any {
	if len(reqMetadata) == 0 && len(optsMetadata) == 0 {
		return nil
	}
	merged := make(map[string]any, len(reqMetadata)+len(optsMetadata))
	maps.Copy(merged, reqMetadata)
	maps.Copy(merged, optsMetadata)
	return merged
}

func mapExecutorStreamChunks(
	ctx context.Context,
	in <-chan pluginapi.ExecutorStreamChunk,
) <-chan coreexecutor.StreamChunk {
	if ctx == nil {
		ctx = context.Background()
	}
	out := make(chan coreexecutor.StreamChunk)
	if in == nil {
		close(out)
		return out
	}
	go func() {
		defer close(out)
		for {
			var mapped coreexecutor.StreamChunk
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-in:
				if !ok {
					return
				}
				mapped = coreexecutor.StreamChunk{
					Payload: bytes.Clone(chunk.Payload),
					Err:     chunk.Err,
				}
			}
			select {
			case <-ctx.Done():
				return
			case out <- mapped:
			}
		}
	}()
	return out
}

func readAndRestoreRequestBody(r *http.Request) ([]byte, error) {
	if r == nil || r.Body == nil {
		return nil, nil
	}
	if r.ContentLength > maxPluginRequestBodyBytes {
		return nil, &http.MaxBytesError{Limit: maxPluginRequestBodyBytes}
	}
	original := r.Body
	body, err := io.ReadAll(io.LimitReader(original, maxPluginRequestBodyBytes+1))
	if err != nil || len(body) > maxPluginRequestBodyBytes {
		r.Body = &pluginRequestBody{Reader: io.MultiReader(bytes.NewReader(body), original), Closer: original}
		if err != nil {
			return nil, err
		}
		return nil, &http.MaxBytesError{Limit: maxPluginRequestBodyBytes}
	}
	closer := io.Closer(original)
	if replay, ok := original.(*pluginRequestBody); ok {
		closer = replay.Closer
	}
	r.Body = &pluginRequestBody{Reader: bytes.NewReader(body), Closer: closer}
	return body, nil
}

type pluginRequestBody struct {
	io.Reader
	io.Closer
}

func authID(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return auth.ID
}

func authProvider(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return auth.Provider
}

func authMetadata(auth *coreauth.Auth) map[string]any {
	if auth == nil {
		return nil
	}
	return auth.Metadata
}

func cloneHeader(in http.Header) http.Header {
	if len(in) == 0 {
		return nil
	}
	out := make(http.Header, len(in))
	for key, values := range in {
		out[key] = append([]string(nil), values...)
	}
	return out
}

func mergeHeaders(current, updates http.Header, clear []string) http.Header {
	out := cloneHeader(current)
	if out == nil {
		out = make(http.Header)
	}
	for _, key := range clear {
		out.Del(key)
	}
	for key, values := range updates {
		out.Del(key)
		for _, value := range values {
			out.Add(key, value)
		}
	}
	return out
}

func cloneByteSlices(in [][]byte) [][]byte {
	if len(in) == 0 {
		return nil
	}
	out := make([][]byte, 0, len(in))
	for _, item := range in {
		out = append(out, bytes.Clone(item))
	}
	return out
}

func cloneValues(in url.Values) url.Values {
	if len(in) == 0 {
		return nil
	}
	out := make(url.Values, len(in))
	for key, values := range in {
		out[key] = append([]string(nil), values...)
	}
	return out
}

func cloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	return out
}

func cloneInterceptorMetadata(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	visited := make(map[metadataCloneVisit]reflect.Value)
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = cloneInterceptorMetadataAny(reflect.ValueOf(value), visited)
	}
	return out
}

type metadataCloneVisit struct {
	typ    reflect.Type
	ptr    uintptr
	length int
}

func cloneInterceptorMetadataAny(value reflect.Value, visited map[metadataCloneVisit]reflect.Value) any {
	cloned := cloneInterceptorMetadataReflectValue(value, visited)
	if !cloned.IsValid() {
		return nil
	}
	return cloned.Interface()
}

func cloneInterceptorMetadataReflectValue(
	value reflect.Value,
	visited map[metadataCloneVisit]reflect.Value,
) reflect.Value {
	if !value.IsValid() {
		return reflect.Value{}
	}

	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		return cloneInterceptorMetadataReflectValue(value.Elem(), visited)
	case reflect.Pointer:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		visit := metadataCloneVisit{typ: value.Type(), ptr: value.Pointer()}
		if existing, okExisting := visited[visit]; okExisting {
			return existing
		}
		out := reflect.New(value.Type().Elem())
		visited[visit] = out
		clonedElem := cloneInterceptorMetadataReflectValue(value.Elem(), visited)
		if clonedElem.IsValid() {
			outElem := out.Elem()
			if clonedElem.Type().AssignableTo(outElem.Type()) {
				outElem.Set(clonedElem)
			} else if clonedElem.Type().ConvertibleTo(outElem.Type()) {
				outElem.Set(clonedElem.Convert(outElem.Type()))
			}
		}
		return out
	case reflect.Map:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		visit := metadataCloneVisit{typ: value.Type(), ptr: value.Pointer()}
		if existing, okExisting := visited[visit]; okExisting {
			return existing
		}
		out := reflect.MakeMapWithSize(value.Type(), value.Len())
		visited[visit] = out
		iter := value.MapRange()
		for iter.Next() {
			keyValue := adaptClonedValue(iter.Key(), cloneInterceptorMetadataReflectValue(iter.Key(), visited))
			valValue := adaptClonedValue(
				iter.Value(),
				cloneInterceptorMetadataReflectValue(iter.Value(), visited),
			)
			out.SetMapIndex(keyValue, valValue)
		}
		return out
	case reflect.Slice:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		if value.Type().Elem().Kind() == reflect.Uint8 {
			out := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
			reflect.Copy(out, value)
			return out
		}
		visit := metadataCloneVisit{typ: value.Type(), ptr: value.Pointer(), length: value.Len()}
		if existing, okExisting := visited[visit]; okExisting {
			return existing
		}
		out := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		visited[visit] = out
		for i := 0; i < value.Len(); i++ {
			clonedItem := cloneInterceptorMetadataReflectValue(value.Index(i), visited)
			if !clonedItem.IsValid() {
				continue
			}
			out.Index(i).Set(adaptClonedValue(value.Index(i), clonedItem))
		}
		return out
	case reflect.Array:
		out := reflect.New(value.Type()).Elem()
		for i := 0; i < value.Len(); i++ {
			clonedItem := cloneInterceptorMetadataReflectValue(value.Index(i), visited)
			if !clonedItem.IsValid() {
				continue
			}
			out.Index(i).Set(adaptClonedValue(value.Index(i), clonedItem))
		}
		return out
	case reflect.Struct:
		out := reflect.New(value.Type()).Elem()
		// Preserve unexported fields and deep-clone exported fields on a best-effort basis.
		out.Set(value)
		for i := 0; i < value.NumField(); i++ {
			field := value.Field(i)
			if !out.Field(i).CanSet() {
				continue
			}
			fieldClone := cloneInterceptorMetadataReflectValue(field, visited)
			if !fieldClone.IsValid() {
				continue
			}
			out.Field(i).Set(adaptClonedValue(field, fieldClone))
		}
		return out
	default:
		return value
	}
}

func adaptClonedValue(original, cloned reflect.Value) reflect.Value {
	if !cloned.IsValid() {
		return original
	}
	if cloned.Type().AssignableTo(original.Type()) {
		return cloned
	}
	if cloned.Type().ConvertibleTo(original.Type()) {
		return cloned.Convert(original.Type())
	}
	return original
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}
