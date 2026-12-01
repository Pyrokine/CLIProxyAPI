package tui

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestManagementConnectionUsesV0AndDistinguishesFailures(test *testing.T) {
	unavailable := t("auth_gate_management_unavailable")
	for _, tt := range []struct {
		name           string
		status         int
		wantDetail     string
		wantExit       bool
		wantConnection bool
	}{
		{name: "v0", status: http.StatusOK, wantConnection: true},
		{name: "unavailable", status: http.StatusNotFound, wantExit: true},
		{name: "invalid password", status: http.StatusUnauthorized, wantDetail: t("auth_gate_bad_password")},
		{name: "denied", status: http.StatusForbidden, wantDetail: t("auth_gate_access_denied")},
		{name: "temporary response", status: http.StatusServiceUnavailable, wantDetail: "HTTP 503"},
		{name: "connection lost", wantDetail: "synthetic connection failure"},
	} {
		test.Run(
			tt.name, func(t *testing.T) {
				client := &Client{
					baseURL: "http://management.example.invalid",
					http: &http.Client{
						Transport: authRefreshTransport(
							func(r *http.Request) (*http.Response, error) {
								if r.Method != http.MethodGet || r.URL.Path != "/v0/management/config" ||
									r.Header.Get("Authorization") != "Bearer fixture-management-key" {
									t.Fatal("unexpected authenticated management config request")
								}
								if tt.status == 0 {
									return nil, fmt.Errorf("synthetic connection failure")
								}
								body := `{"logging-to-file":false}`
								if tt.status != http.StatusOK {
									body = `{"error":"fixture-response-body"}`
								}
								return &http.Response{
									StatusCode: tt.status, Body: io.NopCloser(strings.NewReader(body)),
								}, nil
							},
						),
					},
				}
				app := newApp(client, "", nil)
				app.authConnecting = true
				_, command := app.Update(app.connectWithPassword("fixture-management-key")())
				if app.authenticated != tt.wantConnection || app.authConnecting ||
					(app.exitError != nil) != tt.wantExit {
					t.Fatalf(
						"authenticated=%v connecting=%v exit=%v", app.authenticated, app.authConnecting, app.exitError,
					)
				}
				if tt.wantExit && (command == nil || app.exitError.Error() != unavailable) {
					t.Fatal("unavailable management API did not exit with a clear error")
				}
				if tt.wantDetail != "" && (command != nil || !strings.Contains(app.authError, tt.wantDetail) ||
					strings.Contains(app.authError, "fixture-response-body")) {
					t.Fatalf("retryable connection failure = %q", app.authError)
				}
			},
		)
	}
}
