package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"sync"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

// AccessTokenSHA256 returns the normalized OAuth access-token fingerprint without exposing the token.
func AccessTokenSHA256(auth *Auth) string {
	accessToken := accessTokenForFingerprint(auth)
	if accessToken == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(accessToken))
	return hex.EncodeToString(digest[:])
}

type accessTokenFingerprintObserverContextKey struct{}

func withAccessTokenFingerprintObserver(ctx context.Context, observer func(*Auth)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, accessTokenFingerprintObserverContextKey{}, observer)
}

// NotifyAccessTokenFingerprint reports the auth snapshot actually used by an executor.
func NotifyAccessTokenFingerprint(ctx context.Context, auth *Auth) {
	if ctx == nil || auth == nil || AccessTokenSHA256(auth) == "" {
		return
	}
	observer, _ := ctx.Value(accessTokenFingerprintObserverContextKey{}).(func(*Auth))
	if observer != nil {
		observer(auth.Clone())
	}
}

// Only the executor can identify a refreshed credential actually used by this attempt.
func activeAttemptAuth(ctx context.Context, selected *Auth) *Auth {
	if ctx == nil || selected == nil || selected.Generation == 0 {
		return selected
	}
	holder, ok := ctx.Value(upstreamResponseHeadersKey{}).(*upstreamResponseHeadersHolder)
	if !ok || holder == nil {
		return selected
	}
	holder.mu.RLock()
	observed := holder.observedAuth
	holder.mu.RUnlock()
	if observed != nil && observed.ID == selected.ID && observed.Generation > selected.Generation &&
		observed.registrationGeneration == selected.registrationGeneration &&
		(observed.credentialGeneration == selected.credentialGeneration || sameRequestCredential(selected, observed)) &&
		!observed.Disabled &&
		observed.Status != StatusDisabled && !persistentAuthEndpointChanged(selected, observed) &&
		AccessTokenSHA256(observed) != AccessTokenSHA256(selected) {
		return observed
	}
	return selected
}

func refreshGrantFingerprint(auth *Auth) string {
	if token := authRefreshOwnerToken(auth); token != "" {
		return credentialBindingMaterialSHA256(map[string]any{"provider": auth.Provider, "refresh_token": token})
	}
	return ""
}

func (a *Auth) hasRejectedRefreshGrant() bool {
	return a != nil && a.rejectedRefreshTokenSHA256 != "" &&
		a.rejectedRefreshTokenSHA256 == refreshGrantFingerprint(a)
}

func accessTokenForFingerprint(auth *Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	for _, key := range []string{"access_token", "accessToken"} {
		if value, ok := auth.Metadata[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	for _, key := range []string{"token", "Token"} {
		switch token := auth.Metadata[key].(type) {
		case map[string]any:
			for _, tokenKey := range []string{"access_token", "accessToken"} {
				if value, ok := token[tokenKey].(string); ok && strings.TrimSpace(value) != "" {
					return strings.TrimSpace(value)
				}
			}
		case map[string]string:
			for _, tokenKey := range []string{"access_token", "accessToken"} {
				if value := strings.TrimSpace(token[tokenKey]); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

type requestCredentialOwnerKey struct{}

type requestCredentialOwner struct {
	mu       sync.Mutex
	bound    bool
	auth     *Auth
	upstream error
}

type requestCredentialChangedError struct{ error }

func (e *requestCredentialChangedError) Unwrap() error     { return e.error }
func (*requestCredentialChangedError) IsRequestStop() bool { return true }

func requestOwnerFromContext(ctx context.Context) *requestCredentialOwner {
	if ctx == nil {
		return nil
	}
	owner, _ := ctx.Value(requestCredentialOwnerKey{}).(*requestCredentialOwner)
	return owner
}

func withRequestCredentialOwner(
	ctx context.Context,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) context.Context {
	if requestOwnerFromContext(ctx) != nil {
		return ctx
	}
	bound := hasBoundRequestMaterial(req.Payload) || hasBoundRequestMaterial(opts.OriginalRequest)
	if !bound && opts.RequestAfterAuthInterceptor == nil {
		return ctx
	}
	return context.WithValue(ctx, requestCredentialOwnerKey{}, &requestCredentialOwner{bound: bound})
}

func hasBoundRequestMaterial(payload []byte) bool {
	root := util.ParseGJSONBytesNoCopy(payload)
	for _, path := range []string{"labels", "request.labels"} {
		labels := root.Get(path)
		if strings.EqualFold(strings.TrimSpace(labels.Get("prompt_cache_keep_alive").String()), "true") ||
			strings.Contains(labels.Get("request_id").String(), "-keepalive-") {
			return true
		}
	}
	var scan func(gjson.Result) bool
	scan = func(node gjson.Result) bool {
		found := false
		node.ForEach(
			func(key, value gjson.Result) bool {
				if node.IsArray() {
					found = scan(value)
				} else {
					switch key.String() {
					case "thoughtSignature", "thought_signature", "signature", "encrypted_content",
						"continuationToken", "continuation_token":
						if value.Type == gjson.String {
							text := strings.TrimSpace(value.String())
							payload := signature.PayloadWithoutProviderPrefix(text)
							found = text != "" && !signature.IsGeminiBypass(payload)
						}
					case "request", "contents", "parts", "systemInstruction", "system_instruction", "messages",
						"content", "input", "reasoning", "reasoning_details", "tool_calls", "tool_call", "tool_use",
						"tool_result", "toolResponse", "tool_response", "functionCall", "function_call",
						"functionResponse", "function_response", "extraContent", "extra_content", "google":
						found = scan(value)
					}
				}
				return !found
			},
		)
		return found
	}
	return scan(root)
}

func requestOwnerAuthID(ctx context.Context) string {
	if owner := requestOwnerFromContext(ctx); owner != nil {
		owner.mu.Lock()
		defer owner.mu.Unlock()
		if owner.auth != nil {
			return owner.auth.ID
		}
	}
	return ""
}

func bindRequestCredential(ctx context.Context, auth *Auth) error {
	owner := requestOwnerFromContext(ctx)
	if owner == nil || auth == nil {
		return nil
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.auth == nil {
		if !owner.bound || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
			return nil
		}
		owner.auth = auth.Clone()
		return nil
	}
	if sameRequestCredential(owner.auth, auth) {
		return nil
	}
	cause := owner.upstream
	if cause == nil {
		cause = NewRequestScopedError("request-bound credential or permissions changed", 503)
	}
	return &requestCredentialChangedError{cause}
}

func rememberRequestOwnerFailure(ctx context.Context, authID string, err error) {
	if owner := requestOwnerFromContext(ctx); owner != nil && err != nil {
		owner.mu.Lock()
		defer owner.mu.Unlock()
		if owner.auth != nil && owner.auth.ID == authID {
			owner.upstream = err
		}
	}
}

func oauthRequestGrant(auth *Auth) string {
	return AccessTokenSHA256(auth) + ":" + refreshGrantFingerprint(auth)
}

func oauthRequestOrigin(auth *Auth) string {
	if grant := oauthRequestGrant(auth); auth.oauthRefreshOrigin != "" && auth.oauthRefreshGrant == grant {
		return auth.oauthRefreshOrigin
	}
	return oauthRequestGrant(auth)
}

func sameRequestCredential(before, after *Auth) bool {
	if before.ID != after.ID || before.registrationGeneration != after.registrationGeneration ||
		before.ProxyURL != after.ProxyURL || before.Prefix != after.Prefix ||
		before.Disabled != after.Disabled || persistentAuthEndpointChanged(before, after) {
		return false
	}
	beforeGrant, afterGrant := oauthRequestGrant(before), oauthRequestGrant(after)
	verifiedRotation := beforeGrant != ":" && after.oauthRefreshOrigin != "" &&
		after.oauthRefreshGrant == afterGrant && oauthRequestOrigin(before) == after.oauthRefreshOrigin
	if beforeGrant != afterGrant && !verifiedRotation {
		return false
	}
	binding := credentialBindingSHA256(before)
	verified := binding != "" && binding == credentialBindingSHA256(after) || verifiedRotation
	for _, key := range []string{
		"base_url", "baseUrl", "base_urls", "baseUrls", "auth_mode", "authMode", "account_id", "project_id", "user_id",
	} {
		if before.Attributes[key] != after.Attributes[key] || !reflect.DeepEqual(
			before.Metadata[key], after.Metadata[key],
		) {
			return false
		}
	}
	for _, source := range []struct{ before, after any }{
		{before.Metadata["scope"], after.Metadata["scope"]},
		{before.Attributes["scope"], after.Attributes["scope"]},
	} {
		left, leftOK := source.before.(string)
		right, rightOK := source.after.(string)
		if source.before != nil && !leftOK || source.after != nil && !rightOK {
			return false
		}
		leftSet, rightSet := make(map[string]bool), make(map[string]bool)
		for scope := range strings.FieldsSeq(left) {
			leftSet[scope] = true
		}
		for scope := range strings.FieldsSeq(right) {
			rightSet[scope] = true
		}
		if !reflect.DeepEqual(leftSet, rightSet) {
			return false
		}
	}
	var email string
	for _, value := range []any{
		before.Metadata["email"], before.Attributes["email"], after.Metadata["email"], after.Attributes["email"],
	} {
		if value == nil {
			continue
		}
		text, valid := value.(string)
		if !valid {
			return false
		}
		text = strings.ToLower(strings.TrimSpace(text))
		if text == "" {
			continue
		}
		if email != "" && email != text {
			return false
		}
		email = text
	}
	if !verified && before.Metadata["email"] == nil && before.Attributes["email"] == "" && email != "" {
		return false
	}
	return reflect.DeepEqual(before.Metadata["aicode_scope_granted"], after.Metadata["aicode_scope_granted"]) &&
		before.Attributes["aicode_scope_granted"] == after.Attributes["aicode_scope_granted"]
}

// CodexCompactionBinding 使用账号身份识别续接请求，允许同一账号正常刷新令牌
func (a *Auth) CodexCompactionBinding() string {
	if account, _ := codexBindingClaims(credentialBindingMetadata(a)); account != "" {
		return "account:" + account
	}
	return credentialBindingSHA256(a)
}

func credentialBindingSHA256(auth *Auth) string {
	if auth == nil {
		return ""
	}
	metadata := credentialBindingMetadata(auth)
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	material := make(map[string]any)
	if provider != "" {
		material["provider"] = provider
	}

	accountID, planType := "", ""
	if provider == "codex" {
		accountID, planType = codexBindingClaims(metadata)
		if accountID != "" {
			material["account_id"] = accountID
			if planType != "" {
				material["plan_type"] = planType
			}
			return credentialBindingMaterialSHA256(material)
		}
	}

	if refreshToken := credentialStringValue(metadata, "refresh_token", "refreshToken"); refreshToken != "" {
		material["refresh_token"] = refreshToken
		return credentialBindingMaterialSHA256(material)
	}
	if token := credentialMapValue(metadata, "token", "Token"); token != nil {
		if refreshToken := credentialStringValue(token, "refresh_token", "refreshToken"); refreshToken != "" {
			material["refresh_token"] = refreshToken
			return credentialBindingMaterialSHA256(material)
		}
	}

	if accessToken := credentialStringValue(metadata, "access_token", "accessToken"); accessToken != "" {
		material["access_token"] = accessToken
	} else if token := credentialMapValue(metadata, "token", "Token"); token != nil {
		if accessToken := credentialStringValue(token, "access_token", "accessToken"); accessToken != "" {
			material["access_token"] = accessToken
		}
	}
	if auth.Attributes != nil {
		if apiKey := strings.TrimSpace(auth.Attributes[AttributeAPIKey]); apiKey != "" {
			material[AttributeAPIKey] = apiKey
		}
	}
	if len(material) == 0 || len(material) == 1 && provider != "" {
		maps.Copy(material, credentialBindingFields(metadata))
	}
	if len(material) == 0 || len(material) == 1 && provider != "" {
		return ""
	}
	return credentialBindingMaterialSHA256(material)
}

// QuotaCredentialRevisions 返回排除启停状态的配额版本及可证明等价的旧文件摘要
func QuotaCredentialRevisions(auth *Auth) (string, []string, error) {
	if auth == nil {
		return "", nil, fmt.Errorf("quota credential is nil")
	}
	material := make(map[string]any)
	var raw []byte
	if storage, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
		raw = storage.RawJSON()
	} else if auth.Storage != nil {
		var err error
		raw, err = json.Marshal(auth.Storage)
		if err != nil {
			return "", nil, fmt.Errorf("encode quota credential storage: %w", err)
		}
	}
	if len(raw) > 0 {
		var err error
		material, err = DecodeCredentialMetadata(raw)
		if err != nil {
			return "", nil, fmt.Errorf("decode quota credential storage: %w", err)
		}
	}
	maps.Copy(material, auth.Metadata)
	delete(material, "disabled")
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		delete(material, antigravityTOSCode)
	}
	fingerprint := func(value any) (string, bool, error) {
		encoded, err := json.Marshal(value)
		if err != nil {
			return "", false, fmt.Errorf("encode quota credential material: %w", err)
		}
		precise, err := validateQuotaMaterialNumbers(value)
		if err != nil {
			return "", false, err
		}
		if precise {
			encoded = append([]byte("quota-json-number-v1\x00"), encoded...)
		}
		digest := sha256.Sum256(encoded)
		return hex.EncodeToString(digest[:]), precise, nil
	}
	apiKey := strings.TrimSpace(auth.Attributes[AttributeAPIKey])
	revision, precise, err := fingerprint(
		map[string]any{
			"provider": strings.ToLower(strings.TrimSpace(auth.Provider)),
			"api_key":  apiKey,
			"metadata": material,
		},
	)
	if err != nil {
		return "", nil, err
	}
	equivalent := []string{revision}
	// 高精度材料使用独立版本，旧摘要无法证明其原始数字
	if precise {
		return revision, equivalent, nil
	}
	persistedKey, _ := material[AttributeAPIKey].(string)
	if apiKey != "" && strings.TrimSpace(persistedKey) != apiKey {
		return revision, equivalent, nil
	}
	if auth.quotaPersistedRevision == revision && auth.quotaPersistedSHA256 != "" {
		equivalent = append(equivalent, auth.quotaPersistedSHA256)
	}
	legacy, _, err := fingerprint(material)
	if err != nil {
		return "", nil, err
	}
	equivalent = append(equivalent, legacy)
	for _, disabled := range []bool{false, true} {
		material["disabled"] = disabled
		legacy, _, err = fingerprint(material)
		if err != nil {
			return "", nil, err
		}
		equivalent = append(equivalent, legacy)
	}
	return revision, equivalent, nil
}

func validateQuotaMaterialNumbers(value any) (bool, error) {
	var precise bool
	switch typed := value.(type) {
	case map[string]any:
		for _, item := range typed {
			contains, err := validateQuotaMaterialNumbers(item)
			if err != nil {
				return false, err
			}
			precise = precise || contains
		}
	case []any:
		for _, item := range typed {
			contains, err := validateQuotaMaterialNumbers(item)
			if err != nil {
				return false, err
			}
			precise = precise || contains
		}
	case json.Number:
		return true, nil
	case float64:
		if typed >= 1<<53 || typed <= -(1<<53) {
			return false, fmt.Errorf("quota credential metadata contains a float64 outside the exact integer range")
		}
	}
	return precise, nil
}

func credentialBindingMetadata(auth *Auth) map[string]any {
	out := make(map[string]any)
	if auth == nil {
		return out
	}
	var raw []byte
	if storage, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
		raw = storage.RawJSON()
	} else if auth.Storage != nil {
		raw, _ = json.Marshal(auth.Storage)
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	maps.Copy(out, auth.Metadata)
	return out
}

func credentialMapValue(metadata map[string]any, keys ...string) map[string]any {
	for _, key := range keys {
		switch value := metadata[key].(type) {
		case map[string]any:
			return value
		case map[string]string:
			out := make(map[string]any, len(value))
			for mapKey, mapValue := range value {
				out[mapKey] = mapValue
			}
			return out
		}
	}
	return nil
}

func credentialStringValue(metadata map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := metadata[key].(string); ok {
			if value = strings.TrimSpace(value); value != "" {
				return value
			}
		}
	}
	return ""
}

func codexBindingClaims(metadata map[string]any) (string, string) {
	accountID := credentialStringValue(metadata, "account_id", "accountId", "chatgpt_account_id")
	planType := credentialStringValue(metadata, "plan_type", "planType", "chatgpt_plan_type")
	idToken := credentialStringValue(metadata, "id_token", "idToken")
	if idToken == "" {
		if token := credentialMapValue(metadata, "token", "Token"); token != nil {
			idToken = credentialStringValue(token, "id_token", "idToken")
		}
	}
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return strings.TrimSpace(accountID), strings.ToLower(strings.TrimSpace(planType))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return strings.TrimSpace(accountID), strings.ToLower(strings.TrimSpace(planType))
	}
	var claims struct {
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
			PlanType  string `json:"chatgpt_plan_type"`
		} `json:"https://api.openai.com/auth"`
	}
	if err = json.Unmarshal(payload, &claims); err != nil {
		return strings.TrimSpace(accountID), strings.ToLower(strings.TrimSpace(planType))
	}
	if value := strings.TrimSpace(claims.Auth.AccountID); value != "" {
		accountID = value
	}
	if value := strings.TrimSpace(claims.Auth.PlanType); value != "" {
		planType = value
	}
	return strings.TrimSpace(accountID), strings.ToLower(strings.TrimSpace(planType))
}

func credentialBindingFields(metadata map[string]any) map[string]any {
	out := make(map[string]any)
	for key, value := range metadata {
		normalized := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(key), "-", "_"))
		switch {
		case normalized == "email",
			normalized == "account_id",
			normalized == "account_uuid",
			normalized == "organization_id",
			normalized == "organization_uuid",
			normalized == "project_id",
			normalized == "user_id",
			normalized == "token",
			normalized == "cookie",
			normalized == "credential",
			normalized == "credentials",
			normalized == "secret",
			normalized == "password",
			normalized == "api_key",
			strings.HasSuffix(normalized, "_token"),
			strings.HasSuffix(normalized, "_cookie"),
			strings.HasSuffix(normalized, "_credential"),
			strings.HasSuffix(normalized, "_secret"),
			strings.HasSuffix(normalized, "_password"):
			out[normalized] = value
		}
	}
	return out
}

func credentialBindingMaterialSHA256(material map[string]any) string {
	encoded, err := json.Marshal(material)
	if err != nil || len(encoded) == 0 {
		return ""
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}
