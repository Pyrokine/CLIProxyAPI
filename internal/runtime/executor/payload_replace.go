package executor

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func replacePayloadText(
	payload []byte, protocol, root string, rule *config.PayloadReplaceRule, ruleIndex int, markTouched func(string),
) []byte {
	type step struct {
		from, to string
		pattern  *regexp.Regexp
	}
	steps := make([]step, 0, len(rule.Replacements))
	for i, replacement := range rule.Replacements {
		from, to, isRegex, err := replacement.Resolve()
		if err != nil {
			log.Warnf("payload.replace rule %d skipped: invalid replacement %d", ruleIndex+1, i+1)
			return payload
		}
		value := step{from: from, to: to}
		if isRegex {
			value.pattern, err = regexp.Compile(from)
			if from == "" || err != nil {
				log.Warnf("payload.replace rule %d replacement %d skipped: invalid regex", ruleIndex+1, i+1)
				continue
			}
		}
		steps = append(steps, value)
	}
	if len(steps) == 0 {
		return payload
	}

	type change struct{ path, text string }
	var changes []change
	seen := make(map[string]struct{})
	claudeSystem := ""
	if strings.EqualFold(protocol, "claude") {
		claudeSystem = buildPayloadPath(root, "system")
	}
	collect := func(path string, node gjson.Result) {
		if path == "" || node.Type != gjson.String {
			return
		}
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		original := node.String()
		protectClaudeBilling := claudeSystem != "" && (path == claudeSystem || strings.HasPrefix(
			path, claudeSystem+".",
		))
		if protectClaudeBilling && strings.HasPrefix(strings.TrimSpace(original), "x-anthropic-billing-header:") {
			return
		}
		text := original
		for _, replacement := range steps {
			if replacement.pattern != nil {
				text = replacement.pattern.ReplaceAllString(text, replacement.to)
			} else {
				text = strings.ReplaceAll(text, replacement.from, replacement.to)
			}
		}
		if text != original && (!protectClaudeBilling || !strings.HasPrefix(
			strings.TrimSpace(text), "x-anthropic-billing-header:",
		)) {
			changes = append(changes, change{path, text})
		}
	}

	if len(rule.Target.Paths) != 0 {
		snapshot := gjson.ParseBytes(payload)
		for _, path := range rule.Target.Paths {
			parts := splitPayloadRulePath(buildPayloadPath(root, path))
			visitPayloadTextPath(snapshot, "", parts, collect)
		}
	} else {
		visitPayloadRoleText(payload, protocol, root, rule.Target, collect)
	}
	for _, change := range changes {
		updated, err := sjson.SetBytes(payload, change.path, change.text)
		if err != nil {
			log.Warnf("payload.replace rule %d could not update a selected string", ruleIndex+1)
			continue
		}
		payload = updated
		markTouched(change.path)
	}
	return payload
}

// Resolve selectors against the original document; writes use only concrete paths.
func visitPayloadTextPath(node gjson.Result, path string, parts []string, visit func(string, gjson.Result)) bool {
	if len(parts) == 0 {
		if node.Type != gjson.String {
			return false
		}
		visit(path, node)
		return true
	}
	part, rest := parts[0], parts[1:]
	if part == "@this" {
		return visitPayloadTextPath(node, path, rest, visit)
	}
	if suffix := "|@this"; strings.HasSuffix(part, suffix) {
		part = strings.TrimSuffix(part, suffix)
	}
	if node.IsArray() {
		query, all, filtered := parsePayloadQueryPathPart(part)
		if filtered || part == "#" {
			found := false
			node.ForEach(
				func(index, item gjson.Result) bool {
					if filtered && !payloadQueryMatches(item, query) {
						return true
					}
					found = visitPayloadTextPath(
						item, appendPayloadPathPart(path, index.String()), rest, visit,
					) || found
					return !filtered || all
				},
			)
			return found
		}
		if index, err := strconv.Atoi(part); err == nil && index >= 0 && part == strconv.Itoa(index) {
			return visitPayloadTextPath(node.Get(part), appendPayloadPathPart(path, part), rest, visit)
		}
		return false
	}
	if !node.IsObject() {
		return false
	}
	literal, pattern, ok := payloadReplacePathKey(part)
	if !ok {
		return false
	}
	found := false
	node.ForEach(
		func(key, child gjson.Result) bool {
			name := key.String()
			if (pattern == nil && name != literal) || (pattern != nil && !pattern.MatchString(name)) {
				return true
			}
			if payloadReplaceProtectedKey(name) {
				return pattern != nil
			}
			segment := payloadReplaceEscapedKey.Replace(name)
			if _, err := strconv.Atoi(name); err == nil {
				segment = ":" + segment
			}
			found = visitPayloadTextPath(child, appendPayloadPathPart(path, segment), rest, visit)
			return !found && pattern != nil
		},
	)
	return found
}

func payloadReplaceProtectedKey(name string) bool {
	switch strings.ToLower(name) {
	case "authorization", "proxy-authorization", "api_key", "api-key", "apikey", "x-api-key",
		"access_token", "accesstoken", "refresh_token", "refreshtoken", "id_token",
		"signature", "thoughtsignature", "thought_signature", "encrypted_content", "encryptedcontent", "cch",
		"model", "type", "role", "id", "user_id", "session_id", "thread_id", "request_id", "response_id",
		"previous_message_id", "previous_response_id", "call_id", "tool_call_id", "tool_use_id",
		"client_metadata", "diagnostics":
		return true
	default:
		return false
	}
}

var payloadReplaceEscapedKey = strings.NewReplacer(
	`\`, `\\`, `.`, `\.`, `*`, `\*`, `?`, `\?`,
	`|`, `\|`, `#`, `\#`, `@`, `\@`, `:`, `\:`, `[`, `\[`, `{`, `\{`,
)

func payloadReplacePathKey(part string) (string, *regexp.Regexp, bool) {
	if part == "" {
		return "", nil, false
	}
	var literal, expression strings.Builder
	expression.WriteString(`\A(?s:`)
	wildcard, escaped := false, false
	for _, char := range part {
		switch {
		case escaped:
			escaped = false
		case char == '\\':
			escaped = true
			continue
		case char == '*' || char == '?':
			wildcard = true
			expression.WriteByte('.')
			if char == '*' {
				expression.WriteByte('*')
			}
			continue
		case char == '|' || char == '#' || char == '@' || char == '[' || char == '{':
			return "", nil, false
		}
		literal.WriteRune(char)
		expression.WriteString(regexp.QuoteMeta(string(char)))
	}
	if escaped {
		return "", nil, false
	}
	if !wildcard {
		return literal.String(), nil, true
	}
	expression.WriteString(`)\z`)
	pattern, err := regexp.Compile(expression.String())
	return "", pattern, err == nil
}

func visitPayloadRoleText(
	payload []byte, protocol, root string, target config.PayloadReplaceTarget, visit func(string, gjson.Result),
) {
	if target.Role != "system" && target.Role != "developer" && target.Role != "user" {
		return
	}
	var messages, system string
	gemini, responses := false, false
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "openai":
		messages = "messages"
	case "claude":
		messages, system = "messages", "system"
	case "codex", "responses", "response", "openai-response", "openai-responses", "meta":
		messages, system, responses = "input", "instructions", true
	case "gemini", "antigravity":
		messages, system, gemini = "contents", "systemInstruction", true
		if !gjson.GetBytes(payload, buildPayloadPath(root, system)).Exists() {
			system = "system_instruction"
		}
	default:
		return
	}
	content := func(path string, value gjson.Result) {
		if gemini {
			path += ".parts"
			value = value.Get("parts")
		}
		if !gemini && value.Type == gjson.String {
			visit(path, value)
			return
		}
		if !value.IsArray() {
			return
		}
		value.ForEach(
			func(index, block gjson.Result) bool {
				typ := block.Get("type").String()
				if block.Get("thought").Bool() ||
					(gemini && (block.Get("functionCall").Exists() || block.Get("functionResponse").Exists())) {
					return true
				}
				if gemini || typ == "text" || (responses && typ == "input_text") {
					visit(path+"."+index.String()+".text", block.Get("text"))
				}
				return true
			},
		)
	}
	position := 0
	selected := func() bool {
		position++
		return target.All || slices.Contains(target.Positions, position)
	}
	if target.Role == "system" && system != "" {
		path := buildPayloadPath(root, system)
		if item := gjson.GetBytes(payload, path); item.Exists() && selected() {
			content(path, item)
		}
	}
	path := buildPayloadPath(root, messages)
	items := gjson.GetBytes(payload, path)
	if responses && items.Type == gjson.String && target.Role == "user" && selected() {
		visit(path, items)
		return
	}
	if !items.IsArray() {
		return
	}
	items.ForEach(
		func(index, item gjson.Result) bool {
			if item.Get("role").String() != target.Role {
				return true
			}
			if typ := item.Get("type"); responses && typ.Exists() && typ.String() != "message" {
				return true
			}
			if selected() {
				itemPath := path + "." + index.String()
				if gemini {
					content(itemPath, item)
				} else {
					content(itemPath+".content", item.Get("content"))
				}
			}
			return true
		},
	)
}
