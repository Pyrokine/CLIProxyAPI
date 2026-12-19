package executor

import (
	"context"
	"testing"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexUpstreamGPT6LocalTokenEstimate(t *testing.T) {
	for _, model := range []string{"gpt-6", "gpt-6.1-sol", "gpt-6-sol", " GPT-6.2-SOL "} {
		enc, err := tokenizerForCodexModel(model)
		if err != nil {
			t.Fatalf("%q: %v", model, err)
		}
		count, err := countCodexInputTokens(enc, []byte(`{"input":[{"role":"user","content":"synthetic hello"}]}`))
		if err != nil || count <= 0 {
			t.Fatalf("%q count=%d err=%v", model, count, err)
		}
	}
	result, err := (&codexExecutor{}).CountTokens(
		context.Background(), nil, cliproxyexecutor.Request{Model: "gpt-6.1-sol", Payload: []byte(`{"input":"hello"}`)},
		cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse},
	)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(result.Payload, "response.usage.input_tokens").Int() <= 0 {
		t.Fatalf("CountTokens=%s", result.Payload)
	}
}
