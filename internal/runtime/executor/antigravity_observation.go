package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/antigravity"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

// Only documented account-action reasons promote a 403 to a credential-wide result.
func antigravityAccountDenial(body []byte) string {
	if reason, trusted := antigravity.AccountActionReason(body); trusted {
		return reason
	}
	return ""
}

type antigravityDeniedError struct {
	statusErr
	reason string
}

func (e antigravityDeniedError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	d := e.statusErr.ExecutionDisposition()
	switch e.reason {
	case "TOS_VIOLATION":
		d.RetryDirective = cliproxyexecutor.RetryDirectiveNoRetry
	case "VALIDATION_REQUIRED":
	default:
		d.EffectScope = cliproxyexecutor.StateEffectScopeExactModel
	}
	return d
}

func antigravityVisibleErrorBody(status int, body []byte) []byte {
	if status == http.StatusForbidden {
		if incompleteGoogleRPC(body) {
			return []byte(`{"error":{"code":403,"message":"Antigravity returned an incomplete HTTP 403 response"}}`)
		}
		if reason, _ := antigravity.AccountActionReason(body); reason != "" {
			return []byte(
				`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Antigravity account action required: ` +
					reason + `","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` +
					reason + `"}]}}`,
			)
		}
	}
	return body
}

func antigravityReleaseDeniedTransport(auth *cliproxyauth.Auth, status int, body []byte) {
	if status == http.StatusUnauthorized || status == http.StatusTooManyRequests ||
		status == http.StatusForbidden && antigravityAccountDenial(body) != "" {
		CloseAntigravityAuthIdleTransports(auth)
	}
}

func antigravityNativeOrigin(target *url.URL) bool {
	if target == nil || target.Scheme != "https" || target.User != nil || target.Opaque != "" ||
		effectiveHTTPPort(target) != "443" {
		return false
	}
	switch strings.ToLower(target.Hostname()) {
	case "daily-cloudcode-pa.googleapis.com",
		"daily-cloudcode-pa.sandbox.googleapis.com",
		"cloudcode-pa.googleapis.com":
		return true
	default:
		return false
	}
}

func antigravityNativeTOSRequest(req *http.Request) bool {
	if req == nil || !antigravityNativeOrigin(req.URL) || req.Host != "" && !strings.EqualFold(req.Host, req.URL.Host) {
		return false
	}
	switch req.URL.EscapedPath() {
	case antigravityGeneratePath, antigravityStreamPath, antigravityCountTokensPath, antigravityLoadCodeAssistPath,
		antigravityModelsPath, "/v1internal:onboardUser",
		"/v1internal:retrieveUserQuota", "/v1internal:retrieveUserQuotaSummary":
		return true
	default:
		return false
	}
}

// CheckAntigravityTOSForRequest gates the trusted Antigravity route without changing the request.
func CheckAntigravityTOSForRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (uint64, error) {
	if !antigravityNativeTOSRequest(req) {
		return 0, nil
	}
	return auth.CheckAntigravityTOS(ctx)
}

func checkAntigravityTOSForBase(ctx context.Context, auth *cliproxyauth.Auth) error {
	target, err := url.Parse(resolveAntigravityRequestBaseURL(auth))
	if err != nil || !antigravityNativeOrigin(target) || (target.Path != "" && target.Path != "/") {
		return nil
	}
	_, err = auth.CheckAntigravityTOS(ctx)
	return err
}

func isAntigravityTOSResponseTarget(auth *cliproxyauth.Auth, req *http.Request, resp *http.Response) bool {
	if resp.StatusCode != http.StatusForbidden || !cliproxyauth.IsNativeAntigravityOAuth(auth) ||
		!antigravityNativeTOSRequest(req) || !antigravityNativeTOSRequest(resp.Request) || !sameHTTPOrigin(
		req.URL, resp.Request.URL,
	) {
		return false
	}
	token := metaStringValue(auth.Metadata, "access_token")
	return token != "" && req.Header.Get("Authorization") == "Bearer "+token &&
		resp.Request.Header.Get("Authorization") == "Bearer "+token
}

func antigravityTerminalTOSError(
	auth *cliproxyauth.Auth,
	req *http.Request,
	resp *http.Response,
	body []byte,
	generation uint64,
) error {
	if !isAntigravityTOSResponseTarget(auth, req, resp) || antigravityAccountDenial(body) != "TOS_VIOLATION" {
		return nil
	}
	return cliproxyauth.NewAntigravityTOSViolation(buildStatusError(resp.StatusCode, body, resp.Header), generation)
}

const maxAntigravityTOSProbeBytes = 1 << 20

// ObserveAntigravityTOSResponse records a complete denial from a caller with its own HTTP transport.
func ObserveAntigravityTOSResponse(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req *http.Request,
	resp *http.Response,
	body []byte,
	generation uint64,
) ([]byte, bool) {
	if len(body) > maxAntigravityTOSProbeBytes {
		return body, false
	}
	denied := antigravityTerminalTOSError(auth, req, resp, body, generation)
	if denied == nil {
		return body, false
	}
	auth.ReportAntigravityTOSViolation(ctx, denied)
	CloseAntigravityAuthIdleTransports(auth)
	return antigravityVisibleErrorBody(resp.StatusCode, body), true
}

// observeAntigravityDirectDenial keeps the SDK's raw HTTP response contract, including unrelated 403 bodies.
func observeAntigravityDirectDenial(
	auth *cliproxyauth.Auth,
	req *http.Request,
	resp *http.Response,
	generation uint64,
) error {
	if resp.Body == nil || !isAntigravityTOSResponseTarget(auth, req, resp) {
		return nil
	}
	original := resp.Body
	body, readErr := io.ReadAll(io.LimitReader(original, maxAntigravityTOSProbeBytes+1))
	if readErr == nil && len(body) <= maxAntigravityTOSProbeBytes {
		if denied := antigravityTerminalTOSError(auth, req, resp, body, generation); denied != nil {
			_ = original.Close()
			visible := antigravityVisibleErrorBody(resp.StatusCode, body)
			resp.Body = io.NopCloser(bytes.NewReader(visible))
			resp.ContentLength = int64(len(visible))
			resp.Header.Del("Content-Length")
			CloseAntigravityAuthIdleTransports(auth)
			return denied
		}
	}
	var remaining io.Reader = original
	if readErr != nil {
		remaining = antigravityReadError{readErr}
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), remaining), original}
	return nil
}

type antigravityReadError struct{ err error }

func (e antigravityReadError) Read([]byte) (int, error) { return 0, e.err }
