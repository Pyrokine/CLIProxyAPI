package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/misc"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
)

func TestAntigravityLoginCanceledBeforeCallback(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	auth, err := (AntigravityAuthenticator{}).Login(ctx, &config.Config{}, &LoginOptions{NoBrowser: true})
	if auth != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Login returned an auth or unexpected error: %v", err)
	}
}

func TestAntigravityCallbackRejectsInvalidAndDuplicateRequests(t *testing.T) {
	callback := antigravityCallback{results: make(chan *misc.OAuthCallback, 1)}
	handler := callback.handler("expected")
	assertStatus := func(method, query string, status int) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, "/oauth-callback?"+query, nil))
		if rec.Code != status {
			t.Fatalf("%s %s returned %d, want %d", method, query, rec.Code, status)
		}
	}
	assertStatus(http.MethodGet, "code=ignored&state=wrong", http.StatusBadRequest)
	assertStatus(http.MethodPost, "code=ignored&state=expected", http.StatusBadRequest)
	assertStatus(http.MethodGet, "state=expected", http.StatusBadRequest)
	assertStatus(http.MethodGet, "code=first&state=expected", http.StatusOK)
	assertStatus(http.MethodGet, "code=duplicate&state=expected", http.StatusConflict)
	select {
	case result := <-callback.results:
		if result.Code != "first" || result.Error != "" {
			t.Fatalf("callback result = %+v", result)
		}
	default:
		t.Fatal("valid callback did not reach the login flow")
	}
	assertStatus(http.MethodGet, "code=late&state=expected", http.StatusConflict)
	if winner := callback.accept(&misc.OAuthCallback{Code: "manual", State: "expected"}); winner.Code != "first" {
		t.Fatalf("late manual input displaced the browser callback: %+v", winner)
	}
}

func TestAntigravityCallbackRejectsBrowserAfterManualInput(t *testing.T) {
	callback := antigravityCallback{results: make(chan *misc.OAuthCallback, 1)}
	manual := &misc.OAuthCallback{Code: "manual", State: "expected"}
	if winner := callback.accept(manual); winner != manual {
		t.Fatal("manual input was not accepted")
	}
	rec := httptest.NewRecorder()
	callback.handler("expected").ServeHTTP(
		rec, httptest.NewRequest(http.MethodGet, "/oauth-callback?code=browser&state=expected", nil),
	)
	if rec.Code != http.StatusConflict || len(callback.results) != 0 {
		t.Fatalf("browser callback returned %d or queued a duplicate result", rec.Code)
	}
}
