package management

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestManagementPublicTargetsRejectZonedPrivateAddressesBeforeNetwork(t *testing.T) {
	for _, target := range []struct {
		host    string
		private bool
	}{
		{host: "::1%lo", private: true},
		{host: "fd00::1%eth0", private: true},
		{host: "fe80::1%eth0", private: true},
		{host: "::ffff:127.0.0.1%lo", private: true},
		{host: "::ffff:169.254.169.254%eth0", private: true},
		{host: "::ffff:10.1.2.3%eth0", private: true},
		{host: "8.8.4.4"},
	} {
		for _, redirect := range []bool{false, true} {
			t.Run(
				fmt.Sprintf("%s/redirect=%t", target.host, redirect), func(t *testing.T) {
					targetURL := (&url.URL{
						Scheme: "http", Host: net.JoinHostPort(target.host, "80"), Path: "/quota",
					}).String()
					server := httptest.NewServer(
						http.HandlerFunc(
							func(writer http.ResponseWriter, request *http.Request) {
								if request.URL.Path == "/start" {
									writer.Header().Set("Location", targetURL)
									writer.WriteHeader(http.StatusTemporaryRedirect)
									return
								}
								writer.Header().Set("Content-Type", "application/json")
								if _, err := writer.Write([]byte(`{"subscription":{"plan":"Synthetic"}}`)); err != nil {
									t.Errorf("write synthetic response: %v", err)
								}
							},
						),
					)
					t.Cleanup(server.Close)
					var dials atomic.Int32
					dialer := &net.Dialer{}
					transport := &http.Transport{
						DisableKeepAlives: true,
						DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
							dials.Add(1)
							return dialer.DialContext(ctx, network, server.Listener.Addr().String())
						},
					}
					previousTransport := http.DefaultTransport
					http.DefaultTransport = transport
					t.Cleanup(
						func() {
							http.DefaultTransport = previousTransport
							transport.CloseIdleConnections()
						},
					)
					requestURL := targetURL
					wantDials := int32(1)
					if redirect {
						requestURL = "http://8.8.8.8/start"
						wantDials++
					}
					if target.private {
						wantDials--
					}
					for _, operation := range []string{"api-call", "quota/fetch"} {
						t.Run(
							operation, func(t *testing.T) {
								dials.Store(0)
								var recorder *httptest.ResponseRecorder
								wantStatus := http.StatusOK
								switch operation {
								case "api-call":
									handler := newConfigListTestHandler(t, &config.Config{})
									payload, err := json.Marshal(
										map[string]any{
											"method": http.MethodGet, "url": requestURL,
										},
									)
									if err != nil {
										t.Fatal(err)
									}
									recorder = runConfigListRequest(
										handler.APICall, http.MethodPost, "/api-call", string(payload),
									)
									if target.private {
										wantStatus = http.StatusForbidden
										if redirect {
											wantStatus = http.StatusBadGateway
										}
									}
								case "quota/fetch":
									handler, manager, auth := newManagementQuotaHandler(
										t, &managementQuotaHost{provider: "synthetic-provider"},
									)
									t.Cleanup(
										func() {
											if err := handler.Close(); err != nil {
												t.Errorf("Close: %v", err)
											}
										},
									)
									auth.Metadata[pluginapi.QuotaProbeMetadataKey] = map[string]any{"url": requestURL}
									if _, err := manager.Update(
										coreauth.WithSkipPersist(context.Background()), auth,
									); err != nil {
										t.Fatal(err)
									}
									payload, err := json.Marshal(map[string]string{"auth_index": auth.Index})
									if err != nil {
										t.Fatal(err)
									}
									recorder = runConfigListRequest(
										handler.FetchCredentialQuota, http.MethodPost, "/quota/fetch", string(payload),
									)
									if target.private {
										wantStatus = http.StatusBadGateway
										if !strings.Contains(recorder.Body.String(), "quota_probe_failed") {
											t.Errorf("quota probe error = %s", recorder.Body.String())
										}
									}
								}
								if recorder.Code != wantStatus || dials.Load() != wantDials {
									t.Fatalf(
										"status=%d dials=%d body=%s, want status=%d dials=%d", recorder.Code,
										dials.Load(), recorder.Body.String(), wantStatus, wantDials,
									)
								}
							},
						)
					}
				},
			)
		}
	}
}
