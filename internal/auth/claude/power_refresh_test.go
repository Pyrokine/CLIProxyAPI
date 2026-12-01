package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
)

const interactivePowerState = "Current System Capabilities are: CPU Graphics Audio Network\nCurrent Power State: 4\n"

func TestClaudeBackgroundRefreshWaitsForMacOSReadiness(t *testing.T) {
	probeFailure := errors.New("synthetic pmset failure")
	for _, tt := range []struct {
		name, state string
		probeErr    error
	}{
		{name: "darkwake", state: "Current System Capabilities are: CPU Network\nCurrent Power State: 2\n"},
		{name: "network not ready", state: "Current System Capabilities are: CPU Graphics Audio\n"},
		{name: "unknown output", state: "Graphics Network synthetic-pmset-output"},
		{name: "probe error", probeErr: probeFailure},
	} {
		t.Run(
			tt.name, func(t *testing.T) {
				var grants, requests atomic.Int32
				grant := "synthetic-refresh-" + tt.name
				client := macOSRefreshTestClient(t, grant, &grants, &requests)
				checks := 0
				state, probeErr := tt.state, tt.probeErr
				background := authfile.WithMacOSRefreshReadiness(
					t.Context(), func(ctx context.Context) ([]byte, error) {
						checks++
						if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 2*time.Second {
							t.Error("power probe has no deadline within two seconds")
						}
						return []byte(state), probeErr
					},
				)
				token, err := client.RefreshTokensWithRetry(background, grant, 3)
				if !errors.Is(err, authfile.ErrRefreshDeferred) || errors.Is(err, context.Canceled) ||
					token != nil || checks != 1 || requests.Load() != 0 {
					t.Fatalf(
						"expected one pre-send deferral: err=%v checks=%d requests=%d", err, checks, requests.Load(),
					)
				}
				if probeErr != nil && !errors.Is(err, probeErr) {
					t.Fatalf("probe error was lost: %v", err)
				}
				if strings.Contains(err.Error(), "synthetic-pmset-output") {
					t.Fatal("deferral exposed raw pmset output")
				}
				state, probeErr = interactivePowerState, nil
				token, err = client.RefreshTokensWithRetry(background, grant, 3)
				if err != nil || token == nil || checks != 2 || grants.Load() != 1 || requests.Load() != 2 {
					t.Fatalf(
						"ready refresh err=%v checks=%d grants=%d requests=%d", err, checks, grants.Load(),
						requests.Load(),
					)
				}
				if token.AccessToken != "synthetic-new-access" || token.RefreshToken != "synthetic-new-refresh" {
					t.Fatal("ready refresh did not rotate both credentials")
				}
			},
		)
	}
}

func TestClaudeBackgroundRefreshDefersOnMacOSProbeTimeout(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			const grant = "synthetic-refresh-timeout"
			var grants, requests atomic.Int32
			client := macOSRefreshTestClient(t, grant, &grants, &requests)
			ctx := authfile.WithMacOSRefreshReadiness(
				t.Context(), func(ctx context.Context) ([]byte, error) {
					<-ctx.Done()
					return []byte(interactivePowerState), nil
				},
			)
			started := time.Now()
			_, err := client.RefreshTokensWithRetry(ctx, grant, 3)
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, authfile.ErrRefreshDeferred) ||
				requests.Load() != 0 || time.Since(started) != 2*time.Second {
				t.Fatalf("probe timeout err=%v, requests=%d, elapsed=%v", err, requests.Load(), time.Since(started))
			}
		},
	)
}

func TestClaudeForegroundRefreshDoesNotInheritMacOSDeferral(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			const grant = "synthetic-refresh-shared"
			var grants, requests atomic.Int32
			client := macOSRefreshTestClient(t, grant, &grants, &requests)
			started, release := make(chan struct{}), make(chan struct{})
			background := authfile.WithMacOSRefreshReadiness(
				t.Context(), func(context.Context) ([]byte, error) {
					close(started)
					<-release
					return []byte("Current System Capabilities are: CPU\n"), nil
				},
			)
			backgroundErr, foregroundErr := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := client.RefreshTokensWithRetry(background, grant, 3)
				backgroundErr <- err
			}()
			<-started
			go func() {
				_, err := client.RefreshTokensWithRetry(t.Context(), grant, 3)
				foregroundErr <- err
			}()
			synctest.Wait()
			before := requests.Load()
			close(release)
			if err := <-backgroundErr; !errors.Is(err, authfile.ErrRefreshDeferred) {
				t.Errorf("background refresh error = %v, want deferral", err)
			}
			if err := <-foregroundErr; err != nil || before != 0 || grants.Load() != 1 {
				t.Fatalf(
					"foreground refresh error = %v, requests before deferral=%d, grants=%d", err, before, grants.Load(),
				)
			}
		},
	)
}

func macOSRefreshTestClient(t *testing.T, grant string, grants, requests *atomic.Int32) *Auth {
	t.Helper()
	return &Auth{
		httpClient: &http.Client{
			Transport: roundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					requests.Add(1)
					var body string
					switch req.URL.String() {
					case refreshTokenURL:
						grants.Add(1)
						var sent map[string]any
						if err := json.NewDecoder(
							req.Body,
						).Decode(&sent); err != nil || req.Method != http.MethodPost ||
							sent["grant_type"] != "refresh_token" || sent["refresh_token"] != grant ||
							sent["scope"] != oauthScope {
							return nil, errors.New("unexpected synthetic OAuth grant request")
						}
						body = `{"access_token":"synthetic-new-access","refresh_token":"synthetic-new-refresh",` +
							`"expires_in":28800}`
					case profileURL:
						body = `{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}}`
					default:
						return nil, fmt.Errorf("unexpected synthetic OAuth request path %q", req.URL.Path)
					}
					return &http.Response{
						StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req,
					}, nil
				},
			),
		},
	}
}
