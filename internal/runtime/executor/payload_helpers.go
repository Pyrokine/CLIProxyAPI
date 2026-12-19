package executor

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	executorhelps "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func bindFinalModelContext(
	req *cliproxyexecutor.Request,
	auth *cliproxyauth.Auth,
	opts cliproxyexecutor.Options,
	finalModel string,
) error {
	bound, err := cliproxyauth.BindFinalModelContext(*req, auth, payloadRequestedModel(opts, req.Model), finalModel)
	if err != nil {
		return statusErr{
			code: http.StatusBadRequest, msg: err.Error(), requestScoped: true,
			dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
		}
	}
	*req = bound
	return nil
}

// applyPayloadConfigWithRequest applies payload config using source protocol and request header gates.
// requestPath is the inbound HTTP request path used for endpoint-scoped gates (e.g., DisableImageGenerationChat).
func applyPayloadConfigWithRequest(
	cfg *config.Config,
	model, protocol, fromProtocol, root string,
	payload, original []byte,
	requestedModel string,
	requestPath string,
	headers http.Header,
	targetExecutor string,
) []byte {
	out, _ := applyPayloadConfigWithRequestTracked(
		cfg,
		model,
		protocol,
		fromProtocol,
		root,
		payload,
		original,
		requestedModel,
		requestPath,
		headers,
		targetExecutor,
		"",
	)
	return out
}

// ApplyPluginPayloadRules applies the same request rules to a plugin's translated payload.
func ApplyPluginPayloadRules(
	cfg *config.Config,
	model, protocol, fromProtocol string,
	payload, original []byte,
	requestedModel, requestPath string,
	headers http.Header,
	executorID string,
) []byte {
	return applyPayloadConfigWithRequest(
		cfg, model, protocol, fromProtocol, "", payload, original, requestedModel, requestPath, headers, executorID,
	)
}

// applyPayloadConfigWithRequestTracked 记录规则实际处理的目标路径及子路径，包括同值覆盖和显式删除
func applyPayloadConfigWithRequestTracked(
	cfg *config.Config,
	model, protocol, fromProtocol, root string,
	payload, original []byte,
	requestedModel string,
	requestPath string,
	headers http.Header,
	targetExecutor string,
	trackedPaths ...string,
) ([]byte, map[string]bool) {
	if len(payload) == 0 {
		return payload, nil
	}
	if !preserveCodexToolNumbers(targetExecutor, protocol, model) {
		payload = normalizeCodexToolIntegerTypes(payload, headers, cfg)
	}
	if cfg == nil {
		return payload, nil
	}
	out := applyModelCatalogSpeed(cfg, model, protocol, root, payload, requestedModel, targetExecutor, requestPath)
	var touched map[string]bool
	markTouched := func(path string) {
		for _, trackedPath := range trackedPaths {
			trackedPath = strings.TrimSpace(trackedPath)
			if payloadRuleTargetsPath(path, trackedPath) {
				if touched == nil {
					touched = make(map[string]bool)
				}
				touched[trackedPath] = true
			}
		}
	}

	// Apply disable-image-generation filtering before payload rules so config payload
	// overrides can explicitly re-enable image_generation when desired.
	if shouldStripImageGeneration(cfg.DisableImageGeneration, requestPath) {
		out = removeToolTypeFromPayloadWithRoot(out, root, "image_generation")
		out = removeToolChoiceFromPayloadWithRoot(out, root, "image_generation")
	}

	rules := cfg.Payload
	hasPayloadRules := len(rules.Default) != 0 || len(rules.DefaultRaw) != 0 || len(rules.Override) != 0 ||
		len(rules.OverrideRaw) != 0 || len(rules.Replace) != 0 || len(rules.Filter) != 0
	if !hasPayloadRules {
		return out, nil
	}
	model = strings.TrimSpace(model)
	requestedModel = strings.TrimSpace(requestedModel)
	if model == "" && requestedModel == "" {
		return out, nil
	}
	candidates := payloadModelCandidates(model, requestedModel)
	source := original
	if len(source) == 0 {
		source = payload
	}
	appliedDefaults := make(map[string]struct{})
	// Apply default rules: first write wins per field across all matching rules.
	for i := range rules.Default {
		rule := &rules.Default[i]
		if !payloadModelRulesMatch(rule.Models, protocol, fromProtocol, headers, out, root, candidates) {
			continue
		}
		for path, value := range rule.Params {
			fullPath := buildPayloadPath(root, path)
			if fullPath == "" {
				continue
			}
			for _, resolvedPath := range resolvePayloadRulePaths(out, fullPath) {
				if gjson.GetBytes(source, resolvedPath).Exists() {
					continue
				}
				if _, ok := appliedDefaults[resolvedPath]; ok {
					continue
				}
				updated, errSet := sjson.SetBytes(out, resolvedPath, value)
				if errSet != nil {
					continue
				}
				out = updated
				appliedDefaults[resolvedPath] = struct{}{}
				markTouched(resolvedPath)
			}
		}
	}
	// Apply default raw rules: first write wins per field across all matching rules.
	for i := range rules.DefaultRaw {
		rule := &rules.DefaultRaw[i]
		if !payloadModelRulesMatch(rule.Models, protocol, fromProtocol, headers, out, root, candidates) {
			continue
		}
		for path, value := range rule.Params {
			fullPath := buildPayloadPath(root, path)
			if fullPath == "" {
				continue
			}
			for _, resolvedPath := range resolvePayloadRulePaths(out, fullPath) {
				if gjson.GetBytes(source, resolvedPath).Exists() {
					continue
				}
				if _, ok := appliedDefaults[resolvedPath]; ok {
					continue
				}
				rawValue, ok := payloadRawValue(value)
				if !ok {
					continue
				}
				updated, errSet := sjson.SetRawBytes(out, resolvedPath, rawValue)
				if errSet != nil {
					continue
				}
				out = updated
				appliedDefaults[resolvedPath] = struct{}{}
				markTouched(resolvedPath)
			}
		}
	}
	// Apply override rules: last write wins per field across all matching rules.
	for i := range rules.Override {
		rule := &rules.Override[i]
		if !payloadModelRulesMatch(rule.Models, protocol, fromProtocol, headers, out, root, candidates) {
			continue
		}
		for path, value := range rule.Params {
			fullPath := buildPayloadPath(root, path)
			if fullPath == "" {
				continue
			}
			for _, resolvedPath := range resolvePayloadRulePaths(out, fullPath) {
				var applied bool
				out, applied = setPayloadValueIfDifferentTracked(out, resolvedPath, value)
				if applied {
					markTouched(resolvedPath)
				}
			}
		}
	}
	// Apply override raw rules: last write wins per field across all matching rules.
	for i := range rules.OverrideRaw {
		rule := &rules.OverrideRaw[i]
		if !payloadModelRulesMatch(rule.Models, protocol, fromProtocol, headers, out, root, candidates) {
			continue
		}
		for path, value := range rule.Params {
			fullPath := buildPayloadPath(root, path)
			if fullPath == "" {
				continue
			}
			rawValue, ok := payloadRawValue(value)
			if !ok {
				continue
			}
			for _, resolvedPath := range resolvePayloadRulePaths(out, fullPath) {
				var applied bool
				out, applied = setPayloadRawValueIfDifferentTracked(out, resolvedPath, rawValue)
				if applied {
					markTouched(resolvedPath)
				}
			}
		}
	}
	for i := range rules.Replace {
		rule := &rules.Replace[i]
		if payloadModelRulesMatch(rule.Models, protocol, fromProtocol, headers, out, root, candidates) {
			out = replacePayloadText(out, protocol, root, rule, i, markTouched)
		}
	}
	// Apply filter rules: remove matching paths from payload.
	for i := range rules.Filter {
		rule := &rules.Filter[i]
		if !payloadModelRulesMatch(rule.Models, protocol, fromProtocol, headers, out, root, candidates) {
			continue
		}
		for _, path := range rule.Params {
			fullPath := buildPayloadPath(root, path)
			if fullPath == "" {
				continue
			}
			markTouched(fullPath)
			resolvedPaths := resolvePayloadRulePaths(out, fullPath)
			for _, resolvedPath := range slices.Backward(resolvedPaths) {

				updated, errDel := sjson.DeleteBytes(out, resolvedPath)
				if errDel != nil {
					continue
				}
				out = updated
				markTouched(resolvedPath)
			}
		}
	}
	return out, touched
}

func preserveCodexToolNumbers(targetExecutor, protocol, model string) bool {
	switch targetExecutor {
	case "codex", "codex-websockets", "codex_websockets":
		return true
	case "copilot":
		if protocol != sdktranslator.FormatOpenAIResponse.String() {
			return false
		}
		// Copilot 会拒绝更换路由模型的规则，按已选中的原生模型判断
		id := strings.TrimPrefix(
			strings.ToLower(strings.TrimSpace(thinking.ParseSuffix(model).ModelName)), copilotModelPrefix,
		)
		return strings.HasPrefix(id, "gpt-") || id == "codex" || strings.HasPrefix(id, "codex-") ||
			len(id) >= 2 && id[0] == 'o' && id[1] >= '1' && id[1] <= '9' &&
				(len(id) == 2 || id[2] == '-' || id[2] == '.')
	}
	return false
}

func isImagesEndpointRequestPath(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	if path == "/v1/images/generations" || path == "/v1/images/edits" {
		return true
	}
	if strings.HasSuffix(path, "/v1/images/generations") || strings.HasSuffix(path, "/v1/images/edits") {
		return true
	}
	if strings.HasSuffix(path, "/images/generations") || strings.HasSuffix(path, "/images/edits") {
		return true
	}
	return false
}

func shouldStripImageGeneration(mode config.DisableImageGenerationMode, requestPath string) bool {
	switch mode {
	case config.DisableImageGenerationAll:
		return true
	case config.DisableImageGenerationChat:
		return !isImagesEndpointRequestPath(requestPath)
	default:
		return false
	}
}

func payloadModelRulesMatch(
	rules []config.PayloadModelRule,
	protocol, fromProtocol string,
	headers http.Header,
	payload []byte,
	root string,
	models []string,
) bool {
	if len(rules) == 0 || len(models) == 0 {
		return false
	}
	for _, model := range models {
		for _, entry := range rules {
			name := strings.TrimSpace(entry.Name)
			if name == "" {
				continue
			}
			if ep := strings.TrimSpace(entry.Protocol); ep != "" && protocol != "" && !strings.EqualFold(ep, protocol) {
				continue
			}
			if !payloadFromProtocolMatches(entry.FromProtocol, fromProtocol) {
				continue
			}
			if !payloadHeadersMatch(headers, entry.Headers) {
				continue
			}
			if !matchModelPattern(name, model) {
				continue
			}
			if payloadModelRuleConditionsMatch(payload, root, entry) {
				return true
			}
		}
	}
	return false
}

func payloadModelRuleConditionsMatch(payload []byte, root string, rule config.PayloadModelRule) bool {
	if !payloadMatchConditionsMatch(payload, root, rule.Match) {
		return false
	}
	if !payloadNotMatchConditionsMatch(payload, root, rule.NotMatch) {
		return false
	}
	if !payloadExistConditionsMatch(payload, root, rule.Exist) {
		return false
	}
	if !payloadNotExistConditionsMatch(payload, root, rule.NotExist) {
		return false
	}
	return true
}

func payloadMatchConditionsMatch(payload []byte, root string, conditions []map[string]any) bool {
	for _, condition := range conditions {
		for path, value := range condition {
			if strings.TrimSpace(path) == "" {
				continue
			}
			if !payloadPathMatchesValue(payload, buildPayloadPath(root, path), value) {
				return false
			}
		}
	}
	return true
}

func payloadNotMatchConditionsMatch(payload []byte, root string, conditions []map[string]any) bool {
	for _, condition := range conditions {
		for path, value := range condition {
			if strings.TrimSpace(path) == "" {
				continue
			}
			if payloadPathMatchesValue(payload, buildPayloadPath(root, path), value) {
				return false
			}
		}
	}
	return true
}

func payloadExistConditionsMatch(payload []byte, root string, paths []string) bool {
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		if !payloadPathExists(payload, buildPayloadPath(root, path)) {
			return false
		}
	}
	return true
}

func payloadNotExistConditionsMatch(payload []byte, root string, paths []string) bool {
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		if payloadPathExists(payload, buildPayloadPath(root, path)) {
			return false
		}
	}
	return true
}

func payloadPathMatchesValue(payload []byte, path string, value any) bool {
	for _, resolvedPath := range resolvePayloadRulePaths(payload, path) {
		result := gjson.GetBytes(payload, resolvedPath)
		if !result.Exists() {
			continue
		}
		if payloadResultEquals(result, value) {
			return true
		}
	}
	return false
}

func payloadPathExists(payload []byte, path string) bool {
	for _, resolvedPath := range resolvePayloadRulePaths(payload, path) {
		result := gjson.GetBytes(payload, resolvedPath)
		if result.Exists() && result.Type != gjson.Null {
			return true
		}
	}
	return false
}

func payloadResultEquals(result gjson.Result, value any) bool {
	if !result.Exists() {
		return false
	}
	raw := strings.TrimSpace(result.Raw)
	if raw == "" {
		encoded, errMarshal := json.Marshal(result.Value())
		if errMarshal != nil {
			return false
		}
		raw = string(encoded)
	}
	expected, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return false
	}
	return util.JSONEqual([]byte(raw), expected)
}

func payloadFromProtocolMatches(pattern, fromProtocol string) bool {
	pattern = normalizePayloadFromProtocol(pattern)
	if pattern == "" {
		return true
	}
	fromProtocol = normalizePayloadFromProtocol(fromProtocol)
	if fromProtocol == "" {
		return false
	}
	return strings.EqualFold(pattern, fromProtocol)
}

func normalizePayloadFromProtocol(protocol string) string {
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	switch protocol {
	case "openai-response", "openai-responses", "response":
		return "responses"
	case "gemini-cli":
		return "gemini"
	default:
		return protocol
	}
}

func payloadHeadersMatch(headers http.Header, rules map[string]string) bool {
	if len(rules) == 0 {
		return true
	}
	for key, pattern := range rules {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		values := payloadHeaderValues(headers, key)
		if len(values) == 0 {
			return false
		}
		matched := false
		for _, value := range values {
			if matchModelPattern(pattern, value) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func payloadHeaderValues(headers http.Header, key string) []string {
	if headers == nil {
		return nil
	}
	var values []string
	for headerKey, headerValues := range headers {
		if strings.EqualFold(headerKey, key) {
			values = append(values, headerValues...)
		}
	}
	return values
}

func payloadModelCandidates(model, requestedModel string) []string {
	model = strings.TrimSpace(model)
	requestedModel = strings.TrimSpace(requestedModel)
	if model == "" && requestedModel == "" {
		return nil
	}
	candidates := make([]string, 0, 3)
	seen := make(map[string]struct{}, 3)
	addCandidate := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		key := strings.ToLower(value)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, value)
	}
	if model != "" {
		addCandidate(model)
	}
	if requestedModel != "" {
		parsed := thinking.ParseSuffix(requestedModel)
		base := strings.TrimSpace(parsed.ModelName)
		if base != "" {
			addCandidate(base)
		}
		if parsed.HasSuffix || thinking.HasContext1MTag(requestedModel) {
			addCandidate(requestedModel)
		}
	}
	return candidates
}

// buildPayloadPath combines an optional root path with a relative parameter path.
// When root is empty, the parameter path is used as-is. When root is non-empty,
// the parameter path is treated as relative to root.
func buildPayloadPath(root, path string) string {
	r := strings.TrimSpace(root)
	p := strings.TrimSpace(path)
	if r == "" {
		return p
	}
	if p == "" {
		return r
	}
	p = strings.TrimPrefix(p, ".")
	return r + "." + p
}

func payloadRuleTargetsPath(path, trackedPath string) bool {
	if trackedPath == "" {
		return false
	}
	return path == trackedPath || strings.HasPrefix(path, trackedPath+".") || strings.HasPrefix(trackedPath, path+".")
}

func resolvePayloadRulePaths(payload []byte, path string) []string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if !strings.Contains(path, "#(") {
		return []string{path}
	}
	parts := splitPayloadRulePath(path)
	if len(parts) == 0 {
		return nil
	}
	paths := []string{""}
	for _, part := range parts {
		query, allMatches, ok := parsePayloadQueryPathPart(part)
		if !ok {
			for i := range paths {
				paths[i] = appendPayloadPathPart(paths[i], part)
			}
			continue
		}
		nextPaths := make([]string, 0, len(paths))
		for _, basePath := range paths {
			array := payloadValueAtPath(payload, basePath)
			if !array.Exists() || !array.IsArray() {
				continue
			}
			for index, item := range array.Array() {
				if !payloadQueryMatches(item, query) {
					continue
				}
				nextPaths = append(nextPaths, appendPayloadPathPart(basePath, strconv.Itoa(index)))
				if !allMatches {
					break
				}
			}
		}
		paths = nextPaths
		if len(paths) == 0 {
			return nil
		}
	}
	return paths
}

func splitPayloadRulePath(path string) []string {
	var parts []string
	start := 0
	depth := 0
	var quote byte
	escaped := false
	for i := 0; i < len(path); i++ {
		ch := path[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == '(' {
			depth++
			continue
		}
		if ch == ')' {
			if depth > 0 {
				depth--
			}
			continue
		}
		if ch == '.' && depth == 0 {
			parts = append(parts, path[start:i])
			start = i + 1
		}
	}
	parts = append(parts, path[start:])
	return parts
}

func parsePayloadQueryPathPart(part string) (string, bool, bool) {
	if !strings.HasPrefix(part, "#(") {
		return "", false, false
	}
	closeIndex := findPayloadQueryClose(part)
	if closeIndex < 0 {
		return "", false, false
	}
	suffix := part[closeIndex+1:]
	if suffix != "" && suffix != "#" {
		return "", false, false
	}
	return strings.TrimSpace(part[2:closeIndex]), suffix == "#", true
}

func findPayloadQueryClose(part string) int {
	var quote byte
	escaped := false
	depth := 1
	for i := 2; i < len(part); i++ {
		ch := part[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == '(' {
			depth++
			continue
		}
		if ch == ')' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func appendPayloadPathPart(path, part string) string {
	if path == "" {
		return part
	}
	if part == "" {
		return path
	}
	return path + "." + part
}

func payloadValueAtPath(payload []byte, path string) gjson.Result {
	if path == "" {
		return gjson.ParseBytes(payload)
	}
	return gjson.GetBytes(payload, path)
}

func payloadQueryMatches(item gjson.Result, query string) bool {
	for _, orPart := range splitPayloadLogical(query, "||") {
		if payloadQueryAndMatches(item, orPart) {
			return true
		}
	}
	return false
}

func payloadQueryAndMatches(item gjson.Result, query string) bool {
	parts := splitPayloadLogical(query, "&&")
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if !payloadQueryTermMatches(item, part) {
			return false
		}
	}
	return true
}

func splitPayloadLogical(query, operator string) []string {
	var parts []string
	start := 0
	var quote byte
	escaped := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if strings.HasPrefix(query[i:], operator) {
			parts = append(parts, strings.TrimSpace(query[start:i]))
			i += len(operator) - 1
			start = i + 1
		}
	}
	parts = append(parts, strings.TrimSpace(query[start:]))
	return parts
}

func payloadQueryTermMatches(item gjson.Result, term string) bool {
	term = strings.TrimSpace(term)
	if term == "" || item.Raw == "" {
		return false
	}
	wrapped := make([]byte, 0, len(item.Raw)+2)
	wrapped = append(wrapped, '[')
	wrapped = append(wrapped, item.Raw...)
	wrapped = append(wrapped, ']')
	return gjson.GetBytes(wrapped, "#("+term+")").Exists()
}

func removeToolTypeFromPayloadWithRoot(payload []byte, root string, toolType string) []byte {
	if len(payload) == 0 {
		return payload
	}
	toolType = strings.TrimSpace(toolType)
	if toolType == "" {
		return payload
	}
	toolsPath := buildPayloadPath(root, "tools")
	return removeToolTypeFromToolsArray(payload, toolsPath, toolType)
}

func removeToolChoiceFromPayloadWithRoot(payload []byte, root string, toolType string) []byte {
	if len(payload) == 0 {
		return payload
	}
	toolType = strings.TrimSpace(toolType)
	if toolType == "" {
		return payload
	}
	toolChoicePath := buildPayloadPath(root, "tool_choice")
	return removeToolChoiceFromPayload(payload, toolChoicePath, toolType)
}

func removeToolChoiceFromPayload(payload []byte, toolChoicePath string, toolType string) []byte {
	choice := gjson.GetBytes(payload, toolChoicePath)
	if !choice.Exists() {
		return payload
	}
	if choice.Type == gjson.String {
		if strings.EqualFold(strings.TrimSpace(choice.String()), toolType) {
			updated, errDel := sjson.DeleteBytes(payload, toolChoicePath)
			if errDel == nil {
				return updated
			}
		}
		return payload
	}
	if choice.Type != gjson.JSON {
		return payload
	}
	choiceType := strings.TrimSpace(choice.Get("type").String())
	if strings.EqualFold(choiceType, toolType) {
		updated, errDel := sjson.DeleteBytes(payload, toolChoicePath)
		if errDel == nil {
			return updated
		}
		return payload
	}
	if strings.EqualFold(choiceType, "tool") {
		name := strings.TrimSpace(choice.Get("name").String())
		if strings.EqualFold(name, toolType) {
			updated, errDel := sjson.DeleteBytes(payload, toolChoicePath)
			if errDel == nil {
				return updated
			}
		}
	}
	return payload
}

func removeToolTypeFromToolsArray(payload []byte, toolsPath string, toolType string) []byte {
	tools := gjson.GetBytes(payload, toolsPath)
	if !tools.Exists() || !tools.IsArray() {
		return payload
	}
	toolItems := tools.Array()
	removed := false
	for _, tool := range toolItems {
		if tool.Get("type").String() == toolType {
			removed = true
			break
		}
	}
	if !removed {
		return payload
	}
	filtered := make([][]byte, 0, len(toolItems))
	for _, tool := range toolItems {
		if tool.Get("type").String() != toolType {
			filtered = append(filtered, []byte(tool.Raw))
		}
	}
	updated, errSet := sjson.SetRawBytes(payload, toolsPath, executorhelps.JoinRawJSONArray(filtered))
	if errSet != nil {
		return payload
	}
	return updated
}

func setPayloadValueIfDifferent(payload []byte, path string, value any) []byte {
	updated, _ := setPayloadValueIfDifferentTracked(payload, path, value)
	return updated
}

func setPayloadValueIfDifferentTracked(payload []byte, path string, value any) ([]byte, bool) {
	current := gjson.GetBytes(payload, path)
	switch typed := value.(type) {
	case string:
		if current.Type == gjson.String && current.String() == typed {
			return payload, true
		}
	case bool:
		if typed && current.Type == gjson.True || !typed && current.Type == gjson.False {
			return payload, true
		}
	case nil:
		if current.Raw == "null" {
			return payload, true
		}
	default:
		expectedJSON, errSet := sjson.SetBytes([]byte(`{}`), "value", value)
		if errSet != nil {
			return payload, false
		}
		expected := gjson.GetBytes(expectedJSON, "value")
		if expected.Raw == "" {
			return payload, false
		}
		if len(current.Indexes) == 0 && current.Raw == expected.Raw {
			return payload, true
		}
		updated, errSet := sjson.SetRawBytes(payload, path, []byte(expected.Raw))
		if errSet != nil {
			return payload, false
		}
		return updated, true
	}
	updated, errSet := sjson.SetBytes(payload, path, value)
	if errSet != nil {
		return payload, false
	}
	return updated, true
}

func setPayloadRawValueIfDifferentTracked(payload []byte, path string, value []byte) ([]byte, bool) {
	current := gjson.GetBytes(payload, path)
	if current.Exists() && len(current.Indexes) == 0 && current.Raw == string(value) {
		return payload, true
	}
	updated, errSet := sjson.SetRawBytes(payload, path, value)
	if errSet != nil {
		return payload, false
	}
	return updated, true
}

func payloadRawValue(value any) ([]byte, bool) {
	if value == nil {
		return nil, false
	}
	switch typed := value.(type) {
	case string:
		return []byte(typed), true
	case []byte:
		return typed, true
	default:
		raw, errMarshal := json.Marshal(typed)
		if errMarshal != nil {
			return nil, false
		}
		return raw, true
	}
}

func translateRequestPairWithThinking(
	ctx context.Context,
	cfg *config.Config,
	req *cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	to sdktranslator.Format,
	baseModel, provider string,
	stream, isCompat bool,
) (original, body []byte, err error) {
	from := opts.SourceFormat
	originalPayload := originalRequestPayload(*req, opts)
	original, body, err = executorhelps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		ctx, opts.Headers, cfg, from, to, baseModel, originalPayload, req.Payload, stream, isCompat, req,
	)
	if err != nil {
		return nil, nil, err
	}
	body, err = executorhelps.ApplyThinkingWithSourcePayload(
		body, req.Payload, originalPayload, req.Model, from.String(), to.String(), provider, *req,
	)
	return original, body, err
}

func translateOpenAIChatRequestPair(
	ctx context.Context,
	cfg *config.Config,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	model string,
	stream bool,
) ([]byte, []byte, error) {
	return executorhelps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(
		ctx, opts.Headers, cfg, opts.SourceFormat, sdktranslator.FormatOpenAI, model,
		originalRequestPayload(req, opts), req.Payload, stream, executorhelps.APIKeyModelIsCompat(req),
	)
}

func applyOpenAIChatPayloadConfig(
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	req *cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	baseModel, provider string,
	body, originalTranslated []byte,
) ([]byte, error) {
	body = applyPayloadConfigWithRequest(
		cfg, baseModel, sdktranslator.FormatOpenAI.String(), opts.SourceFormat.String(), "", body, originalTranslated,
		payloadRequestedModel(opts, req.Model), payloadRequestPath(opts), opts.Headers, provider,
	)
	if err := bindFinalModelContext(req, auth, opts, gjson.GetBytes(body, "model").String()); err != nil {
		return nil, err
	}
	return body, nil
}

func prepareOpenAIChatCountPayload(
	ctx context.Context,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	req *cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	baseModel, provider string,
) ([]byte, error) {
	original, body, err := translateOpenAIChatRequestPair(ctx, cfg, *req, opts, baseModel, false)
	if err != nil {
		return nil, err
	}
	return applyOpenAIChatPayloadConfig(cfg, auth, req, opts, baseModel, provider, body, original)
}

func prepareNonCompactRequest(req cliproxyexecutor.Request, opts *cliproxyexecutor.Options) error {
	opts.OriginalRequest = originalRequestPayload(req, *opts)
	if opts.Alt == "responses/compact" {
		return statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	return nil
}

func originalRequestPayload(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) []byte {
	if len(opts.OriginalRequest) > 0 {
		return opts.OriginalRequest
	}
	return req.Payload
}

func payloadRequestedModel(opts cliproxyexecutor.Options, fallback string) string {
	fallback = strings.TrimSpace(fallback)
	if len(opts.Metadata) == 0 {
		return fallback
	}
	raw, ok := opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey]
	if !ok || raw == nil {
		return fallback
	}
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return fallback
		}
		return strings.TrimSpace(v)
	case []byte:
		if len(v) == 0 {
			return fallback
		}
		trimmed := strings.TrimSpace(string(v))
		if trimmed == "" {
			return fallback
		}
		return trimmed
	default:
		return fallback
	}
}

func payloadRequestPath(opts cliproxyexecutor.Options) string {
	if len(opts.Metadata) == 0 {
		return ""
	}
	raw, ok := opts.Metadata[cliproxyexecutor.RequestPathMetadataKey]
	if !ok || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case []byte:
		return strings.TrimSpace(string(v))
	default:
		return ""
	}
}

// matchModelPattern performs simple wildcard matching where '*' matches zero or more characters.
// Examples:
//
//	"*-5" matches "gpt-5"
//	"gpt-*" matches "gpt-5" and "gpt-4"
//	"gemini-*-pro" matches "gemini-2.5-pro" and "gemini-3-pro".
func matchModelPattern(pattern, model string) bool {
	pattern = strings.TrimSpace(pattern)
	model = strings.TrimSpace(model)
	if pattern == "" {
		return false
	}
	if pattern == "*" {
		return true
	}
	// Iterative glob-style matcher supporting only '*' wildcard.
	pi, si := 0, 0
	starIdx := -1
	matchIdx := 0
	for si < len(model) {
		if pi < len(pattern) && (pattern[pi] == model[si]) {
			pi++
			si++
			continue
		}
		if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
			continue
		}
		if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
			continue
		}
		return false
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

const defaultClaudeMaxTokens = 1024

func maxTokensByModel(model string) int64 {
	model = strings.TrimSpace(model)
	if model == "" {
		return defaultClaudeMaxTokens
	}
	if info := registry.LookupModelInfo(model, "claude"); info != nil && info.MaxCompletionTokens > 0 {
		return int64(info.MaxCompletionTokens)
	}
	return defaultClaudeMaxTokens
}

func capMaxTokens(body []byte, model string) []byte {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return body
	}
	providers := registry.GetGlobalRegistry().GetModelProviders(strings.TrimSpace(model))
	isRegisteredClaude := false
	for _, provider := range providers {
		if strings.EqualFold(provider, "claude") {
			isRegisteredClaude = true
			break
		}
	}
	if !isRegisteredClaude {
		return body
	}
	if gjson.GetBytes(body, "max_tokens").Exists() {
		return body
	}
	out, err := sjson.SetBytes(body, "max_tokens", maxTokensByModel(model))
	if err != nil {
		return body
	}
	return out
}

// normalizeVertexToolParts applies Vertex-specific ordering and ID rules to translated tool history.
func normalizeVertexToolParts(payload []byte, sourceFormat string, reorderResults bool) []byte {
	stripIDs := false
	switch strings.ToLower(strings.TrimSpace(sourceFormat)) {
	case "openai", "openai-response":
		stripIDs = true
	case "claude":
	default:
		return payload
	}
	if !stripIDs && !reorderResults {
		return payload
	}
	contents := util.GetGJSONBytesNoCopy(payload, "contents")
	if !contents.IsArray() {
		return payload
	}
	var contentItems [][]byte
	contents.ForEach(
		func(contentIndex, content gjson.Result) bool {
			parts := content.Get("parts")
			if !parts.IsArray() {
				if contentItems != nil {
					contentItems = append(contentItems, []byte(content.Raw))
				}
				return true
			}
			paths := [...]string{"functionCall.id", "functionResponse.id", "function_call.id", "function_response.id"}
			checkOrder := reorderResults && content.Get("role").Str == "user"
			hasIDs, sawResponse, hasLateUserPart := false, false, false
			parts.ForEach(
				func(_, part gjson.Result) bool {
					if stripIDs && !hasIDs {
						for _, path := range paths {
							if part.Get(path).Exists() {
								hasIDs = true
								break
							}
						}
					}
					if checkOrder {
						if part.Get("functionResponse").IsObject() || part.Get("function_response").IsObject() {
							sawResponse = true
						} else if sawResponse {
							hasLateUserPart = true
						}
					}
					return !(hasIDs && (!checkOrder || hasLateUserPart))
				},
			)
			contentJSON := []byte(content.Raw)
			if hasIDs || hasLateUserPart {
				partItems := make([][]byte, 0, int(parts.Get("#").Int()))
				var responseItems [][]byte
				parts.ForEach(
					func(_, part gjson.Result) bool {
						partJSON := []byte(part.Raw)
						if hasIDs {
							for _, path := range paths {
								if part.Get(path).Exists() {
									partJSON, _ = sjson.DeleteBytes(partJSON, path)
								}
							}
						}
						if hasLateUserPart &&
							(part.Get("functionResponse").IsObject() || part.Get("function_response").IsObject()) {
							responseItems = append(responseItems, partJSON)
						} else {
							partItems = append(partItems, partJSON)
						}
						return true
					},
				)
				contentJSON, _ = sjson.SetRawBytes(
					contentJSON,
					"parts",
					executorhelps.JoinRawJSONArray(append(partItems, responseItems...)),
				)
				if contentItems == nil {
					contentItems = make([][]byte, 0, int(contents.Get("#").Int()))
					contents.ForEach(
						func(index, preceding gjson.Result) bool {
							if index.Int() >= contentIndex.Int() {
								return false
							}
							contentItems = append(contentItems, []byte(preceding.Raw))
							return true
						},
					)
				}
			}
			if contentItems != nil {
				contentItems = append(contentItems, contentJSON)
			}
			return true
		},
	)
	if contentItems == nil {
		return payload
	}
	updated, err := sjson.SetRawBytes(payload, "contents", executorhelps.JoinRawJSONArray(contentItems))
	if err != nil {
		return payload
	}
	return updated
}
