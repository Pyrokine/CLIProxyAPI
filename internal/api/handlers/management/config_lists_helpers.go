package management

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
)

var errEntryDeleted = errors.New("entry deleted")

// structListResource describes a []T configuration list for generic CRUD operations.
type structListResource[T any] struct {
	configKey                string // JSON response key (e.g., "gemini-api-key")
	getList                  func(cfg *config.Config) []T
	setList                  func(cfg *config.Config, list []T)
	sanitize                 func(cfg *config.Config)
	normalize                func(entry *T)                    // per-entry normalization (nil = skip)
	validate                 func(entry *T, existing *T) error // per-entry validation (nil = skip)
	matchKey                 func(entry *T) string             // extract match field value
	matchQueryParam          string                            // Delete query param name (e.g., "api-key")
	secondaryMatchKey        func(entry *T) string             // optional secondary delete match (e.g., base-url)
	secondaryMatchQueryParam string                            // optional secondary delete query param
	matchBodyField           string                            // Patch body field for match lookup ("match" or "name")
	stableMatchBodyField     string                            // Patch body field for stable runtime identity lookup
	stableMatchIndex         func(h *Handler, cfg *config.Config, value string) int
	postMatchSecondary       bool // include secondary match key when detecting duplicate POST entries
	postEntryEqual           func(left, right *T) bool
	rejectPatchDuplicates    bool // reject edits that sanitizing the list would collapse
	reconcilePut             func(entry *T, existing []T)
	reconcilePatch           func(entry *T, existing *T, raw json.RawMessage) error
	trimMatch                bool                // whether to TrimSpace match values in Delete
	trimSecondaryMatch       bool                // whether to TrimSpace secondary match values in Delete
	filter                   func(entry *T) bool // optional PUT filter (nil = keep all)
	prepareGet               func(list []T) []T  // optional GET transform (nil = return as-is)
	strictDelete             bool                // true = return 404 when item not found in Delete
}

func putStructList[T any](h *Handler, c *gin.Context, r structListResource[T]) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 10<<20)
	data, err := handlers.ReadRequestBodyWithLimit(c, 10<<20)
	if err != nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(400, gin.H{"error": "failed to read body"})
		return
	}
	var submitted []T
	if err = json.Unmarshal(data, &submitted); err != nil {
		var obj struct {
			Items []T `json:"items"`
		}
		if err2 := json.Unmarshal(data, &obj); err2 != nil || len(obj.Items) == 0 {
			rejectMutation(mutationRequestContext(c))
			c.JSON(400, gin.H{"error": "invalid body"})
			return
		}
		submitted = obj.Items
	}

	if _, ok := h.mutateConfig(
		c, func(next *config.Config) error {
			arr := append([]T(nil), submitted...)
			if r.normalize != nil {
				for i := range arr {
					r.normalize(&arr[i])
				}
			}
			existing := r.getList(next)
			var matches []*T
			arr, matches, err = resolveStructListAPIKeyPlaceholders(arr, existing, r)
			if err != nil {
				return err
			}
			if r.reconcilePut != nil {
				for i := range arr {
					r.reconcilePut(&arr[i], existing)
				}
			}
			if r.validate != nil {
				for i := range arr {
					if errValidate := r.validate(&arr[i], matches[i]); errValidate != nil {
						return errValidate
					}
				}
			}
			if r.filter != nil {
				filtered := make([]T, 0, len(arr))
				for i := range arr {
					if r.filter(&arr[i]) {
						filtered = append(filtered, arr[i])
					}
				}
				arr = filtered
			}
			r.setList(next, arr)
			r.sanitize(next)
			return nil
		},
	); ok {
		completeConfigMutation(mutationRequestContext(c))
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

func postStructEntry[T any](h *Handler, c *gin.Context, r structListResource[T]) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 10<<20)
	data, err := handlers.ReadRequestBodyWithLimit(c, 10<<20)
	if err != nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read body"})
		return
	}
	var submitted T
	if err = json.Unmarshal(data, &submitted); err != nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}

	if _, ok := h.mutateConfig(
		c, func(next *config.Config) error {
			if r.normalize != nil {
				r.normalize(&submitted)
			}
			existing := r.getList(next)
			resolved, _, errResolve := resolveStructListAPIKeyPlaceholders(
				[]T{submitted},
				existing,
				r,
			)
			if errResolve != nil {
				return errResolve
			}
			entry := resolved[0]
			if strings.TrimSpace(r.matchKey(&entry)) == "" {
				return newConfigMutationError(http.StatusBadRequest, "item identity is empty")
			}
			if structEntryExists(entry, existing, r) {
				return newConfigMutationError(http.StatusConflict, "item already exists")
			}
			if r.validate != nil {
				if errValidate := r.validate(&entry, nil); errValidate != nil {
					return errValidate
				}
			}
			if r.filter != nil && !r.filter(&entry) {
				return newConfigMutationError(http.StatusBadRequest, "item is not valid for this resource")
			}
			r.setList(next, append(existing, entry))
			r.sanitize(next)
			return nil
		},
	); ok {
		completeConfigMutation(mutationRequestContext(c))
		c.JSON(http.StatusCreated, gin.H{"status": "created"})
	}
}

func structEntryExists[T any](entry T, existing []T, r structListResource[T]) bool {
	if r.postEntryEqual != nil {
		for i := range existing {
			if r.postEntryEqual(&entry, &existing[i]) {
				return true
			}
		}
		return false
	}

	match := strings.TrimSpace(r.matchKey(&entry))
	secondary := ""
	if r.postMatchSecondary && r.secondaryMatchKey != nil {
		secondary = strings.TrimSpace(r.secondaryMatchKey(&entry))
	}
	for i := range existing {
		if strings.TrimSpace(r.matchKey(&existing[i])) != match {
			continue
		}
		if !r.postMatchSecondary || r.secondaryMatchKey == nil ||
			strings.TrimSpace(r.secondaryMatchKey(&existing[i])) == secondary {
			return true
		}
	}
	return false
}

func findUniqueStructEntryMatchIndex[T any](
	list []T,
	r structListResource[T],
	matchValue string,
	secondaryValue string,
	hasSecondary bool,
) (int, error) {
	targetIndex := -1
	for i := range list {
		match := r.matchKey(&list[i])
		if r.trimMatch {
			match = strings.TrimSpace(match)
		}
		if match != matchValue {
			continue
		}
		if hasSecondary && r.secondaryMatchKey != nil {
			secondary := r.secondaryMatchKey(&list[i])
			if r.trimSecondaryMatch {
				secondary = strings.TrimSpace(secondary)
			}
			if secondary != secondaryValue {
				continue
			}
		}
		if targetIndex != -1 {
			return -1, newConfigMutationError(http.StatusBadRequest, "multiple items match; index is required")
		}
		targetIndex = i
	}
	return targetIndex, nil
}

func deleteStructEntry[T any](h *Handler, c *gin.Context, r structListResource[T]) {
	matchValue, hasMatch := deleteStructEntryMatch(c, r)
	secondaryValue, hasSecondary := deleteStructEntrySecondaryMatch(c, r)
	indexValue, hasIndex := deleteStructEntryIndex(c)
	var entryRef *string

	if !hasMatch && !hasIndex && c.Request.Body != nil && c.Request.ContentLength != 0 {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 10<<20)
		data, err := handlers.ReadRequestBodyWithLimit(c, 10<<20)
		if err != nil {
			rejectMutation(mutationRequestContext(c))
			c.JSON(400, gin.H{"error": "failed to read body"})
			return
		}
		if len(strings.TrimSpace(string(data))) > 0 {
			var body map[string]json.RawMessage
			if err = json.Unmarshal(data, &body); err != nil {
				rejectMutation(mutationRequestContext(c))
				c.JSON(400, gin.H{"error": "invalid body"})
				return
			}
			if value, ok := stringFieldFromRaw(body, r.matchQueryParam); ok {
				matchValue = value
				hasMatch = true
			}
			if value, ok := stringFieldFromRaw(body, r.secondaryMatchQueryParam); ok {
				secondaryValue = value
				hasSecondary = true
			}
			if value, ok := intFieldFromRaw(body, "index"); ok {
				indexValue = value
				hasIndex = true
			}
			if raw, ok := body["entry-ref"]; ok && r.stableMatchIndex != nil {
				var value string
				if err = json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value) == "" {
					rejectMutation(mutationRequestContext(c))
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid credential entry reference"})
					return
				}
				entryRef = &value
			}
		}
	}

	if !hasMatch && !hasIndex && entryRef == nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(400, gin.H{"error": fmt.Sprintf("missing %s or index", r.matchQueryParam)})
		return
	}
	if _, ok := h.mutateConfig(
		c, func(next *config.Config) error {
			list := r.getList(next)
			if entryRef != nil {
				index := -1
				for i := range list {
					if providerEntryReference(r.configKey, &list[i]) == *entryRef {
						if index != -1 {
							return newConfigMutationError(
								http.StatusConflict, "multiple credentials match the selected entry",
							)
						}
						index = i
					}
				}
				if index == -1 {
					return newConfigMutationError(
						http.StatusConflict, "credential has changed; refresh before deleting",
					)
				}
				indexValue = index
			} else if hasMatch {
				resolvedMatch := matchValue
				resolvedSecondary := secondaryValue
				if r.trimMatch {
					resolvedMatch = strings.TrimSpace(resolvedMatch)
				}
				if r.trimSecondaryMatch {
					resolvedSecondary = strings.TrimSpace(resolvedSecondary)
				}
				if r.matchQueryParam == "api-key" {
					var errResolve error
					resolvedMatch, errResolve = resolveStructMatchPlaceholder(
						list, r, resolvedMatch, resolvedSecondary, hasSecondary,
					)
					if errResolve != nil {
						return errResolve
					}
				}
				targetIndex, errMatch := findUniqueStructEntryMatchIndex(
					list, r, resolvedMatch, resolvedSecondary, hasSecondary,
				)
				if errMatch != nil {
					return errMatch
				}
				if targetIndex == -1 {
					if r.strictDelete {
						return newConfigMutationError(http.StatusNotFound, "item not found")
					}
					r.setList(next, list)
					r.sanitize(next)
					return nil
				}
				list = append(list[:targetIndex], list[targetIndex+1:]...)
				r.setList(next, list)
				r.sanitize(next)
				return nil
			}
			if indexValue < 0 || indexValue >= len(list) {
				return newConfigMutationError(
					http.StatusBadRequest,
					fmt.Sprintf("missing %s or index", r.matchQueryParam),
				)
			}
			list = append(list[:indexValue], list[indexValue+1:]...)
			r.setList(next, list)
			r.sanitize(next)
			return nil
		},
	); ok {
		completeConfigMutation(mutationRequestContext(c))
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

func deleteStructEntryMatch[T any](c *gin.Context, r structListResource[T]) (string, bool) {
	value := c.Query(r.matchQueryParam)
	if value == "" {
		return "", false
	}
	return value, true
}

func deleteStructEntrySecondaryMatch[T any](c *gin.Context, r structListResource[T]) (string, bool) {
	if r.secondaryMatchQueryParam == "" {
		return "", false
	}
	return c.GetQuery(r.secondaryMatchQueryParam)
}

func deleteStructEntryIndex(c *gin.Context) (int, bool) {
	idxStr := c.Query("index")
	if idxStr == "" {
		return 0, false
	}
	idx, err := strconv.Atoi(idxStr)
	if err != nil {
		return 0, false
	}
	return idx, true
}

func stringFieldFromRaw(fields map[string]json.RawMessage, name string) (string, bool) {
	if name == "" {
		return "", false
	}
	raw, ok := fields[name]
	if !ok {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func intFieldFromRaw(fields map[string]json.RawMessage, name string) (int, bool) {
	raw, ok := fields[name]
	if !ok {
		return 0, false
	}
	var value int
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, false
	}
	return value, true
}

func patchStructEntry[T any](
	h *Handler, c *gin.Context, r structListResource[T],
	apply func(entry *T, rawValue json.RawMessage) error,
) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 10<<20)
	data, err := handlers.ReadRequestBodyWithLimit(c, 10<<20)
	if err != nil {
		rejectMutation(mutationRequestContext(c))
		c.JSON(400, gin.H{"error": "failed to read body"})
		return
	}

	var envelope struct {
		Index     *int            `json:"index"`
		Value     json.RawMessage `json:"value"`
		KeepEntry bool            `json:"keep-entry"`
	}
	if err = json.Unmarshal(data, &envelope); err != nil || len(envelope.Value) == 0 {
		rejectMutation(mutationRequestContext(c))
		c.JSON(400, gin.H{"error": "invalid body"})
		return
	}

	var matchValue *string
	var stableMatchValue *string
	bodyField := r.matchBodyField
	if bodyField == "" {
		bodyField = "match"
	}
	var raw map[string]json.RawMessage
	if err = json.Unmarshal(data, &raw); err == nil {
		if matchRaw, ok := raw[bodyField]; ok {
			var s string
			if json.Unmarshal(matchRaw, &s) == nil {
				matchValue = &s
			}
		}
		if r.stableMatchBodyField != "" {
			if stableRaw, ok := raw[r.stableMatchBodyField]; ok {
				var s string
				if err = json.Unmarshal(stableRaw, &s); err != nil {
					rejectMutation(mutationRequestContext(c))
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid stable item identity"})
					return
				}
				stableMatchValue = &s
			}
		}
	}

	secondaryValue, hasSecondary := deleteStructEntrySecondaryMatch(c, r)
	if r.trimSecondaryMatch {
		secondaryValue = strings.TrimSpace(secondaryValue)
	}

	if _, ok := h.mutateConfig(
		c, func(next *config.Config) error {
			list := r.getList(next)
			targetIndex := -1
			if stableMatchValue != nil && r.stableMatchIndex != nil {
				stableMatch := strings.TrimSpace(*stableMatchValue)
				if stableMatch == "" {
					return newConfigMutationError(http.StatusBadRequest, "stable item identity is empty")
				}
				targetIndex = r.stableMatchIndex(h, next, stableMatch)
			} else if matchValue != nil {
				match := strings.TrimSpace(*matchValue)
				if match != "" {
					if r.matchQueryParam == "api-key" {
						var errResolve error
						match, errResolve = resolveStructMatchPlaceholder(
							list, r, match, secondaryValue, hasSecondary,
						)
						if errResolve != nil {
							return errResolve
						}
					}
					var errMatch error
					targetIndex, errMatch = findUniqueStructEntryMatchIndex(
						list, r, match, secondaryValue, hasSecondary,
					)
					if errMatch != nil {
						return errMatch
					}
				}
			} else if envelope.Index != nil && *envelope.Index >= 0 && *envelope.Index < len(list) {
				targetIndex = *envelope.Index
			}
			if targetIndex == -1 {
				return newConfigMutationError(http.StatusNotFound, "item not found")
			}

			entry := list[targetIndex]
			if errApply := apply(&entry, envelope.Value); errApply != nil {
				if errors.Is(errApply, errEntryDeleted) {
					if envelope.KeepEntry {
						return newConfigMutationError(http.StatusBadRequest, "required credential field is empty")
					}
					list = append(list[:targetIndex], list[targetIndex+1:]...)
					r.setList(next, list)
					r.sanitize(next)
					return nil
				}
				return errApply
			}
			if r.normalize != nil {
				r.normalize(&entry)
			}
			if errResolve := resolveStructEntryAPIKeyPlaceholders(
				&entry,
				list[targetIndex],
				collectSensitiveStringsFromStructList(list),
			); errResolve != nil {
				return errResolve
			}
			if r.reconcilePatch != nil {
				if errReconcile := r.reconcilePatch(&entry, &list[targetIndex], envelope.Value); errReconcile != nil {
					return errReconcile
				}
			}
			if r.validate != nil {
				if errValidate := r.validate(&entry, &list[targetIndex]); errValidate != nil {
					return errValidate
				}
			}
			if r.rejectPatchDuplicates && (structEntryExists(entry, list[:targetIndex], r) ||
				structEntryExists(entry, list[targetIndex+1:], r)) {
				return newConfigMutationError(http.StatusConflict, "item already exists")
			}
			list[targetIndex] = entry
			r.setList(next, list)
			r.sanitize(next)
			return nil
		},
	); ok {
		completeConfigMutation(mutationRequestContext(c))
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// --- Resource descriptors ---

var geminiKeyResource = structListResource[config.GeminiKey]{
	configKey:                "gemini-api-key",
	getList:                  func(cfg *config.Config) []config.GeminiKey { return cfg.GeminiKey },
	setList:                  func(cfg *config.Config, list []config.GeminiKey) { cfg.GeminiKey = list },
	sanitize:                 func(cfg *config.Config) { cfg.SanitizeGeminiKeys() },
	validate:                 validateGeminiKey,
	matchKey:                 func(e *config.GeminiKey) string { return e.APIKey },
	secondaryMatchKey:        func(e *config.GeminiKey) string { return e.BaseURL },
	matchQueryParam:          "api-key",
	secondaryMatchQueryParam: "base-url",
	stableMatchBodyField:     "auth-index",
	stableMatchIndex: func(h *Handler, cfg *config.Config, value string) int {
		views := h.buildConfigAuthIndexViews(cfg)
		for i := range views.gemini {
			if views.gemini[i] == value {
				return i
			}
		}
		return -1
	},
	postEntryEqual:        geminiKeyRouteEqual,
	rejectPatchDuplicates: true,
	trimMatch:             true,
	trimSecondaryMatch:    true,
	strictDelete:          true,
}

var interactionsKeyResource = structListResource[config.GeminiKey]{
	configKey:                "interactions-api-key",
	getList:                  func(cfg *config.Config) []config.GeminiKey { return cfg.InteractionsKey },
	setList:                  func(cfg *config.Config, list []config.GeminiKey) { cfg.InteractionsKey = list },
	sanitize:                 func(cfg *config.Config) { cfg.SanitizeInteractionsKeys() },
	validate:                 validateGeminiKey,
	matchKey:                 func(e *config.GeminiKey) string { return e.APIKey },
	secondaryMatchKey:        func(e *config.GeminiKey) string { return e.BaseURL },
	matchQueryParam:          "api-key",
	secondaryMatchQueryParam: "base-url",
	stableMatchBodyField:     "auth-index",
	stableMatchIndex: func(h *Handler, cfg *config.Config, value string) int {
		views := h.buildConfigAuthIndexViews(cfg)
		for i := range views.interactions {
			if views.interactions[i] == value {
				return i
			}
		}
		return -1
	},
	postEntryEqual:        geminiKeyRouteEqual,
	rejectPatchDuplicates: true,
	trimMatch:             true,
	trimSecondaryMatch:    true,
	strictDelete:          true,
}

var claudeKeyResource = structListResource[config.ClaudeKey]{
	configKey:                "claude-api-key",
	getList:                  func(cfg *config.Config) []config.ClaudeKey { return cfg.ClaudeKey },
	setList:                  func(cfg *config.Config, list []config.ClaudeKey) { cfg.ClaudeKey = list },
	sanitize:                 func(cfg *config.Config) { cfg.SanitizeClaudeKeys() },
	normalize:                normalizeClaudeKey,
	validate:                 validateClaudeKey,
	matchKey:                 func(e *config.ClaudeKey) string { return e.APIKey },
	secondaryMatchKey:        func(e *config.ClaudeKey) string { return e.BaseURL },
	matchQueryParam:          "api-key",
	secondaryMatchQueryParam: "base-url",
	stableMatchBodyField:     "auth-index",
	stableMatchIndex: func(h *Handler, cfg *config.Config, value string) int {
		views := h.buildConfigAuthIndexViews(cfg)
		for i := range views.claude {
			if views.claude[i] == value {
				return i
			}
		}
		return -1
	},
	postEntryEqual:     claudeKeyRouteEqual,
	reconcilePut:       preserveClaudeCloakMode,
	reconcilePatch:     reconcileClaudeCloakPatch,
	trimSecondaryMatch: true,
}

func reconcileClaudeCloakPatch(entry, previous *config.ClaudeKey, raw json.RawMessage) error {
	if entry == nil || previous == nil || entry.Cloak == nil {
		return nil
	}
	if strings.TrimSpace(entry.APIKey) == strings.TrimSpace(previous.APIKey) &&
		strings.TrimSpace(entry.BaseURL) == strings.TrimSpace(previous.BaseURL) &&
		strings.TrimSpace(entry.Prefix) == strings.TrimSpace(previous.Prefix) &&
		strings.TrimSpace(entry.ProxyURL) == strings.TrimSpace(previous.ProxyURL) {
		return nil
	}
	var patch struct {
		Cloak json.RawMessage `json:"cloak"`
	}
	if err := json.Unmarshal(raw, &patch); err != nil {
		return err
	}
	if len(patch.Cloak) > 0 && strings.TrimSpace(string(patch.Cloak)) != "null" {
		var explicit struct {
			Mode *string `json:"mode"`
		}
		if err := json.Unmarshal(patch.Cloak, &explicit); err != nil {
			return err
		}
		if explicit.Mode != nil {
			return nil
		}
	}
	cloak := *entry.Cloak
	cloak.Mode = ""
	entry.Cloak = &cloak
	return nil
}

func preserveClaudeCloakMode(entry *config.ClaudeKey, existing []config.ClaudeKey) {
	if entry == nil || (entry.Cloak != nil && strings.TrimSpace(entry.Cloak.Mode) != "") {
		return
	}
	var previous *config.ClaudeKey
	for i := range existing {
		candidate := &existing[i]
		if strings.TrimSpace(candidate.APIKey) != strings.TrimSpace(entry.APIKey) ||
			strings.TrimSpace(candidate.BaseURL) != strings.TrimSpace(entry.BaseURL) ||
			strings.TrimSpace(candidate.Prefix) != strings.TrimSpace(entry.Prefix) ||
			strings.TrimSpace(candidate.ProxyURL) != strings.TrimSpace(entry.ProxyURL) {
			continue
		}
		if previous != nil {
			return
		}
		previous = candidate
	}
	if previous == nil || previous.Cloak == nil || strings.TrimSpace(previous.Cloak.Mode) == "" {
		return
	}
	if entry.Cloak == nil {
		entry.Cloak = &config.CloakConfig{}
	}
	entry.Cloak.Mode = previous.Cloak.Mode
}

var openAICompatResource = structListResource[config.OpenAICompatibility]{
	configKey: "openai-compatibility",
	getList:   func(cfg *config.Config) []config.OpenAICompatibility { return cfg.OpenAICompatibility },
	setList: func(
		cfg *config.Config,
		list []config.OpenAICompatibility,
	) {
		cfg.OpenAICompatibility = list
	},
	sanitize:                 func(cfg *config.Config) { cfg.SanitizeOpenAICompatibility() },
	normalize:                normalizeOpenAICompatibilityEntry,
	validate:                 validateOpenAICompatibilityEntry,
	matchKey:                 func(e *config.OpenAICompatibility) string { return e.Name },
	secondaryMatchKey:        func(e *config.OpenAICompatibility) string { return e.BaseURL },
	matchQueryParam:          "name",
	secondaryMatchQueryParam: "base-url",
	matchBodyField:           "name",
	filter:                   func(e *config.OpenAICompatibility) bool { return strings.TrimSpace(e.BaseURL) != "" },
	prepareGet:               normalizedOpenAICompatibilityEntries,
}

var vertexCompatKeyResource = structListResource[config.VertexCompatKey]{
	configKey:                "vertex-api-key",
	getList:                  func(cfg *config.Config) []config.VertexCompatKey { return cfg.VertexCompatAPIKey },
	setList:                  func(cfg *config.Config, list []config.VertexCompatKey) { cfg.VertexCompatAPIKey = list },
	sanitize:                 func(cfg *config.Config) { cfg.SanitizeVertexCompatKeys() },
	normalize:                normalizeVertexCompatKey,
	validate:                 validateVertexCompatKey,
	matchKey:                 func(e *config.VertexCompatKey) string { return e.APIKey },
	secondaryMatchKey:        func(e *config.VertexCompatKey) string { return e.BaseURL },
	matchQueryParam:          "api-key",
	secondaryMatchQueryParam: "base-url",
	stableMatchBodyField:     "auth-index",
	stableMatchIndex: func(h *Handler, cfg *config.Config, value string) int {
		views := h.buildConfigAuthIndexViews(cfg)
		for i := range views.vertex {
			if views.vertex[i] == value {
				return i
			}
		}
		return -1
	},
	postMatchSecondary: true,
	postEntryEqual: func(left, right *config.VertexCompatKey) bool {
		return left.DedupKey() == right.DedupKey()
	},
	rejectPatchDuplicates: true,
	trimMatch:             true,
	trimSecondaryMatch:    true,
}

var codexKeyResource = structListResource[config.CodexKey]{
	configKey:                "codex-api-key",
	getList:                  func(cfg *config.Config) []config.CodexKey { return cfg.CodexKey },
	setList:                  func(cfg *config.Config, list []config.CodexKey) { cfg.CodexKey = list },
	sanitize:                 func(cfg *config.Config) { cfg.SanitizeCodexKeys() },
	normalize:                normalizeCodexKey,
	validate:                 validateCodexKey,
	matchKey:                 func(e *config.CodexKey) string { return e.APIKey },
	secondaryMatchKey:        func(e *config.CodexKey) string { return e.BaseURL },
	matchQueryParam:          "api-key",
	secondaryMatchQueryParam: "base-url",
	stableMatchBodyField:     "auth-index",
	stableMatchIndex: func(h *Handler, cfg *config.Config, value string) int {
		views := h.buildConfigAuthIndexViews(cfg)
		for i := range views.codex {
			if views.codex[i] == value {
				return i
			}
		}
		return -1
	},
	postEntryEqual:     codexKeyRouteEqual,
	trimSecondaryMatch: true,
	filter:             func(e *config.CodexKey) bool { return e.BaseURL != "" },
}

var metaKeyResource = structListResource[config.MetaKey]{
	configKey:                "meta-api-key",
	getList:                  func(cfg *config.Config) []config.MetaKey { return cfg.MetaKey },
	setList:                  func(cfg *config.Config, list []config.MetaKey) { cfg.MetaKey = list },
	sanitize:                 func(cfg *config.Config) { cfg.SanitizeMetaKeys() },
	normalize:                normalizeMetaKey,
	validate:                 validateMetaKey,
	matchKey:                 func(entry *config.MetaKey) string { return entry.APIKey },
	secondaryMatchKey:        func(entry *config.MetaKey) string { return entry.BaseURL },
	matchQueryParam:          "api-key",
	secondaryMatchQueryParam: "base-url",
	stableMatchBodyField:     "auth-index",
	stableMatchIndex: func(h *Handler, cfg *config.Config, value string) int {
		views := h.buildConfigAuthIndexViews(cfg)
		for i := range views.meta {
			if views.meta[i] == value {
				return i
			}
		}
		return -1
	},
	postEntryEqual:     codexKeyRouteEqual,
	trimSecondaryMatch: true,
}

var xaiKeyResource = structListResource[config.XAIKey]{
	configKey:                "xai-api-key",
	getList:                  func(cfg *config.Config) []config.XAIKey { return cfg.XAIKey },
	setList:                  func(cfg *config.Config, list []config.XAIKey) { cfg.XAIKey = list },
	sanitize:                 func(cfg *config.Config) { cfg.SanitizeXAIKeys() },
	normalize:                normalizeXAIKey,
	validate:                 validateXAIKey,
	matchKey:                 func(e *config.XAIKey) string { return e.APIKey },
	secondaryMatchKey:        func(e *config.XAIKey) string { return e.BaseURL },
	matchQueryParam:          "api-key",
	secondaryMatchQueryParam: "base-url",
	stableMatchBodyField:     "auth-index",
	stableMatchIndex: func(h *Handler, cfg *config.Config, value string) int {
		views := h.buildConfigAuthIndexViews(cfg)
		for i := range views.xai {
			if views.xai[i] == value {
				return i
			}
		}
		return -1
	},
	postEntryEqual:     xaiKeyRouteEqual,
	trimMatch:          true,
	trimSecondaryMatch: true,
	filter: func(e *config.XAIKey) bool {
		return strings.TrimSpace(e.APIKey) != "" && strings.TrimSpace(e.BaseURL) != ""
	},
}
