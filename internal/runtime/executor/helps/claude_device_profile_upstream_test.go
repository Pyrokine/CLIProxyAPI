package helps

import (
	"context"
	"net/http"
	"strings"
	"testing"

	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestClaudeUpstreamStableSoftwarePreservesRequestUAExtensions(t *testing.T) {
	for _, home := range []bool{false, true} {
		t.Run(
			map[bool]string{false: "local", true: "Home"}[home], func(t *testing.T) {
				resetClaudeDeviceProfileCache()
				t.Cleanup(resetClaudeDeviceProfileCache)
				client := newFakeClaudeDeviceProfileKVClient()
				useFakeClaudeDeviceProfileKVClient(t, client, home, nil)
				auth := &cliproxyauth.Auth{ID: t.Name()}
				first := claudeDeviceHeaders("claude-cli/2.1.280 (external, cli) trace/first")
				first.Set("X-Stainless-Package-Version", "0.112.1")
				first.Set("X-Stainless-Runtime-Version", "v26.3.0")
				baseline, err := ResolveClaudeDeviceProfileRequired(
					context.Background(), auth, "synthetic-key", first, nil,
				)
				if err != nil {
					t.Fatal(err)
				}
				next := claudeDeviceHeaders("claude-cli/2.1.281 (external, cli) trace/next")
				next.Set("X-Stainless-Package-Version", "99.0.0")
				next.Set("X-Stainless-Runtime-Version", "v99.0.0")
				lower := make(http.Header, len(next))
				for key, values := range next {
					lower[strings.ToLower(key)] = values
				}
				result, err := ResolveClaudeDeviceProfileRequired(
					context.Background(), auth, "synthetic-key", lower, nil,
				)
				if err != nil {
					t.Fatal(err)
				}
				if result.UserAgent != "claude-cli/2.1.280 (external, cli) trace/next" ||
					result.PackageVersion != baseline.PackageVersion ||
					result.RuntimeVersion != baseline.RuntimeVersion {
					t.Fatalf("stable software changed or request suffix lost: %+v baseline=%+v", result, baseline)
				}
				again, err := ResolveClaudeDeviceProfileRequired(
					context.Background(), auth, "synthetic-key", first, nil,
				)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.HasSuffix(again.UserAgent, "trace/first") {
					t.Fatalf("per-request suffix entered persisted profile: %q", again.UserAgent)
				}
			},
		)
	}
}
