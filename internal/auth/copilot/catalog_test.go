package copilot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeJSON(req *http.Request, code int, data string) *http.Response {
	return &http.Response{
		StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(data)), Request: req,
	}
}

func TestCopilotDirectorySeparatesOriginsAndRejectsRedirect(t *testing.T) {
	const allowed = "https://api.business.githubcopilot.com"
	for _, endpoint := range []string{
		"http://api.githubcopilot.com", "https://api.githubcopilot.com.attacker.invalid",
		"https://api.githubcopilot.com:443",
		"https://user@api.githubcopilot.com", "https://api.githubcopilot.com/?", "https://api.githubcopilot.com#",
		"https://api.githubcopilot.com/%2f", "https://api.github.com",
	} {
		if TrustedAPI(endpoint) {
			t.Errorf("unexpected trusted origin %q", endpoint)
		}
	}
	calls := 0
	client := &http.Client{
		Transport: fakeTransport(
			func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.String() != allowed+"/models" ||
					req.Header.Get("Authorization") != "Bearer inference-fixture" ||
					req.Header.Get("User-Agent") != "CLIProxyAPI" {
					t.Fatalf("directory used the wrong destination, credential, or identity")
				}
				resp := fakeJSON(req, http.StatusFound, "")
				resp.Header.Set("Location", "https://api.enterprise.githubcopilot.com/models")
				return resp, nil
			},
		),
	}
	_, err := FetchCatalog(t.Context(), client, allowed, "inference-fixture")
	var status HTTPError
	if !errors.As(err, &status) || status.Code != http.StatusFound || calls != 1 {
		t.Fatalf("redirect was not stopped: calls=%d err=%v", calls, err)
	}
}

func TestCopilotDirectoryDistinguishesEmptyAndInvalid(t *testing.T) {
	for _, tc := range []struct {
		wire string
		ok   bool
	}{
		{`{"data":[],"extra":{"unmodeled":true}}`, true}, {`{"data":null}`, false}, {
			`{}`,
			false,
		}, {`{"data":{}}`, false},
	} {
		client := &http.Client{
			Transport: fakeTransport(
				func(req *http.Request) (*http.Response, error) {
					return fakeJSON(req, http.StatusOK, tc.wire), nil
				},
			),
		}
		const base = "https://api.githubcopilot.com"
		raw, err := FetchModels(t.Context(), client, base, "inference-fixture")
		if (err == nil) != tc.ok || tc.ok && string(raw) != tc.wire || !tc.ok && len(raw) != 0 {
			t.Errorf("raw catalog %s: data=%s error=%v", tc.wire, raw, err)
		}
		data, err := FetchCatalog(t.Context(), client, base, "inference-fixture")
		if (err == nil) != tc.ok || tc.ok && (data == nil || len(data) != 0) {
			t.Errorf("catalog %s: data=%v error=%v", tc.wire, data, err)
		}
	}
}

func TestCopilotDirectoryPreservesBodyReadCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &http.Client{
		Transport: fakeTransport(
			func(req *http.Request) (*http.Response, error) {
				resp := fakeJSON(req, http.StatusOK, "")
				resp.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
				cancel()
				return resp, nil
			},
		),
	}
	raw, err := FetchModels(ctx, client, "https://api.githubcopilot.com", "inference-fixture")
	if !errors.Is(err, context.Canceled) || len(raw) != 0 {
		t.Fatalf("canceled directory read returned %s, %v", raw, err)
	}
}

func TestCopilotExchangeRequiresSeparateInferenceCredential(t *testing.T) {
	const grant = "fixture-github-grant"
	for _, issued := range []string{grant, "fixture-inference-credential"} {
		client := &http.Client{
			Transport: fakeTransport(
				func(req *http.Request) (*http.Response, error) {
					authorization := req.Header.Get("Authorization")
					if req.URL.String() != inferenceCredentialURL || authorization != "Bearer "+grant {
						t.Fatal("exchange used the wrong endpoint or credential")
					}
					return fakeJSON(
						req, http.StatusOK, fmt.Sprintf(
							`{"token":%q,"expires_at":%d,`+
								`"endpoints":{"api":"https://api.githubcopilot.com"}}`, issued,
							time.Now().Add(time.Hour).Unix(),
						),
					), nil
				},
			),
		}
		credential, err := Exchange(t.Context(), client, grant)
		if issued == grant {
			if err == nil || credential != (InferenceCredential{}) {
				t.Fatal("exchange accepted the original GitHub grant for inference")
			}
		} else if err != nil || credential.AccessToken != issued {
			t.Fatalf("exchange rejected the fresh inference credential: %v", err)
		}
	}
}

type closeErrorBody struct {
	io.Reader
	closes int
}

func (b *closeErrorBody) Close() error {
	b.closes++
	return io.ErrClosedPipe
}

func TestCopilotQuotaBodyClosePreservesResult(t *testing.T) {
	const data = `{"fixture":true}`
	for _, status := range []int{http.StatusOK, http.StatusBadGateway} {
		body := &closeErrorBody{Reader: strings.NewReader(data)}
		client := &http.Client{
			Transport: fakeTransport(
				func(req *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: status, Body: body, Request: req}, nil
				},
			),
		}
		result, err := FetchAccountQuota(t.Context(), client, "synthetic-grant")
		if body.closes != 1 {
			t.Errorf("HTTP %d: body closed %d times", status, body.closes)
		}
		if status != http.StatusOK {
			if upstream, ok := errors.AsType[HTTPError](err); !ok || upstream.Code != status {
				t.Errorf("close failure replaced upstream HTTP %d: %v", status, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if string(result) != data {
			t.Errorf("close failure changed quota response: %s", result)
		}
	}
}

func TestCopilotDevicePollingCancellationAndDenial(t *testing.T) {
	for _, code := range []string{"cancel", "access_denied"} {
		t.Run(
			code, func(t *testing.T) {
				calls := 0
				client := &http.Client{
					Transport: fakeTransport(
						func(req *http.Request) (*http.Response, error) {
							calls++
							if req.URL.String() != deviceTokenURL || req.Header.Get("Authorization") != "" {
								t.Fatal("device poll unexpectedly included credential headers")
							}
							return fakeJSON(
								req, http.StatusOK, `{"error":"access_denied","access_token":"unexpected"}`,
							), nil
						},
					),
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if code == "cancel" {
					cancel()
				}
				delay := time.Millisecond
				if code == "cancel" {
					delay = time.Second
				}
				token, err := PollDeviceFlow(
					ctx, client, DeviceCode{
						value: "device-fixture", clientID: "registered-app-fixture", interval: delay,
						deadline: time.Now().Add(time.Minute),
					},
				)
				if token != "" || err == nil || code == "cancel" && (calls != 0 || !errors.Is(err, context.Canceled)) ||
					code == "access_denied" && calls != 1 {
					t.Fatalf("unsafe device outcome: calls=%d error=%v", calls, err)
				}
			},
		)
	}
}
