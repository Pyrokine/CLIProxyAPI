package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

const claudeMessageThreadsBeta = "message-threads-2026-08-12"

func (e *ClaudeExecutor) claudeThreadForRequest(
	ctx context.Context, auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseURL string, compat bool,
) (*cliproxyauth.ClaudeThreadTurn, error) {
	turn, err := cliproxyauth.ClaudeThreadExecution(ctx, auth, opts)
	if err != nil {
		return nil, err
	}
	spec, err := cliproxysession.ParseClaudeThreadRequest(req, opts)
	if err != nil {
		return nil, err
	}
	if turn == nil && spec.Type == "" {
		return nil, nil
	}
	if turn == nil && spec.PreviousID != "" {
		return nil, cliproxysession.ClaudeThreadNotFound()
	}
	if turn != nil && turn.Request.PreviousID != "" && !isAnthropicUpstreamBase(baseURL) {
		return nil, cliproxysession.ClaudeThreadNotFound()
	}
	if turn == nil || spec != turn.Request || e.upstreamRequestLogProvider() != "claude" || compat ||
		!isAnthropicUpstreamBase(baseURL) {
		return nil, cliproxysession.ClaudeThreadRequestError(
			http.StatusBadRequest,
			"Claude thread requires an authenticated native request to the first-party Messages endpoint",
		)
	}
	return turn, nil
}

type claudeThreadResponse struct {
	turn    *cliproxyauth.ClaudeThreadTurn
	auth    *cliproxyauth.Auth
	profile cliproxysession.ClaudeThreadProfile
	aliases map[string]string
}

func bindClaudeThreadWire(
	request *http.Request, auth *cliproxyauth.Auth, turn *cliproxyauth.ClaudeThreadTurn,
	apiKey string, body []byte, incoming http.Header, bodyBetas []string, payloadBetasConfigured, cloaked bool,
	confirmedClaudeCode bool, fingerprint claudeFingerprintPolicy, aliases map[string]string,
) (*claudeThreadResponse, error) {
	if turn == nil {
		if helps.IsAnthropicUpstreamURL(request.URL) && gjson.GetBytes(body, "thread").Exists() {
			return nil, cliproxysession.ClaudeThreadRequestError(
				http.StatusBadRequest,
				"Claude thread must be present in the original native Messages request",
			)
		}
		return nil, nil
	}
	spec, err := cliproxysession.ParseClaudeThreadPayload(body)
	if err != nil {
		return nil, err
	}
	if spec != turn.Request {
		return nil, cliproxysession.ClaudeThreadRequestError(
			http.StatusBadRequest,
			"Claude thread changed during request preparation",
		)
	}
	if !helps.IsAnthropicUpstreamURL(request.URL) || request.Host != request.URL.Host ||
		request.URL.EscapedPath() != "/v1/messages" ||
		request.URL.RawQuery != "beta=true" || request.URL.Fragment != "" {
		return nil, cliproxysession.ClaudeThreadRequestError(
			http.StatusBadRequest,
			"Claude thread requires the first-party Messages endpoint",
		)
	}
	name, value, alternative := "X-Api-Key", strings.TrimSpace(apiKey), "Authorization"
	if claudeCredentialUsesOAuth(auth, apiKey) {
		name, value, alternative = alternative, "Bearer "+value, name
	}
	credential := helps.HeaderValuesCaseInsensitive(request.Header, name)
	if strings.TrimSpace(apiKey) == "" || len(credential) != 1 || credential[0] != value ||
		len(helps.HeaderValuesCaseInsensitive(request.Header, alternative)) != 0 ||
		len(helps.HeaderValuesCaseInsensitive(request.Header, "X-Goog-Api-Key")) != 0 {
		return nil, cliproxysession.ClaudeThreadNotFound()
	}
	candidate := strings.Join(helps.HeaderValuesCaseInsensitive(request.Header, "Anthropic-Beta"), ",")
	actual := claudeRequestedBetas(candidate, nil)
	if !actual[claudeMessageThreadsBeta] {
		if candidate != "" {
			candidate += ","
		}
		candidate += claudeMessageThreadsBeta
		actual[claudeMessageThreadsBeta] = true
	}
	var configuredBetas []string
	if payloadBetasConfigured {
		configuredBetas = slices.Sorted(maps.Keys(claudeRequestedBetas("", bodyBetas)))
	}
	profile := cliproxysession.ClaudeThreadProfile{
		Credential: claudeThreadDigest(name + "\x00" + credential[0]),
		Target:     request.URL.String(),
		Model:      gjson.GetBytes(body, "model").Str,
		Policy: claudeThreadDigest(
			fmt.Sprintf(
				"%t/%t/%t/%t/%t/%q/%q", cloaked, confirmedClaudeCode,
				fingerprint.ProfileClaudeCodeCLI, fingerprint.UseOAuthBetas, payloadBetasConfigured, configuredBetas,
				strings.Join(helps.HeaderValuesCaseInsensitive(request.Header, "Anthropic-Version"), ","),
			),
		),
		Betas: candidate,
	}
	if profile.Model == "" || len(candidate) > 8192 {
		return nil, cliproxysession.ClaudeThreadRequestError(
			http.StatusBadRequest,
			"Claude thread requires a valid model and bounded beta header",
		)
	}
	if spec.PreviousID != "" {
		prior := turn.Previous
		if prior.Credential == "" || profile.Credential != prior.Credential ||
			profile.Target != prior.Target || profile.Model != prior.Model {
			return nil, cliproxysession.ClaudeThreadNotFound()
		}
		admitted := claudeRequestedBetas(prior.Betas, nil)
		explicit := claudeRequestedBetas(
			strings.Join(
				helps.HeaderValuesCaseInsensitive(incoming, "Anthropic-Beta"), ",",
			), bodyBetas,
		)
		if profile.Policy != prior.Policy || !admitted[claudeMessageThreadsBeta] {
			return nil, claudeThreadBetaConflict()
		}
		for beta := range explicit {
			if actual[beta] && !admitted[beta] {
				return nil, claudeThreadBetaConflict()
			}
		}
		if !claudeThreadBetasSupportPayload(body, admitted) {
			return nil, claudeThreadBetaConflict()
		}
		profile.Betas = prior.Betas
	}
	request.Header.Set("Anthropic-Beta", profile.Betas)
	return &claudeThreadResponse{turn: turn, auth: auth, profile: profile, aliases: aliases}, nil
}

func claudeThreadDigest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func claudeThreadBetaConflict() error {
	return cliproxysession.ClaudeThreadRequestError(
		http.StatusConflict,
		"Claude thread beta profile conflicts with this request. Replay the full conversation with thread create.",
	)
}

func claudeThreadBetasSupportPayload(body []byte, betas map[string]bool) bool {
	root := gjson.ParseBytes(body)
	if fallback := root.Get("fallbacks"); fallback.Exists() && !betas[claudeDefaultFallbackBeta] &&
		(fallback.Str == "default" || !betas[claudeServerSideFallbackBeta]) {
		return false
	}
	for beta, needed := range map[string]bool{
		claudeFastModeBeta:               claudeRequestUsesFastMode(body, nil),
		claudeAdvisorToolBeta:            claudeBodyHasAdvisorTool(body),
		claudeAdvancedToolUseBeta:        claudeBodyUsesAdvancedToolUse(body),
		claudeThinkingBindingBeta:        root.Get("thinking.block_binding").Exists(),
		claudeThinkingDisplayUpdatesBeta: claudeThinkingDisplayUpdates(body),
		claudeExtendedCacheTTLBeta:       helps.ClaudePayloadHas1hTTL(body),
		claudeFallbackCreditBeta:         root.Get("fallback_credit_token").Exists(),
		claudeInlineToolsBeta:            claudeIncludeInlineTools(body, nil),
		claudePerTurnTimingBeta:          claudeIncludePerTurnTiming(body, nil),
	} {
		if needed && !betas[beta] {
			return false
		}
	}
	return true
}

func (r *claudeThreadResponse) afterResponse(err error) error {
	if r == nil {
		return markResponseStarted(err)
	}
	return acceptedRequestError{responseStartedError{cause: err}}
}

func invalidClaudeThreadResponse() error {
	return statusErr{code: http.StatusBadGateway, msg: "claude executor: upstream returned an invalid thread response"}
}

func (r *claudeThreadResponse) finishMessage(ctx context.Context, data, translated []byte) error {
	if r == nil {
		return nil
	}
	root := gjson.ParseBytes(data)
	id, reason := root.Get("id"), root.Get("stop_reason")
	if !gjson.ValidBytes(data) || root.Get("type").Str != "message" || root.Get("role").Str != "assistant" ||
		root.Get("error").
			Exists() ||
		!root.Get("content").IsArray() || strings.TrimSpace(root.Get("model").Str) == "" ||
		!cliproxysession.ValidClaudeThreadMessageID(id.Str) || strings.TrimSpace(reason.Str) == "" ||
		!gjson.ValidBytes(translated) || gjson.GetBytes(translated, "id").Str != id.Str {
		return invalidClaudeThreadResponse()
	}
	for _, block := range root.Get("content").Array() {
		if !block.IsObject() || block.Get("type").Str == "" {
			return invalidClaudeThreadResponse()
		}
	}
	return r.remember(ctx, id.Str, reason.Str, claudeThreadFallback(root))
}

func claudeThreadFallback(event gjson.Result) bool {
	return event.Get(`usage.iterations.#(type=="fallback_message")`).Exists() ||
		event.Get(`message.usage.iterations.#(type=="fallback_message")`).Exists()
}

func (r *claudeThreadResponse) remember(ctx context.Context, id, reason string, fallback bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if reason == "refusal" || fallback {
		return nil
	}
	return r.turn.Remember(ctx, r.auth, id, r.profile, r.aliases)
}

type claudeThreadStream struct {
	response          *claudeThreadResponse
	id, reason, event string
	fallback          bool
	stopSeen          bool
	pending           [][]byte
	pendingBytes      int
}

func (s *claudeThreadStream) forward(
	ctx context.Context, validator *claudeStreamingValidator,
	line []byte, payloads [][]byte,
) ([][]byte, error) {
	if s.response == nil {
		return payloads, nil
	}
	trimmed := bytes.TrimSpace(line)
	if s.stopSeen {
		if len(trimmed) != 0 || len(payloads) == 0 {
			return nil, invalidClaudeThreadResponse()
		}
		if err := s.response.remember(ctx, s.id, s.reason, s.fallback); err != nil {
			return nil, err
		}
		return append(s.pending, payloads...), nil
	}
	if len(trimmed) == 0 && s.event != "" {
		// A terminal event name alone must not complete the downstream message.
		return nil, invalidClaudeThreadResponse()
	}
	if event, ok := bytes.CutPrefix(line, []byte("event:")); ok {
		if s.event != "" {
			return nil, invalidClaudeThreadResponse()
		}
		s.event = string(bytes.TrimSpace(event))
	}
	if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
		root := gjson.ParseBytes(bytes.TrimSpace(data))
		kind := root.Get("type").Str
		if s.event != "" && kind != s.event {
			return nil, invalidClaudeThreadResponse()
		}
		s.event = ""
		s.fallback = s.fallback || claudeThreadFallback(root)
		switch kind {
		case "message_start":
			s.id = root.Get("message.id").Str
			if !cliproxysession.ValidClaudeThreadMessageID(s.id) {
				return nil, invalidClaudeThreadResponse()
			}
		case "message_delta":
			if s.id == "" || s.reason != "" {
				return nil, invalidClaudeThreadResponse()
			}
			s.reason = strings.TrimSpace(root.Get("delta.stop_reason").Str)
		case "message_stop":
			if s.reason == "" || s.id == "" || validator.finish() != nil {
				return nil, invalidClaudeThreadResponse()
			}
			s.stopSeen = true
		}
	}
	if s.reason != "" {
		for _, payload := range payloads {
			s.pendingBytes += len(payload)
			if s.pendingBytes > maxClaudeResponseBytes {
				return nil, invalidClaudeThreadResponse()
			}
			s.pending = append(s.pending, payload)
		}
		return nil, nil
	}
	return payloads, nil
}
