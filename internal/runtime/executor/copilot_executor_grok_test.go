package executor

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCopilotGrokUpstreamNamesSchemasAndDiscovery(t *testing.T) {
	body := []byte(`{"input":[{"role":"user","content":"hello"},` +
		`{"type":"tool_search_call","call_id":"search-1","arguments":{"query":"files"}},` +
		`{"type":"tool_search_output","call_id":"search-1","tools":[` +
		`{"type":"function","name":"discovered","parameters":{"type":"object"}}]},` +
		`{"type":"custom_tool_call","call_id":"call-1","namespace":"mcp__server","name":"command",` +
		`"input":"echo hi"}],"additional_tools":[{"type":"function","name":"extra"}],` +
		`"tools":[{"type":"function","name":"server-command","parameters":{"type":"object"}},` +
		`{"type":"namespace","name":"mcp__server",` +
		`"tools":[{"type":"custom","name":"command","description":"shell"}]},` +
		`{"type":"custom","name":"apply_patch","format":{"type":"grammar",` +
		`"definition":"*** Begin Patch\n*** End Patch"}},` +
		`{"type":"function","name":"tool_search_tool"},{"type":"tool_search","execution":"client"},` +
		`{"type":"function","name":"hidden","defer_loading":true},` +
		`{"type":"function","name":"schema","parameters":{"type":"object","properties":{` +
		`"minimum":{"type":"number","minimum":9007199254740993,` +
		`"examples":[{"minimum":"literal","format":"literal"}]},` +
		`"value":{"enum":["format","minLength"]}}}}]}`)
	wire, g, err := prepareCopilotGrok(body)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]gjson.Result{}
	for _, tool := range gjson.GetBytes(wire, "tools").Array() {
		names[tool.Get("name").String()] = tool
		if tool.Get("type").Str != "function" {
			t.Fatalf("non-function tool: %s", tool.Raw)
		}
	}
	for _, name := range []string{
		"server-command", "server-command_1", "apply_patch", "tool_search_tool", "tool_search_tool_1", "schema",
		"discovered", "extra",
	} {
		if _, ok := names[name]; !ok {
			t.Fatalf("missing %q: %s", name, wire)
		}
	}
	if _, ok := names["hidden"]; ok {
		t.Fatal("undiscovered deferred tool exposed")
	}
	if gjson.GetBytes(wire, "additional_tools").Exists() || gjson.GetBytes(
		wire, "input.#(type==additional_tools)",
	).Exists() {
		t.Fatalf("additional tool declaration escaped to wire: %s", wire)
	}
	if got := gjson.GetBytes(wire, "input.3.name").Str; got != "server-command_1" {
		t.Fatalf("history alias=%q: %s", got, wire)
	}
	if got := gjson.GetBytes(wire, "input.3.arguments").Str; got != `{"input":"echo hi"}` {
		t.Fatalf("custom envelope=%q", got)
	}
	schema := names["schema"].Get("parameters.properties.minimum")
	if schema.Get("minimum").Exists() || !strings.Contains(
		schema.Get("description").Str, "9007199254740993",
	) || schema.Get("examples.0.minimum").Str != "literal" {
		t.Fatalf("schema literal corrupted: %s", schema.Raw)
	}
	if !strings.Contains(
		names["apply_patch"].Get("description").Str, "*** Begin Patch",
	) || !names["apply_patch"].Get("parameters.properties.input").Exists() {
		t.Fatal("apply_patch contract missing")
	}
	response := []byte(`{"status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call-1",` +
		`"name":"server-command_1","arguments":"{\"input\":\"echo hi\"}"},` +
		`{"type":"function_call","id":"fc_2","call_id":"search-2","name":"tool_search_tool_1",` +
		`"arguments":"{\"query\":\"next\"}"}]}`)
	restored, err := g.restore(response)
	if err != nil {
		t.Fatal(err)
	}
	result := restored[len(restored)-1]
	if gjson.GetBytes(result, "output.0.type").Str != "custom_tool_call" || gjson.GetBytes(
		result, "output.0.namespace",
	).Str != "mcp__server" || gjson.GetBytes(result, "output.0.name").Str != "command" || gjson.GetBytes(
		result, "output.0.input",
	).Str != "echo hi" {
		t.Fatalf("custom restore=%s", result)
	}
	if gjson.GetBytes(result, "output.1.type").Str != "tool_search_call" || gjson.GetBytes(
		result, "output.1.execution",
	).Str != "client" || gjson.GetBytes(result, "output.1.arguments.query").Str != "next" {
		t.Fatalf("search restore=%s", result)
	}
}

func TestCopilotGrokFiltersUnsupportedAutomation(t *testing.T) {
	const definition = `{"type":"namespace","name":"mcp__codex_app","tools":[` +
		`{"type":"function","name":"automation_update"}]}`
	const request = `{"tools":[` + definition + `,{"type":"function","name":"automation_update"}],"input":[
		{"type":"tool_search_output","call_id":"s","tools":[` + definition + `]},
		{"type":"function_call","namespace":"mcp__codex_app","name":"automation_update","call_id":"a","arguments":"{}"},
		{"type":"function_call_output","call_id":"a","output":"done"}]`
	wire, _, err := prepareCopilotGrok([]byte(request + `}`))
	if err != nil || gjson.GetBytes(wire, "tools.#.name").Raw != `["automation_update"]` ||
		strings.Contains(gjson.GetBytes(wire, "input.0.output").Str, "automation_update") ||
		gjson.GetBytes(wire, "input.1.call_id").Str != "a" || gjson.GetBytes(wire, "input.2.output").Str != "done" {
		t.Fatalf("%s %v", wire, err)
	}
	const choice = `,"tool_choice":{"type":"function","namespace":"mcp__codex_app","name":"automation_update"}}`
	if _, _, err := prepareCopilotGrok([]byte(request + choice)); err == nil {
		t.Fatal("accepted required unsupported namespaced tool")
	}
}

func TestCopilotGrokUpstreamFinalToolChoice(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		reject     bool
		wantChoice string
		count      int
	}{
		{"missing-required", `{"tools":[],"tool_choice":"required"}`, true, "", 0},
		{
			"missing-named",
			`{"tools":[{"type":"function","name":"available"}],"tool_choice":{"type":"function","name":"missing"}}`,
			true, "", 0,
		},
		{
			"allowed-filter",
			`{"tools":[{"type":"function","name":"a"},{"type":"function","name":"b"}],` +
				`"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"b"}]}}`,
			false, "required", 1,
		},
		{
			"allowed-empty",
			`{"tools":[{"type":"function","name":"a"}],` +
				`"tool_choice":{"type":"allowed_tools","mode":"required",` +
				`"tools":[{"type":"function","name":"missing"}]}}`,
			true, "", 0,
		},
		{
			"restricted-search", `{"tools":[{"type":"web_search","filters":{"allowed_domains":["example.invalid"]}}]}`,
			true, "", 0,
		},
		{"separate-search", `{"tools":[{"type":"web_search"},{"type":"function","name":"web_search"}]}`, false, "", 2},
		{
			"allowed-search",
			`{"tools":[{"type":"web_search"},{"type":"function","name":"web_search"}],` +
				`"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}}`,
			false, "required", 1,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				wire, _, err := prepareCopilotGrok([]byte(tc.body))
				if (err != nil) != tc.reject {
					t.Fatalf("wire=%s err=%v", wire, err)
				}
				if err == nil && (gjson.GetBytes(wire, "tool_choice").Str != tc.wantChoice || len(
					gjson.GetBytes(
						wire, "tools",
					).Array(),
				) != tc.count) {
					t.Fatalf("wire=%s", wire)
				}
			},
		)
	}
}

func TestCopilotGrokUpstreamCustomStreamUnicodeAndSnapshots(t *testing.T) {
	_, g, err := prepareCopilotGrok([]byte(`{"tools":[{"type":"custom","name":"apply_patch"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	events := []map[string]any{
		{
			"type": "response.output_item.added", "sequence_number": 0, "output_index": 0, "item": map[string]any{
				"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "apply_patch", "arguments": "",
			},
		},
		{
			"type": "response.function_call_arguments.delta", "sequence_number": 1, "output_index": 0,
			"item_id": "fc_1", "delta": `{"input":"A\uD83D`,
		},
		{
			"type": "response.function_call_arguments.delta", "sequence_number": 2, "output_index": 0,
			"item_id": "fc_1", "delta": `\uDE00"}`,
		},
		{
			"type": "response.function_call_arguments.done", "sequence_number": 3, "output_index": 0, "item_id": "fc_1",
			"arguments": `{"input":"A😀tail"}`,
		},
		{
			"type": "response.output_item.done", "sequence_number": 4, "output_index": 0, "item": map[string]any{
				"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "apply_patch",
				"arguments": `{"input":"A😀tail"}`,
			},
		},
		{
			"type": "response.completed", "sequence_number": 5, "response": map[string]any{
				"status": "completed", "output": []any{
					map[string]any{
						"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "apply_patch",
						"arguments": `{"input":"A😀tail"}`,
					},
				},
			},
		},
	}
	var deltas strings.Builder
	sequence := int64(-1)
	for _, event := range events {
		raw, _ := json.Marshal(event)
		output, err := g.restore(raw)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range output {
			root := gjson.ParseBytes(item)
			if next := root.Get("sequence_number").Int(); next <= sequence {
				t.Fatalf("non-monotonic sequence: %s", item)
			} else {
				sequence = next
			}
			if root.Get("type").Str == "response.custom_tool_call_input.delta" {
				deltas.WriteString(root.Get("delta").Str)
			}
			if bytes.Contains(item, []byte("function_call_arguments")) {
				t.Fatalf("unconverted event: %s", item)
			}
		}
	}
	if deltas.String() != "A😀tail" {
		t.Fatalf("deltas=%q", deltas.String())
	}
	conflict := []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call",` +
		`"id":"fc_1","name":"apply_patch","arguments":"{\"input\":\"different\"}"}}`)
	if _, err = g.restore(conflict); err == nil {
		t.Fatal("conflicting snapshot was accepted")
	}
}

func TestCopilotGrokUpstreamPartialCustomRequiresIncompleteItem(t *testing.T) {
	for _, incomplete := range []bool{false, true} {
		_, g, err := prepareCopilotGrok([]byte(`{"tools":[{"type":"custom","name":"command"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		_, err = g.restore(
			[]byte(`{"type":"response.output_item.added","output_index":0,` +
				`"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"command","arguments":""}}`),
		)
		if err != nil {
			t.Fatal(err)
		}
		_, err = g.restore(
			[]byte(`{"type":"response.function_call_arguments.done",` +
				`"item_id":"fc_1","output_index":0,"arguments":"{\"input\":\"partial"}`),
		)
		if err != nil {
			t.Fatal(err)
		}
		status := "completed"
		if incomplete {
			status = "incomplete"
		}
		terminal, _ := json.Marshal(
			map[string]any{
				"type": "response." + status, "response": map[string]any{
					"status": status, "output": []any{
						map[string]any{
							"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "command",
							"status": status, "arguments": `{"input":"partial`,
						},
					},
				},
			},
		)
		_, err = g.restore(terminal)
		if (err == nil) != incomplete {
			t.Fatalf("incomplete=%v err=%v", incomplete, err)
		}
	}
}

func TestCopilotGrokUpstreamActualExecutionAndDeliveryScopedReasoning(t *testing.T) {
	a := copilotTestAuth(t)
	registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
	e := NewCopilotExecutor(nil)
	cipher := func(offset byte) string {
		raw := make([]byte, 128)
		for i := range raw {
			raw[i] = byte(i) + offset
		}
		return base64.RawStdEncoding.EncodeToString(raw)
	}
	early, final := cipher(0), cipher(1)
	terminal := fmt.Sprintf(
		`{"id":"resp_1","status":"completed","output":[{"type":"reasoning","id":"rs_1",`+
			`"summary":[],"content":null,"encrypted_content":%q,"native_field":"keep"},`+
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}]}`,
		final,
	)
	events := fmt.Sprintf(
		`data: {"type":"response.output_item.done","output_index":0,`+
			`"item":{"type":"reasoning","id":"rs_1","encrypted_content":%q}}`+"\n\n"+
			`data: {"type":"response.completed","response":%s}`+"\n\n",
		early, terminal,
	)
	ctx := usage.WithAPIKeyIdentity(t.Context(), "grok-caller")
	ctx = cliproxyexecutor.WithStreamDeliveryAcknowledgement(ctx)
	ctx = util.WithRoundTripper(
		ctx, copilotTestTransport(
			func(req *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				if gjson.GetBytes(raw, "model").Str != "grok-4.7" {
					t.Errorf("wrong selected route: %s", raw)
				}
				return copilotTestResponse(req, events), nil
			},
		),
	)
	opts := cliproxyexecutor.Options{
		SourceFormat: translator.FormatOpenAIResponse,
		Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "grok-session"},
	}
	req := cliproxyexecutor.Request{Model: "grok-4.7", Payload: []byte(`{"input":[{"role":"user","content":"hello"}]}`)}
	result, err := e.ExecuteStream(ctx, a, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	var ack func(error)
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		if chunk.Terminal {
			ack = chunk.Acknowledge
		}
	}
	if ack == nil {
		t.Fatal("missing delivery acknowledgement")
	}
	followup := cliproxyexecutor.Request{
		Model: req.Model, Payload: []byte(fmt.Sprintf(
			`{"input":[{"role":"user","content":"hello"},{"type":"reasoning","encrypted_content":%q},`+
				`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]},`+
				`{"role":"user","content":"next"}]}`,
			early,
		)),
	}
	if _, err = e.prepare(ctx, a, followup, opts, false, false); err == nil {
		t.Fatal("unacknowledged reasoning reused")
	}
	ack(nil)
	prepared, err := e.prepare(ctx, a, followup, opts, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(prepared.body, "input.1.encrypted_content").Str != final || gjson.GetBytes(
		prepared.body, "input.1.native_field",
	).Str != "keep" || gjson.GetBytes(prepared.body, "input.1.content").Exists() {
		t.Fatalf("terminal reasoning not replayed exactly apart from null cleanup: %s", prepared.body)
	}
	if _, err = e.prepare(usage.WithAPIKeyIdentity(ctx, "other-caller"), a, followup, opts, false, false); err == nil {
		t.Fatal("another caller reused reasoning")
	}
	cloned := a.Clone()
	cloned.Generation++
	if _, err = e.prepare(ctx, cloned, followup, opts, false, false); err == nil {
		t.Fatal("new credential generation reused reasoning")
	}
	e.replay.mu.Lock()
	turn := e.replay.entries[prepared.replayKey]
	for key := range turn.grokReasoningExpiry {
		turn.grokReasoningExpiry[key] = time.Now().Add(-time.Second)
	}
	e.replay.entries[prepared.replayKey] = turn
	e.replay.mu.Unlock()
	if _, err = e.prepare(ctx, a, followup, opts, false, false); err == nil {
		t.Fatal("expired reasoning reused")
	}
}

func TestCopilotResponseSchemaUsesSelectedModel(t *testing.T) {
	a := copilotTestAuth(t)
	registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
	e := NewCopilotExecutor(nil)
	const body = `{"input":"q","tools":[{"type":"function","name":"exec_command","parameters":{
		"type":"object","properties":{"yield_time_ms":{"type":"number"},"ratio":{"type":"number"}}}}]}`
	opts := cliproxyexecutor.Options{
		SourceFormat: translator.FormatOpenAIResponse, Headers: http.Header{"User-Agent": {"codex_cli_rs/1.0.0"}},
	}
	for _, tc := range []struct{ model, want string }{{"gpt-6.2-sol", "number"}, {"grok-4.7", "integer"}} {
		p, err := e.prepare(
			t.Context(), a, cliproxyexecutor.Request{
				Model: tc.model, Payload: []byte(body),
			}, opts, false, false,
		)
		if err != nil {
			t.Fatal(err)
		}
		props := gjson.GetBytes(p.body, "tools.0.parameters.properties")
		if props.Get("yield_time_ms.type").Str != tc.want || props.Get("ratio.type").Str != "number" {
			t.Fatalf("model=%s, schema=%s", tc.model, props.Raw)
		}
	}
}

func TestCopilotUpstreamTierBoundary(t *testing.T) {
	a := copilotTestAuth(t)
	registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
	e := NewCopilotExecutor(nil)
	for _, tc := range []struct {
		format  translator.Format
		payload string
		want    string
	}{
		{translator.FormatOpenAI, `{"messages":[{"role":"user","content":"hi"}],"service_tier":"ultrafast"}`, ""},
		{translator.FormatOpenAIResponse, `{"input":"hi","service_tier":"ultrafast"}`, "ultrafast"},
		{
			translator.FormatOpenAI, `{"messages":[{"role":"user","content":"hi"}],"service_tier":"priority"}`,
			"priority",
		},
	} {
		p, err := e.prepare(
			t.Context(), a, cliproxyexecutor.Request{Model: "gpt-6.2-sol", Payload: []byte(tc.payload)},
			cliproxyexecutor.Options{SourceFormat: tc.format}, false, false,
		)
		if err != nil {
			t.Fatal(err)
		}
		if got := gjson.GetBytes(p.body, "service_tier").String(); got != tc.want {
			t.Fatalf("format=%s tier=%q want %q", tc.format, got, tc.want)
		}
	}
}
