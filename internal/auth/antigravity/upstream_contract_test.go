package antigravity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestAntigravityRPCEnvelopeSelection(t *testing.T) {
	for _, tc := range []struct {
		body, want string
	}{
		{
			`[{"error":null},{"error":{}},{"error":{"code":0,"message":""}},` +
				`{"response":{"error":{"code":8,"message":"limit"}}}]`,
			"limit",
		},
		{`{"error":{"code":0},"response":{"error":{"code":7,"message":"denied"}}}`, "denied"},
		{`{"code":16,"status":"UNAUTHENTICATED","message":"expired"}`, "expired"},
		{`[null,{"error":"invalid_grant"}]`, "invalid_grant"},
		{`[{"error":{"code":0,"message":""}},null,{},0]`, ""},
		{`{"response":{"candidates":[]},"error":{}}`, ""},
	} {
		t.Run(
			tc.body, func(t *testing.T) {
				got := RPCError([]byte(tc.body))
				if tc.want == "" {
					if got.Exists() {
						t.Fatalf("placeholder became an error: %s", got.Raw)
					}
					return
				}
				message := got.Get("message").Str
				if !got.IsObject() {
					message = got.Str
				}
				if message != tc.want {
					t.Fatalf("selected %s, want %q", got.Raw, tc.want)
				}
			},
		)
	}
}

func TestAntigravityAccountActionEnvelopePriority(t *testing.T) {
	for _, reason := range []string{
		"TOS_VIOLATION", " tos_violation_contact_support ", "WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT",
	} {
		for _, envelope := range []string{"error", "response", "flat", "array"} {
			for _, typed := range []bool{false, true} {
				t.Run(
					fmt.Sprintf("%s/%s/typed=%t", reason, envelope, typed), func(t *testing.T) {
						detailType := ""
						if typed {
							detailType = `"@type":"type.googleapis.com/google.rpc.ErrorInfo",`
						}
						rpc := `{"code":403,"details":[{"reason":"VALIDATION_REQUIRED"},{` +
							detailType + `"reason":` + fmt.Sprintf("%q", reason) + `}]}`
						body := `{"error":` + rpc + `}`
						switch envelope {
						case "response":
							body = `{"response":` + body + `}`
						case "flat":
							body = rpc
						case "array":
							body = `[{"error":{}},` + body + `]`
						}
						got, trusted := AccountActionReason([]byte(body))
						if got != "TOS_VIOLATION" || trusted != typed {
							t.Fatalf("action=%q trusted=%t", got, trusted)
						}
					},
				)
			}
		}
	}
	body := []byte(`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo",` +
		`"reason":"VALIDATION_REQUIRED"}]}},` +
		`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo",` +
		`"reason":"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT"}]}}]`)
	if reason, trusted := AccountActionReason(body); reason != "TOS_VIOLATION" || !trusted {
		t.Fatalf("earlier validation hid terminal TOS: %q %t", reason, trusted)
	}
}

func TestAntigravityProjectDiscoveryFindsWrappedRPCErrors(t *testing.T) {
	for _, body := range []string{
		`[{"error":{"code":0}},{"response":{"error":{"code":7,"details":[{` +
			`"@type":"type.googleapis.com/google.rpc.ErrorInfo",` +
			`"reason":"TOS_VIOLATION_CONTACT_SUPPORT"}]}}}]`,
		`{"response":{"error":{"status":"PERMISSION_DENIED","details":[{` +
			`"@type":"type.googleapis.com/google.rpc.ErrorInfo",` +
			`"reason":"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT"}]}}}`,
	} {
		t.Run(
			body, func(t *testing.T) {
				calls := 0
				auth := NewAuth(
					nil, &http.Client{
						Transport: roundTripperFunc(
							func(req *http.Request) (*http.Response, error) {
								calls++
								return &http.Response{
									StatusCode: 200, Header: make(http.Header),
									Body: io.NopCloser(strings.NewReader(body)), Request: req,
								}, nil
							},
						),
					},
				)
				_, err := auth.FetchProjectID(context.Background(), "synthetic-token")
				var status *HTTPStatusError
				if !errors.As(
					err, &status,
				) || status.StatusCode() != 403 || status.AccountActionReason() != "TOS_VIOLATION" || calls != 1 {
					t.Fatalf("project discovery result=%v calls=%d", err, calls)
				}
			},
		)
	}
}

func TestAntigravityMetadataScope(t *testing.T) {
	for _, scope := range []string{"", "https://www.googleapis.com/auth/cloud-platform", "scope-a scope-b"} {
		metadata := BuildMetadata(
			&TokenResponse{AccessToken: "synthetic-access", Scope: scope}, "synthetic@example.invalid", "project",
		)
		if value, present := metadata["scope"]; present != (scope != "") || present && value != scope {
			t.Fatalf("scope=%q metadata=%v", scope, value)
		}
	}
}
