package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const copilotGrokSearchName = "tool_search_tool"

type copilotGrokTool struct {
	kind      common.ResponsesToolKind
	namespace string
	name      string
}

type copilotGrokCall struct {
	ref         copilotGrokTool
	id          string
	callID      string
	decoder     common.ResponsesPatchInput
	input       string
	pendingDone bool
	closed      bool
	incomplete  bool
}

type copilotGrok struct {
	identity       *common.ResponsesToolIdentity
	patches        map[string]string
	names          map[copilotGrokTool]string
	functions      map[string]copilotGrokTool
	calls          map[string]*copilotGrokCall
	earlyReasoning map[string]string
	reasoningBytes int
	hostedSearch   bool
	sequenceOffset int64
}

func copilotGrokRef(declaration common.ResponsesToolDeclaration) copilotGrokTool {
	if declaration.Kind == common.ResponsesClientToolSearch {
		return copilotGrokTool{kind: declaration.Kind}
	}
	return copilotGrokTool{declaration.Kind, declaration.Namespace, declaration.Name}
}

func (g *copilotGrok) bind(ref copilotGrokTool) string {
	if name := g.names[ref]; name != "" {
		return name
	}
	base := ref.name
	switch {
	case ref.kind == common.ResponsesClientToolSearch:
		base = copilotGrokSearchName
	case ref.namespace != "":
		base = strings.TrimSuffix(strings.TrimPrefix(ref.namespace, "mcp__"), "__") + "-" + ref.name
	case strings.HasPrefix(base, "mcp__"):
		if server, tool, found := strings.Cut(strings.TrimPrefix(base, "mcp__"), "__"); found {
			base = server + "-" + tool
		}
	case g.hostedSearch && base == "web_search":
		base = "clientfn_web_search"
	}
	name := base
	for suffix := 1; ; suffix++ {
		if _, taken := g.functions[name]; !taken {
			break
		}
		name = base + "_" + strconv.Itoa(suffix)
	}
	g.names[ref], g.functions[name] = name, ref
	return name
}

func validateCopilotGrokTools(tools gjson.Result, nested bool) error {
	if tools.Exists() && tools.Type != gjson.Null && !tools.IsArray() {
		return copilotRequestError(http.StatusBadRequest, "copilot: Grok tools must be an array")
	}
	for _, tool := range tools.Array() {
		switch strings.TrimSpace(tool.Get("type").String()) {
		case "", "function", "custom":
			name := tool.Get("name")
			if !name.Exists() {
				name = tool.Get("function.name")
			}
			if name.Type != gjson.String || strings.TrimSpace(name.Str) == "" {
				return copilotRequestError(http.StatusBadRequest, "copilot: Grok tool name is required")
			}
		case "namespace":
			children := tool.Get("tools")
			if !children.IsArray() {
				children = tool.Get("children")
			}
			if err := validateCopilotGrokTools(children, true); err != nil {
				return err
			}
		case "tool_search":
			if !nested && tool.Get("execution").Str == "client" {
				continue
			}
			return copilotRequestError(http.StatusBadRequest, "copilot: Grok supports client tool search")
		case "web_search":
			if !nested && len(tool.Map()) == 1 {
				continue
			}
			return copilotRequestError(
				http.StatusBadRequest, "copilot: Grok cannot preserve hosted web search restrictions",
			)
		default:
			return copilotRequestError(http.StatusBadRequest, "copilot: unsupported hosted Grok tool")
		}
	}
	return nil
}

func copilotGrokUnsupportedTool(d common.ResponsesToolDeclaration) bool {
	if d.Kind != common.ResponsesFunctionTool {
		return false
	}
	ns := strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(d.Namespace), "mcp__"), "__")
	name := strings.ToLower(d.Name)
	return common.IsDevinCodexAppAutomationUpdate(d.Namespace, d.Name) ||
		ns == "codex_app" && name == "automation_update" ||
		ns == "" && (name == "codex_app__automation_update" || name == "codex_app-automation_update")
}

func prepareCopilotGrok(body []byte) ([]byte, *copilotGrok, error) {
	if err := validateCopilotGrokTools(gjson.GetBytes(body, "tools"), false); err != nil {
		return nil, nil, err
	}
	if extra := gjson.GetBytes(body, "additional_tools"); extra.IsArray() {
		items := gjson.GetBytes(body, "input").Array()
		if !gjson.GetBytes(body, "input").IsArray() {
			return nil, nil, copilotRequestError(
				http.StatusBadRequest, "copilot: additional tools require an input array",
			)
		}
		items = append(items, gjson.Parse(`{"type":"additional_tools","tools":`+extra.Raw+`}`))
		raw := make([]json.RawMessage, 0, len(items))
		for _, item := range items {
			raw = append(raw, json.RawMessage(item.Raw))
		}
		var err error
		body, err = sjson.SetBytes(body, "input", raw)
		if err != nil {
			return nil, nil, err
		}
		body, err = sjson.DeleteBytes(body, "additional_tools")
		if err != nil {
			return nil, nil, err
		}
	}
	g := &copilotGrok{
		patches: make(map[string]string),
		names:   make(map[copilotGrokTool]string), functions: make(map[string]copilotGrokTool),
		calls: make(map[string]*copilotGrokCall), earlyReasoning: make(map[string]string),
	}
	identityBody := body
	for index, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").Str == "additional_tools" || item.Get("type").Str == "tool_search_output" {
			if err := validateCopilotGrokTools(item.Get("tools"), true); err != nil {
				return nil, nil, err
			}
		}
		if item.Get("type").Str != "tool_search_output" || !common.IsResponsesClientToolSearchHistory(item) {
			continue
		}
		discovered := []byte(`{"tools":` + item.Get("tools").Raw + `}`)
		if !gjson.GetBytes(discovered, "tools").IsArray() {
			continue
		}
		normalized, err := common.NormalizeResponsesPatchTools(discovered)
		if err != nil {
			return nil, nil, err
		}
		originals := common.NewResponsesToolIdentity(discovered)
		for _, declaration := range common.NewResponsesToolIdentity(normalized).Declarations() {
			original, lookupErr := originals.ResolveDeclaration(declaration.Name, declaration.Namespace)
			if lookupErr == nil && original.Kind == common.ResponsesCustomTool && original.Name == "apply_patch" {
				g.patches[declaration.Namespace+"\x00"+declaration.Raw] = original.Raw
			}
		}
		identityBody, err = sjson.SetRawBytes(
			identityBody, "input."+strconv.Itoa(index)+".tools", []byte(gjson.GetBytes(normalized, "tools").Raw),
		)
		if err != nil {
			return nil, nil, err
		}
	}
	g.identity = common.NewResponsesToolIdentityWithClientSearch(identityBody)
	active := g.identity.Declarations()
	for index, declaration := range active {
		active[index] = g.patchDeclaration(declaration)
	}
	var hosted []json.RawMessage
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		if tool.Get("type").Str != "web_search" {
			continue
		}
		if !g.hostedSearch {
			hosted = append(hosted, json.RawMessage(tool.Raw))
			g.hostedSearch = true
		}
	}
	all := common.NewResponsesToolIdentity(body).Declarations()
	all = append(all, active...)
	// Reserve literal functions before assigning namespace and discovery aliases.
	for _, declaration := range all {
		if declaration.Namespace == "" && declaration.Kind == common.ResponsesFunctionTool &&
			!strings.HasPrefix(declaration.Name, "mcp__") && !(g.hostedSearch && declaration.Name == "web_search") {
			g.bind(copilotGrokRef(declaration))
		}
	}
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").Str == "function_call" && item.Get("namespace").Str == "" && item.Get("name").Str != "" {
			g.bind(copilotGrokTool{common.ResponsesFunctionTool, "", item.Get("name").Str})
		}
	}
	for _, declaration := range all {
		g.bind(copilotGrokRef(declaration))
	}
	tools := append([]json.RawMessage{}, hosted...)
	for _, declaration := range active {
		if copilotGrokUnsupportedTool(declaration) {
			continue
		}
		tool, err := g.function(declaration)
		if err != nil {
			return nil, nil, err
		}
		tools = append(tools, json.RawMessage(tool))
	}
	var err error
	body, err = sjson.SetBytes(body, "tools", tools)
	if err != nil {
		return nil, nil, err
	}
	body, err = g.choice(body)
	if err != nil {
		return nil, nil, err
	}
	input := gjson.GetBytes(body, "input")
	if input.IsArray() {
		items := make([]json.RawMessage, 0, len(input.Array()))
		queries := make(map[string]string)
		for _, item := range input.Array() {
			if item.Get("type").Str == "tool_search_call" && common.IsResponsesClientToolSearchHistory(item) {
				arguments := item.Get("arguments")
				if arguments.Type == gjson.String {
					arguments = gjson.Parse(arguments.Str)
				}
				queries[common.ExtractResponsesCallID(item)] = arguments.Get("query").String()
			}
		}
		for index, item := range input.Array() {
			kind := item.Get("type").String()
			if kind == "additional_tools" {
				continue
			}
			raw := []byte(item.Raw)
			switch kind {
			case "custom_tool_call", "function_call":
				ref := copilotGrokTool{common.ResponsesFunctionTool, item.Get("namespace").Str, item.Get("name").Str}
				if kind == "custom_tool_call" {
					ref.kind = common.ResponsesCustomTool
				}
				if declaration, lookupErr := g.declaration(ref.name, ref.namespace); lookupErr == nil {
					ref = copilotGrokRef(declaration)
				} else if errors.Is(lookupErr, common.ErrResponsesToolNameAmbiguous) {
					return nil, nil, copilotRequestError(http.StatusBadRequest, "copilot: ambiguous Grok tool history")
				}
				if ref.name == "" || common.ExtractResponsesCallID(item) == "" {
					return nil, nil, copilotRequestError(http.StatusBadRequest, "copilot: invalid Grok tool history")
				}
				raw, err = sjson.SetBytes(raw, "name", g.bind(ref))
				if err == nil {
					raw, err = sjson.DeleteBytes(raw, "namespace")
				}
				if err == nil && kind == "custom_tool_call" {
					if item.Get("input").Type != gjson.String {
						return nil, nil, copilotRequestError(
							http.StatusBadRequest, "copilot: custom tool input must be a string",
						)
					}
					raw, err = sjson.SetBytes(raw, "type", "function_call")
					if err == nil {
						raw, err = sjson.SetBytes(
							raw, "arguments", common.WrapResponsesCustomToolInput(item.Get("input")),
						)
					}
					if err == nil {
						raw, err = sjson.DeleteBytes(raw, "input")
					}
				}
			case "custom_tool_call_output":
				raw, err = sjson.SetBytes(raw, "type", "function_call_output")
			case "tool_search_call", "tool_search_output":
				if !common.IsResponsesClientToolSearchHistory(item) {
					return nil, nil, copilotRequestError(
						http.StatusBadRequest, "copilot: Grok supports client tool search",
					)
				}
				callID := common.ExtractResponsesCallID(item)
				if callID == "" {
					return nil, nil, copilotRequestError(
						http.StatusBadRequest, "copilot: tool search call ID is required",
					)
				}
				if kind == "tool_search_call" {
					args := item.Get("arguments")
					if args.Type == gjson.String {
						args = gjson.Parse(args.Str)
					}
					if !args.IsObject() {
						return nil, nil, copilotRequestError(
							http.StatusBadRequest, "copilot: tool search arguments must be an object",
						)
					}
					raw, err = json.Marshal(
						map[string]any{
							"type": "function_call", "call_id": callID,
							"name":      g.bind(copilotGrokTool{kind: common.ResponsesClientToolSearch}),
							"arguments": args.Raw,
						},
					)
				} else {
					var names []string
					for _, name := range g.identity.DiscoveredToolNames(
						gjson.GetBytes(
							identityBody, "input."+strconv.Itoa(index)+".tools",
						),
					) {
						if declaration, lookupErr := g.declaration(name, ""); lookupErr == nil &&
							!copilotGrokUnsupportedTool(declaration) {
							names = append(names, g.bind(copilotGrokRef(declaration)))
						}
					}
					text := "Loaded tools: " + strings.Join(names, ", ")
					if len(names) == 0 {
						text = "No tools found matching " + strconv.Quote(queries[callID])
					}
					raw, err = json.Marshal(
						map[string]any{
							"type": "function_call_output", "call_id": callID, "output": text,
						},
					)
				}
			case "reasoning":
				if item.Get("content").Type == gjson.Null {
					raw, err = sjson.DeleteBytes(raw, "content")
				}
			}
			if err != nil {
				return nil, nil, err
			}
			items = append(items, json.RawMessage(raw))
		}
		body, err = sjson.SetBytes(body, "input", items)
	}
	return body, g, err
}

func (g *copilotGrok) patchDeclaration(declaration common.ResponsesToolDeclaration) common.ResponsesToolDeclaration {
	if raw := g.patches[declaration.Namespace+"\x00"+declaration.Raw]; raw != "" && declaration.FromToolSearch() {
		declaration.Kind, declaration.Raw = common.ResponsesCustomTool, raw
	}
	return declaration
}

func (g *copilotGrok) declaration(name, namespace string) (common.ResponsesToolDeclaration, error) {
	declaration, err := g.identity.ResolveDeclaration(name, namespace)
	return g.patchDeclaration(declaration), err
}

func (g *copilotGrok) function(declaration common.ResponsesToolDeclaration) ([]byte, error) {
	raw := gjson.Parse(declaration.Raw)
	parameters := raw.Get("parameters")
	if !parameters.Exists() {
		parameters = raw.Get("function.parameters")
	}
	description := raw.Get("description").String()
	if description == "" {
		description = raw.Get("function.description").String()
	}
	if declaration.Kind == common.ResponsesCustomTool {
		parameters = gjson.Parse(
			`{"type":"object","properties":{"input":{"type":"string"}},` +
				`"required":["input"],"additionalProperties":false}`,
		)
		if declaration.Name == "apply_patch" {
			body, err := common.NormalizeResponsesPatchTools([]byte(`{"tools":[` + declaration.Raw + `]}`))
			if err != nil {
				return nil, err
			}
			parameters = gjson.GetBytes(body, "tools.0.parameters")
			description = gjson.GetBytes(body, "tools.0.description").String()
		} else if grammar := raw.Get("format.definition").String(); grammar != "" {
			description = strings.TrimSpace(description + "\n\nInput grammar:\n" + grammar)
		}
	}
	if declaration.Kind == common.ResponsesClientToolSearch {
		description = "Search the client tool registry for capabilities needed by the current task."
		if !parameters.Exists() {
			parameters = gjson.Parse(
				`{"type":"object","properties":{"query":{"type":"string","minLength":1},` +
					`"limit":{"type":"integer","minimum":1,"maximum":20,"default":5}},"required":["query"]}`,
			)
		}
	}
	if !parameters.Exists() {
		parameters = gjson.Parse(`{"type":"object","properties":{}}`)
	}
	if !parameters.IsObject() {
		return nil, copilotRequestError(http.StatusBadRequest, "copilot: Grok function parameters must be an object")
	}
	var schema any
	decoder := json.NewDecoder(strings.NewReader(parameters.Raw))
	decoder.UseNumber()
	if err := decoder.Decode(&schema); err != nil {
		return nil, err
	}
	copilotGrokSchema(schema)
	tool := map[string]any{
		"type": "function", "name": g.names[copilotGrokRef(declaration)], "strict": false, "parameters": schema,
	}
	if description != "" {
		tool["description"] = description
	}
	if strict := raw.Get("strict"); strict.Type == gjson.True || strict.Type == gjson.False {
		tool["strict"] = strict.Bool()
	}
	return json.Marshal(tool)
}

func copilotGrokSchema(value any) {
	node, ok := value.(map[string]any)
	if !ok {
		return
	}
	var hints []string
	for _, key := range []string{
		"minLength", "maxLength", "pattern", "format", "minimum", "maximum", "multipleOf", "exclusiveMinimum",
		"exclusiveMaximum", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties",
	} {
		if constraint, found := node[key]; found {
			encoded, err := json.Marshal(constraint)
			if err == nil {
				hints = append(hints, key+": "+string(encoded))
			}
			delete(node, key)
		}
	}
	if len(hints) > 0 {
		description, _ := node["description"].(string)
		node["description"] = strings.TrimSpace(description + "\n\n{" + strings.Join(hints, ", ") + "}")
	}
	for key, child := range node {
		switch key {
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
			if properties, ok := child.(map[string]any); ok {
				for _, schema := range properties {
					copilotGrokSchema(schema)
				}
			}
		case "items", "prefixItems", "allOf", "anyOf", "oneOf",
			"additionalProperties", "contains", "not", "if", "then", "else":
			if list, ok := child.([]any); ok {
				for _, schema := range list {
					copilotGrokSchema(schema)
				}
			} else {
				copilotGrokSchema(child)
			}
		}
	}
}

func (g *copilotGrok) choice(body []byte) ([]byte, error) {
	choice := gjson.GetBytes(body, "tool_choice")
	if !choice.IsObject() {
		return body, validateCopilotGrokRequired(body)
	}
	resolve := func(selector gjson.Result) string {
		kind := selector.Get("type").String()
		if kind == "tool_search" {
			return g.names[copilotGrokTool{kind: common.ResponsesClientToolSearch}]
		}
		name, namespace := selector.Get("name").String(), selector.Get("namespace").String()
		for _, field := range []string{"function", "custom"} {
			if nested := selector.Get(field); nested.IsObject() {
				if name == "" {
					name = nested.Get("name").String()
				}
				if namespace == "" {
					namespace = nested.Get("namespace").String()
				}
			}
		}
		declaration, err := g.declaration(name, namespace)
		if err != nil || copilotGrokUnsupportedTool(declaration) {
			return ""
		}
		return g.names[copilotGrokRef(declaration)]
	}
	kind := choice.Get("type").String()
	if kind != "allowed_tools" && kind != "web_search" {
		name := resolve(choice)
		if name == "" {
			return nil, copilotRequestError(http.StatusBadRequest, "copilot: required Grok tool is unavailable")
		}
		return sjson.SetBytes(body, "tool_choice", map[string]any{"type": "function", "name": name})
	}
	selectors := choice.Get("tools")
	if !selectors.IsArray() {
		selectors = choice.Get("allowed_tools.tools")
	}
	mode := choice.Get("mode").String()
	if mode == "" {
		mode = choice.Get("allowed_tools.mode").String()
	}
	if mode == "" {
		mode = "auto"
	}
	allowSearch := kind == "web_search"
	if allowSearch {
		mode = "required"
	}
	allowed, namespaces := make(map[string]bool), make(map[string]bool)
	for _, selector := range selectors.Array() {
		if selector.Get("type").Str == "namespace" {
			namespace := selector.Get("name").Str
			if namespace == "" {
				namespace = selector.Get("namespace").Str
			}
			namespaces[namespace] = namespace != ""
		} else if selector.Get("type").Str == "web_search" {
			allowSearch = true
		} else if name := resolve(selector); name != "" {
			allowed[name] = true
		}
	}
	var tools []json.RawMessage
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		name := tool.Get("name").Str
		if allowed[name] || namespaces[g.functions[name].namespace] ||
			allowSearch && tool.Get("type").Str == "web_search" {
			tools = append(tools, json.RawMessage(tool.Raw))
		}
	}
	if len(tools) == 0 && mode == "auto" {
		mode = "none"
	}
	body, err := sjson.SetBytes(body, "tools", tools)
	if err == nil {
		body, err = sjson.SetBytes(body, "tool_choice", mode)
	}
	if err == nil {
		err = validateCopilotGrokRequired(body)
	}
	return body, err
}

func validateCopilotGrokRequired(body []byte) error {
	choice := gjson.GetBytes(body, "tool_choice")
	tools := gjson.GetBytes(body, "tools").Array()
	missing := choice.Str == "required" && len(tools) == 0
	if choice.IsObject() && choice.Get("type").Str != "allowed_tools" {
		missing = !slices.ContainsFunc(
			tools, func(tool gjson.Result) bool {
				return tool.Get("type").Str == choice.Get("type").Str && tool.Get("name").Str == choice.Get("name").Str
			},
		)
	}
	if missing {
		return copilotRequestError(http.StatusBadRequest, "copilot: required Grok tool is unavailable")
	}
	return nil
}

func (call *copilotGrokCall) snapshot(arguments string, allowPartial bool) (string, bool, error) {
	var snapshot common.ResponsesPatchInput
	input, err := snapshot.Push(arguments)
	complete := gjson.Valid(arguments)
	if complete && err == nil {
		_, err = snapshot.Finish(arguments)
	}
	if err != nil || !complete && !allowPartial {
		return "", false, fmt.Errorf("copilot: invalid Grok custom tool arguments")
	}
	if suffix, ok := strings.CutPrefix(input, call.input); ok && (!call.closed || suffix == "") {
		call.input = input
		return suffix, complete, nil
	}
	if allowPartial && strings.HasPrefix(call.input, input) {
		return "", false, nil
	}
	return "", false, fmt.Errorf("copilot: conflicting Grok custom tool arguments")
}

func (g *copilotGrok) call(id string, index gjson.Result) (*copilotGrokCall, error) {
	byID, byIndex := g.calls[id], g.calls["#"+index.Raw]
	if byID != nil {
		if byIndex != nil && byID != byIndex {
			return nil, fmt.Errorf("copilot: conflicting Grok tool output index")
		}
		return byID, nil
	}
	if byIndex != nil && id != "" && byIndex.id != "" && id != byIndex.id {
		return nil, fmt.Errorf("copilot: conflicting Grok tool item IDs")
	}
	return byIndex, nil
}

func (g *copilotGrok) restore(data []byte) ([][]byte, error) {
	if g == nil {
		return [][]byte{data}, nil
	}
	if !copilotJSONObject(data) {
		return nil, fmt.Errorf("copilot: invalid Grok response object")
	}
	var err error
	set := func(path string, value any) {
		if err == nil {
			data, err = sjson.SetBytes(data, path, value)
		}
	}
	remove := func(path string) {
		if err == nil {
			data, err = sjson.DeleteBytes(data, path)
		}
	}
	if sequence := gjson.GetBytes(data, "sequence_number"); sequence.Type == gjson.Number && g.sequenceOffset != 0 {
		set("sequence_number", sequence.Int()+g.sequenceOffset)
	}
	root := gjson.ParseBytes(data)
	kind := root.Get("type").String()
	var before [][]byte
	emit := func(id string, index gjson.Result, kind, value string) {
		event := map[string]any{"type": "response.custom_tool_call_input." + kind}
		if id != "" {
			event["item_id"] = id
		}
		if index.Type == gjson.Number {
			event["output_index"] = index.Int()
		}
		if kind == "delta" {
			event["delta"] = value
		} else {
			event["input"] = value
		}
		callID := root.Get("call_id").String()
		if callID == "" {
			callID = root.Get("item.call_id").String()
		}
		if callID == "" {
			call := g.calls[id]
			if call == nil {
				call = g.calls["#"+index.Raw]
			}
			if call != nil {
				callID = call.callID
			}
		}
		if callID != "" {
			event["call_id"] = callID
		}
		if sequence := gjson.GetBytes(data, "sequence_number"); sequence.Type == gjson.Number {
			event["sequence_number"] = sequence.Int()
			set("sequence_number", sequence.Int()+1)
			g.sequenceOffset++
		}
		encoded, encodeErr := json.Marshal(event)
		if encodeErr != nil {
			err = encodeErr
			return
		}
		before = append(before, encoded)
	}
	restoreItem := func(path string, item, index gjson.Result, added bool) error {
		if !item.IsObject() {
			return fmt.Errorf("copilot: invalid Grok output item")
		}
		if item.Get("type").Str != "function_call" {
			return nil
		}
		ref, known := g.functions[item.Get("name").Str]
		if item.Get("name").Type != gjson.String || item.Get("name").Str == "" ||
			item.Get("arguments").Type != gjson.String || common.ExtractResponsesCallID(item) == "" {
			return fmt.Errorf("copilot: invalid Grok function call")
		}
		if !known {
			return nil
		}
		id := item.Get("id").String()
		call, lookupErr := g.call(id, index)
		if lookupErr != nil {
			return lookupErr
		}
		if call != nil && call.ref != ref {
			return fmt.Errorf("copilot: conflicting Grok tool identity")
		}
		if call == nil && (ref.kind == common.ResponsesCustomTool || ref.kind == common.ResponsesClientToolSearch) {
			call = &copilotGrokCall{
				ref: ref, id: strings.Clone(id), callID: strings.Clone(common.ExtractResponsesCallID(item)),
			}
			if id != "" {
				g.calls[id] = call
			}
			if index.Type == gjson.Number {
				g.calls["#"+index.Raw] = call
			}
		}
		if call != nil {
			if call.callID != common.ExtractResponsesCallID(item) {
				return fmt.Errorf("copilot: conflicting Grok call ID")
			}
			if call.id == "" && id != "" {
				call.id = strings.Clone(id)
				g.calls[id] = call
			}
		}
		if ref.kind == common.ResponsesClientToolSearch {
			set(path+".type", "tool_search_call")
			set(path+".execution", "client")
			remove(path + ".name")
			args := item.Get("arguments").String()
			if !gjson.Valid(args) || !gjson.Parse(args).IsObject() {
				if !(added && args == "") {
					return fmt.Errorf("copilot: Grok tool search arguments must be an object")
				}
				args = "{}"
			}
			if err == nil {
				data, err = sjson.SetRawBytes(data, path+".arguments", []byte(args))
			}
			if item.Get("status").Str == "" {
				status := "completed"
				if added {
					status = "in_progress"
				}
				set(path+".status", status)
			}
			return err
		}
		set(path+".name", ref.name)
		if ref.namespace != "" {
			set(path+".namespace", ref.namespace)
		} else {
			remove(path + ".namespace")
		}
		if ref.kind != common.ResponsesCustomTool {
			return err
		}
		if !added || item.Get("arguments").String() != "" {
			if item.Get("arguments").Type != gjson.String {
				return fmt.Errorf("copilot: Grok custom tool arguments must be a string")
			}
			tail, complete, snapshotErr := call.snapshot(
				item.Get("arguments").Str, item.Get("status").Str == "incomplete",
			)
			if snapshotErr != nil {
				return snapshotErr
			}
			call.incomplete = !complete
			if !complete && item.Get("status").Str != "incomplete" {
				return fmt.Errorf("copilot: unconfirmed incomplete Grok custom tool arguments")
			}
			if kind != "" && kind != "response" && tail != "" {
				emit(id, index, "delta", tail)
			}
		}
		if call.pendingDone {
			emit(id, index, "done", call.input)
			call.pendingDone = false
		}
		call.closed = !added
		set(path+".type", "custom_tool_call")
		set(path+".input", call.input)
		remove(path + ".arguments")
		return err
	}
	switch kind {
	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		call, lookupErr := g.call(root.Get("item_id").Str, root.Get("output_index"))
		if lookupErr != nil {
			return nil, lookupErr
		}
		if call == nil {
			break
		}
		if call.ref.kind == common.ResponsesClientToolSearch {
			return nil, nil
		}
		if call.ref.kind != common.ResponsesCustomTool {
			break
		}
		remove("name")
		if strings.HasSuffix(kind, ".delta") {
			if call.pendingDone || call.closed {
				return nil, fmt.Errorf("copilot: Grok arguments continued after completion")
			}
			delta, decodeErr := call.decoder.Push(root.Get("delta").String())
			if decodeErr != nil {
				return nil, decodeErr
			}
			call.input = call.decoder.Input()
			if delta == "" {
				return nil, nil
			}
			set("type", "response.custom_tool_call_input.delta")
			set("delta", delta)
		} else {
			tail, complete, snapshotErr := call.snapshot(root.Get("arguments").String(), true)
			if snapshotErr != nil {
				return nil, snapshotErr
			}
			remove("arguments")
			call.pendingDone = !complete
			if !complete {
				if tail == "" {
					return nil, nil
				}
				set("type", "response.custom_tool_call_input.delta")
				set("delta", tail)
			} else {
				if tail != "" {
					emit(call.id, root.Get("output_index"), "delta", tail)
				}
				set("type", "response.custom_tool_call_input.done")
				set("input", call.input)
				call.closed = true
			}
		}
	case "response.output_item.added", "response.output_item.done":
		item := root.Get("item")
		if kind == "response.output_item.done" && item.Get("type").Str == "reasoning" {
			id, encrypted := item.Get("id").Str, item.Get("encrypted_content").Str
			if id != "" && encrypted != "" && len(g.earlyReasoning) < copilotStoredItemCapacity &&
				g.reasoningBytes+len(id)+len(encrypted) <= copilotReplaySize {
				g.reasoningBytes += len(id) + len(encrypted) - len(g.earlyReasoning[id])
				g.earlyReasoning[strings.Clone(id)] = strings.Clone(encrypted)
			}
		}
		if itemErr := restoreItem(
			"item", item, root.Get("output_index"), kind == "response.output_item.added",
		); itemErr != nil {
			return nil, itemErr
		}
	case "", "response", "response.completed", "response.incomplete":
		path := "output"
		if strings.HasPrefix(kind, "response.") {
			path = "response.output"
		}
		if output := root.Get(path); !output.IsArray() {
			return nil, fmt.Errorf("copilot: Grok response output must be an array")
		}
		for index, item := range root.Get(path).Array() {
			if itemErr := restoreItem(
				path+"."+strconv.Itoa(index), item, gjson.Parse(strconv.Itoa(index)), false,
			); itemErr != nil {
				return nil, itemErr
			}
		}
		complete := kind == "response.completed" || kind == "" && root.Get("status").Str == "completed"
		for _, call := range g.calls {
			if call.pendingDone || complete && call.incomplete {
				return nil, fmt.Errorf("copilot: unconfirmed incomplete Grok custom tool arguments")
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return append(before, data), nil
}

func copilotGrokReasoning(body, source []byte, turn copilotReplayTurn) ([]byte, error) {
	var input []json.RawMessage
	restore := false
	for _, item := range gjson.GetBytes(source, "input").Array() {
		if item.Get("type").Str != "reasoning" {
			input = append(input, json.RawMessage(item.Raw))
			continue
		}
		cipher := item.Get("encrypted_content").String()
		if cipher == "" {
			continue
		}
		if turn.grokAmbiguous[cipher] || len(turn.grokReasoning[cipher]) == 0 ||
			!time.Now().Before(turn.grokReasoningExpiry[cipher]) {
			return nil, copilotRequestError(
				http.StatusBadRequest, "copilot: Grok reasoning is unavailable for this account and session",
			)
		}
		input = append(input, turn.grokReasoning[cipher])
		restore = true
	}
	if !restore {
		return body, nil
	}
	visible, err := copilotVisibleItems(gjson.GetBytes(source, "input").Array(), translator.FormatOpenAIResponse)
	if err != nil {
		return nil, err
	}
	current, err := copilotVisibleItems(gjson.GetBytes(body, "input").Array(), translator.FormatOpenAIResponse)
	if err != nil {
		return nil, err
	}
	if copilotCanonicalDigest(visible, translator.FormatOpenAIResponse) != copilotCanonicalDigest(
		current, translator.FormatOpenAIResponse,
	) {
		return nil, copilotRequestError(http.StatusBadRequest, "copilot: Grok reasoning history changed before replay")
	}
	return sjson.SetBytes(body, "input", input)
}

func copilotGrokSSEFrame(data []byte) []byte {
	kind := gjson.GetBytes(data, "type").String()
	if kind == "" {
		return encodeSSEDataFrame(data)
	}
	return fmt.Appendf(nil, "event: %s\ndata: %s\n\n", kind, data)
}

func copilotGrokReasoningEntries(g *copilotGrok, response []byte) (map[string]json.RawMessage, map[string]bool) {
	entries := make(map[string]json.RawMessage)
	ambiguous := make(map[string]bool)
	budget := copilotReplaySize
	for _, item := range gjson.GetBytes(response, "output").Array() {
		if item.Get("type").Str != "reasoning" || len(item.Raw) > budget {
			continue
		}
		if _, err := signature.InspectGrokEncryptedContent(item.Get("encrypted_content").String()); err != nil {
			continue
		}
		aliases := []string{item.Get("encrypted_content").String()}
		if g != nil {
			aliases = append(aliases, g.earlyReasoning[item.Get("id").Str])
		}
		for _, cipher := range aliases {
			if cipher == "" || ambiguous[cipher] {
				continue
			}
			if prior, exists := entries[cipher]; exists {
				if !bytes.Equal(prior, []byte(item.Raw)) {
					delete(entries, cipher)
					ambiguous[cipher] = true
				}
				continue
			}
			if len(entries)+len(ambiguous) >= copilotStoredItemCapacity || len(cipher)+len(item.Raw) > budget {
				continue
			}
			entries[strings.Clone(cipher)] = bytes.Clone([]byte(item.Raw))
			budget -= len(cipher) + len(item.Raw)
		}
	}
	return entries, ambiguous
}
