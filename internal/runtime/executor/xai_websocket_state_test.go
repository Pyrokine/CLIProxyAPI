package executor

import (
	"bytes"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestXAIWebsocketStateOwnerAndIdleLifecycle(t *testing.T) {
	now := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	store := &xaiWebsocketIDStateStore{now: func() time.Time { return now }}
	if state, release := store.acquire("", xaiWebsocketStateOwner{}); state != nil || len(store.sessions) != 0 {
		release()
		t.Fatal("per-call state entered the persistent store")
	} else {
		release()
	}
	owner := xaiWebsocketStateOwner{
		authID: "synthetic-auth", generation: 1, endpoint: "https://xai.synthetic.invalid", model: "grok-original",
	}
	active, end := store.acquire("session", owner)
	active.mapDownstreamToUpstream("local", "upstream")
	now = now.Add(25 * time.Hour)
	same, release := store.acquire("session", owner)
	if same != active || same.upstreamIDForDownstream("local") != "upstream" {
		t.Fatal("in-flight state was evicted")
	}
	release()
	end()
	now = now.Add(24 * time.Hour)
	fresh, release := store.acquire("session", owner)
	if fresh == active || fresh.upstreamIDForDownstream("local") != "" {
		t.Fatal("idle state remained addressable")
	}
	fresh.mapDownstreamToUpstream("local", "new")
	owner.generation++
	replaced, releaseReplacement := store.acquire("session", owner)
	if replaced == fresh || replaced.upstreamIDForDownstream("local") != "" {
		t.Fatal("replacement credential reused history")
	}
	replaced.mapDownstreamToUpstream("local", "replacement")
	owner.model = "grok-other-model"
	rebound, releaseModel := store.acquire("session", owner)
	if rebound == replaced || rebound.upstreamIDForDownstream("local") != "" {
		t.Fatal("another final model reused history")
	}
	store.deleteAuth(owner.authID)
	release()
	releaseReplacement()
	releaseModel()
	if len(store.sessions) != 0 {
		t.Fatal("releasing a retired state restored it")
	}
}

func TestXAIWebsocketTranscriptSnapshotsFinalInputAndCommit(t *testing.T) {
	state := &xaiWebsocketIDState{}
	if err := state.replaceTranscriptWithItems(
		[]byte(`{"type":"compaction","encrypted_content":"synthetic-capsule"}`),
	); err != nil {
		t.Fatal(err)
	}
	before := state.snapshotTranscriptInput()
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "grok-4", Protocol: "codex"}},
					Params: map[string]any{"store": false, "stream": true, "background": true},
				},
			},
		},
	}
	req := cliproxyexecutor.Request{
		Model: "grok-4", Payload: []byte(`{"type":"response.append","messages":[{"role":"user","content":"fixture"}]}`),
	}
	mapper := newXAIWebsocketRequestIDMapper(state, req.Payload)
	prepared, err := newXAIWebsocketsExecutor(cfg).prepareResponsesWebsocketRequest(
		t.Context(), nil, req,
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}, mapper,
	)
	if err != nil {
		t.Fatal(err)
	}
	body := gjson.ParseBytes(prepared.body)
	if !mapper.prependedTranscript ||
		body.Get("input.#").Int() != 2 || body.Get("input.1.content.0.text").Str != "fixture" ||
		body.Get("type").Str != "response.create" || !body.Get("store").Bool() || body.Get("background").Exists() ||
		body.Get("stream").Exists() {
		t.Fatalf("unexpected finalized frame: %s", body.Raw)
	}
	terminal := []byte(`{"type":"response.completed","response":{"id":"response-1","output":[]}}`)
	commit, err := mapper.prepareTranscriptTurn(prepared.body, terminal, mapper.prependedTranscript)
	if err != nil || commit == nil {
		t.Fatalf("could not stage %v", err)
	}
	mapper.downstreamResponsePayload(terminal)
	if _, found := state.mappedUpstreamIDForDownstream("response-1"); found || !bytes.Equal(
		before, state.snapshotTranscriptInput(),
	) {
		t.Fatal("sending an unacknowledged terminal mutated persistent state")
	}
	clear(prepared.body)
	commit()
	if result := gjson.ParseBytes(state.snapshotTranscriptInput()); len(result.Array()) != 2 ||
		result.Get("1.content.0.text").Str != "fixture" ||
		state.upstreamIDForDownstream("response-1") != "response-1" {
		t.Fatalf("durable history is not a normalized owned snapshot: %s", result.Raw)
	}
}

func TestXAIWebsocketCompressionConfigDoesNotReuseOldSockets(t *testing.T) {
	old := NewXAIAutoExecutor(&config.Config{})
	newConfig := &config.Config{Codex: config.CodexConfig{WebsocketCompression: new(true)}}
	if old.SharesExecutionSessionsWith(NewXAIAutoExecutor(newConfig)) ||
		!old.SharesExecutionSessionsWith(NewXAIAutoExecutor(&config.Config{})) {
		t.Fatal("the connection owner ignored the negotiated compression settings")
	}
}
