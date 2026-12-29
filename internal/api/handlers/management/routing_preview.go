package management

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/modelcatalog"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/gin-gonic/gin"
)

type routingPreviewRequest struct {
	KeyIndex *int   `json:"key_index"`
	Model    string `json:"model"`
	Protocol string `json:"protocol"`
}

type routingPreviewResponse struct {
	BodyLimitBytes  int64                       `json:"body_limit_bytes"`
	BodyLimitSource string                      `json:"body_limit_source"`
	SnapshotAt      time.Time                   `json:"snapshot_at"`
	MappedModel     string                      `json:"mapped_model,omitempty"`
	Model           string                      `json:"model,omitempty"`
	Providers       []string                    `json:"providers"`
	Reason          string                      `json:"reason,omitempty"`
	BalanceStatus   string                      `json:"balance_status"`
	Windows         []usage.APIKeyWindowBalance `json:"windows"`
	coreauth.RoutePreview
}

// PreviewRouting accepts the position in the revision returned by GET /api-keys, never a key value.
func (h *Handler) PreviewRouting(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	cfg := h.configSnapshot()
	if cfg == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "configuration unavailable"})
		return
	}
	var req routingPreviewRequest
	body, err := handlers.ReadRequestBodyWithLimit(c, 8192)
	if err != nil {
		c.JSON(handlers.RequestBodyErrorStatus(err), gin.H{"error": "invalid preview body"})
		return
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if !json.Valid(body) || decoder.Decode(&req) != nil || req.KeyIndex == nil ||
		strings.TrimSpace(req.Model) == "" || strings.TrimSpace(c.GetHeader("If-Match")) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "model, key index and revision required"})
		return
	}
	switch req.Protocol {
	case constant.OpenAI, constant.OpenaiResponse, constant.Claude, constant.Gemini:
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported preview protocol"})
		return
	}
	if h.checkAPIKeysRevision(c, cfg.APIKeys) != nil || *req.KeyIndex < 0 || *req.KeyIndex >= len(cfg.APIKeys) {
		c.JSON(http.StatusPreconditionFailed, gin.H{"error": "API key list changed; reload before previewing"})
		return
	}
	key := strings.TrimSpace(cfg.APIKeys[*req.KeyIndex])
	req.Model = strings.TrimSpace(req.Model)
	if req.Protocol == constant.Gemini {
		req.Model = strings.TrimPrefix(req.Model, "models/")
	}
	if key == "" || req.Model == "" || slices.Contains(cfg.APIKeys, req.Model) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid preview selection"})
		return
	}
	now := time.Now().UTC()
	identity := coreusage.HashAPIKeyIdentity(key)
	external := cfg.Home.Enabled || h.authManager.HomeEnabled()
	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, h.authManager)
	route := base.PreviewAPIKeyRoute(key, req.Protocol, req.Model, external)
	result := routingPreviewResponse{
		SnapshotAt: now, Reason: route.Reason, Model: route.Model,
		Providers: append([]string{}, route.Providers...), BalanceStatus: "unlimited",
		Windows:  []usage.APIKeyWindowBalance{},
		External: external, Candidates: []coreauth.RouteCandidate{},
	}
	result.BodyLimitBytes, result.BodyLimitSource = handlers.DefaultMaxDecodedRequestBodyBytes, "endpoint"
	if limit := cfg.MaxRequestBodyBytes; limit > 0 && limit < result.BodyLimitBytes {
		result.BodyLimitBytes, result.BodyLimitSource = limit, "max-request-body-bytes"
	}
	if route.MappedModel != req.Model {
		result.MappedModel = route.MappedModel
	}
	if result.Reason == "not_registered" {
		result.Reason = unregisteredModelReason(cfg, route.MappedModel)
	}
	if result.Reason == "" || result.Reason == "provider_not_allowed" {
		result.RoutePreview = h.authManager.PreviewRoute(
			identity, route.Model, route.RegistryID(), route.Providers, now,
		)
		if result.Reason == "" && result.Capacity == nil {
			result.Reason = "no_candidates"
			if slices.ContainsFunc(
				result.Candidates,
				func(c coreauth.RouteCandidate) bool { return c.Reason == "quota_reserved" },
			) {
				result.Reason = "quota_reserved"
			}
		}
	}
	if route.Reason == "policy_invalid" {
		result.BalanceStatus = "unknown"
	} else if len(route.Limits) > 0 {
		windows, errBalance := h.usagePersister.APIKeyBalances(
			c.Request.Context(), identity, route.Profile, route.Limits, now,
		)
		if errBalance != nil {
			result.BalanceStatus = "unavailable"
		} else {
			result.Windows, result.BalanceStatus = windows, "available"
			if slices.ContainsFunc(windows, func(w usage.APIKeyWindowBalance) bool { return w.Exhausted }) {
				result.BalanceStatus = "exhausted"
			}
		}
	}
	writeRedactedJSON(c, http.StatusOK, result)
}

func unregisteredModelReason(cfg *config.Config, model string) string {
	name := modelCatalogResponseKey(thinking.ParseSuffix(model).ModelName)
	for _, item := range cfg.ModelCatalog.Models {
		if name == modelCatalogResponseKey(item.Name) || slices.ContainsFunc(
			item.Aliases, func(alias string) bool {
				return name == modelCatalogResponseKey(alias)
			},
		) {
			return "credential_missing"
		}
	}
	if len(cfg.ModelCatalog.Models) > 0 {
		for _, item := range modelcatalog.DefaultFile().Models {
			if name == modelCatalogResponseKey(item.Name) {
				return "not_adopted"
			}
		}
	}
	return "not_registered"
}
