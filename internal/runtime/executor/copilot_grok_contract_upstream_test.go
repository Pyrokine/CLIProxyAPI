package executor

import (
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
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCopilotGrokUpstreamSearchDiscoveredPatchKeepsCustomIdentity(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		tools := `[{"type":"tool_search","execution":"client"}]`
		if deferred {
			tools = `[{"type":"tool_search","execution":"client"},` +
				`{"type":"namespace","name":"mcp__fs",` +
				`"tools":[{"type":"custom","name":"apply_patch","defer_loading":true}]}]`
		}
		body := []byte(`{"tools":` + tools + `,"input":[{"type":"tool_search_output","call_id":"search-1","tools":[` +
			`{"type":"namespace","name":"mcp__fs","tools":[{"type":"custom","name":"apply_patch",` +
			`"format":{"type":"grammar","definition":"*** Begin Patch\n*** End Patch"}}]}]}],` +
			`"tool_choice":{"type":"custom","namespace":"mcp__fs","name":"apply_patch"}}`)
		wire, g, err := prepareCopilotGrok(body)
		if err != nil {
			t.Fatal(err)
		}
		if gjson.GetBytes(wire, "tool_choice.name").Str != "fs-apply_patch" || !strings.Contains(
			gjson.GetBytes(
				wire, "input.0.output",
			).Str, "fs-apply_patch",
		) {
			t.Fatalf("discovered patch unavailable: %s", wire)
		}
		response := []byte(`{"status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_1",` +
			`"name":"fs-apply_patch","arguments":"{\"input\":\"*** Begin Patch\\n*** End Patch\"}"}]}`)
		restored, err := g.restore(response)
		if err != nil {
			t.Fatal(err)
		}
		output := restored[len(restored)-1]
		if gjson.GetBytes(output, "output.0.type").Str != "custom_tool_call" || gjson.GetBytes(
			output, "output.0.namespace",
		).Str != "mcp__fs" || gjson.GetBytes(output, "output.0.name").Str != "apply_patch" {
			t.Fatalf("patch lost custom identity: %s", output)
		}
	}
}

func TestCopilotGrokUpstreamReasoningAliasAmbiguity(t *testing.T) {
	raw := make([]byte, 128)
	for index := range raw {
		raw[index] = byte(index)
	}
	cipher := base64.RawStdEncoding.EncodeToString(raw)
	response := []byte(fmt.Sprintf(
		`{"output":[{"type":"reasoning","id":"first","encrypted_content":%q},`+
			`{"type":"reasoning","id":"second","encrypted_content":%q}]}`,
		cipher, cipher,
	))
	entries, ambiguous := copilotGrokReasoningEntries(nil, response)
	if len(entries) != 0 || !ambiguous[cipher] {
		t.Fatal("ambiguous ciphertext was assigned an arbitrary native item")
	}
	cache := copilotReplayCache{}
	key := [32]byte{1}
	started := time.Now()
	cache.save(
		key, copilotReplayTurn{
			started: started,
			grokReasoning: map[string]json.RawMessage{
				cipher: json.RawMessage(`{"type":"reasoning","id":"first"}`),
			},
			grokReasoningExpiry: map[string]time.Time{cipher: started.Add(time.Minute)},
		},
	)
	cache.save(
		key, copilotReplayTurn{
			started: started.Add(time.Millisecond),
			grokReasoning: map[string]json.RawMessage{
				cipher: json.RawMessage(`{"type":"reasoning","id":"second"}`),
			},
			grokReasoningExpiry: map[string]time.Time{cipher: started.Add(time.Hour)},
		},
	)
	entry := cache.load(key)
	if !entry.grokAmbiguous[cipher] || !entry.grokReasoningExpiry[cipher].Equal(started.Add(time.Minute)) {
		t.Fatal("ambiguous replay or its original expiry was replaced")
	}
}

func TestCopilotGrokUpstreamRejectsMalformedToolsAndCalls(t *testing.T) {
	for _, body := range []string{
		`{"tools":[{"type":"code_interpreter"}]}`, `{"tools":{"name":"wrong"}}`,
		`{"tools":[{"type":"tool_search","execution":"server"}]}`, `{"tools":[{"type":"function"}]}`,
	} {
		if _, _, err := prepareCopilotGrok([]byte(body)); err == nil {
			t.Fatalf("invalid tool accepted: %s", body)
		}
	}
	const tools = `{"tools":[{"type":"custom","name":"patch"},{"type":"custom","name":"command"}]}`
	_, g, err := prepareCopilotGrok([]byte(tools))
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"status":"completed","output":[{"type":"function_call","name":"patch","call_id":"call_1","arguments":{}}]}`,
		`{"status":"completed","output":[{"type":"function_call","call_id":"call_1","arguments":"{}"}]}`,
		`{"status":"completed","output":[{"type":"function_call","name":"patch",` +
			`"call_id":"call_1","arguments":"{\"input\":1}"}]}`,
	} {
		if _, err := g.restore([]byte(body)); err == nil {
			t.Fatalf("malformed call accepted: %s", body)
		}
	}
	_, g, err = prepareCopilotGrok([]byte(tools))
	if err != nil {
		t.Fatal(err)
	}
	for index, name := range []string{"patch", "command"} {
		body := []byte(fmt.Sprintf(
			`{"type":"response.output_item.added","output_index":%d,`+
				`"item":{"type":"function_call","id":"fc_%d","call_id":"call_%d","name":%q,"arguments":""}}`,
			index, index, index, name,
		))
		if _, err := g.restore(body); err != nil {
			t.Fatal(err)
		}
	}
	const conflict = `{"type":"response.function_call_arguments.delta","output_index":1,` +
		`"item_id":"fc_0","delta":"{\"input\":\"wrong"}`
	if _, err := g.restore([]byte(conflict)); err == nil {
		t.Fatal("conflicting item ID and output index accepted")
	}
}

func TestCopilotGrokUpstreamIncompleteTerminalMustConfirmPendingItem(t *testing.T) {
	_, g, err := prepareCopilotGrok([]byte(`{"tools":[{"type":"custom","name":"command"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{
		`{"type":"response.output_item.added","output_index":0,` +
			`"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"command","arguments":""}}`,
		`{"type":"response.function_call_arguments.done",` +
			`"item_id":"fc_1","output_index":0,"arguments":"{\"input\":\"partial"}`,
	} {
		if _, err := g.restore([]byte(event)); err != nil {
			t.Fatal(err)
		}
	}
	const terminal = `{"type":"response.incomplete","response":{"status":"incomplete","output":[]}}`
	if _, err := g.restore([]byte(terminal)); err == nil {
		t.Fatal("terminal omitted the pending custom item but reported success")
	}
}

func TestCopilotGrokUpstreamExecuteConvertsNativeCustomTools(t *testing.T) {
	a := copilotTestAuth(t)
	registerCopilotTestModels(t, a, CopilotPresetModels(a)...)
	ctx := util.WithRoundTripper(
		t.Context(), copilotTestTransport(
			func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				if gjson.GetBytes(body, "tools.0.name").Str != "fs-command" || gjson.GetBytes(
					body, "tool_choice.name",
				).Str != "fs-command" {
					t.Errorf("wire tool=%s", body)
				}
				return copilotTestResponse(
					req,
					`{"id":"response_fixture","status":"completed","output":[`+
						`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"fs-command",`+
						`"arguments":"{\"input\":\"synthetic command\"}"}]}`,
				), nil
			},
		),
	)
	result, err := NewCopilotExecutor(nil).Execute(
		ctx, a, cliproxyexecutor.Request{
			Model: "grok-4.7",
			Payload: []byte(`{"input":"hello","tools":[{"type":"namespace","name":"mcp__fs",` +
				`"tools":[{"type":"custom","name":"command"}]}],` +
				`"tool_choice":{"type":"custom","namespace":"mcp__fs","name":"command"}}`),
		}, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse},
	)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(result.Payload, "output.0.type").Str != "custom_tool_call" || gjson.GetBytes(
		result.Payload, "output.0.input",
	).Str != "synthetic command" {
		t.Fatalf("custom result=%s", result.Payload)
	}
}
