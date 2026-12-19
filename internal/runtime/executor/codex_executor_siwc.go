package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	codexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type codexSIWCContextKey struct{}

func codexSIWCSelected(ctx context.Context) bool {
	return ctx != nil && ctx.Value(codexSIWCContextKey{}) == true
}

func (e *codexExecutor) siwcBinding(auth *cliproxyauth.Auth) bool {
	return e != nil && e.cfg != nil && !e.cfg.Home.Enabled && codexauth.ValidSIWCClientID(e.cfg.CodexSIWCClientID) &&
		auth != nil && !auth.Disabled && auth.Status != cliproxyauth.StatusDisabled &&
		strings.EqualFold(auth.Provider, "codex") && auth.AuthKind() == cliproxyauth.AuthKindOAuth &&
		auth.AuthSourceKind() == cliproxyauth.AuthSourceFile && codexauth.SIWCEnabled(auth.Metadata)
}

func (e *codexExecutor) codexResponsesRoute(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
) (context.Context, string, string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	model, token, base := codexResolveBase(auth, req.Model)
	headers := opts.Headers
	if headers == nil {
		if c, ok := util.GinContextValue(ctx).(*gin.Context); ok && c != nil && c.Request != nil {
			headers = c.Request.Header
		}
	}
	if !e.siwcBinding(auth) || strings.TrimRight(base, "/") != codexDefaultBaseURL ||
		sourceFormatEqual(opts.SourceFormat, sdktranslator.FormatCodex) || helps.IsNativeCodexRequest(
		req.Payload, opts,
	) ||
		isCodexUserAgent(headers.Get("User-Agent")) || isCodexOpenAIImageRequest(opts) || codexPublicImageRequest(
		req, opts,
	) {
		return ctx, model, token, base, nil
	}
	if hasCodexImageCreationTool(req.Payload) {
		return ctx, model, token, base, nil
	}
	grant := codexauth.SIWCFromMetadata(auth.Metadata)
	outerID, _ := auth.Metadata["id_token"].(string)
	if grant.ClientID != e.cfg.CodexSIWCClientID || !grant.Usable(time.Now()) || codexauth.ValidateSIWCAccount(
		outerID, grant,
	) != nil {
		return ctx, "", "", "", codexSIWCError{
			statusErr{
				code: http.StatusUnauthorized,
				msg:  "SIWC authorization is unavailable; renew or rebind this credential",
			},
		}
	}
	return context.WithValue(ctx, codexSIWCContextKey{}, true), model, grant.AccessToken, codexauth.SIWCResource, nil
}

func (e *codexExecutor) codexResponseHTTPClient(ctx context.Context, auth *cliproxyauth.Auth) *http.Client {
	if !codexSIWCSelected(ctx) {
		return newProtectedUtlsHTTPClient(ctx, e.cfg, auth, 0)
	}
	client := newProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

func (e *codexExecutor) applyResponseHeaders(
	req *http.Request, auth *cliproxyauth.Auth, token string,
	stream bool, body []byte, identity *codexIdentityConfuseState, opts cliproxyexecutor.Options,
) {
	if codexSIWCSelected(req.Context()) {
		applyCodexSIWCHeaders(req.Header, token, stream)
	} else {
		model := gjson.GetBytes(body, "model").String()
		applyCodexHeaders(req, auth, token, stream, e.cfg, opts.Headers)
		applyCodexIdentityConfuseHeaders(req.Header, identity)
		applyCodexRoutingHint(req.Context(), req.Header, auth, model, body, opts.Headers)
		applyModelHeaderOverrides(req.Header, model, e.Identifier())
	}
	if req.Header.Get("Accept-Encoding") == "" {
		req.Header.Set("Accept-Encoding", "gzip, zstd")
	}
}

func applyCodexSIWCHeaders(headers http.Header, token string, stream bool) {
	for key := range headers {
		delete(headers, key)
	}
	headers.Set("Authorization", "Bearer "+token)
	headers.Set("Content-Type", "application/json")
	headers.Set("User-Agent", "CLIProxyAPI")
	if stream {
		headers.Set("Accept", "text/event-stream")
	} else {
		headers.Set("Accept", "application/json")
	}
}

func hasCodexImageCreationTool(body []byte) bool {
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		if tool.Get("type").String() == "image_generation" || isImageGenerationFunctionTool(tool) {
			return true
		}
	}
	return false
}

func prepareCodexSIWCBody(body []byte, model string, opts cliproxyexecutor.Options, effortOwned bool) []byte {
	if !gjson.ValidBytes(body) {
		return body
	}
	source := gjson.GetBytes(body, "input")
	if source.IsArray() {
		var input []string
		lastEffort := ""
		items := source.Array()
		for _, item := range items {
			if item.Get("type").String() == "configuration_update" {
				switch effort := strings.ToLower(strings.TrimSpace(item.Get("reasoning.effort").String())); effort {
				case "none", "minimal", "low", "medium", "high", "xhigh", "max":
					lastEffort = effort
				case "disabled", "ultra":
					info := registry.LookupModelInfo(gjson.GetBytes(body, "model").Str, "codex")
					if info == nil || info.Thinking == nil {
						continue
					}
					modes := info.Thinking.Modes
					if effort == "disabled" && thinking.HasLevel(modes, "persistent") ||
						effort == "ultra" && (thinking.HasLevel(modes, effort) ||
							thinking.HasLevel(info.Thinking.Levels, effort)) {
						lastEffort = effort
					}
				}
				continue
			}
			input = append(input, item.Raw)
		}
		if len(input) < len(items) {
			body, _ = sjson.SetRawBytes(body, "input", []byte("["+strings.Join(input, ",")+"]"))
			if lastEffort != "" && !thinking.ParseSuffix(model).HasSuffix && !effortOwned {
				body, _ = sjson.SetBytes(body, "reasoning.effort", lastEffort)
			}
		}
	}
	if !effortOwned {
		effort := gjson.GetBytes(body, "reasoning.effort").Str
		if effort == "none" || effort == "minimal" {
			modelInfo := registry.LookupModelInfo(gjson.GetBytes(body, "model").Str, "codex")
			if modelInfo != nil && modelInfo.Thinking != nil && len(modelInfo.Thinking.Levels) > 0 &&
				!thinking.HasLevel(
					modelInfo.Thinking.Levels, effort,
				) {
				body, _ = sjson.SetBytes(body, "reasoning.effort", modelInfo.Thinking.Levels[0])
			}
		}
	}
	for _, path := range []string{
		"client_metadata", "prompt_cache_retention", "prompt_cache_options", "max_completion_tokens", "temperature",
	} {
		body, _ = sjson.DeleteBytes(body, path)
	}
	if opts.Alt == "responses/compact" {
		body, _ = sjson.DeleteBytes(body, "store")
	} else {
		body, _ = sjson.SetBytes(body, "store", false)
	}
	return body
}

// SIWC has a different grant and quota, so its failures do not change outer credential state.
type codexSIWCError struct{ cause error }

func (e codexSIWCError) Error() string       { return e.cause.Error() }
func (e codexSIWCError) Unwrap() error       { return e.cause }
func (e codexSIWCError) StatusCode() int     { return statusErrCode(e.cause) }
func (codexSIWCError) IsRequestScoped() bool { return true }
func (e codexSIWCError) ExecutionDisposition() cliproxyexecutor.ExecutionDisposition {
	disposition := statusErr{code: e.StatusCode()}.ExecutionDisposition()
	if classified, ok := errors.AsType[cliproxyexecutor.ExecutionDispositionError](e.cause); ok {
		disposition = classified.ExecutionDisposition()
	}
	disposition.RetryDirective = cliproxyexecutor.RetryDirectiveNoRetry
	disposition.EffectScope = cliproxyexecutor.StateEffectScopeRequest
	return disposition
}

func codexRequestPartitionError(ctx context.Context, err error) error {
	if err != nil && codexSIWCSelected(ctx) && !errors.Is(err, context.Canceled) {
		return codexSIWCError{cause: err}
	}
	return err
}

func codexWebsocketCredentialHash(ctx context.Context, auth *cliproxyauth.Auth) string {
	if auth != nil && codexSIWCSelected(ctx) {
		sum := sha256.Sum256([]byte(codexauth.SIWCFromMetadata(auth.Metadata).AccessToken))
		return "siwc:" + hex.EncodeToString(sum[:])
	}
	return cliproxyauth.AccessTokenSHA256(auth)
}

func (e *codexExecutor) shouldRefreshSIWC(now time.Time, auth *cliproxyauth.Auth) bool {
	if !e.siwcBinding(auth) {
		return false
	}
	grant := codexauth.SIWCFromMetadata(auth.Metadata)
	outerID, _ := auth.Metadata["id_token"].(string)
	return grant.ClientID == e.cfg.CodexSIWCClientID && grant.ShouldRefresh(now) && codexauth.ValidateSIWCAccount(
		outerID, grant,
	) == nil
}

type codexSIWCRenewalError struct{ cause error }

func (e codexSIWCRenewalError) Error() string {
	if codexauth.IsRefreshOutcomeUnknown(e.cause) {
		return "SIWC refresh_outcome_unknown; rebind SIWC to recover"
	}
	if codexauth.IsRefreshPreSendError(e.cause) {
		return "SIWC renewal stopped before send"
	}
	return "SIWC renewal was rejected; rebind SIWC to recover"
}

func (e codexSIWCRenewalError) Unwrap() error { return e.cause }
