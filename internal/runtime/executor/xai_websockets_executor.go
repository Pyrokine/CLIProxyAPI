package executor

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	xaiauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/xai"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gorilla/websocket"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

//goland:noinspection GoUnnecessarilyExportedIdentifiers
type XAIWebsocketsExecutor struct {
	*XAIExecutor

	store   *xaiWebsocketSessionStore
	idStore *xaiWebsocketIDStateStore
}

type xaiWebsocketSessionStore struct {
	mu       sync.Mutex
	sessions map[string]*codexWebsocketSession
}

type xaiWebsocketIDStateStore struct {
	mu        sync.Mutex
	sessions  map[string]*xaiWebsocketIDState
	nextPrune time.Time
	now       func() time.Time
}

type xaiWebsocketCredentialIdentityKey struct{}

type xaiWebsocketStateOwner struct {
	authID, endpoint, proxy, caller, model string
	credential                             [sha256.Size]byte
	generation                             uint64
}

func (o xaiWebsocketStateOwner) connectionIdentity() string {
	return fmt.Sprintf(
		"%x", sha256.Sum256(fmt.Appendf(nil, "%x:%d:%q:%q", o.credential, o.generation, o.caller, o.model)),
	)
}

type xaiWebsocketIDState struct {
	owner                            xaiWebsocketStateOwner
	lastUsed                         time.Time
	inFlight                         int
	requestMu                        sync.Mutex
	mu                               sync.Mutex
	downstreamToUpstream             map[string]string
	sequence                         int
	transcriptInput                  []json.RawMessage
	replayCompactedTranscriptOnReset bool
}

type xaiWebsocketRequestIDMapper struct {
	state                *xaiWebsocketIDState
	downstreamPreviousID string
	upstreamPreviousID   string
	upstreamResponseID   string
	downstreamResponseID string
	prependedTranscript  bool
}

var globalXAIWebsocketSessionStore = &xaiWebsocketSessionStore{
	sessions: make(map[string]*codexWebsocketSession),
}

var globalXAIWebsocketIDStates = &xaiWebsocketIDStateStore{
	sessions: make(map[string]*xaiWebsocketIDState),
}

const (
	maxXAIWebsocketTranscriptItems = 128
	maxXAIWebsocketTranscriptBytes = 1024 * 1024
)

func newXAIWebsocketsExecutor(cfg *config.Config) *XAIWebsocketsExecutor {
	return &XAIWebsocketsExecutor{
		XAIExecutor: newXAIExecutor(cfg),
		store:       globalXAIWebsocketSessionStore,
		idStore:     globalXAIWebsocketIDStates,
	}
}

func (e *XAIWebsocketsExecutor) ExecuteStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (_ *cliproxyexecutor.StreamResult, err error) {
	if e == nil || e.XAIExecutor == nil {
		return nil, fmt.Errorf("xai websockets executor: executor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Alt == "responses/compact" {
		return nil, statusErr{
			code: http.StatusBadRequest,
			msg:  "streaming not supported for /responses/compact",
		}
	}

	executionSessionID := executionSessionIDFromOptions(opts)
	token, baseURL := xaiCreds(auth)
	if baseURL == "" {
		baseURL = xaiauth.DefaultAPIBaseURL
	}
	isCompaction := xaiInputHasItemType(req.Payload, "compaction_trigger")
	var prepared *xaiPreparedRequest
	model := thinking.ParseSuffix(req.Model).ModelName
	if !isCompaction {
		prepared, err = e.prepareResponsesRequestWithContext(
			ctx, auth, req, opts, true, sdktranslator.FormatCodex, baseURL,
		)
		if err != nil {
			return nil, err
		}
		if final := gjson.GetBytes(prepared.body, "model").Str; final != "" {
			model = final
		}
	}
	owner := xaiWebsocketStateOwner{
		endpoint: strings.TrimRight(baseURL, "/"), proxy: effectiveProxyURL(ctx, e.cfg, auth), model: model,
		caller: usage.APIKeyIdentityFromContext(ctx), credential: sha256.Sum256([]byte(token)),
	}
	if owner.caller == "" {
		owner.caller = metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	if auth != nil {
		owner.authID, owner.generation = auth.ID, auth.Generation
	}
	state, releaseState := e.idStore.acquire(executionSessionID, owner)
	if state == nil {
		state = &xaiWebsocketIDState{}
	}
	state.requestMu.Lock()
	releaseStateRequest := func() {
		state.requestMu.Unlock()
		releaseState()
	}
	stateTransferred := false
	defer func() {
		if !stateTransferred {
			releaseStateRequest()
		}
	}()
	idMapper := newXAIWebsocketRequestIDMapper(state, req.Payload)
	if isCompaction {
		if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
			return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
		}
		if executionSessionID != "" {
			sess := e.store.getOrCreate(executionSessionID)
			if sess != nil {
				sess.reqMu.Lock()
				defer sess.reqMu.Unlock()
			}
		}
		return e.executeCompactionTriggerFromWebsocketContext(ctx, auth, req, opts, idMapper)
	}

	prepared.body, err = idMapper.upstreamRequestPayload(prepared.body, gjson.GetBytes(req.Payload, "type").Str)
	if err != nil {
		return nil, err
	}
	prepared.body = buildXAIWebsocketRequestBody(prepared.body)
	reporter := newUsageReporter(ctx, e, prepared.baseModel, auth)
	ctx = reporter.withContext(ctx)
	defer reporter.trackFailure(ctx, &err)
	reporter.setTranslatedReasoningEffort(prepared.body, e.Identifier())

	httpURL := strings.TrimSuffix(baseURL, "/") + "/responses"
	wsURL, err := buildCodexResponsesWebsocketURL(httpURL)
	if err != nil {
		return nil, err
	}

	wsHeaders := applyXAIWebsocketHeaders(auth, token, prepared.sessionID, opts.Headers)
	authID := owner.authID
	credentialHash := owner.connectionIdentity()

	var sess *codexWebsocketSession
	var readCh chan codexWebsocketRead
	if executionSessionID != "" {
		sess = e.store.getOrCreate(executionSessionID)
		if sess != nil {
			sess.reqMu.Lock()
			readCh = make(chan codexWebsocketRead, 4096)
		}
	}
	var connCloser *websocketConnectionCloser
	releaseSessionRequest := func(conn *websocket.Conn) {
		if sess != nil {
			sess.clearActive(conn, readCh)
			sess.reqMu.Unlock()
			return
		}
		if errClose := connCloser.Close(); errClose != nil {
			log.Errorf("xai websockets executor: close websocket error: %v", errClose)
		}
	}

	wsReqBody := prepared.body
	requestType := strings.TrimSpace(gjson.GetBytes(req.Payload, "type").String())
	transcriptReset := idMapper.prependedTranscript ||
		strings.TrimSpace(
			gjson.GetBytes(
				wsReqBody, "previous_response_id",
			).String(),
		) == "" && requestType != "response.append"
	wsReqLog := xaiWebsocketRequestLog(wsURL, wsHeaders, wsReqBody, e.Identifier(), auth)
	recordUpstreamRequest(ctx, e.cfg, wsURL, wsHeaders.Clone(), wsReqBody, e.Identifier(), auth)
	recordAPIWebsocketRequest(ctx, e.cfg, wsReqLog)

	var conn *websocket.Conn
	var respHS *http.Response
	var errDial error
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
		conn = existingXAIWebsocketSessionConn(sess, authID, wsURL, credentialHash, owner.proxy)
		if conn != nil {
			sess.connMu.Lock()
			connCloser = sess.connCloser
			sess.connMu.Unlock()
		}
		if conn == nil {
			releaseSessionRequest(conn)
			return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
		}
	} else {
		dialCtx := context.WithValue(ctx, xaiWebsocketCredentialIdentityKey{}, credentialHash)
		conn, connCloser, respHS, errDial = e.ensureUpstreamConn(dialCtx, auth, sess, authID, wsURL, wsHeaders)
	}
	if errDial != nil {
		releaseSessionRequest(conn)
		bodyErr, normalizedDialErr := xaiWebsocketDialError(respHS, errDial)
		if respHS != nil {
			recordAPIWebsocketUpgradeRejection(
				ctx,
				e.cfg,
				websocketUpgradeRequestLog(wsReqLog),
				respHS.StatusCode,
				respHS.Header.Clone(),
				bodyErr,
				respHS,
			)
		}
		recordAPIResponseError(ctx, e.cfg, normalizedDialErr)
		recordAPIWebsocketError(ctx, e.cfg, "dial", normalizedDialErr)
		return nil, normalizedDialErr
	}
	recordXAIWebsocketHandshake(ctx, e.cfg, respHS, connCloser)
	if errBind := sess.bindExecutionLifecycle(ctx, opts, conn, connCloser); errBind != nil {
		closeWebsocketAfterBindFailure(sess, conn, connCloser)
		releaseSessionRequest(conn)
		return nil, errBind
	}
	if sess == nil {
		logXAIWebsocketConnected(executionSessionID, authID, wsURL)
	} else {
		sess.setActive(conn, readCh)
	}

	if errSend := writeCodexWebsocketMessage(sess, conn, wsReqBody); errSend != nil {
		errSend = mapCodexWebsocketWriteError(sess, conn, errSend)
		if sess != nil {
			e.invalidateUpstreamConn(sess, conn, "send_error", errSend)
		}
		recordAPIResponseError(ctx, e.cfg, errSend)
		recordAPIWebsocketError(ctx, e.cfg, "send", errSend)
		releaseSessionRequest(conn)
		return nil, errSend
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	stateTransferred = true
	go func() {
		defer releaseStateRequest()
		e.streamXAIWebsocketResponses(
			ctx, sess, conn, connCloser, readCh, out, req, opts, auth, prepared, reporter, idMapper, wsReqBody,
			transcriptReset,
		)
	}()
	return &cliproxyexecutor.StreamResult{Headers: websocketStreamResponseHeaders(), Chunks: out}, nil
}

func (e *XAIWebsocketsExecutor) prepareResponsesWebsocketRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	mappers ...*xaiWebsocketRequestIDMapper,
) (*xaiPreparedRequest, error) {
	_, baseURL := xaiCreds(auth)
	if baseURL == "" {
		baseURL = xaiauth.DefaultAPIBaseURL
	}
	prepared, err := e.prepareResponsesRequestWithContext(
		ctx, auth, req, opts, true, sdktranslator.FormatCodex, baseURL,
	)
	if err != nil {
		return nil, err
	}
	if len(mappers) > 0 {
		prepared.body, err = mappers[0].upstreamRequestPayload(
			prepared.body, gjson.GetBytes(req.Payload, "type").String(),
		)
		if err != nil {
			return nil, err
		}
	}
	prepared.body = buildXAIWebsocketRequestBody(prepared.body)
	return prepared, nil
}

func (e *XAIWebsocketsExecutor) streamXAIWebsocketResponses(
	ctx context.Context,
	sess *codexWebsocketSession,
	conn *websocket.Conn,
	connCloser *websocketConnectionCloser,
	readCh chan codexWebsocketRead,
	out chan<- cliproxyexecutor.StreamChunk,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	auth *cliproxyauth.Auth,
	prepared *xaiPreparedRequest,
	reporter *usageReporter,
	idMapper *xaiWebsocketRequestIDMapper,
	requestPayload []byte,
	transcriptReset bool,
) {
	defer close(out)
	if sess == nil && conn != nil {
		defer func() {
			if errClose := connCloser.Close(); errClose != nil {
				log.Errorf("xai websockets executor: close websocket error: %v", errClose)
			}
		}()
	}
	if sess != nil {
		defer func() {
			sess.clearActive(conn, readCh)
			sess.reqMu.Unlock()
		}()
	}
	var param any
	inputTokensHandled := opts.SourceFormat != sdktranslator.FormatClaude ||
		prepared.responseFormat != sdktranslator.FormatClaude
	var observedUsage streamUsageBuffer
	terminalDelivered := false
	defer func() {
		if !terminalDelivered && opts.ExecutionLifecycle != nil {
			opts.ExecutionLifecycle.End("websocket_incomplete")
		}
		if errContext := scannerOrContextError(ctx, nil); errContext != nil && !terminalDelivered {
			reporter.publishFailureWithDetail(ctx, observedUsage.detail, errContext)
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "context_done", errContext)
			}
		}
	}()
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	responseNormalizer := prepared.newResponseNormalizer()
	if cliproxyexecutor.DownstreamWebsocket(ctx) {
		responseNormalizer.restorePatchTools = true
	}
	finishTerminal := func(payload []byte, cacheReplay bool, commitTranscript func()) {
		if cliproxyexecutor.StreamDeliveryAcknowledgement(ctx) {
			delivery := make(chan error, 1)
			var acknowledgeOnce sync.Once
			if !sendXAIWebsocketChunk(
				ctx, out, cliproxyexecutor.StreamChunk{
					Terminal: true,
					Acknowledge: func(errDelivery error) {
						acknowledgeOnce.Do(func() { delivery <- errDelivery })
					},
				},
			) {
				return
			}
			var errDelivery error
			select {
			case errDelivery = <-delivery:
			case <-ctx.Done():
				errDelivery = ctx.Err()
			}
			if errDelivery != nil {
				recordAPIResponseError(ctx, e.cfg, errDelivery)
				reporter.publishFailureWithDetail(ctx, observedUsage.detail, errDelivery)
				if sess != nil {
					e.invalidateUpstreamConn(sess, conn, "downstream_delivery_error", errDelivery)
				}
				return
			}
		}
		if commitTranscript != nil {
			commitTranscript()
		}
		terminalDelivered = true
		usageCtx := context.WithoutCancel(ctx)
		if cacheReplay {
			cacheXAIReasoningReplayFromCompleted(usageCtx, prepared.reasoningReplayScope, payload)
		}
		observedUsage.publish(usageCtx, reporter)
		reporter.ensurePublished(usageCtx)
	}
	translationFailed := func() bool {
		errTranslate := sdktranslator.ResponseTranslationError(&param)
		if errTranslate == nil {
			return false
		}
		errTranslate = markResponseStarted(errTranslate)
		recordAPIResponseError(ctx, e.cfg, errTranslate)
		reporter.publishFailureWithDetail(ctx, observedUsage.detail, errTranslate)
		if sess != nil {
			e.invalidateUpstreamConn(sess, conn, "response_translation_error", errTranslate)
		}
		sendXAIWebsocketChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errTranslate})
		return true
	}
	generateFalse := gjson.GetBytes(requestPayload, "generate").Exists() && !gjson.GetBytes(
		requestPayload, "generate",
	).Bool()
	responseStarted := false

	for {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		msgType, payload, errRead := readCodexWebsocketMessage(ctx, sess, conn, readCh, connCloser)
		if errRead != nil {
			mappedErr := mapCodexWebsocketReadError(errRead)
			if responseStarted {
				mappedErr = markResponseStarted(mappedErr)
			}
			recordAPIResponseError(ctx, e.cfg, mappedErr)
			recordAPIWebsocketError(ctx, e.cfg, "read", mappedErr)
			reporter.publishFailureWithDetail(ctx, observedUsage.detail, mappedErr)
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "read_error", mappedErr)
			}
			sendXAIWebsocketChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: mappedErr})
			return
		}
		if msgType != websocket.TextMessage {
			if msgType == websocket.BinaryMessage {
				errBinary := markResponseStarted(
					fmt.Errorf("xai websockets executor: unexpected binary message"),
				)
				recordAPIResponseError(ctx, e.cfg, errBinary)
				recordAPIWebsocketError(ctx, e.cfg, "unexpected_binary", errBinary)
				reporter.publishFailureWithDetail(ctx, observedUsage.detail, errBinary)
				if sess != nil {
					e.invalidateUpstreamConn(sess, conn, "unexpected_binary", errBinary)
				}
				sendXAIWebsocketChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errBinary})
				return
			}
			continue
		}

		payload = bytes.TrimSpace(payload)
		if len(payload) == 0 {
			continue
		}
		helps.EmitWebSocketResponseEvent(ctx, opts, auth, e.Identifier(), req.Model, payload)
		responseStarted = true
		appendAPIResponseChunk(ctx, e.cfg, payload)
		appendAPIWebsocketResponse(ctx, e.cfg, payload)

		reporter.observeResponseModel(payload)
		observeXAIResponseEvent(&observedUsage, payload)
		if wsErr, ok := parseXAIWebsocketError(payload); ok {
			recordAPIResponseError(ctx, e.cfg, wsErr)
			recordAPIWebsocketError(ctx, e.cfg, "upstream_error", wsErr)
			reporter.publishFailureWithDetail(ctx, observedUsage.detail, wsErr)
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "upstream_error", wsErr)
			}
			sendXAIWebsocketChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: wsErr})
			return
		}

		for _, eventRaw := range xaiNormalizeReasoningSummaryDataEvents(payload) {
			for _, eventPayload := range responseNormalizer.normalize(eventRaw) {
				completedReplay := false
				if len(eventPayload) == 0 {
					continue
				}
				observeResponseTokenEvent(ctx, eventPayload)
				reporter.observeResponseModel(eventPayload)
				eventType := gjson.GetBytes(eventPayload, "type").String()
				if eventErr, ok := parseCodexEventError(eventPayload); ok {
					recordAPIResponseError(ctx, e.cfg, eventErr)
					recordAPIWebsocketError(ctx, e.cfg, "response_error", eventErr)
					reporter.publishFailureWithDetail(ctx, observedUsage.detail, eventErr)
					if sess != nil {
						e.invalidateUpstreamConn(sess, conn, "response_error", eventErr)
					}
					sendXAIWebsocketChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: eventErr})
					return
				}
				var transcriptPayload []byte
				switch eventType {
				case "response.created":
					if generateFalse {
						transcriptPayload = xaiGenerateFalseCompletedPayload(eventPayload)
					}
				case "response.output_item.done":
					xaiCollectOutputItemDone(eventPayload, outputItemsByIndex, &outputItemsFallback)
				case "response.completed", "response.done", "response.incomplete":
					eventPayload = xaiPatchCompletedOutput(
						eventPayload,
						outputItemsByIndex,
						outputItemsFallback,
					)
					eventPayload = xaiNormalizeReasoningSummaryData(eventPayload)
					eventType = gjson.GetBytes(eventPayload, "type").String()
					transcriptPayload = eventPayload
					completedReplay = eventType == "response.completed" || eventType == "response.done"
					if detail, ok := parseCodexUsage(eventPayload); ok {
						observedUsage.observe(
							detail,
							openAIStyleUsageTokenFieldsExist(gjson.GetBytes(eventPayload, "response.usage")),
							detail.ResponseServiceTier != "",
						)
					}
				}
				commitTranscript, errTranscript := idMapper.prepareTranscriptTurn(
					requestPayload, transcriptPayload, transcriptReset,
				)
				if errTranscript != nil {
					errTranscript = markResponseStarted(errTranscript)
					recordAPIResponseError(ctx, e.cfg, errTranscript)
					recordAPIWebsocketError(ctx, e.cfg, "transcript_limit", errTranscript)
					reporter.publishFailureWithDetail(ctx, observedUsage.detail, errTranscript)
					sendXAIWebsocketChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: errTranscript})
					return
				}
				clientPayload := helps.EnsureResponsesUsageDetails(
					idMapper.downstreamResponsePayload(eventPayload),
				)

				if cliproxyexecutor.DownstreamWebsocket(ctx) {
					if !sendXAIWebsocketChunk(ctx, out, cliproxyexecutor.StreamChunk{Payload: clientPayload}) {
						return
					}
					if eventType ==
						"response.completed" ||
						eventType ==
							"response.done" ||
						eventType ==
							"response.incomplete" ||
						eventType == "error" || eventType == "response.error" ||
						eventType == "response.failed" {
						if completedReplay || eventType == "response.incomplete" {
							finishTerminal(eventPayload, completedReplay, commitTranscript)
						}
						return
					}
					if generateFalse && eventType == "response.created" {
						completedPayload := idMapper.downstreamResponsePayload(
							xaiGenerateFalseCompletedPayload(eventPayload),
						)
						if sendXAIWebsocketChunk(
							ctx,
							out,
							cliproxyexecutor.StreamChunk{Payload: completedPayload},
						) {
							finishTerminal(completedPayload, false, commitTranscript)
						}
						return
					}
					continue
				}

				line := append([]byte("data: "), clientPayload...)
				chunks := sdktranslator.TranslateStream(
					ctx,
					prepared.to,
					prepared.responseFormat,
					req.Model,
					prepared.originalPayload,
					prepared.body,
					line,
					&param,
				)
				chunks = estimateClaudeStreamInputTokens(
					ctx,
					chunks,
					prepared.originalPayload,
					&inputTokensHandled,
				)
				if translationFailed() {
					return
				}
				for i := range chunks {
					if !sendXAIWebsocketChunk(ctx, out, cliproxyexecutor.StreamChunk{Payload: chunks[i]}) {
						return
					}
				}
				if eventType ==
					"response.completed" ||
					eventType ==
						"response.done" ||
					eventType ==
						"response.incomplete" ||
					eventType == "error" || eventType == "response.error" ||
					eventType == "response.failed" {
					if completedReplay || eventType == "response.incomplete" {
						finishTerminal(eventPayload, completedReplay && len(chunks) > 0, commitTranscript)
					}
					return
				}
				if generateFalse && eventType == "response.created" {
					completedPayload := idMapper.downstreamResponsePayload(
						xaiGenerateFalseCompletedPayload(eventPayload),
					)
					completedLine := append([]byte("data: "), completedPayload...)
					completedChunks := sdktranslator.TranslateStream(
						ctx,
						prepared.to,
						prepared.responseFormat,
						req.Model,
						prepared.originalPayload,
						prepared.body,
						completedLine,
						&param,
					)
					completedChunks = estimateClaudeStreamInputTokens(
						ctx, completedChunks, prepared.originalPayload, &inputTokensHandled,
					)
					if translationFailed() {
						return
					}
					for i := range completedChunks {
						if !sendXAIWebsocketChunk(
							ctx,
							out,
							cliproxyexecutor.StreamChunk{Payload: completedChunks[i]},
						) {
							return
						}
					}
					finishTerminal(completedPayload, false, commitTranscript)
					return
				}
			}
		}
	}
}

func sendXAIWebsocketChunk(
	ctx context.Context,
	out chan<- cliproxyexecutor.StreamChunk,
	chunk cliproxyexecutor.StreamChunk,
) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case out <- chunk:
		return true
	case <-ctx.Done():
		return false
	}
}

func (e *XAIWebsocketsExecutor) executeCompactionTriggerFromWebsocketContext(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	idMapper *xaiWebsocketRequestIDMapper,
) (_ *cliproxyexecutor.StreamResult, err error) {
	if !cliproxyexecutor.DownstreamWebsocket(ctx) {
		return e.XAIExecutor.executeCompactionTriggerStream(ctx, auth, req, opts)
	}
	compactPayload, err := buildXAIWebsocketCompactionFallbackPayload(req.Payload, idMapper)
	if err != nil {
		return nil, err
	}
	req.Payload = compactPayload
	prepared, data, headers, reporter, err := e.XAIExecutor.executeCompactRequest(ctx, auth, req, opts)
	if err != nil {
		return nil, err
	}
	defer reporter.trackFailure(ctx, &err)
	if err = ctx.Err(); err != nil {
		reporter.publishFailureWithDetail(ctx, parseOpenAIUsage(data), err)
		return nil, err
	}
	responseID := xaiCompactionResponseID(data)
	compactionItem := xaiCompactionOutputItem(data, responseID)
	if idMapper != nil && idMapper.state != nil {
		if errReplace := idMapper.state.replaceTranscriptWithItems(compactionItem); errReplace != nil {
			errReplace = markResponseStarted(errReplace)
			reporter.publishFailureWithDetail(ctx, parseOpenAIUsage(data), errReplace)
			return nil, errReplace
		}
		idMapper.state.mapDownstreamToUpstream(responseID, "")
	}
	outPayloads := xaiWebsocketPayloadsFromSSEFrames(xaiBuildCompactionTriggerStreamChunks(prepared, data))
	out := make(chan cliproxyexecutor.StreamChunk, len(outPayloads))
	for _, payload := range outPayloads {
		out <- cliproxyexecutor.StreamChunk{Payload: idMapper.downstreamResponsePayload(payload)}
	}
	close(out)
	reporter.publish(context.WithoutCancel(ctx), parseOpenAIUsage(data))
	clearXAIReasoningReplayAfterCompaction(ctx, prepared.reasoningReplayScope)
	return &cliproxyexecutor.StreamResult{
		Headers: websocketStreamResponseHeadersFrom(headers),
		Chunks:  out,
	}, nil
}

func validateXAIWebsocketCompactionResponse(data []byte) (string, []byte, error) {
	if len(data) == 0 || !json.Valid(data) {
		return "", nil, statusErr{
			code: http.StatusBadGateway,
			msg:  "xai websocket compaction returned invalid JSON",
		}
	}
	responseIDResult := gjson.GetBytes(data, "id")
	output := gjson.GetBytes(data, "output")
	if responseIDResult.Type != gjson.String || strings.TrimSpace(responseIDResult.String()) == "" ||
		!output.Exists() || !output.IsArray() {
		return "", nil, statusErr{
			code: http.StatusBadGateway, msg: "xai websocket compaction response is missing compacted state",
		}
	}
	items := output.Array()
	if len(items) == 0 {
		return "", nil, statusErr{
			code: http.StatusBadGateway, msg: "xai websocket compaction response is missing compacted state",
		}
	}
	item := items[0]
	itemType := item.Get("type")
	encryptedContent := item.Get("encrypted_content")
	if item.Type != gjson.JSON || itemType.Type != gjson.String ||
		strings.TrimSpace(itemType.String()) != "compaction" || encryptedContent.Type != gjson.String ||
		strings.TrimSpace(encryptedContent.String()) == "" {
		return "", nil, statusErr{
			code: http.StatusBadGateway, msg: "xai websocket compaction response is missing compacted state",
		}
	}
	normalizedResponseID := xaiCompactionResponseID(data)
	return normalizedResponseID, xaiCompactionOutputItem(data, normalizedResponseID), nil
}

func buildXAIWebsocketCompactionFallbackPayload(
	payload []byte,
	idMapper *xaiWebsocketRequestIDMapper,
) ([]byte, error) {
	if idMapper != nil && idMapper.state != nil {
		if transcript := idMapper.state.snapshotTranscriptInput(); len(transcript) > 0 {
			return buildXAIWebsocketCompactionPayload(payload, transcript), nil
		}
	}
	filtered := xaiRemoveInputItemsByType(bytes.Clone(payload), "compaction_trigger")
	input := gjson.GetBytes(filtered, "input")
	if input.IsArray() && len(input.Array()) > 0 {
		return buildXAIWebsocketCompactionPayload(filtered, []byte(input.Raw)), nil
	}
	previousResponseID := ""
	if idMapper != nil {
		previousResponseID = strings.TrimSpace(idMapper.upstreamPreviousID)
	}
	if previousResponseID == "" {
		previousResponseID = strings.TrimSpace(gjson.GetBytes(payload, "previous_response_id").String())
	}
	if previousResponseID == "" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "xai websocket compaction context is empty"}
	}
	filtered, _ = sjson.SetBytes(filtered, "previous_response_id", previousResponseID)
	return filtered, nil
}

func buildXAIWebsocketCompactionPayload(payload []byte, transcript []byte) []byte {
	out := xaiRemoveInputItemsByType(bytes.Clone(payload), "compaction_trigger")
	if len(transcript) > 0 {
		out, _ = sjson.SetRawBytes(out, "input", transcript)
	}
	out, _ = sjson.DeleteBytes(out, "previous_response_id")
	return out
}

func xaiWebsocketPayloadsFromSSEFrames(frames [][]byte) [][]byte {
	out := make([][]byte, 0, len(frames))
	for _, frame := range frames {
		for line := range bytes.SplitSeq(frame, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if !bytes.HasPrefix(line, xaiDataTag) {
				continue
			}
			payload := bytes.TrimSpace(line[len(xaiDataTag):])
			if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
				continue
			}
			out = append(out, bytes.Clone(payload))
		}
	}
	return out
}

func buildXAIWebsocketRequestBody(body []byte) []byte {
	if len(body) == 0 {
		return nil
	}
	wsReqBody := bytes.Clone(body)
	wsReqBody, _ = sjson.SetBytes(wsReqBody, "type", "response.create")
	wsReqBody, _ = sjson.DeleteBytes(wsReqBody, "stream")
	wsReqBody, _ = sjson.DeleteBytes(wsReqBody, "stream_options")
	wsReqBody, _ = sjson.DeleteBytes(wsReqBody, "background")
	wsReqBody, _ = sjson.SetBytes(wsReqBody, "store", true)
	if strings.TrimSpace(gjson.GetBytes(wsReqBody, "previous_response_id").String()) != "" {
		wsReqBody, _ = sjson.DeleteBytes(wsReqBody, "instructions")
	}
	return wsReqBody
}

func applyXAIWebsocketHeaders(
	auth *cliproxyauth.Auth,
	token string,
	sessionID string,
	clientHeaders ...http.Header,
) http.Header {
	headers := http.Header{}
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "application/json")
	bearer := ""
	if strings.TrimSpace(token) != "" {
		bearer = "Bearer " + token
	}
	util.ApplyCredentialHeaders(headers, "Authorization", bearer)
	if sessionID != "" {
		headers.Set("x-grok-conv-id", sessionID)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(&http.Request{Header: headers}, attrs, clientHeaders...)
	return headers
}

func xaiWebsocketRequestLog(
	url string,
	headers http.Header,
	body []byte,
	provider string,
	auth *cliproxyauth.Auth,
) upstreamRequestLog {
	info := upstreamRequestLog{
		URL:      url,
		Method:   http.MethodPost,
		Headers:  headers.Clone(),
		Body:     bytes.Clone(body),
		Provider: provider,
	}
	if auth != nil {
		info.AuthID = auth.ID
		info.AuthLabel = auth.Label
	}
	return info
}

func existingXAIWebsocketSessionConn(
	sess *codexWebsocketSession,
	authID string,
	wsURL string,
	credentialSHA256 string,
	proxyURL string,
) *websocket.Conn {
	if sess == nil {
		return nil
	}
	sess.connMu.Lock()
	conn := sess.conn
	matches := conn != nil && sess.authID == authID && sess.wsURL == wsURL &&
		sess.credentialSHA256 == credentialSHA256 && sess.proxyURL == proxyURL
	sess.connMu.Unlock()
	if !matches || sess.upstreamDisconnectError(conn) != nil {
		return nil
	}
	return conn
}

func configureXAIWebsocketConn(sess *codexWebsocketSession, conn *websocket.Conn) {
	if sess == nil || conn == nil {
		return
	}
	sess.resetUpstreamDisconnectError(conn)
	conn.SetPingHandler(
		func(appData string) error {
			return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Time{})
		},
	)
	defaultCloseHandler := conn.CloseHandler()
	conn.SetCloseHandler(
		func(code int, text string) error {
			sess.setUpstreamDisconnectError(conn, &websocket.CloseError{Code: code, Text: text})
			return defaultCloseHandler(code, text)
		},
	)
}

func (e *XAIWebsocketsExecutor) dialUpstream(
	ctx context.Context, auth *cliproxyauth.Auth, wsURL string, headers http.Header,
) (*websocket.Conn, *http.Response, error) {
	dialer, err := newProxyAwareWebsocketDialer(ctx, e.cfg, auth)
	if err != nil {
		return nil, nil, err
	}
	writeCompression := false
	if e.cfg != nil && e.cfg.Codex.WebsocketCompression != nil {
		writeCompression = *e.cfg.Codex.WebsocketCompression
		dialer.EnableCompression = writeCompression
	}
	conn, response, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		return nil, response, err
	}
	conn.EnableWriteCompression(writeCompression)
	if writeCompression {
		if err := conn.SetCompressionLevel(flate.DefaultCompression); err != nil {
			_ = conn.Close()
			return nil, response, err
		}
	}
	return conn, response, nil
}

func (e *XAIWebsocketsExecutor) ensureUpstreamConn(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	sess *codexWebsocketSession,
	authID string,
	wsURL string,
	headers http.Header,
) (*websocket.Conn, *websocketConnectionCloser, *http.Response, error) {
	if sess == nil {
		conn, resp, err := e.dialUpstream(ctx, auth, wsURL, headers)
		if err != nil {
			return nil, nil, resp, err
		}
		configureXAIWebsocketConn(&codexWebsocketSession{}, conn)
		return conn, newWebsocketConnectionCloser(conn, resp), resp, nil
	}

	credentialSHA256 := cliproxyauth.AccessTokenSHA256(auth)
	if scoped, ok := ctx.Value(xaiWebsocketCredentialIdentityKey{}).(string); ok {
		credentialSHA256 = scoped
	}
	proxyURL := effectiveProxyURL(ctx, e.cfg, auth)
	sess.connMu.Lock()
	if sess.conn != nil && sess.wsURL == wsURL && sess.authID == authID &&
		sess.credentialSHA256 == credentialSHA256 && sess.proxyURL == proxyURL &&
		sess.upstreamDisconnectError(sess.conn) == nil {
		conn := sess.conn
		closer := sess.connCloser
		sess.connMu.Unlock()
		return conn, closer, nil, nil
	}
	oldConn := sess.conn
	oldCloser := sess.connCloser
	var oldLifecycle cliproxyexecutor.ExecutionLifecycle
	if sess.homeLifecycle == nil {
		oldLifecycle = sess.lifecycle
		sess.lifecycle = nil
	}
	oldURL := sess.wsURL
	oldAuthID := sess.authID
	sess.conn = nil
	sess.connCloser = nil
	if sess.readerConn == oldConn {
		sess.readerConn = nil
	}
	sess.credentialSHA256 = ""
	sess.proxyURL = ""
	sess.connMu.Unlock()

	if oldConn != nil {
		logXAIWebsocketDisconnected(sess.sessionID, oldAuthID, oldURL, "replaced", nil)
		if errClose := oldCloser.Close(); errClose != nil {
			log.Errorf("xai websockets executor: close replaced websocket error: %v", errClose)
		}
	}
	if oldLifecycle != nil {
		oldLifecycle.End("connection_identity_changed")
	}

	conn, resp, err := e.dialUpstream(ctx, auth, wsURL, headers)
	if err != nil {
		return nil, nil, resp, err
	}
	closer := newWebsocketConnectionCloser(conn, resp)
	configureXAIWebsocketConn(sess, conn)

	sess.connMu.Lock()
	sess.conn = conn
	sess.connCloser = closer
	sess.wsURL = wsURL
	sess.authID = authID
	sess.credentialSHA256 = credentialSHA256
	sess.proxyURL = proxyURL
	sess.readerConn = conn
	sess.connMu.Unlock()

	logXAIWebsocketConnected(sess.sessionID, authID, wsURL)
	go e.readSessionLoop(sess, conn)
	return conn, closer, resp, nil
}

func (e *XAIWebsocketsExecutor) readSessionLoop(sess *codexWebsocketSession, conn *websocket.Conn) {
	if sess == nil || conn == nil {
		return
	}
	for {
		msgType, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			sess.setUpstreamDisconnectError(conn, errRead)
			idleOwner := sess.idleHomeOwner(conn)
			invalidate := func() {
				e.invalidateUpstreamConn(sess, conn, "upstream_disconnected", errRead)
				if idleOwner != nil {
					idleOwner.End("upstream_disconnected")
				}
			}
			invalidated := false
			if ch, done, ok := sess.activeForConn(conn); ok {
				invalidated = sendTerminalWebsocketRead(
					ch, done, codexWebsocketRead{conn: conn, err: errRead}, invalidate,
				)
				sess.clearActive(conn, ch)
			}
			if !invalidated {
				invalidate()
			}
			return
		}
		if msgType == websocket.BinaryMessage {
			sess.setUpstreamDisconnectError(
				conn,
				fmt.Errorf("xai websockets executor: unexpected binary message"),
			)
		}

		sess.activeMu.Lock()
		ch := sess.activeCh
		done := sess.activeDone
		sess.activeMu.Unlock()
		if ch == nil {
			if msgType == websocket.BinaryMessage {
				idleOwner := sess.idleHomeOwner(conn)
				e.invalidateUpstreamConn(sess, conn, "unexpected_binary", sess.upstreamDisconnectError(conn))
				if idleOwner != nil {
					idleOwner.End("unexpected_binary")
				}
				return
			}
			continue
		}
		select {
		case ch <- codexWebsocketRead{conn: conn, msgType: msgType, payload: payload}:
		case <-done:
		}
	}
}

func (e *XAIWebsocketsExecutor) invalidateUpstreamConn(
	sess *codexWebsocketSession,
	conn *websocket.Conn,
	reason string,
	err error,
) {
	if sess == nil || conn == nil {
		return
	}
	sess.connMu.Lock()
	current := sess.conn
	authID := sess.authID
	wsURL := sess.wsURL
	sessionID := sess.sessionID
	if current == nil || current != conn {
		sess.connMu.Unlock()
		return
	}
	closer := sess.connCloser
	var lifecycle cliproxyexecutor.ExecutionLifecycle
	if sess.homeLifecycle == nil {
		lifecycle = sess.lifecycle
		sess.lifecycle = nil
	}
	sess.conn = nil
	sess.connCloser = nil
	sess.proxyURL = ""
	if sess.readerConn == conn {
		sess.readerConn = nil
	}
	sess.connMu.Unlock()

	logXAIWebsocketDisconnected(sessionID, authID, wsURL, reason, err)
	sess.notifyUpstreamDisconnect(err)
	if errClose := closer.Close(); errClose != nil {
		log.Errorf("xai websockets executor: close websocket error: %v", errClose)
	}
	if lifecycle != nil {
		lifecycle.End(reason)
	}
}

// UpstreamDisconnectChan 返回当前会话的首次上游断连通知
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *XAIWebsocketsExecutor) UpstreamDisconnectChan(sessionID string) <-chan error {
	if e == nil {
		return nil
	}
	sess := e.store.getOrCreate(sessionID)
	if sess == nil {
		return nil
	}
	return sess.upstreamDisconnectCh
}

func (e *XAIWebsocketsExecutor) CloseExecutionSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if e == nil {
		return
	}
	if sessionID == "" {
		return
	}
	if sessionID == cliproxyauth.CloseAllExecutionSessionsID {
		e.closeAllExecutionSessions("executor_replaced")
		return
	}
	sess := e.store.take(sessionID)
	e.idStore.delete(sessionID)
	e.closeExecutionSession(sess, "session_closed")
}

func (e *XAIWebsocketsExecutor) CloseExecutionSessionsForAuth(authID string) {
	authID = strings.TrimSpace(authID)
	if e == nil || authID == "" {
		return
	}
	sessions := e.store.takeByAuth(authID)
	e.idStore.deleteAuth(authID)
	for _, sess := range sessions {
		e.closeExecutionSession(sess, "auth_replaced")
	}
}

func (e *XAIWebsocketsExecutor) closeAllExecutionSessions(reason string) {
	if e == nil || e.store == nil {
		return
	}
	sessions := e.store.takeAll()
	e.idStore.deleteAll()
	for _, sess := range sessions {
		e.closeExecutionSession(sess, reason)
	}
}

func (e *XAIWebsocketsExecutor) closeExecutionSession(sess *codexWebsocketSession, reason string) {
	if sess == nil {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "session_closed"
	}

	sess.connMu.Lock()
	conn := sess.conn
	closer := sess.connCloser
	lifecycle := sess.lifecycle
	sess.lifecycle = nil
	sess.homeLifecycle = nil
	authID := sess.authID
	wsURL := sess.wsURL
	sess.conn = nil
	sess.connCloser = nil
	sess.proxyURL = ""
	if sess.readerConn == conn {
		sess.readerConn = nil
	}
	sessionID := sess.sessionID
	sess.connMu.Unlock()
	if lifecycle != nil {
		lifecycle.End(reason)
	}
	sess.notifyUpstreamDisconnect(nil)

	if conn == nil {
		return
	}
	logXAIWebsocketDisconnected(sessionID, authID, wsURL, reason, nil)
	if errClose := closer.Close(); errClose != nil {
		log.Errorf("xai websockets executor: close websocket error: %v", errClose)
	}
}

func (s *xaiWebsocketSessionStore) getOrCreate(sessionID string) *codexWebsocketSession {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[string]*codexWebsocketSession)
	}
	if sess := s.sessions[sessionID]; sess != nil {
		return sess
	}
	sess := &codexWebsocketSession{sessionID: sessionID, upstreamDisconnectCh: make(chan error, 1)}
	s.sessions[sessionID] = sess
	return sess
}

func (s *xaiWebsocketSessionStore) take(sessionID string) *codexWebsocketSession {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	delete(s.sessions, sessionID)
	return sess
}

func (s *xaiWebsocketSessionStore) takeAll() []*codexWebsocketSession {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sessions := make([]*codexWebsocketSession, 0, len(s.sessions))
	for sessionID, sess := range s.sessions {
		delete(s.sessions, sessionID)
		if sess != nil {
			sessions = append(sessions, sess)
		}
	}
	return sessions
}

func (s *xaiWebsocketSessionStore) takeByAuth(authID string) []*codexWebsocketSession {
	authID = strings.TrimSpace(authID)
	if s == nil || authID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sessions := make([]*codexWebsocketSession, 0)
	for sessionID, sess := range s.sessions {
		if sess == nil {
			continue
		}
		sess.connMu.Lock()
		matches := strings.TrimSpace(sess.authID) == authID
		sess.connMu.Unlock()
		if matches {
			delete(s.sessions, sessionID)
			sessions = append(sessions, sess)
		}
	}
	return sessions
}

func (s *xaiWebsocketIDStateStore) acquire(sessionID string, owner xaiWebsocketStateOwner) (
	*xaiWebsocketIDState,
	func(),
) {
	if s == nil || sessionID == "" {
		return nil, func() {}
	}
	const idleTTL = 24 * time.Hour
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	s.mu.Lock()
	instant := now()
	if !instant.Before(s.nextPrune) {
		for id, state := range s.sessions {
			if state.inFlight == 0 && instant.Sub(state.lastUsed) >= idleTTL {
				delete(s.sessions, id)
			}
		}
		s.nextPrune = instant.Add(10 * time.Minute)
	}
	if s.sessions == nil {
		s.sessions = make(map[string]*xaiWebsocketIDState)
	}
	state := s.sessions[sessionID]
	if state == nil || state.owner != owner || state.inFlight == 0 && instant.Sub(state.lastUsed) >= idleTTL {
		state = &xaiWebsocketIDState{owner: owner}
		s.sessions[sessionID] = state
	}
	state.inFlight++
	s.mu.Unlock()
	return state, func() {
		s.mu.Lock()
		state.inFlight--
		state.lastUsed = now()
		s.mu.Unlock()
	}
}

func (s *xaiWebsocketIDStateStore) deleteAuth(authID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, state := range s.sessions {
		if state.owner.authID == authID {
			delete(s.sessions, id)
		}
	}
}

func (s *xaiWebsocketIDStateStore) delete(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	delete(s.sessions, sessionID)
	s.mu.Unlock()
}

func (s *xaiWebsocketIDStateStore) deleteAll() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.sessions = make(map[string]*xaiWebsocketIDState)
	s.mu.Unlock()
}

func newXAIWebsocketRequestIDMapper(state *xaiWebsocketIDState, payload []byte) *xaiWebsocketRequestIDMapper {
	mapper := &xaiWebsocketRequestIDMapper{
		state: state, downstreamPreviousID: strings.TrimSpace(gjson.GetBytes(payload, "previous_response_id").String()),
	}
	if mappedID, mapped := state.mappedUpstreamIDForDownstream(mapper.downstreamPreviousID); mapped {
		mapper.upstreamPreviousID = mappedID
	} else {
		mapper.upstreamPreviousID = mapper.downstreamPreviousID
	}
	return mapper
}

func (m *xaiWebsocketRequestIDMapper) upstreamRequestPayload(payload []byte, requestType string) ([]byte, error) {
	if m == nil {
		return payload, nil
	}
	out := bytes.Clone(payload)
	var err error
	if m.downstreamPreviousID != m.upstreamPreviousID {
		if m.upstreamPreviousID == "" {
			out, err = sjson.DeleteBytes(out, "previous_response_id")
		} else {
			out, err = sjson.SetBytes(out, "previous_response_id", m.upstreamPreviousID)
		}
		if err != nil {
			return nil, err
		}
	}
	if m.downstreamPreviousID != "" || strings.TrimSpace(gjson.GetBytes(out, "previous_response_id").String()) != "" {
		out, m.prependedTranscript, err = m.state.prependTranscriptInput(out, false)
	} else if strings.TrimSpace(requestType) == "response.append" {
		out, m.prependedTranscript, err = m.state.prependTranscriptInput(out, true)
	}
	return out, err
}

func (m *xaiWebsocketRequestIDMapper) downstreamResponsePayload(payload []byte) []byte {
	if m == nil || len(payload) == 0 {
		return payload
	}
	upstreamResponseID := strings.TrimSpace(gjson.GetBytes(payload, "response.id").String())
	if upstreamResponseID == "" {
		upstreamResponseID = strings.TrimSpace(gjson.GetBytes(payload, "id").String())
	}
	if upstreamResponseID == "" {
		upstreamResponseID = strings.TrimSpace(gjson.GetBytes(payload, "response_id").String())
	}
	if upstreamResponseID != "" &&
		(m.upstreamResponseID != upstreamResponseID || m.downstreamResponseID == "") {
		m.upstreamResponseID = upstreamResponseID
		if m.state != nil {
			m.downstreamResponseID = m.state.downstreamIDForResponse(
				upstreamResponseID, m.upstreamPreviousID, m.downstreamPreviousID,
			)
		} else {
			m.downstreamResponseID = upstreamResponseID
		}
	}
	return rewriteXAIWebsocketDownstreamIDs(
		payload, m.upstreamResponseID, m.downstreamResponseID, m.upstreamPreviousID, m.downstreamPreviousID,
	)
}

func (s *xaiWebsocketIDState) mappedUpstreamIDForDownstream(downstreamID string) (string, bool) {
	downstreamID = strings.TrimSpace(downstreamID)
	if s == nil || downstreamID == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	upstreamID, ok := s.downstreamToUpstream[downstreamID]
	return strings.TrimSpace(upstreamID), ok
}

func (s *xaiWebsocketIDState) upstreamIDForDownstream(downstreamID string) string {
	upstreamID, _ := s.mappedUpstreamIDForDownstream(downstreamID)
	return upstreamID
}

func (s *xaiWebsocketIDState) mapDownstreamToUpstream(downstreamID string, upstreamID string) {
	downstreamID = strings.TrimSpace(downstreamID)
	upstreamID = strings.TrimSpace(upstreamID)
	if s == nil || downstreamID == "" {
		return
	}
	s.mu.Lock()
	if s.downstreamToUpstream == nil {
		s.downstreamToUpstream = make(map[string]string)
	}
	s.downstreamToUpstream[downstreamID] = upstreamID
	s.mu.Unlock()
}

func (s *xaiWebsocketIDState) downstreamIDForResponse(
	upstreamID string,
	upstreamPreviousID string,
	downstreamPreviousID string,
) string {
	upstreamID = strings.TrimSpace(upstreamID)
	if s == nil || upstreamID == "" {
		return upstreamID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if mappedUpstreamID, exists := s.downstreamToUpstream[upstreamID]; exists && mappedUpstreamID == "" {
		return upstreamID
	}
	if downstreamPreviousID != "" && upstreamID == upstreamPreviousID {
		s.sequence++
		return fmt.Sprintf("%s_ws_%d", upstreamID, s.sequence)
	}
	for downstreamID, mappedUpstreamID := range s.downstreamToUpstream {
		if mappedUpstreamID == upstreamID {
			return downstreamID
		}
	}
	return upstreamID
}

func (s *xaiWebsocketIDState) snapshotTranscriptInput() []byte {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.transcriptInput) == 0 {
		return nil
	}
	return xaiMarshalRawMessages(s.transcriptInput)
}

func (s *xaiWebsocketIDState) prependTranscriptInput(payload []byte, compactedOnly bool) ([]byte, bool, error) {
	if s == nil || len(payload) == 0 {
		return payload, false, nil
	}
	s.mu.Lock()
	if compactedOnly && !s.replayCompactedTranscriptOnReset {
		s.mu.Unlock()
		return payload, false, nil
	}
	prefix := make([]json.RawMessage, 0, len(s.transcriptInput))
	for _, item := range s.transcriptInput {
		prefix = append(prefix, bytes.Clone(item))
	}
	s.mu.Unlock()
	if len(prefix) == 0 {
		return payload, false, nil
	}
	current := xaiJSONRawMessages(gjson.GetBytes(payload, "input"))
	merged := append(prefix, current...)
	if errValidate := validateXAIWebsocketTranscript(merged); errValidate != nil {
		return nil, false, errValidate
	}
	out, errSet := sjson.SetRawBytes(payload, "input", xaiMarshalRawMessages(merged))
	return out, errSet == nil, errSet
}

func (m *xaiWebsocketRequestIDMapper) prepareTranscriptTurn(
	requestPayload, completedPayload []byte,
	reset bool,
) (func(), error) {
	if m.state == nil || len(requestPayload) == 0 || len(completedPayload) == 0 {
		return nil, nil
	}
	s := m.state
	input := xaiJSONRawMessages(gjson.GetBytes(requestPayload, "input"))
	output := xaiJSONRawMessages(gjson.GetBytes(completedPayload, "response.output"))
	s.mu.Lock()
	var next []json.RawMessage
	if !reset {
		next = append(next, s.transcriptInput...)
	}
	s.mu.Unlock()
	next = append(append(next, input...), output...)
	if err := validateXAIWebsocketTranscript(next); err != nil {
		return nil, err
	}
	return func() {
		s.mu.Lock()
		s.transcriptInput = next
		if reset {
			s.replayCompactedTranscriptOnReset = false
		}
		s.mu.Unlock()
		s.mapDownstreamToUpstream(m.downstreamResponseID, m.upstreamResponseID)
	}, nil
}

func (s *xaiWebsocketIDState) replaceTranscriptWithItems(items ...[]byte) error {
	if s == nil {
		return nil
	}
	next := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		if len(bytes.TrimSpace(item)) == 0 {
			continue
		}
		next = append(next, json.RawMessage(bytes.Clone(item)))
	}
	if errValidate := validateXAIWebsocketTranscript(next); errValidate != nil {
		return errValidate
	}
	s.mu.Lock()
	s.transcriptInput = next
	s.replayCompactedTranscriptOnReset = len(next) > 0
	s.mu.Unlock()
	return nil
}

func validateXAIWebsocketTranscript(items []json.RawMessage) error {
	if len(items) > maxXAIWebsocketTranscriptItems {
		return fmt.Errorf(
			"xai websocket transcript exceeds maximum item count of %d",
			maxXAIWebsocketTranscriptItems,
		)
	}
	totalBytes := 0
	for _, item := range items {
		totalBytes += len(item)
		if totalBytes > maxXAIWebsocketTranscriptBytes {
			return fmt.Errorf(
				"xai websocket transcript exceeds maximum size of %d bytes", maxXAIWebsocketTranscriptBytes,
			)
		}
	}
	return nil
}

func xaiJSONRawMessages(result gjson.Result) []json.RawMessage {
	if !result.IsArray() {
		return nil
	}
	items := result.Array()
	out := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		if strings.TrimSpace(item.Raw) == "" {
			continue
		}
		out = append(out, json.RawMessage(item.Raw))
	}
	return out
}

func xaiMarshalRawMessages(items []json.RawMessage) []byte {
	if len(items) == 0 {
		return []byte("[]")
	}
	out, err := json.Marshal(items)
	if err != nil {
		return []byte("[]")
	}
	return out
}

func rewriteXAIWebsocketDownstreamIDs(
	payload []byte,
	upstreamResponseID string,
	downstreamResponseID string,
	upstreamPreviousID string,
	downstreamPreviousID string,
) []byte {
	upstreamResponseID = strings.TrimSpace(upstreamResponseID)
	downstreamResponseID = strings.TrimSpace(downstreamResponseID)
	upstreamPreviousID = strings.TrimSpace(upstreamPreviousID)
	downstreamPreviousID = strings.TrimSpace(downstreamPreviousID)
	if !gjson.ValidBytes(payload) ||
		(upstreamResponseID == downstreamResponseID && upstreamPreviousID == downstreamPreviousID) {
		return payload
	}
	paths := []string{
		"id", "response.id", "response_id", "item_id", "call_id", "item.id", "item.call_id", "previous_response_id",
		"response.previous_response_id",
	}
	for _, root := range []string{"output", "response.output"} {
		for index := range gjson.GetBytes(payload, root).Array() {
			paths = append(
				paths,
				fmt.Sprintf("%s.%d.id", root, index),
				fmt.Sprintf("%s.%d.call_id", root, index),
			)
		}
	}
	out := payload
	for _, path := range paths {
		current := gjson.GetBytes(out, path)
		if current.Type != gjson.String {
			continue
		}
		value := current.String()
		next := value
		if path == "previous_response_id" || path == "response.previous_response_id" {
			if value == upstreamPreviousID && upstreamPreviousID != "" {
				next = downstreamPreviousID
			}
		} else {
			next = rewriteXAIWebsocketDownstreamIDString(
				value, upstreamResponseID, downstreamResponseID, upstreamPreviousID, downstreamPreviousID,
			)
		}
		if next != value {
			var err error
			out, err = sjson.SetBytes(out, path, next)
			if err != nil {
				return payload
			}
		}
	}
	return out
}

func rewriteXAIWebsocketDownstreamIDString(
	value string,
	upstreamResponseID string,
	downstreamResponseID string,
	upstreamPreviousID string,
	downstreamPreviousID string,
) string {
	for _, pair := range [][2]string{
		{upstreamResponseID, downstreamResponseID}, {upstreamPreviousID, downstreamPreviousID},
	} {
		if pair[0] == "" || pair[1] == "" {
			continue
		}
		if value == pair[0] {
			return pair[1]
		}
		if strings.HasSuffix(value, "_"+pair[0]) {
			return strings.TrimSuffix(value, pair[0]) + pair[1]
		}
	}
	return value
}

func xaiGenerateFalseCompletedPayload(createdPayload []byte) []byte {
	completed := bytes.Clone(createdPayload)
	completed, _ = sjson.SetBytes(completed, "type", "response.completed")
	completed, _ = sjson.SetBytes(completed, "response.status", "completed")
	if !gjson.GetBytes(completed, "response.output").Exists() {
		completed, _ = sjson.SetRawBytes(completed, "response.output", []byte("[]"))
	}
	if !gjson.GetBytes(completed, "response.usage").IsObject() {
		updated, err := sjson.SetRawBytes(
			completed, "response.usage", []byte(`{"input_tokens":0,"output_tokens":0,"total_tokens":0}`),
		)
		if err != nil {
			log.WithError(err).Warn("could not preserve xAI warmup usage")
			return completed
		}
		completed = updated
	}
	return helps.EnsureResponsesUsageDetails(completed)
}

func xaiWebsocketDialError(resp *http.Response, dialErr error) ([]byte, error) {
	body := websocketHandshakeBody(resp)
	if resp != nil && resp.StatusCode > 0 {
		return body, xaiStatusErr(resp.StatusCode, body, resp.Header)
	}
	return body, dialErr
}

func parseXAIWebsocketError(payload []byte) (error, bool) {
	if err, ok := parseCodexWebsocketError(payload); ok {
		if statusErrorWithHeaders, ok := errors.AsType[statusErrWithHeaders](err); ok {
			xaiError := xaiStatusErr(statusErrorWithHeaders.code, payload)
			statusErrorWithHeaders.code = xaiError.code
			if xaiError.retryAfter != nil {
				statusErrorWithHeaders.retryAfter = xaiError.retryAfter
			}
			statusErrorWithHeaders.requestScoped = xaiError.requestScoped
			return statusErrorWithHeaders, true
		}
		if statusError, ok := errors.AsType[statusErr](err); ok {
			xaiError := xaiStatusErr(statusError.code, payload)
			statusError.code = xaiError.code
			if xaiError.retryAfter != nil {
				statusError.retryAfter = xaiError.retryAfter
			}
			statusError.requestScoped = xaiError.requestScoped
			return statusError, true
		}
		return err, true
	}
	if len(payload) == 0 || !gjson.GetBytes(payload, "error").Exists() {
		return nil, false
	}
	status := int(gjson.GetBytes(payload, "status").Int())
	if status <= 0 {
		status = int(gjson.GetBytes(payload, "status_code").Int())
	}
	if status <= 0 {
		status = xaiBareWebsocketErrorStatus(payload)
	}
	body := []byte(`{}`)
	body, _ = sjson.SetBytes(body, "type", "error")
	body, _ = sjson.SetBytes(body, "status", status)
	if errNode := gjson.GetBytes(payload, "error"); errNode.Exists() {
		body, _ = sjson.SetRawBytes(body, "error", []byte(errNode.Raw))
	}
	statusError := xaiStatusErr(status, body)
	statusError.dispatchPhase = cliproxyexecutor.DispatchPhaseResponseStarted
	return statusError, true
}

func xaiBareWebsocketErrorStatus(payload []byte) int {
	for _, path := range []string{"error.code", "error.status", "code"} {
		raw := strings.TrimSpace(gjson.GetBytes(payload, path).String())
		if raw == "" {
			continue
		}
		status, errAtoi := strconv.Atoi(raw)
		if errAtoi == nil && status > 0 {
			return status
		}
	}
	message := strings.TrimSpace(gjson.GetBytes(payload, "error.message").String())
	if strings.Contains(message, `"code":"400"`) || strings.Contains(message, "Request validation error") {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func websocketStreamResponseHeaders() http.Header {
	return websocketStreamResponseHeadersFrom(nil)
}

func websocketStreamResponseHeadersFrom(headers http.Header) http.Header {
	out := headers.Clone()
	if out == nil {
		out = make(http.Header)
	}
	out.Set("Content-Type", "application/json")
	return out
}

func recordXAIWebsocketHandshake(
	ctx context.Context,
	cfg *config.Config,
	resp *http.Response,
	closers ...*websocketConnectionCloser,
) {
	if resp == nil {
		endpoint := ""
		if len(closers) > 0 && closers[0] != nil {
			endpoint = closers[0].responseURL
		}
		usageReporterFromContext(ctx).observeResponseURL(endpoint, "ws_connection_handshake_url", "connection_reused")
		return
	}
	recordAPIWebsocketHandshake(ctx, cfg, resp.StatusCode, resp.Header.Clone(), resp)
	closeHTTPResponseBody(resp, "xai websockets executor: close handshake response body error")
}

func logXAIWebsocketConnected(sessionID string, authID string, wsURL string) {
	log.Infof(
		"xai websockets: upstream connected session=%s auth=%s url=%s", strings.TrimSpace(sessionID),
		strings.TrimSpace(authID), strings.TrimSpace(wsURL),
	)
}

func logXAIWebsocketDisconnected(sessionID string, authID string, wsURL string, reason string, err error) {
	if err != nil {
		log.Infof(
			"xai websockets: upstream disconnected session=%s auth=%s url=%s reason=%s err=%v",
			strings.TrimSpace(sessionID), strings.TrimSpace(authID), strings.TrimSpace(wsURL),
			strings.TrimSpace(reason), err,
		)
		return
	}
	log.Infof(
		"xai websockets: upstream disconnected session=%s auth=%s url=%s reason=%s",
		strings.TrimSpace(sessionID),
		strings.TrimSpace(authID),
		strings.TrimSpace(wsURL),
		strings.TrimSpace(reason),
	)
}

// XAIAutoExecutor routes xAI requests to the WebSocket transport only when the client is connected over WebSocket
// and the selected auth enables WebSocket transport.
type XAIAutoExecutor struct {
	httpExec *XAIExecutor
	wsExec   *XAIWebsocketsExecutor
}

func NewXAIAutoExecutor(cfg *config.Config) *XAIAutoExecutor {
	return &XAIAutoExecutor{
		httpExec: newXAIExecutor(cfg),
		wsExec:   newXAIWebsocketsExecutor(cfg),
	}
}

func (e *XAIAutoExecutor) Identifier() string { return "xai" }

// UsesConfig reports whether the executor already uses this runtime snapshot.
func (e *XAIAutoExecutor) UsesConfig(cfg *config.Config) bool {
	return e != nil && e.httpExec != nil && e.httpExec.cfg == cfg
}

// SharesExecutionSessionsWith reports whether both executors use the same
// socket and response ID stores with the same upstream connection settings.
func (e *XAIAutoExecutor) SharesExecutionSessionsWith(next cliproxyauth.ProviderExecutor) bool {
	other, ok := next.(*XAIAutoExecutor)
	if !ok || e == nil || other == nil || e.wsExec == nil || other.wsExec == nil ||
		e.wsExec.store == nil || e.wsExec.idStore == nil ||
		e.wsExec.store != other.wsExec.store || e.wsExec.idStore != other.wsExec.idStore {
		return false
	}
	previous, current := e.wsExec.cfg, other.wsExec.cfg
	if previous == current {
		return true
	}
	return previous != nil && current != nil && previous.ProxyURL == current.ProxyURL &&
		previous.Home == current.Home && reflect.DeepEqual(previous.XAIKey, current.XAIKey) &&
		reflect.DeepEqual(previous.Codex.WebsocketCompression, current.Codex.WebsocketCompression)
}

func (e *XAIAutoExecutor) SupportsApplyPatch() bool {
	return e != nil && e.httpExec != nil && e.wsExec != nil && e.httpExec.SupportsApplyPatch() &&
		e.wsExec.SupportsApplyPatch()
}

func (e *XAIAutoExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if e == nil || e.httpExec == nil {
		return nil
	}
	return e.httpExec.PrepareRequest(req, auth)
}

func (e *XAIAutoExecutor) HttpRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req *http.Request,
) (*http.Response, error) {
	if e == nil || e.httpExec == nil {
		return nil, fmt.Errorf("xai auto executor: http executor is nil")
	}
	return e.httpExec.HttpRequest(ctx, auth, req)
}

func (e *XAIAutoExecutor) Execute(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	if e == nil || e.httpExec == nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("xai auto executor: executor is nil")
	}
	return e.httpExec.Execute(ctx, auth, req, opts)
}

func (e *XAIAutoExecutor) ExecuteStream(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (*cliproxyexecutor.StreamResult, error) {
	if e == nil || e.httpExec == nil || e.wsExec == nil {
		return nil, fmt.Errorf("xai auto executor: executor is nil")
	}
	if cliproxyexecutor.DownstreamWebsocket(ctx) && xaiWebsocketsEnabled(auth) {
		return e.wsExec.ExecuteStream(ctx, auth, req, opts)
	}
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
		return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
	}
	return e.httpExec.ExecuteStream(ctx, auth, req, opts)
}

func (e *XAIAutoExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if e == nil || e.httpExec == nil {
		return nil, fmt.Errorf("xai auto executor: http executor is nil")
	}
	return e.httpExec.Refresh(ctx, auth)
}

func (e *XAIAutoExecutor) CountTokens(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (cliproxyexecutor.Response, error) {
	if e == nil || e.httpExec == nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("xai auto executor: http executor is nil")
	}
	return e.httpExec.CountTokens(ctx, auth, req, opts)
}

// UpstreamDisconnectChan 返回当前会话的首次上游断连通知
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *XAIAutoExecutor) UpstreamDisconnectChan(sessionID string) <-chan error {
	if e == nil || e.wsExec == nil {
		return nil
	}
	return e.wsExec.UpstreamDisconnectChan(sessionID)
}

func (e *XAIAutoExecutor) CloseExecutionSession(sessionID string) {
	if e == nil || e.wsExec == nil {
		return
	}
	e.wsExec.CloseExecutionSession(sessionID)
}

func (e *XAIAutoExecutor) CloseExecutionSessionsForAuth(authID string) {
	if e == nil || e.wsExec == nil {
		return
	}
	e.wsExec.CloseExecutionSessionsForAuth(authID)
}

func xaiWebsocketsEnabled(auth *cliproxyauth.Auth) bool {
	return codexWebsocketsEnabled(auth)
}
