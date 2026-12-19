package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestCodexRefreshOutcomeSurvivesNewClientAndJournal(t *testing.T) {
	for _, status := range []int{
		0, http.StatusTooManyRequests, http.StatusTemporaryRedirect, http.StatusBadGateway, http.StatusOK,
	} {
		t.Run(
			fmt.Sprint(status), func(t *testing.T) {
				dir := t.TempDir()
				calls := 0
				transport := roundTripFunc(
					func(req *http.Request) (*http.Response, error) {
						calls++
						if req.GetBody != nil {
							t.Error("the transport can replay the request body")
						}
						_, _ = io.ReadAll(req.Body)
						if status == 0 {
							return nil, errors.New("synthetic secret transport error")
						}
						return &http.Response{
							StatusCode: status, Header: http.Header{"Location": {"https://untrusted.invalid/replay"}},
							Body: io.NopCloser(
								strings.NewReader(`{"error_description":"synthetic opaque response"}`),
							),
							Request: req,
						}, nil
					},
				)
				for range 2 {
					client := NewAuth(nil, &http.Client{Transport: transport})
					ctx := WithRefreshJournal(t.Context(), FileRefreshJournal{Dir: dir})
					_, err := client.RefreshTokensWithRetry(ctx, "synthetic grant", 3)
					if !IsRefreshOutcomeUnknown(err) || strings.Contains(err.Error(), "synthetic") {
						t.Fatalf("refresh error = %v", err)
					}
				}
				if calls != 1 {
					t.Fatalf("the grant was sent %d times, want once", calls)
				}
			},
		)
	}
}

func TestCodexRefreshDoesNotReplayLostResponseAfterProcessRestart(t *testing.T) {
	const dirEnv = "CPA_TEST_CODEX_REFRESH_RESTART_DIR"
	const phaseEnv = "CPA_TEST_CODEX_REFRESH_RESTART_PHASE"
	if dir := os.Getenv(dirEnv); dir != "" {
		firstProcess := os.Getenv(phaseEnv) == "first"
		calls := 0
		client := NewAuth(
			nil, &http.Client{
				Transport: roundTripFunc(
					func(req *http.Request) (*http.Response, error) {
						calls++
						if !firstProcess {
							t.Error("the restarted process dispatched the original grant")
						}
						if err := req.ParseForm(); err != nil ||
							req.Form.Get("refresh_token") != "synthetic-restart-grant" {
							t.Fatalf("unexpected synthetic grant: %v", err)
						}
						body := io.MultiReader(
							strings.NewReader(`{"access_token":`), iotest.ErrReader(io.ErrUnexpectedEOF),
						)
						return &http.Response{
							StatusCode: http.StatusOK, Header: http.Header{}, Request: req, Body: io.NopCloser(body),
						}, nil
					},
				),
			},
		)
		ctx := WithRefreshJournal(t.Context(), FileRefreshJournal{Dir: dir})
		_, err := client.RefreshTokensWithRetry(ctx, "synthetic-restart-grant", 3)
		var unknown *refreshOutcomeUnknownError
		if !errors.As(err, &unknown) || firstProcess && (calls != 1 || !errors.Is(err, io.ErrUnexpectedEOF)) ||
			!firstProcess && (calls != 0 || unknown.Stage != "recorded-outcome") {
			t.Fatalf("refresh process outcome: calls=%d error=%v", calls, err)
		}
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, phase := range []string{"first", "restart"} {
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^"+t.Name()+"$")
		cmd.Env = []string{dirEnv + "=" + dir, phaseEnv + "=" + phase}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s fixture process: %v\n%s", phase, err, output)
		}
	}
}

type failingReceiptJournal struct{ FileRefreshJournal }

func (failingReceiptJournal) RefreshComplete(context.Context, string, []byte) error {
	return io.ErrShortWrite
}

func TestCodexRefreshReceiptFailureKeepsPendingClaim(t *testing.T) {
	journal := FileRefreshJournal{Dir: t.TempDir()}
	calls := 0
	client := NewAuth(
		nil, &http.Client{
			Transport: roundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					calls++
					return &http.Response{
						StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
						Body: io.NopCloser(strings.NewReader(`{"access_token":"fixture-access","expires_in":600}`)),
					}, nil
				},
			),
		},
	)
	ctx := WithRefreshJournal(t.Context(), failingReceiptJournal{journal})
	const grant = "fixture-receipt-write"
	if td, err := client.RefreshTokensWithRetry(
		ctx, grant, 3,
	); td != nil || !IsRefreshOutcomeUnknown(err) || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("receipt write failure: refreshed=%v error=%v", td != nil, err)
	}
	if raw, err := journal.RefreshRead(
		ctx, refreshGrantKey(ClientID, grant),
	); err != nil || string(raw) != pendingRefreshReceipt {
		t.Fatalf("pending claim after write failure: size=%d error=%v", len(raw), err)
	}
	ctx = WithRefreshJournal(t.Context(), journal)
	if td, err := client.RefreshTokensWithRetry(
		ctx, grant, 3,
	); td != nil || !IsRefreshOutcomeUnknown(err) || calls != 1 {
		t.Fatalf("pending receipt retried original grant: refreshed=%v error=%v requests=%d", td != nil, err, calls)
	}
}

func TestCodexRefreshReadsLatestRotationAndRejectsExpiredReceipt(t *testing.T) {
	dir := t.TempDir()
	journal := FileRefreshJournal{Dir: dir}
	ctx := WithRefreshJournal(t.Context(), journal)
	calls := 0
	client := NewAuth(
		nil, &http.Client{
			Transport: roundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					calls++
					if err := req.ParseForm(); err != nil {
						return nil, err
					}
					grant := req.Form.Get("refresh_token")
					return &http.Response{
						StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
						Body: io.NopCloser(
							strings.NewReader(
								fmt.Sprintf(
									`{"access_token":%q,"refresh_token":%q,"expires_in":600}`, "access-"+grant,
									grant+"-next",
								),
							),
						),
					}, nil
				},
			),
		},
	)
	for _, grant := range []string{"first", "first-next", "first"} {
		td, err := client.RefreshTokensWithRetry(ctx, grant, 1)
		if err != nil {
			t.Fatal(err)
		}
		if calls == 2 && td.RefreshToken != "first-next-next" {
			t.Fatalf("late request recovered stale rotation: %q", td.RefreshToken)
		}
	}
	if calls != 2 {
		t.Fatalf("rotation calls = %d, want 2", calls)
	}
	old := refreshGrantKey(ClientID, "old")
	claimed, err := journal.RefreshClaim(ctx, old)
	if err != nil || !claimed {
		t.Fatalf("claim expired-fixture slot = %v, %v", claimed, err)
	}
	if err := journal.RefreshComplete(
		ctx, old, []byte(`{"value":{"access_token":"not-current"},"expires_at":"2000-01-01T00:00:00Z"}`),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := client.RefreshTokensWithRetry(ctx, "old", 2); !IsRefreshOutcomeUnknown(err) || calls != 2 {
		t.Fatalf("expired receipt sent an old grant or was reused: %v, calls=%d", err, calls)
	}
	if err := journal.RefreshRelease(ctx, old); err == nil {
		t.Fatal("completed receipt was released")
	}
}

func TestCodexRefreshHonorsImportedOutcomeForExactGrant(t *testing.T) {
	dir := t.TempDir()
	outer := map[string]any{"stage": "transport", "grant_sha256": refreshGrantKey(ClientID, "first")}
	metadata := map[string]any{"refresh_token": " first ", "codex_refresh_outcomes": map[string]any{"outer": outer}}
	calls := 0
	client := NewAuth(
		nil, &http.Client{
			Transport: roundTripFunc(
				func(r *http.Request) (*http.Response, error) {
					calls++
					return &http.Response{
						StatusCode: http.StatusOK, Request: r, Header: make(http.Header),
						Body: io.NopCloser(strings.NewReader(`{"access_token":"renewed","expires_in":3600}`)),
					}, nil
				},
			),
		},
	)
	refresh := func(ctx context.Context, grant string) error {
		_, err := client.RefreshTokensWithRetry(ctx, grant, 1)
		return err
	}
	ctx := WithFileRefreshJournal(t.Context(), dir, metadata)
	if err := refresh(ctx, " first "); !IsRefreshOutcomeUnknown(err) || calls != 0 {
		t.Fatalf("imported outcome: calls=%d err=%v", calls, err)
	}
	restart := WithFileRefreshJournal(t.Context(), dir, nil)
	if err := refresh(restart, "first"); !IsRefreshOutcomeUnknown(err) || calls != 0 {
		t.Fatalf("restarted journal: calls=%d err=%v", calls, err)
	}
	metadata["refresh_token"] = "replacement"
	if err := refresh(WithFileRefreshJournal(t.Context(), dir, metadata), "replacement"); err != nil || calls != 1 {
		t.Fatalf("stale marker: calls=%d err=%v", calls, err)
	}
	outer["grant_sha256"] = refreshGrantKey(ClientID, "replacement")
	if err := refresh(WithFileRefreshJournal(t.Context(), dir, metadata), "replacement"); err != nil || calls != 1 {
		t.Fatalf("existing receipt: calls=%d err=%v", calls, err)
	}
}

func TestCodexRefreshPreSendFailureReleasesClaim(t *testing.T) {
	journal := FileRefreshJournal{Dir: filepath.Join(t.TempDir(), "new", "credentials")}
	ctx := WithRefreshJournal(t.Context(), journal)
	calls := 0
	client := NewAuth(
		nil, &http.Client{
			Transport: roundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						return nil, &net.DNSError{Err: "synthetic resolution failure", Name: "issuer.invalid"}
					}
					return &http.Response{
						StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
						Body: io.NopCloser(strings.NewReader(`{"access_token":"access","expires_in":600}`)),
					}, nil
				},
			),
		},
	)
	if _, err := client.RefreshTokensWithRetry(ctx, "grant", 1); !IsRefreshPreSendError(err) {
		t.Fatalf("pre-send error = %v", err)
	}
	if _, err := client.RefreshTokensWithRetry(ctx, "grant", 1); err != nil || calls != 2 {
		t.Fatalf("retry after pre-send failure = %v, calls=%d", err, calls)
	}
	path := filepath.Join(journal.Dir, ".codex-refresh", refreshGrantKey(ClientID, "grant"))
	if info, err := os.Stat(path); err != nil || info.ModTime().Before(time.Now().Add(-time.Minute)) {
		t.Fatalf("receipt missing: %v", err)
	}
	if ok, err := (FileRefreshJournal{Dir: journal.Dir}).RefreshClaim(
		ctx, refreshGrantKey(ClientID, "grant"),
	); err != nil || ok {
		t.Fatalf("second claim = %t, %v", ok, err)
	}
}

func TestCodexRefreshJournalFailureNeverSendsGrant(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".codex-refresh"), []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth := NewAuth(
		nil, &http.Client{
			Transport: roundTripFunc(
				func(*http.Request) (*http.Response, error) {
					t.Error("sent an OAuth request without a durable claim")
					return nil, context.Canceled
				},
			),
		},
	)
	ctx := WithRefreshJournal(t.Context(), FileRefreshJournal{Dir: dir})
	if _, err := auth.RefreshTokensWithRetry(ctx, "test-grant", 2); !IsRefreshOutcomeUnknown(err) {
		t.Fatalf("journal failure = %v", err)
	}
}
