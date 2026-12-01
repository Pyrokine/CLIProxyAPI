package misc

import (
	"net/http"
	"testing"
)

func TestEnsureHeaderPreservesSourceTargetDefaultPriority(t *testing.T) {
	const field = "X-Codex-Turn-State"
	for _, tc := range []struct {
		name   string
		source http.Header
		target string
		want   string
	}{
		{"noncanonical", http.Header{"x-codex-turn-state": {" request-state "}}, "existing", "request-state"},
		{
			"canonical takes precedence", http.Header{field: {"first"}, "x-codex-turn-state": {"second"}}, "existing",
			"first",
		},
		{
			"conflicting alternate keys",
			http.Header{"x-codex-turn-state": {"first"}, "X-CODEX-TURN-STATE": {"second"}},
			"existing", "existing",
		},
		{"blank source", http.Header{"x-codex-turn-state": {" "}}, "existing", "existing"},
		{"default", nil, "", "fallback"},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				target := http.Header{field: {tc.target}}
				EnsureHeader(target, tc.source, field, " fallback ")
				if got := target.Get(field); got != tc.want {
					t.Fatalf("%s = %q, want %q", field, got, tc.want)
				}
			},
		)
	}
}
