package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/clienterror"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	videosPath                    = "/v1/videos"
	openAIVideosPath              = "/openai/v1/videos"
	xaiVideosGenerationsAPI       = "/v1/videos/generations"
	xaiVideosEditsAPI             = "/v1/videos/edits"
	xaiVideosExtensionsAPI        = "/v1/videos/extensions"
	defaultOpenAIVideosModel      = "sora-2"
	defaultXAIVideosModel         = "grok-imagine-video"
	xaiVideos15Model              = "grok-imagine-video-1.5"
	xaiVideos15LiteModel          = "grok-imagine-video-1.5-lite"
	xaiVideos15PreviewModel       = "grok-imagine-video-1.5-preview"
	xaiVideosHandlerType          = "openai-video"
	defaultVideosSeconds          = "4"
	defaultVideosSize             = "720x1280"
	defaultVideosResolution       = "720p"
	maxXAIVideoReferences         = 7
	maxVideoContentErrorBodyBytes = 64 * 1024
	maxVideoAuthBindingEntries    = 4096
)

const (
	defaultVideoAuthBindingTTL     = 3 * time.Hour
	defaultVideoContentHTTPTimeout = 5 * time.Minute
)

type xaiVideoCreateMetadata struct {
	Model        string
	RoutingModel string
	Prompt       string
	Seconds      string
	Size         string
	CreatedAt    int64
}

type videoAuthBinding struct {
	authID    string
	model     string
	expiresAt time.Time
	lastUsed  time.Time
}

type videoAuthBindingStore struct {
	mu      sync.RWMutex
	entries map[string]videoAuthBinding
}

func newVideoAuthBindingStore() *videoAuthBindingStore {
	return &videoAuthBindingStore{
		entries: make(map[string]videoAuthBinding),
	}
}

func (s *videoAuthBindingStore) setWithModel(videoID string, authID string, model string, ttl time.Duration) {
	if s == nil {
		return
	}
	videoID = strings.TrimSpace(videoID)
	authID = strings.TrimSpace(authID)
	if videoID == "" || authID == "" {
		return
	}
	if ttl <= 0 {
		ttl = defaultVideoAuthBindingTTL
	}
	now := time.Now()
	s.mu.Lock()
	s.cleanupExpiredLocked(now)
	s.entries[videoID] = videoAuthBinding{
		authID:    authID,
		model:     strings.TrimSpace(model),
		expiresAt: now.Add(ttl),
		lastUsed:  now,
	}
	s.evictOverflowLocked()
	s.mu.Unlock()
}

func (s *videoAuthBindingStore) get(videoID string) (string, bool) {
	binding, ok := s.getBinding(videoID)
	if !ok {
		return "", false
	}
	return binding.authID, true
}

func (s *videoAuthBindingStore) getBinding(videoID string) (videoAuthBinding, bool) {
	if s == nil {
		return videoAuthBinding{}, false
	}
	videoID = strings.TrimSpace(videoID)
	if videoID == "" {
		return videoAuthBinding{}, false
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[videoID]
	if !ok {
		return videoAuthBinding{}, false
	}
	if now.After(entry.expiresAt) {
		delete(s.entries, videoID)
		return videoAuthBinding{}, false
	}
	entry.lastUsed = now
	s.entries[videoID] = entry
	return entry, true
}

func (s *videoAuthBindingStore) cleanupExpiredLocked(now time.Time) {
	for videoID, entry := range s.entries {
		if now.After(entry.expiresAt) {
			delete(s.entries, videoID)
		}
	}
}

func (s *videoAuthBindingStore) evictOverflowLocked() {
	for len(s.entries) > maxVideoAuthBindingEntries {
		oldestID := ""
		var oldest videoAuthBinding
		for videoID, entry := range s.entries {
			if oldestID == "" || entry.lastUsed.Before(oldest.lastUsed) ||
				(entry.lastUsed.Equal(oldest.lastUsed) && entry.expiresAt.Before(oldest.expiresAt)) {
				oldestID = videoID
				oldest = entry
			}
		}
		if oldestID == "" {
			return
		}
		delete(s.entries, oldestID)
	}
}

func videosModelBase(model string) string {
	_, baseModel := imagesModelParts(model)
	return strings.ToLower(strings.TrimSpace(baseModel))
}

func isXAIVideosModel(model string) bool {
	prefix, baseModel := imagesModelParts(model)
	baseModel = strings.ToLower(strings.TrimSpace(baseModel))
	if baseModel != defaultXAIVideosModel && baseModel != xaiVideos15Model &&
		baseModel != xaiVideos15PreviewModel && baseModel != xaiVideos15LiteModel {
		return false
	}

	prefix = strings.ToLower(strings.TrimSpace(prefix))
	return prefix == "" || prefix == "xai" || prefix == "x-ai" || prefix == "grok"
}

func isSoraVideosModel(model string) bool {
	_, baseModel := imagesModelParts(model)
	baseModel = strings.ToLower(strings.TrimSpace(baseModel))
	return baseModel == defaultOpenAIVideosModel || strings.HasPrefix(baseModel, defaultOpenAIVideosModel+"-")
}

func isSupportedVideosModel(model string) bool {
	return isXAIVideosModel(model) || isSoraVideosModel(model)
}

func rejectUnsupportedVideosModel(c *gin.Context, model string) bool {
	if isSupportedVideosModel(model) {
		return false
	}

	path := strings.TrimSpace(c.Request.URL.Path)
	if path == "" {
		path = openAIVideosPath
	}
	writeVideosFailedError(
		c,
		http.StatusBadRequest,
		model,
		"invalid_request_error",
		fmt.Sprintf("Model %s is not supported on %s. Use %s.", model, path, defaultOpenAIVideosModel),
	)
	return true
}

func rejectUnsupportedNativeVideosModel(c *gin.Context, model string) bool {
	if isXAIVideosModel(model) {
		return false
	}

	c.JSON(
		http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf(
					"Model %s is not supported on %s, %s, or %s. Use %s.", model, xaiVideosGenerationsAPI,
					xaiVideosEditsAPI, xaiVideosExtensionsAPI, defaultXAIVideosModel,
				),
				Type: "invalid_request_error",
			},
		},
	)
	return true
}

func canonicalXAIVideosModel(model string) string {
	if isSoraVideosModel(model) {
		return defaultXAIVideosModel
	}
	switch videosModelBase(model) {
	case defaultXAIVideosModel:
		return defaultXAIVideosModel
	case xaiVideos15Model, xaiVideos15PreviewModel:
		return xaiVideos15Model
	case xaiVideos15LiteModel:
		return xaiVideos15LiteModel
	}
	return defaultXAIVideosModel
}

func routingXAIVideosModel(model string) string {
	if isSoraVideosModel(model) {
		return defaultXAIVideosModel
	}
	switch videosModelBase(model) {
	case defaultXAIVideosModel:
		return defaultXAIVideosModel
	case xaiVideos15Model:
		return xaiVideos15Model
	case xaiVideos15LiteModel:
		return xaiVideos15LiteModel
	case xaiVideos15PreviewModel:
		return xaiVideos15PreviewModel
	}
	return defaultXAIVideosModel
}

func responseVideosModel(model string) string {
	return canonicalXAIVideosModel(model)
}

func readVideosCreateRequest(c *gin.Context) ([]byte, error) {
	contentType := strings.ToLower(strings.TrimSpace(c.ContentType()))
	switch contentType {
	case "multipart/form-data", "application/x-www-form-urlencoded":
		return videosCreateRequestFromForm(c)
	default:
		rawJSON, err := handlers.ReadRequestBody(c)
		if err != nil {
			return nil, err
		}
		if !json.Valid(rawJSON) {
			return nil, fmt.Errorf("body must be valid JSON")
		}
		return rawJSON, nil
	}
}

func readXAIVideosNativeRequest(c *gin.Context, mutation bool) ([]byte, string, error) {
	rawJSON, err := handlers.ReadRequestBody(c)
	if err != nil {
		return nil, "", err
	}
	if mutation {
		return runtimeexecutor.NormalizeXAIVideoMutation(rawJSON)
	}
	if !json.Valid(rawJSON) {
		return nil, "", fmt.Errorf("body must be valid JSON")
	}
	videoID := videoIDFromPayload(rawJSON)
	if videoID == "" {
		videoID = strings.TrimSpace(gjson.GetBytes(rawJSON, "video_id").String())
	}
	return rawJSON, videoID, nil
}

func videosCreateRequestFromForm(c *gin.Context) ([]byte, error) {
	var err error
	if strings.EqualFold(strings.TrimSpace(c.ContentType()), "multipart/form-data") {
		_, err = c.MultipartForm()
	} else {
		err = c.Request.ParseForm()
	}
	if err != nil {
		return nil, fmt.Errorf("parse video form: %w", err)
	}

	rawJSON := []byte(`{}`)
	for _, field := range []string{"model", "prompt", "seconds", "size", "aspect_ratio", "resolution"} {
		if value := strings.TrimSpace(c.PostForm(field)); value != "" {
			rawJSON, _ = sjson.SetBytes(rawJSON, field, value)
		}
	}
	if value := strings.TrimSpace(
		firstPostForm(
			c, "input_reference[image_url]", "input_reference.image_url", "image_url",
		),
	); value != "" {
		rawJSON, _ = sjson.SetBytes(rawJSON, "input_reference.image_url", value)
	}
	if value := strings.TrimSpace(
		firstPostForm(
			c, "input_reference[file_id]", "input_reference.file_id", "file_id",
		),
	); value != "" {
		rawJSON, _ = sjson.SetBytes(rawJSON, "input_reference.file_id", value)
	}
	var references []string
	for _, key := range []string{"reference_image_urls", "reference_image_urls[]"} {
		for _, field := range c.PostFormArray(key) {
			references = append(references, videoFormReferenceURLs(field)...)
		}
	}
	if len(references) > 0 {
		return sjson.SetBytes(rawJSON, "reference_image_urls", references)
	}
	return rawJSON, nil
}

func videoFormReferenceURLs(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	var urls []string
	if strings.HasPrefix(value, "[") && gjson.Valid(value) {
		gjson.Parse(value).ForEach(
			func(_, entry gjson.Result) bool {
				if entry.IsObject() {
					direct := entry.Get("url")
					if direct.Type == gjson.String && strings.TrimSpace(direct.String()) != "" {
						entry = direct
					} else {
						entry = entry.Get("image_url.url")
					}
				}
				if entry.Type == gjson.String {
					if ref := strings.TrimSpace(entry.String()); ref != "" {
						urls = append(urls, ref)
					}
				}
				return true
			},
		)
		return urls
	}

	parts := strings.Split(value, ",")
	for i := 0; i < len(parts); {
		start := i
		first := strings.TrimSpace(parts[i])
		i++
		if first == "" {
			continue
		}
		if videoReferenceURLStart(first) {
			// In a data URL the first comma separates the metadata from the payload.
			if len(first) >= 5 && strings.EqualFold(first[:5], "data:") && i < len(parts) {
				i++
			}
			end := i
			for ; i < len(parts) && !videoReferenceURLStart(parts[i]); i++ {
				if strings.TrimSpace(parts[i]) != "" {
					end = i + 1
				}
			}
			first = strings.TrimSpace(strings.Join(parts[start:end], ","))
		}
		urls = append(urls, first)
	}
	return urls
}

func videoReferenceURLStart(value string) bool {
	value = strings.TrimSpace(value)
	for _, prefix := range []string{"https://", "http://", "data:"} {
		if len(value) >= len(prefix) && strings.EqualFold(value[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

func firstPostForm(c *gin.Context, keys ...string) string {
	for _, key := range keys {
		if value := c.PostForm(key); strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (h *APIHandler) videoAuthBindingTTL() time.Duration {
	if h != nil && h.BaseAPIHandler != nil && h.ConfigSnapshot() != nil {
		raw := strings.TrimSpace(h.ConfigSnapshot().VideoResultAuthCacheTTL)
		if raw != "" {
			if ttl, err := time.ParseDuration(raw); err == nil && ttl > 0 {
				return ttl
			}
		}
	}
	return defaultVideoAuthBindingTTL
}

func videoIDFromPayload(payload []byte) string {
	videoID := strings.TrimSpace(gjson.GetBytes(payload, "request_id").String())
	if videoID == "" {
		videoID = strings.TrimSpace(gjson.GetBytes(payload, "id").String())
	}
	return videoID
}

func (h *APIHandler) bindVideoAuthIDAndModelFromPayload(
	ctx context.Context,
	payload []byte,
	authID, model string,
) error {
	return h.bindVideoAuthID(ctx, videoIDFromPayload(payload), authID, model)
}

func (h *APIHandler) bindVideoAuthID(ctx context.Context, videoID, authID, model string) error {
	store := h.VideoTaskStoreSnapshot()
	identity := coreusage.APIKeyIdentityFromContext(ctx)
	if store == nil || identity == "" || videoID == "" || authID == "" {
		return fmt.Errorf("video ownership cannot be recorded")
	}
	task := handlers.VideoTask{
		ID: videoID, Provider: "xai", OwnerIdentity: identity, AuthID: authID, Model: routingXAIVideosModel(model),
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := store.SaveVideoTask(persistCtx, task); err != nil {
		return err
	}
	h.videoAuthBindings.setWithModel(identity+"\x00"+videoID, task.AuthID, task.Model, h.videoAuthBindingTTL())
	return nil
}

func (h *APIHandler) videoTaskStorage(c *gin.Context) (handlers.VideoTaskStore, string, bool) {
	identity := coreusage.APIKeyIdentityFromContext(c.Request.Context())
	if identity == "" {
		h.WriteErrorResponse(
			c, &handlers.ErrorMessage{
				StatusCode: http.StatusUnauthorized, Error: fmt.Errorf("video authentication is required"),
			},
		)
		return nil, "", false
	}
	store := h.VideoTaskStoreSnapshot()
	if store == nil {
		writeVideoTaskStorageError(h, c, fmt.Errorf("video ownership storage is unavailable"))
		return nil, "", false
	}
	if err := store.CheckVideoTaskStorage(c.Request.Context()); err != nil {
		writeVideoTaskStorageError(h, c, err)
		return nil, "", false
	}
	return store, identity, true
}

func writeVideoTaskStorageError(h *APIHandler, c *gin.Context, err error) {
	log.WithError(err).Error("video ownership operation failed")
	h.WriteErrorResponse(
		c, &handlers.ErrorMessage{
			StatusCode: http.StatusServiceUnavailable, Error: fmt.Errorf("video ownership service unavailable"),
		},
	)
}

func (h *APIHandler) loadVideoTask(c *gin.Context, videoID string) (handlers.VideoTask, bool) {
	store, identity, ok := h.videoTaskStorage(c)
	if !ok {
		return handlers.VideoTask{}, false
	}
	cacheKey := identity + "\x00" + videoID
	if binding, found := h.videoAuthBindings.getBinding(cacheKey); found {
		return handlers.VideoTask{
			ID: videoID, Provider: "xai", OwnerIdentity: identity, AuthID: binding.authID, Model: binding.model,
		}, true
	}
	task, found, err := store.LoadVideoTask(c.Request.Context(), "xai", videoID)
	if err != nil {
		writeVideoTaskStorageError(h, c, err)
		return handlers.VideoTask{}, false
	}
	if !found || task.OwnerIdentity != identity {
		h.WriteErrorResponse(
			c, &handlers.ErrorMessage{StatusCode: http.StatusNotFound, Error: fmt.Errorf("video not found")},
		)
		return handlers.VideoTask{}, false
	}
	h.videoAuthBindings.setWithModel(cacheKey, task.AuthID, task.Model, h.videoAuthBindingTTL())
	return task, true
}

func buildXAIVideosCreateRequest(rawJSON []byte, model string) ([]byte, xaiVideoCreateMetadata, error) {
	prompt := strings.TrimSpace(gjson.GetBytes(rawJSON, "prompt").String())
	if prompt == "" {
		return nil, xaiVideoCreateMetadata{}, fmt.Errorf("prompt is required")
	}

	seconds, duration, err := normalizeXAIVideosSeconds(gjson.GetBytes(rawJSON, "seconds").String())
	if err != nil {
		return nil, xaiVideoCreateMetadata{}, err
	}

	size, aspectRatio, resolution, err := xaiVideosSizeOptions(gjson.GetBytes(rawJSON, "size").String())
	if err != nil {
		return nil, xaiVideoCreateMetadata{}, err
	}
	if value := xaiVideosAspectRatio(gjson.GetBytes(rawJSON, "aspect_ratio").String(), ""); value != "" {
		aspectRatio = value
	}
	if value := xaiVideosResolution(gjson.GetBytes(rawJSON, "resolution").String(), ""); value != "" {
		resolution = value
	}

	imageURL, err := xaiVideosInputImageURL(rawJSON)
	if err != nil {
		return nil, xaiVideoCreateMetadata{}, err
	}
	referenceImages := collectXAIVideoReferenceImages(rawJSON)
	videoModel := canonicalXAIVideosModel(model)
	maxReferences := maxXAIVideoReferences
	if videoModel == xaiVideos15Model {
		maxReferences = 14
	}
	if videoModel == xaiVideos15LiteModel && len(referenceImages) > 0 {
		return nil, xaiVideoCreateMetadata{}, fmt.Errorf("use a single image input for %s", videoModel)
	}
	if len(referenceImages) > maxReferences {
		return nil, xaiVideoCreateMetadata{}, fmt.Errorf(
			"reference_images supports at most %d images on xAI", maxReferences,
		)
	}
	if resolution == "1080p" && videoModel == defaultXAIVideosModel {
		return nil, xaiVideoCreateMetadata{}, fmt.Errorf("1080p requires Grok Imagine Video 1.5 or 1.5 Lite")
	}
	if imageURL != "" && len(referenceImages) > 0 {
		return nil, xaiVideoCreateMetadata{}, fmt.Errorf("image and reference_images cannot be combined on xAI")
	}
	req := []byte(`{}`)
	req, _ = sjson.SetBytes(req, "model", videoModel)
	req, _ = sjson.SetBytes(req, "prompt", prompt)
	req, _ = sjson.SetRawBytes(req, "duration", []byte(strconv.FormatInt(duration, 10)))
	req, _ = sjson.SetBytes(req, "aspect_ratio", aspectRatio)
	req, _ = sjson.SetBytes(req, "resolution", resolution)
	if imageURL != "" {
		req, _ = sjson.SetBytes(req, "image.url", imageURL)
	}
	for _, image := range referenceImages {
		req, _ = sjson.SetBytes(req, "reference_images.-1.url", image)
	}

	meta := xaiVideoCreateMetadata{
		Model:        responseVideosModel(model),
		RoutingModel: routingXAIVideosModel(model),
		Prompt:       prompt,
		Seconds:      seconds,
		Size:         size,
		CreatedAt:    time.Now().Unix(),
	}
	return req, meta, nil
}

func normalizeXAIVideosSeconds(raw string) (string, int64, error) {
	seconds := strings.TrimSpace(raw)
	if seconds == "" {
		seconds = defaultVideosSeconds
	}
	duration, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil {
		return "", 0, fmt.Errorf("seconds must be an integer")
	}
	if duration < 1 {
		duration = 1
	}
	if duration > 15 {
		duration = 15
	}
	return strconv.FormatInt(duration, 10), duration, nil
}

func normalizedXAIVideosResponseSeconds(payload []byte) (string, bool, error) {
	for _, value := range []gjson.Result{
		gjson.GetBytes(payload, "seconds"),
		gjson.GetBytes(payload, "video.duration"),
	} {
		if value.Type == gjson.Null {
			continue
		}
		var raw string
		switch value.Type {
		case gjson.Number:
			raw = value.Raw
		case gjson.String:
			raw = value.String()
		default:
			return "", false, fmt.Errorf("xAI video response included non-integer seconds")
		}
		if strings.TrimSpace(raw) == "" {
			return "", false, fmt.Errorf("xAI video response included invalid seconds")
		}
		seconds, _, err := normalizeXAIVideosSeconds(raw)
		if err != nil {
			return "", false, fmt.Errorf("xAI video response included invalid seconds: %w", err)
		}
		return seconds, true, nil
	}
	return "", false, nil
}

func xaiVideosSizeOptions(raw string) (size string, aspectRatio string, resolution string, err error) {
	size = strings.TrimSpace(raw)
	if size == "" {
		size = defaultVideosSize
	}
	switch size {
	case "720x1280", "1024x1792":
		return size, "9:16", defaultVideosResolution, nil
	case "1280x720", "1792x1024":
		return size, "16:9", defaultVideosResolution, nil
	default:
		return "", "", "", fmt.Errorf("size must be one of 720x1280, 1280x720, 1024x1792, or 1792x1024")
	}
}

func xaiVideosAspectRatio(raw string, fallback string) string {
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
	default:
		return fallback
	}
}

func xaiVideosResolution(raw string, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "480p":
		return "480p"
	case "720p":
		return "720p"
	case "1080p":
		return "1080p"
	default:
		return fallback
	}
}

func xaiVideosInputImageURL(rawJSON []byte) (string, error) {
	inputRef := gjson.GetBytes(rawJSON, "input_reference")
	if inputRef.Exists() {
		imageURL := strings.TrimSpace(inputRef.Get("image_url").String())
		fileID := strings.TrimSpace(inputRef.Get("file_id").String())
		if imageURL != "" && fileID != "" {
			return "", fmt.Errorf("input_reference must provide exactly one of image_url or file_id")
		}
		if fileID != "" {
			return "", fmt.Errorf(
				"input_reference.file_id is not supported for xAI video generation; use input_reference.image_url",
			)
		}
		if imageURL != "" {
			return imageURL, nil
		}
	}

	image := gjson.GetBytes(rawJSON, "image")
	if image.Exists() {
		if image.Type == gjson.String {
			return strings.TrimSpace(image.String()), nil
		}
		if value := strings.TrimSpace(image.Get("url").String()); value != "" {
			return value, nil
		}
		if value := strings.TrimSpace(image.Get("image_url.url").String()); value != "" {
			return value, nil
		}
	}

	return strings.TrimSpace(gjson.GetBytes(rawJSON, "image_url").String()), nil
}

func collectXAIVideoReferenceImages(rawJSON []byte) []string {
	out := make([]string, 0)
	appendRef := func(value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	collectArray := func(result gjson.Result) {
		if !result.IsArray() {
			return
		}
		result.ForEach(
			func(_, item gjson.Result) bool {
				if item.Type == gjson.String {
					appendRef(item.String())
					return true
				}
				if value := item.Get("url").String(); value != "" {
					appendRef(value)
					return true
				}
				if value := item.Get("image_url.url").String(); value != "" {
					appendRef(value)
				}
				return true
			},
		)
	}
	collectArray(gjson.GetBytes(rawJSON, "reference_images"))
	collectArray(gjson.GetBytes(rawJSON, "reference_image_urls"))
	return out
}

func buildVideosCreateAPIResponseFromXAI(payload []byte, meta xaiVideoCreateMetadata) ([]byte, error) {
	requestID := strings.TrimSpace(gjson.GetBytes(payload, "request_id").String())
	if requestID == "" {
		requestID = strings.TrimSpace(gjson.GetBytes(payload, "id").String())
	}
	if requestID == "" {
		return nil, fmt.Errorf("xAI video response did not include request_id")
	}

	out := []byte(`{"object":"video","progress":0,"status":"queued"}`)
	out, _ = sjson.SetBytes(out, "id", requestID)
	out, _ = sjson.SetBytes(out, "model", meta.Model)
	out, _ = sjson.SetBytes(out, "prompt", meta.Prompt)
	out, _ = sjson.SetBytes(out, "seconds", meta.Seconds)
	out, _ = sjson.SetBytes(out, "size", meta.Size)
	out, _ = sjson.SetBytes(out, "created_at", meta.CreatedAt)
	if status := openAIVideoStatus(gjson.GetBytes(payload, "status").String()); status != "" {
		out, _ = sjson.SetBytes(out, "status", status)
	}
	if progress := gjson.GetBytes(payload, "progress"); progress.Exists() {
		out, _ = sjson.SetRawBytes(out, "progress", []byte(progress.Raw))
	}
	return out, nil
}

func buildVideosFailedAPIResponse(model string, code string, message string) []byte {
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultXAIVideosModel
	}
	code = strings.TrimSpace(code)
	if code == "" {
		code = "invalid_request_error"
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "Video generation failed"
	}

	out := []byte(`{"object":"video","status":"failed","progress":0}`)
	out, _ = sjson.SetBytes(out, "id", "video_"+strings.ReplaceAll(uuid.NewString(), "-", ""))
	out, _ = sjson.SetBytes(out, "model", model)
	out, _ = sjson.SetBytes(out, "error.code", code)
	out, _ = sjson.SetBytes(out, "error.message", message)
	return out
}

func writeVideosFailedError(c *gin.Context, status int, model string, code string, message string) {
	if status <= 0 {
		status = http.StatusBadRequest
	}
	c.Data(status, "application/json", buildVideosFailedAPIResponse(model, code, message))
}

func buildVideosRetrieveAPIResponseFromXAI(videoID string, payload []byte, fallbackModel string) ([]byte, error) {
	out := []byte(`{"object":"video"}`)
	out, _ = sjson.SetBytes(out, "id", videoID)

	model := strings.TrimSpace(gjson.GetBytes(payload, "model").String())
	if model == "" {
		model = responseVideosModel(fallbackModel)
	}
	out, _ = sjson.SetBytes(out, "model", model)

	for _, field := range []string{
		"created_at", "completed_at", "expires_at", "prompt", "remixed_from_video_id", "size",
	} {
		if value := gjson.GetBytes(payload, field); value.Exists() {
			out, _ = sjson.SetRawBytes(out, field, []byte(value.Raw))
		}
	}
	if status := openAIVideoStatus(gjson.GetBytes(payload, "status").String()); status != "" {
		out, _ = sjson.SetBytes(out, "status", status)
	}
	if progress := gjson.GetBytes(payload, "progress"); progress.Exists() {
		out, _ = sjson.SetRawBytes(out, "progress", []byte(progress.Raw))
	}
	seconds, hasSeconds, err := normalizedXAIVideosResponseSeconds(payload)
	if err != nil {
		return nil, err
	}
	if hasSeconds {
		out, _ = sjson.SetBytes(out, "seconds", seconds)
	}
	if videoURL := strings.TrimSpace(gjson.GetBytes(payload, "video.url").String()); videoURL != "" {
		out, _ = sjson.SetBytes(out, "video_url", videoURL)
	}
	out = setOpenAIVideoErrorFromXAI(out, payload)
	return out, nil
}

func setOpenAIVideoErrorFromXAI(out []byte, payload []byte) []byte {
	if errPayload := gjson.GetBytes(payload, "error"); errPayload.Exists() {
		out = markOpenAIVideoFailed(out)
		if errPayload.Type == gjson.JSON && json.Valid([]byte(errPayload.Raw)) {
			message := strings.TrimSpace(errPayload.Get("message").String())
			if message != "" {
				code := strings.TrimSpace(gjson.GetBytes(payload, "code").String())
				if code == "" {
					code = strings.TrimSpace(errPayload.Get("code").String())
				}
				if code == "" {
					code = "video_generation_failed"
				}
				out, _ = sjson.SetBytes(out, "error.code", code)
				out, _ = sjson.SetBytes(out, "error.message", message)
			}
			return out
		}
		message := strings.TrimSpace(errPayload.String())
		if message != "" {
			code := strings.TrimSpace(gjson.GetBytes(payload, "code").String())
			if code == "" {
				code = "video_generation_failed"
			}
			out, _ = sjson.SetBytes(out, "error.code", code)
			out, _ = sjson.SetBytes(out, "error.message", message)
		}
		return out
	}

	code := strings.TrimSpace(gjson.GetBytes(payload, "code").String())
	if code != "" {
		out = markOpenAIVideoFailed(out)
		out, _ = sjson.SetBytes(out, "error.code", code)
		out, _ = sjson.SetBytes(out, "error.message", code)
	}
	return out
}

func markOpenAIVideoFailed(out []byte) []byte {
	if !gjson.GetBytes(out, "status").Exists() {
		out, _ = sjson.SetBytes(out, "status", "failed")
	}
	if !gjson.GetBytes(out, "progress").Exists() {
		out, _ = sjson.SetRawBytes(out, "progress", []byte("0"))
	}
	return out
}

func xaiVideoContentURLFromPayload(payload []byte) (string, error) {
	rawURL := strings.TrimSpace(gjson.GetBytes(payload, "video.url").String())
	if rawURL == "" {
		return "", fmt.Errorf("xAI video response did not include video.url")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("xAI video response included invalid video.url")
	}
	if errPublic := proxyutil.ValidatePublicHTTPURL(rawURL); errPublic != nil {
		return "", fmt.Errorf("xAI video response included disallowed video.url: %w", errPublic)
	}
	return rawURL, nil
}

func openAIVideoStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "queued", "pending":
		return "queued"
	case "in_progress", "processing", "running":
		return "in_progress"
	case "completed", "done", "succeeded", "success":
		return "completed"
	case "failed", "error", "expired", "cancelled", "canceled":
		return "failed"
	default:
		return ""
	}
}

func (h *APIHandler) VideosCreate(c *gin.Context) {
	rawJSON, err := readVideosCreateRequest(c)
	if err != nil {
		writeVideosFailedError(
			c,
			handlers.RequestBodyErrorStatus(err),
			defaultXAIVideosModel,
			"invalid_request_error",
			fmt.Sprintf("Invalid request: %v", err),
		)
		return
	}

	videoModel := strings.TrimSpace(gjson.GetBytes(rawJSON, "model").String())
	if videoModel == "" {
		videoModel = defaultXAIVideosModel
	}
	if rejectUnsupportedVideosModel(c, videoModel) {
		return
	}

	xaiReq, meta, err := buildXAIVideosCreateRequest(rawJSON, videoModel)
	if err != nil {
		writeVideosFailedError(
			c,
			http.StatusBadRequest,
			responseVideosModel(videoModel),
			"invalid_request_error",
			fmt.Sprintf("Invalid request: %v", err),
		)
		return
	}

	h.collectXAIVideosCreate(c, xaiReq, meta)
}

func (h *APIHandler) XAIVideosGenerations(c *gin.Context) {
	h.handleXAIVideosNativePost(c, false)
}

func (h *APIHandler) XAIVideosEdits(c *gin.Context) {
	h.handleXAIVideosNativePost(c, true)
}

func (h *APIHandler) XAIVideosExtensions(c *gin.Context) {
	h.handleXAIVideosNativePost(c, true)
}

func (h *APIHandler) handleXAIVideosNativePost(c *gin.Context, mutation bool) {
	rawJSON, videoID, err := readXAIVideosNativeRequest(c, mutation)
	if err != nil {
		c.JSON(
			handlers.RequestBodyErrorStatus(err), handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: fmt.Sprintf("Invalid request: %v", err),
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}

	videoModel := strings.TrimSpace(gjson.GetBytes(rawJSON, "model").String())
	if videoModel == "" {
		videoModel = defaultXAIVideosModel
	}
	if rejectUnsupportedNativeVideosModel(c, videoModel) {
		return
	}

	routingModel := routingXAIVideosModel(videoModel)
	rawJSON, _ = sjson.SetBytes(rawJSON, "model", canonicalXAIVideosModel(videoModel))
	if mutation {
		c.Request = c.Request.WithContext(runtimeexecutor.WithXAIVideoMutationReference(c.Request.Context(), videoID))
	}
	h.collectXAIVideosNative(c, rawJSON, routingModel, videoID, true)
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (h *APIHandler) XAIVideosRetrieve(c *gin.Context) {
	requestID := strings.TrimSpace(c.Param("request_id"))
	if requestID == "" {
		requestID = strings.TrimSpace(c.Param("video_id"))
	}
	if requestID == "" {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Invalid request: request_id is required",
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}

	payload := []byte(`{}`)
	payload, _ = sjson.SetBytes(payload, "request_id", requestID)
	h.collectXAIVideosNative(c, payload, defaultXAIVideosModel, requestID, false)
}

func (h *APIHandler) VideosRetrieve(c *gin.Context) {
	videoID := strings.TrimSpace(c.Param("video_id"))
	if videoID == "" {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Invalid request: video_id is required",
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}

	payload := []byte(`{}`)
	payload, _ = sjson.SetBytes(payload, "request_id", videoID)

	task, ok := h.loadVideoTask(c, videoID)
	if !ok {
		return
	}
	c.Header("Content-Type", "application/json")
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, c.Request.Context())
	cliCtx = handlers.WithPinnedAuthID(cliCtx, task.AuthID)
	executionModel := task.Model
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(
		cliCtx, xaiVideosHandlerType, executionModel, payload, "",
	)
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		if errMsg.Error != nil {
			cliCancel(errMsg.Error)
		} else {
			cliCancel(nil)
		}
		return
	}

	out, err := buildVideosRetrieveAPIResponseFromXAI(videoID, resp, defaultXAIVideosModel)
	if err != nil {
		errMsg := &handlers.ErrorMessage{StatusCode: http.StatusBadGateway, Error: err}
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		cliCancel(err)
		return
	}

	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(out)
	cliCancel(nil)
}

func (h *APIHandler) VideosContent(c *gin.Context) {
	videoID := strings.TrimSpace(c.Param("video_id"))
	if videoID == "" {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: "Invalid request: video_id is required",
					Type:    "invalid_request_error",
				},
			},
		)
		return
	}

	variant := strings.TrimSpace(c.Query("variant"))
	if variant == "" {
		variant = "video"
	}
	if variant != "video" {
		c.JSON(
			http.StatusBadRequest, handlers.ErrorResponse{
				Error: handlers.ErrorDetail{
					Message: fmt.Sprintf(
						"Invalid request: variant %q is not available for xAI video downloads", variant,
					),
					Type: "invalid_request_error",
				},
			},
		)
		return
	}

	payload := []byte(`{}`)
	payload, _ = sjson.SetBytes(payload, "request_id", videoID)

	task, ok := h.loadVideoTask(c, videoID)
	if !ok {
		return
	}
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, c.Request.Context())
	cliCtx = handlers.WithPinnedAuthID(cliCtx, task.AuthID)
	executionModel := task.Model
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, _, errMsg := h.ExecuteWithAuthManager(cliCtx, xaiVideosHandlerType, executionModel, payload, "")
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		if errMsg.Error != nil {
			cliCancel(errMsg.Error)
		} else {
			cliCancel(nil)
		}
		return
	}

	contentURL, err := xaiVideoContentURLFromPayload(resp)
	if err != nil {
		errMsg := &handlers.ErrorMessage{StatusCode: http.StatusBadGateway, Error: err}
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		cliCancel(err)
		return
	}

	downloadAuth, found := h.AuthManager.GetByID(task.AuthID)
	if !found {
		err := fmt.Errorf("video upstream credential is unavailable")
		h.WriteErrorResponse(c, &handlers.ErrorMessage{StatusCode: http.StatusServiceUnavailable, Error: err})
		cliCancel(err)
		return
	}
	if errDownload := h.writeVideoContentFromURL(c, contentURL, downloadAuth); errDownload != nil {
		cliCancel(errDownload)
		return
	}
	cliCancel(nil)
}

func (h *APIHandler) writeVideoContentFromURL(c *gin.Context, contentURL string, auth *coreauth.Auth) error {
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, contentURL, nil)
	if err != nil {
		errMsg := &handlers.ErrorMessage{
			StatusCode: clienterror.HTTPStatusFromErrorOr(err, http.StatusBadGateway),
			Error:      err,
		}
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		return err
	}

	httpClient := h.videoContentHTTPClient(c, auth)
	resp, err := httpClient.Do(req)
	if err != nil {
		errMsg := &handlers.ErrorMessage{
			StatusCode: clienterror.HTTPStatusFromErrorOr(err, http.StatusBadGateway),
			Error:      err,
		}
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errDownloadStatus := videoContentDownloadStatusError(resp)
		errMsg := &handlers.ErrorMessage{StatusCode: resp.StatusCode, Error: errDownloadStatus}
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		return errDownloadStatus
	}

	copyVideoContentHeaders(c.Writer.Header(), resp.Header)
	if c.Writer.Header().Get("Content-Type") == "" {
		c.Writer.Header().Set("Content-Type", "application/octet-stream")
	}
	c.Status(resp.StatusCode)
	_, err = io.Copy(c.Writer, resp.Body)
	if err != nil {
		clientError := &openAIUpstreamClientError{message: safeOpenAIUpstreamErrorText(err.Error()), cause: err}
		handlers.MarkStreamRequestFailure(c, clientError)
		_ = c.Error(clientError).SetType(gin.ErrorTypePrivate)
	}
	return err
}

func videoContentDownloadStatusError(resp *http.Response) error {
	if resp == nil || resp.Body == nil {
		return fmt.Errorf("video content download failed")
	}
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, maxVideoContentErrorBodyBytes+1))
	if errRead != nil {
		return fmt.Errorf("video content download failed: %w", errRead)
	}
	truncated := len(body) > maxVideoContentErrorBodyBytes
	if truncated {
		body = body[:maxVideoContentErrorBodyBytes]
	}
	message := strings.TrimSpace(string(body))
	if message == "" {
		message = resp.Status
	}
	if truncated {
		message = fmt.Sprintf("%s (error body truncated after %d bytes)", message, maxVideoContentErrorBodyBytes)
	}
	return fmt.Errorf("video content download failed: %s", message)
}

func (h *APIHandler) videoContentHTTPClient(c *gin.Context, auth *coreauth.Auth) *http.Client {
	ctx := context.Background()
	if c != nil && c.Request != nil {
		ctx = c.Request.Context()
	}
	var cfg *sdkconfig.Config
	if h != nil && h.BaseAPIHandler != nil && h.ConfigSnapshot() != nil {
		cfg = &sdkconfig.Config{SDKConfig: *h.ConfigSnapshot()}
	}
	client := runtimeexecutor.NewProxyAwareHTTPClient(
		ctx, cfg, auth, defaultVideoContentHTTPTimeout,
	)
	if client.Transport == nil {
		client.Transport = http.DefaultTransport
	}
	client.Transport = proxyutil.PublicHostTransport(client.Transport)
	return client
}

func copyVideoContentHeaders(dst http.Header, src http.Header) {
	for _, key := range []string{
		"Content-Type", "Content-Length", "Content-Disposition", "Cache-Control", "ETag", "Last-Modified",
	} {
		if value := src.Get(key); value != "" {
			dst.Set(key, value)
		}
	}
}

func (h *APIHandler) collectXAIVideosNative(
	c *gin.Context, rawJSON []byte, model, videoID string, bindCreatedVideoAuth bool,
) {
	c.Header("Content-Type", "application/json")

	if _, _, ok := h.videoTaskStorage(c); !ok {
		return
	}
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, c.Request.Context())
	defer cliCancel(nil)
	selectedAuthID := ""
	executionModel := model
	if !bindCreatedVideoAuth || videoID != "" {
		task, ok := h.loadVideoTask(c, videoID)
		if !ok {
			return
		}
		cliCtx = handlers.WithPinnedAuthID(cliCtx, task.AuthID)
		if !bindCreatedVideoAuth {
			executionModel = task.Model
		}
	}
	cliCtx = handlers.WithSelectedAuthIDCallback(
		cliCtx, func(authID string) {
			selectedAuthID = authID
		},
	)
	stopKeepAlive := func() {}
	if !bindCreatedVideoAuth {
		stopKeepAlive = h.StartNonStreamingKeepAlive(c, cliCtx)
	}
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, xaiVideosHandlerType, executionModel, rawJSON, "")
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		if errMsg.Error != nil {
			cliCancel(errMsg.Error)
		} else {
			cliCancel(nil)
		}
		return
	}

	if bindCreatedVideoAuth {
		if err := h.bindVideoAuthIDAndModelFromPayload(
			c.Request.Context(), resp, selectedAuthID, executionModel,
		); err != nil {
			writeVideoTaskStorageError(h, c, err)
			cliCancel(err)
			return
		}
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(resp)
	cliCancel(nil)
}

func (h *APIHandler) collectXAIVideosCreate(c *gin.Context, xaiReq []byte, meta xaiVideoCreateMetadata) {
	if _, _, ok := h.videoTaskStorage(c); !ok {
		return
	}
	c.Header("Content-Type", "application/json")

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, c.Request.Context())
	selectedAuthID := ""
	cliCtx = handlers.WithSelectedAuthIDCallback(
		cliCtx, func(authID string) {
			selectedAuthID = authID
		},
	)
	routingModel := strings.TrimSpace(meta.RoutingModel)
	if routingModel == "" {
		routingModel = routingXAIVideosModel(meta.Model)
	}
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, xaiVideosHandlerType, routingModel, xaiReq, "")
	if errMsg != nil {
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		if errMsg.Error != nil {
			cliCancel(errMsg.Error)
		} else {
			cliCancel(nil)
		}
		return
	}

	out, err := buildVideosCreateAPIResponseFromXAI(resp, meta)
	if err != nil {
		errMsg := &handlers.ErrorMessage{StatusCode: http.StatusBadGateway, Error: err}
		h.WriteErrorResponse(c, sanitizeOpenAIUpstreamError(errMsg))
		cliCancel(err)
		return
	}

	if err := h.bindVideoAuthIDAndModelFromPayload(c.Request.Context(), out, selectedAuthID, routingModel); err != nil {
		writeVideoTaskStorageError(h, c, err)
		cliCancel(err)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(out)
	cliCancel(nil)
}
