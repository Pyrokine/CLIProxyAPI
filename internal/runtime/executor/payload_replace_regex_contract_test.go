package executor

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/tidwall/gjson"
)

func TestPayloadReplaceRuntimeKeepsValidStepsAroundInvalidRegex(t *testing.T) {
	cfg, err := config.ParseConfigBytes(
		[]byte(`payload:
  replace:
    - models: [{name: fixture}]
      target: {role: user, all: true}
      replacements:
        - {pattern: '[fixture-invalid-secret', replacement: fixture-private-replacement}
        - {draft: team}
        - {pattern: 'team-(\d+)', replacement: 'group:$1'}
        - {pattern: '', replacement: unused}
`),
	)
	if err != nil {
		t.Fatal(err)
	}
	input := []byte(`{"messages":[{"role":"user","content":"draft-11"},{"role":"user","content":"draft-42"}]}`)
	out := applyPayloadConfigWithRequest(cfg, "fixture", "openai", "openai", "", input, nil, "", "", nil, "openai")
	for path, want := range map[string]string{"messages.0.content": "group:11", "messages.1.content": "group:42"} {
		if value := gjson.GetBytes(out, path).String(); value != want {
			t.Fatalf("%s = %q, want %q", path, value, want)
		}
	}
	if rules := cfg.Payload.Replace[0].Replacements; len(rules) != 4 || !rules[0].HasInvalidRegex() ||
		!rules[3].HasInvalidRegex() {
		t.Fatal("request processing modified its shared configuration")
	}
}
