package responses

import (
	"slices"
	"strconv"
	"strings"

	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type responsesChatToolSearch struct {
	name        string
	declaration []byte
}

func newResponsesChatToolSearch(
	identity *translatorcommon.ResponsesToolIdentity, names map[string]string, input []gjson.Result,
) responsesChatToolSearch {
	var search responsesChatToolSearch
	var declared gjson.Result
	for _, tool := range identity.Declarations() {
		if tool.Kind == translatorcommon.ResponsesClientToolSearch {
			declared = gjson.Parse(tool.Raw)
			break
		}
	}
	if !declared.Exists() && !slices.ContainsFunc(input, translatorcommon.IsResponsesClientToolSearchHistory) {
		return search
	}
	reserved := make(map[string]bool, 2*len(names))
	for name, alias := range names {
		reserved[name], reserved[alias] = true, true
	}
	search.name = "tool_search"
	for n := 1; ; n++ {
		if _, err := identity.ResolveDeclaration(search.name, ""); !reserved[search.name] && err != nil {
			break
		}
		search.name = "tool_search_" + strconv.Itoa(n)
	}
	if !declared.Exists() {
		return search
	}
	tool := []byte(
		(`{"type":"function","function":{"name":"","description":"Search for deferred tools by query.",` +
			`"parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}}`),
	)
	tool, _ = sjson.SetBytes(tool, "function.name", search.name)
	if description := responsesToolDescription(declared); description != "" {
		tool, _ = sjson.SetBytes(tool, "function.description", description)
	}
	if parameters := responsesToolParameters(declared); parameters.IsObject() {
		tool, _ = sjson.SetRawBytes(tool, "function.parameters", []byte(parameters.Raw))
	}
	search.declaration = tool
	return search
}

func (search responsesChatToolSearch) wireName(request []byte) string {
	if len(search.declaration) == 0 {
		return ""
	}
	matches := 0
	for _, tool := range gjson.GetBytes(request, "tools").Array() {
		if tool.Get("type").String() == "function" && tool.Get("function.name").String() == search.name {
			matches++
		}
	}
	if matches != 1 {
		return ""
	}
	return search.name
}

func (search responsesChatToolSearch) history(
	items []gjson.Result, identity *translatorcommon.ResponsesToolIdentity, names map[string]string,
) []gjson.Result {
	if search.name == "" {
		return items
	}
	var out []gjson.Result
	var calls map[string]bool
	var callCounts map[string]int
	for index, item := range items {
		if !translatorcommon.IsResponsesClientToolSearchHistory(item) {
			if out != nil {
				out = append(out, item)
			}
			continue
		}
		if out == nil {
			out = make([]gjson.Result, 0, len(items))
			out = append(out, items[:index]...)
			calls = make(map[string]bool)
			callCounts = make(map[string]int)
			for _, candidate := range items {
				kind := candidate.Get("type").String()
				if kind == "function_call" || kind == "custom_tool_call" ||
					(kind == "tool_search_call" && translatorcommon.IsResponsesClientToolSearchHistory(candidate)) {
					callCounts[translatorcommon.ExtractResponsesCallID(candidate)]++
				}
			}
		}
		id := translatorcommon.ExtractResponsesCallID(item)
		if id == "" || callCounts[id] != 1 {
			continue
		}
		if item.Get("type").String() == "tool_search_call" {
			args := strings.TrimSpace(item.Get("arguments").String())
			status := item.Get("status").String()
			if (status != "" && status != "completed") || !gjson.Valid(args) || !gjson.Parse(args).IsObject() {
				continue
			}
			call := []byte(`{"type":"function_call","call_id":"","name":"","arguments":""}`)
			call, _ = sjson.SetBytes(call, "call_id", id)
			call, _ = sjson.SetBytes(call, "name", search.name)
			call, _ = translatorcommon.SetStringWithoutHTMLEscape(call, "arguments", args)
			out = append(out, gjson.ParseBytes(call))
			calls[id] = true
			continue
		}
		if !calls[id] {
			continue
		}
		loaded := identity.DiscoveredToolNames(item.Get("tools"))
		for i, name := range loaded {
			loaded[i] = names[name]
		}
		summary := []byte(`{"status":"completed","tools":[]}`)
		if status := item.Get("status").String(); status != "" {
			summary, _ = sjson.SetBytes(summary, "status", status)
		}
		summary, _ = sjson.SetBytes(summary, "tools", loaded)
		reply := []byte(`{"type":"function_call_output","call_id":"","output":""}`)
		reply, _ = sjson.SetBytes(reply, "call_id", id)
		reply, _ = translatorcommon.SetStringWithoutHTMLEscape(reply, "output", string(summary))
		out = append(out, gjson.ParseBytes(reply))
	}
	if out == nil {
		return items
	}
	return out
}

func (st *oaiToResponsesState) isToolSearch(key string) bool {
	return st.ToolSearchName != "" && st.FuncNames[key] == st.ToolSearchName
}

func responsesToolSearchCall(callID, args, status string) []byte {
	item := []byte(`{"type":"tool_search_call","execution":"client","id":"","call_id":"","status":"","arguments":{}}`)
	item, _ = sjson.SetBytes(item, "id", "tsc_"+callID)
	item, _ = sjson.SetBytes(item, "call_id", callID)
	args = strings.TrimSpace(args)
	if gjson.Valid(args) && gjson.Parse(args).IsObject() {
		item, _ = sjson.SetRawBytes(item, "arguments", []byte(args))
	} else if status == "completed" {
		status = "incomplete"
	}
	item, _ = sjson.SetBytes(item, "status", status)
	return item
}
