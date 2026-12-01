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
		(`{"functionCall":{"id":"upstream","name":"lookup","partialArgs":[{"jsonPath":"$.query",` +
			`"stringValue":"north \"","willContinue":true}],"willContinue":true}}`),
		(`{"functionCall":{"partial_args":[{"json_path":"$.query","string_value":"gate\"","will_continue":true},{` +
			`"jsonPath":"$.items[2]","numberValue":"9007199254740993"},{"jsonPath":"$['\uD83D\uDE00']",` +
			`"boolValue":false}],"will_continue":true}}`),
		(`{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$.query"},{"jsonPath":"$.items[0]",` +
			`"nullValue":null},{"jsonPath":"$.items[1]","numberValue":0},{"jsonPath":"$['a.b']","stringValue":"ok"}]` +
			`,"willContinue":true}}`),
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
			(`{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$.q","stringValue":"value",` +
				`"willContinue":true}]}}`),
			errVertexUnclosed,
		},
		{
			"duplicate-value",
			(`{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$.n","numberValue":0},{` +
				`"jsonPath":"$.n","numberValue":1}]}}`),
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
						(`{"functionCall":{"id":%q,"name":"lookup","partialArgs":[{"jsonPath":"$.%s",` +
							`"stringValue":"start-","willContinue":true}],"willContinue":true}}`),
						tc.id, tc.key,
					),
				)
				if _, started, _, _, err := state.Push(tc.candidate, part); err != nil || !started {
					t.Fatalf("start %s/%d = %t, %v", tc.id, tc.candidate, started, err)
				}
			}
			state.NextFrame()
			if _, _, _, _, err := state.Push(0, gjson.Parse(`{"functionCall":{}}`)); !errors.Is(err, errVertexIdentity) {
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
