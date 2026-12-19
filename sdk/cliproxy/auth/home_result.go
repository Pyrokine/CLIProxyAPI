package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const homeResultExecutorType = "home-result"

// ReportHomeUnauthorized publishes a result-only zero-token usage record for a Home 401 attempt.
func (m *Manager) ReportHomeUnauthorized(
	ctx context.Context,
	auth *Auth,
	provider, model string,
	upstreamBody ...[]byte,
) {
	failureBody := "upstream unauthorized"
	if len(upstreamBody) > 0 {
		failureBody = string(upstreamBody[0])
	}
	m.reportHomeFailure(
		ctx, auth, provider, model, coreusage.Failure{
			StatusCode: http.StatusUnauthorized, Body: failureBody, CredentialScope: true,
		},
	)
}

func (m *Manager) reportHomeFeedback(ctx context.Context, auth *Auth, provider, model string, err error) {
	if auth == nil || err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if _, captured := attemptRequestScopedRules(ctx); !captured {
		ctx = m.withAttemptRequestScopedRules(ctx, auth)
	}
	failure := UsageFailureForAttempt(ctx, err)
	if failure.StatusCode < 400 || failure.StatusCode > 599 {
		return
	}
	failure.StateOnly = true
	failure.Body = ExtractUpstreamErrorSummary(failure.Body)
	m.reportHomeFailure(ctx, auth, provider, model, failure)
}

func (m *Manager) reportHomeFailure(
	ctx context.Context, auth *Auth, provider, model string, failure coreusage.Failure,
) {
	if m == nil || auth == nil {
		return
	}
	authIndex := strings.TrimSpace(auth.Index)
	if authIndex == "" {
		authIndex = strings.TrimSpace(auth.EnsureIndex())
	}
	accessTokenSHA256 := AccessTokenSHA256(auth)
	if authIndex == "" || accessTokenSHA256 == "" {
		return
	}
	provider = strings.TrimSpace(provider)
	if provider == "" {
		provider = strings.TrimSpace(auth.Provider)
	}
	model = strings.TrimSpace(model)
	alias := strings.TrimSpace(coreusage.RequestedModelAliasFromContext(ctx))
	if alias == "" {
		alias = model
	}
	authType, source := auth.AccountInfo()
	if authType == "" && auth.Attributes != nil {
		authType = strings.TrimSpace(auth.Attributes["auth_kind"])
	}
	record := coreusage.Record{
		Provider:          provider,
		ExecutorType:      homeResultExecutorType,
		Model:             model,
		Alias:             alias,
		AuthID:            auth.ID,
		AuthIndex:         authIndex,
		AccessTokenSHA256: accessTokenSHA256,
		AuthType:          authType,
		Source:            source,
		ReasoningEffort:   coreusage.ReasoningEffortFromContext(ctx),
		ServiceTier:       coreusage.ServiceTierFromContext(ctx),
		Generate:          new(false),
		RequestedAt:       time.Now(),
		Failed:            true,
		Fail:              failure,
	}
	if authType == "api_key" {
		record.Source = authIndex
		record.SourceKind = coreusage.CredentialSourceKindIdentity
	} else if source != "" && strings.EqualFold(authType, "oauth") {
		record.SourceKind = coreusage.CredentialSourceKindIdentity
	}
	if ctx != nil {
		ctx = context.WithoutCancel(ctx)
	}
	if err := coreusage.PublishRecord(ctx, record); err != nil {
		log.WithError(err).Warn("Home credential feedback failed")
	}
}
