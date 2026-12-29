package executor

import (
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestClaudeContinuityScopesDerivedPromptAndHistory(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"same opening"}],"max_tokens":32}`)
	begin := func(caller, id, account, session string) claudeDiagnosticsRequestState {
		auth := &cliproxyauth.Auth{ID: id, Metadata: map[string]any{"account_uuid": account}}
		_, state := prepareClaudeContinuity(body, body, auth, session, caller, false, false, true, false)
		return state
	}
	first := begin("caller-1", "file-a", "account-a", "session-a")
	commitClaudeDiagnostics(first, "msg_scoped")
	repeat := begin("caller-1", "file-a", "account-a", "session-a")
	if first.key == "" || first.promptID == "" || repeat.key != first.key || repeat.promptID != first.promptID {
		t.Fatal("same caller, account and session must retain their prompt")
	}
	for _, other := range []claudeDiagnosticsRequestState{
		begin("caller-2", "file-a", "account-a", "session-a"),
		begin("caller-1", "file-b", "account-a", "session-a"),
		begin("caller-1", "file-a", "account-b", "session-a"),
		begin("caller-1", "file-a", "account-a", "session-b"),
	} {
		if other.key == first.key || other.promptID == first.promptID || other.billingTurn.PromptIndex != 0 {
			t.Fatal("a different caller, credential, account or session inherited the prompt")
		}
	}
}

func TestClaudeNativeEmptyTextBeforePayloadRules(t *testing.T) {
	const model = "claude-opus-5"
	const payload = `{"model":"claude-opus-5","max_tokens":20,"messages":[` +
		`{"role":"user","content":[{"type":"text","text":""},{"type":"text","text":"  "}]},` +
		`{"role":"assistant","content":[{"type":"text","text":""}]},` +
		`{"role":"user","content":[{"type":"text","text":"end"}]}]}`
	for _, operation := range []string{"messages", "stream", "count"} {
		for _, mode := range []string{"native", "override", "gateway"} {
			if mode == "gateway" && operation == "count" {
				continue // Gateways count locally.
			}
			t.Run(
				operation+"/"+mode, func(t *testing.T) {
					cfg := &config.Config{DisableClaudeCloakMode: true}
					auth := &cliproxyauth.Auth{
						Provider: "claude", Attributes: map[string]string{"api_key": "synthetic"},
					}
					if mode == "gateway" {
						auth.Attributes["base_url"] = "https://gateway.invalid"
					} else if mode == "override" {
						cfg.Payload.Override = []config.PayloadRule{
							{
								Models: []config.PayloadModelRule{{Name: model}},
								Params: map[string]any{"messages.1.content.0.text": ""},
							},
						}
					}
					var messages gjson.Result
					ctx := util.WithRoundTripper(
						t.Context(),
						claudeContractTransport(
							func(r *http.Request) (*http.Response, error) {
								body, err := io.ReadAll(r.Body)
								if err != nil {
									return nil, err
								}
								messages = gjson.GetBytes(body, "messages")
								return claudeContractResponse(r, body), nil
							},
						),
					)
					executeClaudeContractRequest(
						t, NewClaudeExecutor(cfg), ctx, auth,
						cliproxyexecutor.Request{Model: model, Payload: []byte(payload)},
						cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}, operation,
					)
					if mode == "gateway" {
						if messages.Get("#").Int() != 3 || messages.Get("1.content.0.text").Raw != `""` {
							t.Fatalf("gateway history changed: %s", messages.Raw)
						}
						return
					}
					wantLast := `"end"`
					if mode == "override" {
						wantLast = `""`
					}
					if messages.Get("#").Int() != 2 || messages.Get("0.content.#").Int() != 1 ||
						messages.Get("0.content.0.text").Str != "  " ||
						messages.Get("1.content.0.text").Raw != wantLast {
						t.Fatalf("unexpected native history: %s", messages.Raw)
					}
				},
			)
		}
	}
}

func TestClaudeExecutorMissingRenewal(t *testing.T) {
	auth := &cliproxyauth.Auth{Provider: "claude", Metadata: map[string]any{"refresh_token": " \t"}}
	out, err := NewClaudeExecutor(&config.Config{}).Refresh(t.Context(), auth)
	if out != nil || !errors.Is(err, cliproxyauth.ErrCredentialRefreshUnavailable) {
		t.Fatalf("empty renewal returned %v, %v", out, err)
	}
	auth.Metadata["refreshToken"] = "  synthetic  "
	if claudeRefreshToken(auth) != "synthetic" {
		t.Fatal("whitespace in the primary field hid a non-empty legacy value")
	}
}
