package handlers

import (
	"context"
	"net/http"
	"testing"

	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
)

func TestNativeClaudeThreadKeepsPreInterceptorInput(t *testing.T) {
	const ordinary = `{"messages":[]}`
	const original = `{"messages":[],"thread":{"type":"continue","previous_message_id":"msg_first"}}`
	const changed = `{"messages":[],"thread":{"type":"continue","previous_message_id":"msg_other"}}`
	for _, tc := range []struct {
		name, original, replacement string
		status                      int
	}{
		{"ordinary rewrite", ordinary, `{"messages":[{}]}`, 0},
		{"create invented before selection", ordinary, changed, http.StatusBadRequest},
		{"prior owner cannot be replaced", original, changed, 0},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
				handler.SetPluginHost(
					&lifecycleTestHost{
						interceptRequestBeforeAuth: func(
							context.Context,
							pluginapi.RequestInterceptRequest,
						) pluginapi.RequestInterceptResponse {
							return pluginapi.RequestInterceptResponse{Body: []byte(tc.replacement)}
						},
					},
				)
				req := coreexecutor.Request{Payload: []byte(tc.original)}
				opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: req.Payload}
				gotReq, gotOpts, err := handler.applyRequestInterceptorsBeforeAuth(
					t.Context(), "claude", "fixture", req, opts, nil, "",
				)
				if tc.status != 0 {
					if err == nil || err.StatusCode != tc.status {
						t.Fatalf("error=%v, want status %d", err, tc.status)
					}
					return
				}
				wantOriginal := tc.replacement
				if tc.original == original {
					wantOriginal = tc.original
				}
				if err != nil || string(gotReq.Payload) != tc.replacement ||
					string(gotOpts.OriginalRequest) != wantOriginal {
					t.Fatalf("request=%s original=%s error=%v", gotReq.Payload, gotOpts.OriginalRequest, err)
				}
			},
		)
	}
}
