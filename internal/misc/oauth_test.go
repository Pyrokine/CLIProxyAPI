package misc

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestParseOAuthCallback_ValidURL(t *testing.T) {
	cb, err := ParseOAuthCallback("http://localhost/callback?code=abc&state=xyz")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cb == nil {
		t.Fatal("expected non-nil callback")
	}
	if cb.Code != "abc" {
		t.Fatalf("Code = %q, want %q", cb.Code, "abc")
	}
	if cb.State != "xyz" {
		t.Fatalf("State = %q, want %q", cb.State, "xyz")
	}
}

func TestParseOAuthCallback_EmptyInput(t *testing.T) {
	cb, err := ParseOAuthCallback("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cb != nil {
		t.Fatalf("expected nil for empty input, got %+v", cb)
	}
}

func TestParseOAuthCallback_MissingCode(t *testing.T) {
	_, err := ParseOAuthCallback("http://localhost/callback?state=xyz")
	if err == nil {
		t.Fatal("expected error for missing code")
	}
}

func TestParseOAuthCallback_ErrorResponse(t *testing.T) {
	cb, err := ParseOAuthCallback("http://localhost/callback?error=access_denied&error_description=user+denied")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cb == nil {
		t.Fatal("expected non-nil callback")
	}
	if cb.Error != "access_denied" {
		t.Fatalf("Error = %q, want %q", cb.Error, "access_denied")
	}
	if cb.ErrorDescription != "user denied" {
		t.Fatalf("ErrorDescription = %q, want %q", cb.ErrorDescription, "user denied")
	}
}

func TestWaitForOAuthCallbackWhilePromptIsBlocked(t *testing.T) {
	serverErr := errors.New("callback listener stopped")
	for _, tc := range []struct {
		name        string
		wantErr     error
		wantBrowser bool
	}{
		{name: "browser", wantBrowser: true},
		{name: "listener_error", wantErr: serverErr},
		{name: "canceled", wantErr: context.Canceled},
		{name: "timeout", wantErr: ErrOAuthCallbackTimeout},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				synctest.Test(
					t, func(t *testing.T) {
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						results := make(chan *OAuthCallback, 1)
						errChan := make(chan error, 1)
						browser := &OAuthCallback{Code: "from-browser", State: "sample"}
						started, release := make(chan struct{}), make(chan struct{})
						defer close(release)
						done := make(chan struct{})
						var result *OAuthCallback
						var err error
						go func() {
							defer close(done)
							result, err = WaitForOAuthCallback(
								ctx, "Test", func(string) (string, error) {
									close(started)
									<-release
									return "", nil
								}, results, errChan,
							)
						}()
						<-started
						switch {
						case tc.wantErr == nil:
							results <- browser
						case errors.Is(tc.wantErr, serverErr):
							errChan <- serverErr
						case errors.Is(tc.wantErr, context.Canceled):
							cancel()
						case errors.Is(tc.wantErr, ErrOAuthCallbackTimeout):
							time.Sleep(5 * time.Minute)
						}
						synctest.Wait()
						select {
						case <-done:
						default:
							t.Fatal("waiting for terminal input blocked the OAuth result")
						}
						var want *OAuthCallback
						if tc.wantBrowser {
							want = browser
						}
						if result != want || !errors.Is(err, tc.wantErr) {
							t.Fatalf(
								"WaitForOAuthCallback() = (%+v, %v), want (%+v, %v)", result, err, want, tc.wantErr,
							)
						}
					},
				)
			},
		)
	}
}

func TestWaitForOAuthCallbackManualInput(t *testing.T) {
	t.Run(
		"empty input keeps listening", func(t *testing.T) {
			synctest.Test(
				t, func(t *testing.T) {
					results := make(chan *OAuthCallback, 1)
					browser := &OAuthCallback{Code: "from-browser", State: "sample"}
					go func() {
						time.Sleep(30 * time.Second)
						results <- browser
					}()
					prompted := false
					result, err := WaitForOAuthCallback(
						t.Context(), "Test", func(string) (string, error) {
							prompted = true
							return " ", nil
						}, results, nil,
					)
					synctest.Wait()
					if !prompted || result != browser || err != nil {
						t.Fatalf("empty input returned (%+v, %v), prompted = %v", result, err, prompted)
					}
				},
			)
		},
	)
	t.Run(
		"manual error description survives", func(t *testing.T) {
			synctest.Test(
				t, func(t *testing.T) {
					result, err := WaitForOAuthCallback(
						t.Context(), "Test", func(string) (string, error) {
							return "?error=access_denied&error_description=user+denied", nil
						}, nil, nil,
					)
					if err != nil {
						t.Fatal(err)
					}
					if result == nil || result.Error != "access_denied" || result.ErrorDescription != "user denied" {
						t.Fatalf("unexpected manual callback result: %+v", result)
					}
				},
			)
		},
	)
}
