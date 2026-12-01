package executor

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cache"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/signature"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	translatorcommon "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/common"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	cliproxysession "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/session"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type devinReasoningScope [sha256.Size]byte

func devinResponsesReasoningScope(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options, token, endpoint string,
) devinReasoningScope {
	if opts.SourceFormat != sdktranslator.FormatOpenAIResponse || auth == nil ||
		!strings.EqualFold(auth.Provider, "devin") || auth.ID == "" || token == "" {
		return devinReasoningScope{}
	}
	caller := usage.APIKeyIdentityFromContext(ctx)
	if caller == "" {
		caller = metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	session := antigravityCompactionSessionID(req, opts)
	for _, metadata := range []map[string]any{opts.Metadata, req.Metadata} {
		if id := metadataString(metadata, cliproxyexecutor.DerivedSessionIDMetadataKey); id != "" &&
			session == cliproxysession.BoundSessionIdentity("derived:"+id) {
			return devinReasoningScope{}
		}
	}
	if caller == "" || session == "" {
		return devinReasoningScope{}
	}
	model := strings.TrimPrefix(thinking.ParseSuffix(req.Model).ModelName, "devin/")
	return sha256.Sum256(
		fmt.Appendf(
			nil, "%q:%d:%q:%q:%q:%q:%q", auth.ID, auth.Generation,
			strings.TrimRight(endpoint, "/"), token, caller, session, model,
		),
	)
}

func (scope devinReasoningScope) receipt(raw string) (kind, modelUID string) {
	if scope == (devinReasoningScope{}) || len(raw) == 0 || len(raw) > signature.MaxDevinResponsesSignatureLen {
		return "", ""
	}
	return cache.DevinResponsesReasoningReceipt(scope, raw)
}

func (scope devinReasoningScope) replayType(raw string) string {
	kind, _ := scope.receipt(raw)
	return kind
}

func (scope devinReasoningScope) responsePolicy(
	ctx context.Context, modelUID string, provider signature.Provider,
	allowReplay bool,
) translatorcommon.DevinResponsesReasoning {
	policy := translatorcommon.DevinResponsesReasoning{
		Validate: func(raw, kind string) string {
			return signature.DevinResponsesEncryptedContent(
				raw, kind, provider,
			)
		},
	}
	if scope != (devinReasoningScope{}) && allowReplay {
		policy.Remember = func(raw string) {
			if ctx.Err() != nil {
				return
			}
			if kind := signature.DevinResponsesSignatureType(raw); kind != "" {
				cache.RememberDevinResponsesReasoning(scope, raw, kind, modelUID)
			}
		}
	}
	return policy
}

func (scope devinReasoningScope) filterPrompts(prompts []helps.DevinPrompt, modelUID string) []helps.DevinPrompt {
	kept := prompts[:0]
	for _, prompt := range prompts {
		if len(prompt.Signature) > 0 {
			kind, issuerModel := scope.receipt(string(prompt.Signature))
			if prompt.Source != 2 || kind == "" || kind != prompt.SignatureType || issuerModel != modelUID {
				prompt.Thinking = ""
				prompt.Signature = nil
				prompt.SignatureType = ""
				if prompt.Source == 2 && prompt.Content == "" && len(prompt.ToolCalls) == 0 && len(prompt.Images) == 0 {
					continue
				}
			}
		}
		kept = append(kept, prompt)
	}
	return kept
}

func filterFinalDevinResponsesReasoning(native, configured []byte, sameTarget bool) ([]byte, error) {
	baseline := gjson.GetBytes(native, "prompts").Array()
	result := gjson.GetBytes(configured, "prompts")
	if !result.IsArray() {
		return configured, nil
	}
	var changed bool
	var items [][]byte
	for index, prompt := range result.Array() {
		raw := []byte(prompt.Raw)
		carrier := prompt.Get("signature")
		kind := prompt.Get("signature_type")
		var original gjson.Result
		if index < len(baseline) && prompt.Get("id").Str == baseline[index].Get("id").Str {
			original = baseline[index]
		}
		if carrier.Exists() || kind.Exists() || original.Get("signature").Exists() {
			if !sameTarget || prompt.Get("source").Raw != "2" || carrier.Str == "" || kind.Str == "" ||
				carrier.Str != original.Get("signature").Str || kind.Str != original.Get("signature_type").Str ||
				prompt.Get("thinking").Str != original.Get("thinking").Str {
				changed = true
				if prompt.Get("source").Raw == "2" && prompt.Get("content").Str == "" &&
					len(prompt.Get("tool_calls").Array()) == 0 && len(prompt.Get("images").Array()) == 0 {
					continue
				}
				for _, path := range []string{"signature", "signature_type", "thinking"} {
					var err error
					raw, err = sjson.DeleteBytes(raw, path)
					if err != nil {
						return nil, err
					}
				}
			}
		}
		items = append(items, raw)
	}
	if !changed {
		return configured, nil
	}
	return sjson.SetRawBytes(configured, "prompts", translatorcommon.JoinRawArray(items))
}

type devinThoughtSignature struct {
	raw     []byte
	kind    string
	invalid bool
}

func (signatureState *devinThoughtSignature) add(raw []byte, kind string) {
	if signatureState.invalid {
		return
	}
	if len(raw) > signature.MaxDevinResponsesSignatureLen-len(signatureState.raw) ||
		(kind != "" && signatureState.kind != "" && signatureState.kind != kind) {
		signatureState.raw = nil
		signatureState.invalid = true
		return
	}
	signatureState.raw = append(signatureState.raw, raw...)
	if kind != "" {
		signatureState.kind = kind
	}
}
