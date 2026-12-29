package claude_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers/claude"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func newGPTCompactionRouter(t *testing.T, transport http.RoundTripper) *gin.Engine {
	t.Helper()
	cfg, err := config.ParseConfigBytes([]byte("claude-code:\n  gpt-native-compaction: true\n"))
	if err != nil || !cfg.ClaudeCode.GPTNativeCompaction || cfg.ProxyURL != "" {
		t.Fatalf("expected native compaction enabled with no proxy: %v", err)
	}
	manager := auth.NewManager(nil, nil, nil)
	manager.SetHomeClientProvider(func() auth.HomeClient { return nil })
	manager.SetConfig(cfg)
	manager.SetRetryConfig(0, 0, 1)
	manager.SetRoundTripperProvider(clineHandlerTransport{transport})
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
	models := registry.GetGlobalRegistry()
	for _, account := range []string{"synthetic-a", "synthetic-b"} {
		credential, err := manager.Register(
			auth.WithSkipPersist(t.Context()), &auth.Auth{
				ID: t.Name() + account, Provider: "codex", Status: auth.StatusActive,
				Attributes: map[string]string{"plan_type": "pro"},
				Metadata:   map[string]any{"access_token": "synthetic-" + account, "account_id": account},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		models.RegisterClient(credential.ID, credential.Provider, registry.GetCodexProModels())
		manager.RefreshSchedulerEntry(credential.ID)
		t.Cleanup(func() { models.UnregisterClient(credential.ID) })
	}
	compat := runtimeexecutor.NewOpenAICompatExecutor("handoff-provider", cfg)
	manager.RegisterExecutor(compat)
	other, err := manager.Register(
		auth.WithSkipPersist(t.Context()), &auth.Auth{
			ID: t.Name() + "-compat", Provider: compat.Identifier(), Status: auth.StatusActive,
			Attributes: map[string]string{"base_url": "https://handoff.invalid/v1", "api_key": "synthetic-fixture"},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	models.RegisterClient(
		other.ID, other.Provider,
		[]*registry.ModelInfo{{ID: "deepseek-handoff", ContextLength: 128000}},
	)
	manager.RefreshSchedulerEntry(other.ID)
	t.Cleanup(
		func() {
			models.UnregisterClient(other.ID)
			if err := manager.StopDeferredAuthRecreates(context.Background()); err != nil {
				t.Error(err)
			}
		},
	)

	api := claude.NewCodeAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	router := gin.New()
	router.Use(
		func(c *gin.Context) {
			const caller = "synthetic-claude-caller"
			c.Set("apiKey", caller)
			identity := usage.HashAPIKeyIdentity(caller)
			c.Request = c.Request.WithContext(usage.WithAPIKeyIdentity(c.Request.Context(), identity))
		},
	)
	router.POST("/v1/messages", api.ClaudeMessages)
	router.POST("/v1/messages/count_tokens", api.ClaudeCountTokens)
	return router
}

func claudeCompactionText(t *testing.T, rec *httptest.ResponseRecorder, stream bool) string {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected a Claude message, got HTTP %d", rec.Code)
	}
	if !stream {
		msg := gjson.ParseBytes(rec.Body.Bytes())
		if msg.Get("content.#").Int() != 1 || msg.Get("content.0.type").Str != "text" ||
			msg.Get("stop_reason").Str != "end_turn" {
			t.Fatal("expected a completed Claude message with a single text block")
		}
		return msg.Get("content.0.text").Str
	}
	var text strings.Builder
	var started, ended bool
	for line := range strings.SplitSeq(rec.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		event := gjson.Parse(data)
		switch event.Get("type").Str {
		case "content_block_start":
			started = event.Get("content_block.type").Str == "text"
			text.WriteString(event.Get("content_block.text").Str)
		case "content_block_delta":
			if event.Get("delta.type").Str != "text_delta" {
				t.Fatal("expected a Claude text delta")
			}
			text.WriteString(event.Get("delta.text").Str)
		case "message_stop":
			ended = true
		case "error":
			t.Fatal("unexpected Claude stream error")
		}
	}
	if !started || !ended || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatal("expected a completed Claude text stream")
	}
	return text.String()
}

func TestClaudeGPTNativeCompactionHandoff(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(
			fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
				const model, other = "gpt-6.3-astra", "gpt-6.2-sol"
				const encrypted = "synthetic-encrypted-context"
				const summary = "The report is due on Friday"
				const followUp = "Preserve the revised deadline"
				const continuation = "This session is being continued from a previous conversation " +
					"that ran out of context. The summary below covers the earlier portion of the conversation." +
					"\n\nSummary:\n%s\n\n" + followUp
				var sent []gjson.Result
				roundTrip := func(req *http.Request) (*http.Response, error) {
					endpoint := "https://chatgpt.com/backend-api/codex/responses"
					if len(sent) == 3 {
						endpoint = "https://handoff.invalid/v1/chat/completions"
					}
					if req.Method != http.MethodPost || req.URL.String() != endpoint || req.Body == nil {
						t.Error("unexpected upstream target; expected Codex Responses V2")
						return nil, errors.New("unexpected offline request")
					}
					defer func() { _ = req.Body.Close() }()
					body, err := io.ReadAll(req.Body)
					if err == nil {
						body, err = handlers.DecodeRequestBody(body, req.Header.Get("Content-Encoding"))
					}
					if err != nil {
						t.Error("could not read the outgoing request")
						return nil, err
					}
					wire := gjson.ParseBytes(body)
					sent = append(sent, wire)
					if len(sent) == 4 {
						const chat = `{"id":"chatcmpl_mock","object":"chat.completion","model":"deepseek-handoff",` +
							`"choices":[{"index":0,"message":{"role":"assistant","content":"Friday"},` +
							`"finish_reason":"stop"}]}`
						return &http.Response{
							StatusCode: http.StatusOK, Request: req,
							Header: http.Header{"Content-Type": {"application/json"}},
							Body:   io.NopCloser(strings.NewReader(chat)),
						}, nil
					}
					output := `{"type":"message","id":"msg_entry","role":"assistant",` +
						`"content":[{"type":"output_text","text":"` + summary + `"}]}`
					if len(sent) == 1 {
						output = `{"type":"compaction","id":"cmp_entry","encrypted_content":"` + encrypted + `"}`
					}
					sse := `data: {"type":"response.completed","response":{"id":"resp_entry","status":"completed",` +
						`"model":` + wire.Get("model").Raw + `,"output":[` + output + `],` +
						`"usage":{"input_tokens":15,"output_tokens":3,"total_tokens":18}}}` + "\n\n"
					if stream && len(sent) > 1 && wire.Get("model").Str == model {
						sse = `data: {"type":"response.output_item.done","output_index":0,"item":` +
							output + "}\n\n" + sse
					}
					return &http.Response{
						StatusCode: http.StatusOK, Request: req,
						Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body:   io.NopCloser(strings.NewReader(sse)),
					}, nil
				}
				router := newGPTCompactionRouter(t, clineHandlerRoundTripFunc(roundTrip))
				const messages = "/v1/messages"
				post := func(path, target, mode, text string) *httptest.ResponseRecorder {
					t.Helper()
					streamReply := stream && target == model && path == messages
					if stream && target == model {
						target += "[1m]"
					}
					body, err := json.Marshal(
						gin.H{
							"model": target, "max_tokens": 1024, "stream": streamReply,
							"messages": []gin.H{{"role": "user", "content": []gin.H{{"type": "text", "text": text}}}},
						},
					)
					if err != nil {
						t.Fatal(err)
					}
					req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Anthropic-Version", "2023-06-01")
					req.Header.Set("X-Claude-Code-Session-Id", "synthetic-gpt-entry-session")
					if mode != "" {
						req.Header.Set("X-Claude-Code-Request-Class", "compaction")
						req.Header.Set("X-Claude-Code-Compaction", mode)
					}
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					return rec
				}

				const example = session.ClaudeGPTCompactionPrefix + "<opaque-record>"
				document := fmt.Sprintf(continuation, "Example:\n    "+example)
				auto := post(messages, model, "auto", document+"\nThe deadline moved to Friday")
				if len(sent) != 1 || sent[0].Get("model").Str != model || !sent[0].Get("stream").Bool() {
					t.Fatalf("automatic compaction: HTTP %d, expected one Codex request, got %d", auto.Code, len(sent))
				}
				input := sent[0].Get("input").Array()
				if len(input) < 2 || input[len(input)-1].Get("type").Str != "compaction_trigger" {
					t.Fatalf("Codex V2: expected history and a final compaction_trigger, input size=%d", len(input))
				}
				// CC 找不到摘要标签时会再次发送整段历史，后续请求仅携带标签内的正文
				reply := claudeCompactionText(t, auto, stream)
				inner, opened := strings.CutPrefix(reply, "<summary>")
				inner, closed := strings.CutSuffix(inner, "</summary>")
				marker := strings.TrimSpace(inner)
				if !opened || !closed || !strings.HasPrefix(marker, session.ClaudeGPTCompactionPrefix) ||
					strings.ContainsAny(marker, "\r\n<>") || strings.Contains(auto.Body.String(), encrypted) {
					t.Fatal("expected a tagged, single-line native record so Claude Code accepts the first reply")
				}
				history := fmt.Sprintf(continuation, marker+"\n    "+example)
				for _, text := range []string{history, document} {
					count := post(messages+"/count_tokens", model, "", text)
					if count.Code != http.StatusOK || len(sent) != 1 ||
						gjson.GetBytes(count.Body.Bytes(), "input_tokens").Int() <= 0 {
						t.Fatalf("local token count: HTTP %d, upstream calls=%d", count.Code, len(sent))
					}
				}
				for _, target := range []string{other, "deepseek-handoff"} {
					blocked := post(messages, target, "", history)
					if blocked.Code != http.StatusBadRequest || len(sent) != 1 ||
						!strings.Contains(gjson.GetBytes(blocked.Body.Bytes(), "error.message").Str, "/compact") ||
						strings.Contains(blocked.Body.String(), marker) ||
						strings.Contains(blocked.Body.String(), encrypted) {
						t.Fatalf("%s: HTTP %d, upstream calls=%d", target, blocked.Code, len(sent))
					}
				}

				manual := post(messages, model, "manual", history)
				if len(sent) != 2 || sent[1].Get("model").Str != model {
					t.Fatalf("manual summary: HTTP %d, upstream calls=%d", manual.Code, len(sent))
				}
				replay := sent[1].Get(`input.#(type=="compaction")`)
				if replay.Get("id").Str != "cmp_entry" || replay.Get("encrypted_content").Str != encrypted ||
					sent[1].Get(`input.#(type=="compaction_trigger")`).Exists() || strings.Contains(
					sent[1].Raw, marker,
				) ||
					!strings.Contains(sent[1].Get(`input.#(role=="user")#`).Raw, followUp) ||
					!strings.Contains(sent[1].Get(`input.#(role=="user")#`).Raw, "opaque-record") {
					t.Fatal("manual summary must replay native context and user text without a trigger or marker")
				}
				plain := claudeCompactionText(t, manual, stream)
				if plain != summary {
					t.Fatal("manual summary did not return the model's plain text")
				}
				next := post(messages, other, "", fmt.Sprintf(continuation, plain))
				if next.Code != http.StatusOK || len(sent) != 3 || sent[2].Get("model").Str != other ||
					!strings.Contains(sent[2].Get(`input.#(role=="user")#`).Raw, summary) ||
					sent[2].Get(`input.#(type=="compaction")`).Exists() ||
					sent[2].Get(`input.#(type=="compaction_trigger")`).Exists() ||
					strings.Contains(sent[2].Raw, marker) || strings.Contains(sent[2].Raw, encrypted) {
					t.Fatalf("plain-text handoff: HTTP %d, upstream calls=%d", next.Code, len(sent))
				}
				chat := post(messages, "deepseek-handoff", "", fmt.Sprintf(continuation, plain))
				if chat.Code != http.StatusOK || len(sent) != 4 || sent[3].Get("model").Str != "deepseek-handoff" ||
					!strings.Contains(sent[3].Get(`messages.#(role=="user")#`).Raw, summary) ||
					strings.Contains(sent[3].Raw, marker) || strings.Contains(sent[3].Raw, encrypted) ||
					gjson.GetBytes(chat.Body.Bytes(), "content.0.text").Str != "Friday" {
					t.Fatalf("Chat Completions handoff: HTTP %d, upstream calls=%d", chat.Code, len(sent))
				}

				damaged := post(messages, model, "manual", document+"\n"+marker+"!")
				if damaged.Code != http.StatusBadRequest || len(sent) != 4 {
					t.Fatal("an example must not hide a damaged record")
				}
				for _, mode := range []string{"", "manual"} {
					before := len(sent)
					reply := post(messages, model, mode, document)
					if reply.Code != http.StatusOK || len(sent) != before+1 {
						t.Errorf("document mode=%q: HTTP %d, upstream calls=%d", mode, reply.Code, len(sent)-before)
						continue
					}
					input := sent[before].Get("input")
					if input.Get(`#(role=="user").content.0.text`).Str != document ||
						input.Get(`#(type=="compaction")`).Exists() ||
						input.Get(`#(type=="compaction_trigger")`).Exists() ||
						claudeCompactionText(t, reply, stream) != summary {
						t.Errorf("expected ordinary text with the complete example, mode=%q", mode)
					}
				}
			},
		)
	}
}
