package auth

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

type affinityLastSelector struct{}

func (affinityLastSelector) Pick(
	_ context.Context,
	_, _ string,
	_ cliproxyexecutor.Options,
	auths []*Auth,
) (*Auth, error) {
	if len(auths) == 0 {
		return nil, &Error{Code: "auth_not_found", Message: "no auth candidates"}
	}
	return auths[len(auths)-1], nil
}

func TestSessionAffinityCallerScope(t *testing.T) {
	s := NewSessionAffinitySelector(affinityLastSelector{})
	defer s.Stop()
	auths := []*Auth{{ID: "a"}, {ID: "b"}}
	options := func(scope, body string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			OriginalRequest: []byte(body), Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey:          scope,
				cliproxyexecutor.SessionAffinityModelMetadataKey: "model",
			},
		}
	}
	const root = `{"session_id":"shared"}`
	const child = `{"session_id":"child","parent_session_id":"shared"}`
	for _, step := range []struct {
		scope, body, want string
		available         []*Auth
	}{
		{"A", root, "a", auths[:1]}, {"B", root, "b", auths},
		{"B", root, "b", auths}, {"A", root, "a", auths},
		{"A", child, "a", auths}, {"B", child, "b", auths},
		{"", root, "b", auths},
	} {
		opts := options(step.scope, step.body)
		got, err := s.Pick(t.Context(), "gemini", "model", opts, step.available)
		if err != nil || got == nil || got.ID != step.want {
			t.Fatalf("%s %s: got %v, %v; want %s", step.scope, step.body, got, err, step.want)
		}
		s.RecordResult("gemini", "model", opts, got.ID, true)
	}
	s.Remember("gemini", options("B", root), auths[0])
	s.RecordResult("gemini", "model", options("B", root), "a", false)
	for scope, want := range map[string]string{"A": "a", "B": "", "": "b"} {
		got, state := s.lookupAffinity("gemini", "model", "shared", scope)
		if got != want {
			t.Fatalf("%q: %q, %s; want %q", scope, got, state, want)
		}
	}
}

func TestSessionAffinitySubagentInheritanceCanBeDisabled(t *testing.T) {
	t.Parallel()

	auths := []*Auth{{ID: "a"}, {ID: "b"}}
	for _, test := range []struct {
		name    string
		enabled *bool
		want    string
	}{
		{name: "default enabled", want: "a"},
		{name: "explicitly disabled", enabled: new(false), want: "b"},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				t.Parallel()
				selector := NewSessionAffinitySelectorWithConfig(
					SessionAffinityConfig{
						Fallback:         affinityLastSelector{},
						TTL:              time.Hour,
						SubagentAffinity: test.enabled,
					},
				)
				defer selector.Stop()

				rootOptions := cliproxyexecutor.Options{
					OriginalRequest: []byte(`{"session_id":"root"}`),
					Metadata:        map[string]any{},
				}
				selectedRoot, errRoot := selector.Pick(context.Background(), "gemini", "model", rootOptions, auths[:1])
				if errRoot != nil || selectedRoot == nil || selectedRoot.ID != "a" {
					t.Fatalf("root Pick() = %#v, %v, want auth a", selectedRoot, errRoot)
				}
				childOptions := cliproxyexecutor.Options{
					OriginalRequest: []byte(`{"session_id":"child","parent_session_id":"root"}`),
					Metadata:        map[string]any{},
				}
				selected, err := selector.Pick(context.Background(), "gemini", "model", childOptions, auths)
				if err != nil {
					t.Fatalf("Pick() error = %v", err)
				}
				if selected == nil || selected.ID != test.want {
					t.Fatalf("Pick() = %#v, want auth %s", selected, test.want)
				}
				parentKey := "gemini::session:root::model"
				childKey := "gemini::session:child::model"
				if got, ok := selector.cache.Get(parentKey); !ok || got != "a" {
					t.Fatalf("parent binding = %q, %v, want auth a", got, ok)
				}
				if got, ok := selector.cache.Get(childKey); !ok || got != test.want {
					t.Fatalf("child binding = %q, %v, want auth %s", got, ok, test.want)
				}
			},
		)
	}
}

func TestSessionAffinityForkInheritsWhenSubagentsDisabled(t *testing.T) {
	t.Parallel()

	disabled := false
	selector := NewSessionAffinitySelectorWithConfig(
		SessionAffinityConfig{
			Fallback:         affinityLastSelector{},
			TTL:              time.Hour,
			SubagentAffinity: &disabled,
		},
	)
	defer selector.Stop()
	auths := []*Auth{{ID: "a"}, {ID: "b"}}
	selector.Remember(
		"codex", cliproxyexecutor.Options{
			Headers:  http.Header{"Session-Id": {"parent"}},
			Metadata: map[string]any{cliproxyexecutor.SessionAffinityModelMetadataKey: "model"},
		}, auths[0],
	)

	forkOptions := cliproxyexecutor.Options{
		Headers: http.Header{
			"Session-Id": {"parent"},
			"Thread-Id":  {"fork"},
			"X-Codex-Turn-Metadata": {
				`{"session_id":"parent","thread_id":"fork","forked_from_thread_id":"parent"}`,
			},
		},
		Metadata: map[string]any{},
	}
	selected, err := selector.Pick(context.Background(), "codex", "model", forkOptions, auths)
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	if selected == nil || selected.ID != "a" {
		t.Fatalf("fork Pick() = %#v, want parent auth a", selected)
	}
	if !metadataBool(forkOptions.Metadata, cliproxyexecutor.IsForkMetadataKey) {
		t.Fatal("fork metadata was not retained")
	}
}

func TestSessionAffinityLCPExtensionAndBranch(t *testing.T) {
	t.Parallel()

	selector := NewSessionAffinitySelectorWithConfig(
		SessionAffinityConfig{
			Fallback: affinityLastSelector{},
			TTL:      time.Hour,
		},
	)
	defer selector.Stop()
	auths := []*Auth{{ID: "a"}, {ID: "b"}}
	baseMetadata := func() map[string]any {
		return map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-scope"}
	}
	first := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"one"}]}`),
		SourceFormat:    sdktranslator.FormatOpenAI,
		Metadata:        baseMetadata(),
	}
	selected, err := selector.Pick(context.Background(), "openai", "model", first, auths)
	if err != nil || selected == nil || selected.ID != "b" {
		t.Fatalf("first Pick() = %#v, %v, want auth b", selected, err)
	}
	firstSession := sessionMetadataString(first.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey)
	if firstSession == "" {
		t.Fatal("first request did not bind an LCP session")
	}

	grown := cliproxyexecutor.Options{
		OriginalRequest: []byte((`{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"` +
			`one"},{"role":"assistant","content":"answer"},{"role":"user","content":"two"}]}`)),
		SourceFormat: sdktranslator.FormatOpenAI,
		Metadata:     baseMetadata(),
	}
	selected, err = selector.Pick(context.Background(), "openai", "model", grown, auths)
	if err != nil || selected == nil || selected.ID != "b" {
		t.Fatalf("grown Pick() = %#v, %v, want auth b", selected, err)
	}
	if got := sessionMetadataString(
		grown.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey,
	); got != firstSession {
		t.Fatalf("linear session = %q, want %q", got, firstSession)
	}

	branch := cliproxyexecutor.Options{
		OriginalRequest: []byte((`{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"` +
			`one"},{"role":"assistant","content":"different"},{"role":"user","content":"branch"}]}`)),
		SourceFormat: sdktranslator.FormatOpenAI,
		Metadata:     baseMetadata(),
	}
	selected, err = selector.Pick(context.Background(), "openai", "model", branch, auths)
	if err != nil || selected == nil || selected.ID != "b" {
		t.Fatalf("branch Pick() = %#v, %v, want inherited auth b", selected, err)
	}
	branchSession := sessionMetadataString(branch.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey)
	if branchSession == "" || branchSession == firstSession {
		t.Fatalf("branch session = %q, root = %q", branchSession, firstSession)
	}
	if parent := sessionMetadataString(branch.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey); parent == "" {
		t.Fatal("branch parent lineage is empty")
	}
}

func TestSessionAffinityLCPCompactionPropagatesToExecutionContext(t *testing.T) {
	t.Parallel()

	selector := NewSessionAffinitySelectorWithConfig(
		SessionAffinityConfig{
			Fallback: affinityLastSelector{}, TTL: time.Hour,
		},
	)
	defer selector.Stop()
	auths := []*Auth{{ID: "a"}}
	request := func(messages string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"messages":[` + messages + `]}`),
			SourceFormat:    sdktranslator.FormatOpenAI,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "compaction-test"},
		}
	}
	parent := request(
		`{"role":"user","content":"one"},{"role":"user","content":"two"},{"role` +
			`":"user","content":"three"},{"role":"user","content":"four"},{"role":"` +
			`user","content":"five"}`,
	)
	if selected, err := selector.Pick(
		context.Background(), "openai", "model", parent, auths,
	); err != nil || selected == nil {
		t.Fatalf("parent selection = %#v, error = %v", selected, err)
	}
	parentID := sessionMetadataString(parent.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey)
	if parentID == "" {
		t.Fatal("parent session was not bound")
	}

	compacted := request(
		`{"role":"user","content":"summary of one to three"},{"role":"user","content":"four"` +
			`},{"role":"user","content":"five"},{"role":"user","content":"six"}`,
	)
	if selected, err := selector.Pick(
		context.Background(), "openai", "model", compacted, auths,
	); err != nil || selected == nil || selected.ID != "a" {
		t.Fatalf("compaction selection = %#v, error = %v", selected, err)
	}
	if !metadataBool(compacted.Metadata, cliproxyexecutor.IsCompactionMetadataKey) ||
		metadataBool(compacted.Metadata, cliproxyexecutor.IsForkMetadataKey) ||
		sessionMetadataString(compacted.Metadata, cliproxyexecutor.NodeKindMetadataKey) != "compaction" ||
		sessionMetadataString(compacted.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey) != parentID {
		t.Fatalf("compaction metadata = %#v", compacted.Metadata)
	}
	ctx := syncMetadataSessionToContext(context.Background(), compacted.Metadata)
	clientMeta := logging.GetClientRequestMetadata(ctx)
	if clientMeta.SessionID == "" || clientMeta.SessionID == parentID || clientMeta.ParentSessionID != parentID ||
		clientMeta.NodeKind != "compaction" || !clientMeta.IsCompaction || clientMeta.IsFork ||
		util.SessionIDFromContext(ctx) != clientMeta.SessionID {
		t.Fatalf("execution session metadata = %#v", clientMeta)
	}
	cleared := logging.GetClientRequestMetadata(syncMetadataSessionToContext(ctx, nil))
	if cleared.SessionID != "" || cleared.ParentSessionID != "" || cleared.NodeKind != "" || cleared.IsCompaction ||
		cleared.IsFork {
		t.Fatalf("stale compaction metadata persisted: %#v", cleared)
	}
}

func TestSessionAffinityRecordResultDoesNotDeleteReboundExplicitSession(t *testing.T) {
	t.Parallel()

	selector := NewSessionAffinitySelectorWithConfig(
		SessionAffinityConfig{
			Fallback: affinityLastSelector{},
			TTL:      time.Hour,
		},
	)
	defer selector.Stop()
	options := cliproxyexecutor.Options{
		Headers: http.Header{"X-Session-ID": {"session"}},
		Metadata: map[string]any{
			cliproxyexecutor.SessionAffinityModelMetadataKey:    "model",
			cliproxyexecutor.SessionAffinityProviderMetadataKey: "gemini",
		},
	}
	selector.Remember("gemini", options, &Auth{ID: "old"})
	selector.Remember("gemini", options, &Auth{ID: "new"})
	selector.RecordResult("gemini", "model", options, "old", false)

	key := "gemini::header:session::model"
	if got, ok := selector.cache.Get(key); !ok || got != "new" {
		t.Fatalf("rebound binding = %q, %v, want new", got, ok)
	}
}

func TestSessionAffinityConcurrentStop(t *testing.T) {
	t.Parallel()

	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	var done sync.WaitGroup
	for range 32 {
		done.Go(
			func() {
				selector.Stop()
			},
		)
	}
	done.Wait()
}

func TestSessionContextSynchronizationPreservesExplicitCallerOverrides(t *testing.T) {
	for _, value := range []string{"", "caller-session"} {
		ctx := util.WithSessionID(context.Background(), value)
		ctx = syncMetadataSessionToContext(
			ctx, map[string]any{
				cliproxyexecutor.CanonicalSessionIDMetadataKey:   "lcp:v1:current",
				cliproxyexecutor.LCPAffinitySessionIDMetadataKey: "lcp:v1:current",
			},
		)
		if got := util.SessionIDFromContext(ctx); got != value {
			t.Fatalf("caller override=%q, want %q", got, value)
		}
		if got := logging.GetClientRequestMetadata(ctx).SessionID; got != "lcp:v1:current" {
			t.Fatalf("canonical report=%q, want current LCP session", got)
		}
	}
}
