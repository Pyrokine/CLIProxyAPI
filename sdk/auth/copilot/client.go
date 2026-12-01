// Package copilot exposes read-only model discovery for an authorized Copilot credential.
package copilot

import (
	"context"
	"encoding/json"
	"net/http"

	internalcopilot "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
)

const Provider = internalcopilot.Provider

type HTTPError = internalcopilot.HTTPError

func TrustedAPI(base string) bool { return internalcopilot.TrustedAPI(base) }

func FetchModels(ctx context.Context, client *http.Client, base, accessToken string) (json.RawMessage, error) {
	return internalcopilot.FetchModels(ctx, client, base, accessToken)
}
