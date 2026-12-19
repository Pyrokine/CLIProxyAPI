package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	internalconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/httpwire"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxyusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	defaultImagesMainModel            = "gpt-5.4-mini"
	defaultImagesToolModel            = "gpt-image-2"
	defaultXAIImagesModel             = "grok-imagine-image"
	xaiImages20Model                  = "grok-imagine-image-2.0"
	xaiImagesQualityModel             = "grok-imagine-image-quality"
	xaiImagesHandlerType              = "openai-image"
	xaiImagesDefaultAspectRatio       = "1:1"
	xaiImagesDefaultResolution        = "1k"
	imagesGenerationsPath             = "/v1/images/generations"
	imagesEditsPath                   = "/v1/images/edits"
	maxImagesEditMultipartBodyBytes   = 50 << 20
	maxImagesEditMultipartMemoryBytes = 8 << 20
	maxResponsesSSEFrameBytes         = 50 << 20
	maxSSEFragmentInsertions          = 64
)

type xaiImageResult struct {
	B64JSON       string
	URL           string
	RevisedPrompt string
	MimeType      string
}

type materializedImageArtifact struct {
	record     handlers.ImageArtifactRecord
	contentURL string
	b64JSON    string
}

type sseFrameAccumulator struct {
	pending              []byte
	fragmentInsertions   []sseFragmentInsertion
	maxPending           int
	validateDataJSON     bool
	isCodexClient        bool
	sawResponsesTerminal bool
	outputItems          map[int]json.RawMessage
	unindexedOutputItems []json.RawMessage
	failure              error
	err                  error
}

func newBoundedSSEFrameAccumulator(maxPending int) *sseFrameAccumulator {
	return &sseFrameAccumulator{maxPending: maxPending}
}

func newResponsesSSEFrameAccumulator() *sseFrameAccumulator {
	return &sseFrameAccumulator{
		maxPending:       maxResponsesSSEFrameBytes,
		validateDataJSON: true,
	}
}

func (a *sseFrameAccumulator) appendFrame(frames *[][]byte, frame []byte) bool {
	if a.validateDataJSON {
		if next := skipResponsesEmptyMetadataBeforeFrame(frame); len(next) != len(frame) {
			frame = next
			a.fragmentInsertions = nil
		}
	}
	frame = recoverResponsesSSEFrame(frame, a.fragmentInsertions)
	a.fragmentInsertions = nil
	if a.frameExceedsLimit(len(frame)) {
		return false
	}
	if a.validateDataJSON {
		if a.sawResponsesTerminal {
			return true
		}
		eventName := responsesSSEEventName(frame)
		if shouldFilterPrivateResponsesSSEEvent(eventName, a.isCodexClient) {
			return true
		}
		payload, hasData, valid := responsesSSEDataPayload(frame)
		if hasData && eventName != "error" && eventName != "response.failed" &&
			shouldFilterPrivateResponsesSSEEvent(gjson.GetBytes(payload, "type").String(), a.isCodexClient) {
			return true
		}
		if hasData && !valid {
			a.pending = nil
			a.err = fmt.Errorf("responses SSE stream ended with malformed data")
			return false
		}
		switch responsesSSEEventName(frame) {
		case "response.completed", "response.done", "response.incomplete":
			if responsesSSEType(frame, payload) == "" {
				a.err = errors.New("responses SSE terminal event is missing its data object")
				return false
			}
		}
		if info := inspectImageSSEFrame(frame); info.err != nil {
			cleaned, err := sanitizeOpenAIUpstreamErrorFrame(frame)
			if err != nil {
				a.err = err
				return false
			}
			frame = cleaned
			a.sawResponsesTerminal = true
			a.failure = inspectImageSSEFrame(cleaned).err
		} else if hasData && !bytes.Equal(payload, []byte("[DONE]")) {
			switch responsesSSEType(frame, payload) {
			case "response.output_item.done":
				if item := gjson.GetBytes(payload, "item"); item.IsObject() && item.Get("type").String() != "" {
					if index := gjson.GetBytes(payload, "output_index"); index.Exists() {
						if a.outputItems == nil {
							a.outputItems = make(map[int]json.RawMessage)
						}
						a.outputItems[int(index.Int())] = json.RawMessage(item.Raw)
					} else {
						a.unindexedOutputItems = append(a.unindexedOutputItems, json.RawMessage(item.Raw))
					}
				}
			case "response.completed":
				output := gjson.GetBytes(payload, "response.output")
				if len(a.outputItems)+len(a.unindexedOutputItems) > 0 &&
					(!output.Exists() || output.IsArray() && len(output.Array()) == 0) {
					indexes := make([]int, 0, len(a.outputItems))
					for index := range a.outputItems {
						indexes = append(indexes, index)
					}
					sort.Ints(indexes)
					items := make([]json.RawMessage, 0, len(indexes)+len(a.unindexedOutputItems))
					for _, index := range indexes {
						items = append(items, a.outputItems[index])
					}
					items = append(items, a.unindexedOutputItems...)
					encoded, err := json.Marshal(items)
					if err == nil {
						payload, err = sjson.SetRawBytes(payload, "response.output", encoded)
					}
					var compact bytes.Buffer
					if err == nil {
						err = json.Compact(&compact, payload)
					}
					if err != nil {
						a.err = fmt.Errorf("restore Responses completed output: %w", err)
						return false
					}
					frame = replaceResponsesSSEData(
						bytes.ReplaceAll(frame, []byte("\r\n"), []byte("\n")), compact.Bytes(),
					)
					if a.frameExceedsLimit(len(frame)) {
						return false
					}
				}
				a.sawResponsesTerminal = true
			case "response.done", "response.incomplete":
				a.sawResponsesTerminal = true
			}
		}
		if a.sawResponsesTerminal {
			a.outputItems = nil
			a.unindexedOutputItems = nil
		}
	}
	*frames = append(*frames, frame)
	return true
}

func (a *sseFrameAccumulator) frameExceedsLimit(size int) bool {
	if a == nil || a.maxPending <= 0 || size <= a.maxPending {
		return false
	}
	a.pending = nil
	a.fragmentInsertions = nil
	streamName := "image"
	if a.validateDataJSON {
		streamName = "Responses"
	}
	a.err = fmt.Errorf("%s SSE frame exceeds maximum allowed size of %d bytes", streamName, a.maxPending)
	return true
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (a *sseFrameAccumulator) AddChunk(chunk []byte) [][]byte {
	if a == nil || a.err != nil || len(chunk) == 0 {
		return nil
	}

	var frames [][]byte
	if len(a.pending) > 0 {
		prefixLen := responsesSSEPrefixLenForPending(a.pending, chunk)
		if prefixLen == 0 {
			if a.frameExceedsLimit(len(a.pending) + len(chunk)) {
				return frames
			}
			a.noteFragmentInsertion(chunk)
			a.pending = append(a.pending, chunk...)
			return frames
		}
		if a.frameExceedsLimit(len(a.pending) + prefixLen) {
			return frames
		}
		a.noteFragmentInsertion(chunk[:prefixLen])
		frame := make([]byte, 0, len(a.pending)+prefixLen)
		frame = append(frame, a.pending...)
		frame = append(frame, chunk[:prefixLen]...)
		a.pending = nil
		if !a.appendFrame(&frames, frame) {
			return frames
		}
		chunk = chunk[prefixLen:]
	}

	consumed := 0
	for consumed < len(chunk) {
		frameLen := responsesSSEFrameLen(chunk[consumed:])
		if frameLen == 0 {
			break
		}
		if a.frameExceedsLimit(frameLen) {
			return frames
		}
		frame := append([]byte(nil), chunk[consumed:consumed+frameLen]...)
		consumed += frameLen
		if !a.appendFrame(&frames, frame) {
			return frames
		}
	}

	remaining := chunk[consumed:]
	if len(remaining) == 0 {
		return frames
	}
	if a.frameExceedsLimit(len(remaining)) {
		return frames
	}
	if len(bytes.TrimSpace(remaining)) == 0 {
		a.pending = nil
		return frames
	}
	a.pending = append(a.pending[:0], remaining...)
	return frames
}

func (a *sseFrameAccumulator) noteFragmentInsertion(chunk []byte) {
	if len(a.fragmentInsertions) >= maxSSEFragmentInsertions || a.pending[len(a.pending)-1] == '\n' {
		return
	}
	insertion := sseFragmentInsertion{start: len(a.pending)}
	switch {
	case bytes.Equal(chunk, []byte(": keep-alive")), bytes.Equal(chunk, []byte(": keepalive")):
		insertion.size = len(chunk)
		insertion.comment = true
	case bytes.HasPrefix(chunk, []byte("data:")):
		insertion.size = len("data:")
		if len(chunk) > insertion.size && chunk[insertion.size] == ' ' {
			insertion.size++
		}
	default:
		return
	}
	a.fragmentInsertions = append(a.fragmentInsertions, insertion)
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (a *sseFrameAccumulator) Flush() [][]byte {
	if a == nil || a.err != nil || len(a.pending) == 0 {
		return nil
	}

	pending := a.pending
	a.pending = nil
	var frames [][]byte
	consumed := 0
	for consumed < len(pending) {
		frameLen := responsesSSEFrameLen(pending[consumed:])
		if frameLen == 0 {
			break
		}
		frame := append([]byte(nil), pending[consumed:consumed+frameLen]...)
		consumed += frameLen
		if !a.appendFrame(&frames, frame) {
			return frames
		}
	}

	remaining := pending[consumed:]
	if len(bytes.TrimSpace(remaining)) == 0 {
		return frames
	}
	if a.validateDataJSON && responsesSSEHasField(remaining, []byte("data:")) {
		a.err = fmt.Errorf("responses SSE stream ended with malformed data")
	} else if imageSSEHasData(remaining) {
		a.err = fmt.Errorf("image SSE stream ended with malformed data")
	}
	return frames
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (a *sseFrameAccumulator) Finalize() [][]byte {
	frames := a.Flush()
	if a != nil && a.validateDataJSON && a.err == nil && !a.sawResponsesTerminal {
		a.err = fmt.Errorf("responses SSE stream ended before response.completed")
	}
	return frames
}

func imageSSEHasData(frame []byte) bool {
	for line := range bytes.SplitSeq(frame, []byte("\n")) {
		trimmed := bytes.TrimSpace(bytes.TrimRight(line, "\r"))
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		if len(bytes.TrimSpace(trimmed[len("data:"):])) > 0 {
			return true
		}
	}
	return false
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (a *sseFrameAccumulator) Err() error {
	if a == nil {
		return nil
	}
	return a.err
}

func withDeferredImageUsage(ctx context.Context) (context.Context, *cliproxyusage.DeferredRecord) {
	deferred := cliproxyusage.NewDeferredRecord()
	return cliproxyusage.WithDeferredRecord(ctx, deferred), deferred
}

type imageHandlerStatusError struct {
	statusCode int
	err        error
}

func (e *imageHandlerStatusError) Error() string {
	if e == nil {
		return ""
	}
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("image request failed with status %d", e.statusCode)
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *imageHandlerStatusError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func (e *imageHandlerStatusError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.statusCode
}

func imageHandlerError(errMsg *handlers.ErrorMessage) error {
	if errMsg == nil {
		return nil
	}
	status := errMsg.StatusCode
	if status <= 0 {
		status = http.StatusInternalServerError
	}
	return &imageHandlerStatusError{statusCode: status, err: errMsg.Error}
}

func imageErrorMessage(err error, fallbackStatus int) *handlers.ErrorMessage {
	if fallbackStatus <= 0 {
		fallbackStatus = http.StatusInternalServerError
	}
	return &handlers.ErrorMessage{
		StatusCode: clienterror.HTTPStatusFromErrorOr(err, fallbackStatus),
		Error:      err,
	}
}

type imageSSEFrameInfo struct {
	sawPayload bool
	terminal   bool
	err        error
}

func inspectImageSSEFrame(frame []byte) imageSSEFrameInfo {
	var info imageSSEFrameInfo
	eventName := responsesSSEEventName(frame)
	payload, hasData, valid := responsesSSEDataPayload(frame)
	if !hasData {
		if eventName == "error" || eventName == "response.failed" {
			info.err = fmt.Errorf("upstream stream reported an error")
		}
		return info
	}
	if !valid {
		info.err = fmt.Errorf("invalid image SSE data JSON")
		return info
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		info.terminal = true
		return info
	}
	info.sawPayload = true
	eventType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
	for _, value := range []string{eventName, eventType} {
		if value == "error" || value == "response.failed" {
			info.err = imageSSEEventError(payload)
			return info
		}
	}
	for _, path := range []string{"error", "response.error"} {
		if value := gjson.GetBytes(payload, path); value.IsObject() ||
			(value.Type == gjson.String && strings.TrimSpace(value.String()) != "") {
			info.err = imageSSEEventError(payload)
			return info
		}
	}
	if eventType == "" {
		eventType = eventName
	}
	switch eventType {
	case "response.completed",
		"response.done",
		"response.incomplete",
		"image_generation.completed",
		"image_edit.completed":
		info.terminal = true
	}
	return info
}

func imageSSEEventError(payload []byte) error {
	status := responsesPayloadErrorStatus(payload, http.StatusBadGateway)
	message := ""
	for _, path := range []string{"error.message", "response.error.message", "message"} {
		if value := strings.TrimSpace(gjson.GetBytes(payload, path).String()); value != "" {
			message = value
			break
		}
	}
	if message == "" {
		message = http.StatusText(status)
	}
	return &imageHandlerStatusError{statusCode: status, err: fmt.Errorf("%s", message)}
}

func imagesModelParts(model string) (prefix string, baseModel string) {
	model = strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if idx := strings.LastIndex(model, "/"); idx >= 0 && idx < len(model)-1 {
		return strings.TrimSpace(model[:idx]), strings.TrimSpace(model[idx+1:])
	}
	return "", model
}

func imagesModelBase(model string) string {
	_, baseModel := imagesModelParts(model)
	return strings.ToLower(strings.TrimSpace(baseModel))
}

func isXAIImagesModel(model string) bool {
	prefix, baseModel := imagesModelParts(model)
	baseModel = strings.ToLower(strings.TrimSpace(baseModel))
	switch baseModel {
	case defaultXAIImagesModel, xaiImages20Model, xaiImagesQualityModel:
	default:
		return false
	}

	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if prefix == "" || prefix == "xai" || prefix == "x-ai" || prefix == "grok" {
		return true
	}

	registeredModel := registry.GetGlobalRegistry().ResolveModelIDCaseInsensitive(
		strings.TrimSpace(thinking.ParseSuffix(model).ModelName),
	)
	if registeredModel == "" {
		return false
	}
	for _, provider := range registry.GetGlobalRegistry().GetModelProviders(registeredModel) {
		if strings.EqualFold(strings.TrimSpace(provider), "xai") {
			return true
		}
	}
	return false
}

func isCodexImagesToolModel(model string) bool {
	return registry.IsOpenAIImageModel(imagesModelBase(model))
}

func isOpenAICompatImagesModel(model string) bool {
	model = strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if model == "" {
		return false
	}
	info := registry.LookupModelInfo(model)
	return info != nil && (info.Type == registry.OpenAIImageModelType ||
		info.Type == "meta" && imagesModelBase(model) == "muse-image-1.0")
}

func isGeminiImagesModel(model string) bool {
	id := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	info := registry.LookupModelInfo(id)
	if info == nil {
		if registered := registry.GetGlobalRegistry().ResolveModelIDCaseInsensitive(id); registered != "" {
			info = registry.LookupModelInfo(registered)
		}
	}
	if info == nil || strings.HasPrefix(imagesModelBase(info.ID), "imagen-") {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(info.Type)) {
	case "gemini", "vertex", "gemini-cli", "aistudio", "antigravity":
	default:
		return false
	}
	supports := func(values []string, target string) bool {
		for _, value := range values {
			if strings.EqualFold(strings.TrimSpace(value), target) {
				return true
			}
		}
		return false
	}
	return supports(info.SupportedOutputModalities, "image") &&
		(len(info.SupportedGenerationMethods) == 0 || supports(info.SupportedGenerationMethods, "generateContent"))
}

func isSupportedImagesModel(model string) bool {
	return isCodexImagesToolModel(model) || isXAIImagesModel(model) ||
		isOpenAICompatImagesModel(model) || isGeminiImagesModel(model)
}

func rejectUnsupportedImagesModel(c *gin.Context, model string) bool {
	if isSupportedImagesModel(model) {
		return false
	}

	c.JSON(
		http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf(
					"Model %s is not supported on %s or %s. Use one of %s, %s, %s, %s, "+
						"a Gemini image model, or a configured openai-compatibility image model.",
					model,
					imagesGenerationsPath,
					imagesEditsPath,
					strings.Join(registry.CodexImageModelIDs(), ", "),
					defaultXAIImagesModel,
					xaiImages20Model,
					xaiImagesQualityModel,
				),
				Type: "invalid_request_error",
			},
		},
	)
	return true
}

func (h *APIHandler) rejectUnavailableImagesHandler(c *gin.Context) bool {
	if h != nil && h.BaseAPIHandler != nil {
		return false
	}
	c.JSON(
		http.StatusInternalServerError, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{Message: "Images handler is unavailable", Type: "server_error"},
		},
	)
	return true
}

func mimeTypeFromOutputFormat(outputFormat string) string {
	if outputFormat == "" {
		return "image/png"
	}
	if strings.Contains(outputFormat, "/") {
		return outputFormat
	}
	switch strings.ToLower(strings.TrimSpace(outputFormat)) {
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "svg":
		return "image/svg+xml"
	default:
		return "image/png"
	}
}

func buildOpenAICompatImagesJSONRequest(rawJSON []byte, imageModel string, stream bool) []byte {
	payload := rawJSON
	if model := strings.TrimSpace(imageModel); model != "" {
		payload, _ = sjson.SetBytes(payload, "model", model)
	}
	if stream {
		payload, _ = sjson.SetBytes(payload, "stream", true)
	} else {
		payload, _ = sjson.DeleteBytes(payload, "stream")
	}
	return payload
}

func buildOpenAICompatImagesMultipartRequest(form *multipart.Form, imageModel string, stream bool) (
	out []byte,
	contentType string,
	err error,
) {
	if form == nil {
		return nil, "", fmt.Errorf("multipart form is nil")
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	defer func() {
		if err != nil {
			_ = writer.Close()
		}
	}()
	if errWrite := writer.WriteField("model", imageModel); errWrite != nil {
		return nil, "", fmt.Errorf("write model field failed: %w", errWrite)
	}
	if stream {
		if errWrite := writer.WriteField("stream", "true"); errWrite != nil {
			return nil, "", fmt.Errorf("write stream field failed: %w", errWrite)
		}
	}
	for key, values := range form.Value {
		if key == "model" || key == "stream" {
			continue
		}
		for _, value := range values {
			if errWrite := writer.WriteField(key, value); errWrite != nil {
				return nil, "", fmt.Errorf("write form field %s failed: %w", key, errWrite)
			}
		}
	}
	if errCopy := httpwire.CopyMultipartFiles(
		writer, form.File, func(err error) {
			log.Errorf("openai images: close upload file error: %v", err)
		},
	); errCopy != nil {
		return nil, "", errCopy
	}
	if errClose := writer.Close(); errClose != nil {
		return nil, "", fmt.Errorf("close multipart writer failed: %w", errClose)
	}
	return body.Bytes(), writer.FormDataContentType(), nil
}

func multipartFileToDataURL(fileHeader *multipart.FileHeader) (string, error) {
	if fileHeader == nil {
		return "", fmt.Errorf("upload file is nil")
	}
	if fileHeader.Size > maxImagesEditMultipartBodyBytes {
		return "", fmt.Errorf("upload file exceeds %d bytes", maxImagesEditMultipartBodyBytes)
	}
	f, err := fileHeader.Open()
	if err != nil {
		return "", fmt.Errorf("open upload file failed: %w", err)
	}
	defer func() {
		if errClose := f.Close(); errClose != nil {
			log.Errorf("openai images: close upload file error: %v", errClose)
		}
	}()

	data, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf("read upload file failed: %w", err)
	}

	mediaType := strings.TrimSpace(fileHeader.Header.Get("Content-Type"))
	if mediaType == "" {
		mediaType = http.DetectContentType(data)
	}

	b64 := base64.StdEncoding.EncodeToString(data)
	return "data:" + mediaType + ";base64," + b64, nil
}

func parseIntField(raw string, fallback int64) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return v
}

func parseBoolField(raw string, fallback bool) bool {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" {
		return fallback
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func normalizeImagesResponseFormat(responseFormat string) string {
	if strings.EqualFold(strings.TrimSpace(responseFormat), "url") {
		return "url"
	}
	return "b64_json"
}

func (h *APIHandler) materializeImageData(
	ctx context.Context,
	c *gin.Context,
	b64JSON string,
	mimeType string,
) (materializedImageArtifact, error) {
	store, builder := h.imageArtifactDependencies()
	if store == nil || builder == nil {
		return materializedImageArtifact{}, fmt.Errorf("image artifact store is unavailable")
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64JSON))
	if err != nil {
		return materializedImageArtifact{}, fmt.Errorf("decode image output failed: %w", err)
	}
	record, err := store.PutBytes(ctx, data, mimeTypeFromOutputFormat(mimeType))
	if err != nil {
		return materializedImageArtifact{}, err
	}
	contentURL, err := builder.ImageArtifactContentURL(c, record)
	if err != nil {
		return materializedImageArtifact{}, err
	}
	return materializedImageArtifact{
		record:     record,
		contentURL: contentURL,
		b64JSON:    strings.TrimSpace(b64JSON),
	}, nil
}

func (h *APIHandler) materializeImageURL(
	ctx context.Context,
	c *gin.Context,
	rawURL string,
) (materializedImageArtifact, error) {
	store, builder := h.imageArtifactDependencies()
	if store == nil || builder == nil {
		return materializedImageArtifact{}, fmt.Errorf("image artifact store is unavailable")
	}
	record, data, err := store.PutRemoteImage(ctx, strings.TrimSpace(rawURL))
	if err != nil {
		return materializedImageArtifact{}, err
	}
	contentURL, err := builder.ImageArtifactContentURL(c, record)
	if err != nil {
		return materializedImageArtifact{}, err
	}
	return materializedImageArtifact{
		record:     record,
		contentURL: contentURL,
		b64JSON:    base64.StdEncoding.EncodeToString(data),
	}, nil
}

func (h *APIHandler) materializeImageDataURL(
	ctx context.Context,
	c *gin.Context,
	raw string,
) (materializedImageArtifact, error) {
	store, builder := h.imageArtifactDependencies()
	if store == nil || builder == nil {
		return materializedImageArtifact{}, fmt.Errorf("image artifact store is unavailable")
	}
	trimmed := strings.TrimSpace(raw)
	record, err := store.PutDataURL(ctx, trimmed)
	if err != nil {
		return materializedImageArtifact{}, err
	}
	contentURL, err := builder.ImageArtifactContentURL(c, record)
	if err != nil {
		return materializedImageArtifact{}, err
	}
	_, encoded, _ := strings.Cut(trimmed, ",")
	return materializedImageArtifact{
		record:     record,
		contentURL: contentURL,
		b64JSON:    strings.TrimSpace(encoded),
	}, nil
}

func (h *APIHandler) materializeImageURLOrDataURL(
	ctx context.Context,
	c *gin.Context,
	raw string,
) (materializedImageArtifact, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(trimmed), "data:image/") {
		return h.materializeImageDataURL(ctx, c, trimmed)
	}
	return h.materializeImageURL(ctx, c, trimmed)
}

func (h *APIHandler) materializeImageSource(
	ctx context.Context,
	c *gin.Context,
	b64JSON string,
	mimeType string,
	rawURL string,
) (materializedImageArtifact, error) {
	if strings.TrimSpace(b64JSON) != "" {
		return h.materializeImageData(ctx, c, b64JSON, mimeType)
	}
	if strings.TrimSpace(rawURL) != "" {
		return h.materializeImageURLOrDataURL(ctx, c, rawURL)
	}
	return materializedImageArtifact{}, fmt.Errorf("image output is empty")
}

func (h *APIHandler) imageArtifactDependencies() (handlers.ImageArtifactStore, handlers.ImageArtifactURLBuilder) {
	if h == nil || h.BaseAPIHandler == nil {
		return nil, nil
	}
	return h.BaseAPIHandler.ImageArtifactStore, h.BaseAPIHandler.ImageArtifactURLBuilder
}

func setImageArtifactFields(item []byte, artifact materializedImageArtifact) []byte {
	if artifact.record.ID != "" {
		item, _ = sjson.SetBytes(item, "artifact_id", artifact.record.ID)
	}
	if artifact.record.SHA256 != "" {
		item, _ = sjson.SetBytes(item, "sha256", artifact.record.SHA256)
	}
	return item
}

func imageStreamCompletionPayload(
	eventName, responseFormat, b64 string,
	artifact materializedImageArtifact,
	usageRaw []byte,
) []byte {
	data, _ := sjson.SetBytes([]byte(`{"type":""}`), "type", eventName)
	if responseFormat == "url" {
		data, _ = sjson.SetBytes(data, "url", artifact.contentURL)
	} else {
		data, _ = sjson.SetBytes(data, "b64_json", b64)
		data, _ = sjson.SetBytes(data, "content_url", artifact.contentURL)
	}
	data = setImageArtifactFields(data, artifact)
	if len(usageRaw) > 0 && json.Valid(usageRaw) {
		data, _ = sjson.SetRawBytes(data, "usage", usageRaw)
	}
	return data
}

func isMaterializableImageURL(raw string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	//goland:noinspection HttpUrlsUsage
	return strings.HasPrefix(trimmed, "data:image/") || strings.HasPrefix(
		trimmed, "http://",
	) || strings.HasPrefix(trimmed, "https://")
}

func imageMIMEFromMap(item map[string]any) string {
	for _, key := range []string{"mime_type", "output_format"} {
		if value, ok := item[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func imageContextForKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "data", "image", "images", "image_url", "image_urls", "image_generation_call", "output":
		return true
	default:
		return false
	}
}

func mapHasImageFields(item map[string]any) bool {
	if item == nil {
		return false
	}
	if _, ok := item["b64_json"].(string); ok {
		return true
	}
	if _, ok := item["partial_image_b64"].(string); ok {
		return true
	}
	if _, ok := item["mime_type"].(string); ok {
		return true
	}
	if _, ok := item["output_format"].(string); ok {
		return true
	}
	if itemType, ok := item["type"].(string); ok {
		itemType = strings.ToLower(strings.TrimSpace(itemType))
		if strings.Contains(itemType, "image") {
			return true
		}
	}
	return false
}

func addImageArtifactFieldsToMap(
	item map[string]any,
	artifact materializedImageArtifact,
	contentURLField bool,
) {
	if artifact.record.ID != "" {
		item["artifact_id"] = artifact.record.ID
	}
	if artifact.record.SHA256 != "" {
		item["sha256"] = artifact.record.SHA256
	}
	if contentURLField && artifact.contentURL != "" {
		item["content_url"] = artifact.contentURL
	}
}

func (h *APIHandler) rewriteOpenAICompatImagesPayload(
	ctx context.Context,
	c *gin.Context,
	payload []byte,
	requireImage bool,
) ([]byte, error) {
	if !json.Valid(payload) {
		return nil, fmt.Errorf("upstream returned invalid image response JSON")
	}
	var value any
	if err := json.Unmarshal(payload, &value); err != nil {
		return nil, fmt.Errorf("decode upstream image response failed: %w", err)
	}
	changed, err := h.rewriteOpenAICompatImageValue(ctx, c, value, false, "")
	if err != nil {
		return nil, err
	}
	if requireImage && !changed {
		return nil, fmt.Errorf("upstream image response did not contain materializable image output")
	}
	out, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode rewritten image response failed: %w", err)
	}
	return out, nil
}

func (h *APIHandler) rewriteOpenAICompatImageValue(
	ctx context.Context,
	c *gin.Context,
	value any,
	imageContext bool,
	inheritedMIME string,
) (bool, error) {
	switch typed := value.(type) {
	case map[string]any:
		if declared := imageMIMEFromMap(typed); declared != "" {
			inheritedMIME = declared
		}
		changed := false
		localImageContext := imageContext || mapHasImageFields(typed)
		var artifact materializedImageArtifact
		if localImageContext {
			if rawB64, ok := typed["b64_json"].(string); ok && strings.TrimSpace(rawB64) != "" {
				var err error
				artifact, err = h.materializeImageData(ctx, c, rawB64, inheritedMIME)
				if err != nil {
					return false, err
				}
				addImageArtifactFieldsToMap(typed, artifact, true)
				changed = true
			}
			if rawURL, ok := typed["url"].(string); ok && isMaterializableImageURL(rawURL) {
				if artifact.contentURL == "" {
					var err error
					artifact, err = h.materializeImageURLOrDataURL(ctx, c, rawURL)
					if err != nil {
						return false, err
					}
				}
				typed["url"] = artifact.contentURL
				addImageArtifactFieldsToMap(typed, artifact, false)
				changed = true
			}
		}
		for key, child := range typed {
			if key == "url" || key == "b64_json" || key == "content_url" || key == "artifact_id" || key == "sha256" {
				continue
			}
			childImageContext := imageContextForKey(key)
			childChanged, err := h.rewriteOpenAICompatImageValue(ctx, c, child, childImageContext, inheritedMIME)
			if err != nil {
				return false, err
			}
			changed = changed || childChanged
		}
		return changed, nil
	case []any:
		changed := false
		for _, child := range typed {
			childChanged, err := h.rewriteOpenAICompatImageValue(ctx, c, child, imageContext, inheritedMIME)
			if err != nil {
				return false, err
			}
			changed = changed || childChanged
		}
		return changed, nil
	default:
		return false, nil
	}
}

func (h *APIHandler) rewriteOpenAICompatSSEFrame(
	ctx context.Context,
	c *gin.Context,
	frame []byte,
) ([]byte, error) {
	payload, hasData, valid := responsesSSEDataPayload(frame)
	if !hasData || bytes.Equal(payload, []byte("[DONE]")) {
		return frame, nil
	}
	if !valid {
		return nil, fmt.Errorf("invalid image SSE data JSON")
	}
	rewritten, err := h.rewriteOpenAICompatImagesPayload(ctx, c, payload, false)
	if err != nil {
		return nil, err
	}

	return replaceResponsesSSEData(frame, rewritten), nil
}

func canonicalXAIImagesModel(model string) string {
	switch baseModel := imagesModelBase(model); baseModel {
	case xaiImages20Model, xaiImagesQualityModel:
		return baseModel
	default:
		return defaultXAIImagesModel
	}
}

func xaiImagesAspectRatio(raw string, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1:1", "square":
		return "1:1"
	case "16:9", "landscape":
		return "16:9"
	case "9:16", "portrait":
		return "9:16"
	case "4:3":
		return "4:3"
	case "3:4":
		return "3:4"
	case "3:2":
		return "3:2"
	case "2:3":
		return "2:3"
	case "9:20":
		return "9:20"
	case "20:9":
		return "20:9"
	default:
		return fallback
	}
}

func xaiImagesAspectRatioFromSize(size string, fallback string) string {
	size = strings.ToLower(strings.TrimSpace(size))
	switch size {
	case "1024x1024", "2048x2048", "1:1":
		return "1:1"
	case "1792x1024", "1920x1080", "16:9":
		return "16:9"
	case "1024x1792", "1080x1920", "9:16":
		return "9:16"
	case "1536x1024", "3:2":
		return "3:2"
	case "1024x1536", "2:3":
		return "2:3"
	case "9:20":
		return "9:20"
	case "20:9":
		return "20:9"
	default:
		return fallback
	}
}

func xaiImagesResolution(raw string, size string, fallback string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "1k" || raw == "2k" {
		return raw
	}
	size = strings.ToLower(strings.TrimSpace(size))
	if strings.Contains(size, "2048") || size == "1920x1080" || size == "1080x1920" {
		return "2k"
	}
	return fallback
}

func xaiImagesRef(imageURL string) []byte {
	ref := []byte(`{"type":"image_url","url":""}`)
	ref, _ = sjson.SetBytes(ref, "url", strings.TrimSpace(imageURL))
	return ref
}

func buildXAIImagesBaseRequest(
	model string,
	prompt string,
	responseFormat string,
	aspectRatio string,
	resolution string,
	quality string,
	n int64,
) []byte {
	req := []byte(`{}`)
	req, _ = sjson.SetBytes(req, "model", canonicalXAIImagesModel(model))
	req, _ = sjson.SetBytes(req, "prompt", strings.TrimSpace(prompt))
	req, _ = sjson.SetBytes(req, "response_format", normalizeImagesResponseFormat(responseFormat))
	if aspectRatio != "" {
		req, _ = sjson.SetBytes(req, "aspect_ratio", aspectRatio)
	}
	if resolution != "" {
		req, _ = sjson.SetBytes(req, "resolution", resolution)
	}
	if quality := strings.TrimSpace(quality); quality != "" {
		req, _ = sjson.SetBytes(req, "quality", quality)
	}
	if n > 0 {
		req, _ = sjson.SetBytes(req, "n", n)
	}
	return req
}

func buildXAIImagesGenerationsRequest(rawJSON []byte, model string, responseFormat string) []byte {
	prompt := strings.TrimSpace(gjson.GetBytes(rawJSON, "prompt").String())
	size := strings.TrimSpace(gjson.GetBytes(rawJSON, "size").String())
	aspectRatio := xaiImagesAspectRatio(gjson.GetBytes(rawJSON, "aspect_ratio").String(), "")
	aspectRatio = xaiImagesAspectRatioFromSize(size, aspectRatio)
	if aspectRatio == "" {
		aspectRatio = xaiImagesDefaultAspectRatio
	}
	resolution := xaiImagesResolution(
		gjson.GetBytes(rawJSON, "resolution").String(),
		size,
		xaiImagesDefaultResolution,
	)
	quality := gjson.GetBytes(rawJSON, "quality").String()
	n := int64(0)
	if v := gjson.GetBytes(rawJSON, "n"); v.Exists() && v.Type == gjson.Number {
		n = v.Int()
	}
	return buildXAIImagesBaseRequest(model, prompt, responseFormat, aspectRatio, resolution, quality, n)
}

func buildXAIImagesEditRequest(
	model string,
	prompt string,
	images []string,
	responseFormat string,
	aspectRatio string,
	resolution string,
	quality string,
	n int64,
) []byte {
	req := buildXAIImagesBaseRequest(model, prompt, responseFormat, aspectRatio, resolution, quality, n)
	trimmedImages := make([]string, 0, len(images))
	for _, img := range images {
		if strings.TrimSpace(img) != "" {
			trimmedImages = append(trimmedImages, strings.TrimSpace(img))
		}
	}
	if len(trimmedImages) == 1 {
		req, _ = sjson.SetRawBytes(req, "image", xaiImagesRef(trimmedImages[0]))
		return req
	}
	for _, img := range trimmedImages {
		req, _ = sjson.SetRawBytes(req, "images.-1", xaiImagesRef(img))
	}
	return req
}

func collectXAIImagesFromJSON(rawJSON []byte) []string {
	var images []string
	appendImage := func(url string) {
		url = strings.TrimSpace(url)
		if url != "" {
			images = append(images, url)
		}
	}

	if image := gjson.GetBytes(rawJSON, "image"); image.Exists() {
		if image.Type == gjson.String {
			appendImage(image.String())
		} else if image.Type == gjson.JSON {
			appendImage(image.Get("image_url.url").String())
			if imageURL := image.Get("image_url"); imageURL.Type == gjson.String {
				appendImage(imageURL.String())
			}
			appendImage(image.Get("url").String())
		}
	}
	if imagesResult := gjson.GetBytes(rawJSON, "images"); imagesResult.IsArray() {
		for _, img := range imagesResult.Array() {
			if img.Type == gjson.String {
				appendImage(img.String())
				continue
			}
			appendImage(img.Get("image_url.url").String())
			if imageURL := img.Get("image_url"); imageURL.Type == gjson.String {
				appendImage(imageURL.String())
			}
			appendImage(img.Get("url").String())
		}
	}
	return images
}

func xaiImagesEditOptionsFromJSON(
	rawJSON []byte,
) (aspectRatio string, resolution string, quality string, n int64) {
	size := strings.TrimSpace(gjson.GetBytes(rawJSON, "size").String())
	aspectRatio = xaiImagesAspectRatio(gjson.GetBytes(rawJSON, "aspect_ratio").String(), "")
	aspectRatio = xaiImagesAspectRatioFromSize(size, aspectRatio)
	resolution = xaiImagesResolution(gjson.GetBytes(rawJSON, "resolution").String(), size, "")
	quality = gjson.GetBytes(rawJSON, "quality").String()
	if v := gjson.GetBytes(rawJSON, "n"); v.Exists() && v.Type == gjson.Number {
		n = v.Int()
	}
	return aspectRatio, resolution, quality, n
}

func extractXAIImagesResponse(
	payload []byte,
) (results []xaiImageResult, createdAt int64, usageRaw []byte, err error) {
	if !json.Valid(payload) {
		return nil, 0, nil, fmt.Errorf("upstream returned invalid image response JSON")
	}

	createdAt = gjson.GetBytes(payload, "created").Int()
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
	}

	data := gjson.GetBytes(payload, "data")
	if data.IsArray() {
		for _, item := range data.Array() {
			result := xaiImageResult{
				B64JSON:       strings.TrimSpace(item.Get("b64_json").String()),
				URL:           strings.TrimSpace(item.Get("url").String()),
				RevisedPrompt: strings.TrimSpace(item.Get("revised_prompt").String()),
				MimeType:      strings.TrimSpace(item.Get("mime_type").String()),
			}
			if result.MimeType == "" {
				result.MimeType = mimeTypeFromOutputFormat(
					strings.TrimSpace(item.Get("output_format").String()),
				)
			}
			if result.MimeType == "" {
				result.MimeType = "image/png"
			}
			if result.B64JSON == "" && result.URL == "" {
				continue
			}
			results = append(results, result)
		}
	}
	if len(results) == 0 {
		return nil, 0, nil, fmt.Errorf("upstream did not return image output")
	}

	if usage := gjson.GetBytes(payload, "usage"); usage.Exists() && usage.IsObject() {
		usageRaw = []byte(usage.Raw)
	}

	return results, createdAt, usageRaw, nil
}

func (h *APIHandler) buildImagesAPIResponseFromXAI(
	ctx context.Context,
	c *gin.Context,
	payload []byte,
	responseFormat string,
) ([]byte, error) {
	results, createdAt, usageRaw, err := extractXAIImagesResponse(payload)
	if err != nil {
		return nil, err
	}

	out := []byte(`{"created":0,"data":[]}`)
	out, _ = sjson.SetBytes(out, "created", createdAt)
	responseFormat = normalizeImagesResponseFormat(responseFormat)

	for _, img := range results {
		artifact, errMaterialize := h.materializeImageSource(ctx, c, img.B64JSON, img.MimeType, img.URL)
		if errMaterialize != nil {
			return nil, errMaterialize
		}
		item := []byte(`{}`)
		if responseFormat == "url" {
			item, _ = sjson.SetBytes(item, "url", artifact.contentURL)
		} else {
			item, _ = sjson.SetBytes(item, "b64_json", artifact.b64JSON)
			item, _ = sjson.SetBytes(item, "content_url", artifact.contentURL)
		}
		item = setImageArtifactFields(item, artifact)
		if img.RevisedPrompt != "" {
			item, _ = sjson.SetBytes(item, "revised_prompt", img.RevisedPrompt)
		}
		out, _ = sjson.SetRawBytes(out, "data.-1", item)
	}

	if len(usageRaw) > 0 && json.Valid(usageRaw) {
		out, _ = sjson.SetRawBytes(out, "usage", usageRaw)
	}

	return out, nil
}

func (h *APIHandler) handleXAIImages(
	c *gin.Context,
	xaiReq []byte,
	routeModel string,
	responseFormat string,
	streamPrefix string,
	stream bool,
	implicitFields ...string,
) {
	if responseFormat == "" {
		implicitFields = append(implicitFields, "response_format")
	}
	original := xaiReq
	for _, field := range implicitFields {
		var err error
		original, err = sjson.DeleteBytes(original, field)
		if err != nil {
			h.WriteErrorResponse(c, imageErrorMessage(err, http.StatusInternalServerError))
			return
		}
	}
	request := &util.XAIImageRequest{OriginalRequest: original, ResponseFormat: responseFormat}
	if stream {
		h.streamXAIImages(c, xaiReq, routeModel, request, streamPrefix)
		return
	}
	h.collectXAIImages(c, xaiReq, routeModel, request)
}

func (h *APIHandler) handleOpenAICompatImages(
	c *gin.Context,
	compatReq []byte,
	imageModel string,
	stream bool,
) {
	if stream {
		h.streamOpenAICompatImages(c, compatReq, imageModel)
		return
	}
	h.collectOpenAICompatImages(c, compatReq, imageModel)
}

func withOpenAIImageServiceTier(ctx context.Context, c *gin.Context) context.Context {
	if c == nil {
		return ctx
	}
	serviceTier := strings.TrimSpace(c.PostForm("service_tier"))
	if serviceTier == "" {
		return ctx
	}
	return cliproxyusage.WithServiceTier(ctx, serviceTier)
}

func (h *APIHandler) collectOpenAICompatImages(c *gin.Context, compatReq []byte, imageModel string) {
	c.Header("Content-Type", "application/json")

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, c.Request.Context())
	cliCtx = withOpenAIImageServiceTier(cliCtx, c)
	cliCtx, deferredUsage := withDeferredImageUsage(cliCtx)
	var finalErr error
	defer func() { deferredUsage.Complete(cliCtx, finalErr) }()
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)

	model := strings.TrimSpace(imageModel)
	resp, upstreamHeaders, errMsg := h.ExecuteImageWithAuthManager(
		cliCtx,
		xaiImagesHandlerType,
		model,
		compatReq,
		"",
	)
	stopKeepAlive()
	if errMsg != nil {
		finalErr = imageHandlerError(errMsg)
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		cliCancel(finalErr)
		return
	}
	if len(bytes.TrimSpace(resp)) == 0 {
		errMsg := imageErrorMessage(fmt.Errorf("upstream returned empty image response"), http.StatusBadGateway)
		finalErr = imageHandlerError(errMsg)
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		cliCancel(finalErr)
		return
	}

	out, err := h.rewriteOpenAICompatImagesPayload(cliCtx, c, resp, true)
	finalErr = h.deliverImageResponse(c, upstreamHeaders, out, err)
	cliCancel(finalErr)
}

func (h *APIHandler) deliverImageResponse(c *gin.Context, upstreamHeaders http.Header, out []byte, err error) error {
	if err != nil {
		errMsg := imageErrorMessage(err, http.StatusBadGateway)
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		return imageHandlerError(errMsg)
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	flusher, _ := c.Writer.(http.Flusher)
	return deliverCollectedImagesResponse(c.Writer, flusher, out, nil)
}

func (h *APIHandler) startStreamWaitKeepAlive(
	c *gin.Context,
	ctx context.Context,
	flusher http.Flusher,
	cancel context.CancelCauseFunc,
) func() error {
	interval := handlers.StreamingKeepAliveInterval(h.ConfigSnapshot())
	if interval <= 0 {
		return func() error { return nil }
	}
	stopped := make(chan struct{})
	finished := make(chan struct{})
	var stopOnce sync.Once
	var writeErr error
	go func() {
		defer close(finished)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopped:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				handlers.SetSSEHeaders(c)
				writeErr = handlers.DeliverStreamResponse(
					c.Writer, flusher, func() error {
						return handlers.WriteStreamBytes(c.Writer, []byte(": keep-alive\n\n"))
					},
				)
				if writeErr != nil {
					handlers.MarkStreamRequestFailure(c, writeErr)
					cancel(writeErr)
					return
				}
			}
		}
	}()
	return func() error {
		stopOnce.Do(func() { close(stopped) })
		<-finished
		return writeErr
	}
}

func (h *APIHandler) writeInitialStreamError(
	c *gin.Context,
	flusher http.Flusher,
	errMsg *handlers.ErrorMessage,
) error {
	errMsg = sanitizeOpenAIUpstreamError(errMsg)
	if c.Writer.Written() {
		handlers.MarkStreamRequestFailure(c, imageHandlerError(errMsg))
	}
	errWrite := handlers.DeliverTerminalStreamResponse(
		c.Writer, flusher, func() error {
			if !c.Writer.Written() || errMsg.DirectResponse {
				return h.WriteErrorResponseWithError(c, errMsg)
			}
			_, body := h.ClientErrorResponse(errMsg)
			return handlers.WriteStreamBytes(c.Writer, []byte("event: error\ndata: "), body, []byte("\n\n"))
		},
	)
	handlers.AcknowledgeStreamError(errMsg, errWrite)
	return errWrite
}

func (h *APIHandler) streamOpenAICompatImages(c *gin.Context, compatReq []byte, imageModel string) {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(
			http.StatusInternalServerError, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Streaming not supported",
					Type:    "server_error",
				},
			},
		)
		return
	}

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, c.Request.Context())
	cliCtx, cancelWait := context.WithCancelCause(cliCtx)
	defer cancelWait(nil)
	cliCtx = withOpenAIImageServiceTier(cliCtx, c)
	cliCtx, deferredUsage := withDeferredImageUsage(cliCtx)
	var finalErr error
	defer func() { deferredUsage.Complete(cliCtx, finalErr) }()
	stopKeepAlive := h.startStreamWaitKeepAlive(c, cliCtx, flusher, cancelWait)
	defer func() { _ = stopKeepAlive() }()
	model := strings.TrimSpace(imageModel)
	dataChan, upstreamHeaders, errChan := h.ExecuteImageStreamChunksWithAuthManager(
		cliCtx, xaiImagesHandlerType, model, compatReq, "",
	)
	chunk, errInitial := h.waitForImagesStream(cliCtx, c, flusher, dataChan, errChan, stopKeepAlive)
	if errInitial != nil {
		finalErr = errInitial
		cliCancel(finalErr)
		return
	}

	handlers.SetSSEHeaders(c)
	c.Header("Access-Control-Allow-Origin", "*")
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	finalErr = h.forwardRawImageStreamChunks(cliCtx, c, dataChan, errChan, chunk)
	cliCancel(finalErr)
}

func (h *APIHandler) waitForImagesStream(
	ctx context.Context, c *gin.Context, flusher http.Flusher, data <-chan coreexecutor.StreamChunk,
	errs <-chan *handlers.ErrorMessage, stopKeepAlive func() error,
) (coreexecutor.StreamChunk, error) {
	chunk, errMsg, errInitial := receiveInitialResponsesStreamChunk(ctx, data, errs, nil, nil)
	if err := stopKeepAlive(); err != nil {
		return coreexecutor.StreamChunk{}, err
	}
	if errInitial != nil {
		if ctx.Err() != nil {
			cause := context.Cause(ctx)
			handlers.MarkStreamRequestFailure(c, cause)
			return coreexecutor.StreamChunk{}, cause
		}
		errMsg = imageErrorMessage(fmt.Errorf("upstream returned empty image stream"), http.StatusBadGateway)
	}
	if errMsg != nil {
		err := imageHandlerError(errMsg)
		if errWrite := h.writeInitialStreamError(c, flusher, errMsg); errWrite != nil {
			err = errors.Join(err, errWrite)
		}
		return coreexecutor.StreamChunk{}, err
	}
	return chunk, nil
}

func (h *APIHandler) forwardRawImageStream(
	ctx context.Context,
	c *gin.Context,
	data <-chan []byte,
	errs <-chan *handlers.ErrorMessage,
	firstChunk []byte,
) error {
	chunks := imageStreamChunks(ctx, data)
	return h.forwardRawImageStreamChunksWithMode(
		ctx, c, chunks, errs, true, coreexecutor.StreamChunk{Payload: firstChunk},
	)
}

func imageStreamChunks(ctx context.Context, data <-chan []byte) <-chan coreexecutor.StreamChunk {
	chunks := make(chan coreexecutor.StreamChunk)
	if data == nil {
		close(chunks)
		return chunks
	}
	go func() {
		defer close(chunks)
		for chunk := range data {
			if ctx == nil {
				chunks <- coreexecutor.StreamChunk{Payload: chunk}
				continue
			}
			select {
			case <-ctx.Done():
				return
			case chunks <- coreexecutor.StreamChunk{Payload: chunk}:
			}
		}
	}()
	return chunks
}

func (h *APIHandler) forwardRawImageStreamChunks(
	ctx context.Context,
	c *gin.Context,
	data <-chan coreexecutor.StreamChunk,
	errs <-chan *handlers.ErrorMessage,
	initial ...coreexecutor.StreamChunk,
) error {
	return h.forwardRawImageStreamChunksWithMode(ctx, c, data, errs, false, initial...)
}

func imageStreamErrorPayload(errMsg *handlers.ErrorMessage) []byte {
	status := http.StatusInternalServerError
	if errMsg.StatusCode > 0 {
		status = errMsg.StatusCode
	}
	errText := http.StatusText(status)
	if errMsg.Error != nil && strings.TrimSpace(errMsg.Error.Error()) != "" {
		errText = errMsg.Error.Error()
	}
	return handlers.BuildErrorResponseBody(status, safeOpenAIUpstreamErrorText(errText))
}

func imageStreamCompletionError(sawPayload, completed bool) error {
	if !sawPayload {
		return fmt.Errorf("upstream returned empty image stream")
	}
	if !completed {
		return fmt.Errorf("image stream disconnected before completion")
	}
	return nil
}

func imageStreamFrameWriters(
	acc *sseFrameAccumulator,
	processFrames func([][]byte) error,
	writeProcessingError func(error, bool) error,
) (func([]byte) error, func() error) {
	writeFrames := func(frames [][]byte, flushOnError bool) error {
		if err := processFrames(frames); err != nil {
			return writeProcessingError(err, flushOnError)
		}
		if err := acc.Err(); err != nil {
			return writeProcessingError(err, flushOnError)
		}
		return nil
	}
	return func(chunk []byte) error { return writeFrames(acc.AddChunk(chunk), true) },
		func() error { return writeFrames(acc.Flush(), false) }
}

func (h *APIHandler) forwardRawImageStreamChunksWithMode(
	ctx context.Context,
	c *gin.Context,
	data <-chan coreexecutor.StreamChunk,
	errs <-chan *handlers.ErrorMessage,
	deferTerminal bool,
	initial ...coreexecutor.StreamChunk,
) error {
	flusher, _ := c.Writer.(http.Flusher)
	acc := newBoundedSSEFrameAccumulator(maxImagesEditMultipartBodyBytes)
	var terminalFrames [][]byte
	terminalBytes := 0
	sawPayload := false
	sawTerminal := false
	var resultErr error

	emitError := func(errMsg *handlers.ErrorMessage) error {
		if errMsg == nil {
			return nil
		}
		body := imageStreamErrorPayload(errMsg)
		return handlers.WriteStreamBytes(
			c.Writer, []byte("event: error\ndata: "), body, []byte("\n\n"),
		)
	}
	writeProcessingError := func(err error, flush bool) error {
		errMsg := imageErrorMessage(err, http.StatusBadGateway)
		if !sawTerminal || deferTerminal {
			if errWrite := emitError(errMsg); errWrite != nil {
				return errWrite
			}
		}
		if flush {
			if errFlush := handlers.FlushStreamResponse(c.Writer, flusher); errFlush != nil {
				return errFlush
			}
		}
		return imageHandlerError(errMsg)
	}
	processFrames := func(frames [][]byte) error {
		for _, frame := range frames {
			info := inspectImageSSEFrame(frame)
			if sawTerminal {
				if info.sawPayload || info.terminal || info.err != nil {
					return fmt.Errorf("image stream event received after completion")
				}
				continue
			}
			if info.err != nil {
				return info.err
			}
			sawPayload = sawPayload || info.sawPayload
			out, errRewrite := h.rewriteOpenAICompatSSEFrame(ctx, c, frame)
			if errRewrite != nil {
				return errRewrite
			}
			if !info.terminal || !deferTerminal {
				if errWrite := handlers.WriteStreamBytes(c.Writer, out); errWrite != nil {
					return errWrite
				}
				if info.terminal {
					sawTerminal = true
				}
				continue
			}
			sawTerminal = true
			if terminalBytes > maxImagesEditMultipartBodyBytes-len(out) {
				return fmt.Errorf(
					"image stream terminal events exceed %d bytes",
					maxImagesEditMultipartBodyBytes,
				)
			}
			terminalFrames = append(terminalFrames, out)
			terminalBytes += len(out)
		}
		return nil
	}
	writeChunk, flushFrames := imageStreamFrameWriters(acc, processFrames, writeProcessingError)
	writeDone := func() error {
		if err := flushFrames(); err != nil {
			return err
		}
		if err := imageStreamCompletionError(sawPayload, sawTerminal); err != nil {
			return writeProcessingError(err, false)
		}
		for _, frame := range terminalFrames {
			if errWrite := handlers.WriteStreamBytes(c.Writer, frame); errWrite != nil {
				return errWrite
			}
		}
		return nil
	}

	h.BaseAPIHandler.ForwardStreamChunks(
		c,
		flusher,
		func(err error) { resultErr = err },
		data,
		errs,
		handlers.StreamChunkForwardOptions{
			RequireTerminal:  !deferTerminal,
			ProtocolTerminal: func() bool { return !deferTerminal && sawTerminal },
			WriteChunk:       writeChunk,
			WriteTerminalError: func(errMsg *handlers.ErrorMessage) error {
				terminalFrames = nil
				return emitError(errMsg)
			},
			WriteDone: writeDone,
		},
		initial...,
	)
	return resultErr
}

func (h *APIHandler) collectXAIImages(c *gin.Context, xaiReq []byte, routeModel string, request *util.XAIImageRequest) {
	c.Header("Content-Type", "application/json")

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, c.Request.Context())
	cliCtx = util.WithXAIImageRequest(cliCtx, request)
	cliCtx, deferredUsage := withDeferredImageUsage(cliCtx)
	var finalErr error
	defer func() { deferredUsage.Complete(cliCtx, finalErr) }()
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)

	model := strings.TrimSpace(routeModel)
	resp, upstreamHeaders, errMsg := h.ExecuteImageWithAuthManager(
		cliCtx,
		xaiImagesHandlerType,
		model,
		xaiReq,
		"",
	)
	stopKeepAlive()
	if errMsg != nil {
		finalErr = imageHandlerError(errMsg)
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		cliCancel(finalErr)
		return
	}

	out, err := h.buildImagesAPIResponseFromXAI(cliCtx, c, resp, request.ResponseFormat)
	finalErr = h.deliverImageResponse(c, upstreamHeaders, out, err)
	cliCancel(finalErr)
}

func (h *APIHandler) streamXAIImages(
	c *gin.Context,
	xaiReq []byte,
	routeModel string,
	request *util.XAIImageRequest,
	streamPrefix string,
) {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(
			http.StatusInternalServerError, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Streaming not supported",
					Type:    "server_error",
				},
			},
		)
		return
	}

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, c.Request.Context())
	cliCtx, cancelWait := context.WithCancelCause(cliCtx)
	defer cancelWait(nil)
	cliCtx = util.WithXAIImageRequest(cliCtx, request)
	cliCtx, deferredUsage := withDeferredImageUsage(cliCtx)
	var finalErr error
	defer func() { deferredUsage.Complete(cliCtx, finalErr) }()
	stopKeepAlive := h.startStreamWaitKeepAlive(c, cliCtx, flusher, cancelWait)
	defer func() { _ = stopKeepAlive() }()
	model := strings.TrimSpace(routeModel)
	resp, upstreamHeaders, errMsg := h.ExecuteImageWithAuthManager(
		cliCtx,
		xaiImagesHandlerType,
		model,
		xaiReq,
		"",
	)
	if finalErr = stopKeepAlive(); finalErr != nil {
		cliCancel(finalErr)
		return
	}
	if errMsg != nil {
		finalErr = imageHandlerError(errMsg)
		if errWrite := h.writeInitialStreamError(c, flusher, errMsg); errWrite != nil {
			finalErr = errors.Join(finalErr, errWrite)
		}
		cliCancel(finalErr)
		return
	}

	results, _, usageRaw, err := extractXAIImagesResponse(resp)
	if err != nil {
		errMsg := imageErrorMessage(err, http.StatusBadGateway)
		finalErr = imageHandlerError(errMsg)
		if errWrite := h.writeInitialStreamError(c, flusher, errMsg); errWrite != nil {
			finalErr = errors.Join(finalErr, errWrite)
		}
		cliCancel(finalErr)
		return
	}

	handlers.SetSSEHeaders(c)
	c.Header("Access-Control-Allow-Origin", "*")
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)

	eventName := streamPrefix + ".completed"
	responseFormat := normalizeImagesResponseFormat(request.ResponseFormat)
	for _, img := range results {
		artifact, errMaterialize := h.materializeImageSource(cliCtx, c, img.B64JSON, img.MimeType, img.URL)
		if errMaterialize != nil {
			errMsg := imageErrorMessage(errMaterialize, http.StatusBadGateway)
			finalErr = imageHandlerError(errMsg)
			body := handlers.BuildErrorResponseBody(
				errMsg.StatusCode, safeOpenAIUpstreamErrorText(errMaterialize.Error()),
			)
			finalErr = errors.Join(
				finalErr, handlers.DeliverStreamResponse(
					c.Writer, flusher, func() error {
						return handlers.WriteStreamBytes(
							c.Writer,
							[]byte("event: error\ndata: "),
							body,
							[]byte("\n\n"),
						)
					},
				),
			)
			handlers.MarkStreamRequestFailure(c, finalErr)
			cliCancel(finalErr)
			return
		}
		data := imageStreamCompletionPayload(eventName, responseFormat, artifact.b64JSON, artifact, usageRaw)
		finalErr = handlers.DeliverStreamResponse(
			c.Writer, flusher, func() error {
				return handlers.WriteStreamBytes(
					c.Writer,
					[]byte("event: "+eventName+"\ndata: "),
					data,
					[]byte("\n\n"),
				)
			},
		)
		if finalErr != nil {
			handlers.MarkStreamRequestFailure(c, finalErr)
			cliCancel(finalErr)
			return
		}
	}
	cliCancel(nil)
}

func (h *APIHandler) readImagesJSON(c *gin.Context) ([]byte, string, string, string, bool) {
	rawJSON, err := handlers.ReadRequestBody(c)
	if err != nil {
		c.JSON(
			handlers.RequestBodyErrorStatus(err), handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: fmt.Sprintf("Invalid request: %v", err),
					Type:    "invalid_request_error",
				},
			},
		)
		return nil, "", "", "", false
	}
	if !json.Valid(rawJSON) {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Invalid request: body must be valid JSON",
					Type:    "invalid_request_error",
				},
			},
		)
		return nil, "", "", "", false
	}

	imageModel := strings.TrimSpace(gjson.GetBytes(rawJSON, "model").String())
	if imageModel == "" {
		imageModel = defaultImagesToolModel
	}
	if rejectUnsupportedImagesModel(c, imageModel) || h.rejectUnavailableImagesHandler(c) {
		return nil, "", "", "", false
	}

	prompt := strings.TrimSpace(gjson.GetBytes(rawJSON, "prompt").String())
	if prompt == "" {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Invalid request: prompt is required",
					Type:    "invalid_request_error",
				},
			},
		)
		return nil, "", "", "", false
	}

	responseFormat := strings.TrimSpace(gjson.GetBytes(rawJSON, "response_format").String())
	if responseFormat == "" {
		responseFormat = "b64_json"
	}
	stream := gjson.GetBytes(rawJSON, "stream").Bool()
	return rawJSON, imageModel, prompt, responseFormat, stream
}

func (h *APIHandler) prepareImagesRequest(c *gin.Context) bool {
	if h == nil || h.BaseAPIHandler == nil {
		return true
	}
	cfg := h.ConfigSnapshot()
	disabled := cfg != nil && cfg.DisableImageGeneration == internalconfig.DisableImageGenerationAll
	if disabled && (h.AuthManager == nil || !h.AuthManager.HasImageGenerationEnabledOverride()) {
		c.AbortWithStatus(http.StatusNotFound)
		return false
	}
	ctx := handlers.WithImageGenerationEligibility(c.Request.Context(), disabled)
	c.Request = c.Request.WithContext(ctx)
	return true
}

func (h *APIHandler) ImagesGenerations(c *gin.Context) {
	if !h.prepareImagesRequest(c) {
		return
	}

	rawJSON, imageModel, prompt, responseFormat, stream := h.readImagesJSON(c)
	if rawJSON == nil {
		return
	}

	if isCodexImagesToolModel(imageModel) {
		compatReq := buildOpenAICompatImagesJSONRequest(rawJSON, imageModel, stream)
		//noinspection GoMaybeNil
		h.handleOpenAICompatImages(c, compatReq, imageModel, stream)
		return
	}
	if isXAIImagesModel(imageModel) {
		xaiReq := buildXAIImagesGenerationsRequest(rawJSON, imageModel, responseFormat)
		aspect, resolution, _, _ := xaiImagesEditOptionsFromJSON(rawJSON)
		var implicitFields []string
		if aspect == "" {
			implicitFields = append(implicitFields, "aspect_ratio")
		}
		if resolution == "" {
			implicitFields = append(implicitFields, "resolution")
		}
		requestedFormat := strings.TrimSpace(gjson.GetBytes(rawJSON, "response_format").String())
		//noinspection GoMaybeNil
		h.handleXAIImages(c, xaiReq, imageModel, requestedFormat, "image_generation", stream, implicitFields...)
		return
	}
	if isOpenAICompatImagesModel(imageModel) {
		compatReq := buildOpenAICompatImagesJSONRequest(rawJSON, imageModel, stream)
		//noinspection GoMaybeNil
		h.handleOpenAICompatImages(c, compatReq, imageModel, stream)
		return
	}

	h.handleGeminiImages(c, rawJSON, imageModel, prompt, nil, "", responseFormat, stream)
}

func (h *APIHandler) ImagesEdits(c *gin.Context) {
	if !h.prepareImagesRequest(c) {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxImagesEditMultipartBodyBytes)

	contentType := strings.ToLower(strings.TrimSpace(c.GetHeader("Content-Type")))
	if strings.HasPrefix(contentType, "application/json") {
		//noinspection GoMaybeNil
		h.imagesEditsFromJSON(c)
		return
	}
	if strings.HasPrefix(contentType, "multipart/form-data") || contentType == "" {
		//noinspection GoMaybeNil
		h.imagesEditsFromMultipart(c)
		return
	}

	c.JSON(
		http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf("Invalid request: unsupported Content-Type %q", contentType),
				Type:    "invalid_request_error",
			},
		},
	)
}

func (h *APIHandler) imagesEditsFromMultipart(c *gin.Context) {
	if err := c.Request.ParseMultipartForm(maxImagesEditMultipartMemoryBytes); err != nil {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: fmt.Sprintf("Invalid request: %v", err),
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}
	form := c.Request.MultipartForm
	if form == nil {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Invalid request: multipart form is required",
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}
	defer func() { _ = form.RemoveAll() }()

	imageModel := strings.TrimSpace(c.PostForm("model"))
	if imageModel == "" {
		imageModel = defaultImagesToolModel
	}
	if rejectUnsupportedImagesModel(c, imageModel) || h.rejectUnavailableImagesHandler(c) {
		return
	}

	prompt := strings.TrimSpace(c.PostForm("prompt"))
	if prompt == "" {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Invalid request: prompt is required",
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}

	var imageFiles []*multipart.FileHeader
	if files := form.File["image[]"]; len(files) > 0 {
		imageFiles = files
	} else if files := form.File["image"]; len(files) > 0 {
		imageFiles = files
	}
	if len(imageFiles) == 0 && imagesModelBase(imageModel) == "muse-image-1.0" {
		for index := 0; ; index++ {
			files := form.File[fmt.Sprintf("image[%d]", index)]
			if len(files) == 0 {
				break
			}
			imageFiles = append(imageFiles, files...)
		}
	}
	if len(imageFiles) == 0 {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Invalid request: image is required",
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}

	responseFormat := strings.TrimSpace(c.PostForm("response_format"))
	if responseFormat == "" {
		responseFormat = "b64_json"
	}
	stream := parseBoolField(c.PostForm("stream"), false)

	if isCodexImagesToolModel(imageModel) || isOpenAICompatImagesModel(imageModel) {
		compatReq, contentType, errBuild := buildOpenAICompatImagesMultipartRequest(form, imageModel, stream)
		if errBuild != nil {
			c.JSON(
				http.StatusBadRequest, handlers.ErrorResponse{
					Error: handlers.ErrorDetail{
						Message: fmt.Sprintf("Invalid request: %v", errBuild),
						Type:    "invalid_request_error",
					},
				},
			)
			return
		}
		c.Request.Header.Set("Content-Type", contentType)
		h.handleOpenAICompatImages(c, compatReq, imageModel, stream)
		return
	}

	images := make([]string, 0, len(imageFiles))
	for _, fh := range imageFiles {
		dataURL, err := multipartFileToDataURL(fh)
		if err != nil {
			c.JSON(
				http.StatusBadRequest, handlers.ErrorResponse{
					Error: handlers.ErrorDetail{
						Message: fmt.Sprintf("Invalid request: %v", err),
						Type:    "invalid_request_error",
					},
				},
			)
			return
		}
		images = append(images, dataURL)
	}

	var maskDataURL string
	if maskFiles := form.File["mask"]; len(maskFiles) > 0 && maskFiles[0] != nil {
		dataURL, err := multipartFileToDataURL(maskFiles[0])
		if err != nil {
			c.JSON(
				http.StatusBadRequest, handlers.ErrorResponse{
					Error: handlers.ErrorDetail{
						Message: fmt.Sprintf("Invalid request: %v", err),
						Type:    "invalid_request_error",
					},
				},
			)
			return
		}
		maskDataURL = dataURL
	}

	if isXAIImagesModel(imageModel) {
		aspectRatio := xaiImagesAspectRatio(c.PostForm("aspect_ratio"), "")
		aspectRatio = xaiImagesAspectRatioFromSize(c.PostForm("size"), aspectRatio)
		resolution := xaiImagesResolution(c.PostForm("resolution"), c.PostForm("size"), "")
		n := parseIntField(c.PostForm("n"), 0)
		xaiReq := buildXAIImagesEditRequest(
			imageModel, prompt, images, responseFormat, aspectRatio, resolution, c.PostForm("quality"), n,
		)
		requestedFormat := strings.TrimSpace(c.PostForm("response_format"))
		h.handleXAIImages(c, xaiReq, imageModel, requestedFormat, "image_edit", stream)
		return
	}

	h.handleGeminiImages(c, nil, imageModel, prompt, images, maskDataURL, responseFormat, stream)
}

func (h *APIHandler) imagesEditsFromJSON(c *gin.Context) {
	rawJSON, imageModel, prompt, responseFormat, stream := h.readImagesJSON(c)
	if rawJSON == nil {
		return
	}

	if isCodexImagesToolModel(imageModel) || isOpenAICompatImagesModel(imageModel) {
		compatReq := buildOpenAICompatImagesJSONRequest(rawJSON, imageModel, stream)
		h.handleOpenAICompatImages(c, compatReq, imageModel, stream)
		return
	}
	if isXAIImagesModel(imageModel) {
		xaiImages := collectXAIImagesFromJSON(rawJSON)
		if len(xaiImages) == 0 {
			c.JSON(
				http.StatusBadRequest, handlers.ErrorResponse{
					Error: handlers.ErrorDetail{
						Message: "Invalid request: image is required",
						Type:    "invalid_request_error",
					},
				},
			)
			return
		}
		aspectRatio, resolution, quality, n := xaiImagesEditOptionsFromJSON(rawJSON)
		xaiReq := buildXAIImagesEditRequest(
			imageModel, prompt, xaiImages, responseFormat, aspectRatio, resolution, quality, n,
		)
		requestedFormat := strings.TrimSpace(gjson.GetBytes(rawJSON, "response_format").String())
		h.handleXAIImages(c, xaiReq, imageModel, requestedFormat, "image_edit", stream)
		return
	}

	var refs []gjson.Result
	if image := gjson.GetBytes(rawJSON, "image"); image.Exists() && image.Type != gjson.Null {
		refs = append(refs, image)
	}
	if images := gjson.GetBytes(rawJSON, "images"); images.IsArray() {
		refs = append(refs, images.Array()...)
	}
	images := make([]string, 0, len(refs))
	for _, ref := range refs {
		url := geminiImageReference(ref)
		if url == "" {
			break
		}
		images = append(images, url)
	}
	if len(images) == 0 || len(images) != len(refs) {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Invalid request: each image requires an image URL or data URL (file_id is not supported)",
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}
	var maskURL string
	if mask := gjson.GetBytes(rawJSON, "mask"); mask.Exists() && mask.Type != gjson.Null {
		maskURL = geminiImageReference(mask)
		if maskURL == "" {
			c.JSON(
				http.StatusBadRequest, handlers.ErrorResponse{
					Error: handlers.ErrorDetail{
						Message: "Invalid request: mask.image_url must be an image URL or data URL " +
							"(file_id is not supported)",
						Type: "invalid_request_error",
					},
				},
			)
			return
		}
	}
	h.handleGeminiImages(c, rawJSON, imageModel, prompt, images, maskURL, responseFormat, stream)
}

func geminiImageReference(ref gjson.Result) string {
	if ref.IsObject() {
		if ref.Get("file_id").Exists() {
			return ""
		}
		if imageURL := ref.Get("image_url"); imageURL.Exists() {
			ref = imageURL
		}
		if ref.IsObject() {
			ref = ref.Get("url")
		}
	}
	if ref.Type != gjson.String {
		return ""
	}
	return strings.TrimSpace(ref.Str)
}

func (h *APIHandler) handleGeminiImages(
	c *gin.Context, rawJSON []byte, model, prompt string, images []string, maskURL, responseFormat string, stream bool,
) {
	tool, err := geminiImageToolOptions(c, rawJSON)
	if err != nil {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Invalid request: " + err.Error(), Type: "invalid_request_error",
				},
			},
		)
		return
	}
	tool["type"], tool["model"], tool["action"] = "image_generation", model, "generate"
	prefix := "image_generation"
	if len(images) > 0 {
		tool["action"], prefix = "edit", "image_edit"
	}
	if maskURL != "" {
		tool["input_image_mask"] = map[string]string{"image_url": maskURL}
	}
	content := []map[string]string{{"type": "input_text", "text": prompt}}
	for _, image := range images {
		content = append(content, map[string]string{"type": "input_image", "image_url": image})
	}
	request, err := json.Marshal(
		map[string]any{
			"model": model, "stream": stream, "store": false,
			"input": []map[string]any{{"type": "message", "role": "user", "content": content}},
			"tools": []map[string]any{tool}, "tool_choice": map[string]string{"type": "image_generation"},
		},
	)
	if err != nil {
		h.WriteErrorResponse(c, imageErrorMessage(err, http.StatusInternalServerError))
		return
	}
	if stream {
		h.streamImagesFromResponses(c, request, responseFormat, prefix)
		return
	}
	h.collectImagesFromResponses(c, request, responseFormat)
}

func geminiImageToolOptions(c *gin.Context, rawJSON []byte) (map[string]any, error) {
	fields := gjson.ParseBytes(rawJSON).Map()
	tool := make(map[string]any)
	for _, name := range []string{
		"size", "quality", "background", "output_format", "input_fidelity", "moderation",
		"aspect_ratio", "image_size", "resolution", "task", "output_mime_type",
	} {
		value := fields[name].Str
		if rawJSON == nil {
			value = c.PostForm(name)
		}
		if value = strings.TrimSpace(value); value != "" {
			tool[name] = value
		}
	}
	for _, name := range []string{"output_compression", "partial_images", "width", "height", "n"} {
		if rawJSON == nil {
			if value := parseIntField(c.PostForm(name), 0); value > 0 {
				tool[name] = value
			}
		} else if value := fields[name]; value.Type == gjson.Number {
			tool[name] = value.Int()
		}
	}
	for _, name := range []string{"image_config", "imageConfig", "image_output_options", "imageOutputOptions"} {
		value := fields[name]
		if rawJSON == nil {
			text, present := c.GetPostForm(name)
			if !present {
				continue
			}
			if !json.Valid([]byte(text)) {
				return nil, fmt.Errorf("%s must be a valid JSON object", name)
			}
			value = gjson.Parse(text)
		} else if !value.Exists() || value.Type == gjson.Null {
			continue
		}
		if !value.IsObject() {
			return nil, fmt.Errorf("%s must be a valid JSON object", name)
		}
		tool[name] = json.RawMessage(value.Raw)
	}
	return tool, nil
}

func (h *APIHandler) collectImagesFromResponses(c *gin.Context, responsesReq []byte, responseFormat string) {
	c.Header("Content-Type", "application/json")

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, c.Request.Context())
	cliCtx = handlers.WithDisallowFreeAuth(cliCtx)
	cliCtx, deferredUsage := withDeferredImageUsage(cliCtx)
	var finalErr error
	defer func() { deferredUsage.Complete(cliCtx, finalErr) }()
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)

	mainModel := strings.TrimSpace(gjson.GetBytes(responsesReq, "model").String())
	if mainModel == "" {
		mainModel = defaultImagesMainModel
	}
	var out []byte
	var upstreamHeaders http.Header
	var terminalAcknowledge func(error)
	var errMsg *handlers.ErrorMessage
	if gjson.GetBytes(responsesReq, "stream").Type == gjson.False {
		var payload []byte
		payload, upstreamHeaders, errMsg = h.ExecuteImageWithAuthManager(
			cliCtx, "openai-response", mainModel, responsesReq, "",
		)
		if errMsg == nil {
			results, created, usage, meta, err := extractImagesFromResponsesCompleted(payload)
			if err == nil {
				out, err = h.buildImagesAPIResponse(cliCtx, c, results, created, usage, meta, responseFormat)
			}
			if err != nil {
				errMsg = imageErrorMessage(err, http.StatusBadGateway)
			}
		}
	} else {
		data, headers, errs := h.ExecuteImageStreamChunksWithAuthManager(
			cliCtx, "openai-response", mainModel, responsesReq, "",
		)
		upstreamHeaders = headers
		out, terminalAcknowledge, errMsg = h.collectImagesFromResponsesChunks(cliCtx, c, data, errs, responseFormat)
	}
	stopKeepAlive()
	flusher, _ := c.Writer.(http.Flusher)
	if errMsg != nil {
		finalErr = imageHandlerError(errMsg)
		if errWrite := h.WriteAcknowledgedStreamError(
			c, flusher, sanitizeOpenAIUpstreamError(errMsg),
		); errWrite != nil {
			finalErr = errors.Join(finalErr, errWrite)
		}
		cliCancel(finalErr)
		return
	}

	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	errDelivery := deliverCollectedImagesResponse(c.Writer, flusher, out, terminalAcknowledge)
	if errDelivery != nil {
		finalErr = errDelivery
		cliCancel(finalErr)
		return
	}
	cliCancel(nil)
}

type imagesFromResponsesCollector struct {
	handler        *APIHandler
	ctx            context.Context
	ginContext     *gin.Context
	responseFormat string
	accumulator    *sseFrameAccumulator
	fallback       []util.ResponsesImageResult
	fallbackMeta   util.ResponsesImageResult
	completedOut   []byte
}

func newImagesFromResponsesCollector(
	handler *APIHandler,
	ctx context.Context,
	c *gin.Context,
	responseFormat string,
) *imagesFromResponsesCollector {
	return &imagesFromResponsesCollector{
		handler:        handler,
		ctx:            ctx,
		ginContext:     c,
		responseFormat: responseFormat,
		accumulator:    newBoundedSSEFrameAccumulator(maxImagesEditMultipartBodyBytes),
	}
}

func (collector *imagesFromResponsesCollector) addChunk(chunk []byte) *handlers.ErrorMessage {
	if errMsg := collector.processFrames(collector.accumulator.AddChunk(chunk)); errMsg != nil {
		return errMsg
	}
	if err := collector.accumulator.Err(); err != nil {
		return imageErrorMessage(err, http.StatusBadGateway)
	}
	return nil
}

func (collector *imagesFromResponsesCollector) finalize() ([]byte, *handlers.ErrorMessage) {
	if errMsg := collector.processFrames(collector.accumulator.Flush()); errMsg != nil {
		return nil, errMsg
	}
	if err := collector.accumulator.Err(); err != nil {
		return nil, imageErrorMessage(err, http.StatusBadGateway)
	}
	if collector.completedOut == nil {
		return nil, imageErrorMessage(
			fmt.Errorf("stream disconnected before completion"),
			http.StatusBadGateway,
		)
	}
	return collector.completedOut, nil
}

func (collector *imagesFromResponsesCollector) processFrames(frames [][]byte) *handlers.ErrorMessage {
	for _, frame := range frames {
		out, done, errMsg := collector.processFrame(frame)
		if errMsg != nil {
			return errMsg
		}
		if !done {
			continue
		}
		if collector.completedOut != nil {
			return imageErrorMessage(
				fmt.Errorf("upstream returned multiple completion events"),
				http.StatusBadGateway,
			)
		}
		collector.completedOut = out
	}
	return nil
}

func (collector *imagesFromResponsesCollector) processFrame(frame []byte) (
	[]byte,
	bool,
	*handlers.ErrorMessage,
) {
	if info := inspectImageSSEFrame(frame); info.err != nil {
		return nil, false, imageErrorMessage(info.err, http.StatusBadGateway)
	}
	payload, hasData, _ := responsesSSEDataPayload(frame)
	if !hasData || bytes.Equal(payload, []byte("[DONE]")) {
		return nil, false, nil
	}

	eventType := gjson.GetBytes(payload, "type").String()
	if eventType == "response.image_generation_call.partial_image" {
		res := strings.TrimSpace(gjson.GetBytes(payload, "partial_image_b64").String())
		if res != "" {
			entry := util.ResponsesImageResult{
				Result:       res,
				OutputFormat: strings.TrimSpace(gjson.GetBytes(payload, "output_format").String()),
				Size:         strings.TrimSpace(gjson.GetBytes(payload, "size").String()),
				Background:   strings.TrimSpace(gjson.GetBytes(payload, "background").String()),
				Quality:      strings.TrimSpace(gjson.GetBytes(payload, "quality").String()),
			}
			collector.fallback = []util.ResponsesImageResult{entry}
			collector.fallbackMeta = entry
		}
		return nil, false, nil
	}
	if eventType != "response.completed" && eventType != "response.done" && eventType != "response.incomplete" {
		return nil, false, nil
	}

	results, createdAt, usageRaw, firstMeta, err := extractImagesFromResponsesCompleted(payload)
	if err != nil {
		return nil, false, imageErrorMessage(err, http.StatusBadGateway)
	}
	if len(results) == 0 && len(collector.fallback) > 0 {
		results = collector.fallback
		firstMeta = collector.fallbackMeta
	}
	out, err := collector.handler.buildImagesAPIResponse(
		collector.ctx,
		collector.ginContext,
		results,
		createdAt,
		usageRaw,
		firstMeta,
		collector.responseFormat,
	)
	if err != nil {
		return nil, false, imageErrorMessage(err, http.StatusBadGateway)
	}
	return out, true, nil
}

func bindImagesFromResponsesProcessingError(
	errMsg *handlers.ErrorMessage,
	acknowledge func(error),
) *handlers.ErrorMessage {
	if errMsg == nil || acknowledge == nil {
		return errMsg
	}
	processingErr := imageHandlerError(errMsg)
	errMsg.Acknowledge = func(deliveryErr error) {
		acknowledge(errors.Join(processingErr, deliveryErr))
	}
	return errMsg
}

func deliverCollectedImagesResponse(
	writer http.ResponseWriter,
	flusher http.Flusher,
	out []byte,
	acknowledge func(error),
) error {
	errDelivery := handlers.DeliverStreamResponse(
		writer, flusher, func() error {
			return handlers.WriteStreamBytes(writer, out)
		},
	)
	if acknowledge != nil {
		acknowledge(errDelivery)
	}
	return errDelivery
}

func (h *APIHandler) collectImagesFromResponsesChunks(
	ctx context.Context,
	c *gin.Context,
	data <-chan coreexecutor.StreamChunk,
	errs <-chan *handlers.ErrorMessage,
	responseFormat string,
) ([]byte, func(error), *handlers.ErrorMessage) {
	collector := newImagesFromResponsesCollector(h, ctx, c, responseFormat)
	for data != nil || errs != nil {
		select {
		case <-ctx.Done():
			return nil, nil, imageErrorMessage(ctx.Err(), http.StatusRequestTimeout)
		case errMsg, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if errMsg != nil {
				return nil, nil, errMsg
			}
		case chunk, ok := <-data:
			if !ok {
				data = nil
				continue
			}
			if chunk.Err != nil {
				errMsg := imageErrorMessage(chunk.Err, http.StatusBadGateway)
				errMsg.Acknowledge = chunk.Acknowledge
				return nil, nil, errMsg
			}
			if chunk.Terminal {
				out, errMsg := collector.finalize()
				if errMsg != nil {
					return nil, nil, bindImagesFromResponsesProcessingError(errMsg, chunk.Acknowledge)
				}
				return out, chunk.Acknowledge, nil
			}
			if len(chunk.Payload) == 0 {
				if chunk.Acknowledge != nil {
					chunk.Acknowledge(nil)
				}
				continue
			}
			if errMsg := collector.addChunk(chunk.Payload); errMsg != nil {
				return nil, nil, bindImagesFromResponsesProcessingError(errMsg, chunk.Acknowledge)
			}
			if chunk.Acknowledge != nil {
				chunk.Acknowledge(nil)
			}
		}
	}

	if _, errMsg := collector.finalize(); errMsg != nil {
		return nil, nil, errMsg
	}
	return nil, nil, imageErrorMessage(
		fmt.Errorf("stream disconnected before transport completion"), http.StatusBadGateway,
	)
}

func (h *APIHandler) collectImagesFromResponsesStream(
	ctx context.Context,
	c *gin.Context,
	data <-chan []byte,
	errs <-chan *handlers.ErrorMessage,
	responseFormat string,
) (out []byte, errMsg *handlers.ErrorMessage) {
	defer func() { errMsg = sanitizeOpenAIUpstreamError(errMsg) }()
	collector := newImagesFromResponsesCollector(h, ctx, c, responseFormat)
	for data != nil || errs != nil {
		select {
		case <-ctx.Done():
			return nil, imageErrorMessage(ctx.Err(), http.StatusRequestTimeout)
		case errMsg, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if errMsg != nil {
				return nil, errMsg
			}
		case chunk, ok := <-data:
			if !ok {
				data = nil
				continue
			}
			if errMsg := collector.addChunk(chunk); errMsg != nil {
				return nil, errMsg
			}
		}
	}
	return collector.finalize()
}

func extractImagesFromResponsesCompleted(payload []byte) (
	results []util.ResponsesImageResult,
	createdAt int64,
	usageRaw []byte,
	firstMeta util.ResponsesImageResult,
	err error,
) {
	response := gjson.ParseBytes(payload)
	switch response.Get("type").String() {
	case "response.completed", "response.done", "response.incomplete":
		response = response.Get("response")
	case "":
	case "error", "response.failed":
		return nil, 0, nil, firstMeta, imageSSEEventError(payload)
	default:
		return nil, 0, nil, firstMeta, fmt.Errorf("unexpected event type")
	}
	if !response.IsObject() || !json.Valid(payload) {
		return nil, 0, nil, firstMeta, fmt.Errorf("upstream returned invalid response JSON")
	}
	if failure := response.Get("error"); response.Get("status").String() == "failed" ||
		failure.IsObject() || failure.Type == gjson.String && failure.Str != "" {
		return nil, 0, nil, firstMeta, imageSSEEventError(payload)
	}
	createdAt = response.Get("created_at").Int()
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
	}

	output := response.Get("output")
	if output.IsArray() {
		for _, item := range output.Array() {
			entry, ok := util.ParseResponsesImageResult(item)
			if !ok {
				continue
			}
			if len(results) == 0 {
				firstMeta = entry
			}
			results = append(results, entry)
		}
	}

	if usage := response.Get("tool_usage.image_gen"); usage.IsObject() {
		usageRaw = []byte(usage.Raw)
	} else if usage := response.Get("usage"); usage.IsObject() {
		usageRaw = []byte(usage.Raw)
	}

	return results, createdAt, usageRaw, firstMeta, nil
}

func setImageOutputFormat(item []byte, format string) []byte {
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		format = "png"
	}
	item, _ = sjson.SetBytes(item, "output_format", format)
	item, _ = sjson.SetBytes(item, "mime_type", mimeTypeFromOutputFormat(format))
	return item
}

func (h *APIHandler) buildImagesAPIResponse(
	ctx context.Context,
	c *gin.Context,
	results []util.ResponsesImageResult,
	createdAt int64,
	usageRaw []byte,
	firstMeta util.ResponsesImageResult,
	responseFormat string,
) ([]byte, error) {
	if len(results) == 0 {
		return nil, fmt.Errorf("upstream did not return image output")
	}
	mixedFormats := false
	for _, img := range results[1:] {
		if mimeTypeFromOutputFormat(img.OutputFormat) != mimeTypeFromOutputFormat(firstMeta.OutputFormat) {
			mixedFormats = true
			firstMeta.OutputFormat = ""
			break
		}
	}
	out := []byte(`{"created":0,"data":[]}`)
	out, _ = sjson.SetBytes(out, "created", createdAt)
	responseFormat = normalizeImagesResponseFormat(responseFormat)

	for _, img := range results {
		artifact, errMaterialize := h.materializeImageData(ctx, c, img.Result, img.OutputFormat)
		if errMaterialize != nil {
			return nil, errMaterialize
		}
		item := []byte(`{}`)
		if mixedFormats {
			item = setImageOutputFormat(item, img.OutputFormat)
		}
		if responseFormat == "url" {
			item, _ = sjson.SetBytes(item, "url", artifact.contentURL)
		} else {
			item, _ = sjson.SetBytes(item, "b64_json", img.Result)
			item, _ = sjson.SetBytes(item, "content_url", artifact.contentURL)
		}
		item = setImageArtifactFields(item, artifact)
		if img.RevisedPrompt != "" {
			item, _ = sjson.SetBytes(item, "revised_prompt", img.RevisedPrompt)
		}
		out, _ = sjson.SetRawBytes(out, "data.-1", item)
	}

	return util.AppendResponsesImageMetadata(out, firstMeta, usageRaw), nil
}

func (h *APIHandler) streamImagesFromResponses(
	c *gin.Context,
	responsesReq []byte,
	responseFormat string,
	streamPrefix string,
) {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(
			http.StatusInternalServerError, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Streaming not supported",
					Type:    "server_error",
				},
			},
		)
		return
	}

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, c.Request.Context())
	cliCtx, cancelWait := context.WithCancelCause(cliCtx)
	defer cancelWait(nil)
	cliCtx = handlers.WithDisallowFreeAuth(cliCtx)
	cliCtx, deferredUsage := withDeferredImageUsage(cliCtx)
	var finalErr error
	defer func() { deferredUsage.Complete(cliCtx, finalErr) }()
	stopKeepAlive := h.startStreamWaitKeepAlive(c, cliCtx, flusher, cancelWait)
	defer func() { _ = stopKeepAlive() }()
	mainModel := strings.TrimSpace(gjson.GetBytes(responsesReq, "model").String())
	if mainModel == "" {
		mainModel = defaultImagesMainModel
	}
	dataChan, upstreamHeaders, errChan := h.ExecuteImageStreamChunksWithAuthManager(
		cliCtx, "openai-response", mainModel, responsesReq, "",
	)
	chunk, errInitial := h.waitForImagesStream(cliCtx, c, flusher, dataChan, errChan, stopKeepAlive)
	if errInitial != nil {
		finalErr = errInitial
		cliCancel(finalErr)
		return
	}

	handlers.SetSSEHeaders(c)
	c.Header("Access-Control-Allow-Origin", "*")
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	writeEvent := func(eventName string, dataJSON []byte) error {
		if strings.TrimSpace(eventName) != "" {
			if errWrite := handlers.WriteStreamBytes(
				c.Writer, []byte("event: "), []byte(eventName), []byte("\n"),
			); errWrite != nil {
				return errWrite
			}
		}
		return handlers.WriteStreamBytes(c.Writer, []byte("data: "), dataJSON, []byte("\n\n"))
	}

	finalErr = h.forwardImagesStreamChunks(
		cliCtx, c, dataChan, errChan, responseFormat, streamPrefix, writeEvent, chunk,
	)
	cliCancel(finalErr)
}

type imageStreamEvent struct {
	name string
	data []byte
}

func (h *APIHandler) forwardImagesStream(
	ctx context.Context,
	c *gin.Context,
	data <-chan []byte,
	errs <-chan *handlers.ErrorMessage,
	firstChunk []byte,
	responseFormat string,
	streamPrefix string,
	writeEvent func(string, []byte),
) error {
	chunks := imageStreamChunks(ctx, data)
	err := h.forwardImagesStreamChunksWithMode(
		ctx,
		c,
		chunks,
		errs,
		responseFormat,
		streamPrefix,
		true,
		func(name string, payload []byte) error {
			if name == "error" {
				return handlers.WriteStreamBytes(
					c.Writer,
					[]byte("event: error\ndata: "),
					payload,
					[]byte("\n\n"),
				)
			}
			writeEvent(name, payload)
			return nil
		},
		coreexecutor.StreamChunk{Payload: firstChunk},
	)
	if err != nil {
		return imageHandlerError(sanitizeOpenAIUpstreamError(imageErrorMessage(err, http.StatusBadGateway)))
	}
	return nil
}

func (h *APIHandler) forwardImagesStreamChunks(
	ctx context.Context,
	c *gin.Context,
	data <-chan coreexecutor.StreamChunk,
	errs <-chan *handlers.ErrorMessage,
	responseFormat string,
	streamPrefix string,
	writeEvent func(string, []byte) error,
	initial ...coreexecutor.StreamChunk,
) error {
	return h.forwardImagesStreamChunksWithMode(
		ctx, c, data, errs, responseFormat, streamPrefix, false, writeEvent, initial...,
	)
}

func (h *APIHandler) forwardImagesStreamChunksWithMode(
	ctx context.Context,
	c *gin.Context,
	data <-chan coreexecutor.StreamChunk,
	errs <-chan *handlers.ErrorMessage,
	responseFormat string,
	streamPrefix string,
	deferCompleted bool,
	writeEvent func(string, []byte) error,
	initial ...coreexecutor.StreamChunk,
) error {
	flusher, _ := c.Writer.(http.Flusher)
	acc := newBoundedSSEFrameAccumulator(maxImagesEditMultipartBodyBytes)

	responseFormat = strings.ToLower(strings.TrimSpace(responseFormat))
	if responseFormat == "" {
		responseFormat = "b64_json"
	}
	emittedPartial := false
	sawPayload := false
	completed := false
	pendingBytes := 0
	var pendingEvents []imageStreamEvent
	var resultErr error

	emitError := func(errMsg *handlers.ErrorMessage) error {
		if errMsg == nil {
			return nil
		}
		body := imageStreamErrorPayload(errMsg)
		return writeEvent("error", body)
	}
	writeProcessingError := func(err error, flush bool) error {
		errMsg := imageErrorMessage(err, http.StatusBadGateway)
		if !completed || deferCompleted {
			if errWrite := emitError(errMsg); errWrite != nil {
				return errWrite
			}
		}
		if flush {
			if errFlush := handlers.FlushStreamResponse(c.Writer, flusher); errFlush != nil {
				return errFlush
			}
		}
		return imageHandlerError(errMsg)
	}
	appendPendingEvent := func(name string, eventData []byte) error {
		additional := len(name) + len(eventData)
		if pendingBytes > maxImagesEditMultipartBodyBytes-additional {
			return fmt.Errorf("image stream completion events exceed %d bytes", maxImagesEditMultipartBodyBytes)
		}
		pendingEvents = append(pendingEvents, imageStreamEvent{name: name, data: eventData})
		pendingBytes += additional
		return nil
	}

	processFrame := func(frame []byte) error {
		info := inspectImageSSEFrame(frame)
		if completed {
			if info.sawPayload || info.terminal || info.err != nil {
				return fmt.Errorf("image stream event received after completion")
			}
			return nil
		}
		if info.err != nil {
			return info.err
		}
		sawPayload = sawPayload || info.sawPayload
		payload, hasData, _ := responsesSSEDataPayload(frame)
		if !hasData || bytes.Equal(payload, []byte("[DONE]")) {
			return nil
		}

		switch gjson.GetBytes(payload, "type").String() {
		case "response.image_generation_call.partial_image":
			b64 := strings.TrimSpace(gjson.GetBytes(payload, "partial_image_b64").String())
			if b64 == "" {
				return nil
			}
			index := gjson.GetBytes(payload, "partial_image_index").Int()
			eventName := streamPrefix + ".partial_image"
			evtData := []byte(`{"type":"","partial_image_index":0}`)
			evtData, _ = sjson.SetBytes(evtData, "type", eventName)
			evtData, _ = sjson.SetBytes(evtData, "partial_image_index", index)
			evtData, _ = sjson.SetBytes(evtData, "b64_json", b64)
			if errWrite := writeEvent(eventName, evtData); errWrite != nil {
				return errWrite
			}
			emittedPartial = true
		case "response.completed", "response.done", "response.incomplete":
			results, _, usageRaw, _, err := extractImagesFromResponsesCompleted(payload)
			if err != nil {
				return err
			}
			if len(results) == 0 {
				if emittedPartial {
					completed = true
					return nil
				}
				return fmt.Errorf("upstream did not return image output")
			}
			eventName := streamPrefix + ".completed"
			for _, img := range results {
				artifact, errMaterialize := h.materializeImageData(ctx, c, img.Result, img.OutputFormat)
				if errMaterialize != nil {
					return errMaterialize
				}
				evtData := imageStreamCompletionPayload(eventName, responseFormat, img.Result, artifact, usageRaw)
				if img.OutputFormat != "" {
					evtData = setImageOutputFormat(evtData, img.OutputFormat)
				}
				if deferCompleted {
					if errAppend := appendPendingEvent(eventName, evtData); errAppend != nil {
						return errAppend
					}
					continue
				}
				if errWrite := writeEvent(eventName, evtData); errWrite != nil {
					return errWrite
				}
			}
			completed = true
		}
		return nil
	}
	processFrames := func(frames [][]byte) error {
		for _, frame := range frames {
			if errProcess := processFrame(frame); errProcess != nil {
				return errProcess
			}
		}
		return nil
	}
	writeChunk, flushFrames := imageStreamFrameWriters(acc, processFrames, writeProcessingError)
	writeDone := func() error {
		if err := flushFrames(); err != nil {
			return err
		}
		if err := imageStreamCompletionError(sawPayload, completed); err != nil {
			return writeProcessingError(err, false)
		}
		for _, event := range pendingEvents {
			if errWrite := writeEvent(event.name, event.data); errWrite != nil {
				return errWrite
			}
		}
		return nil
	}

	h.BaseAPIHandler.ForwardStreamChunks(
		c,
		flusher,
		func(err error) { resultErr = err },
		data,
		errs,
		handlers.StreamChunkForwardOptions{
			RequireTerminal:  !deferCompleted,
			ProtocolTerminal: func() bool { return !deferCompleted && completed },
			WriteChunk:       writeChunk,
			WriteTerminalError: func(errMsg *handlers.ErrorMessage) error {
				pendingEvents = nil
				return emitError(errMsg)
			},
			WriteDone: writeDone,
		},
		initial...,
	)
	return resultErr
}
