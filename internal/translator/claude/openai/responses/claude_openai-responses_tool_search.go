package responses

import (
	"context"
	"strconv"
	"strings"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type nativeToolSearchContextKey struct{}

type nativeToolSearchSnapshot struct {
	identity    *translatorcommon.ResponsesToolIdentity
	names       map[string]string
	name        string
	declaration []byte
}

// WithNativeToolSearch shares the selected attempt's tool identities with its response converter.
func WithNativeToolSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeToolSearchContextKey{}, new(nativeToolSearchSnapshot))
}

func nativeToolSearchFromContext(ctx context.Context) *nativeToolSearchSnapshot {
	if ctx == nil {
		return nil
	}
	snapshot, _ := ctx.Value(nativeToolSearchContextKey{}).(*nativeToolSearchSnapshot)
	return snapshot
}

// NativeToolSearchActive reports whether the translated request uses deferred search.
func NativeToolSearchActive(ctx context.Context) bool {
	snapshot := nativeToolSearchFromContext(ctx)
	return snapshot != nil && snapshot.name != ""
}

// ReconcileNativeToolSearch keeps response classification tied to the tool sent upstream.
func ReconcileNativeToolSearch(ctx context.Context, body []byte) {
	snapshot := nativeToolSearchFromContext(ctx)
	if snapshot == nil || snapshot.name == "" {
		return
	}
	declaration := gjson.ParseBytes(snapshot.declaration)
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		if tool.Get("name").String() == snapshot.name && !tool.Get("type").Exists() &&
			tool.Get("input_schema").Raw == declaration.Get("input_schema").Raw {
			return
		}
	}
	snapshot.name = ""
}

type nativeToolSearchHistory struct {
	calls   map[string]bool
	results map[string]gjson.Result
}

func prepareClaudeResponsesTools(ctx context.Context, raw []byte, root gjson.Result) (
	*translatorcommon.ResponsesToolIdentity, map[string]string, string, string, nativeToolSearchHistory,
) {
	snapshot := nativeToolSearchFromContext(ctx)
	if snapshot != nil {
		*snapshot = nativeToolSearchSnapshot{}
		history := collectNativeToolSearchHistory(root.Get("input").Array())
		identity := translatorcommon.NewResponsesToolIdentityWithClientSearch(
			raw, func(item gjson.Result) bool {
				result := history.results[nativeSearchCallID(item)]
				return result.Index == item.Index && result.Raw == item.Raw && !nativeSearchFailed(result)
			},
		)
		declarations := identity.Declarations()
		for _, declaration := range declarations {
			if declaration.Kind == translatorcommon.ResponsesClientToolSearch {
				names, searchName, anchorName := nativeSearchToolNames(root, identity, declarations)
				*snapshot = nativeToolSearchSnapshot{
					identity: identity, names: names, name: searchName,
					declaration: nativeSearchDeclaration(gjson.Parse(declaration.Raw), searchName),
				}
				return identity, names, searchName, anchorName, history
			}
		}
	}
	identity := translatorcommon.NewResponsesToolIdentity(raw)
	return identity, claudeResponsesFunctionNameMap(identity, root), "", "", nativeToolSearchHistory{}
}

func nativeSearchToolNames(
	root gjson.Result, identity *translatorcommon.ResponsesToolIdentity,
	declarations []translatorcommon.ResponsesToolDeclaration,
) (map[string]string, string, string) {
	var eagerNames []string
	for _, declaration := range declarations {
		if declaration.Kind != translatorcommon.ResponsesClientToolSearch && !declaration.FromToolSearch() {
			eagerNames = append(eagerNames, declaration.QualifiedName)
		}
	}
	names := util.ChatFunctionNameMap(eagerNames)
	if names == nil {
		names = make(map[string]string)
	}
	used := make(map[string]bool, len(names)+2)
	for _, wire := range names {
		used[wire] = true
	}
	reserveBuiltins := func(tools gjson.Result) {
		for _, tool := range tools.Array() {
			switch typ := strings.TrimSpace(tool.Get("type").String()); typ {
			case "", "function", "custom", "namespace", "tool_search":
				continue
			}
			for _, converted := range convertResponsesToolToClaudeTools(tool) {
				used[gjson.GetBytes(converted, "name").String()] = true
			}
		}
	}
	reserveBuiltins(root.Get("tools"))
	items := root.Get("input").Array()
	for _, item := range items {
		if item.Get("type").String() == "additional_tools" {
			reserveBuiltins(item.Get("tools"))
		}
	}
	reserve := func(base string) string {
		name := base
		for i := 2; used[name]; i++ {
			suffix := "_" + strconv.Itoa(i)
			name = base[:min(len(base), 64-len(suffix))] + suffix
		}
		used[name] = true
		return name
	}
	searchName := reserve("tool_search")
	// Keeping one hidden definition from the first request preserves the cached prefix.
	anchorName := reserve("tool_search_deferred_anchor")
	setName := func(name string) {
		if name != "" && names[name] == "" {
			names[name] = reserve(util.SanitizeClaudeFunctionName(name))
		}
	}
	for _, declaration := range declarations {
		if declaration.FromToolSearch() {
			setName(declaration.QualifiedName)
		}
	}
	for _, item := range items {
		if typ := item.Get("type").String(); typ == "function_call" || typ == "custom_tool_call" {
			setName(identity.ResolveName(item.Get("name").String(), item.Get("namespace").String()))
		}
	}
	return names, searchName, anchorName
}

func nativeSearchCallID(item gjson.Result) string {
	return strings.TrimSpace(item.Get("call_id").String())
}

func nativeSearchFailed(item gjson.Result) bool {
	status := strings.TrimSpace(item.Get("status").String())
	return status != "" && status != "completed"
}

func nativeSearchArguments(arguments gjson.Result) gjson.Result {
	if arguments.Type == gjson.String {
		arguments = gjson.Parse(arguments.String())
	}
	if !arguments.IsObject() || !gjson.Valid(arguments.Raw) || arguments.Get("query").Type != gjson.String {
		return gjson.Result{}
	}
	return arguments
}

func collectNativeToolSearchHistory(items []gjson.Result) nativeToolSearchHistory {
	history := nativeToolSearchHistory{calls: make(map[string]bool), results: make(map[string]gjson.Result)}
	ordinaryCalls := make(map[string]bool)
	for _, item := range items {
		if typ := item.Get("type").String(); typ == "function_call" || typ == "custom_tool_call" {
			ordinaryCalls[translatorcommon.ExtractResponsesCallID(item)] = true
		}
	}
	for _, item := range items {
		id := nativeSearchCallID(item)
		if id == "" || ordinaryCalls[id] || !translatorcommon.IsResponsesClientToolSearchHistory(item) {
			continue
		}
		switch item.Get("type").String() {
		case "tool_search_call":
			if !nativeSearchFailed(item) && nativeSearchArguments(item.Get("arguments")).Exists() {
				history.calls[id] = true
			}
		case "tool_search_output":
			if history.calls[id] && item.Get("tools").IsArray() {
				history.results[id] = item
			}
		}
	}
	return history
}

func nativeSearchDeclaration(tool gjson.Result, name string) []byte {
	const query = `{"type":"string","description":"Search query for deferred tools."}`
	schema := []byte(
		`{"type":"object","properties":{"query":` +
			query + `,"limit":{"type":"number"}},"required":["query"],"additionalProperties":false}`,
	)
	if parameters := tool.Get("parameters"); parameters.IsObject() {
		schema = util.NormalizeClaudeToolInputSchema([]byte(parameters.Raw))
		if gjson.GetBytes(schema, "properties.query.type").String() != "string" {
			schema, _ = sjson.SetRawBytes(schema, "properties.query", []byte(query))
		}
		if !gjson.GetBytes(schema, `required.#(=="query")`).Exists() {
			schema, _ = sjson.SetBytes(schema, "required.-1", "query")
		}
	}
	declaration := []byte(`{"name":"","description":"","input_schema":{}}`)
	declaration, _ = sjson.SetBytes(declaration, "name", name)
	declaration, _ = sjson.SetBytes(declaration, "description", responsesToolDescription(tool))
	declaration, _ = sjson.SetRawBytes(declaration, "input_schema", schema)
	return translatorcommon.AttachCacheControl(declaration, tool)
}

func nativeSearchResult(
	item gjson.Result,
	identity *translatorcommon.ResponsesToolIdentity,
	names map[string]string,
	callID string,
) []byte {
	result := []byte(`{"type":"tool_result","tool_use_id":"","content":"No matching tools were found."}`)
	result, _ = sjson.SetBytes(result, "tool_use_id", callID)
	if nativeSearchFailed(item) {
		result, _ = sjson.SetBytes(result, "content", "Tool search did not complete.")
		result, _ = sjson.SetBytes(result, "is_error", true)
		return translatorcommon.AttachCacheControl(result, item)
	}
	var refs [][]byte
	discovered := identity.DiscoveredToolNames(item.Get("tools"))
	for _, name := range discovered {
		if declaration, err := identity.ResolveDeclaration(name, ""); err == nil && declaration.FromToolSearch() {
			ref, _ := sjson.SetBytes([]byte(`{"type":"tool_reference","tool_name":""}`), "tool_name", names[name])
			refs = append(refs, ref)
		}
	}
	if len(refs) != 0 {
		result, _ = sjson.SetRawBytes(result, "content", translatorcommon.JoinRawArray(refs))
	} else if len(discovered) != 0 {
		result, _ = sjson.SetBytes(result, "content", "Matching tools are already available.")
	}
	return translatorcommon.AttachCacheControl(result, item)
}
