package executor

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	claudeGPTModel = "gpt-6.3-astra"
	claudeGPTItem  = `{"type":"compaction","id":"cmp_first","encrypted_content":"opaque-first"}`
	claudeGPTText  = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"portable"}]}`
)

func claudeGPTEvent(output string) string {
	return `data: {"type":"response.completed","response":{"id":"resp_test","status":"completed",` +
		`"model":"` + claudeGPTModel + `","output":[` + output + `],"usage":{"input_tokens":40,` +
		`"input_tokens_details":{"cached_tokens":30},"output_tokens":4,"total_tokens":44}}}` + "\n\n"
}

func claudeGPTRequest(trigger, text string) (core.Request, core.Options) {
	body, _ := sjson.SetBytes(
		[]byte(`{"model":"`+claudeGPTModel+`","max_tokens":32000,`+
			`"messages":[{"role":"user","content":[{"type":"text"}]}]}`), "messages.0.content.0.text", text,
	)
	h := make(http.Header)
	h.Set("X-Claude-Code-Session-Id", "cc-compact-session")
	if trigger != "" {
		h.Set("X-Claude-Code-Request-Class", "compaction")
		h.Set("X-Claude-Code-Compaction", trigger)
	}
	return core.Request{Model: claudeGPTModel, Payload: body}, core.Options{
		SourceFormat: translator.FormatClaude, Headers: h,
		Metadata: map[string]any{core.CallerScopeMetadataKey: "caller-one"},
	}
}

type claudeGPTUpstream struct {
	events string
	calls  int
	body   []byte
	beta   string
}

func (u *claudeGPTUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	u.calls++
	if r.URL.String() != codexDefaultBaseURL+"/responses" {
		return nil, errors.New("expected the native Responses endpoint")
	}
	var err error
	u.body, err = io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	u.beta = r.Header.Get("X-Codex-Beta-Features")
	return &http.Response{
		StatusCode: http.StatusOK, Request: r, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(u.events)),
	}, nil
}

// CC 缺少摘要标签时会重新请求压缩，保存历史时只保留标签内的记录
func claudeGPTSavedMarker(t *testing.T, reply string) string {
	t.Helper()
	lines := strings.Split(reply, "\n")
	if len(lines) != 3 || lines[0] != "<summary>" || lines[2] != "</summary>" ||
		!strings.HasPrefix(lines[1], session.ClaudeGPTCompactionPrefix) {
		t.Fatal("expected one native record inside Claude Code summary tags")
	}
	return lines[1]
}

func TestClaudeGPTCompactionRoundTrip(t *testing.T) {
	capture := newCodexContractUsageCapture(t)
	auth := codexOAuthTestAuth("")
	auth.ID = capture.authID
	cfg := &config.Config{}
	cfg.ClaudeCode.GPTNativeCompaction = true
	auth.Attributes["header:X-Codex-Beta-Features"] = "existing_feature"
	exec := NewCodexAutoExecutor(cfg)
	u := &claudeGPTUpstream{events: claudeGPTEvent(claudeGPTText + "," + claudeGPTItem)}
	ctx := util.WithRoundTripper(t.Context(), u)
	req, opts := claudeGPTRequest("auto", "remember the user's decision")
	resp, err := exec.Execute(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	marker := claudeGPTSavedMarker(t, gjson.GetBytes(resp.Payload, "content.0.text").Str)
	if strings.Contains(marker, "opaque-first") ||
		gjson.GetBytes(resp.Payload, "content.#").Int() != 1 ||
		gjson.GetBytes(resp.Payload, "stop_reason").Str != "end_turn" {
		t.Fatal("Claude did not receive exactly one wrapped record")
	}
	if u.calls != 1 || !strings.Contains(u.beta, "existing_feature") ||
		strings.Count(u.beta, "remote_compaction_v2") != 1 ||
		gjson.GetBytes(u.body, "input.@reverse.0.type").Str != "compaction_trigger" ||
		gjson.GetBytes(u.body, "stream").Type != gjson.True || !strings.Contains(string(u.body), "remember the user") {
		t.Fatalf("unexpected V2 request: calls=%d beta=%q body=%s", u.calls, u.beta, u.body)
	}
	if r := capture.next(t); r.Failed || r.Detail.TotalTokens != 44 || r.Detail.CachedTokens != 30 {
		t.Fatalf("incorrect usage: %+v", r.Detail)
	}
	auth.Metadata["access_token"] = "rotated-synthetic"
	req, opts = claudeGPTRequest("", "Summary:\n"+marker+"\nContinue from here")
	req.Payload, _ = sjson.SetRawBytes(
		req.Payload, "messages.0.content.-1", []byte(`{"type":"text","text":"question"}`),
	)
	req.Payload, _ = sjson.SetRawBytes(
		req.Payload, "messages.-1", []byte(`{"role":"assistant","content":[`+
			`{"type":"tool_use","id":"call_a","name":"Read","input":{"path":"x"}}]}`),
	)
	req.Payload, _ = sjson.SetRawBytes(
		req.Payload, "messages.-1", []byte(`{"role":"user","content":[`+
			`{"type":"tool_result","tool_use_id":"call_a","content":"evidence"}]}`),
	)
	count, err := exec.CountTokens(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("local count failed after %d calls: %v", u.calls, err)
	}
	if tokens := gjson.GetBytes(count.Payload, "input_tokens").Int(); tokens < 1 || tokens > 150 || u.calls != 1 {
		t.Fatalf("local count=%d calls=%d", tokens, u.calls)
	}
	u.events = claudeGPTEvent(claudeGPTText)
	if _, err = exec.Execute(ctx, auth, req, opts); err != nil {
		t.Fatal(err)
	}
	input := gjson.GetBytes(u.body, "input")
	if u.calls != 2 || strings.Contains(string(u.body), marker) ||
		strings.Contains(string(u.body), "compaction_trigger") ||
		input.Get("1.encrypted_content").Str != "opaque-first" || input.Get("1.id").Str != "cmp_first" ||
		input.Get("2.content.1.text").Str != "question" ||
		!strings.Contains(input.Get("2.content.0.text").Str, "Continue") ||
		input.Get("3.type").Str != "function_call" || input.Get("4.type").Str != "function_call_output" ||
		input.Get("3.call_id").Str != input.Get("4.call_id").Str || !strings.Contains(input.Raw, "evidence") {
		t.Fatalf("misplaced replay or lost tool pair: %s", input.Raw)
	}
	if capture.next(t).Failed {
		t.Fatal("ordinary replay failed")
	}
	replay, _, _, _, err := exec.httpExec.prepareCodexResponsesRoute(ctx, auth, &req, &opts)
	if err != nil {
		t.Fatal(err)
	}
	start := []byte(`data: {"type":"message_start","message":{"usage":{"input_tokens":0}}}` + "\n\n")
	escaped := strings.Replace(string(req.Payload), marker, `\u0063`+marker[1:], 1)
	for _, payload := range [][]byte{req.Payload, []byte(escaped)} {
		handled := false
		chunks := estimateClaudeStreamInputTokens(replay, [][]byte{start}, payload, &handled)
		data, _, _ := sseDataPayload(chunks[0])
		if n := gjson.GetBytes(data, "message.usage.input_tokens").Int(); !handled || n < 1 || n > 150 {
			t.Errorf("stream counted the encrypted record as text: %d", n)
		}
	}
	second := strings.ReplaceAll(claudeGPTItem, "first", "second")
	u.events = `data: {"type":"response.output_item.done","output_index":0,"item":` + second + "}\n\n" +
		claudeGPTEvent("")
	req, opts = claudeGPTRequest("auto", marker)
	opts.Stream = true
	stream, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	var next string
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		for line := range strings.SplitSeq(string(chunk.Payload), "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				kind := gjson.Get(data, "type").Str
				events = append(events, kind)
				if kind == "content_block_delta" {
					next += gjson.Get(data, "delta.text").Str
				}
				if kind == "message_delta" && (gjson.Get(data, "delta.stop_reason").Str != "end_turn" ||
					gjson.Get(data, "usage.input_tokens").Int() != 10 ||
					gjson.Get(data, "usage.cache_read_input_tokens").Int() != 30) {
					t.Fatal("incorrect Claude terminal usage or stop reason")
				}
			}
		}
	}
	next = claudeGPTSavedMarker(t, next)
	if strings.Join(events, ",") !=
		"message_start,content_block_start,content_block_delta,"+
			"content_block_stop,message_delta,message_stop" ||
		next == marker || next == "" || u.calls != 3 ||
		gjson.GetBytes(u.body, "input.0.encrypted_content").Str != "opaque-first" ||
		gjson.GetBytes(u.body, "input.1.type").Str != "compaction_trigger" || capture.next(t).Failed {
		t.Fatalf("second compaction failed: events=%v calls=%d", events, u.calls)
	}
	updated := *cfg
	updated.ClaudeCode.GPTNativeCompaction = false
	exec = exec.WithConfig(&updated)
	u.events = claudeGPTEvent(claudeGPTText)
	for _, branch := range []struct{ marker, want string }{{next, "opaque-second"}, {marker, "opaque-first"}} {
		req, opts = claudeGPTRequest("manual", branch.marker+"\nKeep the experiment results")
		resp, err = exec.Execute(ctx, auth, req, opts)
		if err != nil || gjson.GetBytes(resp.Payload, "content.0.text").Str != "portable" ||
			gjson.GetBytes(u.body, "input.0.encrypted_content").Str != branch.want ||
			strings.Contains(string(u.body), "compaction_trigger") ||
			!strings.Contains(string(u.body), "Keep the experiment") {
			t.Fatalf("manual handoff did not restore the selected branch: %v", err)
		}
	}
}

func TestClaudeGPTCompactionScope(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.GPTNativeCompaction = true
	exec := NewCodexAutoExecutor(cfg)
	auth := codexOAuthTestAuth("")
	auth.ID = t.Name()
	u := &claudeGPTUpstream{events: claudeGPTEvent(claudeGPTItem)}
	ctx := util.WithRoundTripper(t.Context(), u)
	req, opts := claudeGPTRequest("auto", "conversation")
	resp, err := exec.Execute(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	marker := claudeGPTSavedMarker(t, gjson.GetBytes(resp.Payload, "content.0.text").Str)
	if owner, err := exec.ClaudeGPTCompactionOwner(req, opts, marker); err != nil || owner != auth.ID {
		t.Fatalf("compaction owner = %q, want %q, error = %v", owner, auth.ID, err)
	}
	if owner, err := exec.ClaudeGPTCompactionOwner(req, opts, "invalid"); owner != "" ||
		statusErrCode(err) != http.StatusBadRequest {
		t.Fatalf("invalid compaction record returned owner %q, error = %v", owner, err)
	}
	scope, ok := exec.httpExec.claudeGPTScope(req, opts)
	if !ok {
		t.Fatal("missing compaction scope")
	}
	scope.Now = time.Now().Add(31 * 24 * time.Hour)
	if _, err := openClaudeGPTRecord(marker, scope); statusErrCode(err) != http.StatusBadRequest {
		t.Fatalf("expired record: %v", err)
	}
	for _, mutation := range []string{
		"session", "agent", "caller", "account", "credential", "model", "source", "endpoint", "managed", "key",
		"damaged", "duplicate", "removed", "final-model", "final-input", "api-key",
	} {
		t.Run(
			mutation, func(t *testing.T) {
				request, options := claudeGPTRequest("manual", marker)
				selected := auth.Clone()
				local := *cfg
				switch mutation {
				case "session":
					options.Headers.Set("X-Claude-Code-Session-Id", "other-session")
				case "agent":
					options.Headers.Set("X-Claude-Code-Agent-Id", "child")
				case "caller":
					options.Metadata[core.CallerScopeMetadataKey] = "another"
				case "account":
					selected.Metadata["account_id"] = "another"
				case "credential":
					selected.ID = "another"
				case "model":
					request.Model = "gpt-5.5"
				case "source":
					request.Payload, _ = sjson.SetBytes(request.Payload, "model", "gpt-5.5")
				case "endpoint":
					selected.Attributes["base_url"] = "https://example.invalid"
				case "managed":
					local.Home.Enabled = true
				case "key":
					local.RemoteManagement.SecretKey = t.Name()
				case "damaged":
					request, options = claudeGPTRequest("manual", marker[:len(marker)-6]+"XXXXXX")
				case "duplicate":
					request, options = claudeGPTRequest("manual", marker+"\n"+marker)
				case "removed":
					options.OriginalRequest = request.Payload
					request.Payload = req.Payload
				case "final-model", "final-input":
					param := strings.TrimPrefix(mutation, "final-")
					local.Payload.Override = []config.PayloadRule{
						{
							Models: []config.PayloadModelRule{{Name: claudeGPTModel, Protocol: "codex"}},
							Params: map[string]any{param: "gpt-5.5"},
						},
					}
				case "api-key":
					selected = codexAPIKeyTestAuth("")
					selected.ID = auth.ID
				}
				_, err := exec.WithConfig(&local).Execute(ctx, selected, request, options)
				if statusErrCode(err) != http.StatusBadRequest || u.calls != 1 || strings.Contains(
					err.Error(), marker,
				) {
					t.Fatalf("scope mismatch: calls=%d error=%v", u.calls, err)
				}
			},
		)
	}
}

func TestClaudeGPTCompactionHistory(t *testing.T) {
	const start = "Write the summary"
	const end = "\n\nREMINDER: text only"
	const prompt = start + end
	const custom = "保留预算与日期\n\nREMINDER: from the user\n\nAdditional Instructions:\nkeep this too"
	const withHook = start + "\n\nAdditional Instructions:\n" + custom + end
	templates := []string{fmt.Sprintf("%x", sha256.Sum256([]byte(prompt)))}
	user := func(s string) string { return fmt.Sprintf(`,{"role":"user","content":%q}`, s) }
	text := func(s string) string { return fmt.Sprintf(`{"type":"text","text":%q}`, s) }
	blocks := func(parts ...string) string {
		return `,{"role":"user","content":[` + strings.Join(parts, ",") + `]}`
	}
	const result = `{"type":"tool_result","tool_use_id":"a","content":"evidence"}`
	history := fmt.Sprintf(
		`{"system":"rules","messages":[{"role":"user","content":%q},`+
			`{"role":"assistant","content":"saved context"}`, prompt,
	)
	for _, tt := range []struct{ name, tail, want string }{
		{"string", user(prompt), ""},
		{"single-block", blocks(text(prompt)), ""},
		{"tool-result", blocks(result, text(prompt)), blocks(result)},
		{"custom", user(withHook), user(custom)},
		{"custom-after-user", blocks(text("latest"), text(withHook)), blocks(text("latest"), text(custom))},
	} {
		t.Run(
			tt.name, func(t *testing.T) {
				input := history + tt.tail + `]}`
				body := []byte(input)
				got, err := claudeGPTCompactionHistory(body, templates)
				if err != nil || string(got) != history+tt.want+`]}` || string(body) != input {
					t.Fatalf("unexpected history: %s, err=%v", got, err)
				}
			},
		)
	}
	for _, input := range []string{
		`{"messages":[]}`,
		fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, prompt),
		history + user(prompt+"!") + `]}`,
		history + user("user quote: "+prompt) + `]}`,
		history + user(withHook+"!") + `]}`,
		history + user(start+"\n\nAdditional Instructions:\nkeep me") + `]}`,
		history + blocks(text(prompt), result) + `]}`,
		history + fmt.Sprintf(`,{"role":"assistant","content":%q}]}`, prompt),
	} {
		if got, err := claudeGPTCompactionHistory([]byte(input), templates); err != nil || string(got) != input {
			t.Errorf("changed unrelated input %q: %v", input, err)
		}
	}
}

func TestClaudeGPTCompactionRequiresExplicitAuto(t *testing.T) {
	for _, mode := range []string{
		"off", "manual", "reactive", "unknown", "no-hints", "main", "conflict", "no-caller", "no-session", "count",
		"unknown-model", "image-model", "api-key", "custom-endpoint", "home", "responses",
	} {
		t.Run(
			mode, func(t *testing.T) {
				cfg := &config.Config{}
				cfg.ClaudeCode.GPTNativeCompaction = mode != "off"
				req, opts := claudeGPTRequest("auto", "Please summarize this conversation")
				auth := codexOAuthTestAuth("")
				switch mode {
				case "manual", "reactive", "unknown":
					opts.Headers.Set("X-Claude-Code-Compaction", mode)
				case "no-hints":
					opts.Headers.Del("X-Claude-Code-Compaction")
				case "main":
					opts.Headers.Set("X-Claude-Code-Request-Class", mode)
				case "conflict":
					opts.Headers.Add("X-Claude-Code-Compaction", "manual")
				case "no-caller":
					opts.Metadata = nil
				case "no-session":
					opts.Headers.Del("X-Claude-Code-Session-Id")
				case "count":
					opts.CountTokens = true
				case "unknown-model":
					req.Model = "gpt-unknown-synthetic"
				case "image-model":
					req.Model = "gpt-image-2.6-flare"
				case "api-key":
					auth = codexAPIKeyTestAuth("")
				case "custom-endpoint":
					auth.Attributes["base_url"] = "https://example.invalid"
				case "home":
					cfg.Home.Enabled = true
				case "responses":
					opts.SourceFormat = translator.FormatOpenAIResponse
					req.Payload = []byte(`{"input":[{"type":"compaction_trigger"}]}`)
				}
				auth.ID = t.Name()
				original := string(req.Payload)
				ctx, _, _, _, err := newCodexExecutor(cfg).prepareCodexResponsesRoute(t.Context(), auth, &req, &opts)
				if err != nil || codexCompactionFromContext(ctx) != nil || string(req.Payload) != original {
					t.Fatalf("unrelated request intercepted: %v", err)
				}
			},
		)
	}
}

func TestClaudeGPTCompactionRejectsIncompleteOutput(t *testing.T) {
	const done = `data: {"type":"response.output_item.done","output_index":0,"item":` + claudeGPTItem + "}\n\n"
	for name, events := range map[string]string{
		"missing": claudeGPTEvent(claudeGPTText), "no-terminal": done,
		"truncated": done + `data: {"type":"response.completed","response":`,
		"incomplete-done": strings.Replace(done, `"id":`, `"status":"in_progress","id":`, 1) +
			claudeGPTEvent(claudeGPTItem),
		"two": claudeGPTEvent(claudeGPTItem + "," + claudeGPTItem), "repeated-done": done + done + claudeGPTEvent(""),
		"mismatch":        done + claudeGPTEvent(strings.ReplaceAll(claudeGPTItem, "first", "other")),
		"empty":           claudeGPTEvent(`{"type":"compaction","encrypted_content":" "}`),
		"incomplete-item": claudeGPTEvent(`{"type":"compaction","status":"in_progress","encrypted_content":"x"}`),
		"conflicting-id":  done + claudeGPTEvent(strings.Replace(claudeGPTItem, "cmp_first", "cmp_other", 1)),
		"local":           claudeGPTEvent(`{"type":"compaction","encrypted_content":"cpa-ag-compact-v1:local"}`),
		"incomplete":      strings.ReplaceAll(claudeGPTEvent(claudeGPTItem), "completed", "incomplete"),
		"failed":          strings.Replace(claudeGPTEvent(claudeGPTItem), `"completed"`, `"failed"`, 1),
	} {
		t.Run(
			name, func(t *testing.T) {
				capture := newCodexContractUsageCapture(t)
				auth := codexOAuthTestAuth("")
				auth.ID = capture.authID
				cfg := &config.Config{}
				cfg.ClaudeCode.GPTNativeCompaction = true
				u := &claudeGPTUpstream{events: events}
				ctx := util.WithRoundTripper(t.Context(), u)
				req, opts := claudeGPTRequest("auto", "conversation")
				stream, err := NewCodexAutoExecutor(cfg).ExecuteStream(ctx, auth, req, opts)
				var typed core.ExecutionDispositionError
				if stream != nil || !errors.As(err, &typed) ||
					typed.ExecutionDisposition().RetryDirective != core.RetryDirectiveNoRetry ||
					u.calls != 1 || !capture.next(t).Failed {
					t.Fatalf("invalid response accepted or retried: calls=%d err=%v", u.calls, err)
				}
			},
		)
	}
}

func TestClaudeGPTCompactionTransportAndReplayFailure(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.GPTNativeCompaction = true
	auth := codexOAuthTestAuth("")
	auth.ID = t.Name()
	exec := NewCodexAutoExecutor(cfg)
	req, opts := claudeGPTRequest("auto", "conversation")
	ctx := util.WithRoundTripper(
		t.Context(), devinTestRoundTripper(
			func(*http.Request) (*http.Response, error) {
				return nil, io.ErrUnexpectedEOF
			},
		),
	)
	_, err := exec.Execute(ctx, auth, req, opts)
	var typed core.ExecutionDispositionError
	if !errors.As(err, &typed) || typed.ExecutionDisposition().RetryDirective != core.RetryDirectiveNoRetry {
		t.Fatalf("ambiguous transport failure allows retry: %v", err)
	}
	u := &claudeGPTUpstream{events: claudeGPTEvent(claudeGPTItem)}
	ctx = util.WithRoundTripper(t.Context(), u)
	// HTTP 转 WebSocket 的账号沿用同一个 V2 终态检查
	auth.Attributes["http_to_websockets"] = "true"
	response, err := exec.Execute(ctx, auth, req, opts)
	if err != nil || u.calls != 1 {
		t.Fatalf("expected one compact request, calls=%d err=%v", u.calls, err)
	}
	delete(auth.Attributes, "http_to_websockets")
	marker := claudeGPTSavedMarker(t, gjson.GetBytes(response.Payload, "content.0.text").Str)
	req, opts = claudeGPTRequest("manual", marker+"\nSummarize the goal")
	ctx = util.WithRoundTripper(
		t.Context(), devinTestRoundTripper(
			func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusBadRequest, Request: r, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader(`{"error":{"code":"compaction_model_incompatible"}}`)),
				}, nil
			},
		),
	)
	if _, err = exec.Execute(ctx, auth, req, opts); statusErrCode(err) != 400 ||
		!strings.Contains(err.Error(), "/compact") {
		t.Fatalf("expected recovery advice on incompatible history: %v", err)
	}
	ctx = util.WithRoundTripper(t.Context(), u)
	u.events = `data: {"type":"response.failed","response":{"error":{"code":"compaction_model_incompatible"}}}` + "\n\n"
	if _, err = exec.Execute(ctx, auth, req, opts); statusErrCode(err) != 400 ||
		!strings.Contains(err.Error(), "/compact") {
		t.Errorf("expected recovery advice on incompatible SSE history: %v", err)
	}
	u.events = `data: {"type":"error","status":400,"error":{"code":"invalid_encrypted_content"}}` + "\n\n"
	stream, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			err = chunk.Err
		}
	}
	if statusErrCode(err) != 400 || !strings.Contains(err.Error(), "/compact") {
		t.Errorf("expected recovery advice on rejected streaming history: %v", err)
	}
	u.events = claudeGPTEvent(claudeGPTText)
	if _, err = exec.Execute(ctx, auth, req, opts); err != nil ||
		gjson.GetBytes(u.body, "input.0.encrypted_content").Str != "opaque-first" {
		t.Fatalf("failed handoff lost the original state: %v", err)
	}
}

func TestClaudeGPTCompactionCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	u := &claudeGPTUpstream{events: claudeGPTEvent(claudeGPTItem)}
	ctx = util.WithRoundTripper(
		ctx, devinTestRoundTripper(
			func(r *http.Request) (*http.Response, error) {
				cancel()
				return u.RoundTrip(r)
			},
		),
	)
	auth := codexOAuthTestAuth("")
	auth.ID = t.Name()
	cfg := &config.Config{}
	cfg.ClaudeCode.GPTNativeCompaction = true
	req, opts := claudeGPTRequest("auto", "conversation")
	stream, err := NewCodexAutoExecutor(cfg).ExecuteStream(ctx, auth, req, opts)
	if stream != nil || !errors.Is(err, context.Canceled) || u.calls != 1 {
		t.Fatalf("canceled compaction returned a result: calls=%d err=%v", u.calls, err)
	}
}
