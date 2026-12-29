package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	internallogging "github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	wsRequestTypeCreate                   = "response.create"
	wsRequestTypeAppend                   = "response.append"
	wsEventTypeError                      = "error"
	wsEventTypeFailed                     = "response.failed"
	wsMaxMessageBytes                     = 10 << 20
	wsEventTypeCompleted                  = "response.completed"
	wsEventTypeDone                       = "response.done"
	wsDoneMarker                          = "[DONE]"
	wsTurnStateHeader                     = "x-codex-turn-state"
	wsTimelineBodyKey                     = "WEBSOCKET_TIMELINE_OVERRIDE"
	wsPayloadLogMaxSize                   = 2048
	wsBodyLogMaxSize                      = 10 << 20
	wsBodyLogTruncated                    = "\n[websocket log truncated]\n"
	wsCloseReasonMaxBytes                 = 123
	wsHTTPReplayRequiredCloseReason       = "upstream requires HTTP replay"
	responsesWebsocketWriteTimeout        = 30 * time.Second
	responsesWebsocketUpstreamModeUnknown = ""
	responsesWebsocketUpstreamModeWS      = "websocket"
	responsesWebsocketUpstreamModeHTTP    = "http"

	codexLocalCompactionSummaryPrefix = "Another language model started to solve this problem and produced a " +
		"summary of its thinking process. You also have access to the state of the tools that were used by " +
		"that language model. Use this to build on the work that has already been done and avoid duplicating " +
		"work. Here is the summary produced by the other language model, use the information in this summary " +
		"to assist with your own analysis:"
)

type responsesWebsocketLineage int

type responsesWebsocketResponseOwner struct {
	authID               string
	supportsContinuation bool
}

func rememberResponsesWebsocketResponseOwner(
	owners map[string]responsesWebsocketResponseOwner,
	responseID string,
	authID string,
	supportsContinuation bool,
) {
	responseID = strings.TrimSpace(responseID)
	authID = strings.TrimSpace(authID)
	if responseID == "" || authID == "" {
		return
	}
	if _, exists := owners[responseID]; exists {
		return
	}
	owners[responseID] = responsesWebsocketResponseOwner{
		authID:               authID,
		supportsContinuation: supportsContinuation,
	}
}

const (
	responsesWebsocketLineageLocal responsesWebsocketLineage = iota
	responsesWebsocketLineageFullTranscript
	responsesWebsocketLineageReplacement
	responsesWebsocketLineageExternal
)

var responsesWebsocketUpgrader = websocket.Upgrader{
	ReadBufferSize:    4096,
	WriteBufferSize:   4096,
	EnableCompression: true,
	CheckOrigin:       util.CheckWebSocketOrigin,
}

func websocketClosePayloadForUpstreamError(err error) (bool, []byte) {
	if err == nil {
		return false, nil
	}

	if cliproxyexecutor.IsUpstreamWebsocketReplayRequired(err) {
		return true, websocket.FormatCloseMessage(
			websocket.CloseServiceRestart,
			truncateWebsocketCloseReason(wsHTTPReplayRequiredCloseReason, wsCloseReasonMaxBytes),
		)
	}

	code := 0
	reason := ""
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && closeErr.Code == websocket.CloseMessageTooBig {
		code = closeErr.Code
		reason = closeErr.Text
	} else {
		var statusErr interface{ StatusCode() int }
		errText := err.Error()
		if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusRequestEntityTooLarge ||
			gjson.Get(errText, "error.code").String() != "message_too_big" {
			return false, nil
		}
		code = websocket.CloseMessageTooBig
		reason = strings.TrimSpace(gjson.Get(errText, "error.message").String())
	}
	if reason == "" {
		reason = "message too big"
	}
	return true, websocket.FormatCloseMessage(code, truncateWebsocketCloseReason(reason, wsCloseReasonMaxBytes))
}

type responsesWebsocketWriter struct {
	conn            *websocket.Conn
	writeTimeout    time.Duration
	writeMu         sync.Mutex
	closing         atomic.Bool
	pingActive      atomic.Bool
	terminalPending atomic.Bool
	closeDone       chan struct{}
}

func newResponsesWebsocketWriter(conn *websocket.Conn) *responsesWebsocketWriter {
	return &responsesWebsocketWriter{
		conn: conn, writeTimeout: responsesWebsocketWriteTimeout, closeDone: make(chan struct{}),
	}
}

func (w *responsesWebsocketWriter) writeText(payload []byte, onDelivered ...func()) error {
	if w == nil || w.conn == nil {
		return fmt.Errorf("responses websocket: writer is nil")
	}
	var delivered func()
	if len(onDelivered) > 0 {
		delivered = onDelivered[0]
	}
	if delivered != nil {
		w.terminalPending.Store(true)
		defer w.terminalPending.Store(false)
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.closing.Load() {
		return websocket.ErrCloseSent
	}
	if err := w.writeMessageLocked(websocket.TextMessage, payload); err != nil {
		return err
	}
	if delivered != nil {
		delivered()
	}
	return nil
}

func (w *responsesWebsocketWriter) writeMessageLocked(messageType int, payload []byte) (err error) {
	if w == nil || w.conn == nil {
		return fmt.Errorf("responses websocket: writer is nil")
	}
	if w.writeTimeout > 0 {
		if errDeadline := w.conn.SetWriteDeadline(time.Now().Add(w.writeTimeout)); errDeadline != nil {
			return errDeadline
		}
		defer func() {
			err = errors.Join(err, w.conn.SetWriteDeadline(time.Time{}))
		}()
	}
	return w.conn.WriteMessage(messageType, payload)
}

// closeForUpstreamError never waits behind a blocked downstream data writer.
func (w *responsesWebsocketWriter) closeForUpstreamError(err error) (bool, bool, error) {
	if w == nil || w.conn == nil {
		return false, false, nil
	}
	matched, payload := websocketClosePayloadForUpstreamError(err)
	if !matched {
		return false, false, nil
	}
	if !w.closing.CompareAndSwap(false, true) {
		return true, false, nil
	}
	defer w.finishClose()
	if !w.writeMu.TryLock() {
		return true, false, w.conn.Close()
	}
	defer w.writeMu.Unlock()

	deadline := time.Time{}
	if w.writeTimeout > 0 {
		deadline = time.Now().Add(w.writeTimeout)
	}
	errWrite := w.conn.WriteControl(websocket.CloseMessage, payload, deadline)
	errClose := w.conn.Close()
	if errWrite != nil {
		return true, false, errWrite
	}
	return true, true, errClose
}

func (w *responsesWebsocketWriter) closeWithoutError() (bool, error) {
	if w == nil || w.conn == nil {
		return false, nil
	}
	if !w.closing.CompareAndSwap(false, true) {
		return false, nil
	}
	defer w.finishClose()
	return true, w.conn.Close()
}

func (w *responsesWebsocketWriter) writePing() error {
	if w == nil || w.conn == nil {
		return errors.New("responses websocket: writer is nil")
	}
	if !w.writeMu.TryLock() {
		return nil
	}
	defer w.writeMu.Unlock()
	w.pingActive.Store(true)
	defer w.pingActive.Store(false)
	if w.closing.Load() {
		return websocket.ErrCloseSent
	}
	deadline := time.Time{}
	if w.writeTimeout > 0 {
		deadline = time.Now().Add(w.writeTimeout)
	}
	return w.conn.WriteControl(websocket.PingMessage, nil, deadline)
}

func (w *responsesWebsocketWriter) closeWithPayload(payload []byte) (bool, error) {
	if w == nil || w.conn == nil {
		return false, nil
	}
	if !w.closing.CompareAndSwap(false, true) {
		return false, nil
	}
	defer w.finishClose()
	if !w.writeMu.TryLock() {
		return false, w.conn.Close()
	}
	defer w.writeMu.Unlock()

	errWrite := w.writeMessageLocked(websocket.TextMessage, payload)
	errClose := w.conn.Close()
	if errWrite != nil {
		return false, errWrite
	}
	return true, errClose
}

func (w *responsesWebsocketWriter) finishClose() {
	if w.closeDone != nil {
		close(w.closeDone)
	}
}

func (w *responsesWebsocketWriter) waitForClose() {
	if w != nil && w.closing.Load() && w.closeDone != nil {
		<-w.closeDone
	}
}

func (w *responsesWebsocketWriter) closeWithPayloadAndCloseFrame(payload []byte, code int, reason string) (
	bool,
	error,
) {
	if w == nil || w.conn == nil || !w.closing.CompareAndSwap(false, true) {
		return false, nil
	}
	defer w.finishClose()
	if w.pingActive.Load() {
		_ = w.conn.NetConn().SetWriteDeadline(time.Now())
	}
	// Data writes retain their deadline; the terminal owner follows them on the same writer.
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	errWrite := w.writeMessageLocked(websocket.TextMessage, payload)
	var errControl error
	if errWrite == nil {
		deadline := time.Now().Add(w.writeTimeout)
		if w.writeTimeout <= 0 {
			deadline = time.Now().Add(responsesWebsocketWriteTimeout)
		}
		errControl = w.conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(code, truncateWebsocketCloseReason(reason, wsCloseReasonMaxBytes)), deadline,
		)
	}
	errClose := w.conn.Close()
	return errWrite == nil, errors.Join(errWrite, errControl, errClose)
}

func isWebsocketConnectionClosedError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, websocket.ErrCloseSent) {
		return true
	}
	return strings.Contains(err.Error(), "use of closed network connection")
}

func markResponsesWebsocketTransportFailure(c *gin.Context, err error) {
	if c == nil || c.Request == nil || err == nil || isWebsocketConnectionClosedError(err) ||
		websocket.IsCloseError(
			err,
			websocket.CloseNormalClosure,
			websocket.CloseGoingAway,
			websocket.CloseNoStatusReceived,
		) {
		return
	}
	requestContext := c.Request.Context()
	if state := internallogging.RequestOutcomeStateFromContext(requestContext); state != nil &&
		state.Snapshot().Failed {
		return
	}
	internallogging.MarkRequestOutcomeFailure(
		requestContext,
		internallogging.RequestOutcomeWebsocketError,
		"websocket",
		err.Error(),
	)
}

func truncateWebsocketCloseReason(reason string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	reason = strings.Map(func(r rune) rune { return r }, strings.TrimSpace(reason))
	if len(reason) <= maxBytes {
		return reason
	}
	truncated := reason[:maxBytes]
	for len(truncated) > 0 && !utf8.ValidString(truncated) {
		truncated = truncated[:len(truncated)-1]
	}
	return truncated
}

// ResponsesWebsocket handles WebSocket requests for /v1/responses.
// It accepts `response.create` and `response.append` requests and streams
// response events back as JSON WebSocket text messages.
func (h *ResponsesAPIHandler) ResponsesWebsocket(c *gin.Context) {
	conn, err := responsesWebsocketUpgrader.Upgrade(c.Writer, c.Request, websocketUpgradeHeaders(c.Request))
	if err != nil {
		return
	}
	conn.SetReadLimit(wsMaxMessageBytes)
	writer := newResponsesWebsocketWriter(conn)
	passthroughSessionID := uuid.NewString()
	downstreamSessionKey := websocketDownstreamSessionKey(c.Request)
	if downstreamSessionKey != "" {
		if identity := coreusage.APIKeyIdentityFromContext(c.Request.Context()); identity != "" {
			downstreamSessionKey = "api-key:" + strconv.Itoa(len(identity)) + ":" + identity + downstreamSessionKey
		} else {
			downstreamSessionKey = "connection:" + passthroughSessionID
		}
	}
	retainResponsesWebsocketToolCaches(downstreamSessionKey)
	socketCtx, cancelSocket := context.WithCancelCause(c.Request.Context())
	defer cancelSocket(nil)
	c.Request = c.Request.WithContext(socketCtx)
	localInterrupt := newResponsesLocalInterrupt()
	var terminalWritten, clientDisconnected, requestActive atomic.Bool
	var executionTarget atomic.Pointer[handlers.ExecutionTarget]
	var disconnectWg sync.WaitGroup
	upstreamErrors := make(chan responsesWebsocketDisconnect, 2)
	wsTimelineLog := newWebsocketTimelineRecorder(c)
	onClientDisconnect := func(err error) {
		if writer.terminalPending.Load() {
			writer.writeMu.Lock()
			//lint:ignore SA2001 Wait for terminal frame delivery and its callback before inspecting terminalWritten.
			writer.writeMu.Unlock()
		}
		if writer.closing.Load() {
			return
		}
		if terminalWritten.Load() {
			clientDisconnected.Store(true)
			return
		}
		cancelSocket(errors.Join(context.Canceled, err))
	}
	input, readerDone := readResponsesWebsocketInput(
		socketCtx, onClientDisconnect, conn, func(payload []byte) error {
			return h.forwardResponsesWebsocketInterrupt(socketCtx, passthroughSessionID, payload)
		}, localInterrupt, writer, wsTimelineLog,
	)
	clientRemoteAddr := responsesWebsocketClientIP(c)
	log.Infof("responses websocket: client connected id=%s remote=%s", passthroughSessionID, clientRemoteAddr)
	var wsTerminateErr error
	var pingDone <-chan struct{}
	defer func() {
		cancelSocket(nil)
		_, _ = writer.closeWithoutError()
		writer.waitForClose()
		disconnectWg.Wait()
		if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
			log.Warnf("responses websocket: close connection error: %v", errClose)
		}
		<-readerDone
		if pingDone != nil {
			<-pingDone
		}
		releaseResponsesWebsocketToolCaches(downstreamSessionKey)
		wsTerminateErr = handlers.ResponseErrorForLog(0, wsTerminateErr)
		markResponsesWebsocketTransportFailure(c, wsTerminateErr)
		if wsTerminateErr != nil {
			appendWebsocketEvent(wsTimelineLog, "disconnect", []byte(wsTerminateErr.Error()))
			// log.Infof("responses websocket: session closing id=%s reason=%v", passthroughSessionID, wsTerminateErr)
		} else {
			log.Infof("responses websocket: session closing id=%s", passthroughSessionID)
		}
		if h != nil && h.AuthManager != nil {
			h.AuthManager.CloseExecutionSession(passthroughSessionID)
			log.Infof("responses websocket: upstream execution session closed id=%s", passthroughSessionID)
		}
		setWebsocketTimelineBody(c, wsTimelineLog.String())
	}()

	if interval := handlers.StreamingKeepAliveInterval(h.ConfigSnapshot()); interval > 0 {
		done := make(chan struct{})
		pingDone = done
		go func() {
			defer close(done)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-socketCtx.Done():
					return
				case <-ticker.C:
					if err := writer.writePing(); err != nil {
						if writer.closing.Load() {
							return
						}
						onClientDisconnect(err)
						_ = conn.Close()
						return
					}
				}
			}
		}()
	}

	var stopDisconnects chan struct{}
	watchUpstreamDisconnects := func() {
		if h == nil || h.AuthManager == nil {
			return
		}
		stop := make(chan struct{})
		stopDisconnects = stop
		for _, provider := range []string{"codex", "xai"} {
			executor, ok := h.AuthManager.Executor(provider)
			if !ok {
				continue
			}
			subscriber, ok := coreauth.ExecutorCapability[interface{ UpstreamDisconnectChan(string) <-chan error }](
				executor,
			)
			if !ok {
				continue
			}
			disconnect := subscriber.UpstreamDisconnectChan(passthroughSessionID)
			if disconnect == nil {
				continue
			}
			disconnectWg.Go(
				func() {
					select {
					case <-socketCtx.Done():
					case <-stop:
					case err, ok := <-disconnect:
						if !ok || err == nil || writer.closing.Load() {
							return
						}
						target := executionTarget.Load()
						if target != nil && !target.UsesProvider(provider) {
							return
						}
						if requestActive.Load() {
							select {
							case upstreamErrors <- responsesWebsocketDisconnect{target: target, err: err}:
							case <-socketCtx.Done():
							case <-stop:
							}
							return
						}
						if target != nil {
							err = target.AnnotatePoolRetryAfter(h.AuthManager, err)
						}
						if matched, _, _ := writer.closeForUpstreamError(err); matched {
							cancelSocket(err)
							return
						}
						message := &handlers.ErrorMessage{
							StatusCode: clienterror.HTTPStatusFromErrorOr(
								err, http.StatusBadGateway,
							), Error: err,
						}
						if isResponsesWebsocketOverloadError(message) || isResponsesTerminalRejection(message) {
							_, _, _ = writeResponsesWebsocketTerminalError(writer, wsTimelineLog, message, nil, 0)
							cancelSocket(err)
						}
					}
				},
			)
		}
	}
	watchUpstreamDisconnects()

	sessionAuth := func(id string) (*coreauth.Auth, bool) {
		if h.AuthManager.HomeEnabled() {
			if auth, ok := h.AuthManager.GetExecutionSessionAuthByID(passthroughSessionID, id); ok {
				return auth, true
			}
		}
		return h.AuthManager.GetByID(id)
	}
	var lastRequest []byte
	lastResponseOutput := []byte("[]")
	lastResponseID := ""
	// Remains pending until a generating request commits successfully.
	pendingPrewarmID := ""
	lastResponseOwnerAuthID := ""
	lastResponseOwnerSupportsContinuation := false
	responseOwners := make(map[string]responsesWebsocketResponseOwner)
	var lastResponsePendingToolCallIDs []string
	var replayRequest []byte
	pinnedAuthID := ""
	pinnedAuthSupportsContinuation := false
	pinnedResponseID := ""
	forceTranscriptReplayNextRequest := false
	var replacementRetryRequest []byte
	replacementRetryOwnerID := ""
	replacementRetryOwnerSupportsContinuation := false
	upstreamMode := responsesWebsocketUpstreamModeUnknown
	upstreamWebsocketAuthID := ""

	for {
		var payload []byte
		select {
		case received, ok := <-input:
			if !ok {
				wsTerminateErr = context.Cause(socketCtx)
			} else {
				payload = received
			}
		case <-socketCtx.Done():
			wsTerminateErr = context.Cause(socketCtx)
		}
		if wsTerminateErr == nil {
			wsTerminateErr = context.Cause(socketCtx)
		}
		if wsTerminateErr == context.Canceled {
			wsTerminateErr = nil
			return
		}
		if wsTerminateErr != nil {
			if websocket.IsCloseError(
				wsTerminateErr,
				websocket.CloseNormalClosure,
				websocket.CloseGoingAway,
				websocket.CloseNoStatusReceived,
			) {
				log.Infof(
					"responses websocket: client disconnected id=%s error=%v",
					passthroughSessionID,
					wsTerminateErr,
				)
			}
			return
		}
		if clientDisconnected.Load() {
			return
		}
		terminalWritten.Store(false)
		appendWebsocketEvent(wsTimelineLog, "request", payload)

		framePinnedAuthID := pinnedAuthID
		framePinnedAuthSupportsContinuation := pinnedAuthSupportsContinuation
		framePinnedResponseID := pinnedResponseID
		frameForceTranscriptReplay := forceTranscriptReplayNextRequest
		// Committed transcripts are immutable until the next turn replaces them.
		frameReplayRequest := replayRequest
		frameReplacementRetryRequest := replacementRetryRequest
		frameReplacementRetryOwnerID := replacementRetryOwnerID
		frameReplacementRetryOwnerSupportsContinuation := replacementRetryOwnerSupportsContinuation

		rawPreviousResponseID := strings.TrimSpace(gjson.GetBytes(payload, "previous_response_id").String())
		if upstreamMode == responsesWebsocketUpstreamModeUnknown && rawPreviousResponseID != "" &&
			rawPreviousResponseID != pendingPrewarmID {
			errMsg := responsesWebsocketPreviousResponseNotFoundError()
			_, errWrite := h.sendWebsocketError(c, writer, errMsg, wsTimelineLog, passthroughSessionID)
			if errWrite != nil {
				wsTerminateErr = errWrite
				return
			}
			continue
		}
		unknownPreviousResponseOwner := false
		prewarmContinuation := pendingPrewarmID != "" && rawPreviousResponseID == pendingPrewarmID
		if rawPreviousResponseID != "" && !prewarmContinuation {
			knownOwner, hasKnownOwner := responseOwners[rawPreviousResponseID]
			unknownPreviousResponseOwner = !hasKnownOwner
			forceReplayCurrentResponse := forceTranscriptReplayNextRequest &&
				rawPreviousResponseID == strings.TrimSpace(lastResponseID)
			switch {
			case !forceReplayCurrentResponse && hasKnownOwner && knownOwner.authID != "":
				pinnedAuthID = knownOwner.authID
				pinnedAuthSupportsContinuation = knownOwner.supportsContinuation
				pinnedResponseID = rawPreviousResponseID
			case pinnedAuthID != "" && pinnedAuthID == lastResponseOwnerAuthID:
			case rawPreviousResponseID != strings.TrimSpace(pinnedResponseID):
				pinnedAuthID = ""
				pinnedAuthSupportsContinuation = false
				pinnedResponseID = ""
			}
		} else if pinnedResponseID != "" && pinnedResponseID != strings.TrimSpace(lastResponseID) &&
			lastResponseOwnerAuthID != "" {
			pinnedAuthID = lastResponseOwnerAuthID
			pinnedAuthSupportsContinuation = lastResponseOwnerSupportsContinuation
			pinnedResponseID = lastResponseID
		}
		if forceTranscriptReplayNextRequest && rawPreviousResponseID != "" &&
			rawPreviousResponseID != strings.TrimSpace(lastResponseID) {
			forceTranscriptReplayNextRequest = false
			replayRequest = nil
		}

		replacementRetryBaseline := replacementRetryRequest
		retryingTranscriptReplacement := len(replacementRetryBaseline) > 0
		input := gjson.GetBytes(payload, "input")
		resumeCommittedContinuation := retryingTranscriptReplacement &&
			((rawPreviousResponseID != "" && rawPreviousResponseID == strings.TrimSpace(lastResponseID)) ||
				(rawPreviousResponseID == "" && input.Exists() && input.IsArray() &&
					inputSatisfiesPendingToolCalls(input, lastResponsePendingToolCallIDs)))
		if resumeCommittedContinuation {
			if replacementRetryOwnerID != "" {
				pinnedAuthID = replacementRetryOwnerID
				pinnedAuthSupportsContinuation = replacementRetryOwnerSupportsContinuation
				pinnedResponseID = lastResponseID
			}
			replacementRetryRequest = nil
			replacementRetryOwnerID = ""
			replacementRetryOwnerSupportsContinuation = false
			retryingTranscriptReplacement = false
		} else if retryingTranscriptReplacement && rawPreviousResponseID != "" {
			replacementRetryRequest = nil
			replacementRetryOwnerID = ""
			replacementRetryOwnerSupportsContinuation = false
			retryingTranscriptReplacement = false
		}

		var toolCacheTurn *responsesWebsocketToolCacheTurn
		previousLastRequest := lastRequest
		previousLastResponseOutput := lastResponseOutput
		previousLastResponseID := lastResponseID
		previousLastResponsePendingToolCallIDs := append([]string(nil), lastResponsePendingToolCallIDs...)
		forceTranscriptReplacement := !retryingTranscriptReplacement && forceTranscriptReplayNextRequest &&
			rawPreviousResponseID == "" && len(previousLastRequest) > 0 &&
			!inputSatisfiesPendingToolCalls(
				gjson.GetBytes(payload, "input"),
				previousLastResponsePendingToolCallIDs,
			)
		forcedTranscriptReplay := forceTranscriptReplayNextRequest && !forceTranscriptReplacement
		normalizationPreviousRequest := previousLastRequest
		if forcedTranscriptReplay && len(replayRequest) > 0 {
			normalizationPreviousRequest = replayRequest
		}

		requestRequiresCurrentUpstreamWebsocket := responsesWebsocketRequestRequiresCurrentUpstream(payload)
		nativeWebsocketContinuation := false
		if upstreamMode == responsesWebsocketUpstreamModeWS && pinnedAuthID != "" &&
			pinnedAuthID == upstreamWebsocketAuthID && h != nil && h.AuthManager != nil {
			if pinnedAuth, ok := sessionAuth(pinnedAuthID); ok {
				nativeWebsocketContinuation = responsesWebsocketAuthUsesUpstreamWebsocket(pinnedAuth)
			}
		}
		allowIncrementalInputWithPreviousResponseID := nativeWebsocketContinuation &&
			!forcedTranscriptReplay && !retryingTranscriptReplacement && !forceTranscriptReplacement
		isPrewarm := h.shouldHandleResponsesWebsocketPrewarmLocally(
			c, payload, previousLastRequest, pinnedAuthID, allowIncrementalInputWithPreviousResponseID,
		)
		if !isPrewarm && upstreamMode == responsesWebsocketUpstreamModeWS && !nativeWebsocketContinuation &&
			requestRequiresCurrentUpstreamWebsocket {
			replayErr := cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
			wsTerminateErr = replayErr
			_, _, _ = writer.closeForUpstreamError(replayErr)
			return
		}

		var requestJSON []byte
		var errMsg *handlers.ErrorMessage
		switch {
		case pendingPrewarmID != "" && rawPreviousResponseID != "":
			if rawPreviousResponseID != pendingPrewarmID {
				errMsg = responsesWebsocketPreviousResponseNotFoundError()
			} else {
				requestJSON, _, errMsg = normalizeResponsesWebsocketPrewarmFollowup(payload, previousLastRequest)
			}
		case isPrewarm && rawPreviousResponseID != "":
			// A native incremental lastRequest contains only the last delta, not the full conversation.
			if rawPreviousResponseID != previousLastResponseID || len(replayRequest) == 0 {
				errMsg = responsesWebsocketPreviousResponseNotFoundError()
			} else {
				requestJSON, _, errMsg = normalizeResponseSubsequentRequest(
					payload, replayRequest, previousLastResponseOutput,
					previousLastResponseID, previousLastResponsePendingToolCallIDs, false,
				)
			}
		case isPrewarm || pendingPrewarmID != "" &&
			strings.TrimSpace(gjson.GetBytes(payload, "type").String()) == wsRequestTypeCreate:
			input := gjson.GetBytes(payload, "input")
			if input.Exists() && !input.IsArray() {
				errMsg = &handlers.ErrorMessage{
					StatusCode: http.StatusBadRequest,
					Error:      fmt.Errorf("websocket request requires array field: input"),
				}
			} else {
				requestJSON, _, errMsg = normalizeResponseCreateRequest(
					normalizeResponseTranscriptReplacement(payload, previousLastRequest),
				)
			}
		case retryingTranscriptReplacement:
			requestJSON, errMsg = normalizeResponseTranscriptReplacementRetry(payload, replacementRetryBaseline)
		case forceTranscriptReplacement:
			requestJSON, errMsg = normalizeResponseTranscriptReplacementRetry(payload, previousLastRequest)
		default:
			requestJSON, _, errMsg = normalizeResponsesWebsocketRequestWithIncrementalState(
				payload,
				normalizationPreviousRequest,
				previousLastResponseOutput,
				previousLastResponseID,
				previousLastResponsePendingToolCallIDs,
				allowIncrementalInputWithPreviousResponseID,
			)
		}
		if errMsg != nil {
			pinnedAuthID = framePinnedAuthID
			pinnedAuthSupportsContinuation = framePinnedAuthSupportsContinuation
			pinnedResponseID = framePinnedResponseID
			forceTranscriptReplayNextRequest = frameForceTranscriptReplay
			replayRequest = frameReplayRequest
			replacementRetryRequest = frameReplacementRetryRequest
			replacementRetryOwnerID = frameReplacementRetryOwnerID
			replacementRetryOwnerSupportsContinuation = frameReplacementRetryOwnerSupportsContinuation
			h.LoggingAPIResponseError(util.WithGinContext(context.Background(), c), errMsg)
			markAPIResponseTimestamp(c)
			errorPayload, errWrite := writeResponsesWebsocketError(writer, errMsg)
			appendWebsocketEvent(wsTimelineLog, "response", errorPayload)
			log.Infof(
				"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
				passthroughSessionID,
				websocket.TextMessage,
				websocketPayloadEventType(errorPayload),
				websocketPayloadPreview(errorPayload),
			)
			if errWrite != nil {
				log.Warnf(
					"responses websocket: downstream_out write failed id=%s event=%s error=%v",
					passthroughSessionID,
					websocketPayloadEventType(errorPayload),
					errWrite,
				)
				return
			}
			continue
		}
		requestJSON = h.prepareCodexMultiAgentV2Tools(c, requestJSON)
		if isPrewarm {
			if updated, errDelete := sjson.DeleteBytes(requestJSON, "generate"); errDelete == nil {
				requestJSON = updated
			}
			resetUpstreamSession := upstreamMode == responsesWebsocketUpstreamModeWS && h != nil && h.AuthManager != nil
			if resetUpstreamSession {
				// Retire the old subscriptions before closing the session can signal a disconnect.
				close(stopDisconnects)
				disconnectWg.Wait()
				executionTarget.Store(nil)
				h.AuthManager.CloseExecutionSession(passthroughSessionID)
			}
			upstreamMode = responsesWebsocketUpstreamModeUnknown
			upstreamWebsocketAuthID = ""
			pinnedAuthID = ""
			pinnedAuthSupportsContinuation = false
			pinnedResponseID = ""
			responseOwners = make(map[string]responsesWebsocketResponseOwner)
			lastResponseOwnerAuthID = ""
			lastResponseOwnerSupportsContinuation = false
			forceTranscriptReplayNextRequest = false
			replacementRetryRequest = nil
			replacementRetryOwnerID = ""
			replacementRetryOwnerSupportsContinuation = false
			lastRequest = bytes.Clone(requestJSON)
			lastResponseOutput = []byte("[]")
			lastResponseID = ""
			lastResponsePendingToolCallIDs = nil
			replayRequest = nil
			prewarmID, errWrite := writeResponsesWebsocketSyntheticPrewarm(
				c, writer, requestJSON, wsTimelineLog, passthroughSessionID,
			)
			if errWrite != nil {
				wsTerminateErr = errWrite
				return
			}
			// A replacement disconnect must not race the local prewarm write for writeMu.
			if resetUpstreamSession {
				watchUpstreamDisconnects()
			}
			pendingPrewarmID = prewarmID
			continue
		}
		requestJSON, toolCacheTurn = prepareResponsesWebsocketFallbackTurn(downstreamSessionKey, requestJSON)
		requestPreviousResponseID := strings.TrimSpace(
			gjson.GetBytes(requestJSON, "previous_response_id").String(),
		)
		requestHasContinuationOwner := requestPreviousResponseID != ""
		requestLineage := responsesWebsocketLineageReplacement
		switch {
		case prewarmContinuation:
			requestLineage = responsesWebsocketLineageFullTranscript
		case pendingPrewarmID != "" && rawPreviousResponseID == "" &&
			strings.TrimSpace(gjson.GetBytes(payload, "type").String()) == wsRequestTypeCreate:
			requestLineage = responsesWebsocketLineageReplacement
		case !retryingTranscriptReplacement && !forceTranscriptReplacement:
			requestLineage = classifyResponsesWebsocketLineage(
				payload,
				previousLastRequest,
				previousLastResponseID,
				previousLastResponsePendingToolCallIDs,
				allowIncrementalInputWithPreviousResponseID,
				forcedTranscriptReplay,
			)
		}
		requestStartingPinnedAuthID := pinnedAuthID
		requestStartingPinnedAuthSupportsContinuation := pinnedAuthSupportsContinuation
		requestStartingPinnedResponseID := pinnedResponseID

		selectedAuthIDForRequest := requestStartingPinnedAuthID
		selectedAuthSupportsContinuationForRequest := requestStartingPinnedAuthSupportsContinuation
		selectedAuthSupportsWebsocketForRequest := false
		nativeRequest := isCodexResponsesLiteRequest(payload, c.Request.Header)
		var preserveNativeOutput atomic.Bool
		modelName := gjson.GetBytes(requestJSON, "model").String()
		cliCtx, cliCancel := h.GetContextWithCancel(h, c, socketCtx)
		cliCtx = cliproxyexecutor.WithDownstreamWebsocket(cliCtx)
		if nativeWebsocketContinuation && requestRequiresCurrentUpstreamWebsocket {
			cliCtx = cliproxyexecutor.WithRequiredUpstreamWebsocket(cliCtx)
		}
		cliCtx = handlers.WithExecutionSessionID(cliCtx, passthroughSessionID)
		if unknownPreviousResponseOwner {
			cliCtx = handlers.WithRequireResponsesContinuation(cliCtx)
		}
		cliCtx = handlers.WithSelectedAuthInfoCallback(
			cliCtx, func(selectedAuth cliproxyexecutor.SelectedAuthInfo) {
				preserveNativeOutput.Store(false)
				selectedAuthID := strings.TrimSpace(selectedAuth.ID)
				selectedAuthIDForRequest = selectedAuthID
				selectedAuthSupportsContinuationForRequest = selectedAuthID != "" &&
					selectedAuth.SupportsResponsesContinuation
				selectedAuthSupportsWebsocketForRequest = selectedAuthID != "" &&
					selectedAuth.SupportsIncrementalResponsesWebsocket
				if nativeRequest && selectedAuthID != "" && h != nil && h.AuthManager != nil {
					auth, ok := sessionAuth(selectedAuthID)
					if ok && auth != nil {
						preserveNativeOutput.Store(strings.EqualFold(strings.TrimSpace(auth.Provider), "codex"))
					}
				}
				pinnedAuthSupportsContinuation = selectedAuthSupportsContinuationForRequest
				if requestHasContinuationOwner || pinnedAuthSupportsContinuation {
					pinnedAuthID = selectedAuthID
					pinnedResponseID = requestPreviousResponseID
				}
			},
		)
		if pinnedAuthID != "" {
			cliCtx = handlers.WithPinnedAuthID(cliCtx, pinnedAuthID)
		} else if requestHasContinuationOwner {
			cliCtx = handlers.WithPinSelectedAuth(cliCtx)
		}
		cliCtx = handlers.WithExecutionTargetObserver(
			cliCtx, func(target handlers.ExecutionTarget) {
				executionTarget.Store(&target)
				requestActive.Store(true)
			},
		)
		dataChan, _, errChan := h.ExecuteStreamChunksWithAuthManager(
			cliCtx, h.HandlerType(), modelName, requestJSON, "",
		)
		replayPinnedAuthFailure := false

		completedOutput, completedResponseID, completedPendingToolCallIDs, forwardErrMsg,
			errForward := h.forwardResponsesWebsocket(
			c,
			writer,
			cliCancel,
			dataChan,
			errChan,
			wsTimelineLog,
			passthroughSessionID,
			downstreamSessionKey,
			responsesWebsocketForwardOptions{
				preserveCompletionOutput: preserveNativeOutput.Load,
				toolCacheTurn:            toolCacheTurn,
				suppressError: func(errMsg *handlers.ErrorMessage) bool {
					if !nativeWebsocketContinuation || !requestRequiresCurrentUpstreamWebsocket ||
						!shouldReplayResponsesWebsocketPinnedAuthFailure(errMsg) {
						return false
					}
					target := executionTarget.Load()
					if target == nil {
						return false
					}
					probe := target.ReplayPoolRetryAfter(h.AuthManager, selectedAuthIDForRequest, errMsg.Error)
					headers := coreauth.SafeResponseHeaders(probe)
					replayPinnedAuthFailure = headers != nil && len(headers) == 0
					return replayPinnedAuthFailure
				},
				keepSocketOnEarlyReject:  true,
				localInterrupt:           localInterrupt,
				executionTarget:          executionTarget.Load(),
				upstreamErrors:           upstreamErrors,
				onSuccessfulTerminal:     func() { terminalWritten.Store(true) },
				requireTransportTerminal: true,
			},
		)
		requestActive.Store(false)
		rememberResponsesWebsocketResponseOwner(
			responseOwners,
			requestPreviousResponseID,
			selectedAuthIDForRequest,
			selectedAuthSupportsContinuationForRequest,
		)
		if errForward != nil {
			wsTerminateErr = errForward
			if forwardErrMsg != nil && forwardErrMsg.Error != nil {
				wsTerminateErr = handlers.ResponseErrorForLog(forwardErrMsg.StatusCode, forwardErrMsg.Error)
			}
			switch {
			case errors.Is(errForward, websocket.ErrCloseSent):
			case isWebsocketConnectionClosedError(errForward):
				log.Debugf(
					"responses websocket: client closed during forward id=%s error=%v",
					passthroughSessionID,
					errForward,
				)
			default:
				log.Warnf(
					"responses websocket: forward failed id=%s error=%v",
					passthroughSessionID,
					errForward,
				)
			}
			return
		}
		if forwardErrMsg != nil {
			if replayPinnedAuthFailure {
				replayErr := cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
				wsTerminateErr = replayErr
				_, _, _ = writer.closeForUpstreamError(replayErr)
				return
			}
			if !shouldReleaseResponsesWebsocketPinnedAuth(forwardErrMsg) {
				if requestLineage != responsesWebsocketLineageExternal {
					pinnedAuthID = requestStartingPinnedAuthID
					pinnedAuthSupportsContinuation = requestStartingPinnedAuthSupportsContinuation
					pinnedResponseID = requestStartingPinnedResponseID
				}
				continue
			}

			switch requestLineage {
			case responsesWebsocketLineageReplacement:
				replacementRetryRequest = bytes.Clone(requestJSON)
				replacementRetryOwnerID = lastResponseOwnerAuthID
				replacementRetryOwnerSupportsContinuation = lastResponseOwnerSupportsContinuation
				pinnedAuthID = ""
				pinnedAuthSupportsContinuation = false
				pinnedResponseID = ""
				forceTranscriptReplayNextRequest = false
			case responsesWebsocketLineageExternal:
				forceTranscriptReplayNextRequest = false
			case responsesWebsocketLineageFullTranscript:
				pinnedAuthID = ""
				pinnedAuthSupportsContinuation = false
				pinnedResponseID = ""
				forceTranscriptReplayNextRequest = len(previousLastRequest) > 0
				replacementRetryRequest = nil
				replacementRetryOwnerID = ""
				replacementRetryOwnerSupportsContinuation = false
			default:
				canReleasePinnedAuth := len(replayRequest) > 0 ||
					(len(previousLastRequest) == 0 && !requestHasContinuationOwner)
				if canReleasePinnedAuth {
					pinnedAuthID = ""
					pinnedAuthSupportsContinuation = false
					pinnedResponseID = ""
					forceTranscriptReplayNextRequest = len(previousLastRequest) > 0
				} else {
					pinnedAuthID = requestStartingPinnedAuthID
					pinnedAuthSupportsContinuation = requestStartingPinnedAuthSupportsContinuation
					pinnedResponseID = requestStartingPinnedResponseID
					forceTranscriptReplayNextRequest = false
				}
			}
			continue
		}

		toolCacheTurn.commit()
		pendingPrewarmID = ""

		committedRequest := bytes.Clone(requestJSON)
		var nextReplayRequest []byte
		var errReplay error
		switch requestLineage {
		case responsesWebsocketLineageFullTranscript, responsesWebsocketLineageReplacement:
			nextReplayRequest = committedRequest
		case responsesWebsocketLineageExternal:
			nextReplayRequest = nil
		default:
			nextReplayRequest, errReplay = buildResponsesWebsocketReplayRequest(
				requestJSON,
				replayRequest,
				previousLastResponseOutput,
				requestHasContinuationOwner,
			)
		}
		if errReplay != nil {
			nextReplayRequest = nil
			log.Warnf(
				"responses websocket: disable cross-auth transcript replay id=%s error=%v",
				passthroughSessionID,
				errReplay,
			)
		}

		rememberResponsesWebsocketResponseOwner(
			responseOwners,
			completedResponseID,
			selectedAuthIDForRequest,
			selectedAuthSupportsContinuationForRequest,
		)
		if selectedAuthSupportsWebsocketForRequest {
			upstreamMode = responsesWebsocketUpstreamModeWS
			upstreamWebsocketAuthID = selectedAuthIDForRequest
		} else {
			upstreamMode = responsesWebsocketUpstreamModeHTTP
			upstreamWebsocketAuthID = ""
		}
		lastRequest = committedRequest
		lastResponseOutput = completedOutput
		lastResponseID = completedResponseID
		lastResponseOwnerAuthID = selectedAuthIDForRequest
		lastResponseOwnerSupportsContinuation = selectedAuthSupportsContinuationForRequest
		lastResponsePendingToolCallIDs = completedPendingToolCallIDs
		if pinnedAuthID != "" {
			pinnedResponseID = completedResponseID
		} else {
			pinnedResponseID = ""
		}
		replayRequest = nextReplayRequest
		forceTranscriptReplayNextRequest = false
		replacementRetryRequest = nil
		replacementRetryOwnerID = ""
		replacementRetryOwnerSupportsContinuation = false
	}
}

func classifyResponsesWebsocketLineage(
	rawJSON []byte,
	previousRequest []byte,
	previousResponseID string,
	previousPendingToolCallIDs []string,
	allowIncrementalInputWithPreviousResponseID bool,
	forcedTranscriptReplay bool,
) responsesWebsocketLineage {
	if forcedTranscriptReplay {
		return responsesWebsocketLineageFullTranscript
	}

	rawPreviousResponseID := strings.TrimSpace(gjson.GetBytes(rawJSON, "previous_response_id").String())
	if rawPreviousResponseID != "" && rawPreviousResponseID != strings.TrimSpace(previousResponseID) {
		return responsesWebsocketLineageExternal
	}
	if len(previousRequest) == 0 {
		return responsesWebsocketLineageLocal
	}

	input := gjson.GetBytes(rawJSON, "input")
	if allowIncrementalInputWithPreviousResponseID && rawPreviousResponseID == "" &&
		!inputSatisfiesPendingToolCalls(input, previousPendingToolCallIDs) {
		return responsesWebsocketLineageReplacement
	}
	if !allowIncrementalInputWithPreviousResponseID {
		return responsesWebsocketLineageFullTranscript
	}
	return responsesWebsocketLineageLocal
}

func buildResponsesWebsocketReplayRequest(
	requestJSON []byte,
	replayRequest []byte,
	previousResponseOutput []byte,
	requestHasContinuationOwner bool,
) ([]byte, error) {
	if len(replayRequest) == 0 {
		if requestHasContinuationOwner {
			return nil, nil
		}
		return normalizeResponseTranscriptReplacement(requestJSON, requestJSON), nil
	}

	nextInput := gjson.GetBytes(requestJSON, "input")
	mergedInput, errMerge := mergeResponsesWebsocketInput(replayRequest, previousResponseOutput, nextInput.Raw)
	if errMerge != nil {
		return nil, fmt.Errorf("merge replay input: %w", errMerge)
	}

	normalized := normalizeResponseTranscriptReplacement(requestJSON, replayRequest)
	normalized, errSet := sjson.SetRawBytes(normalized, "input", mergedInput)
	if errSet != nil {
		return nil, fmt.Errorf("set replay input: %w", errSet)
	}
	return normalized, nil
}

func responsesWebsocketClientIP(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	return internallogging.ExtractClientRequestMetadata(c.Request).ClientIP
}

func websocketUpgradeHeaders(req *http.Request) http.Header {
	headers := http.Header{}
	if req == nil {
		return headers
	}

	// Keep the same sticky turn-state across reconnects when provided by the client.
	turnState := strings.TrimSpace(req.Header.Get(wsTurnStateHeader))
	if turnState != "" {
		headers.Set(wsTurnStateHeader, turnState)
	}
	return headers
}

func inputHasCodexLocalCompactionSummary(input gjson.Result) bool {
	if !input.IsArray() {
		return false
	}

	hasSummary := false
	for index, item := range input.Array() {
		itemType := strings.TrimSpace(item.Get("type").String())
		if itemType == "additional_tools" {
			tools := item.Get("tools")
			if index != 0 || strings.TrimSpace(item.Get("role").String()) != "developer" || !tools.IsArray() {
				return false
			}
			for _, tool := range tools.Array() {
				if !tool.IsObject() || strings.TrimSpace(tool.Get("type").String()) == "" {
					return false
				}
			}
			continue
		}
		if itemType != "" && itemType != "message" {
			return false
		}

		role := strings.TrimSpace(item.Get("role").String())
		if role != "user" && role != "developer" {
			return false
		}
		if role == "user" && strings.HasPrefix(
			codexLocalCompactionMessageText(item), codexLocalCompactionSummaryPrefix+"\n",
		) {
			hasSummary = true
		}
	}
	return hasSummary
}

func codexLocalCompactionMessageText(message gjson.Result) string {
	content := message.Get("content")
	if content.Type == gjson.String {
		return content.String()
	}
	if !content.IsArray() {
		return ""
	}

	var text strings.Builder
	for _, part := range content.Array() {
		if strings.TrimSpace(part.Get("type").String()) == "input_text" {
			text.WriteString(part.Get("text").String())
		}
	}
	return text.String()
}

func shouldReplaceCodexLocalCompactionTranscript(rawJSON []byte, nextInput gjson.Result) bool {
	if strings.TrimSpace(gjson.GetBytes(rawJSON, "type").String()) != wsRequestTypeCreate {
		return false
	}
	if gjson.GetBytes(rawJSON, "previous_response_id").Exists() {
		return false
	}
	return inputHasCodexLocalCompactionSummary(nextInput)
}

func responsesWebsocketRequestRequiresCurrentUpstream(payload []byte) bool {
	return strings.TrimSpace(gjson.GetBytes(payload, "previous_response_id").String()) != "" ||
		strings.TrimSpace(gjson.GetBytes(payload, "type").String()) == wsRequestTypeAppend
}

func isCodexResponsesLiteRequest(body []byte, headers http.Header) bool {
	if strings.EqualFold(strings.TrimSpace(headers.Get("X-OpenAI-Internal-Codex-Responses-Lite")), "true") {
		return true
	}
	value := gjson.GetBytes(body, "client_metadata.ws_request_header_x_openai_internal_codex_responses_lite")
	return value.Type == gjson.True ||
		value.Type == gjson.String && strings.EqualFold(strings.TrimSpace(value.String()), "true")
}

func responsesWebsocketPreviousResponseNotFoundError() *handlers.ErrorMessage {
	return &handlers.ErrorMessage{
		StatusCode: http.StatusConflict,
		Error: errors.New(
			`{"error":{"message":"Previous response is not available on this websocket; resend the full ` +
				`conversation input without previous_response_id","type":"invalid_request_error","code":"` +
				`previous_response_not_found","param":"previous_response_id"}}`,
		),
	}
}

func responsesWebsocketAuthUsesUpstreamWebsocket(auth *coreauth.Auth) bool {
	if auth == nil {
		return false
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	if provider != "codex" && provider != "xai" {
		return false
	}
	if raw := strings.TrimSpace(auth.Attributes["websockets"]); raw != "" {
		if enabled, errParse := strconv.ParseBool(raw); errParse == nil {
			return enabled
		}
	}
	switch value := auth.Metadata["websockets"].(type) {
	case bool:
		return value
	case string:
		enabled, errParse := strconv.ParseBool(strings.TrimSpace(value))
		return errParse == nil && enabled
	default:
		return false
	}
}

func responsesWebsocketErrorStatus(errMsg *handlers.ErrorMessage) int {
	if errMsg == nil {
		return 0
	}
	if errMsg.StatusCode > 0 {
		return errMsg.StatusCode
	}
	return clienterror.HTTPStatusFromError(errMsg.Error)
}

func isResponsesSchedulerRejection(err error) bool {
	var rejected interface{ IsSchedulerRejection() bool }
	return errors.As(err, &rejected) && rejected.IsSchedulerRejection()
}

func responsesWebsocketErrorBody(err error) []byte {
	var response interface{ ResponseBody() []byte }
	if errors.As(err, &response) {
		if body := response.ResponseBody(); len(body) > 0 {
			return body
		}
	}
	for current := err; current != nil; current = errors.Unwrap(current) {
		body := []byte(strings.TrimSpace(current.Error()))
		if json.Valid(body) {
			return body
		}
		if group, ok := current.(interface{ Unwrap() []error }); ok {
			for _, cause := range group.Unwrap() {
				if nested := responsesWebsocketErrorBody(cause); len(nested) != 0 {
					return nested
				}
			}
		}
	}
	return nil
}

func responsesWebsocketUpstreamRetryHeaders(errMsg *handlers.ErrorMessage) http.Header {
	if errMsg == nil {
		return nil
	}
	headers := make(http.Header)
	copyRetryHeaders := func(source http.Header) {
		for key, values := range source {
			if strings.EqualFold(key, "Retry-After") || strings.EqualFold(key, "Retry-After-Ms") {
				headers[http.CanonicalHeaderKey(key)] = slices.Clone(values)
			}
		}
	}
	var upstream interface{ Headers() http.Header }
	if errors.As(errMsg.Error, &upstream) {
		copyRetryHeaders(upstream.Headers())
	}
	body := responsesWebsocketErrorBody(errMsg.Error)
	for _, path := range []string{"response.error.headers", "error.headers", "headers"} {
		gjson.GetBytes(body, path).ForEach(
			func(key, value gjson.Result) bool {
				name := strings.TrimSpace(key.String())
				if (strings.EqualFold(name, "Retry-After") || strings.EqualFold(name, "Retry-After-Ms")) &&
					(value.Type == gjson.String || value.Type == gjson.Number) {
					headers.Set(name, value.String())
				}
				return true
			},
		)
	}
	copyRetryHeaders(errMsg.Addon)
	return headers
}

func responsesWebsocketRetryHeaders(errMsg *handlers.ErrorMessage) http.Header {
	if errMsg == nil {
		return nil
	}
	headers := responsesWebsocketUpstreamRetryHeaders(errMsg)
	if trusted := coreauth.SafeResponseHeaders(errMsg.Error); trusted != nil {
		headers.Del("Retry-After")
		headers.Del("Retry-After-Ms")
		for key, values := range trusted {
			if strings.EqualFold(key, "Retry-After") || strings.EqualFold(key, "Retry-After-Ms") {
				headers[http.CanonicalHeaderKey(key)] = slices.Clone(values)
			}
		}
	}
	return headers
}

func isResponsesWebsocketOverloadError(errMsg *handlers.ErrorMessage) bool {
	if errMsg == nil || errMsg.Error == nil || isResponsesSchedulerRejection(errMsg.Error) {
		return false
	}
	body := responsesWebsocketErrorBody(errMsg.Error)
	for _, path := range []string{
		"error.type", "error.code", "response.error.type", "response.error.code", "type", "code",
	} {
		switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, path).String())) {
		case "service_unavailable_error", "server_is_overloaded", "overloaded_error":
			return true
		}
	}
	status := responsesWebsocketErrorStatus(errMsg)
	if status != http.StatusBadGateway && status != http.StatusServiceUnavailable {
		return false
	}
	headers := responsesWebsocketUpstreamRetryHeaders(errMsg)
	return headers.Get("Retry-After") != "" || headers.Get("Retry-After-Ms") != ""
}

// shouldExposeResponsesUpstreamError includes actionable request faults and explicit host decisions.
func shouldExposeResponsesUpstreamError(errMsg *handlers.ErrorMessage) bool {
	if errMsg == nil {
		return false
	}
	status := responsesWebsocketErrorStatus(errMsg)
	return errors.Is(errMsg.Error, executionregistry.ErrInferencePaused) ||
		isResponsesSchedulerRejection(errMsg.Error) || isResponsesWebsocketOverloadError(errMsg) ||
		isResponsesTerminalRejection(errMsg) || clienterror.IsRequestFault(status, errMsg.Error)
}

func isResponsesTerminalRejection(msg *handlers.ErrorMessage) bool {
	if msg == nil {
		return false
	}
	status := responsesWebsocketErrorStatus(msg)
	if coreauth.IsTerminalAuthError(msg.Error) || handlers.IsTerminalTOS(status, msg.Error) {
		return true
	}
	if status != http.StatusTooManyRequests {
		return false
	}
	if handlers.IsModelCooldown(msg.Error) {
		return true
	}
	return responsesQuotaCode(responsesWebsocketErrorBody(msg.Error)) != ""
}

func responsesQuotaCode(body []byte) string {
	for _, path := range []string{
		"error.code", "response.error.code", "body.error.code", "code",
		"error.type", "response.error.type", "body.error.type", "type",
	} {
		value := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, path).Str))
		switch value {
		case "usage_limit_reached", "model_cooldown", "subscription_sharing_usage_limit_exceeded":
			return value
		}
	}
	return ""
}

func shouldReplayResponsesWebsocketPinnedAuthFailure(errMsg *handlers.ErrorMessage) bool {
	if errMsg == nil || handlers.IsNonReplayableError(errMsg.Error) ||
		!isResponsesWebsocketEarlyRejection(errMsg.Error) {
		return false
	}
	var failure cliproxyexecutor.ExecutionDispositionError
	if !errors.As(errMsg.Error, &failure) {
		return false
	}
	switch failure.ExecutionDisposition().RetryDirective {
	case cliproxyexecutor.RetryDirectiveSameAuthAfterRefresh, cliproxyexecutor.RetryDirectiveNextAuth,
		cliproxyexecutor.RetryDirectiveRetryAfter:
		status := responsesWebsocketErrorStatus(errMsg)
		return status == http.StatusUnauthorized || status == http.StatusTooManyRequests ||
			isResponsesWebsocketOverloadError(errMsg)
	default:
		return false
	}
}

func isResponsesWebsocketEarlyRejection(err error) bool {
	var failure cliproxyexecutor.ExecutionDispositionError
	if !errors.As(err, &failure) || failure == nil {
		return false
	}
	disposition := failure.ExecutionDisposition()
	return disposition.Outcome == cliproxyexecutor.ExecutionOutcomeRejectedBeforeProcessing &&
		(disposition.DispatchPhase == cliproxyexecutor.DispatchPhaseNotSent ||
			disposition.DispatchPhase == cliproxyexecutor.DispatchPhaseMaybeSent)
}

func normalizeResponsesWebsocketRequestWithMode(
	rawJSON []byte,
	lastRequest []byte,
	lastResponseOutput []byte,
	allowIncrementalInputWithPreviousResponseID bool,
) ([]byte, []byte, *handlers.ErrorMessage) {
	return normalizeResponsesWebsocketRequestWithLastResponseID(
		rawJSON, lastRequest, lastResponseOutput, "", allowIncrementalInputWithPreviousResponseID,
	)
}

func normalizeResponsesWebsocketRequestWithLastResponseID(
	rawJSON []byte,
	lastRequest []byte,
	lastResponseOutput []byte,
	lastResponseID string,
	allowIncrementalInputWithPreviousResponseID bool,
) ([]byte, []byte, *handlers.ErrorMessage) {
	return normalizeResponsesWebsocketRequestWithIncrementalState(
		rawJSON,
		lastRequest,
		lastResponseOutput,
		lastResponseID,
		nil,
		allowIncrementalInputWithPreviousResponseID,
	)
}

func normalizeResponsesWebsocketRequestWithIncrementalState(
	rawJSON []byte,
	lastRequest []byte,
	lastResponseOutput []byte,
	lastResponseID string,
	lastResponsePendingToolCallIDs []string,
	allowIncrementalInputWithPreviousResponseID bool,
) ([]byte, []byte, *handlers.ErrorMessage) {
	requestType := strings.TrimSpace(gjson.GetBytes(rawJSON, "type").String())
	switch requestType {
	case wsRequestTypeCreate:
		if len(lastRequest) == 0 {
			return normalizeResponseCreateRequest(rawJSON)
		}
		return normalizeResponseSubsequentRequest(
			rawJSON,
			lastRequest,
			lastResponseOutput,
			lastResponseID,
			lastResponsePendingToolCallIDs,
			allowIncrementalInputWithPreviousResponseID,
		)
	case wsRequestTypeAppend:
		return normalizeResponseSubsequentRequest(
			rawJSON,
			lastRequest,
			lastResponseOutput,
			lastResponseID,
			lastResponsePendingToolCallIDs,
			allowIncrementalInputWithPreviousResponseID,
		)
	default:
		return nil, lastRequest, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("unsupported websocket request type: %s", requestType),
		}
	}
}

func normalizeResponseCreateRequest(rawJSON []byte) ([]byte, []byte, *handlers.ErrorMessage) {
	input := gjson.GetBytes(rawJSON, "input")
	if input.Exists() && !input.IsArray() {
		return nil, nil, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("websocket request requires array field: input"),
		}
	}

	normalized, errDelete := sjson.DeleteBytes(rawJSON, "type")
	if errDelete != nil {
		normalized = bytes.Clone(rawJSON)
	}
	normalized, _ = sjson.SetBytes(normalized, "stream", true)
	if !gjson.GetBytes(normalized, "input").Exists() {
		normalized, _ = sjson.SetRawBytes(normalized, "input", []byte("[]"))
	}

	modelName := strings.TrimSpace(gjson.GetBytes(normalized, "model").String())
	if modelName == "" {
		return nil, nil, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("missing model in response.create request"),
		}
	}
	return normalized, bytes.Clone(normalized), nil
}

func normalizeResponseSubsequentRequest(
	rawJSON []byte,
	lastRequest []byte,
	lastResponseOutput []byte,
	lastResponseID string,
	lastResponsePendingToolCallIDs []string,
	allowIncrementalInputWithPreviousResponseID bool,
) ([]byte, []byte, *handlers.ErrorMessage) {
	if len(lastRequest) == 0 {
		return nil, lastRequest, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("websocket request received before response.create"),
		}
	}

	nextInput := gjson.GetBytes(rawJSON, "input")
	if !nextInput.Exists() || !nextInput.IsArray() {
		return nil, lastRequest, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("websocket request requires array field: input"),
		}
	}
	if shouldReplaceCodexLocalCompactionTranscript(rawJSON, nextInput) {
		normalized := normalizeResponseTranscriptReplacement(rawJSON, lastRequest)
		return normalized, bytes.Clone(normalized), nil
	}

	if allowIncrementalInputWithPreviousResponseID {
		prev := strings.TrimSpace(gjson.GetBytes(rawJSON, "previous_response_id").String())
		if prev == "" {
			if !inputSatisfiesPendingToolCalls(nextInput, lastResponsePendingToolCallIDs) {
				normalized := normalizeResponseTranscriptReplacement(rawJSON, lastRequest)
				return normalized, bytes.Clone(normalized), nil
			}
			prev = strings.TrimSpace(lastResponseID)
		}
		if prev != "" {
			normalized, errDelete := sjson.DeleteBytes(rawJSON, "type")
			if errDelete != nil {
				normalized = bytes.Clone(rawJSON)
			}
			normalized, _ = sjson.SetBytes(normalized, "previous_response_id", prev)
			normalized = applyResponsesWebsocketContinuationDefaults(normalized, lastRequest)
			return normalized, bytes.Clone(normalized), nil
		}
	}

	mergedInput, errMerge := mergeResponsesWebsocketInput(lastRequest, lastResponseOutput, nextInput.Raw)
	if errMerge != nil {
		return nil, lastRequest, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      errMerge,
		}
	}

	// Apply defaults before inserting the large transcript so each field edit stays small.
	normalized := normalizeResponseTranscriptReplacement(rawJSON, lastRequest)
	normalized, errSet := sjson.SetRawBytes(normalized, "input", mergedInput)
	if errSet != nil {
		return nil, lastRequest, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("failed to merge websocket input: %w", errSet),
		}
	}
	return normalized, normalized, nil
}

type responsesWebsocketItem[Raw json.RawMessage | string] struct {
	raw      Raw
	itemType string
	id       string
	callID   string
}

type responsesWebsocketInputItem = responsesWebsocketItem[json.RawMessage]
type responsesWebsocketMergeInputItem = responsesWebsocketItem[string]

func mergeResponsesWebsocketInput(
	lastRequest []byte,
	lastResponseOutput []byte,
	appendRaw string,
) ([]byte, error) {
	previousInput, errPrevious := responsesWebsocketPreviousInputNoCopy(lastRequest)
	if errPrevious != nil {
		return nil, fmt.Errorf("invalid previous request input: %w", errPrevious)
	}
	items, errExisting := appendResponsesWebsocketMergeInputResult(nil, previousInput)
	if errExisting != nil {
		return nil, fmt.Errorf("invalid previous request input: %w", errExisting)
	}

	trimmedResponse := bytes.TrimSpace(lastResponseOutput)
	if len(trimmedResponse) > 0 && trimmedResponse[0] == '[' && json.Valid(trimmedResponse) {
		responseInput := util.ParseGJSONBytesNoCopy(trimmedResponse)
		if inputContainsFullTranscript(responseInput) {
			items = slices.DeleteFunc(
				items, func(item responsesWebsocketMergeInputItem) bool {
					return item.itemType == "compaction_trigger"
				},
			)
		}
		responseStart := len(items)
		var errResponse error
		items, errResponse = appendResponsesWebsocketMergeInputResult(items, responseInput)
		if errResponse != nil {
			return nil, fmt.Errorf("invalid previous response output: %w", errResponse)
		}
		for i := responseStart; i < len(items); i++ {
			items[i].raw = sanitizeResponsesReplayOutput(items[i].raw)
		}
	}

	items, errAppend := appendResponsesWebsocketMergeInputItems(items, appendRaw)
	if errAppend != nil {
		return nil, fmt.Errorf("invalid request input: %w", errAppend)
	}

	items = dedupeResponsesWebsocketMergeFunctionCalls(items)
	items = dedupeResponsesWebsocketInputItems(items)
	return marshalResponsesWebsocketMergeInputItems(items), nil
}

func responsesWebsocketPreviousInputNoCopy(lastRequest []byte) (gjson.Result, error) {
	if !json.Valid(lastRequest) {
		return gjson.Result{}, responsesWebsocketPreviousInputDecodeError(lastRequest)
	}

	root := util.ParseGJSONBytesNoCopy(lastRequest)
	if root.Type == gjson.Null {
		return gjson.Parse("[]"), nil
	}
	if !root.IsObject() {
		return gjson.Result{}, responsesWebsocketPreviousInputDecodeError(lastRequest)
	}

	var input gjson.Result
	inputFound := false
	invalidInput := false
	root.ForEach(
		func(key, value gjson.Result) bool {
			if !strings.EqualFold(key.String(), "input") {
				return true
			}
			inputFound = true
			input = value
			if value.Type != gjson.Null && !value.IsArray() {
				invalidInput = true
			}
			return true
		},
	)
	if invalidInput {
		return gjson.Result{}, responsesWebsocketPreviousInputDecodeError(lastRequest)
	}
	if !inputFound || input.Type == gjson.Null {
		return gjson.Parse("[]"), nil
	}
	return input, nil
}

func responsesWebsocketPreviousInputDecodeError(lastRequest []byte) error {
	var previousRequest struct {
		Input []json.RawMessage `json:"input"`
	}
	return json.Unmarshal(lastRequest, &previousRequest)
}

func appendResponsesWebsocketMergeInputItems(
	items []responsesWebsocketMergeInputItem,
	rawArray string,
) ([]responsesWebsocketMergeInputItem, error) {
	rawArray = strings.TrimSpace(rawArray)
	if rawArray == "" {
		rawArray = "[]"
	}
	parsed := gjson.Parse(rawArray)
	if gjson.Valid(rawArray) {
		return appendResponsesWebsocketMergeInputResult(items, parsed)
	}

	var rawItems []json.RawMessage
	if errUnmarshal := json.Unmarshal([]byte(rawArray), &rawItems); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	return items, nil
}

func appendResponsesWebsocketMergeInputResult(
	items []responsesWebsocketMergeInputItem,
	input gjson.Result,
) ([]responsesWebsocketMergeInputItem, error) {
	if input.Type == gjson.Null {
		return items, nil
	}
	if !input.IsArray() {
		var rawItems []json.RawMessage
		if errUnmarshal := json.Unmarshal([]byte(input.Raw), &rawItems); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		return items, nil
	}

	rawItems := input.Array()
	items = slices.Grow(items, len(rawItems))
	for _, rawItem := range rawItems {
		item := responsesWebsocketMergeInputItem{raw: rawItem.Raw}
		if rawItem.IsObject() {
			rawItem.ForEach(
				func(key, value gjson.Result) bool {
					metadataKey := key.String()
					switch {
					case strings.EqualFold(metadataKey, "type"):
						item.itemType = strings.TrimSpace(value.String())
					case strings.EqualFold(metadataKey, "id"):
						item.id = strings.TrimSpace(value.String())
					case strings.EqualFold(metadataKey, "call_id"):
						item.callID = strings.TrimSpace(value.String())
					}
					return true
				},
			)
		}
		items = append(items, item)
	}
	return items, nil
}

func dedupeResponsesWebsocketMergeFunctionCalls(
	items []responsesWebsocketMergeInputItem,
) []responsesWebsocketMergeInputItem {
	seenCallIDs := make(map[string]struct{}, len(items))
	filtered := items[:0]
	for _, item := range items {
		if isResponsesToolCallType(item.itemType) && item.callID != "" {
			if _, ok := seenCallIDs[item.callID]; ok {
				continue
			}
			seenCallIDs[item.callID] = struct{}{}
		}
		filtered = append(filtered, item)
	}
	clear(items[len(filtered):])
	return filtered
}

func marshalResponsesWebsocketMergeInputItems(items []responsesWebsocketMergeInputItem) []byte {
	outputLength := 2
	if len(items) > 1 {
		outputLength += len(items) - 1
	}
	for _, item := range items {
		outputLength += len(item.raw)
	}

	out := make([]byte, 0, outputLength)
	out = append(out, '[')
	for index, item := range items {
		if index > 0 {
			out = append(out, ',')
		}
		out = append(out, item.raw...)
	}
	out = append(out, ']')
	return out
}

func inputContainsFullTranscript(input gjson.Result) bool {
	if !input.IsArray() {
		return false
	}
	for _, item := range input.Array() {
		switch strings.TrimSpace(item.Get("type").String()) {
		case "compaction", "compaction_summary":
			return true
		}
	}
	return false
}

func parseResponsesWebsocketInputItem(rawItem json.RawMessage) (responsesWebsocketInputItem, error) {
	item := responsesWebsocketInputItem{raw: rawItem}
	trimmed := bytes.TrimSpace(rawItem)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return item, nil
	}
	var metadata struct {
		Type   json.RawMessage `json:"type"`
		ID     json.RawMessage `json:"id"`
		CallID json.RawMessage `json:"call_id"`
	}
	if errUnmarshal := json.Unmarshal(trimmed, &metadata); errUnmarshal != nil {
		return responsesWebsocketInputItem{}, errUnmarshal
	}
	item.itemType = responsesWebsocketMetadataString(metadata.Type)
	item.id = responsesWebsocketMetadataString(metadata.ID)
	item.callID = responsesWebsocketMetadataString(metadata.CallID)
	return item, nil
}

func responsesWebsocketMetadataString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	if raw[0] == '"' {
		var value string
		if errUnmarshal := json.Unmarshal(raw, &value); errUnmarshal == nil {
			return strings.TrimSpace(value)
		}
	}
	return strings.TrimSpace(string(raw))
}

func marshalResponsesWebsocketInputItems(items []responsesWebsocketInputItem) (string, error) {
	rawItems := make([]json.RawMessage, len(items))
	for index := range items {
		rawItems[index] = items[index].raw
	}
	out, errMarshal := json.Marshal(rawItems)
	if errMarshal != nil {
		return "", errMarshal
	}
	return string(out), nil
}

func dedupeResponsesWebsocketInputItems[Raw json.RawMessage | string](
	items []responsesWebsocketItem[Raw],
) []responsesWebsocketItem[Raw] {
	referencedCallIDs := make(map[string]struct{}, len(items))
	for _, item := range items {
		if isResponsesToolCallOutputType(item.itemType) && item.callID != "" {
			referencedCallIDs[item.callID] = struct{}{}
		}
	}

	keepIndexByID := make(map[string]int, len(items))
	keepReferencedByID := make(map[string]bool, len(items))
	for index, item := range items {
		if item.id == "" {
			continue
		}
		_, referenced := referencedCallIDs[item.callID]
		referenced = referenced && item.callID != ""
		if _, seen := keepIndexByID[item.id]; !seen {
			keepIndexByID[item.id] = index
			keepReferencedByID[item.id] = referenced
			continue
		}
		if referenced || !keepReferencedByID[item.id] {
			keepIndexByID[item.id] = index
			keepReferencedByID[item.id] = referenced
		}
	}

	filtered := items[:0]
	for index, item := range items {
		if item.id != "" && keepIndexByID[item.id] != index {
			continue
		}
		filtered = append(filtered, item)
	}
	clear(items[len(filtered):])
	return filtered
}

func inputSatisfiesPendingToolCalls(input gjson.Result, pendingCallIDs []string) bool {
	if len(pendingCallIDs) == 0 {
		return true
	}
	if !input.IsArray() {
		return false
	}
	outputs := make(map[string]struct{}, len(pendingCallIDs))
	for _, item := range input.Array() {
		switch strings.TrimSpace(item.Get("type").String()) {
		case "function_call_output", "custom_tool_call_output":
			callID := strings.TrimSpace(item.Get("call_id").String())
			if callID != "" {
				outputs[callID] = struct{}{}
			}
		}
	}
	for _, callID := range pendingCallIDs {
		callID = strings.TrimSpace(callID)
		if callID == "" {
			continue
		}
		if _, ok := outputs[callID]; !ok {
			return false
		}
	}
	return true
}

func normalizeResponseTranscriptReplacementRetry(
	rawJSON []byte,
	lastRequest []byte,
) ([]byte, *handlers.ErrorMessage) {
	requestType := strings.TrimSpace(gjson.GetBytes(rawJSON, "type").String())
	if requestType != wsRequestTypeCreate && requestType != wsRequestTypeAppend {
		return nil, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("unsupported websocket request type: %s", requestType),
		}
	}
	input := gjson.GetBytes(rawJSON, "input")
	if !input.Exists() || !input.IsArray() {
		return nil, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("websocket request requires array field: input"),
		}
	}

	normalized := normalizeResponseTranscriptReplacement(rawJSON, lastRequest)
	if strings.TrimSpace(gjson.GetBytes(normalized, "model").String()) == "" {
		return nil, &handlers.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("missing model in response.create request"),
		}
	}
	return normalized, nil
}

func normalizeResponseTranscriptReplacement(rawJSON []byte, lastRequest []byte) []byte {
	normalized, errDelete := sjson.DeleteBytes(rawJSON, "type")
	if errDelete != nil {
		normalized = bytes.Clone(rawJSON)
	}
	normalized, _ = sjson.DeleteBytes(normalized, "previous_response_id")
	return bytes.Clone(applyResponsesWebsocketContinuationDefaults(normalized, lastRequest))
}

func applyResponsesWebsocketContinuationDefaults(normalized, lastRequest []byte) []byte {
	if !gjson.GetBytes(normalized, "model").Exists() {
		modelName := strings.TrimSpace(gjson.GetBytes(lastRequest, "model").String())
		if modelName != "" {
			normalized, _ = sjson.SetBytes(normalized, "model", modelName)
		}
	}
	if !gjson.GetBytes(normalized, "instructions").Exists() {
		instructions := gjson.GetBytes(lastRequest, "instructions")
		if instructions.Exists() {
			normalized, _ = sjson.SetRawBytes(normalized, "instructions", []byte(instructions.Raw))
		}
	}
	normalized, _ = sjson.SetBytes(normalized, "stream", true)
	return normalized
}

// sendWebsocketError logs, writes, and records an error event on the WebSocket connection.
// Returns the serialized error payload and any write error.
func (h *ResponsesAPIHandler) sendWebsocketError(
	c *gin.Context,
	writer *responsesWebsocketWriter,
	errMsg *handlers.ErrorMessage,
	wsTimelineLog *websocketTimelineRecorder,
	sessionID string,
) ([]byte, error) {
	h.LoggingAPIResponseError(util.WithGinContext(context.Background(), c), errMsg)
	markAPIResponseTimestamp(c)
	errorPayload, errWrite := writeResponsesWebsocketError(writer, errMsg)
	appendWebsocketEvent(wsTimelineLog, "response", errorPayload)
	log.Infof(
		"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
		sessionID,
		websocket.TextMessage,
		websocketPayloadEventType(errorPayload),
		websocketPayloadPreview(errorPayload),
	)
	return errorPayload, errWrite
}

type responsesWebsocketDisconnect struct {
	target *handlers.ExecutionTarget
	err    error
}

type responsesWebsocketForwardOptions struct {
	executionTarget          *handlers.ExecutionTarget
	upstreamErrors           <-chan responsesWebsocketDisconnect
	onSuccessfulTerminal     func()
	preserveCompletionOutput func() bool
	toolCacheTurn            *responsesWebsocketToolCacheTurn
	suppressError            func(*handlers.ErrorMessage) bool
	keepAliveInterval        *time.Duration
	localInterrupt           *responsesLocalInterrupt
	requireTransportTerminal bool
	keepSocketOnEarlyReject  bool
}

func (h *ResponsesAPIHandler) forwardResponsesWebsocket(
	c *gin.Context,
	writer *responsesWebsocketWriter,
	cancel handlers.APIHandlerCancelFunc,
	data <-chan cliproxyexecutor.StreamChunk,
	errs <-chan *handlers.ErrorMessage,
	wsTimelineLog *websocketTimelineRecorder,
	sessionID string,
	downstreamSessionKey string,
	options ...responsesWebsocketForwardOptions,
) ([]byte, string, []string, *handlers.ErrorMessage, error) {
	var opts responsesWebsocketForwardOptions
	if len(options) > 0 {
		opts = options[0]
	}
	completed := false
	transportCompleted := false
	var incomplete *handlers.ErrorMessage
	var terminalTimer *time.Timer
	var terminalWait <-chan time.Time
	defer func() {
		if terminalTimer != nil {
			terminalTimer.Stop()
		}
	}()
	armTerminalWait := func() {
		wait := writer.writeTimeout
		if wait <= 0 {
			wait = responsesWebsocketWriteTimeout
		}
		if terminalTimer == nil {
			terminalTimer = time.NewTimer(wait)
			terminalWait = terminalTimer.C
		} else {
			terminalTimer.Reset(wait)
		}
	}
	wrotePayload := false
	var droppedSeq int64
	var pendingEvent string
	codexClient := isCodexResponsesClientRequest(c, h.BaseAPIHandler)
	completedOutput := []byte("[]")
	completedResponseID := ""
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	pendingToolCallIDs := map[string]struct{}{}

	terminateUpstreamError := func(errMsg *handlers.ErrorMessage, payload []byte) (bool, bool, error) {
		if errMsg == nil {
			return false, false, nil
		}
		h.LoggingAPIResponseError(util.WithGinContext(context.Background(), c), errMsg)
		if !wrotePayload && opts.suppressError != nil && opts.suppressError(errMsg) {
			return true, false, nil
		}
		if opts.executionTarget != nil && errMsg.Error != nil {
			annotated := *errMsg
			annotated.Error = opts.executionTarget.AnnotatePoolRetryAfter(h.AuthManager, errMsg.Error)
			errMsg = &annotated
		}
		markAPIResponseTimestamp(c)
		if matched, wrote, errClose := writer.closeForUpstreamError(errMsg.Error); matched {
			if errClose != nil && !isWebsocketConnectionClosedError(errClose) {
				return false, wrote, errClose
			}
			return false, wrote, websocket.ErrCloseSent
		}
		if opts.keepSocketOnEarlyReject && !wrotePayload && isResponsesWebsocketEarlyRejection(errMsg.Error) &&
			shouldExposeResponsesUpstreamError(errMsg) && !isResponsesWebsocketOverloadError(errMsg) &&
			!isResponsesTerminalRejection(errMsg) {
			errorPayload, err := writeResponsesWebsocketError(writer, sanitizeOpenAIUpstreamError(errMsg))
			appendWebsocketEvent(wsTimelineLog, "response", errorPayload)
			return false, err == nil, err
		}
		errorPayload, wrote, errTerminate := writeResponsesWebsocketTerminalError(
			writer, wsTimelineLog, errMsg, payload, droppedSeq,
		)
		if wrote {
			log.Infof(
				"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
				sessionID,
				websocket.TextMessage,
				websocketPayloadEventType(errorPayload),
				websocketPayloadPreview(errorPayload),
			)
		}
		return false, wrote, errTerminate
	}

	forwardFailure := func(errMsg *handlers.ErrorMessage, payload []byte) (
		[]byte,
		string,
		[]string,
		*handlers.ErrorMessage,
		error,
	) {
		var deliveryErr, forwardErr error
		switch {
		case completed:
			// A late transport failure must not emit another terminal or make this turn replayable.
			deliveryErr, forwardErr = errMsg.Error, errMsg.Error
		case context.Cause(c.Request.Context()) != nil:
			deliveryErr = context.Cause(c.Request.Context())
			forwardErr = errors.Join(errMsg.Error, deliveryErr)
			h.LoggingAPIResponseError(util.WithGinContext(context.Background(), c), errMsg)
		default:
			suppressed, delivered, err := terminateUpstreamError(errMsg, payload)
			forwardErr = err
			if !suppressed && !delivered {
				deliveryErr = err
			}
		}
		handlers.AcknowledgeStreamError(errMsg, deliveryErr)
		cancel(errMsg.Error)
		return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, forwardErr
	}

	var keepAliveTicker *time.Ticker
	var keepAliveC <-chan time.Time
	keepAliveInterval := time.Duration(0)
	if opts.keepAliveInterval != nil {
		keepAliveInterval = *opts.keepAliveInterval
	}
	if keepAliveInterval > 0 {
		keepAliveTicker = time.NewTicker(keepAliveInterval)
		defer keepAliveTicker.Stop()
		keepAliveC = keepAliveTicker.C
	}
	if opts.localInterrupt != nil {
		opts.localInterrupt.begin()
		defer opts.localInterrupt.end()
	}
	localFrames := opts.localInterrupt.framesChan()

	for {
		select {
		case <-terminalWait:
			message := &handlers.ErrorMessage{
				StatusCode: http.StatusBadGateway,
				Error:      errors.New("responses stream timed out waiting for transport completion"),
			}
			return forwardFailure(message, nil)
		case disconnected := <-opts.upstreamErrors:
			if disconnected.target != opts.executionTarget {
				continue
			}
			return forwardFailure(
				&handlers.ErrorMessage{
					StatusCode: clienterror.HTTPStatusFromErrorOr(
						disconnected.err, http.StatusBadGateway,
					), Error: disconnected.err,
				}, nil,
			)
		case interruptPayload := <-localFrames:
			return completeResponsesWebsocketLocalInterrupt(
				c, writer, wsTimelineLog, cancel, interruptPayload,
				outputItemsByIndex, outputItemsFallback, pendingToolCallIDs,
			)
		case <-c.Request.Context().Done():
			if errMsg, ok := pendingResponsesWebsocketError(errs); ok {
				return forwardFailure(errMsg, nil)
			}
			cause := context.Cause(c.Request.Context())
			cancel(cause)
			return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, cause
		case <-keepAliveC:
			if errPing := writer.writePing(); errPing != nil {
				cancel(errPing)
				return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, errPing
			}
		case errMsg, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if errMsg != nil {
				return forwardFailure(errMsg, nil)
			}
		case chunk, ok := <-data:
			if !ok {
				if errMsg, hasErr := pendingResponsesWebsocketError(errs); hasErr {
					return forwardFailure(errMsg, nil)
				}
				if !completed {
					errMsg := &handlers.ErrorMessage{
						StatusCode: http.StatusRequestTimeout,
						Error:      fmt.Errorf("stream closed before response.completed"),
					}
					_, _, errTerminate := terminateUpstreamError(errMsg, nil)
					cancel(errMsg.Error)
					return completedOutput, completedResponseID, sortedStringSet(
						pendingToolCallIDs,
					), errMsg, errTerminate
				}
				if incomplete != nil {
					cancel(incomplete.Error)
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, nil
				}
				if opts.requireTransportTerminal && !transportCompleted {
					message := &handlers.ErrorMessage{
						StatusCode: http.StatusBadGateway,
						Error:      errors.New("responses stream closed before transport completion"),
					}
					return forwardFailure(message, nil)
				}
				cancel(nil)
				return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, nil
			}
			if chunk.Err != nil {
				return forwardFailure(
					&handlers.ErrorMessage{
						StatusCode: clienterror.HTTPStatusFromError(chunk.Err), Error: chunk.Err,
						Acknowledge: chunk.Acknowledge,
					}, nil,
				)
			}
			if transportCompleted && (len(chunk.Payload) > 0 || chunk.Terminal) {
				err := errors.New("responses stream emitted data after transport completion")
				if chunk.Acknowledge != nil {
					chunk.Acknowledge(err)
				}
				return forwardFailure(&handlers.ErrorMessage{StatusCode: http.StatusBadGateway, Error: err}, nil)
			}
			if keepAliveTicker != nil && !completed {
				keepAliveTicker.Reset(keepAliveInterval)
			}

			for _, event := range websocketJSONPayloadsFromChunk(chunk.Payload, &pendingEvent) {
				if completed {
					break
				}
				eventType := strings.TrimSpace(gjson.GetBytes(event.payload, "type").Str)
				if shouldFilterPrivateResponsesSSEEvent(event.header, codexClient) ||
					shouldFilterPrivateResponsesSSEEvent(eventType, codexClient) {
					if _, numbered := responsesSequenceNumber(event.payload); numbered {
						droppedSeq++
					}
					continue
				}
				payload := event.payload
				var err error
				if eventType == "" && event.header != "" {
					eventType = event.header
					payload, err = sjson.SetBytes(payload, "type", eventType)
				}
				if eventType == "response.created" {
					droppedSeq = 0
					clear(outputItemsByIndex)
					outputItemsFallback = nil
					clear(pendingToolCallIDs)
				}
				if err == nil {
					payload, err = shiftResponsesSequence(payload, droppedSeq)
				}
				// Unsuccessful native completions still need a failed transport acknowledgement.
				if err == nil && (eventType == "response.incomplete" || responsesErrorEvent(event.header)) {
					payload, eventType, err = prepareResponsesPayload(payload, event.header, eventType)
				}
				if err != nil {
					return forwardFailure(
						&handlers.ErrorMessage{
							StatusCode: http.StatusBadGateway, Error: err, Acknowledge: chunk.Acknowledge,
						}, nil,
					)
				}
				collectResponsesWebsocketOutputItem(payload, outputItemsByIndex, &outputItemsFallback)
				if eventType == "response.created" && opts.localInterrupt != nil {
					opts.localInterrupt.setResponseID(gjson.GetBytes(payload, "response.id").String())
				}
				if isResponsesWebsocketCompletionEvent(eventType) &&
					(opts.preserveCompletionOutput == nil || !opts.preserveCompletionOutput()) {
					payload = restoreResponsesWebsocketCompletionOutput(
						payload, outputItemsByIndex, outputItemsFallback,
					)
				}
				if opts.toolCacheTurn != nil {
					opts.toolCacheTurn.recordResponse(payload)
				} else {
					recordResponsesWebsocketToolCallsFromPayload(downstreamSessionKey, payload)
				}
				recordPendingToolCallIDsFromPayload(pendingToolCallIDs, payload)
				if responsesErrorEvent(eventType) {
					payloadErrMsg := responsesWebsocketErrorMessageFromPayload(payload)
					payloadErrMsg.Acknowledge = chunk.Acknowledge
					return forwardFailure(payloadErrMsg, payload)
				}
				isTerminal := isResponsesWebsocketCompletionEvent(eventType) || eventType == "response.incomplete"
				markAPIResponseTimestamp(c)
				appendWebsocketEvent(wsTimelineLog, "response", payload)
				status := gjson.GetBytes(payload, "response.status").String()
				successfulTerminal := isTerminal && eventType != "response.incomplete" && status != "incomplete" &&
					status != "failed" && status != "cancelled" && status != "canceled"
				for _, path := range []string{
					"error", "response.error", "incomplete_details", "response.incomplete_details",
				} {
					if field := gjson.GetBytes(payload, path); field.Exists() && field.Type != gjson.Null {
						successfulTerminal = false
					}
				}
				var onDelivered func()
				if successfulTerminal {
					onDelivered = opts.onSuccessfulTerminal
				}
				if errWrite := writer.writeText(payload, onDelivered); errWrite != nil {
					if chunk.Acknowledge != nil {
						chunk.Acknowledge(errWrite)
					}
					log.Warnf(
						"responses websocket: downstream_out write failed id=%s event=%s error=%v",
						sessionID,
						websocketPayloadEventType(payload),
						errWrite,
					)
					cancel(errWrite)
					return completedOutput, completedResponseID, sortedStringSet(
						pendingToolCallIDs,
					), nil, errWrite
				}
				wrotePayload = true
				if isTerminal {
					completed = true
					completedOutput = responseCompletedOutputFromPayload(
						payload, outputItemsByIndex, outputItemsFallback,
					)
					completedResponseID = responseCompletedIDFromPayload(payload)
					if !successfulTerminal {
						incomplete = &handlers.ErrorMessage{
							StatusCode: http.StatusBadGateway, Error: &responsesWebsocketPayloadError{
								status: http.StatusBadGateway, payload: bytes.Clone(payload),
							},
						}
					}
					keepAliveC = nil
					armTerminalWait()
				}
				if completed && localFrames != nil {
					opts.localInterrupt.end()
					localFrames = nil
				}
			}
			if chunk.Terminal && !completed {
				protocolErr := errors.New("responses stream ended before response.completed")
				errMsg := &handlers.ErrorMessage{
					StatusCode: http.StatusBadGateway,
					Error:      protocolErr,
				}
				suppressed, _, errTerminate := terminateUpstreamError(errMsg, nil)
				if chunk.Acknowledge != nil {
					chunk.Acknowledge(errors.Join(protocolErr, errTerminate))
				}
				cancel(protocolErr)
				if suppressed {
					return completedOutput, completedResponseID, sortedStringSet(
						pendingToolCallIDs,
					), errMsg, nil
				}
				return completedOutput, completedResponseID, sortedStringSet(
					pendingToolCallIDs,
				), errMsg, errTerminate
			}
			if chunk.Terminal {
				transportCompleted = true
				armTerminalWait()
			}
			if chunk.Acknowledge != nil {
				if chunk.Terminal && incomplete != nil {
					chunk.Acknowledge(incomplete.Error)
				} else {
					chunk.Acknowledge(nil)
				}
			}
		}
	}
}

func isResponsesWebsocketCompletionEvent(eventType string) bool {
	return eventType == wsEventTypeCompleted || eventType == wsEventTypeDone
}

type responsesWebsocketPayloadError struct {
	status  int
	payload []byte
}

func (e *responsesWebsocketPayloadError) Error() string {
	if e == nil {
		return ""
	}
	return string(e.payload)
}

func (e *responsesWebsocketPayloadError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.status
}

func responsesWebsocketErrorMessageFromPayload(payload []byte) *handlers.ErrorMessage {
	status := responsesPayloadErrorStatus(payload, http.StatusInternalServerError)
	if responsesQuotaCode(payload) == "subscription_sharing_usage_limit_exceeded" {
		status = http.StatusTooManyRequests
	}

	trimmedPayload := bytes.TrimSpace(payload)
	if len(trimmedPayload) > 0 {
		return &handlers.ErrorMessage{
			StatusCode: status,
			Error: &responsesWebsocketPayloadError{
				status:  status,
				payload: bytes.Clone(trimmedPayload),
			},
		}
	}
	return &handlers.ErrorMessage{StatusCode: status, Error: fmt.Errorf("%s", http.StatusText(status))}
}

func pendingResponsesWebsocketError(errs <-chan *handlers.ErrorMessage) (*handlers.ErrorMessage, bool) {
	for errs != nil {
		select {
		case errMsg, ok := <-errs:
			if !ok {
				return nil, false
			}
			if errMsg != nil {
				return errMsg, true
			}
		default:
			return nil, false
		}
	}
	return nil, false
}

func shouldReleaseResponsesWebsocketPinnedAuth(errMsg *handlers.ErrorMessage) bool {
	if errMsg == nil {
		return false
	}
	if clienterror.IsRequestFault(responsesWebsocketErrorStatus(errMsg), errMsg.Error) {
		return false
	}
	if errMsg.Error != nil {
		var authErr *coreauth.Error
		if errors.As(errMsg.Error, &authErr) && authErr != nil {
			switch strings.ToLower(strings.TrimSpace(authErr.Code)) {
			case "pinned_auth_not_found", "auth_removed":
				return true
			}
		}
	}
	switch responsesWebsocketErrorStatus(errMsg) {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

func collectResponsesWebsocketOutputItem(
	payload []byte,
	outputItemsByIndex map[int64][]byte,
	outputItemsFallback *[][]byte,
) {
	if gjson.GetBytes(payload, "type").String() != "response.output_item.done" {
		return
	}
	item := gjson.GetBytes(payload, "item")
	if !item.Exists() || !item.IsObject() {
		return
	}
	outputIndex := gjson.GetBytes(payload, "output_index")
	if outputIndex.Exists() {
		if outputIndex.Type != gjson.Number {
			return
		}
		index, errParse := strconv.ParseInt(outputIndex.Raw, 10, 64)
		if errParse != nil || index < 0 {
			return
		}
		outputItemsByIndex[index] = bytes.Clone([]byte(item.Raw))
		return
	}
	*outputItemsFallback = append(*outputItemsFallback, bytes.Clone([]byte(item.Raw)))
}

func restoreResponsesWebsocketCompletionOutput(
	payload []byte,
	outputItemsByIndex map[int64][]byte,
	outputItemsFallback [][]byte,
) []byte {
	output := gjson.GetBytes(payload, "response.output")
	if output.Exists() && output.IsArray() && len(output.Array()) > 0 {
		reconciledOutput, changed := reconcileResponsesWebsocketCompletionToolCalls(
			output, outputItemsByIndex, outputItemsFallback,
		)
		if !changed {
			return payload
		}
		restored, errSet := sjson.SetRawBytes(payload, "response.output", reconciledOutput)
		if errSet != nil {
			return payload
		}
		return restored
	}
	if len(outputItemsByIndex) == 0 && len(outputItemsFallback) == 0 {
		return payload
	}

	restored, errSet := sjson.SetRawBytes(
		payload,
		"response.output",
		responseCompletedOutputFromPayload(payload, outputItemsByIndex, outputItemsFallback),
	)
	if errSet != nil {
		return payload
	}
	return restored
}

func reconcileResponsesWebsocketCompletionToolCalls(
	output gjson.Result,
	outputItemsByIndex map[int64][]byte,
	outputItemsFallback [][]byte,
) ([]byte, bool) {
	collectedToolCalls := make(map[string]json.RawMessage)
	recordCollectedToolCall := func(raw []byte) {
		item := gjson.ParseBytes(raw)
		if !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		callID := strings.TrimSpace(item.Get("call_id").String())
		collectedToolCalls[callID] = append(json.RawMessage(nil), raw...)
	}

	indexes := make([]int64, 0, len(outputItemsByIndex))
	for index := range outputItemsByIndex {
		indexes = append(indexes, index)
	}
	slices.Sort(
		indexes,
	)
	for _, index := range indexes {
		recordCollectedToolCall(outputItemsByIndex[index])
	}
	for _, item := range outputItemsFallback {
		recordCollectedToolCall(item)
	}
	if len(collectedToolCalls) == 0 {
		return nil, false
	}

	items := output.Array()
	reconciled := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		raw := json.RawMessage(item.Raw)
		if isResponsesToolCallType(item.Get("type").String()) {
			callID := strings.TrimSpace(item.Get("call_id").String())
			if collected, ok := collectedToolCalls[callID]; ok {
				if reconciledItem, itemChanged := reconcileResponsesWebsocketCompletionToolCall(
					item, collected,
				); itemChanged {
					raw = reconciledItem
					changed = true
				}
			}
		}
		reconciled = append(reconciled, raw)
	}
	if !changed {
		return nil, false
	}

	marshaledOutput, errMarshal := json.Marshal(reconciled)
	if errMarshal != nil {
		return nil, false
	}
	return marshaledOutput, true
}

func reconcileResponsesWebsocketCompletionToolCall(
	completed gjson.Result,
	collected json.RawMessage,
) (json.RawMessage, bool) {
	if bytes.Equal([]byte(completed.Raw), collected) {
		return nil, false
	}
	collectedItem := gjson.ParseBytes(collected)
	completedType := strings.TrimSpace(completed.Get("type").String())
	if completedType != strings.TrimSpace(collectedItem.Get("type").String()) {
		return append(json.RawMessage(nil), collected...), true
	}

	fields := []string{"id", "call_id", "name", "status"}
	switch completedType {
	case "function_call":
		fields = append(fields, "arguments")
	case "custom_tool_call":
		fields = append(fields, "input")
	}

	merged := []byte(completed.Raw)
	for _, field := range fields {
		collectedField := collectedItem.Get(field)
		completedField := completed.Get(field)
		if !collectedField.Exists() || completedField.Raw == collectedField.Raw ||
			(completedField.Type == gjson.String && collectedField.Type == gjson.String &&
				completedField.String() == collectedField.String()) {
			continue
		}
		updated, errSet := sjson.SetRawBytes(merged, field, []byte(collectedField.Raw))
		if errSet != nil {
			return append(json.RawMessage(nil), collected...), true
		}
		merged = updated
	}
	if bytes.Equal(merged, []byte(completed.Raw)) {
		return nil, false
	}
	return merged, true
}

func responseCompletedOutputFromPayload(
	payload []byte,
	outputItemsByIndex map[int64][]byte,
	outputItemsFallback [][]byte,
) []byte {
	output := gjson.GetBytes(payload, "response.output")
	if output.Exists() && output.IsArray() && len(output.Array()) > 0 {
		return bytes.Clone([]byte(output.Raw))
	}
	if len(outputItemsByIndex) == 0 && len(outputItemsFallback) == 0 {
		return []byte("[]")
	}

	indexes := make([]int64, 0, len(outputItemsByIndex))
	for index := range outputItemsByIndex {
		indexes = append(indexes, index)
	}
	slices.Sort(
		indexes,
	)

	items := make([]json.RawMessage, 0, len(outputItemsByIndex)+len(outputItemsFallback))
	appendCollectedItem := func(raw []byte) {
		item := gjson.ParseBytes(raw)
		if isResponsesToolCallType(item.Get("type").String()) && !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		items = append(items, append(json.RawMessage(nil), raw...))
	}
	for _, index := range indexes {
		appendCollectedItem(outputItemsByIndex[index])
	}
	for _, item := range outputItemsFallback {
		appendCollectedItem(item)
	}

	marshaledOutput, err := json.Marshal(items)
	if err != nil {
		return []byte("[]")
	}
	return marshaledOutput
}

func responseCompletedIDFromPayload(payload []byte) string {
	return strings.TrimSpace(gjson.GetBytes(payload, "response.id").String())
}

func recordPendingToolCallIDsFromPayload(pending map[string]struct{}, payload []byte) {
	if pending == nil || len(payload) == 0 {
		return
	}
	updatePendingToolCallIDsFromItem(pending, gjson.GetBytes(payload, "item"))
	output := gjson.GetBytes(payload, "response.output")
	if output.IsArray() {
		for _, item := range output.Array() {
			updatePendingToolCallIDsFromItem(pending, item)
		}
	}
}

func updatePendingToolCallIDsFromItem(pending map[string]struct{}, item gjson.Result) {
	if pending == nil || !item.Exists() {
		return
	}
	switch strings.TrimSpace(item.Get("type").String()) {
	case "function_call", "custom_tool_call":
		if !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		callID := strings.TrimSpace(item.Get("call_id").String())
		pending[callID] = struct{}{}
	case "function_call_output", "custom_tool_call_output":
		callID := strings.TrimSpace(item.Get("call_id").String())
		if callID != "" {
			delete(pending, callID)
		}
	}
}

func sortedStringSet(values map[string]struct{}) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

type responsesWebsocketEvent struct {
	header  string
	payload []byte
}

func websocketJSONPayloadsFromChunk(chunk []byte, pendingEvent *string) []responsesWebsocketEvent {
	var events []responsesWebsocketEvent
	add := func(payload []byte) {
		events = append(events, responsesWebsocketEvent{header: *pendingEvent, payload: bytes.Clone(payload)})
		*pendingEvent = ""
	}
	// Native JSON and translated SSE share this path. The event line can arrive in a separate chunk.
	trimmed := bytes.TrimSpace(chunk)
	if data, ok := bytes.CutPrefix(trimmed, []byte("data:")); ok {
		trimmed = bytes.TrimSpace(data)
	}
	if len(trimmed) > 0 && json.Valid(trimmed) {
		add(trimmed)
		return events
	}
	for raw := range bytes.Lines(chunk) {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			*pendingEvent = ""
			continue
		}
		if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			*pendingEvent = string(bytes.TrimSpace(name))
			continue
		}
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			line = bytes.TrimSpace(data)
		}
		if len(line) != 0 && !bytes.Equal(line, []byte(wsDoneMarker)) && json.Valid(line) {
			add(line)
		}
	}
	return events
}

func writeResponsesWebsocketTerminalError(
	writer *responsesWebsocketWriter,
	wsTimelineLog *websocketTimelineRecorder,
	errMsg *handlers.ErrorMessage,
	payload []byte,
	dropped int64,
) ([]byte, bool, error) {
	seq, numbered := responsesSequenceNumber(payload)
	if len(payload) == 0 {
		seq, numbered = responsesErrorSequence(errMsg)
		seq = max(0, seq-dropped)
	}
	if !shouldExposeResponsesUpstreamError(errMsg) {
		if errMsg != nil && errMsg.Error != nil {
			appendWebsocketEvent(wsTimelineLog, "disconnect", []byte(errMsg.Error.Error()))
		}
		errMsg = &handlers.ErrorMessage{
			StatusCode: http.StatusBadGateway,
			Error:      errors.New(http.StatusText(http.StatusBadGateway)),
		}
		payload = nil
	}

	overload := isResponsesWebsocketOverloadError(errMsg)
	if isResponsesTerminalRejection(errMsg) ||
		clienterror.IsUnauthorizedClient(responsesWebsocketErrorStatus(errMsg), errMsg.Error, "") {
		payload = nil
		overload = false
	}
	if overload {
		cleaned := *errMsg
		cleaned.Error = &openAIUpstreamClientError{
			message: `{"error":{"type":"service_unavailable_error","code":"server_is_overloaded",` +
				`"message":"Upstream server is overloaded"}}`,
			cause: errMsg.Error,
		}
		cleaned.Addon = responsesWebsocketRetryHeaders(errMsg)
		errMsg = &cleaned
		payload = nil
	}
	if len(payload) != 0 {
		var err error
		payload, err = sanitizeOpenAIWebsocketErrorFrame(payload)
		if err != nil {
			return nil, false, err
		}
	}
	if len(payload) == 0 {
		var errBuild error
		payload, errBuild = buildResponsesWebsocketErrorPayload(errMsg)
		if errBuild != nil {
			_, _ = writer.closeWithoutError()
			return nil, false, errBuild
		}
	}

	if numbered && !gjson.GetBytes(payload, "sequence_number").Exists() {
		var err error
		payload, err = sjson.SetBytes(payload, "sequence_number", seq)
		if err != nil {
			return nil, false, err
		}
	}
	var wrote bool
	var errClose error
	if overload {
		wrote, errClose = writer.closeWithPayloadAndCloseFrame(
			payload, websocket.CloseTryAgainLater, "upstream overloaded",
		)
	} else {
		wrote, errClose = writer.closeWithPayload(payload)
	}
	if wrote {
		appendWebsocketEvent(wsTimelineLog, "response", payload)
	}
	if errClose != nil && !isWebsocketConnectionClosedError(errClose) {
		return payload, wrote, errClose
	}
	return payload, wrote, websocket.ErrCloseSent
}

func buildResponsesWebsocketErrorPayload(errMsg *handlers.ErrorMessage) ([]byte, error) {
	status := responsesWebsocketErrorStatus(errMsg)
	if status <= 0 {
		status = http.StatusInternalServerError
	}
	errText := http.StatusText(status)
	if errMsg != nil && errMsg.Error != nil && strings.TrimSpace(errMsg.Error.Error()) != "" {
		errText = errMsg.Error.Error()
	}

	var cause error
	if errMsg != nil {
		cause = errMsg.Error
		if handlers.IsModelCooldown(cause) {
			if raw := responsesWebsocketErrorBody(cause); json.Valid(raw) {
				errText = string(raw)
			}
		}
	}
	body := handlers.BuildErrorResponseBodyWithError(status, errText, cause)
	if nested := gjson.GetBytes(body, "response.error"); nested.IsObject() && !gjson.GetBytes(body, "error").Exists() {
		body = []byte(`{"error":` + nested.Raw + `}`)
	}
	payload := map[string]any{
		"type":   wsEventTypeError,
		"status": status,
	}

	if errMsg != nil {
		publicHeaders := map[string]string{}
		trusted := coreauth.SafeResponseHeaders(errMsg.Error)
		for key, values := range handlers.FilterUpstreamHeaders(errMsg.Addon) {
			if len(values) == 0 || util.IsSensitiveFieldName(key) || strings.EqualFold(key, "Cookie") ||
				(trusted != nil && (strings.EqualFold(key, "Retry-After") || strings.EqualFold(
					key, "Retry-After-Ms",
				))) {
				continue
			}
			publicHeaders[key] = values[0]
		}
		for key, values := range responsesWebsocketRetryHeaders(errMsg) {
			if len(values) > 0 {
				publicHeaders[key] = values[0]
			}
		}
		if len(publicHeaders) > 0 {
			payload["headers"] = publicHeaders
		}
	}

	if cleaned, errClean := sanitizeOpenAIWebsocketErrorFrame(body); errClean == nil {
		var decoded map[string]json.RawMessage
		if errDecode := json.Unmarshal(cleaned, &decoded); errDecode == nil {
			if inner, ok := decoded["error"]; ok {
				payload["error"] = inner
			} else {
				payload["error"] = decoded
			}
		}
	}

	if _, ok := payload["error"]; !ok {
		payload["error"] = map[string]any{
			"type":    "server_error",
			"message": redactOpenAIUpstreamErrorText(errText),
		}
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func writeResponsesWebsocketError(
	writer *responsesWebsocketWriter,
	errMsg *handlers.ErrorMessage,
) ([]byte, error) {
	payload, errBuild := buildResponsesWebsocketErrorPayload(errMsg)
	if errBuild != nil {
		return nil, errBuild
	}
	return payload, writer.writeText(payload)
}

type websocketTimelineSource interface {
	AppendBytes([]byte) error
	HasPayload() bool
	WritePayloadTo(io.Writer) error
	Cleanup() error
}

type websocketTimelineRecorder struct {
	mu           sync.Mutex
	context      *gin.Context
	source       websocketTimelineSource
	cleanupQueue *internallogging.FileBodySourceCleanupQueue
	fallback     *internallogging.BoundedLogBuffer
	size         int
	truncated    bool
	sourceFailed bool
}

func newWebsocketTimelineRecorder(c *gin.Context) *websocketTimelineRecorder {
	recorder := &websocketTimelineRecorder{
		context:  c,
		fallback: internallogging.NewBoundedLogBuffer(),
	}
	if c == nil {
		return recorder
	}
	if value, exists := c.Get(internallogging.FileBodySourceCleanupQueueContextKey); exists {
		recorder.cleanupQueue, _ = value.(*internallogging.FileBodySourceCleanupQueue)
	}
	if recorder.cleanupQueue == nil {
		recorder.cleanupQueue = &internallogging.FileBodySourceCleanupQueue{}
		c.Set(internallogging.FileBodySourceCleanupQueueContextKey, recorder.cleanupQueue)
	}
	value, exists := c.Get(internallogging.WebsocketTimelineSourceContextKey)
	if !exists {
		return recorder
	}
	source, ok := value.(*internallogging.FileBodySource)
	if ok {
		recorder.source = source
	}
	return recorder
}

func appendWebsocketEvent(recorder *websocketTimelineRecorder, eventType string, payload []byte) {
	if recorder == nil {
		return
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.fallback == nil {
		recorder.fallback = internallogging.NewBoundedLogBuffer()
	}
	trimmedPayload := bytes.TrimSpace(payload)
	if len(trimmedPayload) == 0 || recorder.truncated {
		return
	}

	var event bytes.Buffer
	if recorder.size > 0 {
		event.WriteByte('\n')
	}
	event.WriteString("websocket.")
	event.WriteString(eventType)
	event.WriteByte('\n')
	// 为截断标记预留空间，超额事件整条省略
	if len(trimmedPayload) > wsBodyLogMaxSize-len(wsBodyLogTruncated)-recorder.size-event.Len()-1 {
		event.Reset()
		event.WriteString(wsBodyLogTruncated)
		recorder.truncated = true
	} else {
		event.Write(trimmedPayload)
		event.WriteByte('\n')
	}

	if recorder.source != nil && !recorder.sourceFailed {
		if errAppend := recorder.source.AppendBytes(event.Bytes()); errAppend == nil {
			recorder.size += event.Len()
			return
		} else {
			log.WithError(errAppend).Warn("failed to append websocket timeline log source; using memory fallback")
		}
		recorder.moveSourceToFallback()
	}

	recorder.fallback.Append(event.Bytes())
	recorder.size += event.Len()
}

func (r *websocketTimelineRecorder) moveSourceToFallback() {
	if r == nil || r.source == nil {
		return
	}
	source := r.source
	if source.HasPayload() {
		migrated := internallogging.NewBoundedLogBuffer()
		if errWrite := source.WritePayloadTo(migrated); errWrite != nil {
			r.sourceFailed = true
			log.WithError(errWrite).
				Warn("failed to move websocket timeline log source; retaining source prefix")
			return
		}
		r.fallback.Append(migrated.Bytes())
	}
	r.source = nil
	if r.context != nil {
		r.context.Set(
			internallogging.WebsocketTimelineSourceContextKey,
			(*internallogging.FileBodySource)(nil),
		)
	}
	if errCleanup := source.Cleanup(); errCleanup != nil {
		if fileSource, ok := source.(*internallogging.FileBodySource); ok {
			r.cleanupQueue.Add(fileSource)
		}
		log.WithError(errCleanup).Warn("failed to clean up websocket timeline log source")
	}
}

func (r *websocketTimelineRecorder) String() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fallback == nil {
		return ""
	}
	return r.fallback.String()
}

func websocketPayloadEventType(payload []byte) string {
	eventType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
	if eventType == "" {
		return "-"
	}
	return eventType
}

func websocketPayloadPreview(payload []byte) string {
	trimmedPayload := bytes.TrimSpace(payload)
	if len(trimmedPayload) == 0 {
		return "<empty>"
	}
	preview := trimmedPayload
	if len(preview) > wsPayloadLogMaxSize {
		preview = preview[:wsPayloadLogMaxSize]
	}
	previewText := strings.ReplaceAll(string(preview), "\n", "\\n")
	previewText = strings.ReplaceAll(previewText, "\r", "\\r")
	if len(trimmedPayload) > wsPayloadLogMaxSize {
		return fmt.Sprintf("%s...(truncated,total=%d)", previewText, len(trimmedPayload))
	}
	return previewText
}

func setWebsocketTimelineBody(c *gin.Context, body string) {
	if c == nil {
		return
	}
	trimmedBody := strings.TrimSpace(body)
	if trimmedBody == "" {
		return
	}
	c.Set(wsTimelineBodyKey, []byte(trimmedBody))
}

func markAPIResponseTimestamp(c *gin.Context) {
	if c == nil {
		return
	}
	if _, exists := c.Get("API_RESPONSE_TIMESTAMP"); exists {
		return
	}
	c.Set("API_RESPONSE_TIMESTAMP", time.Now())
}
