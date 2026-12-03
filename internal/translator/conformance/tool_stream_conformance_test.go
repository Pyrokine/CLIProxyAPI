package conformance_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	internalsignature "github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator"
	codexclaude "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/codex/claude"
	codexchat "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/codex/openai/chat-completions"
	codexresponses "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/codex/openai/responses"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type toolFixture struct {
	ID        string
	Name      string
	Arguments string
	Result    string
}

type protocolFixture struct {
	name            string
	request         func([]byte) []byte
	stream          func([]byte, []byte, *any) [][]byte
	nonStream       func([]byte, []byte) []byte
	requestJSON     func([]toolFixture) []byte
	normalizeStream func(*testing.T, [][]byte) normalizedResponse
	normalizeFinal  func(*testing.T, []byte) normalizedResponse
	stopReason      string
}

type normalizedCall struct {
	ID        string
	Name      string
	Arguments string
}

type normalizedResponse struct {
	Calls             []normalizedCall
	Text              string
	StopReason        string
	TerminalCount     int
	StopMetadataCount int
}

func TestClaudeGeminiDropsEmptyTurns(t *testing.T) {
	for _, target := range []struct {
		name    string
		format  sdktranslator.Format
		path    string
		content string
	}{
		{"Gemini", sdktranslator.FormatGemini, "contents", `[{"type":"text","text":""}]`},
		{"GeminiCLI", sdktranslator.FormatGeminiCLI, "request.contents", `[]`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream=%t", target.name, stream), func(t *testing.T) {
					input := []byte(fmt.Sprintf(
						"{\"messages\":[\n\t\t\t\t\t{\"role\":\"user\",\"content\":\"hello\"},\n\t\t\t\t\t{\""+
							"role\":\"assistant\",\"content\":%s},\n\t\t\t\t\t{\"role\":\"user\",\"content\":"+
							"[]},\n\t\t\t\t\t{\"role\":\"assistant\",\"content\":[{\"type\":\"thinking\",\""+
							"thinking\":\"reason\",\"signature\":\"opaque-client-signature\"}]},\n\t\t\t\t\t{"+
							"\"role\":\"user\",\"content\":\"continue\"}\n\t\t\t\t]}", target.content,
					))
					body, err := sdktranslator.TranslateRequestChecked(
						context.Background(),
						sdktranslator.FormatClaude,
						target.format,
						"gemini-3-pro",
						input,
						stream,
					)
					if err != nil {
						t.Fatalf("empty-turn translation failed: %v", err)
					}
					contents := gjson.GetBytes(body, target.path).Array()
					if len(contents) != 2 {
						t.Fatalf("contents length = %d, want 2 nonempty turns: %s", len(contents), body)
					}
					for index, text := range []string{"hello", "continue"} {
						if contents[index].Get("role").String() != "user" ||
							contents[index].Get("parts.#").Int() != 1 ||
							contents[index].Get("parts.0.text").String() != text {
							t.Fatalf(
								"contents.%d = %s, want user turn with text %q",
								index,
								contents[index].Raw,
								text,
							)
						}
					}
				},
			)
		}
	}
}

func TestClaudeGeminiRequestContract(t *testing.T) {
	cases := []struct {
		name, input string
		values      map[string]string
		reminders   map[string]string
		gemini      map[string]string
	}{
		{
			name: "tool input JSON is not a schema",
			input: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c` +
				`all_1","name":"lookup","input":{"url":{"type":"string","format":"uri",` +
				`"value":"keep"}}}]},{"role":"user","content":[{"type":"tool_result","t` +
				`ool_use_id":"call_1","content":"done"}]}]}`,
			values: map[string]string{
				"contents.0.parts.0.functionCall.args.url.type":   "string",
				"contents.0.parts.0.functionCall.args.url.format": "uri",
				"contents.0.parts.0.functionCall.args.url.value":  "keep",
			},
		},
		{
			name: "parallel calls with mixed text",
			input: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c` +
				`all.a","name":"first","input":{}},{"type":"tool_use","id":"call_a","na` +
				`me":"second","input":{}}]},{"role":"user","content":[{"type":"text","t` +
				`ext":"before"},{"type":"tool_result","tool_use_id":"call_a","content":` +
				`"two"},{"type":"tool_result","tool_use_id":"call.a","content":"one"},{` +
				`"type":"text","text":"after"}]}]}`,
			values: map[string]string{
				"contents.#": "2", "contents.0.parts.0.functionCall.id": "call.a",
				"contents.0.parts.1.functionCall.id": "call_a", "contents.1.parts.0.text": "before",
				"contents.1.parts.1.text": "after", "contents.1.parts.2.functionResponse.id": "call.a",
				"contents.1.parts.2.functionResponse.name":            "first",
				"contents.1.parts.2.functionResponse.response.result": "one",
				"contents.1.parts.3.functionResponse.id":              "call_a", "contents.1.parts.3.function" +
					"Response.name": "second",
			},
		},
		{
			name: "instructions between calls and results",
			input: `{"system":"top","messages":[{"role":"user","content":"hello"},{"role":"assistant","` +
				`content":[{"type":"tool_use","id":"call_1","name":"lookup","input":{}}]},{"role":"system","` +
				`content":"system rule"},{"role":"developer","content":[{"type":"text","text":"developer ` +
				`rule"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"` +
				`done"}]}]}`,
			values: map[string]string{
				"systemInstruction.parts.0.text": "top", "contents.#": "3", "contents.2.role": "user",
				"contents.2.parts.#": "3", "contents.2.parts.2.functionResponse.id": "call_1",
				"contents.2.parts.2.functionResponse.name": "lookup",
			},
			reminders: map[string]string{
				"contents.2.parts.0.text": "system rule", "contents.2.parts.1.text": "developer rule",
			},
		},
		{
			name: "consecutive user and instructions",
			input: `{"messages":[{"role":"user","content":"hello"},{"role":"system","content":"system rule"},` +
				`{"role":"developer","content":"developer rule"}]}`,
			values: map[string]string{
				"contents.#": "1", "contents.0.role": "user", "contents.0.parts.#": "3",
				"contents.0.parts.0.text": "hello",
			},
			reminders: map[string]string{
				"contents.0.parts.1.text": "system rule", "contents.0.parts.2.text": "developer rule",
			},
		},
		{
			name: "structured result and trailing text keep image slot",
			input: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"` +
				`lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"` +
				`toolu_1","content":[{"type":"text","text":"alpha"},{"type":"image","source":{"type":"base64"` +
				`,"media_type":"image/png","data":"aGVsbG8="}}]},{"type":"text","text":"after"}]}]}`,
			values: map[string]string{
				"contents.1.parts.#": "3", "contents.1.parts.0.text": "after",
				"contents.1.parts.1.{image}.mime_type": "image/png", "contents.1.parts.1.{image}.data": "aGVsbG8=",
				"contents.1.parts.2.functionResponse.id":                   "toolu_1",
				"contents.1.parts.2.functionResponse.name":                 "lookup",
				"contents.1.parts.2.functionResponse.response.result.text": "alpha",
			},
			gemini: map[string]string{
				"contents.1.parts.#": "2", "contents.1.parts.0.text": "after",
				"contents.1.parts.1.functionResponse.id":                          "toolu_1",
				"contents.1.parts.1.functionResponse.name":                        "lookup",
				"contents.1.parts.1.functionResponse.response.result.text":        "alpha",
				"contents.1.parts.1.functionResponse.parts.0.inlineData.mimeType": "image/png",
				"contents.1.parts.1.functionResponse.parts.0.inlineData.data":     "aGVsbG8=",
			},
		},
		{
			name: "string result is not double encoded",
			input: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"o` +
				`ld-prefix-1","name":"lookup","input":{}}]},{"role":"user","content":[{` +
				`"type":"tool_result","tool_use_id":"old-prefix-1","content":"alpha"}]}` +
				`]}`,
			values: map[string]string{
				"contents.0.parts.0.functionCall.name": "lookup", "contents.1.parts.0.functionResponse.name": "lookup",
				"contents.1.parts.0.functionResponse.response.result": "alpha",
			},
		},
		{
			name: "JSON result stays structured",
			input: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c` +
				`all_1","name":"lookup","input":{}}]},{"role":"user","content":[{"type"` +
				`:"tool_result","tool_use_id":"call_1","content":{"value":42}}]}]}`,
			values: map[string]string{"contents.1.parts.0.functionResponse.response.result.value": "42"},
		},
		{
			name: "JSON reference stays opaque",
			input: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c` +
				`all_1","name":"lookup","input":{}}]},{"role":"user","content":[{"type"` +
				`:"tool_result","tool_use_id":"call_1","content":{"schema":{"$ref":"#/I` +
				`tem"}}}]}]}`,
			values: map[string]string{
				"contents.1.parts.0.functionResponse.response.result": `{"schema":{"$ref":"#/Item"}}`,
			},
		},
		{
			name: "opaque ID and sanitized tool name",
			input: `{"tools":[{"name":"1 search/tool","input_schema":{"type":"object","properties":{}}}],"` +
				`tool_choice":{"type":"tool","name":"1 search/tool"},"messages":[{"role":"assistant","` +
				`content":[{"type":"tool_use","id":"cpa_gemini_0123456789abcdef0123456789abcdef","name":"1 ` +
				`search/tool","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"` +
				`cpa_gemini_0123456789abcdef0123456789abcdef","content":"done"}]}]}`,
			values: map[string]string{
				"tools.0.functionDeclarations.0.name":                     "_1_search_tool",
				"toolConfig.functionCallingConfig.allowedFunctionNames.0": "_1_search_tool",
				"contents.0.parts.0.functionCall.id": "cpa_gemini_0123456789abcdef012345" +
					"6789abcdef",
				"contents.0.parts.0.functionCall.name": "_1_search_tool",
				"contents.1.parts.0.functionResponse.id": "cpa_gemini_0123456789abcdef012345" +
					"6789abcdef",
				"contents.1.parts.0.functionResponse.name": "_1_search_tool",
			},
		},
		{
			name: "reused ID resolves against current call group",
			input: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"` +
				`first","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1",` +
				`"content":"one"}]},{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"` +
				`second","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1"` +
				`,"content":"two"}]}]}`,
			values: map[string]string{
				"contents.#": "4", "contents.1.parts.0.functionResponse.name": "first",
				"contents.3.parts.0.functionResponse.name":            "second",
				"contents.3.parts.0.functionResponse.response.result": "two",
			},
		},
		{
			name: "parallel results across user messages",
			input: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"` +
				`first","input":{}},{"type":"tool_use","id":"call_2","name":"second","input":{}}]},{"role":"` +
				`user","content":[{"type":"tool_result","tool_use_id":"call_2","content":"two"}]},{"role":"` +
				`system","content":"middle"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"` +
				`call_1","content":"one"}]}]}`,
			values: map[string]string{
				"contents.#": "2", "contents.1.parts.1.functionResponse.id": "call_1",
				"contents.1.parts.1.functionResponse.name": "first", "contents.1.parts.2.functionResponse.id": "call_2",
				"contents.1.parts.2.functionResponse.name": "second",
			},
			reminders: map[string]string{"contents.1.parts.0.text": "middle"},
		},
	}
	for _, target := range []struct {
		name, root, image string
		format            sdktranslator.Format
	}{
		{"Gemini", "", "inline_data", sdktranslator.FormatGemini},
		{"GeminiCLI", "request", "inlineData", sdktranslator.FormatGeminiCLI},
	} {
		for _, stream := range []bool{false, true} {
			for _, tc := range cases {
				t.Run(
					fmt.Sprintf("%s/stream=%t/%s", target.name, stream, tc.name), func(t *testing.T) {
						input := []byte(tc.input)
						body, err := sdktranslator.TranslateRequestChecked(
							context.Background(),
							sdktranslator.FormatClaude,
							target.format,
							"gemini-3-flash-preview",
							input,
							stream,
						)
						if err != nil || !gjson.ValidBytes(body) {
							t.Fatalf("registered checked translation=(%s, %v)", body, err)
						}
						legacy := sdktranslator.TranslateRequest(
							sdktranslator.FormatClaude, target.format, "gemini-3-flash-preview", input, stream,
						)
						if string(legacy) != string(body) {
							t.Fatalf(
								"registered byte and checked bodies differ: byte=%s, checked=%s",
								legacy,
								body,
							)
						}
						if err := internalsignature.ValidateGeminiFunctionCallPairing(body); err != nil {
							t.Fatalf("registered translation produced invalid pairing: %v; body=%s", err, body)
						}
						root := gjson.ParseBytes(body)
						if target.root != "" {
							root = root.Get(target.root)
						}
						values := tc.values
						if target.format == sdktranslator.FormatGemini && tc.gemini != nil {
							values = tc.gemini
						}
						for path, want := range values {
							path = strings.ReplaceAll(path, "{image}", target.image)
							if got := root.Get(path).String(); got != want {
								t.Fatalf("%s=%q, want %q; body=%s", path, got, want, body)
							}
						}
						for path, text := range tc.reminders {
							want := text
							if target.format == sdktranslator.FormatGemini {
								want = "<system-reminder>\n" + text + "\n</system-reminder>"
							}
							if got := root.Get(path).String(); got != want {
								t.Fatalf("%s=%q, want %q; body=%s", path, got, want, body)
							}
						}
					},
				)
			}
		}
	}
}

func TestClaudeGeminiUserTurnAttachmentContract(t *testing.T) {
	//goland:noinspection SpellCheckingInspection
	cases := []struct {
		name, content, errorType, data string
	}{
		{"container upload", `{"type":"container_upload","file_id":"file-1"}`, "container_upload", ""},
		{"file document", `{"type":"document","source":{"type":"file","file_id":"file-1"}}`, "document", ""},
		{
			"URL image",
			`{"type":"image","source":{"type":"url","url":"https://example.test/image.png"}}`,
			"image",
			"",
		},
		{"file image", `{"type":"image","source":{"type":"file","file_id":"file-1"}}`, "image", ""},
		{
			"empty text", `{"type":"text","text":""},{"type":"image","source":{"type":"file","file_id":"file-1"}}`,
			"image", "",
		},
		{
			"whitespace text",
			`{"type":"text","text":" \n\t "},{"type":"image","source":{"type":"file","file_id":"file-1"}}`, "image", "",
		},
		{
			"NBSP text", `{"type":"text","text":" "},{"type":"image","source":{"type":"file","file_id":"file-1"}}`,
			"image", "",
		},
		{
			"trailing whitespace",
			`{"type":"image","source":{"type":"url","url":"https://example.test/` +
				`image.png"}},{"type":"text","text":"  ` +
				`"}`,
			"image", "",
		},
		{
			"incomplete base64", `{"type":"image","source":{"type":"base64","media_type":"image/png","data":""}}`,
			"image", "",
		},
		{
			"base64 image", `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}`,
			"", "aGVsbG8=",
		},
		{
			"base64 PDF",
			`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}`, "",
			"JVBERi0xLjQK",
		},
		{
			"real text beside whitespace and attachment",
			`{"type":"text","text":"  "},{"type":"text","text":"keep"},{"type":` +
				`"image","source":{"type":"file","file_id":` +
				`"file-1"}}`,
			"", "",
		},
	}
	for _, target := range []struct {
		name, root, image string
		format            sdktranslator.Format
	}{
		{"Gemini", "", "inline_data", sdktranslator.FormatGemini},
		{"GeminiCLI", "request", "inlineData", sdktranslator.FormatGeminiCLI},
	} {
		for _, stream := range []bool{false, true} {
			for _, tc := range cases {
				t.Run(
					fmt.Sprintf("%s/stream=%t/%s", target.name, stream, tc.name), func(t *testing.T) {
						input := []byte(
							(`{"system":"top","messages":[{"role":"user","content":"history"},{"role":"` +
								`assistant","content":"answer"},{"role":"system","content":"system reminder"}` +
								`,{"role":"developer","content":"developer reminder"},{"role":"user","` +
								`content":[`) + tc.content + `]}]}`,
						)
						body, err := sdktranslator.TranslateRequestChecked(
							context.Background(),
							sdktranslator.FormatClaude,
							target.format,
							"gemini-3-flash-preview",
							input,
							stream,
						)
						if tc.errorType != "" {
							var unsupported *translatorcommon.UnsupportedPartError
							if !errors.As(
								err, &unsupported,
							) ||
								unsupported.Type !=
									tc.errorType ||
								unsupported.StatusCode() !=
									400 ||
								!unsupported.IsRequestScoped() ||
								len(body) !=
									0 {
								t.Fatalf(
									"emptied user turn=(%s, %v), want request-scoped 400 for %s", body, err,
									tc.errorType,
								)
							}
							if want := "unsupported content part: " + tc.errorType; err.Error() != want {
								t.Fatalf("error=%q, want %q", err.Error(), want)
							}
							return
						}
						if err != nil || !gjson.ValidBytes(body) {
							t.Fatalf("sendable user turn=(%s, %v)", body, err)
						}
						root := gjson.ParseBytes(body)
						if target.root != "" {
							root = root.Get(target.root)
						}
						parts := root.Get("contents.2.parts")
						if tc.data != "" {
							if got := parts.Get(
								"#(" +
									target.image +
									")." +
									target.image +
									".data",
							).String(); got !=
								tc.data {
								t.Fatalf("inline bytes=%q, want %q; body=%s", got, tc.data, body)
							}
						} else if got := parts.Get(`#(text=="keep").text`).String(); got != "keep" {
							t.Fatalf("real user text was not preserved: %s", body)
						}
					},
				)
			}
		}
	}
}

func TestUnsupportedUserAttachmentConformance(t *testing.T) {
	claudeFileID := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"earlier"` +
		`}]},{"role":"user","content":[{"type":"document","source":{"type":"fil` +
		`e","file_id":"file-1"}}]},{"role":"user","content":[{"type":"text","te` +
		`xt":"later"}]}]}`)
	openAIFileID := []byte((`{"messages":[{"role":"user","content":"earlier"},{"role":"user","content":[{"` +
		`type":"file","file":{"file_id":"file-1"}}]},{"role":"user","content":"later"}]}`))
	openAIEmptyFile := []byte((`{"messages":[{"role":"user","content":"earlier"},{"role":"user","content":[{"` +
		`type":"file","file":{"filename":"missing.pdf"}}]},{"role":"user","content":"later"}]}`))
	responsesFileID := []byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_te` +
		`xt","text":"earlier"}]},{"type":"message","role":"user","content":[{"t` +
		`ype":"input_file","file_id":"file-1"}]},{"type":"message","role":"user` +
		`","content":[{"type":"input_text","text":"later"}]}]}`)
	tests := []struct {
		name       string
		from, to   sdktranslator.Format
		input      []byte
		partType   string
		validInput []byte
		validPath  string
	}{
		{
			"Claude/Codex", sdktranslator.FormatClaude, sdktranslator.FormatCodex, claudeFileID, "document",
			[]byte(`{"messages":[{"role":"user","content":[{"type":"document","source":{"t` +
				`ype":"base64","media_type":"application/pdf","data":"aGVsbG8="}}]}]}`),
			"input.0.content.0.file_data",
		},
		{
			"Claude/Gemini", sdktranslator.FormatClaude, sdktranslator.FormatGemini, claudeFileID, "document",
			[]byte(`{"messages":[{"role":"user","content":[{"type":"document","source":{"t` +
				`ype":"base64","media_type":"application/pdf","data":"aGVsbG8="}}]}]}`),
			"contents.0.parts.0.inline_data.data",
		},
		{
			"Claude/OpenAI", sdktranslator.FormatClaude, sdktranslator.FormatOpenAI, claudeFileID, "document",
			[]byte(`{"messages":[{"role":"user","content":[{"type":"document","filename":"` +
				`document.pdf","source":{"type":"base64","media_type":"application/pdf"` +
				`,"data":"aGVsbG8="}}]}]}`),
			"messages.0.content.0.file.file_data",
		},
		{
			"Claude/Interactions", sdktranslator.FormatClaude, sdktranslator.FormatInteractions, claudeFileID,
			"document",
			[]byte(`{"messages":[{"role":"user","content":[{"type":"document","source":{"t` +
				`ype":"base64","media_type":"application/pdf","data":"aGVsbG8="}}]}]}`),
			"input.0.content.0.data",
		},
		{
			"OpenAI/Claude", sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, openAIFileID, "file",
			[]byte((`{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"document.pdf","` +
				`file_data":"data:application/pdf;base64,aGVsbG8="}}]}]}`)),
			"messages.0.content.0.source.data",
		},
		{
			"OpenAI/Gemini", sdktranslator.FormatOpenAI, sdktranslator.FormatGemini, openAIFileID, "file",
			[]byte((`{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"document.pdf","` +
				`file_data":"data:application/pdf;base64,aGVsbG8="}}]}]}`)),
			"contents.0.parts.0.inlineData.data",
		},
		{
			"OpenAI/Interactions", sdktranslator.FormatOpenAI, sdktranslator.FormatInteractions, openAIFileID, "file",
			[]byte((`{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"document.pdf","` +
				`file_data":"data:application/pdf;base64,aGVsbG8="}}]}]}`)),
			"input.0.content.0.data",
		},
		{
			"Responses/Claude", sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, responsesFileID,
			"input_file",
			[]byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_fi` +
				`le","filename":"document.pdf","file_data":"data:application/pdf;base64` +
				`,aGVsbG8="}]}]}`),
			"messages.0.content.0.source.data",
		},
		{
			"Responses/Interactions", sdktranslator.FormatOpenAIResponse, sdktranslator.FormatInteractions,
			responsesFileID, "input_file",
			[]byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_fi` +
				`le","filename":"document.pdf","file_data":"data:application/pdf;base64` +
				`,aGVsbG8="}]}]}`),
			"input.0.content.0.data",
		},
		{
			"Claude/Antigravity", sdktranslator.FormatClaude, sdktranslator.FormatAntigravity, claudeFileID, "document",
			[]byte(`{"messages":[{"role":"user","content":[{"type":"document","source":{"t` +
				`ype":"base64","media_type":"application/pdf","data":"aGVsbG8="}}]}]}`),
			"request.contents.0.parts.0.inlineData.data",
		},
		{
			"Claude/GeminiCLI", sdktranslator.FormatClaude, sdktranslator.FormatGeminiCLI, claudeFileID, "document",
			[]byte(`{"messages":[{"role":"user","content":[{"type":"document","source":{"t` +
				`ype":"base64","media_type":"application/pdf","data":"aGVsbG8="}}]}]}`),
			"request.contents.0.parts.0.inlineData.data",
		},
		{
			"OpenAI/Codex", sdktranslator.FormatOpenAI, sdktranslator.FormatCodex, openAIEmptyFile, "file",
			[]byte((`{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"document.pdf","` +
				`file_data":"data:application/pdf;base64,aGVsbG8="}}]}]}`)),
			"input.0.content.0.file_data",
		},
		{
			"OpenAI/Antigravity", sdktranslator.FormatOpenAI, sdktranslator.FormatAntigravity, openAIFileID, "file",
			[]byte((`{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"document.pdf","` +
				`file_data":"data:application/pdf;base64,aGVsbG8="}}]}]}`)),
			"request.contents.0.parts.0.inlineData.data",
		},
		{
			"OpenAI/GeminiCLI", sdktranslator.FormatOpenAI, sdktranslator.FormatGeminiCLI, openAIFileID, "file",
			[]byte((`{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"document.pdf","` +
				`file_data":"data:application/pdf;base64,aGVsbG8="}}]}]}`)),
			"request.contents.0.parts.0.inlineData.data",
		},
		{
			"Responses/Gemini", sdktranslator.FormatOpenAIResponse, sdktranslator.FormatGemini, responsesFileID,
			"input_file",
			[]byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_fi` +
				`le","filename":"document.pdf","file_data":"data:application/pdf;base64` +
				`,aGVsbG8="}]}]}`),
			"contents.0.parts.0.inline_data.data",
		},
		{
			"Responses/Antigravity", sdktranslator.FormatOpenAIResponse, sdktranslator.FormatAntigravity,
			responsesFileID, "input_file",
			[]byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_fi` +
				`le","filename":"document.pdf","file_data":"data:application/pdf;base64` +
				`,aGVsbG8="}]}]}`),
			"request.contents.0.parts.0.inlineData.data",
		},
		{
			"Responses/GeminiCLI", sdktranslator.FormatOpenAIResponse, sdktranslator.FormatGeminiCLI, responsesFileID,
			"input_file",
			[]byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_fi` +
				`le","filename":"document.pdf","file_data":"data:application/pdf;base64` +
				`,aGVsbG8="}]}]}`),
			"request.contents.0.parts.0.inline_data.data",
		},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream=%t", tt.name, stream), func(t *testing.T) {
					body, err := sdktranslator.TranslateRequestChecked(
						context.Background(), tt.from, tt.to, "test-model", tt.input, stream,
					)
					var unsupported *translatorcommon.UnsupportedPartError
					if !errors.As(
						err, &unsupported,
					) ||
						unsupported.Type !=
							tt.partType ||
						unsupported.StatusCode() !=
							400 ||
						!unsupported.IsRequestScoped() ||
						len(body) !=
							0 {
						t.Fatalf(
							"unsupported user turn = (%s, %v), want request-scoped 400 for %s",
							body,
							err,
							tt.partType,
						)
					}
					body, err = sdktranslator.TranslateRequestChecked(
						context.Background(), tt.from, tt.to, "test-model", tt.validInput, stream,
					)
					if err != nil || gjson.GetBytes(body, tt.validPath).String() == "" {
						t.Fatalf("valid inline document = (%s, %v), want preserved %s", body, err, tt.validPath)
					}
					if tt.name == "Responses/Antigravity" {
						part := gjson.GetBytes(body, "request.contents.0.parts.0")
						if part.Get("inlineData.mimeType").String() != "application/pdf" ||
							part.Get("inlineData.data").String() != "aGVsbG8=" ||
							part.Get("inline_data").
								Exists() ||
							part.Get("fileData").Exists() || part.Get("file_data").Exists() {
							t.Fatalf("Antigravity PDF must remain inline bytes: %s", part.Raw)
						}
					}
				},
			)
		}
	}
}

func TestRegisteredCodexRejectsUnsourcedFilesAndAudioAfterHistory(t *testing.T) {
	const history = `{"messages":[{"role":"system","content":"instruction"},{"role":"user","content":"earlier"},` +
		`{"role":"assistant","content":"ready"},{"role":"user","content":[`
	for _, tc := range []struct{ part, kind string }{
		{`{"type":"file","file":{"filename":"missing.pdf"}}`, "file"},
		{`{"type":"input_audio","input_audio":{"format":"wav"}}`, "input_audio"},
	} {
		for _, stream := range []bool{false, true} {
			body := []byte(history + tc.part + `]},{"role":"user","content":"later"}]}`)
			out, err := sdktranslator.TranslateRequestChecked(
				t.Context(), sdktranslator.FormatOpenAI, sdktranslator.FormatCodex, "synthetic", body, stream,
			)
			var unsupported *translatorcommon.UnsupportedPartError
			if len(out) != 0 || !errors.As(err, &unsupported) || unsupported.Type != tc.kind ||
				unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() {
				t.Fatalf("unsourced %s, stream=%t: %s, %v", tc.kind, stream, out, err)
			}
		}
	}
}

func TestMixedUserAttachmentPreservesText(t *testing.T) {
	claude := []byte(`{"messages":[{"role":"user","content":[{"type":"document","source":{"t` +
		`ype":"file","file_id":"file-1"}},{"type":"text","text":"keep"}]}]}`)
	chat := []byte(
		`{"messages":[{"role":"user","content":[{"type":"file","file":` +
			`{"file_id":"file-1"}},{"type":"text","text":` +
			`"keep"}]}]}`,
	)
	responses := []byte(
		`{"input":[{"role":"user","content":[{"type":"input_file","file_id":` +
			`"file-1"},{"type":"input_text","text":` +
			`"keep"}]}]}`,
	)
	for _, tt := range []struct {
		name     string
		from, to sdktranslator.Format
		input    []byte
		textPath string
	}{
		{
			"Claude/Antigravity", sdktranslator.FormatClaude, sdktranslator.FormatAntigravity, claude,
			"request.contents.0.parts.0.text",
		},
		{
			"Claude/GeminiCLI", sdktranslator.FormatClaude, sdktranslator.FormatGeminiCLI, claude,
			"request.contents.0.parts.0.text",
		},
		{"OpenAI/Codex", sdktranslator.FormatOpenAI, sdktranslator.FormatCodex, chat, "input.0.content.1.text"},
		{
			"OpenAI/Interactions", sdktranslator.FormatOpenAI, sdktranslator.FormatInteractions, chat,
			"input.0.content.0.text",
		},
		{
			"OpenAI/Antigravity", sdktranslator.FormatOpenAI, sdktranslator.FormatAntigravity, chat,
			"request.contents.0.parts.0.text",
		},
		{
			"OpenAI/GeminiCLI", sdktranslator.FormatOpenAI, sdktranslator.FormatGeminiCLI, chat,
			"request.contents.0.parts.0.text",
		},
		{
			"Responses/Gemini", sdktranslator.FormatOpenAIResponse, sdktranslator.FormatGemini, responses,
			"contents.0.parts.0.text",
		},
		{
			"Responses/Interactions", sdktranslator.FormatOpenAIResponse, sdktranslator.FormatInteractions, responses,
			"input.0.content.0.text",
		},
		{
			"Responses/Antigravity", sdktranslator.FormatOpenAIResponse, sdktranslator.FormatAntigravity, responses,
			"request.contents.0.parts.0.text",
		},
		{
			"Responses/GeminiCLI", sdktranslator.FormatOpenAIResponse, sdktranslator.FormatGeminiCLI, responses,
			"request.contents.0.parts.0.text",
		},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream=%t", tt.name, stream), func(t *testing.T) {
					body, err := sdktranslator.TranslateRequestChecked(
						context.Background(), tt.from, tt.to, "test-model", tt.input, stream,
					)
					if err != nil || gjson.GetBytes(body, tt.textPath).String() != "keep" {
						t.Fatalf("mixed user text = (%s, %v), want keep at %s", body, err, tt.textPath)
					}
					if tt.name == "OpenAI/Codex" {
						parts := gjson.GetBytes(body, "input.0.content").Array()
						if len(parts) != 2 || parts[0].Get("type").String() != "input_file" ||
							parts[0].Get("file_id").String() != "file-1" {
							t.Fatalf("supported file reference or content order changed: %s", body)
						}
					}
				},
			)
		}
	}
}

func TestUnsupportedUserAttachmentRejectsBlankText(t *testing.T) {
	claude := []byte(`{"messages":[{"role":"user","content":[{"type":"document","source":{"t` +
		`ype":"file","file_id":"file-1"}},{"type":"text","text":" \n\t "}]}]}`)
	chat := []byte(
		`{"messages":[{"role":"user","content":[{"type":"file","file":` +
			`{"file_id":"file-1"}},{"type":"text","text":" \n\t ` +
			`"}]}]}`,
	)
	for _, tt := range []struct {
		name     string
		from, to sdktranslator.Format
		input    []byte
		partType string
	}{
		{"Claude/Gemini", sdktranslator.FormatClaude, sdktranslator.FormatGemini, claude, "document"},
		{"Claude/GeminiCLI", sdktranslator.FormatClaude, sdktranslator.FormatGeminiCLI, claude, "document"},
		{"Claude/Antigravity", sdktranslator.FormatClaude, sdktranslator.FormatAntigravity, claude, "document"},
		{"OpenAI/Gemini", sdktranslator.FormatOpenAI, sdktranslator.FormatGemini, chat, "file"},
		{"OpenAI/Antigravity", sdktranslator.FormatOpenAI, sdktranslator.FormatAntigravity, chat, "file"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream=%t", tt.name, stream), func(t *testing.T) {
					body, err := sdktranslator.TranslateRequestChecked(
						context.Background(), tt.from, tt.to, "test-model", tt.input, stream,
					)
					var unsupported *translatorcommon.UnsupportedPartError
					if !errors.As(err, &unsupported) || unsupported.Type != tt.partType || len(body) != 0 {
						t.Fatalf("blank text must not hide unsupported attachment: body=%s, err=%v", body, err)
					}
				},
			)
		}
	}
}

func TestResponsesAudioToInteractions(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
				input := []byte(
					`{"input":[{"role":"user","content":[{"type":"input_audio",` +
						`"input_audio":{"format":"wav","data":` +
						`"aGVsbG8="}}]}]}`,
				)
				body, err := sdktranslator.TranslateRequestChecked(
					context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatInteractions,
					"test-model", input, stream,
				)
				if err != nil || gjson.GetBytes(body, "input.0.content.0.mime_type").String() != "audio/wav" ||
					gjson.GetBytes(body, "input.0.content.0.data").String() != "aGVsbG8=" {
					t.Fatalf("audio translation = (%s, %v), want inline WAV", body, err)
				}
			},
		)
	}
}

func TestInteractionsUserAttachmentsConformance(t *testing.T) {
	targets := []struct {
		name     string
		format   sdktranslator.Format
		textPath string
		filePath string
	}{
		{"Codex", sdktranslator.FormatCodex, "input.0.content.0.text", "input.0.content.0.file_data"},
		{"Gemini", sdktranslator.FormatGemini, "contents.0.parts.0.text", "contents.0.parts.0.inlineData.data"},
		{
			"Antigravity", sdktranslator.FormatAntigravity, "request.contents.0.parts.0.text",
			"request.contents.0.parts.0.inlineData.data",
		},
	}
	unsupported := []struct {
		name, input, partType string
	}{
		{
			"separate user turn",
			`{"input":[{"type":"user_input","content":[{"type":"text","text":"before"}]},{"type":"` +
				`model_output","content":[{"type":"text","text":"reply"}]},{"type":"user_input","content":[{"` +
				`type":"file","file":{"file_id":"file-1"}}]},{"type":"model_output","content":[{"type":"text"` +
				`,"text":"reply"}]},{"type":"user_input","content":[{"type":"text","text":"after"}]}]}`,
			"file",
		},
		{
			"nested user after model",
			`{"input":{"role":"model","steps":[{"type":"model_output","content":[{"` +
				`type":"image_url","image_url":{"url":""}}]},{"role":"user","steps":[{"` +
				`type":"user_input","content":[{"type":"image_url","image_url":{"url":"` +
				`"}}]}]}]}}`,
			"image_url",
		},
		{
			"unknown attachment type",
			`{"input":[{"type":"user_input","content":[{"type":"binary",` +
				`"mime_type":"application/pdf","data":` +
				`"aGVsbG8="}]}]}`,
			"binary",
		},
		{
			"unknown after instruction",
			`{"input":[{"type":"user_input","content":[{"type":"text","text":"before"}]},{"role":"system","` +
				`content":[{"type":"text","text":"instruction"}]},{"type":"user_input","content":[{"type":"` +
				`binary","data":"aGVsbG8="}]}]}`,
			"binary",
		},
		{
			"unknown before instruction",
			`{"input":[{"type":"user_input","content":[{"type":"binary","data":"aGVsbG8="}]},{"role":"` +
				`developer","content":[{"type":"text","text":"instruction"}]},{"type":"user_input","content":` +
				`[{"type":"text","text":"after"}]}]}`,
			"binary",
		},
		{
			"nested type system",
			`{"input":[{"type":"user_input","content":[{"type":"binary","data":"aGV` +
				`sbG8="}]},{"type":"system","steps":[{"type":"user_input","content":[{"` +
				`type":"text","text":"instruction"}]}]}]}`,
			"binary",
		},
		{
			"nested type developer",
			`{"input":[{"type":"user_input","content":[{"type":"binary","data":"aGV` +
				`sbG8="}]},{"type":"developer","steps":[{"type":"user_input","content":` +
				`[{"type":"text","text":"instruction"}]}]}]}`,
			"binary",
		},
		{
			"instruction type wins over user role",
			`{"input":[{"type":"user_input","content":[{"type":"binary","data":"aGV` +
				`sbG8="}]},{"type":"system","role":"user","content":[{"type":"text","te` +
				`xt":"instruction"}]}]}`,
			"binary",
		},
		{
			"empty audio",
			`{"input":[{"type":"user_input","content":[{"type":"input_audio","input_audio":{"format":"wav"}}]}]}`,
			"input_audio",
		},
		{
			"empty native inline data",
			`{"input":[{"type":"user_input","parts":[{"inlineData":{"mimeType":"application/pdf","data":""}}]}]}`,
			"inline_data",
		},
		{
			"native object ignored",
			`{"input":[{"type":"user_input","parts":{"inlineData":{"mimeType":"application/pdf","data":"aGVsbG8="}}}]}`,
			"inline_data",
		},
	}
	for _, target := range targets {
		for _, stream := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/stream=%t", target.name, stream), func(t *testing.T) {
					translate := func(input string) ([]byte, error) {
						return sdktranslator.TranslateRequestChecked(
							context.Background(), sdktranslator.FormatInteractions, target.format, "test-model",
							[]byte(input), stream,
						)
					}
					for _, tt := range unsupported {
						t.Run(
							tt.name, func(t *testing.T) {
								body, err := translate(tt.input)
								var rejected *translatorcommon.UnsupportedPartError
								if !errors.As(
									err, &rejected,
								) ||
									rejected.Type !=
										tt.partType ||
									rejected.StatusCode() !=
										400 ||
									!rejected.IsRequestScoped() ||
									len(body) !=
										0 {
									t.Fatalf(
										"unsupported user turn = (%s, %v), want request-scoped 400 for %s",
										body,
										err,
										tt.partType,
									)
								}
							},
						)
					}
					body, err := translate(
						`{"input":[{"type":"user_input","content":[{"type":"file","file":{"file` +
							`_id":"file-1"}},{"type":"text","text":"keep"}]}]}`,
					)
					if err != nil || gjson.GetBytes(body, target.textPath).String() != "keep" {
						t.Fatalf("mixed user turn = (%s, %v), want retained text", body, err)
					}
					body, err = translate(
						`{"input":[{"type":"user_input","content":[{"type":"file","file":{"file` +
							`_id":"file-1"}}]},{"type":"user_input","content":[{"type":"text","text` +
							`":"keep"}]}]}`,
					)
					if err != nil || gjson.GetBytes(body, target.textPath).String() != "keep" {
						t.Fatalf("adjacent user steps = (%s, %v), want retained text", body, err)
					}
					body, err = translate(
						`{"input":[{"type":"user_input","content":[{"type":"binary","data":` +
							`"aGVsbG8="},{"type":"text","text":` +
							`"keep"}]}]}`,
					)
					if err != nil || gjson.GetBytes(body, target.textPath).String() != "keep" {
						t.Fatalf("unknown attachment with text = (%s, %v), want retained text", body, err)
					}
					body, err = translate(
						`{"input":[{"type":"user_input","content":[{"type":"binary","data":"aGV` +
							`sbG8="}]},{"type":"user_input","content":[{"type":"text","text":"keep"` +
							`}]}]}`,
					)
					if err != nil || gjson.GetBytes(body, target.textPath).String() != "keep" {
						t.Fatalf(
							"adjacent unknown attachment and text = (%s, %v), want retained text",
							body,
							err,
						)
					}
					body, err = translate(
						`{"input":[{"type":"user_input","content":[{"type":"file","file":{"file` +
							`name":"document.pdf","file_data":"data:application/pdf;base64,aGVsbG8=` +
							`"}}]}]}`,
					)
					if err != nil || gjson.GetBytes(body, target.filePath).String() == "" {
						t.Fatalf("valid file = (%s, %v), want preserved document", body, err)
					}
					body, err = translate(
						`{"input":[{"type":"user_input","content":[{"type":"text","text":"keep"` +
							`}],"parts":[{"type":"image","mime_type":"image/png","data":"aGVsbG8="}` +
							`]}]}`,
					)
					if target.name == "Codex" {
						if err != nil || gjson.GetBytes(body, target.textPath).String() != "keep" {
							t.Fatalf("Codex content precedence = (%s, %v), want retained text", body, err)
						}
						body, err = translate(
							`{"input":[{"type":"user_input","parts":[{"type":"image","mime_type":` +
								`"image/png","data":"aGVsbG8="}],"text":` +
								`"keep"}]}`,
						)
						if err != nil || gjson.GetBytes(body, target.textPath).String() != "keep" {
							t.Fatalf("Codex text fallback = (%s, %v), want retained text", body, err)
						}
					} else {
						var rejected *translatorcommon.UnsupportedPartError
						if !errors.As(err, &rejected) || rejected.Type != "image" || len(body) != 0 {
							t.Fatalf(
								"native parts precedence = (%s, %v), want request-scoped image rejection", body, err,
							)
						}
					}
				},
			)
		}
	}
	for _, target := range targets[1:] {
		t.Run(
			target.name+"/native files", func(t *testing.T) {
				for _, tt := range []struct{ input, path string }{
					{
						`{"input":[{"type":"user_input","parts":[{"inlineData":{"mimeType":` +
							`"application/pdf","data":` +
							`"aGVsbG8="}}]}]}`,
						target.filePath,
					},
					{
						`{"input":[{"type":"user_input","parts":[{"fileData":{"mimeType":"application/pdf","` +
							`fileUri":"gs://bucket/document.pdf"}}]}]}`,
						strings.Replace(target.filePath, "inlineData.data", "fileData.fileUri", 1),
					},
				} {
					body, err := sdktranslator.TranslateRequestChecked(
						context.Background(), sdktranslator.FormatInteractions, target.format, "test-model",
						[]byte(tt.input), false,
					)
					if err != nil || gjson.GetBytes(body, tt.path).String() == "" {
						t.Fatalf("native file = (%s, %v), want preserved %s", body, err, tt.path)
					}
				}
			},
		)
	}
}

func TestToolOnlyRequestConformance(t *testing.T) {
	for _, protocol := range protocolFixtures() {
		for _, test := range toolFixtureCases() {
			t.Run(
				protocol.name+"/"+test.name, func(t *testing.T) {
					request := protocol.requestJSON(test.calls)
					assertCanonicalToolRequest(t, protocol.request(request), test.calls)
				},
			)
		}
	}
}

func TestToolOnlyResponseStreamMatchesNonStream(t *testing.T) {
	for _, protocol := range protocolFixtures() {
		for _, test := range toolFixtureCases() {
			t.Run(
				protocol.name+"/"+test.name, func(t *testing.T) {
					originalRequest := protocol.requestJSON(test.calls)
					var state any
					var translated [][]byte
					for _, event := range codexToolStream(test.calls, "response.completed") {
						translated = append(translated, protocol.stream(originalRequest, event, &state)...)
					}

					stream := protocol.normalizeStream(t, translated)
					final := protocol.normalizeFinal(
						t,
						protocol.nonStream(
							originalRequest,
							codexToolTerminal(test.calls, "response.completed"),
						),
					)
					assertToolOnlyResponse(t, stream, test.calls, protocol.stopReason)
					assertToolOnlyResponse(t, final, test.calls, protocol.stopReason)
					if fmt.Sprint(stream.Calls) != fmt.Sprint(final.Calls) {
						t.Fatalf("stream calls = %#v, non-stream calls = %#v", stream.Calls, final.Calls)
					}
				},
			)
		}
	}
}

func TestToolOnlyStreamTerminalAliases(t *testing.T) {
	for _, protocol := range protocolFixtures() {
		for _, terminalType := range []string{"response.completed", "response.done", "response.incomplete"} {
			t.Run(
				protocol.name+"/"+terminalType, func(t *testing.T) {
					calls := toolFixtureCases()[0].calls
					originalRequest := protocol.requestJSON(calls)
					var state any
					var translated [][]byte
					for _, event := range codexToolStream(calls, terminalType) {
						translated = append(translated, protocol.stream(originalRequest, event, &state)...)
					}
					assertSingleStreamTerminal(t, protocol.normalizeStream(t, translated), translated)
				},
			)
		}
	}
}

func TestToolOnlyStreamSuppressesDuplicateTerminal(t *testing.T) {
	for _, protocol := range protocolFixtures() {
		t.Run(
			protocol.name, func(t *testing.T) {
				calls := toolFixtureCases()[0].calls
				originalRequest := protocol.requestJSON(calls)
				var state any
				var translated [][]byte
				for _, event := range codexToolStream(calls, "response.completed") {
					translated = append(translated, protocol.stream(originalRequest, event, &state)...)
				}
				translated = append(
					translated,
					protocol.stream(
						originalRequest, codexSSE(string(codexToolTerminal(calls, "response.done"))), &state,
					)...,
				)
				assertSingleStreamTerminal(t, protocol.normalizeStream(t, translated), translated)
			},
		)
	}
}

func assertSingleStreamTerminal(t *testing.T, response normalizedResponse, output [][]byte) {
	t.Helper()
	if response.TerminalCount != 1 {
		t.Fatalf("terminal count = %d, want 1; output=%q", response.TerminalCount, output)
	}
	if response.StopMetadataCount != 1 {
		t.Fatalf("stop metadata count = %d, want 1; output=%q", response.StopMetadataCount, output)
	}
}

func protocolFixtures() []protocolFixture {
	return []protocolFixture{
		{
			name: "openai-chat",
			request: func(raw []byte) []byte {
				return codexchat.ConvertOpenAIRequestToCodex("gpt-5.6-sol", raw, true)
			},
			stream: func(original, event []byte, state *any) [][]byte {
				return codexchat.ConvertCodexResponseToOpenAI(
					context.Background(), "gpt-5.6-sol", original, nil, event, state,
				)
			},
			nonStream: func(original, terminal []byte) []byte {
				return codexchat.ConvertCodexResponseToOpenAINonStream(
					context.Background(), "gpt-5.6-sol", original, nil, terminal, nil,
				)
			},
			requestJSON:     openAIChatRequest,
			normalizeStream: normalizeOpenAIChatStream,
			normalizeFinal:  normalizeOpenAIChatFinal,
			stopReason:      "tool_calls",
		},
		{
			name: "openai-responses",
			request: func(raw []byte) []byte {
				return codexresponses.ConvertOpenAIResponsesRequestToCodex("gpt-5.6-sol", raw, true)
			},
			stream: func(original, event []byte, state *any) [][]byte {
				return codexresponses.ConvertCodexResponseToOpenAIResponses(
					context.Background(), "gpt-5.6-sol", original, nil, event, state,
				)
			},
			nonStream: func(original, terminal []byte) []byte {
				return codexresponses.ConvertCodexResponseToOpenAIResponsesNonStream(
					context.Background(), "gpt-5.6-sol", original, nil, terminal, nil,
				)
			},
			requestJSON:     openAIResponsesRequest,
			normalizeStream: normalizeOpenAIResponsesStream,
			normalizeFinal:  normalizeOpenAIResponsesFinal,
			stopReason:      "completed",
		},
		{
			name: "anthropic-messages",
			request: func(raw []byte) []byte {
				return codexclaude.ConvertClaudeRequestToCodex("gpt-5.6-sol", raw, true)
			},
			stream: func(original, event []byte, state *any) [][]byte {
				return codexclaude.ConvertCodexResponseToClaude(
					context.Background(), "gpt-5.6-sol", original, nil, event, state,
				)
			},
			nonStream: func(original, terminal []byte) []byte {
				return codexclaude.ConvertCodexResponseToClaudeNonStream(
					context.Background(), "gpt-5.6-sol", original, nil, terminal, nil,
				)
			},
			requestJSON:     anthropicMessagesRequest,
			normalizeStream: normalizeAnthropicStream,
			normalizeFinal:  normalizeAnthropicFinal,
			stopReason:      "tool_use",
		},
	}
}

func toolFixtureCases() []struct {
	name  string
	calls []toolFixture
} {
	calls := []toolFixture{
		{ID: "call_weather", Name: "weather", Arguments: `{"city":"北京"}`, Result: "sunny"},
		{ID: "call_time", Name: "time", Arguments: `{"zone":"UTC"}`, Result: "12:00"},
	}
	return []struct {
		name  string
		calls []toolFixture
	}{
		{name: "single", calls: calls[:1]},
		{name: "parallel", calls: calls},
	}
}

func openAIChatRequest(calls []toolFixture) []byte {
	var toolCalls strings.Builder
	var results strings.Builder
	var tools strings.Builder
	for index, call := range calls {
		if index > 0 {
			toolCalls.WriteByte(',')
			results.WriteByte(',')
			tools.WriteByte(',')
		}
		_, _ = fmt.Fprintf(
			&toolCalls,
			`{"id":%s,"type":"function","function":{"name":%s,"arguments":%s}}`,
			strconv.Quote(call.ID),
			strconv.Quote(call.Name),
			strconv.Quote(call.Arguments),
		)
		_, _ = fmt.Fprintf(
			&results,
			`{"role":"tool","tool_call_id":%s,"content":%s}`,
			strconv.Quote(call.ID),
			strconv.Quote(call.Result),
		)
		_, _ = fmt.Fprintf(
			&tools,
			`{"type":"function","function":{"name":%s,"parameters":{"type":"object"}}}`,
			strconv.Quote(call.Name),
		)
	}
	return []byte(fmt.Sprintf(
		`{"model":"gpt-5.6-sol","stream":true,"messages":[{"role":"user","content":"Use tools"},{"role":"`+
			`assistant","content":null,"tool_calls":[%s]},%s],"tools":[%s]}`,
		toolCalls.String(), results.String(), tools.String(),
	))
}

func openAIResponsesRequest(calls []toolFixture) []byte {
	var input strings.Builder
	var tools strings.Builder
	input.WriteString(`{"type":"message","role":"user","content":[{"type":"input_text","text":"Use tools"}]}`)
	for index, call := range calls {
		_, _ = fmt.Fprintf(
			&input,
			`,{"type":"function_call","call_id":%s,"name":%s,"arguments":%s}`,
			strconv.Quote(call.ID),
			strconv.Quote(call.Name),
			strconv.Quote(call.Arguments),
		)
		if index > 0 {
			tools.WriteByte(',')
		}
		_, _ = fmt.Fprintf(
			&tools,
			`{"type":"function","name":%s,"parameters":{"type":"object"}}`,
			strconv.Quote(call.Name),
		)
	}
	for _, call := range calls {
		_, _ = fmt.Fprintf(
			&input,
			`,{"type":"function_call_output","call_id":%s,"output":%s}`,
			strconv.Quote(call.ID),
			strconv.Quote(call.Result),
		)
	}
	return []byte(fmt.Sprintf(
		`{"model":"gpt-5.6-sol","stream":true,"input":[%s],"tools":[%s]}`,
		input.String(), tools.String(),
	))
}

func anthropicMessagesRequest(calls []toolFixture) []byte {
	var toolUse strings.Builder
	var toolResults strings.Builder
	var tools strings.Builder
	for index, call := range calls {
		if index > 0 {
			toolUse.WriteByte(',')
			toolResults.WriteByte(',')
			tools.WriteByte(',')
		}
		_, _ = fmt.Fprintf(
			&toolUse,
			`{"type":"tool_use","id":%s,"name":%s,"input":%s}`,
			strconv.Quote(call.ID),
			strconv.Quote(call.Name),
			call.Arguments,
		)
		_, _ = fmt.Fprintf(
			&toolResults,
			`{"type":"tool_result","tool_use_id":%s,"content":%s}`,
			strconv.Quote(call.ID),
			strconv.Quote(call.Result),
		)
		_, _ = fmt.Fprintf(
			&tools,
			`{"name":%s,"input_schema":{"type":"object"}}`,
			strconv.Quote(call.Name),
		)
	}
	return []byte(fmt.Sprintf(
		`{"model":"gpt-5.6-sol","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"`+
			`Use tools"}]},{"role":"assistant","content":[%s]},{"role":"user","content":[%s]}],"tools":[%s]}`,
		toolUse.String(), toolResults.String(), tools.String(),
	))
}

func assertCanonicalToolRequest(t *testing.T, raw []byte, expected []toolFixture) {
	t.Helper()
	items := gjson.GetBytes(raw, "input").Array()
	calls := make([]normalizedCall, 0, len(expected))
	outputs := make(
		[]struct {
			ID     string
			Result string
		}, 0, len(expected),
	)
	seenOutput := false
	for _, item := range items {
		switch item.Get("type").String() {
		case "message":
			if item.Get("role").String() == "assistant" && len(item.Get("content").Array()) == 0 {
				t.Fatalf("empty assistant message was emitted: %s", item.Raw)
			}
		case "function_call":
			if seenOutput {
				t.Fatalf("function call was emitted after a tool result: %s", raw)
			}
			calls = append(
				calls, normalizedCall{
					ID:        item.Get("call_id").String(),
					Name:      item.Get("name").String(),
					Arguments: item.Get("arguments").String(),
				},
			)
		case "function_call_output":
			seenOutput = true
			outputs = append(
				outputs, struct {
					ID     string
					Result string
				}{ID: item.Get("call_id").String(), Result: item.Get("output").String()},
			)
		}
	}
	if len(calls) != len(expected) || len(outputs) != len(expected) {
		t.Fatalf("calls=%#v outputs=%#v, want %d pairs; request=%s", calls, outputs, len(expected), raw)
	}
	for index, want := range expected {
		if calls[index] != (normalizedCall{ID: want.ID, Name: want.Name, Arguments: want.Arguments}) {
			t.Fatalf("call %d = %#v, want %#v", index, calls[index], want)
		}
		if outputs[index].ID != want.ID || outputs[index].Result != want.Result {
			t.Fatalf("output %d = %#v, want id=%q result=%q", index, outputs[index], want.ID, want.Result)
		}
	}
}

func codexToolStream(calls []toolFixture, terminalType string) [][]byte {
	events := [][]byte{
		codexSSE(
			`{"type":"response.created","response":{"id":"resp_tools","model":"gpt-5.6-sol","created_at":1700000000}}`,
		),
	}
	for index, call := range calls {
		events = append(
			events, codexSSE(
				fmt.Sprintf(
					`{"type":"response.output_item.added","output_index":%d,"item":{"id":"i`+
						`tem_%d","type":"function_call","call_id":%s,"name":%s,"arguments":""}}`,
					index, index, strconv.Quote(call.ID), strconv.Quote(call.Name),
				),
			),
		)
	}
	for fragmentIndex := range 2 {
		for index, call := range calls {
			fragments := splitArguments(call.Arguments)
			events = append(
				events, codexSSE(
					fmt.Sprintf(
						`{"type":"response.function_call_arguments.delta","item_id":"item_%d",`+
							`"output_index":%d,"delta":`+
							`%s}`,
						index,
						index,
						strconv.Quote(fragments[fragmentIndex]),
					),
				),
			)
		}
	}
	for index, call := range calls {
		events = append(
			events,
			codexSSE(
				fmt.Sprintf(
					`{"type":"response.function_call_arguments.done","item_id":"item_%d",`+
						`"output_index":%d,"arguments":`+
						`%s}`,
					index,
					index,
					strconv.Quote(call.Arguments),
				),
			),
			codexSSE(
				fmt.Sprintf(
					`{"type":"response.output_item.done","output_index":%d,"item":{"id":"it`+
						`em_%d","type":"function_call","call_id":%s,"name":%s,"arguments":%s}}`,
					index,
					index,
					strconv.Quote(call.ID),
					strconv.Quote(call.Name),
					strconv.Quote(call.Arguments),
				),
			),
		)
	}
	return append(events, codexSSE(string(codexToolTerminal(calls, terminalType))))
}

func codexToolTerminal(calls []toolFixture, terminalType string) []byte {
	status := "completed"
	if terminalType == "response.incomplete" {
		status = "incomplete"
	}
	var output strings.Builder
	for index, call := range calls {
		if index > 0 {
			output.WriteByte(',')
		}
		_, _ = fmt.Fprintf(
			&output,
			`{"id":"item_%d","type":"function_call","call_id":%s,"name":%s,"arguments":%s}`,
			index, strconv.Quote(call.ID), strconv.Quote(call.Name), strconv.Quote(call.Arguments),
		)
	}
	incomplete := ""
	if terminalType == "response.incomplete" {
		incomplete = `,"incomplete_details":{"reason":"max_output_tokens"}`
	}
	return []byte(fmt.Sprintf(
		`{"type":%s,"response":{"id":"resp_tools","model":"gpt-5.6-sol","status`+
			`":%s,"output":[%s],"usage":{"input_tokens":5,"output_tokens":7,"total_`+
			`tokens":12}%s}}`,
		strconv.Quote(terminalType), strconv.Quote(status), output.String(), incomplete,
	))
}

func codexSSE(payload string) []byte {
	return []byte("data: " + payload)
}

func splitArguments(arguments string) [2]string {
	middle := len(arguments) / 2
	for middle < len(arguments) && arguments[middle]&0xc0 == 0x80 {
		middle++
	}
	return [2]string{arguments[:middle], arguments[middle:]}
}

func normalizeOpenAIChatStream(t *testing.T, chunks [][]byte) normalizedResponse {
	t.Helper()
	response := normalizedResponse{}
	calls := make(map[int]*normalizedCall)
	for _, chunk := range chunks {
		if len(chunk) == 0 {
			continue
		}
		if !gjson.ValidBytes(chunk) {
			t.Fatalf("invalid Chat chunk: %q", chunk)
		}
		root := gjson.ParseBytes(chunk)
		if content := root.Get("choices.0.delta.content"); content.Exists() && content.String() != "" {
			response.Text += content.String()
		}
		for _, item := range root.Get("choices.0.delta.tool_calls").Array() {
			index := int(item.Get("index").Int())
			call := calls[index]
			if call == nil {
				call = &normalizedCall{}
				calls[index] = call
			}
			if value := item.Get("id").String(); value != "" {
				call.ID = value
			}
			if value := item.Get("function.name").String(); value != "" {
				call.Name = value
			}
			call.Arguments += item.Get("function.arguments").String()
		}
		if finishReason := root.Get("choices.0.finish_reason").String(); finishReason != "" {
			response.TerminalCount++
			response.StopMetadataCount++
			response.StopReason = finishReason
		}
	}
	for index := 0; index < len(calls); index++ {
		if calls[index] == nil {
			t.Fatalf("missing Chat tool call index %d", index)
		}
		response.Calls = append(response.Calls, *calls[index])
	}
	return response
}

func normalizeOpenAIChatFinal(t *testing.T, raw []byte) normalizedResponse {
	t.Helper()
	if !gjson.ValidBytes(raw) {
		t.Fatalf("invalid Chat response: %q", raw)
	}
	response := normalizedResponse{
		Text:              gjson.GetBytes(raw, "choices.0.message.content").String(),
		StopReason:        gjson.GetBytes(raw, "choices.0.finish_reason").String(),
		TerminalCount:     1,
		StopMetadataCount: 1,
	}
	for _, item := range gjson.GetBytes(raw, "choices.0.message.tool_calls").Array() {
		response.Calls = append(
			response.Calls, normalizedCall{
				ID:        item.Get("id").String(),
				Name:      item.Get("function.name").String(),
				Arguments: item.Get("function.arguments").String(),
			},
		)
	}
	return response
}

func normalizeOpenAIResponsesStream(t *testing.T, chunks [][]byte) normalizedResponse {
	t.Helper()
	response := normalizedResponse{}
	calls := make(map[int]*normalizedCall)
	for _, chunk := range chunks {
		for _, payload := range sseDataPayloads(t, chunk) {
			root := gjson.ParseBytes(payload)
			switch root.Get("type").String() {
			case "response.output_item.added":
				item := root.Get("item")
				if item.Get("type").String() != "function_call" {
					continue
				}
				index := int(root.Get("output_index").Int())
				calls[index] = &normalizedCall{
					ID:   item.Get("call_id").String(),
					Name: item.Get("name").String(),
				}
			case "response.function_call_arguments.delta":
				index := int(root.Get("output_index").Int())
				if calls[index] == nil {
					t.Fatalf("Responses arguments delta targets missing index %d", index)
				}
				calls[index].Arguments += root.Get("delta").String()
			case "response.output_text.delta":
				response.Text += root.Get("delta").String()
			case "response.completed", "response.done":
				response.TerminalCount++
				response.StopMetadataCount++
				response.StopReason = "completed"
			case "response.incomplete":
				response.TerminalCount++
				response.StopMetadataCount++
				response.StopReason = "incomplete"
			}
		}
	}
	for index := 0; index < len(calls); index++ {
		if calls[index] == nil {
			t.Fatalf("missing Responses tool call index %d", index)
		}
		response.Calls = append(response.Calls, *calls[index])
	}
	return response
}

func normalizeOpenAIResponsesFinal(t *testing.T, raw []byte) normalizedResponse {
	t.Helper()
	if !gjson.ValidBytes(raw) {
		t.Fatalf("invalid Responses response: %q", raw)
	}
	response := normalizedResponse{
		StopReason:        "completed",
		TerminalCount:     1,
		StopMetadataCount: 1,
	}
	for _, item := range gjson.GetBytes(raw, "output").Array() {
		switch item.Get("type").String() {
		case "function_call":
			response.Calls = append(
				response.Calls, normalizedCall{
					ID:        item.Get("call_id").String(),
					Name:      item.Get("name").String(),
					Arguments: item.Get("arguments").String(),
				},
			)
		case "message":
			response.Text += item.Get("content.0.text").String()
		}
	}
	return response
}

func normalizeAnthropicStream(t *testing.T, chunks [][]byte) normalizedResponse {
	t.Helper()
	response := normalizedResponse{}
	calls := make(map[int]*normalizedCall)
	for _, chunk := range chunks {
		for _, payload := range sseDataPayloads(t, chunk) {
			root := gjson.ParseBytes(payload)
			switch root.Get("type").String() {
			case "content_block_start":
				index := int(root.Get("index").Int())
				switch root.Get("content_block.type").String() {
				case "tool_use":
					calls[index] = &normalizedCall{
						ID:   root.Get("content_block.id").String(),
						Name: root.Get("content_block.name").String(),
					}
				case "text":
					response.Text += root.Get("content_block.text").String()
				}
			case "content_block_delta":
				index := int(root.Get("index").Int())
				switch root.Get("delta.type").String() {
				case "input_json_delta":
					if calls[index] == nil {
						t.Fatalf("Anthropic arguments delta targets missing index %d", index)
					}
					calls[index].Arguments += root.Get("delta.partial_json").String()
				case "text_delta":
					response.Text += root.Get("delta.text").String()
				}
			case "message_delta":
				response.StopMetadataCount++
				response.StopReason = root.Get("delta.stop_reason").String()
			case "message_stop":
				response.TerminalCount++
			}
		}
	}
	for index := 0; index < len(calls); index++ {
		if calls[index] == nil {
			t.Fatalf("missing Anthropic tool call index %d", index)
		}
		response.Calls = append(response.Calls, *calls[index])
	}
	return response
}

func normalizeAnthropicFinal(t *testing.T, raw []byte) normalizedResponse {
	t.Helper()
	if !gjson.ValidBytes(raw) {
		t.Fatalf("invalid Anthropic response: %q", raw)
	}
	response := normalizedResponse{
		StopReason:        gjson.GetBytes(raw, "stop_reason").String(),
		TerminalCount:     1,
		StopMetadataCount: 1,
	}
	for _, block := range gjson.GetBytes(raw, "content").Array() {
		switch block.Get("type").String() {
		case "tool_use":
			response.Calls = append(
				response.Calls, normalizedCall{
					ID:        block.Get("id").String(),
					Name:      block.Get("name").String(),
					Arguments: block.Get("input").Raw,
				},
			)
		case "text":
			response.Text += block.Get("text").String()
		}
	}
	return response
}

func sseDataPayloads(t *testing.T, chunk []byte) [][]byte {
	t.Helper()
	var payloads [][]byte
	for block := range strings.SplitSeq(strings.ReplaceAll(string(chunk), "\r\n", "\n"), "\n\n") {
		for line := range strings.SplitSeq(block, "\n") {
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := []byte(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			if len(payload) == 0 || string(payload) == "[DONE]" {
				continue
			}
			if !gjson.ValidBytes(payload) {
				t.Fatalf("invalid SSE data payload: %q", payload)
			}
			payloads = append(payloads, payload)
		}
	}
	return payloads
}

func assertToolOnlyResponse(
	t *testing.T,
	response normalizedResponse,
	expected []toolFixture,
	stopReason string,
) {
	t.Helper()
	if response.Text != "" {
		t.Fatalf("tool-only response contains text %q", response.Text)
	}
	if response.StopReason != stopReason {
		t.Fatalf("stop reason = %q, want %q", response.StopReason, stopReason)
	}
	if response.TerminalCount != 1 || response.StopMetadataCount != 1 {
		t.Fatalf(
			"terminal count=%d stop metadata=%d, want 1/1",
			response.TerminalCount,
			response.StopMetadataCount,
		)
	}
	if len(response.Calls) != len(expected) {
		t.Fatalf("calls = %#v, want %d", response.Calls, len(expected))
	}
	for index, want := range expected {
		expectedCall := normalizedCall{ID: want.ID, Name: want.Name, Arguments: want.Arguments}
		if response.Calls[index] != expectedCall {
			t.Fatalf("call %d = %#v, want %#v", index, response.Calls[index], expectedCall)
		}
	}
}

func TestClaudeDocumentAndGenerationRegisteredRequests(t *testing.T) {
	input := []byte(
		(`{"max_tokens":9007199254740993,"stop_sequences":["stop",9,"","end"],"output_config":{"format":{` +
			`"type":"json_schema","schema":{"type":"object"}}},"messages":[{"role":"user","content":[{` +
			`"type":"document","title":"note","source":{"type":"text","text":"plain document"}}]},{` +
			`"role":"assistant","content":[{"type":"tool_use","name":"lookup","id":"call_doc"}]},{"role":"user",` +
			`"content":[{"type":"tool_result","tool_use_id":"call_doc","is_error":true,"content":[{"type":"text",` +
			`"text":"failed lookup"},{"type":"document","source":{"type":"base64","media_type":"application/pdf",` +
			`"data":"JVBERi0xLjQK"}}]}]}]}`),
	)
	for _, target := range []struct {
		format                    sdktranslator.Format
		prefix, schema, errorPath string
	}{
		{sdktranslator.FormatGemini, "", "responseJsonSchema", ".text"},
		{sdktranslator.FormatAntigravity, "request.", "responseSchema", ".text"},
	} {
		t.Run(
			string(target.format), func(t *testing.T) {
				body, err := sdktranslator.TranslateRequestChecked(
					t.Context(), sdktranslator.FormatClaude, target.format, "gemini-3-flash-preview", input, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				for path, want := range map[string]string{
					"contents.0.parts.0.text": "Title: note\nplain " +
						"document",
					"contents.1.parts.0.functionCall.args":                                  "{}",
					"contents.2.parts.0.functionResponse.id":                                "call_doc",
					"contents.2.parts.0.functionResponse.response.error" + target.errorPath: "failed lookup",
					"contents.2.parts.0.functionResponse.parts.0.inlineData.mimeType":       "application/pdf",
					"contents.2.parts.0.functionResponse.parts.0.inlineData.data":           "JVBERi0xLjQK",
					"generationConfig.maxOutputTokens":                                      "9007199254740993",
					"generationConfig.stopSequences":                                        `["stop","end"]`,
					"generationConfig." + target.schema + ".type":                           "object",
				} {
					if got := gjson.GetBytes(body, target.prefix+path).String(); got != want {
						t.Fatalf("%s = %q, want %q, body=%s", path, got, want, body)
					}
				}
				if gjson.GetBytes(body, target.prefix+"contents.2.parts.0.functionResponse.response.result").Exists() {
					t.Fatalf("failed result presented as success: %s", body)
				}
				success, err := sjson.SetBytes(input, "messages.2.content.0.is_error", false)
				if err != nil {
					t.Fatal(err)
				}
				body, err = sdktranslator.TranslateRequestChecked(
					t.Context(), sdktranslator.FormatClaude, target.format, "gemini-3-flash-preview", success, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				result := gjson.GetBytes(body, target.prefix+"contents.2.parts.0.functionResponse")
				if result.Get("response.error").Exists() ||
					result.Get("response.result.text").String() != "failed lookup" ||
					result.Get("parts.0.inlineData.data").String() != "JVBERi0xLjQK" {
					t.Fatalf("successful result lost text or separated media: %s", result.Raw)
				}
			},
		)
	}
}

func TestGeminiRoleAliasesReachRegisteredTargets(t *testing.T) {
	input := []byte(
		(`{"contents":[{"parts":[{"function_call":{"name":"lookup","id":"call_role","args":{}}}]},{` +
			`"role":"function","parts":[{"function_response":{"name":"lookup","id":"call_role","response":{` +
			`"result":"ok"}}}]}]}`),
	)
	for _, target := range []struct {
		format       sdktranslator.Format
		call, result string
	}{
		{sdktranslator.FormatClaude, "messages.0.content.0.id", "messages.1.content.0.tool_use_id"},
		{sdktranslator.FormatCodex, "input.0.call_id", "input.1.call_id"},
		{sdktranslator.FormatOpenAI, "messages.0.tool_calls.0.id", "messages.1.tool_call_id"},
	} {
		t.Run(
			string(target.format), func(t *testing.T) {
				out, err := sdktranslator.TranslateRequestChecked(
					t.Context(), sdktranslator.FormatGemini, target.format, "synthetic", input, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				if gjson.GetBytes(out, target.call).String() != "call_role" || gjson.GetBytes(
					out, target.result,
				).String() != "call_role" {
					t.Fatalf("tool history lost the original call: %s", out)
				}
			},
		)
	}
}

func TestGoogleInteractionsFinalUsageAtRegisteredEntry(t *testing.T) {
	for _, from := range []sdktranslator.Format{sdktranslator.FormatGemini, sdktranslator.FormatAntigravity} {
		t.Run(
			string(from), func(t *testing.T) {
				for _, late := range []bool{false, true} {
					var state any
					translate := func(frame string) [][]byte {
						return sdktranslator.TranslateStream(
							t.Context(), from, sdktranslator.FormatInteractions, "synthetic", nil, nil, []byte(frame),
							&state,
						)
					}
					const text = `data: {"candidates":[{"content":{"parts":[{"text":"hello"}]},"finishReason":""}],` +
						`"usageMetadata":{"promptTokenCount":5,"totalTokenCount":5}}`
					if streams := translate(text); !strings.Contains(
						streamsAsText(streams), "hello",
					) || strings.Contains(streamsAsText(streams), "interaction.completed") {
						t.Fatalf("content frame ended early: %q", streams)
					}
					if streams := translate(`data: {"candidates":[{"finishReason":"STOP"}]}`); strings.Contains(
						streamsAsText(streams), "interaction.completed",
					) {
						t.Fatalf("finish frame ended before final usage: %q", streams)
					}
					total := "5"
					var all [][]byte
					if late {
						total = "8"
						all = append(
							all,
							translate(
								`data: {"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,`+
									`"totalTokenCount":8}}`,
							)...,
						)
					}
					all = append(all, translate(`[DONE]`)...)
					all = append(all, translate(`data: [DONE]`)...)
					terminals := 0
					for _, event := range all {
						_, data, ok := strings.Cut(string(event), "data: ")
						if !ok || gjson.Get(data, "event_type").String() != "interaction.completed" {
							continue
						}
						terminals++
						if gjson.Get(data, "interaction.usage.total_tokens").String() != total {
							t.Fatalf("incorrect usage: %s", data)
						}
					}
					if terminals != 1 {
						t.Fatalf("want one terminal event, got %q", all)
					}
				}
			},
		)
	}
}

func streamsAsText(chunks [][]byte) string {
	var out strings.Builder
	for _, chunk := range chunks {
		out.Write(chunk)
	}
	return out.String()
}

func TestAntigravitySearchUsesBoundCapability(t *testing.T) {
	for _, tc := range []struct {
		name, tools, choice string
		supported, search   bool
	}{
		{"supported", `[{"google_search":{}}]`, `"auto"`, true, true},
		{"unsupported", `[{"google_search":{}}]`, `"auto"`, false, false},
		{"disabled", `[{"google_search":{}}]`, `"none"`, true, false},
		{
			"mixed",
			`[{"google_search":{}},{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]`,
			`"auto"`, true, false,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				body := []byte(
					`{"messages":[{"role":"user","content":"lookup"}],"tools":` +
						tc.tools + `,"tool_choice":` + tc.choice + `}`,
				)
				req := sdktranslator.TranslateRequestEnvelope(
					t.Context(), sdktranslator.FormatOpenAI, sdktranslator.FormatAntigravity,
					sdktranslator.RequestEnvelope{
						Model: "synthetic", Body: body,
						ModelInfo: &registry.ModelInfo{
							NativeCapabilities: &registry.NativeCapabilities{WebSearch: &tc.supported},
						},
					},
				)
				if req.Err != nil {
					t.Fatal(req.Err)
				}
				if got := gjson.GetBytes(req.Body, "requestType").String() == "web_search"; got != tc.search {
					t.Fatalf("incorrect search route: %s", req.Body)
				}
				if tc.name == "mixed" && gjson.GetBytes(
					req.Body, "request.tools.0.functionDeclarations.0.name",
				).String() != "lookup" {
					t.Fatalf("lost function tool: %s", req.Body)
				}
				if tc.name == "disabled" && gjson.GetBytes(req.Body, "request.tools").Exists() {
					t.Fatalf("enabled tool despite explicit none: %s", req.Body)
				}
			},
		)
	}
}

func TestGeminiProviderSchemaRetainsExactNumbers(t *testing.T) {
	input := []byte(
		`{"contents":[{"role":"user","parts":[{"text":"lookup"}]}],"tools":[{"functionDeclarations":[{` +
			`"name":"lookup","parameters":{
  "type":6,"properties":{"type":{"type":1},"count":{"type":3,"minimum":9007199254740993},"choice":{"anyOf":[{` +
			`"type":2},{"type":7}]}},"required":["count"]
 }}]}]}`,
	)
	for _, tc := range []struct {
		target sdktranslator.Format
		schema string
	}{
		{sdktranslator.FormatGemini, "tools.0.function_declarations.0.parametersJsonSchema"},
		{sdktranslator.FormatOpenAI, "tools.0.function.parameters"},
		{sdktranslator.FormatClaude, "tools.0.input_schema"},
		{sdktranslator.FormatCodex, "tools.0.parameters"},
		{sdktranslator.FormatAntigravity, "request.tools.0.functionDeclarations.0.parametersJsonSchema"},
	} {
		t.Run(
			string(tc.target), func(t *testing.T) {
				out, err := sdktranslator.TranslateRequestChecked(
					t.Context(), sdktranslator.FormatGemini, tc.target, "synthetic", input, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				schema := gjson.GetBytes(out, tc.schema)
				if schema.Get("type").String() != "object" || schema.Get("properties.type.type").String() != "string" ||
					schema.Get("properties.count.minimum").Raw != "9007199254740993" {
					t.Fatalf("schema conversion lost types or precision: %s", out)
				}
			},
		)
	}
}

func TestGoogleChatFinalImagesAndNativeFinishReasons(t *testing.T) {
	for _, from := range []sdktranslator.Format{sdktranslator.FormatGemini, sdktranslator.FormatAntigravity} {
		for _, finish := range []struct{ native, chat string }{
			{"MAX_TOKENS", "length"}, {"IMAGE_SAFETY", "content_filter"}, {"MALFORMED_FUNCTION_CALL", "content_filter"},
			{"STOP", "tool_calls"},
		} {
			t.Run(
				string(from)+"/"+finish.native, func(t *testing.T) {
					body := `{"responseId":"synthetic","candidates":[{"finishReason":"` +
						finish.native + `","content":{"parts":[` +
						`{"thought":true,"inlineData":{"mimeType":"image/png","data":"ZHJhZnQ="}},` +
						`{"inline_data":{"mime_type":"image/jpeg","data":"ZmluYWw="}},` +
						(`{"functionCall":{"id":"call_one","name":"lookup","args":{}}}]}}],"usageMetadata":{` +
							`"totalTokenCount":4}}`)
					if from == sdktranslator.FormatAntigravity {
						body = `{"response":` + body + `}`
					}
					assertImage := func(result gjson.Result) {
						t.Helper()
						images := result.Array()
						if len(images) != 1 ||
							images[0].Get("image_url.url").String() != "data:image/jpeg;base64,ZmluYWw=" ||
							images[0].Get("index").Int() != 0 {
							t.Fatalf("only the final image belongs in the payload: %s", result.Raw)
						}
					}
					assertFinish := func(choice gjson.Result, completeToolPriority bool) {
						t.Helper()
						want := finish.chat
						if completeToolPriority && finish.native == "MAX_TOKENS" {
							want = "tool_calls"
						}
						if choice.Get("finish_reason").String() != want ||
							choice.Get("native_finish_reason").String() != strings.ToLower(finish.native) {
							t.Fatalf("lost native or Chat finish reason: %s", choice.Raw)
						}
					}
					var state any
					frames := sdktranslator.TranslateStream(
						t.Context(), from, sdktranslator.FormatOpenAI, "synthetic", nil, nil, []byte("data: "+body),
						&state,
					)
					if len(frames) != 2 || gjson.GetBytes(
						frames[0], "choices.0.finish_reason",
					).Type != gjson.Null || gjson.GetBytes(frames[1], "choices.0.delta").Raw != `{}` {
						t.Fatalf("payload and terminal must remain separate: %q", frames)
					}
					assertImage(gjson.GetBytes(frames[0], "choices.0.delta.images"))
					assertFinish(gjson.GetBytes(frames[1], "choices.0"), from == sdktranslator.FormatAntigravity)
					out := sdktranslator.TranslateNonStream(
						t.Context(), from, sdktranslator.FormatOpenAI, "synthetic", nil, nil, []byte(body), nil,
					)
					assertImage(gjson.GetBytes(out, "choices.0.message.images"))
					assertFinish(gjson.GetBytes(out, "choices.0"), true)
				},
			)
		}
	}
}

func TestGoogleChatStreamingWholeToolIDsAndIndices(t *testing.T) {
	const privateSignature = "EgYKBAECAwQ="
	const first = (`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup",` +
		`"id":"call_first","args":{}},"thoughtSignature":"`) + privateSignature + `"}]}}]}`
	const next = (`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup",` +
		`"callId":"call_second","args":{}}},`) +
		`{"functionCall":{"name":"lookup","call_id":"call_third","args":{"n":9007199254740993}}}]}},` +
		`{"content":{"parts":[{"functionCall":{"name":"lookup","id":"call_candidate_two","args":{}}}]}}]}`
	for _, from := range []sdktranslator.Format{sdktranslator.FormatGemini, sdktranslator.FormatAntigravity} {
		t.Run(
			string(from), func(t *testing.T) {
				var state any
				translate := func(raw string) [][]byte {
					if from == sdktranslator.FormatAntigravity {
						raw = `{"response":` + raw + `}`
					}
					return sdktranslator.TranslateStream(
						t.Context(), from, sdktranslator.FormatOpenAI, "synthetic", nil, nil, []byte("data: "+raw),
						&state,
					)
				}
				assertCall := func(frame []byte, choice, index int, path, id string) {
					t.Helper()
					root := gjson.ParseBytes(frame).Get("choices.0")
					call := root.Get("delta.tool_calls." + path)
					if root.Get("index").Int() != int64(choice) || call.Get("index").Int() != int64(index) ||
						call.Get("id").String() != id {
						t.Fatalf("expected choice %d, tool index %d and ID %q: %s", choice, index, id, frame)
					}
				}
				initial, later := translate(first), translate(next)
				if len(initial) != 1 || len(later) == 0 {
					t.Fatalf("expected tool deltas, got %q and %q", initial, later)
				}
				assertCall(initial[0], 0, 0, "0", "call_first")
				if strings.Contains(string(initial[0]), privateSignature) {
					t.Fatalf("native tool signature leaked into Chat: %s", initial[0])
				}
				assertCall(later[0], 0, 1, "0", "call_second")
				assertCall(later[0], 0, 2, "1", "call_third")
				if got := gjson.GetBytes(
					later[0], "choices.0.delta.tool_calls.1.function.arguments",
				).String(); got != `{"n":9007199254740993}` {
					t.Fatalf("whole tool arguments changed: %q", got)
				}
				if from == sdktranslator.FormatGemini {
					if len(later) != 2 {
						t.Fatalf("candidate deltas were merged: %q", later)
					}
					assertCall(later[1], 1, 0, "0", "call_candidate_two")
				}
			},
		)
	}
}

func TestCodexOutputTokenLimitsThroughRegisteredRequests(t *testing.T) {
	for _, tc := range []struct {
		name string
		from sdktranslator.Format
		body string
		want string
	}{
		{"claude native", sdktranslator.FormatClaude, `{"max_tokens":1,"max_output_tokens":64}`, "1"},
		{"claude alias", sdktranslator.FormatClaude, `{"max_output_tokens":9007199254740993}`, "9007199254740993"},
		{"claude invalid", sdktranslator.FormatClaude, `{"max_tokens":0,"max_output_tokens":64}`, ""},
		{
			"gemini native", sdktranslator.FormatGemini,
			`{"generationConfig":{"maxOutputTokens":15,"max_output_tokens":64},"maxOutputTokens":128}`, "15",
		},
		{
			"gemini generation alias", sdktranslator.FormatGemini, `{"generation_config":{"max_output_tokens":1024}}`,
			"1024",
		},
		{
			"gemini root alias", sdktranslator.FormatGemini,
			`{"generationConfig":{"maxOutputTokens":-2},"max_tokens":37}`, "37",
		},
		{"gemini cli", sdktranslator.FormatGeminiCLI, `{"request":{"generationConfig":{"maxOutputTokens":16}}}`, "16"},
		{
			"chat completion budget", sdktranslator.FormatOpenAI,
			`{"max_completion_tokens":12,"max_tokens":55,"max_output_tokens":64}`, "12",
		},
		{"chat legacy", sdktranslator.FormatOpenAI, `{"max_tokens":16,"max_output_tokens":64}`, "16"},
		{
			"chat canonical alias", sdktranslator.FormatOpenAI,
			`{"max_completion_tokens":"16","max_output_tokens":9007199254740993}`, "9007199254740993",
		},
		{
			"chat invalid", sdktranslator.FormatOpenAI,
			`{"max_completion_tokens":1.5,"max_tokens":1e2,"max_output_tokens":"64"}`, "",
		},
		{"chat unset", sdktranslator.FormatOpenAI, `{}`, ""},
		{
			"responses explicit", sdktranslator.FormatOpenAIResponse,
			`{"input":"hello","max_output_tokens":8,"max_completion_tokens":2048}`, "8",
		},
		{
			"responses exact", sdktranslator.FormatOpenAIResponse, `{"max_output_tokens":9007199254740993}`,
			"9007199254740993",
		},
		{
			"responses null", sdktranslator.FormatOpenAIResponse,
			`{"max_output_tokens":null,"max_completion_tokens":32,"max_tokens":64}`, "32",
		},
		{"responses legacy", sdktranslator.FormatOpenAIResponse, `{"max_tokens":16}`, "16"},
		{
			"responses invalid canonical not replaced", sdktranslator.FormatOpenAIResponse,
			`{"max_output_tokens":1.5,"max_tokens":64}`, "1.5",
		},
		{"responses unset", sdktranslator.FormatOpenAIResponse, `{}`, ""},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				out, err := sdktranslator.TranslateRequestChecked(
					t.Context(), tc.from, sdktranslator.FormatCodex, "synthetic", []byte(tc.body), false,
				)
				if err != nil {
					t.Fatal(err)
				}
				if got := gjson.GetBytes(out, "max_output_tokens").Raw; got != tc.want || !gjson.ValidBytes(out) {
					t.Fatalf("max_output_tokens = %q, want %q: %s", got, tc.want, out)
				}
				if gjson.GetBytes(out, "max_tokens").Exists() || gjson.GetBytes(out, "max_completion_tokens").Exists() {
					t.Fatalf("legacy budgets must be canonicalized: %s", out)
				}
			},
		)
	}
}

func TestCodexGeminiGenerationConfigAliases(t *testing.T) {
	for _, config := range []string{"generationConfig", "generation_config"} {
		t.Run(
			config, func(t *testing.T) {
				body := []byte(fmt.Sprintf(
					`{%q:{"thinking_level":"high","max_output_tokens":1024,"thinkingConfig":{"thinkingLevel":"low"}}}`,
					config,
				))
				out := sdktranslator.TranslateRequestEnvelope(
					t.Context(), sdktranslator.FormatGemini, sdktranslator.FormatCodex,
					sdktranslator.RequestEnvelope{Model: "synthetic", Body: body},
				)
				if out.Err != nil {
					t.Fatal(out.Err)
				}
				if gjson.GetBytes(out.Body, "reasoning.effort").String() != "high" || gjson.GetBytes(
					out.Body, "max_output_tokens",
				).Raw != "1024" {
					t.Fatalf("Gemini generation settings missing: %s", out.Body)
				}
			},
		)
	}
}

func TestCodexInteractionsGenerationAndSystem(t *testing.T) {
	translate := func(t *testing.T, body []byte) []byte {
		t.Helper()
		out, err := sdktranslator.TranslateRequestChecked(
			t.Context(), sdktranslator.FormatInteractions, sdktranslator.FormatCodex, "synthetic", body, false,
		)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, prefix := range []string{"generation_config.", "generationConfig.", ""} {
		paths := []string{
			"max_output_tokens", "maxOutputTokens", "max_completion_tokens", "maxCompletionTokens", "max_tokens",
		}
		if prefix == "" {
			paths = append(paths, "agent_config.max_total_tokens", "agentConfig.maxTotalTokens")
		}
		for i, path := range paths {
			t.Run(
				prefix+path, func(t *testing.T) {
					body := []byte(`{"input":"hello"}`)
					if prefix != "" {
						body, _ = sjson.SetBytes(body, "max_output_tokens", 4096)
					}
					for offset, alias := range paths[i:] {
						body, _ = sjson.SetBytes(body, prefix+alias, 1024+offset)
					}
					out := translate(t, body)
					if got := gjson.GetBytes(out, "max_output_tokens").Raw; got != "1024" {
						t.Fatalf("max_output_tokens = %q, want 1024: %s", got, out)
					}
				},
			)
		}
	}
	body := []byte(
		`{"input":"hello","system_instruction":{"parts":[{"text":" first "},{"text":""},{"text":"second"}]},` +
			`"generation_config":{"max_tokens":0,"top_p":0.5,"topP":0.9,"parallel_tool_calls":false,` +
			(`"parallelToolCalls":true,"tool_choice":"none","toolChoice":"auto","text":{"verbosity":"low"},` +
				`"verbosity":"high"},`) +
			`"generationConfig":{"max_output_tokens":10},"max_output_tokens":64}`,
	)
	out := translate(t, body)
	for path, want := range map[string]string{
		"max_output_tokens": "0", "top_p": "0.5", "parallel_tool_calls": "false", "tool_choice": `"none"`,
		"text.verbosity": `"low"`,
		"instructions":   `""`, "input.0.role": `"developer"`, "input.0.content.0.type": `"input_text"`,
		"input.0.content.0.text": `" first \nsecond"`, "input.1.role": `"user"`, "input.1.content.0.text": `"hello"`,
	} {
		if got := gjson.GetBytes(out, path).Raw; got != want {
			t.Errorf("%s = %q, want %q: %s", path, got, want, out)
		}
	}
	for _, test := range []struct{ body, want string }{
		{`{"input":"hello","generation_config":{},"max_tokens":2048}`, "2048"},
		{`{"input":"hello","max_output_tokens":0,"max_tokens":32}`, "0"},
		{`{"input":"hello"}`, ""},
	} {
		if out := translate(t, []byte(test.body)); gjson.GetBytes(out, "max_output_tokens").Raw != test.want {
			t.Errorf("limit for %s should be %q: %s", test.body, test.want, out)
		}
	}
}

func TestRegisteredCodexInteractionsSystemInstructionPrecedesHistory(t *testing.T) {
	const history = (`"input":[{"type":"user_input","content":"request"},{` +
		`"type":"function_call","name":"lookup","call_id":"c",`) +
		`"arguments":{"n":2}},{"type":"function_result","name":"lookup","call_id":"c","result":{"n":2}}]`
	for _, tc := range []struct{ name, fields, text string }{
		{"snake case precedence", `"system_instruction":"  short\n","systemInstruction":"ignored",`, "  short\n"},
		{
			"object text precedence", `"systemInstruction":{"text":"  object  ","parts":[{"text":"ignored"}]},`,
			"  object  ",
		},
		{
			"ordered parts",
			`"system_instruction":{"parts":[{"text":" first "},{"text":""},{"type":"image"},{"text":"\tsecond\n"}]},`,
			" first \n\tsecond\n",
		},
		{"empty instruction suppresses alias", `"system_instruction":"","systemInstruction":"ignored",`, ""},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				out, err := sdktranslator.TranslateRequestChecked(
					t.Context(), sdktranslator.FormatInteractions, sdktranslator.FormatCodex, "synthetic",
					[]byte(`{`+tc.fields+history+`}`), false,
				)
				if err != nil {
					t.Fatal(err)
				}
				root := gjson.ParseBytes(out)
				input := root.Get("input").Array()
				if tc.text != "" {
					if len(input) == 0 || input[0].Get("role").String() != "developer" ||
						input[0].Get("content.0.type").String() != "input_text" ||
						input[0].Get("content.0.text").String() != tc.text {
						t.Fatalf("system instruction is not a leading Codex developer message: %s", out)
					}
					input = input[1:]
				}
				if root.Get("instructions").Raw != `""` ||
					root.Get("system_instruction").Exists() || root.Get("systemInstruction").Exists() ||
					len(input) != 3 ||
					input[0].Get("content.0.text").String() != "request" ||
					input[1].Get("type").String() != "function_call" ||
					input[1].Get("call_id").String() != "c" ||
					input[2].Get("type").String() != "function_call_output" ||
					input[2].Get("call_id").String() != "c" {
					t.Fatalf("instruction changed the original history or leaked to the top level: %s", out)
				}
			},
		)
	}
}

func TestCodexChatKeepsLongCallAndResultPairs(t *testing.T) {
	longA, longB := strings.Repeat("a", 90)+"1", strings.Repeat("a", 90)+"2"
	input := []byte(fmt.Sprintf(
		`{"parallel_tool_calls":false,"messages":[{"role":"assistant","tool_calls":[{"id":%q,"type":"function",`+
			`"function":{"name":"a","arguments":"{}"}},{"id":%q,"type":"function","function":{"name":"b",`+
			`"arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"second"},{"role":"tool",`+
			`"tool_call_id":%q,"content":"first"}]}`,
		longA,
		longB,
		longB,
		longA,
	))
	out, err := sdktranslator.TranslateRequestChecked(
		t.Context(), sdktranslator.FormatOpenAI, sdktranslator.FormatCodex, "synthetic", input, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	callA, callB := gjson.GetBytes(out, "input.0.call_id").String(), gjson.GetBytes(out, "input.1.call_id").String()
	if len(callA) == 0 || len(callA) > 64 || len(callB) == 0 || len(callB) > 64 || callA == callB ||
		gjson.GetBytes(out, "input.2.call_id").String() != callB || gjson.GetBytes(
		out, "input.3.call_id",
	).String() != callA || gjson.GetBytes(out, "parallel_tool_calls").Type != gjson.False {
		t.Fatalf("incorrect Codex history: %s", out)
	}
}

func TestRegisteredClaudeInteractionsUsesActualStopReason(t *testing.T) {
	for _, tc := range []struct{ reason, status, event string }{
		{"tool_use", "requires_action", "interaction.completed"},
		{"max_tokens", "incomplete", "interaction.completed"},
		{"refusal", "failed", "interaction.failed"},
		{"end_turn", "completed", "interaction.completed"},
	} {
		t.Run(
			tc.reason, func(t *testing.T) {
				ctx := t.Context()
				const model = "synthetic"
				var state any
				translate := func(frame string) [][]byte {
					return sdktranslator.TranslateStream(
						ctx, sdktranslator.FormatClaude, sdktranslator.FormatInteractions, model, nil, nil,
						[]byte(frame), &state,
					)
				}
				translate(`data: {"type":"message_start","message":{"id":"msg-fixture","usage":{"input_tokens":3}}}`)
				if events := translate(`data: {"type":"message_delta","delta":{},"usage":{"output_tokens":2}}`); len(
					events,
				) != 0 {
					t.Fatalf("usage-only delta ended interaction: %q", events)
				}
				wire := streamsAsText(
					translate(`data: {"type":"message_delta","delta":{"stop_reason":"` + tc.reason + `"}}`),
				)
				if strings.Count(wire, "event: "+tc.event+"\n") != 1 || !strings.Contains(
					wire, `"status":"`+tc.status+`"`,
				) ||
					!strings.Contains(
						wire, `"total_output_tokens":2`,
					) || len(translate(`data: {"type":"message_stop"}`)) != 0 {
					t.Fatalf("incorrect terminal for %s: %s", tc.reason, wire)
				}
				plain := sdktranslator.TranslateNonStream(
					ctx, sdktranslator.FormatClaude, sdktranslator.FormatInteractions, model, nil, nil,
					[]byte(`{"type":"message","id":"msg-fixture","content":[],"stop_reason":"`+tc.reason+`"}`), nil,
				)
				if gjson.GetBytes(plain, "status").String() != tc.status {
					t.Fatalf("non-stream terminal for %s: %s", tc.reason, plain)
				}
			},
		)
	}
}

func TestChatTypedReasoningRemainsBetweenTextParts(t *testing.T) {
	const content = (`[{"type":"text","text":"before"},{"type":"thinking",` +
		`"thinking":"analysis"},{"type":"output_text",`) +
		`"text":"after"}]`
	var state any
	stream := sdktranslator.TranslateStream(
		t.Context(), sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, "synthetic", []byte(`{"stream":true}`),
		nil, []byte(`data: {"choices":[{"delta":{"content":`+content+`}}]}`), &state,
	)
	wire := streamsAsText(stream)
	before, think, after := strings.Index(wire, `"text":"before"`), strings.Index(
		wire, `"thinking":"analysis"`,
	), strings.Index(wire, `"text":"after"`)
	if before < 0 || think <= before || after <= think {
		t.Fatalf("out of order: %s", wire)
	}
	plain := sdktranslator.TranslateNonStream(
		t.Context(), sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, "synthetic", nil, nil,
		[]byte(`{"choices":[{"message":{"content":`+content+`},"finish_reason":"stop"}]}`), nil,
	)
	for path, want := range map[string]string{
		"content.0.text": "before", "content.1.thinking": "analysis", "content.2.text": "after",
	} {
		if gjson.GetBytes(plain, path).String() != want {
			t.Fatalf("out of order: %s", plain)
		}
	}
}

func TestResponsesToClaudePreservesToolResultStatusAndMedia(t *testing.T) {
	const pdf = "JVBERi0xLjQK"
	const head = `{"input":[{"role":"user","content":[{"type":"input_text","text":"read files"},` +
		`{"type":"input_file","filename":"sample.pdf","file_data":"` + pdf + `"},` +
		`{"type":"file","file":{"format":"txt","file_data":"aGVsbG8="}}]},` +
		`{"type":"function_call","call_id":"call_synthetic","name":"lookup","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_synthetic","status":"incomplete",` +
		`"cache_control":{"type":"ephemeral","ttl":"5m"},"output":`
	translate := func(output string) ([]byte, error) {
		return sdktranslator.TranslateRequestChecked(
			t.Context(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, "synthetic",
			[]byte(head+output+`}]}`), false,
		)
	}
	out, err := translate(
		`[{"type":"input_text","text":"partial","cache_control":{"type":"ephemeral","ttl":"5m"}},` +
			`{"type":"input_image","image_url":"data:image/png;base64,aW1hZ2U="},` +
			`{"type":"input_file","file_data":"data:application/octet-stream;base64,` +
			pdf + `","cache_control":{"type":"ephemeral","ttl":"1h"}}]`,
	)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"messages.0.content.1.source.media_type": "application/pdf", "messages.0.content.1.source.data": pdf,
		"messages.0.content.2.source.type": "text", "messages.0.content.2.source.data": "hello",
		"messages.1.content.0.id": "call_synthetic", "messages.2.content.0.tool_use_id": "call_synthetic",
		"messages.2.content.0.is_error": "true", "messages.2.content.0.cache_control.ttl": "1h",
		"messages.2.content.0.content.0.text": "partial", "messages.2.content.0.content.1.source.data": "aW1hZ2U=",
		"messages.2.content.0.content.2.type":              "document",
		"messages.2.content.0.content.2.source.media_type": "application/pdf",
		"messages.2.content.0.content.2.source.data":       pdf,
	} {
		if got := gjson.GetBytes(out, path).String(); got != want {
			t.Errorf("%s = %q, want %q: %s", path, got, want, out)
		}
	}
	for _, part := range gjson.GetBytes(out, "messages.2.content.0.content").Array() {
		if part.Get("cache_control").Exists() {
			t.Fatalf("tool-result cache markers belong on the outer block: %s", out)
		}
	}
	single, err := translate(`{"type":"input_file","file":{"file_data":"` + pdf + `"}}`)
	if err != nil || gjson.GetBytes(single, "messages.2.content.0.content.0.source.data").String() != pdf ||
		gjson.GetBytes(single, "messages.2.content.0.cache_control.ttl").String() != "5m" {
		t.Fatalf("single inline tool output or outer cache marker missing: %s, %v", single, err)
	}
	for _, media := range []string{
		`{"type":"input_image"}`, `{"type":"input_audio"}`, `{"type":"input_file","file_id":"synthetic"}`,
		`{"type":"input_file","file_url":"https://synthetic.invalid/file.pdf"}`,
	} {
		out, err := translate(media)
		var unsupported *translatorcommon.UnsupportedPartError
		if !errors.As(err, &unsupported) || len(out) != 0 || unsupported.Type != gjson.Get(media, "type").String() {
			t.Fatalf("unsupported media did not report a checked request error: %s, %v", out, err)
		}
	}
}

func TestRegisteredResponsesChatKeepsPDFAndExistingToolMediaPlacement(t *testing.T) {
	const pdfURL = "data:application/pdf;base64,JVBERi0xLjQK"
	const imageURL = "data:image/png;base64,YQ=="
	for _, model := range []string{"chat-fixture", "copilot/fixture"} {
		t.Run(
			model, func(t *testing.T) {
				body := []byte(
					`{"input":[{"role":"user","content":[{"type":"input_file","filename":"report.pdf","file_data":"` +
						pdfURL + `"}]},` +
						`{"type":"function_call","call_id":"image","name":"lookup","arguments":"{}"},` +
						(`{"type":"function_call_output","call_id":"image","output":[{"type":"input_text",` +
							`"text":"found"},`) +
						`{"type":"input_image","image_url":"` + imageURL + `"}]}]}`,
				)
				out, err := sdktranslator.TranslateRequestChecked(
					t.Context(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, model, body, false,
				)
				if err != nil {
					t.Fatal(err)
				}
				messages := gjson.GetBytes(out, "messages")
				for path, want := range map[string]string{
					"#": "3", "0.role": "user", "0.content.0.type": "file", "0.content.0.file.filename": "report.pdf",
					"0.content.0.file.file_data": pdfURL,
					"1.tool_calls.0.id":          "image", "2.role": "tool", "2.tool_call_id": "image",
					"2.content.0.text": "found", "2.content.1.image_url.url": imageURL,
				} {
					if got := messages.Get(path).String(); got != want {
						t.Errorf("messages.%s = %q, want %q: %s", path, got, want, out)
					}
				}
			},
		)
	}
}

func TestResponsesToClaudePreservesSerialToolChoice(t *testing.T) {
	const tools = `,"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`
	for _, tc := range []struct {
		name, fields, want string
		serial             bool
	}{
		{"default", tools + `,"parallel_tool_calls":false`, "auto", true},
		{"auto", tools + `,"parallel_tool_calls":false,"tool_choice":"auto"`, "auto", true},
		{"required", tools + `,"parallel_tool_calls":false,"tool_choice":"required"`, "any", true},
		{
			"named", tools + `,"parallel_tool_calls":false,"tool_choice":{"type":"function","name":"lookup"}`, "tool",
			true,
		},
		{
			"unavailable", tools + `,"parallel_tool_calls":false,"tool_choice":{"type":"function","name":"other"}`, "",
			false,
		},
		{"none", tools + `,"parallel_tool_calls":false,"tool_choice":"none"`, "none", false},
		{"none object", tools + `,"parallel_tool_calls":false,"tool_choice":{"type":"none"}`, "none", false},
		{"none without tools", `,"parallel_tool_calls":false,"tool_choice":"none"`, "", false},
		{"no tools", `,"parallel_tool_calls":false`, "", false},
		{"explicit parallel", tools + `,"parallel_tool_calls":true,"tool_choice":"auto"`, "auto", false},
		{"unspecified parallel", tools, "", false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				body := []byte(`{"input":"hello"` + tc.fields + `}`)
				out, err := sdktranslator.TranslateRequestChecked(
					t.Context(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, "synthetic", body,
					false,
				)
				if err != nil {
					t.Fatal(err)
				}
				choice := gjson.GetBytes(out, "tool_choice")
				if choice.Exists() != (tc.want != "") || choice.Get("type").String() != tc.want ||
					choice.Get("disable_parallel_tool_use").Exists() != tc.serial ||
					choice.Get("disable_parallel_tool_use").Bool() != tc.serial {
					t.Fatalf("expected choice %q with serial=%t: %s", tc.want, tc.serial, out)
				}
				if tc.want == "tool" && choice.Get("name").String() != "lookup" {
					t.Fatalf("forced tool was changed: %s", out)
				}
				if tc.want == "none" && gjson.GetBytes(out, "tools.0.name").String() != "lookup" {
					t.Fatalf("disabled tool declaration was lost: %s", out)
				}
			},
		)
	}
}

func TestClaudeChatAuthoritativeStopReasons(t *testing.T) {
	const start = `data: {"type":"message_start","message":{"id":"msg_synthetic","usage":{"input_tokens":10}}}`
	const text = `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`
	const tool = (`data: {"type":"content_block_start","index":1,"content_block":{` +
		`"type":"tool_use","id":"tool_synthetic",`) +
		`"name":"lookup","input":{}}}`
	const toolStop = `data: {"type":"content_block_stop","index":1}`
	for _, tc := range []struct{ source, target string }{
		{"model_context_window_exceeded", "length"}, {"max_tokens", "length"}, {"refusal", "content_filter"},
		{"tool_use", "tool_calls"}, {"end_turn", "stop"},
	} {
		t.Run(
			tc.source, func(t *testing.T) {
				original := []byte(`{"stream":true}`)
				stop := `data: {"type":"message_delta","delta":{"stop_reason":"` +
					tc.source + `"},"usage":{"output_tokens":3}}`
				frames := []string{start, text, tool, toolStop, stop, `data: {"type":"message_stop"}`}
				var state any
				var sawText, sawTool, sawStop bool
				for _, raw := range frames {
					for _, frame := range sdktranslator.TranslateStream(
						t.Context(), sdktranslator.FormatClaude, sdktranslator.FormatOpenAI, "synthetic", original, nil,
						[]byte(raw), &state,
					) {
						result := gjson.ParseBytes(frame)
						sawText = sawText || result.Get("choices.0.delta.content").String() == "partial"
						sawTool = sawTool || result.Get("choices.0.delta.tool_calls.0.id").String() == "tool_synthetic"
						if reason := result.Get("choices.0.finish_reason").String(); reason != "" {
							if sawStop || reason != tc.target || result.Get("usage.completion_tokens").Int() != 3 {
								t.Fatalf("expected one %q finish with usage: %s", tc.target, frame)
							}
							sawStop = true
						}
					}
				}
				if !sawText || !sawTool || !sawStop {
					t.Fatalf("stream lost text, completed tool or finish: %t %t %t", sawText, sawTool, sawStop)
				}
				out := sdktranslator.TranslateNonStream(
					t.Context(), sdktranslator.FormatClaude, sdktranslator.FormatOpenAI, "synthetic", nil, nil,
					[]byte(strings.Join(frames, "\n")), nil,
				)
				if gjson.GetBytes(out, "choices.0.finish_reason").String() != tc.target || gjson.GetBytes(
					out, "choices.0.message.content",
				).String() != "partial" ||
					gjson.GetBytes(
						out, "choices.0.message.tool_calls.0.id",
					).String() != "tool_synthetic" || gjson.GetBytes(out, "usage.completion_tokens").Int() != 3 {
					t.Fatalf("expected %q finish with text, tool and usage: %s", tc.target, out)
				}
			},
		)
	}
}

func TestClaudeUsageAndContextLimitThroughChat(t *testing.T) {
	native := []byte(
		(`{"id":"msg_real","type":"message","content":[{"type":"text","text":"partial"}],` +
			`"stop_reason":"model_context_window_exceeded","usage":{"input_tokens":10,"output_tokens":2,` +
			`"output_tokens_details":{"thinking_tokens":0}}}`),
	)
	out := sdktranslator.TranslateNonStream(
		t.Context(), sdktranslator.FormatClaude, sdktranslator.FormatOpenAI, "synthetic", nil, nil, native, nil,
	)
	if gjson.GetBytes(out, "choices.0.finish_reason").String() != "length" || gjson.GetBytes(
		out, "usage.completion_tokens_details.reasoning_tokens",
	).Raw != "0" {
		t.Fatalf("lost stop reason or explicit 0: %s", out)
	}
}

func TestGoogleMalformedToolProducesClaudeError(t *testing.T) {
	for _, from := range []sdktranslator.Format{sdktranslator.FormatGemini, sdktranslator.FormatAntigravity} {
		t.Run(
			string(from), func(t *testing.T) {
				raw := `{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL","content":{"parts":[]}}]}`
				if from == sdktranslator.FormatAntigravity {
					raw = `{"response":` + raw + `}`
				}
				var state any
				stream := sdktranslator.TranslateStream(
					t.Context(), from, sdktranslator.FormatClaude, "synthetic", nil, nil, []byte(raw), &state,
				)
				tail := sdktranslator.TranslateStream(
					t.Context(), from, sdktranslator.FormatClaude, "synthetic", nil, nil, []byte(`[DONE]`), &state,
				)
				wire := streamsAsText(stream)
				if strings.Count(wire, `"type":"api_error"`) != 1 || strings.Contains(wire, "event: message_stop\n") ||
					strings.Contains(wire, `"type":"tool_use"`) || len(tail) != 0 {
					t.Fatalf("malformed call did not end with one error: %q then %q", stream, tail)
				}
				out := sdktranslator.TranslateNonStream(
					t.Context(), from, sdktranslator.FormatClaude, "synthetic", nil, nil, []byte(raw), nil,
				)
				if gjson.GetBytes(out, "error.type").String() != "api_error" {
					t.Fatalf("missing native error: %s", out)
				}
			},
		)
	}
}

func TestGeminiToolErrorMediaRemainInClaudeResult(t *testing.T) {
	body := []byte(
		(`{"contents":[{"parts":[{"functionCall":{"id":"call_media","name":"lookup","args":{}}}]},{` +
			`"role":"function","parts":[{"text":"after result"},{"function_response":{"id":"call_media",` +
			`"name":"lookup","response":{"error":{"code":7}},"parts":[{"inlineData":{"mimeType":"image/png",` +
			`"data":"YQ=="}}]}}]}]}`),
	)
	out, err := sdktranslator.TranslateRequestChecked(
		t.Context(), sdktranslator.FormatGemini, sdktranslator.FormatClaude, "synthetic", body, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	result := gjson.GetBytes(out, "messages.1.content.0")
	if result.Get("tool_use_id").String() != "call_media" || result.Get("is_error").Type != gjson.True ||
		result.Get("content.0.text").String() != `{"code":7}` ||
		result.Get("content.1.source.data").String() != "YQ==" ||
		gjson.GetBytes(
			out, "messages.1.content.1.text",
		).String() != "after result" {
		t.Fatalf("result lost media, error or ordering: %s", out)
	}
}

func TestGoogleChatCompatibilityPrefersNativeThinking(t *testing.T) {
	for _, target := range []struct {
		format sdktranslator.Format
		prefix string
	}{{sdktranslator.FormatGemini, ""}, {sdktranslator.FormatAntigravity, "request."}} {
		t.Run(
			string(target.format), func(t *testing.T) {
				const extra = `,"extra_body":{"google":{"thinking_config":{"thinking_budget":2048}}}`
				for _, tc := range []struct{ added, path, want string }{
					{extra, "thinkingBudget", "2048"},
					{
						`,"extra_body":{"google":{"thinkingConfig":{"thinkingLevel":"MEDIUM"}}}`, "thinkingLevel",
						"medium",
					},
					{
						`,"extra_body":{"extra_body":{"google":{"thinking_config":{"thinking_level":"low"}}}}`,
						"thinkingLevel", "low",
					},
					{
						extra + `,"generationConfig":{"thinkingConfig":{"thinkingBudget":4096}}`, "thinkingBudget",
						"4096",
					},
					{extra + `,"reasoning_effort":"high"`, "thinkingLevel", "high"},
				} {
					raw := []byte(`{"messages":[{"role":"user","content":"hello"}]` + tc.added + `}`)
					body, err := sdktranslator.TranslateRequestChecked(
						t.Context(), sdktranslator.FormatOpenAI, target.format, "synthetic", raw, false,
					)
					if err != nil || gjson.GetBytes(
						body, target.prefix+"generationConfig.thinkingConfig."+tc.path,
					).String() != tc.want {
						t.Fatalf("incorrect thinking priority: %s, %v", body, err)
					}
				}
			},
		)
	}
}

func TestGoogleClaudeResponseIDFollowsUpstreamOrIsUnique(t *testing.T) {
	for _, from := range []sdktranslator.Format{sdktranslator.FormatGemini, sdktranslator.FormatAntigravity} {
		t.Run(
			string(from), func(t *testing.T) {
				nativeFrame := func(s string) []byte {
					if from == sdktranslator.FormatAntigravity {
						return []byte(`{"response":` + s + `}`)
					}
					return []byte(s)
				}
				plainID := func(s string) string {
					out := sdktranslator.TranslateNonStream(
						t.Context(), from, sdktranslator.FormatClaude, "synthetic", nil, nil, nativeFrame(s), nil,
					)
					return gjson.GetBytes(out, "id").String()
				}
				streamID := func(s string) string {
					var state any
					wire := streamsAsText(
						sdktranslator.TranslateStream(
							t.Context(), from, sdktranslator.FormatClaude, "synthetic", nil, nil, nativeFrame(s),
							&state,
						),
					)
					wire += streamsAsText(
						sdktranslator.TranslateStream(
							t.Context(), from, sdktranslator.FormatClaude, "synthetic", nil, nil, []byte(`[DONE]`),
							&state,
						),
					)
					if strings.Count(wire, "event: message_start\n") != 1 {
						t.Fatalf("stream restarted its message: %s", wire)
					}
					for line := range strings.SplitSeq(wire, "\n") {
						if data, ok := strings.CutPrefix(line, "data: "); ok && gjson.Get(
							data, "type",
						).String() == "message_start" {
							return gjson.Get(data, "message.id").String()
						}
					}
					return ""
				}
				const withoutID = `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
				for _, translate := range []func(string) string{plainID, streamID} {
					first, second := translate(withoutID), translate(withoutID)
					if !strings.HasPrefix(first, "msg_") || !strings.HasPrefix(second, "msg_") || first == second {
						t.Fatalf("missing or repeated response ID: %q %q", first, second)
					}
					if got := translate(
						`{"responseId":"upstream_id","candidates":[{"content":{"parts":[{` +
							`"text":"ok"}]},"finishReason":"STOP"}]}`,
					); got != "upstream_id" {
						t.Fatalf("changed upstream ID: %q", got)
					}
				}
			},
		)
	}
}
