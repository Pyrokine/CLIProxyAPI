package codex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
)

func TestCodexMacOSDeferralPreservesBothRefreshGrants(t *testing.T) {
	const grant = "synthetic-refresh-grant"
	const awake = "Current System Capabilities are: CPU Graphics Network\n"
	for _, partition := range []string{"outer", "siwc"} {
		t.Run(
			partition, func(t *testing.T) {
				journal := FileRefreshJournal{Dir: t.TempDir()}
				ctx := WithRefreshJournal(t.Context(), journal)
				calls := 0
				client := NewAuth(
					nil, &http.Client{
						Transport: roundTripFunc(
							func(req *http.Request) (*http.Response, error) {
								calls++
								return &http.Response{
									StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
									Body: io.NopCloser(
										strings.NewReader(`{"access_token":"fixture-access","expires_in":600}`),
									),
								}, nil
							},
						),
					},
				)
				clientID := ClientID
				refresh := func(ctx context.Context) (bool, error) {
					td, err := client.RefreshTokensWithRetry(ctx, grant, 3)
					return td != nil, err
				}
				if partition == "siwc" {
					clientID = "oaiapp_fixture"
					prior := SIWCTokenData{
						ClientID: clientID, RefreshToken: grant, Scope: siwcDirectScope, Resource: SIWCResource,
					}
					refresh = func(ctx context.Context) (bool, error) {
						td, err := client.RefreshSIWCTokensWithRetry(ctx, prior, 3)
						return td != nil, err
					}
				}
				probeErr := errors.New("fixture power probe unavailable")
				for _, tc := range []struct {
					state string
					err   error
				}{
					{state: "Current System Capabilities are: CPU Network"},
					{state: "unrecognized power state"},
					{err: probeErr},
				} {
					checks := 0
					deferred := auth.WithMacOSRefreshReadiness(
						ctx, func(context.Context) ([]byte, error) {
							checks++
							return []byte(tc.state), tc.err
						},
					)
					ok, err := refresh(deferred)
					if ok || !errors.Is(err, auth.ErrRefreshDeferred) || !IsRefreshPreSendError(err) ||
						tc.err != nil && !errors.Is(err, tc.err) || checks != 1 || calls != 0 {
						t.Fatalf("not ready: refreshed=%v error=%v checks=%d requests=%d", ok, err, checks, calls)
					}
					if raw, err := journal.RefreshRead(
						ctx, refreshGrantKey(clientID, grant),
					); err != nil || raw != nil {
						t.Fatalf("deferred grant retained a claim: size=%d error=%v", len(raw), err)
					}
				}

				cancelled, cancel := context.WithCancel(ctx)
				deferred := auth.WithMacOSRefreshReadiness(
					cancelled, func(context.Context) ([]byte, error) {
						cancel()
						return []byte(awake), nil
					},
				)
				if ok, err := refresh(deferred); ok || !errors.Is(err, context.Canceled) || errors.Is(
					err, auth.ErrRefreshDeferred,
				) || calls != 0 {
					t.Fatalf("canceled probe: refreshed=%v error=%v requests=%d", ok, err, calls)
				}

				ready := auth.WithMacOSRefreshReadiness(
					ctx, func(context.Context) ([]byte, error) { return []byte(awake), nil },
				)
				if ok, err := refresh(ready); !ok || err != nil || calls != 1 {
					t.Fatalf("ready: refreshed=%v error=%v requests=%d", ok, err, calls)
				}
				if ok, err := refresh(
					auth.WithMacOSRefreshReadiness(
						ctx, func(context.Context) ([]byte, error) {
							t.Error("a durable receipt should be used without probing")
							return nil, probeErr
						},
					),
				); !ok || err != nil || calls != 1 {
					t.Fatalf("receipt recovery: refreshed=%v error=%v requests=%d", ok, err, calls)
				}
			},
		)
	}
}
