package openai

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (h *ResponsesAPIHandler) shouldHandleResponsesWebsocketPrewarmLocally(
	c *gin.Context, rawJSON, lastRequest []byte, pinnedID string, nativeContinuation bool,
) bool {
	generate := gjson.GetBytes(rawJSON, "generate")
	if !generate.Exists() || generate.Bool() ||
		strings.TrimSpace(gjson.GetBytes(rawJSON, "type").Str) != wsRequestTypeCreate {
		return false
	}
	if generate.Type != gjson.False || h == nil || h.BaseAPIHandler == nil || h.AuthManager == nil {
		return true
	}
	if h.AuthManager.HomeEnabled() {
		return !nativeContinuation
	}
	model := strings.TrimSpace(gjson.GetBytes(rawJSON, "model").Str)
	if model == "" {
		model = strings.TrimSpace(gjson.GetBytes(lastRequest, "model").Str)
	}
	var key string
	if raw, ok := c.Get("apiKey"); ok {
		key = strings.TrimSpace(fmt.Sprint(raw))
	}
	// A mixed pool may select an HTTP or plugin executor that ignores generate:false.
	route := h.PreviewAPIKeyRoute(key, h.HandlerType(), model, false)
	if len(route.Providers) != 1 || (route.Providers[0] != "codex" && route.Providers[0] != "xai") {
		return true
	}
	provider := route.Providers[0]
	executor, _ := h.AuthManager.Executor(provider)
	if _, native := coreauth.ExecutorCapability[interface{ UpstreamDisconnectChan(string) <-chan error }](
		executor,
	); !native {
		return true
	}
	registryID := route.RegistryID()
	found := false
	for _, candidate := range registry.GetGlobalRegistry().ModelRoutes(registryID, time.Now()) {
		if candidate.Provider != provider || candidate.State != registry.ModelClientAvailable ||
			pinnedID != "" && candidate.ID != pinnedID {
			continue
		}
		auth, ok := h.AuthManager.GetByID(candidate.ID)
		if !ok || auth.Disabled || auth.Status == coreauth.StatusDisabled ||
			!responsesWebsocketAuthUsesUpstreamWebsocket(auth) {
			return true
		}
		found = true
	}
	return !found
}

func writeResponsesWebsocketSyntheticPrewarm(
	c *gin.Context,
	writer *responsesWebsocketWriter,
	requestJSON []byte,
	wsTimelineLog *websocketTimelineRecorder,
	sessionID string,
) (string, error) {
	payloads, errPayloads := syntheticResponsesWebsocketPrewarmPayloads(requestJSON)
	if errPayloads != nil {
		return "", errPayloads
	}
	for _, payload := range payloads {
		markAPIResponseTimestamp(c)
		if errWrite := writer.writeText(payload); errWrite != nil {
			log.Warnf(
				"responses websocket: downstream_out write failed id=%s event=%s error=%v",
				sessionID,
				websocketPayloadEventType(payload),
				errWrite,
			)
			return "", errWrite
		}
		appendWebsocketEvent(wsTimelineLog, "response", payload)
		log.Debugf(
			"responses websocket: downstream_out id=%s type=%d event=%s",
			sessionID,
			websocket.TextMessage,
			websocketPayloadEventType(payload),
		)
	}
	return gjson.GetBytes(payloads[0], "response.id").String(), nil
}

// A synthetic warm-up acknowledges input that never reached the upstream.
// Materialize that input before compacted-history detection can treat the
// remaining client delta as a complete replacement transcript.
func normalizeResponsesWebsocketPrewarmFollowup(
	rawJSON []byte,
	warmupRequest []byte,
) ([]byte, []byte, *handlers.ErrorMessage) {
	requestType := strings.TrimSpace(gjson.GetBytes(rawJSON, "type").String())
	if requestType != wsRequestTypeCreate && requestType != wsRequestTypeAppend {
		return nil, warmupRequest, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("unsupported websocket request type: %s", requestType),
		}
	}
	input := gjson.GetBytes(rawJSON, "input")
	if !input.IsArray() {
		return nil, warmupRequest, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("websocket request requires array field: input"),
		}
	}
	merged, errMerge := mergeResponsesWebsocketInput(warmupRequest, []byte("[]"), input.Raw)
	if errMerge != nil {
		return nil, warmupRequest, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      errMerge,
		}
	}
	normalized := normalizeResponseTranscriptReplacement(rawJSON, warmupRequest)
	var errSet error
	normalized, errSet = sjson.SetRawBytes(normalized, "input", merged)
	if errSet != nil {
		return nil, warmupRequest, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      errSet,
		}
	}
	return normalized, normalized, nil
}

func syntheticResponsesWebsocketPrewarmPayloads(requestJSON []byte) ([][]byte, error) {
	responseID := "resp_prewarm_" + uuid.NewString()
	createdAt := time.Now().Unix()
	modelName := strings.TrimSpace(gjson.GetBytes(requestJSON, "model").String())

	payloads := [][]byte{
		[]byte(`{"type":"response.created","sequence_number":0,"response":{"id":"","object":"response",` +
			`"created_at":0,"status":"in_progress","background":false,"error":null,"output":[]}}`),
		[]byte(`{"type":"response.done","sequence_number":1,"response":{"id":"","object":"response",` +
			`"created_at":0,"status":"completed","background":false,"error":null,"output":[],"usage":{` +
			`"input_tokens":0,"input_tokens_details":{"cached_tokens":0},"output_tokens":0,` +
			`"output_tokens_details":{"reasoning_tokens":0},"total_tokens":0}}}`),
	}
	for i, payload := range payloads {
		payload, errSet := sjson.SetBytes(payload, "response.id", responseID)
		if errSet != nil {
			return nil, errSet
		}
		payload, errSet = sjson.SetBytes(payload, "response.created_at", createdAt)
		if errSet != nil {
			return nil, errSet
		}
		if modelName != "" {
			payload, errSet = sjson.SetBytes(payload, "response.model", modelName)
			if errSet != nil {
				return nil, errSet
			}
		}
		payloads[i] = payload
	}
	return payloads, nil
}
