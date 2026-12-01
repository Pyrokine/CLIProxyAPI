package executor

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexHostedImageValidationUsesFinalModelBeforeDispatch(t *testing.T) {
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "synthetic-codex", Protocol: "codex"}},
					Params: map[string]any{"model": "gpt-5.6-sol"},
				},
			},
		},
	}
	cfg.ProxyURL = "http://127.0.0.1:1"
	ctx := util.WithRoundTripper(
		t.Context(), devinTestRoundTripper(
			func(*http.Request) (*http.Response, error) {
				t.Error("forced hosted image reached the HTTP transport")
				return nil, errors.New("unexpected synthetic outbound request")
			},
		),
	)
	auth := &cliproxyauth.Auth{
		ID: "synthetic-codex", Provider: "codex",
		Attributes: map[string]string{"auth_kind": "oauth"},
		Metadata:   map[string]any{"access_token": "synthetic-not-a-token"},
	}
	req := cliproxyexecutor.Request{
		Model: "synthetic-codex", Payload: []byte(`{"input":"test",` +
			`"tools":[{"type":"image_generation"}],"tool_choice":{"type":"image_generation"}}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	for _, exec := range []interface {
		Execute(
			context.Context,
			*cliproxyauth.Auth,
			cliproxyexecutor.Request,
			cliproxyexecutor.Options,
		) (cliproxyexecutor.Response, error)
		ExecuteStream(
			context.Context,
			*cliproxyauth.Auth,
			cliproxyexecutor.Request,
			cliproxyexecutor.Options,
		) (*cliproxyexecutor.StreamResult, error)
	}{newCodexExecutor(cfg), newCodexWebsocketsExecutor(cfg)} {
		_, err := exec.Execute(ctx, auth, req, opts)
		assertCodexHostedImageRejection(t, err)
		_, err = exec.ExecuteStream(ctx, auth, req, opts)
		assertCodexHostedImageRejection(t, err)
	}
}

func assertCodexHostedImageRejection(t *testing.T, err error) {
	t.Helper()
	var typed cliproxyexecutor.ExecutionDispositionError
	if !errors.As(err, &typed) || statusErrCode(err) != http.StatusBadRequest {
		t.Fatalf("want local HTTP 400 for forced hosted image, got %v", err)
	}
	disposition := typed.ExecutionDisposition()
	if disposition.DispatchPhase != cliproxyexecutor.DispatchPhaseNotSent ||
		disposition.EffectScope != cliproxyexecutor.StateEffectScopeRequest ||
		disposition.RetryDirective != cliproxyexecutor.RetryDirectiveNoRetry {
		t.Fatalf("unexpected hosted-image rejection disposition: %+v", disposition)
	}
}

func TestCodexHostedSearchHistoryUsesNativeSearchOnly(t *testing.T) {
	const body = `{"input":[{"type":"web_search_call","id":"ws_synthetic"},` +
		`{"type":"tool_search_call","id":"tsc_synthetic"},{"type":"message","role":"user","content":"hi"}],` +
		`"tools":[{"type":"function","name":"web_search"}]}`
	for _, lite := range []bool{false, true} {
		out, err := reconcileCodexWebSearchHistory([]byte(body), lite)
		if err != nil {
			t.Fatal(err)
		}
		root := gjson.ParseBytes(out)
		if root.Get(`input.#(type=="web_search_call")`).Exists() == lite ||
			root.Get(`tools.#(type=="web_search")`).Exists() == lite ||
			root.Get(`input.#(type=="tool_search_call").id`).Str != "tsc_synthetic" ||
			root.Get(`tools.#(type=="function").name`).Str != "web_search" {
			t.Fatalf("lite = %t, unexpected history or declarations: %s", lite, out)
		}
	}
}
