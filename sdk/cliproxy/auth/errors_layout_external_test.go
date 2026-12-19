package auth_test

import (
	"net/http"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestPublishedErrorFourFieldLiteral(t *testing.T) {
	// 已发布的 SDK 允许调用方按字段顺序初始化 Error
	err := auth.Error{auth.ErrorCodeTransientTransport, "message", true, http.StatusRequestTimeout}
	if err.Code != "transient_transport" || err.Message != "message" || !err.Retryable ||
		err.HTTPStatus != http.StatusRequestTimeout {
		t.Fatalf("unexpected error fields: %#v", err)
	}
}
