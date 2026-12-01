package pluginhost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	_ "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type aliasReplayTransport func(*http.Request) (*http.Response, error)

func (f aliasReplayTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHostClaudeOAuthAliasesPreserveAuthenticatedCaller(t *testing.T) {
	const model = "claude-opus-4-7"
	const principal = "synthetic-alias-caller-a"
	body := []byte(`{"model":"` + model + `","max_tokens":20,"metadata":{"caller_scope":"untrusted"},` +
		`"messages":[{"role":"user","content":"Find a fixture"}],` +
		`"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`)
	type outbound struct{ name, session, path string }
	observed := make(chan outbound, 8)
	transport := aliasReplayTransport(
		func(r *http.Request) (*http.Response, error) {
			payload, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			name := gjson.GetBytes(payload, "tools.0.name").String()
			select {
			case observed <- outbound{name, r.Header.Get("X-Claude-Code-Session-Id"), r.URL.Path}:
			default:
				return nil, fmt.Errorf("unexpected extra dispatch")
			}
			w := httptest.NewRecorder()
			switch {
			case strings.HasSuffix(r.URL.Path, "/count_tokens"):
				_, _ = fmt.Fprint(w, `{"input_tokens":17}`)
			case gjson.GetBytes(payload, "stream").Bool():
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(
					w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"fixture\",\"model\":%q}}\n\n", model,
				)
				_, _ = fmt.Fprintf(
					w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":"+
						"{\"type\":\"tool_use\",\"id\":\"tool-one\",\"name\":%q,\"input\":{}}}\n\n", name,
				)
				_, _ = fmt.Fprint(
					w, "data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
						("data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{"+
							"\"output_tokens\":1}}\n\n")+
						"data: {\"type\":\"message_stop\"}\n\n",
				)
			default:
				_, _ = fmt.Fprintf(
					w, `{"id":"fixture","type":"message","role":"assistant","model":%q,`+
						`"content":[{"type":"tool_use","id":"tool-one","name":%q,"input":{}}],`+
						`"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`, model, name,
				)
			}
			response := w.Result()
			response.Request = r
			return response, nil
		},
	)
	cfg := &config.Config{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetHomeClientProvider(func() coreauth.HomeClient { return nil })
	manager.SetConfig(cfg)
	manager.RegisterExecutor(runtimeexecutor.NewClaudeExecutor(cfg))
	credential := &coreauth.Auth{
		ID: t.Name(), Provider: "claude", Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "sk-ant-oat01-test"},
		Metadata: map[string]any{
			"account_uuid":      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			"claude_device_ids": []string{strings.Repeat("a", 64)},
		},
	}
	if _, err := manager.Register(t.Context(), credential); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, "claude", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	host := New()
	host.SetModelExecutor(base)
	ctx, cancel := context.WithTimeout(util.WithRoundTripper(t.Context(), transport), 4*time.Second)
	defer cancel()
	principalContext := coreusage.WithAPIKeyIdentity(ctx, coreusage.HashAPIKeyIdentity(principal))
	readOutbound := func(path string) outbound {
		t.Helper()
		select {
		case got := <-observed:
			if got.path != path || !strings.HasPrefix(got.name, "mcp__") {
				t.Fatalf("unexpected outbound request: %+v", got)
			}
			return got
		default:
			t.Fatal("request did not reach the fixture transport")
			return outbound{}
		}
	}
	ordinary := func(requestCtx context.Context) outbound {
		t.Helper()
		result, _, failure := base.ExecuteWithAuthManager(requestCtx, "claude", model, body, "")
		if failure != nil || gjson.GetBytes(result, "content.0.name").String() != "lookup" {
			t.Fatalf("ordinary response = %s, error = %+v", result, failure)
		}
		return readOutbound("/v1/messages")
	}
	original := ordinary(principalContext)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	ginCtx.Set("apiKey", principal)
	if got := ordinary(util.WithGinContext(ctx, ginCtx)); got.name != original.name {
		t.Fatalf("Gin and no-Gin alias differ: %q and %q", got.name, original.name)
	}
	caller := withHostCallbackPluginID(ctx, "alias-fixture")
	invoke := func(method string, req any) ([]byte, error) {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		return host.callFromPlugin(caller, method, raw)
	}
	for _, stream := range []bool{false, true} {
		func() {
			method, handle := pluginabi.MethodHostModelExecute, "ordinary-handle"
			if stream {
				method, handle = pluginabi.MethodHostModelExecuteStream, "stream-handle"
			}
			parent := context.WithValue(principalContext, pluginCallerScopeKey{}, handle)
			id, closeCallback := host.openCallbackContextForPlugin(parent, "alias-fixture")
			defer closeCallback()
			req := rpcHostModelExecutionRequest{
				HostCallbackID: id, EntryProtocol: "claude", ExitProtocol: "claude",
				Model: model, Body: body, Stream: stream, CallerScope: "untrusted",
			}
			if _, err := invoke(method, req); err == nil || !strings.Contains(err.Error(), "caller scope") {
				t.Fatalf("untrusted scope accepted: %v", err)
			}
			req.CallerScope = handle
			if stream {
				req.CallerScope = "" // Older plugins omit the handle.
			}
			raw, err := invoke(method, req)
			if err != nil {
				t.Fatal(err)
			}
			if !stream {
				response, err := decodeRPCEnvelope[pluginapi.HostModelExecutionResponse](raw)
				if err != nil {
					t.Fatalf("decode nested response: %v", err)
				}
				if gjson.GetBytes(response.Body, "content.0.name").String() != "lookup" {
					t.Fatalf("nested response = %s", response.Body)
				}
			} else {
				response, err := decodeRPCEnvelope[pluginapi.HostModelStreamResponse](raw)
				if err != nil || response.StreamID == "" {
					t.Fatalf("nested stream = %+v, error = %v", response, err)
				}
				var output strings.Builder
				for {
					raw, err := invoke(
						pluginabi.MethodHostModelStreamRead,
						pluginapi.HostModelStreamReadRequest{StreamID: response.StreamID},
					)
					if err != nil {
						t.Fatal(err)
					}
					chunk, err := decodeRPCEnvelope[pluginapi.HostModelStreamReadResponse](raw)
					if err != nil || chunk.Error != "" {
						t.Fatalf("nested stream chunk = %+v, error = %v", chunk, err)
					}
					output.Write(chunk.Payload)
					if chunk.Done {
						break
					}
				}
				if text := output.String(); !strings.Contains(text, `"name":"lookup"`) || !strings.Contains(
					text, "message_stop",
				) {
					t.Fatalf("nested stream did not restore the tool name or terminal: %s", text)
				}
			}
			if got := readOutbound("/v1/messages"); original.session == "" || got != original {
				t.Fatalf("nested request changed the caller's alias or session: got %+v, want %+v", got, original)
			}
		}()
	}
	count, _, failure := base.ExecuteCountWithAuthManager(principalContext, "claude", model, body, "")
	if failure != nil || gjson.GetBytes(count, "input_tokens").Int() != 17 ||
		readOutbound("/v1/messages/count_tokens").name != original.name {
		t.Fatalf("count did not use the caller's alias: %s, error = %+v", count, failure)
	}
	other := ordinary(coreusage.WithAPIKeyIdentity(ctx, coreusage.HashAPIKeyIdentity("synthetic-alias-caller-b")))
	if other.name == original.name || other.session == original.session {
		t.Fatalf("separate caller reused the alias or session: %+v", other)
	}
	keyless := ordinary(ctx)
	if local := ordinary(
		coreusage.WithAPIKeyIdentity(
			ctx, handlers.DirectLoopbackIdentity,
		),
	); keyless.name == original.name || local != keyless || len(observed) != 0 {
		t.Fatalf(
			"keyless route or dispatch count changed: keyless=%+v local=%+v extra=%d", keyless, local, len(observed),
		)
	}
}
