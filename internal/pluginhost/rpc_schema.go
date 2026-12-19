package pluginhost

import (
	"encoding/json"
	"net/http"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

type rpcLifecycleRequest struct {
	ConfigYAML         []byte `json:"config_yaml"`
	SchemaVersion      uint32 `json:"schema_version"`
	MultiAuthProviders bool   `json:"multi_auth_providers,omitempty"`
}

type rpcRegistration struct {
	SchemaVersion uint32             `json:"schema_version"`
	Metadata      pluginapi.Metadata `json:"metadata"`
	Capabilities  rpcCapabilities    `json:"capabilities"`
}

type rpcCapabilities struct {
	ModelRegistrar                bool                         `json:"model_registrar"`
	ModelProvider                 bool                         `json:"model_provider"`
	AuthProvider                  bool                         `json:"auth_provider"`
	FrontendAuthProvider          bool                         `json:"frontend_auth_provider"`
	FrontendAuthProviderExclusive bool                         `json:"frontend_auth_provider_exclusive"`
	FrontendAuthProviderOmitBody  bool                         `json:"frontend_auth_provider_omit_body,omitempty"`
	FrontendAuthOmitBody          bool                         `json:"frontend_auth_omit_body,omitempty"`
	Scheduler                     bool                         `json:"scheduler"`
	SchedulerAcrossPriorities     bool                         `json:"scheduler_across_priorities,omitempty"`
	Executor                      bool                         `json:"executor"`
	ExecutorModelScope            pluginapi.ExecutorModelScope `json:"executor_model_scope"`
	ExecutorInputFormats          []string                     `json:"executor_input_formats,omitempty"`
	ExecutorOutputFormats         []string                     `json:"executor_output_formats,omitempty"`
	RequestTranslator             bool                         `json:"request_translator"`
	RequestNormalizer             bool                         `json:"request_normalizer"`

	RequestInterceptor               bool `json:"request_interceptor"`
	RequestInterceptorOmitBodyBefore bool `json:"request_interceptor_omit_body_before,omitempty"`
	RequestInterceptorOmitBodyAfter  bool `json:"request_interceptor_omit_body_after,omitempty"`
	RequiresRawBodyBefore            bool `json:"request_interceptor_patch_body_before,omitempty"`
	RequiresRawBodyAfter             bool `json:"request_interceptor_patch_body_after,omitempty"`

	RequestLifecyclePlugin    bool `json:"request_lifecycle_plugin"`
	ResponseTranslator        bool `json:"response_translator"`
	ResponseBeforeTranslator  bool `json:"response_before_translator"`
	ResponseAfterTranslator   bool `json:"response_after_translator"`
	ResponseInterceptor       bool `json:"response_interceptor"`
	StreamChunkInterceptor    bool `json:"response_stream_interceptor"`
	WebSocketResponseObserver bool `json:"websocket_response_observer"`
	ThinkingApplier           bool `json:"thinking_applier"`
	UsagePlugin               bool `json:"usage_plugin"`
	CommandLinePlugin         bool `json:"command_line_plugin"`
	ManagementAPI             bool `json:"management_api"`
	QuotaProvider             bool `json:"quota_provider"`

	ResponseInterceptorOmitRequestBodies     bool `json:"response_interceptor_omit_request_bodies,omitempty"`
	StreamChunkOmitRequestBodiesOnHeaderInit bool `json:"stream_chunk_omit_request_bodies_on_header_init,omitempty"`
	CompactionProvider                       bool `json:"compaction_provider,omitempty"`
}

type rpcIdentifierResponse struct {
	Identifier          string                        `json:"identifier"`
	Identifiers         []string                      `json:"identifiers,omitempty"`
	CredentialProviders []string                      `json:"credential_providers,omitempty"`
	Entries             []pluginapi.AuthProviderEntry `json:"entries,omitempty"`
}

type rpcExecutorStreamResponse struct {
	Headers           http.Header                     `json:"headers,omitempty"`
	Chunks            []pluginapi.ExecutorStreamChunk `json:"chunks,omitempty"`
	Attribution       *pluginapi.UsageAttribution     `json:"attribution,omitempty"`
	UsageMeasurements []pluginapi.UsageMeasurement    `json:"usage_measurements,omitempty"`
}

type rpcAuthLoginStartRequest struct {
	pluginapi.AuthLoginStartRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcAuthLoginPollRequest struct {
	pluginapi.AuthLoginPollRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcAuthRefreshRequest struct {
	pluginapi.AuthRefreshRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcAuthModelRequest struct {
	pluginapi.AuthModelRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcExecutorRequest struct {
	pluginapi.ExecutorRequest
	StreamID       string `json:"stream_id,omitempty"`
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcExecutorHTTPRequest struct {
	pluginapi.ExecutorHTTPRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcRequestInterceptRequest struct {
	pluginapi.RequestInterceptRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcRequestCompletion struct {
	pluginapi.RequestCompletion
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcResponseInterceptRequest struct {
	pluginapi.ResponseInterceptRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcStreamChunkInterceptRequest struct {
	pluginapi.StreamChunkInterceptRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcWebSocketResponseEvent struct {
	pluginapi.WebSocketResponseEvent
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcThinkingApplyRequest struct {
	pluginapi.ThinkingApplyRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcManagementRequest struct {
	pluginapi.ManagementRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcManagementRegistrationResponse struct {
	Routes    []pluginapi.ManagementRoute `json:"routes,omitempty"`
	Resources []pluginapi.ResourceRoute   `json:"resources,omitempty"`
}

type rpcQuotaFetchRequest struct {
	pluginapi.QuotaFetchRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcQuotaResetRequest struct {
	pluginapi.QuotaResetRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcEmptyResponse struct{}

func rpcCapabilitiesFromPlugin(plugin pluginapi.Plugin) rpcCapabilities {
	caps := plugin.Capabilities
	return rpcCapabilities{
		ModelRegistrar:                   caps.ModelRegistrar != nil,
		ModelProvider:                    caps.ModelProvider != nil,
		AuthProvider:                     caps.AuthProvider != nil || len(caps.AuthProviders) > 0,
		FrontendAuthProvider:             caps.FrontendAuthProvider != nil,
		FrontendAuthProviderExclusive:    caps.FrontendAuthProvider != nil && caps.FrontendAuthProviderExclusive,
		FrontendAuthProviderOmitBody:     caps.FrontendAuthProviderOmitBody || caps.FrontendAuthOmitBody,
		RequestInterceptorOmitBodyBefore: caps.RequestInterceptorOmitBodyBefore,
		RequestInterceptorOmitBodyAfter:  caps.RequestInterceptorOmitBodyAfter,
		Scheduler:                        caps.Scheduler != nil,
		SchedulerAcrossPriorities:        schedulerWantsAcrossPriorities(caps),
		Executor:                         caps.Executor != nil,
		ExecutorModelScope:               normalizedExecutorModelScope(caps),
		ExecutorInputFormats:             append([]string(nil), caps.ExecutorInputFormats...),
		ExecutorOutputFormats:            append([]string(nil), caps.ExecutorOutputFormats...),
		RequestTranslator:                caps.RequestTranslator != nil,
		RequestNormalizer:                caps.RequestNormalizer != nil,
		RequestInterceptor:               caps.RequestInterceptor != nil,
		RequestLifecyclePlugin:           caps.RequestLifecyclePlugin != nil,
		ResponseTranslator:               caps.ResponseTranslator != nil,
		ResponseBeforeTranslator:         caps.ResponseBeforeTranslator != nil,
		ResponseAfterTranslator:          caps.ResponseAfterTranslator != nil,
		ResponseInterceptor:              caps.ResponseInterceptor != nil,
		StreamChunkInterceptor:           caps.StreamChunkInterceptor != nil,

		ResponseInterceptorOmitRequestBodies:     omitResponseRequestBodies(caps),
		StreamChunkOmitRequestBodiesOnHeaderInit: omitStreamHeaderRequestBodies(caps),

		WebSocketResponseObserver: caps.WebSocketResponseObserver != nil,
		ThinkingApplier:           caps.ThinkingApplier != nil,
		UsagePlugin:               caps.UsagePlugin != nil,
		CommandLinePlugin:         caps.CommandLinePlugin != nil,
		ManagementAPI:             caps.ManagementAPI != nil,
		QuotaProvider:             caps.QuotaProvider != nil,
	}
}

func omitResponseRequestBodies(caps pluginapi.Capabilities) bool {
	opt, ok := caps.ResponseInterceptor.(interface{ ResponseInterceptorWantsOmitRequestBodies() bool })
	return caps.ResponseInterceptor != nil && (caps.ResponseInterceptorOmitRequestBodies ||
		ok && opt.ResponseInterceptorWantsOmitRequestBodies())
}

func omitStreamHeaderRequestBodies(caps pluginapi.Capabilities) bool {
	opt, ok := caps.StreamChunkInterceptor.(interface {
		StreamChunkInterceptorWantsOmitRequestBodiesOnHeaderInit() bool
	})
	return caps.StreamChunkInterceptor != nil && (caps.StreamChunkOmitRequestBodiesOnHeaderInit ||
		ok && opt.StreamChunkInterceptorWantsOmitRequestBodiesOnHeaderInit())
}

func schedulerWantsAcrossPriorities(caps pluginapi.Capabilities) bool {
	if caps.Scheduler == nil {
		return false
	}
	if caps.SchedulerAcrossPriorities {
		return true
	}
	if scheduler, ok := caps.Scheduler.(interface{ SchedulerWantsAcrossPriorities() bool }); ok {
		return scheduler.SchedulerWantsAcrossPriorities()
	}
	return false
}

func marshalRPCResult(v any) ([]byte, error) {
	result, errMarshal := json.Marshal(v)
	if errMarshal != nil {
		return nil, errMarshal
	}
	return marshalRPCEnvelope(result)
}
