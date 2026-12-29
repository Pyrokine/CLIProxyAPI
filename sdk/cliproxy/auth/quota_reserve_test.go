package auth

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func setQuotaReserve(t *testing.T, m *Manager, percent int) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Routing.QuotaReservePercent = percent
	cfg.QuotaExceeded.AntigravityCredits = true
	m.SetConfig(cfg)
}

func requireQuotaReserved(t *testing.T, err error, reset time.Time) {
	t.Helper()
	rejected, ok := errors.AsType[*schedulerRejectionError](err)
	if !ok || rejected.base.Code != "quota_reserved" || rejected.StatusCode() != http.StatusTooManyRequests ||
		!isRequestStopError(err) {
		t.Fatalf("expected quota_reserved without automatic retry, got %v", err)
	}
	var body struct {
		Error struct {
			Code    string    `json:"code"`
			RetryAt time.Time `json:"retry_at"`
		} `json:"error"`
	}
	if json.Unmarshal(rejected.ResponseBody(), &body) != nil || body.Error.Code != "quota_reserved" ||
		!body.Error.RetryAt.Equal(reset) {
		t.Fatalf("unexpected reservation response: %s", rejected.ResponseBody())
	}
	wait := rejected.RetryAfter()
	if reset.IsZero() != (wait == nil) || reset.IsZero() != (SafeResponseHeaders(err).Get("Retry-After") == "") {
		t.Fatalf("retry hint %v for reset %v", wait, reset)
	}
}

func TestQuotaReserveOnlyFreshEffectiveHeadroom(t *testing.T) {
	const provider, model = "codex", "reserve-threshold"
	now := time.Now()
	reset, expired := now.Add(time.Hour), now.Add(-time.Second)
	data := map[string]QuotaSchedulingSnapshot{"pool": {Status: QuotaSchedulingStatusFresh}}
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.RegisterExecutor(&routeTraceTestExecutor{provider: provider})
	calls := 0
	m.SetQuotaSchedulingProvider(
		QuotaSchedulingProviderFunc(
			func(p, target string, indexes []string) map[string]QuotaSchedulingSnapshot {
				calls++
				if p != provider || target != model || !slices.Equal(indexes, []string{"pool"}) {
					t.Fatalf("quota request = %s %s %v", p, target, indexes)
				}
				return data
			},
		),
	)
	registerRouteTraceTestAuths(t, m, provider, model, quotaAwareTestAuth(t.Name(), "pool", provider, 1, 1))
	pick := func() error {
		_, _, err := m.PickNext(t.Context(), provider, model+"(high)", core.Options{}, nil)
		return err
	}
	if err := pick(); err != nil || calls != 0 {
		t.Fatalf("default reserve: %v, snapshots=%d", err, calls)
	}
	setQuotaReserve(t, m, 5)
	used := 95.0
	for _, tc := range []struct {
		name     string
		status   QuotaSchedulingStatus
		headroom float64
		reset    *time.Time
		blocked  bool
	}{
		{"exact", QuotaSchedulingStatusFresh, .05, &reset, true},
		{"from provider utilization", QuotaSchedulingStatusFresh, 1 - used/100, &reset, true},
		{"new observation", QuotaSchedulingStatusFresh, .050001, &reset, false},
		{"no reset", QuotaSchedulingStatusFresh, 0, nil, true},
		{"expired", QuotaSchedulingStatusFresh, 0, &expired, false},
		{"unknown", QuotaSchedulingStatusUnknown, 0, &reset, false},
		{"stale", QuotaSchedulingStatusStale, 0, &reset, false},
		{"negative", QuotaSchedulingStatusFresh, -.1, nil, false},
		{"overflow", QuotaSchedulingStatusFresh, 1.1, nil, false},
		{"nan", QuotaSchedulingStatusFresh, math.NaN(), nil, false},
		{"inf", QuotaSchedulingStatusFresh, math.Inf(-1), nil, false},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				data["pool"] = QuotaSchedulingSnapshot{Status: tc.status, Headroom: tc.headroom, ResetAt: tc.reset}
				err := pick()
				if tc.blocked {
					var want time.Time
					if tc.reset != nil {
						want = *tc.reset
					}
					requireQuotaReserved(t, err, want)
				} else if err != nil {
					t.Fatal(err)
				}
			},
		)
	}
	delete(data, "pool")
	if err := pick(); err != nil {
		t.Fatal(err)
	}
	data["pool"] = QuotaSchedulingSnapshot{Status: QuotaSchedulingStatusFresh}
	setQuotaReserve(t, m, 0)
	if err := pick(); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaReserveSharedPoolPrioritiesAndPinnedTarget(t *testing.T) {
	const model = "reserve-shared-pool"
	for _, selector := range []Selector{
		&RoundRobinSelector{}, &FillFirstSelector{}, &WeightedRoundRobinSelector{}, &QuotaAwareSelector{},
	} {
		t.Run(
			schedulerStrategyName(selectorStrategy(selector)), func(t *testing.T) {
				m := NewManager(nil, selector, nil)
				setQuotaReserve(t, m, 5)
				m.RegisterExecutor(&routeTraceTestExecutor{provider: "codex"})
				m.RegisterExecutor(&routeTraceTestExecutor{provider: "claude"})
				registerRouteTraceTestAuths(
					t, m, "codex", model,
					quotaAwareTestAuth("a", "shared", "codex", 9, 8),
					quotaAwareTestAuth("b", "shared", "codex", 8, 3),
					quotaAwareTestAuth("c", "other", "codex", 2, 1),
				)
				registerRouteTraceTestAuths(t, m, "claude", model, quotaAwareTestAuth("d", "shared", "claude", 3, 1))
				reset := time.Now().Add(time.Hour)
				calls := 0
				m.SetQuotaSchedulingProvider(
					QuotaSchedulingProviderFunc(
						func(p, target string, indexes []string) map[string]QuotaSchedulingSnapshot {
							calls++
							if target != model || len(indexes) > 2 {
								t.Fatalf("unexpected quota lookup %s %v", target, indexes)
							}
							if p == "codex" {
								return map[string]QuotaSchedulingSnapshot{
									"shared": {Status: QuotaSchedulingStatusFresh, Headroom: .04, ResetAt: &reset},
								}
							}
							return nil
						},
					),
				)
				recorder := &routeTraceTestRecorder{}
				got, _, err := m.PickNext(t.Context(), "codex", model, routeTraceTestOptions(recorder.Add), nil)
				if err != nil || got.ID != "c" || calls != 1 {
					t.Fatalf("single: got=%v err=%v lookups=%d", got, err, calls)
				}
				if !slices.ContainsFunc(
					recorder.Events(), func(event core.RouteTraceEvent) bool {
						return event.Action == "candidate.excluded" && event.Reason == "quota_reserved" &&
							event.RetryAfterMS > 0
					},
				) {
					t.Fatal("missing reservation trace")
				}
				providers := []string{"codex", "claude"}
				got, _, p, err := m.pickNextMixed(t.Context(), providers, model, core.Options{}, nil)
				if err != nil || p != "claude" || got.ID != "d" || calls != 3 {
					t.Fatalf("mixed: got=%v err=%v lookups=%d", got, err, calls)
				}
				pin := core.Options{Metadata: map[string]any{core.PinnedAuthMetadataKey: "b"}}
				_, _, _, err = m.pickNextMixed(t.Context(), providers, model, pin, nil)
				requireQuotaReserved(t, err, reset)
				_, _, err = m.PickNext(t.Context(), "codex", model, core.Options{}, map[string]struct{}{"c": {}})
				requireQuotaReserved(t, err, reset)
			},
		)
	}
}

func TestQuotaReserveStopsExecutionAndMatchesPreview(t *testing.T) {
	const provider, model = "antigravity", "claude-reserve-preview"
	reset, later := time.Now().UTC().Add(time.Hour), time.Now().UTC().Add(2*time.Hour)
	data := map[string]QuotaSchedulingSnapshot{
		"one": {Status: QuotaSchedulingStatusFresh, Headroom: .02, ResetAt: &later},
		"two": {Status: QuotaSchedulingStatusFresh, Headroom: .05, ResetAt: &reset},
	}
	executor := &routeTraceTestExecutor{provider: provider}
	signals := staticQuotaSchedulingProvider{byProvider: map[string]map[string]QuotaSchedulingSnapshot{provider: data}}
	m := quotaAwareManagerForTest(
		t,
		provider,
		model,
		signals,
		executor,
		quotaAwareTestAuth(
			"reserve-one",
			"one",
			provider,
			2,
			1,
		),
		quotaAwareTestAuth("reserve-two", "two", provider, 1, 1),
	)
	setQuotaReserve(t, m, 5)
	providers := []string{provider}
	preview := m.PreviewRoute("", model, model, providers, time.Now())
	if preview.Capacity != nil || len(preview.Candidates) != 2 ||
		preview.Candidates[0].Reason != "quota_reserved" || !preview.Candidates[0].RetryAt.Equal(later) ||
		preview.Candidates[1].Reason != "quota_reserved" || !preview.Candidates[1].RetryAt.Equal(reset) ||
		len(m.scheduler.providers[provider].modelShards) != 0 {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	req := core.Request{Model: model}
	recorder := &routeTraceTestRecorder{}
	_, err := m.Execute(t.Context(), providers, req, routeTraceTestOptions(recorder.Add))
	requireQuotaReserved(t, err, reset)
	ev := findRouteTraceEvent(t, recorder.Events(), "route.selection_failed", 1)
	if ev.ResultCode != "quota_reserved" || ev.Reason != "quota_reserved" || ev.RetryAfterMS <= 0 {
		t.Fatalf("missing reservation decision: %+v", ev)
	}
	_, err = m.ExecuteStream(t.Context(), providers, req, core.Options{})
	requireQuotaReserved(t, err, reset)
	_, err = m.ExecuteCount(t.Context(), providers, req, core.Options{})
	requireQuotaReserved(t, err, reset)
	if len(executor.PrepareCalls())+len(executor.ExecuteCalls())+len(executor.StreamCalls()) != 0 ||
		len(quotaInFlightCounts(m)) != 0 || shouldAttemptAntigravityCreditsFallback(m, err) {
		t.Fatal("reserved credentials reached dispatch, credit fallback or in-flight state")
	}
	data["two"] = QuotaSchedulingSnapshot{Status: QuotaSchedulingStatusFresh, Headroom: .6}
	preview = m.PreviewRoute("", model, model, providers, time.Now())
	if preview.Capacity == nil || preview.Candidates[1].Reason != "" {
		t.Fatalf("recovered preview: %+v", preview)
	}
	res, err := m.Execute(t.Context(), providers, req, core.Options{})
	if err != nil {
		t.Fatalf("recover reserved credentials: %v", err)
	}
	if string(res.Payload) != "reserve-two" {
		t.Fatalf("recovery: got %q, want reserve-two", res.Payload)
	}
}

type boundReserveProvider struct {
	staticQuotaSchedulingProvider
	revisions map[string]string
}

func (p boundReserveProvider) ReserveSnapshots(
	provider, model string, indexes []string, _ float64, _ time.Time,
) (map[string]QuotaSchedulingSnapshot, map[string]string) {
	return p.Snapshots(provider, model, indexes), p.revisions
}

func TestQuotaReserveRequiresCurrentBindingBeforePluginSelection(t *testing.T) {
	const provider, model = "codex", "bound-model"
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	setQuotaReserve(t, m, 5)
	m.RegisterExecutor(&routeTraceTestExecutor{provider: provider})
	first := quotaAwareTestAuth("bound-a", "pool", provider, 10, 1)
	if err := BindPersistedAuthDigest(first, [32]byte{}); err != nil {
		t.Fatal(err)
	}
	registerRouteTraceTestAuths(t, m, provider, model, first, quotaAwareTestAuth("bound-b", "other", provider, 1, 1))
	quota := boundReserveProvider{
		byProvider: map[string]map[string]QuotaSchedulingSnapshot{
			provider: {"pool": {Status: QuotaSchedulingStatusFresh, Headroom: .01}},
		},
		revisions: map[string]string{"pool": "previous"},
	}
	m.SetQuotaSchedulingProvider(quota)
	plugin := &priorityPluginScheduler{
		response: pluginapi.SchedulerPickResponse{
			Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinFillFirst,
		},
	}
	m.SetPluginScheduler(plugin)
	for _, want := range []string{"bound-a", "bound-b"} {
		got, _, err := m.PickNext(t.Context(), provider, model, core.Options{}, nil)
		if err != nil || got.ID != want || len(plugin.selected) != 1 ||
			len(plugin.selected[0]) != 1 || plugin.selected[0][0].ID != want {
			t.Fatalf("expected only %s for plugin, got %v, %v", want, plugin.selected, err)
		}
		preview := m.PreviewRoute("", model, model, []string{provider}, time.Now())
		if len(preview.Candidates) != 2 || (preview.Candidates[0].Reason == "quota_reserved") != (want == "bound-b") {
			t.Fatal(preview)
		}
		plugin.selected = nil
		quota.revisions["pool"] = first.quotaPersistedRevision
	}
}

func TestQuotaReserveChecksEachAliasTarget(t *testing.T) {
	const alias = "reserve-alias"
	models := []config.OpenAICompatibilityModel{{Name: "small", Alias: alias}, {Name: "large", Alias: alias}}
	executor := &openAICompatPoolExecutor{id: "pool"}
	m := newOpenAICompatPoolTestManager(t, alias, models, executor)
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{Name: "pool", Models: models}}}
	cfg.Routing.QuotaReservePercent = 5
	m.SetConfig(cfg)
	id := "pool-auth-" + t.Name()
	registry.GetGlobalRegistry().RegisterClient(
		id, "pool", []*registry.ModelInfo{
			{
				ID: alias, AliasTargets: []registry.ModelTarget{
					{Name: "small", ContextLength: 8192},
					{Name: "large", ContextLength: 32000},
				},
			},
		},
	)
	m.RefreshSchedulerEntry(id)
	m.SetQuotaSchedulingProvider(
		QuotaSchedulingProviderFunc(
			func(_, model string, indexes []string) map[string]QuotaSchedulingSnapshot {
				switch model {
				case "small":
					return map[string]QuotaSchedulingSnapshot{
						indexes[0]: {Status: QuotaSchedulingStatusFresh, Headroom: .02},
					}
				case "large":
					return nil
				default:
					t.Fatalf("looked up alias %s instead of its target", model)
					return nil
				}
			},
		),
	)
	preview := m.PreviewRoute("", alias, alias, []string{"pool"}, time.Now())
	if preview.Capacity == nil || preview.Capacity.ContextLength != 32000 ||
		preview.Candidates[0].Reason != "quota_reserved" {
		t.Fatal(preview)
	}
	for range 2 {
		got, err := m.Execute(t.Context(), []string{"pool"}, core.Request{Model: alias}, core.Options{})
		if err != nil {
			t.Fatalf("execute alias: %v", err)
		}
		if string(got.Payload) != "large" {
			t.Fatalf("unexpected target %q, want large", got.Payload)
		}
	}
	if got := executor.ExecuteModels(); !slices.Equal(got, []string{"large", "large"}) {
		t.Fatal(got)
	}
}

func TestQuotaReserveSessionPolicy(t *testing.T) {
	for _, mode := range []string{"any", "quota", "never"} {
		t.Run(
			mode, func(t *testing.T) {
				providers := []string{"codex", "claude"}
				m, _, a, b := rebindTestManager(
					t, mode, providers, func(a *Auth) (core.Response, error) {
						return core.Response{Payload: []byte(a.ID)}, nil
					},
				)
				setQuotaReserve(t, m, 5)
				data := map[string]QuotaSchedulingSnapshot{}
				m.SetQuotaSchedulingProvider(
					staticQuotaSchedulingProvider{
						byProvider: map[string]map[string]QuotaSchedulingSnapshot{"codex": data},
					},
				)
				pick := func() (core.Response, error) {
					return m.Execute(
						t.Context(), providers, core.Request{Model: affinityTestModel}, rebindTestOptions(),
					)
				}
				first, err := pick()
				if err != nil {
					t.Fatalf("initial session: %v", err)
				}
				if string(first.Payload) != a {
					t.Fatalf("initial session: got %q, want %s", first.Payload, a)
				}
				bound, ok := m.GetByID(a)
				if !ok || bound == nil {
					t.Fatalf("session credential %q not found", a)
				}
				data[bound.Index] = QuotaSchedulingSnapshot{Status: QuotaSchedulingStatusFresh, Headroom: .03}
				next, err := pick()
				if mode == "never" {
					requireQuotaReserved(t, err, time.Time{})
					delete(data, bound.Index)
					next, err = pick()
					b = a
				}
				if err != nil {
					t.Fatalf("execute after reserve: %v", err)
				}
				if string(next.Payload) != b {
					t.Fatalf("session after reserve: got %q, want %s", next.Payload, b)
				}
			},
		)
	}
}
