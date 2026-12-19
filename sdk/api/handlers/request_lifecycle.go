package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	"github.com/google/uuid"
)

type requestLifecycleHost interface {
	CompleteRequest(context.Context, pluginapi.RequestCompletion)
}

type requestLifecycleSkipHost interface {
	CompleteRequestExcept(context.Context, pluginapi.RequestCompletion, string)
}

type requestLifecycleTracker struct {
	once            sync.Once
	ctx             context.Context
	observationCtx  context.Context
	stopObservation context.CancelFunc
	host            PluginInterceptorHost
	skipPluginID    string
	callerScope     string
	completion      pluginapi.RequestCompletion
}

func newExecutionRequestID() string {
	return uuid.NewString()
}

func (h *BaseAPIHandler) newRequestLifecycleTracker(
	ctx context.Context,
	requestID,
	sourceFormat,
	model,
	requestedModel string,
	stream bool,
	metadata map[string]any,
	skipPluginID string,
) *requestLifecycleTracker {
	if requestID == "" {
		requestID = newExecutionRequestID()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callerScope, _ := ctx.Value(pluginCallerScopeContextKey{}).(string)
	if callerScope == "" && coreusage.APIKeyIdentityFromContext(ctx) != "" {
		callerScope = newExecutionRequestID()
	}
	observationCtx, stopObservation := context.WithCancel(ctx)
	return &requestLifecycleTracker{
		ctx:             ctx,
		observationCtx:  observationCtx,
		stopObservation: stopObservation,
		host:            h.interceptorHost(),
		skipPluginID:    skipPluginID,
		callerScope:     callerScope,
		completion: pluginapi.RequestCompletion{
			RequestID:      requestID,
			TraceID:        logging.GetRequestID(ctx),
			SourceFormat:   sourceFormat,
			Model:          model,
			RequestedModel: requestedModel,
			Stream:         stream,
			StartedAt:      time.Now(),
			Metadata:       metadata,
		},
	}
}

func (t *requestLifecycleTracker) requestID() string {
	if t == nil {
		return ""
	}
	return t.completion.RequestID
}

func (t *requestLifecycleTracker) scope() string {
	if t == nil {
		return ""
	}
	return t.callerScope
}

func (t *requestLifecycleTracker) traceID() string {
	if t == nil {
		return ""
	}
	return t.completion.TraceID
}

func (t *requestLifecycleTracker) complete(
	outcome pluginapi.RequestCompletionOutcome,
	statusCode int,
	err error,
) {
	if t == nil {
		return
	}
	t.once.Do(
		func() {
			if t.stopObservation != nil {
				t.stopObservation()
			}
			completion := t.completion
			completion.Metadata = pluginExecutionMetadata(completion.Metadata)
			completion.Outcome = outcome
			completion.StatusCode = statusCode
			completion.CompletedAt = time.Now()
			if err != nil {
				completion.Error = err.Error()
			}
			if t.skipPluginID != "" {
				if host, ok := t.host.(requestLifecycleSkipHost); ok {
					host.CompleteRequestExcept(t.ctx, completion, t.skipPluginID)
					return
				}
			}
			if host, ok := t.host.(requestLifecycleHost); ok {
				host.CompleteRequest(t.ctx, completion)
			}
		},
	)
}

func (t *requestLifecycleTracker) completeError(ctx context.Context, msg *ErrorMessage) {
	outcome := pluginapi.RequestCompletionFailed
	if msg != nil && msg.DirectResponse && (msg.Error == nil || isRequestTerminatedExecutionError(msg.Error)) {
		outcome = pluginapi.RequestCompletionRejected
	} else if ctx != nil && ctx.Err() != nil {
		outcome = pluginapi.RequestCompletionCanceled
	}
	statusCode := 0
	var err error
	if msg != nil {
		statusCode = msg.StatusCode
		err = msg.Error
	}
	if outcome == pluginapi.RequestCompletionCanceled {
		statusCode = 0
	}
	t.complete(outcome, statusCode, err)
}

func normalizedTerminationStatus(statusCode int) int {
	if statusCode < http.StatusOK || statusCode > 599 {
		return http.StatusForbidden
	}
	return statusCode
}

func requestTerminationError(resp pluginapi.RequestInterceptResponse) *ErrorMessage {
	return directTerminationError(resp.StatusCode, resp.ResponseHeaders, resp.ResponseBody, nil)
}

func directTerminationError(statusCode int, headers http.Header, body []byte, err error) *ErrorMessage {
	return &ErrorMessage{
		StatusCode:     normalizedTerminationStatus(statusCode),
		Error:          err,
		DirectResponse: true,
		Body:           cloneBytes(body),
		Headers:        cloneHeader(headers),
	}
}

func isRequestTerminatedExecutionError(err error) bool {
	var terminated *coreexecutor.RequestTerminatedError
	return errors.As(err, &terminated) && terminated != nil
}

func executionErrorMessage(err error) *ErrorMessage {
	if err == nil {
		return nil
	}
	var terminated *coreexecutor.RequestTerminatedError
	if errors.As(err, &terminated) && terminated != nil {
		return directTerminationError(
			terminated.StatusCode(),
			terminated.ResponseHeaders(),
			terminated.ResponseBody(),
			err,
		)
	}
	status := clienterror.HTTPStatusFromError(err)
	if status <= 0 {
		var authErr *coreauth.Error
		if errors.As(err, &authErr) && authErr != nil &&
			(authErr.Code == "auth_not_found" || authErr.Code == "auth_unavailable") {
			status = http.StatusServiceUnavailable
		} else {
			status = http.StatusInternalServerError
		}
	}
	var addon http.Header
	var upstream interface{ Headers() http.Header }
	if errors.As(err, &upstream) {
		addon = FilterUpstreamHeaders(upstream.Headers()).Clone()
	}
	if body, direct := clienterror.ResponseBodyFromError(err); direct && !coreauth.IsTerminalAuthError(err) &&
		!IsTerminalTOS(status, err) && !clienterror.IsUnauthorizedClient(status, err, "") {
		contentType := http.DetectContentType(body)
		if json.Valid(body) {
			contentType = "application/json"
		}
		return &ErrorMessage{
			StatusCode: status, Error: err, DirectResponse: true, Addon: addon,
			Body: cloneBytes(body), Headers: http.Header{"Content-Type": {contentType}},
		}
	}
	return &ErrorMessage{StatusCode: status, Error: err, Addon: addon}
}
