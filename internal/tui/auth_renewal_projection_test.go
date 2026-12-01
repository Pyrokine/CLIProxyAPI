package tui

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestAuthTabConsumesV0RenewalProjection(test *testing.T) {
	client := &Client{
		baseURL: "http://management.example.invalid", http: &http.Client{
			Transport: authRefreshTransport(
				func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != "/v0/management/auth-files" {
						test.Fatal("auth files used a different management protocol")
					}
					return &http.Response{
						StatusCode: http.StatusOK, Body: io.NopCloser(
							strings.NewReader(
								`{"files":[
				{"name":"expired.json","provider":"codex","requires_sign_in":true,"renewal_state":"sign_in_required"},
				{"name":"disabled.json","provider":"claude","disabled":true,"requires_sign_in":true},
				{"name":"old.json","channel":"legacy"}]}`,
							),
						),
					}, nil
				},
			),
		},
	}
	model := newAuthTabModel(client)
	var err error
	model.files, err = client.getAuthFiles()
	if err != nil || len(model.files) != 3 {
		test.Fatalf("read auth files: %v", err)
	}
	view := model.renderContent()
	for _, want := range []string{
		"codex", "claude", "legacy", t("status_sign_in_required"), t("status_disabled"), t("status_active"),
	} {
		if !strings.Contains(view, want) {
			test.Fatalf("auth row omitted %q", want)
		}
	}
	if detail := model.renderDetail(model.files[0]); !strings.Contains(detail, t("auth_renewal")) ||
		!strings.Contains(detail, t("status_sign_in_required")) {
		test.Fatal("expanded auth row omitted renewal action")
	}
	if detail := model.renderDetail(model.files[2]); strings.Contains(detail, t("auth_renewal")) {
		test.Fatal("legacy auth row invented renewal status")
	}
}
