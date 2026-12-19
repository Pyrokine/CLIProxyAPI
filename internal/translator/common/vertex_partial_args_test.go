package common

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestVertexPartialArgumentsReassembleByPath(t *testing.T) {
	var state VertexToolArguments
	var deltas strings.Builder
	for i, raw := range []string{
		`{"functionCall":{"id":"upstream","name":"lookup","partialArgs":[{"jsonPath":"$.query",` +
			`"stringValue":"north \"","willContinue":true}],"willContinue":true}}`,
		`{"functionCall":{"partial_args":[{"json_path":"$.query","string_value":"gate\"","will_continue":true},{` +
			`"jsonPath":"$.items[2]","numberValue":"9007199254740993"},{"jsonPath":"$['\uD83D\uDE00']",` +
			`"boolValue":false}],"will_continue":true}}`,
		`{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$.query"},{"jsonPath":"$.items[0]",` +
			`"nullValue":null},{"jsonPath":"$.items[1]","numberValue":0},{"jsonPath":"$['a.b']","stringValue":"ok"}]` +
			`,"willContinue":true}}`,
		`{"functionCall":{}}`,
	} {
		state.NextFrame()
		call, started, delta, native, err := state.Push(0, gjson.Parse(raw))
		if err != nil || !native || started != (i == 0) || call.ID != "upstream" || call.Complete != (i == 3) {
			t.Fatalf("frame %d: call=%+v, started=%t, native=%t, err=%v", i, call, started, native, err)
		}
		if i == 0 && !strings.Contains(delta, "north ") {
			t.Fatalf("first fragment was buffered: %q", delta)
		}
		deltas.WriteString(delta)
		if call.Arguments() != deltas.String() {
			t.Fatalf("frame %d: deltas %q, full %q", i, deltas.String(), call.Arguments())
		}
	}
	const want = `{"query":"north \"gate\"","items":[null,0,9007199254740993],"😀":false,"a.b":"ok"}`
	if deltas.String() != want || state.CheckEnd() != nil || state.bytes != 0 {
		t.Fatalf("arguments=%q, check=%v, buffered=%d; want %s", deltas.String(), state.CheckEnd(), state.bytes, want)
	}
}

func TestVertexPartialArgumentsWireAliases(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, fragments, flag, partIndex string
	}{
		{"snake", `"function_call":`, `"partial_args":`, `"will_continue":`, `"index":2`},
		{"null-call", `"functionCall":null,"function_call":`, `"partial_args":`, `"will_continue":`, `"index":2`},
		{"wrong-call-type", `"functionCall":[],"function_call":`, `"partial_args":`, `"will_continue":`, `"index":2`},
		{"null-fragments", `"functionCall":`, `"partialArgs":null,"partial_args":`, `"willContinue":`, `"partIndex":2`},
		{"null-flag", `"functionCall":`, `"partialArgs":`, `"willContinue":null,"will_continue":`, `"partIndex":2`},
		{"null-index", `"functionCall":`, `"partialArgs":`, `"willContinue":`, `"partIndex":null,"index":2`},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				var state VertexToolArguments
				var deltas strings.Builder
				for frame, tail := range []string{
					`"id":"call","name":"lookup",` + tc.fragments +
						`[{"json_path":"$.q","string_value":"start-","will_continue":true}],` + tc.flag + `true`,
					tc.fragments + `[{"json_path":"$.q","string_value":"end"}],` + tc.flag + `false`,
				} {
					state.NextFrame()
					part := gjson.Parse(`{` + tc.partIndex + `,` + tc.prefix + `{` + tail + `}}`)
					call, started, delta, handled, err := state.Push(0, part)
					if err != nil || !handled || call == nil || started != (frame == 0) ||
						call.Complete != (frame == 1) ||
						call.ID != "call" || call.Name != "lookup" || call.partIndex != 2 {
						t.Fatalf(
							"frame %d: call=%+v, started=%t, handled=%t, err=%v", frame, call, started, handled, err,
						)
					}
					deltas.WriteString(delta)
					if call.Arguments() != deltas.String() {
						t.Fatalf("frame %d: deltas=%q, full=%q", frame, deltas.String(), call.Arguments())
					}
				}
				if deltas.String() != `{"q":"start-end"}` || state.CheckEnd() != nil ||
					state.open != 0 || state.bytes != 0 {
					t.Fatalf(
						"arguments=%q, check=%v, open=%d, bytes=%d", deltas.String(), state.CheckEnd(), state.open,
						state.bytes,
					)
				}
			},
		)
	}
}

func TestVertexPartialArgumentsFragmentAliases(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"path", `{"jsonPath":null,"json_path":"$.q","string_value":"ok"}`, `{"q":"ok"}`},
		{"flag", `{"json_path":"$.q","string_value":"ok","willContinue":null,"will_continue":false}`, `{"q":"ok"}`},
		{"string", `{"json_path":"$.q","stringValue":null,"string_value":"ok"}`, `{"q":"ok"}`},
		{
			"number", `{"json_path":"$.q","numberValue":null,"number_value":"9007199254740993"}`,
			`{"q":9007199254740993}`,
		},
		{"bool", `{"json_path":"$.q","boolValue":null,"bool_value":false}`, `{"q":false}`},
		{"null", `{"json_path":"$.q","nullValue":null,"null_value":"invalid"}`, `{"q":null}`},
		{"false-priority", `{"json_path":"$.q","boolValue":false,"bool_value":true}`, `{"q":false}`},
		{"empty-string-priority", `{"json_path":"$.q","stringValue":"","string_value":"other"}`, `{"q":""}`},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				var state VertexToolArguments
				part := gjson.Parse(`{"function_call":{"name":"lookup","partial_args":[` + tc.raw + `]}}`)
				call, started, delta, handled, err := state.Push(0, part)
				if err != nil || !handled || !started || call == nil ||
					!call.Complete || delta != tc.want || state.CheckEnd() != nil {
					t.Fatalf(
						"call=%+v, started=%t, handled=%t, delta=%q, err=%v; want %s", call, started, handled, delta,
						err, tc.want,
					)
				}
			},
		)
	}
}

func TestVertexPartialArgumentsAliasPriorityAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		err       error
		handled   bool
	}{
		{
			"empty-call-priority", `{"functionCall":{},"function_call":{"name":"ignored","will_continue":true}}`, nil,
			true,
		},
		{
			"empty-array-false-priority",
			`{"function_call":{"name":"lookup","args":{},"partialArgs":[],"partial_args":[{}],` +
				`"willContinue":false,"will_continue":true}}`,
			nil, false,
		},
		{
			"invalid-fragments", `{"function_call":{"name":"lookup","partialArgs":null,"partial_args":{}}}`,
			errVertexArguments, true,
		},
		{
			"invalid-flag", `{"function_call":{"name":"lookup","willContinue":null,"will_continue":"false"}}`,
			errVertexArguments, true,
		},
		{
			"invalid-path",
			`{"function_call":{"name":"lookup","partial_args":[{"jsonPath":null,"json_path":0,"string_value":"x"}]}}`,
			errVertexArguments, true,
		},
		{
			"invalid-number",
			`{"function_call":{"name":"lookup","partial_args":[{"json_path":"$.q",` +
				`"numberValue":"bad","number_value":1}]}}`,
			errVertexArguments, true,
		},
		{"non-object-calls", `{"functionCall":null,"function_call":[]}`, nil, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				var state VertexToolArguments
				call, started, delta, handled, err := state.Push(0, gjson.Parse(tc.raw))
				if !errors.Is(err, tc.err) || call != nil || started || delta != "" || handled != tc.handled {
					t.Fatalf(
						"call=%+v, started=%t, delta=%q, handled=%t, err=%v; want handled=%t, err=%v", call, started,
						delta, handled, err, tc.handled, tc.err,
					)
				}
			},
		)
	}
}

func TestVertexPartialArgumentsIdentityAndBounds(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		err       error
	}{
		{
			"path", `{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$.items[1025]","numberValue":1}]}}`,
			errVertexArguments,
		},
		{
			"depth", `{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$` + strings.Repeat(
				".x", 65,
			) + `","numberValue":1}]}}`, errVertexArguments,
		},
		{"partial-shape", `{"functionCall":{"name":"lookup","partialArgs":{}}}`, errVertexArguments},
		{
			"unfinished-value",
			`{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$.q","stringValue":"value",` +
				`"willContinue":true}]}}`,
			errVertexUnclosed,
		},
		{
			"duplicate-value",
			`{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$.n","numberValue":0},{` +
				`"jsonPath":"$.n","numberValue":1}]}}`,
			errVertexArguments,
		},
		{
			"size",
			`{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$.q","stringValue":"` + strings.Repeat(
				"x", vertexArgumentLimit,
			) + `"}]}}`, errVertexLimit,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				var state VertexToolArguments
				_, _, delta, _, err := state.Push(0, gjson.Parse(tc.raw))
				if !errors.Is(err, tc.err) || delta != "" {
					t.Fatalf("error=%v, delta length=%d, want %v and no delta", err, len(delta), tc.err)
				}
			},
		)
	}

	t.Run(
		"candidate and repeated-name matching", func(t *testing.T) {
			var state VertexToolArguments
			state.NextFrame()
			for _, tc := range []struct {
				candidate int
				id, key   string
			}{{0, "first", "a"}, {0, "second", "b"}, {1, "first", "a"}} {
				part := gjson.Parse(
					fmt.Sprintf(
						`{"functionCall":{"id":%q,"name":"lookup","partialArgs":[{"jsonPath":"$.%s",`+
							`"stringValue":"start-","willContinue":true}],"willContinue":true}}`,
						tc.id, tc.key,
					),
				)
				if _, started, _, _, err := state.Push(tc.candidate, part); err != nil || !started {
					t.Fatalf("start %s/%d = %t, %v", tc.id, tc.candidate, started, err)
				}
			}
			state.NextFrame()
			if _, _, _, _, err := state.Push(0, gjson.Parse(`{"functionCall":{}}`)); !errors.Is(
				err, errVertexIdentity,
			) {
				t.Fatalf("ambiguous empty continuation error = %v", err)
			}
			for _, tc := range []struct {
				candidate int
				id, key   string
			}{{0, "second", "b"}, {0, "first", "a"}, {1, "first", "a"}} {
				part := gjson.Parse(
					fmt.Sprintf(
						`{"functionCall":{"partialArgs":[{"jsonPath":"$.%s","stringValue":"end"}]}}`, tc.key,
					),
				)
				call, started, _, _, err := state.Push(tc.candidate, part)
				if err != nil || started || call.ID != tc.id || call.Arguments() != fmt.Sprintf(
					`{"%s":"start-end"}`, tc.key,
				) {
					t.Fatalf("candidate %d, call=%+v, started=%t error=%v", tc.candidate, call, started, err)
				}
			}
			if err := state.CheckEnd(); err != nil {
				t.Fatal(err)
			}
		},
	)

	t.Run(
		"whole and parameterless", func(t *testing.T) {
			var state VertexToolArguments
			_, _, _, native, err := state.Push(
				0,
				gjson.Parse(`{"functionCall":{"name":"lookup","args":{"n":0},"partialArgs":[],"willContinue":false}}`),
			)
			if native || err != nil {
				t.Fatalf("whole args classified as native: err=%v", err)
			}
			call, started, delta, _, err := state.Push(
				0, gjson.Parse(`{"functionCall":{"name":"ping","willContinue":false}}`),
			)
			if err != nil || !started || !call.Complete || delta != `{}` {
				t.Fatalf("parameterless call=%+v, delta=%q, error=%v", call, delta, err)
			}
		},
	)
}
