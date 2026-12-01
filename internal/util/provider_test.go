package util_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
)

func TestMaskSensitiveRequestQueryDecodesCredentialSelector(t *testing.T) {
	const syntheticValue = "synthetic+client key"
	raw := "%76alue=" + url.QueryEscape(syntheticValue) + "&index=3&code=synthetic-code"
	req := httptest.NewRequest(http.MethodDelete, "/v0/management/api-keys?"+raw, nil)
	redacted := url.QueryEscape("***")
	want := "%76alue=" + redacted + "&index=3&code=" + redacted
	if got := util.MaskSensitiveRequestQuery(req); got != want {
		t.Fatalf("redacted query = %q, want %q", got, want)
	}
	if req.URL.RawQuery != raw || req.URL.Query().Get("value") != syntheticValue {
		t.Fatal("redaction changed the handler input")
	}
}

func TestMaskSensitiveHeaderValuePreservesHeaderContract(t *testing.T) {
	const syntheticValue = "synthetic-private-material"
	masked := util.HideAPIKey(syntheticValue)
	for _, tc := range []struct{ name, value, want string }{
		{"Authorization", "Bearer " + syntheticValue, "Bearer " + masked},
		{"X-Api-Key", syntheticValue, masked},
		{"Cookie", syntheticValue, masked},
		{"Set-Cookie", syntheticValue, masked},
		{"X-Request-Id", "synthetic-request-id", "synthetic-request-id"},
	} {
		if got := util.MaskSensitiveHeaderValue(tc.name, tc.value); got != tc.want {
			t.Errorf("header %s = %q, want %q", tc.name, got, tc.want)
		}
	}
}
