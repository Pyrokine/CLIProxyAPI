package api

import (
	"context"
	"reflect"
	"slices"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginhost"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

// WithPluginInterceptorHost replaces inference interception at server construction.
func WithPluginInterceptorHost(host handlers.PluginInterceptorHost) ServerOption {
	return func(cfg *serverOptionConfig) { cfg.interceptorHost = host }
}

// The built-in host still receives completion and WebSocket callbacks.
type embeddedInterceptorHost struct {
	*pluginhost.Host
	primary handlers.PluginInterceptorHost
}

func resolveInterceptorHost(
	builtin *pluginhost.Host,
	primary handlers.PluginInterceptorHost,
) handlers.PluginInterceptorHost {
	if primary != nil {
		value := reflect.ValueOf(primary)
		nilable := []reflect.Kind{
			reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice,
		}
		if slices.Contains(nilable, value.Kind()) && value.IsNil() {
			primary = nil
		}
	}
	if primary != nil {
		return &embeddedInterceptorHost{Host: builtin, primary: primary}
	}
	if builtin != nil {
		return builtin
	}
	return nil
}

func (h *embeddedInterceptorHost) InterceptRequestBeforeAuth(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
) pluginapi.RequestInterceptResponse {
	return h.primary.InterceptRequestBeforeAuth(ctx, req)
}

func (h *embeddedInterceptorHost) InterceptRequestAfterAuth(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
) pluginapi.RequestInterceptResponse {
	return h.primary.InterceptRequestAfterAuth(ctx, req)
}

func (h *embeddedInterceptorHost) InterceptResponse(
	ctx context.Context,
	req pluginapi.ResponseInterceptRequest,
) pluginapi.ResponseInterceptResponse {
	return h.primary.InterceptResponse(ctx, req)
}

func (h *embeddedInterceptorHost) InterceptStreamChunk(
	ctx context.Context,
	req pluginapi.StreamChunkInterceptRequest,
) pluginapi.StreamChunkInterceptResponse {
	return h.primary.InterceptStreamChunk(ctx, req)
}

func (h *embeddedInterceptorHost) InterceptRequestBeforeAuthExcept(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
	skip string,
) pluginapi.RequestInterceptResponse {
	if host, ok := h.primary.(interface {
		InterceptRequestBeforeAuthExcept(
			context.Context,
			pluginapi.RequestInterceptRequest,
			string,
		) pluginapi.RequestInterceptResponse
	}); ok {
		return host.InterceptRequestBeforeAuthExcept(ctx, req, skip)
	}
	return h.InterceptRequestBeforeAuth(ctx, req)
}

func (h *embeddedInterceptorHost) InterceptRequestAfterAuthExcept(
	ctx context.Context,
	req pluginapi.RequestInterceptRequest,
	skip string,
) pluginapi.RequestInterceptResponse {
	if host, ok := h.primary.(interface {
		InterceptRequestAfterAuthExcept(
			context.Context,
			pluginapi.RequestInterceptRequest,
			string,
		) pluginapi.RequestInterceptResponse
	}); ok {
		return host.InterceptRequestAfterAuthExcept(ctx, req, skip)
	}
	return h.InterceptRequestAfterAuth(ctx, req)
}

type responseSkipHost interface {
	InterceptResponseExcept(
		context.Context,
		pluginapi.ResponseInterceptRequest,
		string,
	) pluginapi.ResponseInterceptResponse
}

func (h *embeddedInterceptorHost) InterceptResponseExcept(
	ctx context.Context,
	req pluginapi.ResponseInterceptRequest,
	skip string,
) pluginapi.ResponseInterceptResponse {
	if host, ok := h.primary.(responseSkipHost); ok {
		return host.InterceptResponseExcept(ctx, req, skip)
	}
	return h.InterceptResponse(ctx, req)
}

type streamSkipHost interface {
	InterceptStreamChunkExcept(
		context.Context,
		pluginapi.StreamChunkInterceptRequest,
		string,
	) pluginapi.StreamChunkInterceptResponse
}

func (h *embeddedInterceptorHost) InterceptStreamChunkExcept(
	ctx context.Context,
	req pluginapi.StreamChunkInterceptRequest,
	skip string,
) pluginapi.StreamChunkInterceptResponse {
	if host, ok := h.primary.(streamSkipHost); ok {
		return host.InterceptStreamChunkExcept(ctx, req, skip)
	}
	return h.InterceptStreamChunk(ctx, req)
}

func (h *embeddedInterceptorHost) HasRequestInterceptors() bool {
	detector, ok := h.primary.(interface{ HasRequestInterceptors() bool })
	return !ok || detector.HasRequestInterceptors()
}

func (h *embeddedInterceptorHost) IsolatesInterceptorRequestBodies() bool {
	policy, ok := h.primary.(interface{ IsolatesInterceptorRequestBodies() bool })
	return ok && policy.IsolatesInterceptorRequestBodies()
}

func (h *embeddedInterceptorHost) HasResponseInterceptors() bool {
	return h.HasResponseInterceptorsExcept("")
}

func (h *embeddedInterceptorHost) HasResponseInterceptorsExcept(skip string) bool {
	if scoped, ok := h.primary.(interface{ HasResponseInterceptorsExcept(string) bool }); ok {
		if _, canSkip := h.primary.(responseSkipHost); !canSkip {
			skip = ""
		}
		return scoped.HasResponseInterceptorsExcept(skip)
	}
	policy, ok := h.primary.(interface{ HasResponseInterceptors() bool })
	return !ok || policy.HasResponseInterceptors()
}

func (h *embeddedInterceptorHost) ResponseInterceptorIncludesRequestBody() bool {
	return h.ResponseInterceptorIncludesRequestBodyExcept("")
}

func (h *embeddedInterceptorHost) ResponseInterceptorIncludesRequestBodyExcept(skip string) bool {
	if scoped, ok := h.primary.(interface{ ResponseInterceptorIncludesRequestBodyExcept(string) bool }); ok {
		if _, canSkip := h.primary.(responseSkipHost); !canSkip {
			skip = ""
		}
		return scoped.ResponseInterceptorIncludesRequestBodyExcept(skip)
	}
	policy, ok := h.primary.(interface{ ResponseInterceptorIncludesRequestBody() bool })
	return !ok || policy.ResponseInterceptorIncludesRequestBody()
}

func (h *embeddedInterceptorHost) HasStreamInterceptors() bool {
	return h.HasStreamInterceptorsExcept("")
}

func (h *embeddedInterceptorHost) HasStreamInterceptorsExcept(skip string) bool {
	if scoped, ok := h.primary.(interface{ HasStreamInterceptorsExcept(string) bool }); ok {
		if _, canSkip := h.primary.(streamSkipHost); !canSkip {
			skip = ""
		}
		return scoped.HasStreamInterceptorsExcept(skip)
	}
	policy, ok := h.primary.(interface{ HasStreamInterceptors() bool })
	return !ok || policy.HasStreamInterceptors()
}

func (h *embeddedInterceptorHost) StreamChunkHeaderInitIncludesRequestBody() bool {
	return h.StreamChunkHeaderInitIncludesRequestBodyExcept("")
}

func (h *embeddedInterceptorHost) StreamChunkHeaderInitIncludesRequestBodyExcept(skip string) bool {
	if scoped, ok := h.primary.(interface{ StreamChunkHeaderInitIncludesRequestBodyExcept(string) bool }); ok {
		if _, canSkip := h.primary.(streamSkipHost); !canSkip {
			skip = ""
		}
		return scoped.StreamChunkHeaderInitIncludesRequestBodyExcept(skip)
	}
	policy, ok := h.primary.(interface{ StreamChunkHeaderInitIncludesRequestBody() bool })
	return !ok || policy.StreamChunkHeaderInitIncludesRequestBody()
}

func (h *embeddedInterceptorHost) StreamChunkPayloadIncludesRequestBody() bool {
	return h.StreamChunkPayloadIncludesRequestBodyExcept("")
}

func (h *embeddedInterceptorHost) StreamChunkPayloadIncludesRequestBodyExcept(skip string) bool {
	if scoped, ok := h.primary.(interface{ StreamChunkPayloadIncludesRequestBodyExcept(string) bool }); ok {
		if _, canSkip := h.primary.(streamSkipHost); !canSkip {
			skip = ""
		}
		return scoped.StreamChunkPayloadIncludesRequestBodyExcept(skip)
	}
	policy, ok := h.primary.(interface{ StreamChunkPayloadIncludesRequestBody() bool })
	return !ok || policy.StreamChunkPayloadIncludesRequestBody()
}

func (h *embeddedInterceptorHost) StreamChunkPayloadIncludesHistory() bool {
	policy, ok := h.primary.(interface{ StreamChunkPayloadIncludesHistory() bool })
	return !ok || policy.StreamChunkPayloadIncludesHistory()
}
