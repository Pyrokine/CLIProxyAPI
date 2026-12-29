package management

import (
	"context"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestQuotaBatchRechecksAfterWaitingForProvider(t *testing.T) {
	var calls atomic.Int32
	scheduler := quota.NewScheduler(
		quota.DefaultConfig(), func(*quota.Entry) ([]byte, error) {
			calls.Add(1)
			return []byte(`{"usage":{"five_hour":{"utilization":25}}}`), nil
		},
	)
	scheduler.Register("one", quota.TypeClaude, "index")
	h := newQuotaRefreshTaskTestHandler(t, scheduler)
	service := h.quotaRefreshService()
	sem := service.providerSemaphore("claude")
	for range cap(sem) {
		sem <- struct{}{}
	}
	task, err := service.createTask(false, []string{"one"})
	if err != nil {
		t.Fatal(err)
	}
	scheduler.SetDisabled("one", quota.TypeClaude, true)
	for range cap(sem) {
		<-sem
	}
	completed := waitQuotaRefreshTask(t, service, task.ID, quotaRefreshTaskStatusInconclusive)
	if completed.Summary.Skipped != 1 || completed.Targets[0].Error != "disabled" || calls.Load() != 0 {
		t.Fatalf("batch: %+v calls=%d", completed, calls.Load())
	}
	task, err = service.createTask(true, []string{"one"})
	if err != nil {
		t.Fatal(err)
	}
	waitQuotaRefreshTask(t, service, task.ID, quotaRefreshTaskStatusSucceeded)
	if calls.Load() != 1 || !scheduler.GetStatus().Credentials["claude::one"].Disabled {
		t.Fatal("explicit verification changed the disabled flag")
	}
}

func TestQuotaQueryStateCommitsWithSnapshotRevision(t *testing.T) {
	store, err := openManagementStateStorePath(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	ctx := t.Context()
	at := time.Now().UTC()
	state := quota.EntryState{
		FileName: "name", Type: quota.TypeClaude, Generation: 4, StateRevision: 3,
		AuthIndex: "a", Status: quota.StatusError,
		QueryIssue: quota.QueryRateLimited,
		History: []quota.Observation{
			{
				At: at, Windows: map[string]quota.WindowReading{"five-hour": {Remaining: 25}},
			},
		},
	}
	if err := store.saveQuotaEntry(ctx, state); err != nil {
		t.Fatal(err)
	}
	old := state
	old.StateRevision--
	old.QueryState = quota.QueryState{}
	if err := store.saveQuotaEntry(ctx, old); err != nil {
		t.Fatal(err)
	}
	entries, err := store.loadQuotaEntries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := entries["claude::name"]
	if got.QueryIssue != quota.QueryRateLimited || len(got.History) != 1 ||
		got.History[0].Windows["five-hour"].Remaining != 25 {
		t.Fatalf("old update replaced history: %+v", got)
	}
	state.Generation++
	state.Tombstone = true
	if err := store.deleteQuotaEntry(ctx, state); err != nil {
		t.Fatal(err)
	}
	entries, err = store.loadQuotaEntries(ctx)
	if err != nil || len(entries["claude::name"].History) != 0 {
		t.Fatalf("history survived removal: %v %+v", err, entries)
	}
	var count int
	const countQuery = `SELECT count(*) FROM state_items WHERE key='quota-query:claude::name'`
	if err := store.db.QueryRowContext(ctx, countQuery).Scan(&count); err != nil || count != 0 {
		t.Fatalf("retained records: %v %d", err, count)
	}
}

func TestQuotaInspectionSeparatesReadDenialFromRuntimeFailure(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	auth, err := manager.Register(
		t.Context(), &coreauth.Auth{
			ID: "test", FileName: "test", Provider: "claude", Status: coreauth.StatusActive,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := quota.NewSchedulerWithContext(
		quota.DefaultConfig(),
		func(context.Context, *quota.Entry) ([]byte, error) {
			return nil, &quota.FetchError{Operation: "claude usage", HTTPStatus: http.StatusForbidden}
		},
	)
	scheduler.Register("test", quota.TypeClaude, auth.Index)
	h := &Handler{authManager: manager, quotaScheduler: scheduler}
	results := h.inspectionService().inspectAccounts(t.Context(), "")
	if len(results) != 1 || results[0].ProbeStatus != accountProbeInconclusive ||
		results[0].Status != accountHealthUnknown || results[0].Advice == "manual_refresh_token" {
		t.Fatalf("probe denial: %+v", results)
	}
	scheduler.RefreshNow(nil)
	entry := scheduler.GetStatus().Credentials["claude::test"]
	result := buildInspectionResult(auth, entry)
	if result.Reason != "quota_access_denied" || result.Status != accountHealthUnknown {
		t.Fatalf("denied: %+v", result)
	}
	auth.Quota.Exceeded = true
	if got := buildInspectionResult(auth, entry); got.Reason != "quota_exceeded" {
		t.Fatalf("runtime restriction hidden: %+v", got)
	}
	auth.StateEffectScope = "exact_model"
	if reason := quotaRuntimeRestriction(auth); reason != "" {
		t.Fatalf("model restriction became account restriction: %s", reason)
	}
}

func TestQuotaInvalidWindowCannotClearRestrictions(t *testing.T) {
	for _, used := range []string{`"NaN"`, `"Inf"`, `-1`, `"unknown"`} {
		data := []byte(`{"rate_limit":{"allowed":true,"primary_window":{"used_percent":` + used + `}}}`)
		if available, known := codexCredentialQuotaAvailability(data); available || known {
			t.Fatalf("invalid usage %s cleared cooldown", used)
		}
	}
}
