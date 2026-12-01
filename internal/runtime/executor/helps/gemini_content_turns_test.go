package helps

import (
	"bytes"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

//goland:noinspection GoUnusedGlobalVariable
var (
	leadingGeminiUserContentOutput  []byte
	trailingGeminiUserContentOutput []byte
)

func TestEnsureGeminiLeadingUserContentReusesLargeValidPayload(t *testing.T) {
	input := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"` +
		strings.Repeat("A", 4<<20) + `"}}]}]}`)
	output := EnsureGeminiLeadingUserContent(input, "contents")
	if &output[0] != &input[0] {
		t.Fatal("valid request should reuse the input payload")
	}
	result := testing.Benchmark(
		func(b *testing.B) {
			for b.Loop() {
				leadingGeminiUserContentOutput = EnsureGeminiLeadingUserContent(input, "contents")
			}
		},
	)
	t.Logf("valid 4 MiB leading request: %d bytes/op", result.AllocedBytesPerOp())
	if allocated := result.AllocedBytesPerOp(); allocated >= 1<<20 {
		t.Fatalf("valid 4 MiB request allocated %d bytes/op, want less than 1 MiB", allocated)
	}
}

func TestEnsureGeminiTrailingUserContentReusesLargeValidPayload(t *testing.T) {
	input := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"` +
		strings.Repeat("A", 4<<20) + `"}}]}]}`)
	output := EnsureGeminiTrailingUserContent(input, "contents")
	if &output[0] != &input[0] {
		t.Fatal("valid request should reuse the input payload")
	}
	result := testing.Benchmark(
		func(b *testing.B) {
			for b.Loop() {
				trailingGeminiUserContentOutput = EnsureGeminiTrailingUserContent(input, "contents")
			}
		},
	)
	t.Logf("valid 4 MiB trailing request: %d bytes/op", result.AllocedBytesPerOp())
	if allocated := result.AllocedBytesPerOp(); allocated >= 1<<20 {
		t.Fatalf("valid 4 MiB request allocated %d bytes/op, want less than 1 MiB", allocated)
	}
}

func TestEnsureGeminiLeadingUserContent(t *testing.T) {
	tests := []struct {
		name      string
		inputJSON string
		path      string
		wantRoles string
	}{
		{
			name:      "user first unchanged",
			inputJSON: `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`,
			path:      "contents",
			wantRoles: "user",
		},
		{
			name: "model first prepends empty user",
			inputJSON: `{"contents":[{"role":"model","parts":[{"text":"answer"}]},{"role":` +
				`"user","parts":[{"text":` +
				`"continue"}]}]}`,
			path:      "contents",
			wantRoles: "user,model,user",
		},
		{
			name:      "nested model first prepends empty user",
			inputJSON: `{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"run"}}]}]}}`,
			path:      "request.contents",
			wantRoles: "user,model",
		},
		{name: "empty contents unchanged", inputJSON: `{"contents":[]}`, path: "contents"},
		{name: "missing contents unchanged", inputJSON: `{"model":"test"}`, path: "contents"},
	}

	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				input := []byte(test.inputJSON)
				output := EnsureGeminiLeadingUserContent(input, test.path)
				contents := gjson.GetBytes(output, test.path).Array()
				roles := make([]string, 0, len(contents))
				for _, content := range contents {
					roles = append(roles, content.Get("role").String())
				}
				if got := strings.Join(roles, ","); got != test.wantRoles {
					t.Fatalf("roles = %q, want %q; output=%s", got, test.wantRoles, output)
				}
				if strings.HasPrefix(test.wantRoles, "user,model") {
					text := gjson.GetBytes(output, test.path+".0.parts.0.text")
					if !text.Exists() || text.String() != "" {
						t.Fatalf("leading empty user turn missing: %s", output)
					}
				}
			},
		)
	}
}

func TestEnsureGeminiTrailingUserContent(t *testing.T) {
	tests := []struct {
		name      string
		inputJSON string
		path      string
		wantRoles string
	}{
		{
			name:      "user last unchanged",
			inputJSON: `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`,
			path:      "contents",
			wantRoles: "user",
		},
		{
			name: "model last appends empty user",
			inputJSON: `{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":` +
				`"model","parts":[{"text":` +
				`"answer"}]}]}`,
			path:      "contents",
			wantRoles: "user,model,user",
		},
		{
			name:      "assistant last appends empty user",
			inputJSON: `{"contents":[{"role":"assistant","parts":[{"text":"answer"}]}]}`,
			path:      "contents",
			wantRoles: "assistant,user",
		},
		{
			name: "trailing function response unchanged",
			inputJSON: `{"contents":[{"role":"model","parts":[{"functionResponse":{"name":` +
				`"run","response":{"result":` +
				`"ok"}}}]}]}`,
			path:      "contents",
			wantRoles: "model",
		},
		{
			name: "model tool result carrying media gets a user boundary",
			inputJSON: ((`{"contents":[{"role":"model","parts":[{"functionResponse":{` +
				`"id":"call-1","parts":[{"inlineData":{`) +
				`"mimeType":"image/png","data":"c2FtcGxl"}}]}}]}]}`),
			path:      "contents",
			wantRoles: "model,user",
		},
		{
			name: "user tool result carrying media stays in its turn",
			inputJSON: ((`{"contents":[{"role":"user","parts":[{"functionResponse":{` +
				`"id":"call-1","parts":[{"fileData":{`) +
				`"fileUri":"gs://example.invalid/sample"}}]}}]}]}`),
			path:      "contents",
			wantRoles: "user",
		},
		{name: "empty contents unchanged", inputJSON: `{"contents":[]}`, path: "contents"},
		{name: "missing contents unchanged", inputJSON: `{"model":"test"}`, path: "contents"},
	}

	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				output := EnsureGeminiTrailingUserContent([]byte(test.inputJSON), test.path)
				contents := gjson.GetBytes(output, test.path).Array()
				roles := make([]string, 0, len(contents))
				for _, content := range contents {
					roles = append(roles, content.Get("role").String())
				}
				if got := strings.Join(roles, ","); got != test.wantRoles {
					t.Fatalf("roles = %q, want %q; output=%s", got, test.wantRoles, output)
				}
				if strings.HasSuffix(test.wantRoles, ",user") {
					last := contents[len(contents)-1]
					text := last.Get("parts.0.text")
					if !text.Exists() || text.String() != "" {
						t.Fatalf("trailing empty user turn missing: %s", output)
					}
				}
			},
		)
	}
}

func TestDropGeminiTrailingThoughtOnlyContent(t *testing.T) {
	for _, tc := range []struct {
		part string
		kept int64
	}{
		{`{"thought":true,"text":"reasoning","thoughtSignature":"fixture"}`, 1},
		{`{"thought":true,"functionResponse":{"id":"result"}}`, 2},
		{`{"thought":true,"inlineData":{"data":"Zml4dHVyZQ=="}}`, 2},
		{`{"text":"visible"}`, 2},
	} {
		input := []byte(
			`{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[` + tc.part + `]}]}`,
		)
		output := DropGeminiTrailingThoughtOnlyContent(input, "contents")
		if gjson.GetBytes(output, "contents.#").Int() != tc.kept || gjson.GetBytes(
			output, "contents.0.parts.0.text",
		).Str != "hello" {
			t.Fatalf("unexpected history for %s: %s", tc.part, output)
		}
		if tc.kept == 2 && !bytes.Equal(output, input) {
			t.Fatalf("non-reasoning content changed: %s", output)
		}
	}
}

func TestEnsureGeminiBoundaryUserContent(t *testing.T) {
	output := ensureGeminiBoundaryUserContent(
		[]byte(`{"contents":[{"role":"model","parts":[{"text":"answer"}]}]}`),
		"contents",
	)
	contents := gjson.GetBytes(output, "contents").Array()
	if len(contents) != 3 {
		t.Fatalf("contents len = %d, want 3; output=%s", len(contents), output)
	}
	if got := contents[0].Get("role").String(); got != "user" {
		t.Fatalf("first role = %q, want user", got)
	}
	if got := contents[1].Get("role").String(); got != "model" {
		t.Fatalf("middle role = %q, want model", got)
	}
	if got := contents[2].Get("role").String(); got != "user" {
		t.Fatalf("last role = %q, want user", got)
	}
}

func TestEnsureGeminiBoundaryUserContentReusesValidPayload(t *testing.T) {
	input := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
	output := ensureGeminiBoundaryUserContent(input, "contents")
	if &output[0] != &input[0] {
		t.Fatal("valid request should reuse the input payload")
	}
}
