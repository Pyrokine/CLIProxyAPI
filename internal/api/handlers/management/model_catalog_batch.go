package management

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/modelcatalog"
	"github.com/gin-gonic/gin"
)

func (r catalogRuntimeModel) billingPrices(cfg *config.Config, doc modelcatalog.File, key string) []modelBillingPrice {
	// One compatibility alias can route to multiple exact model names, but only its first registration is visible.
	if cfg != nil && len(r.clients) > 0 {
		for _, channel := range cfg.OpenAICompatibility {
			if channel.Disabled {
				continue
			}
			provider := strings.ToLower(strings.TrimSpace(channel.Name))
			for _, client := range r.clients {
				if client.Provider != provider && client.Provider != "openai-compatible-"+provider {
					continue
				}
				for _, model := range channel.Models {
					alias, name := modelCatalogResponseKey(model.Alias), modelCatalogResponseKey(model.Name)
					if name != "" && name != key && (alias == key || r.publicIDs[alias] != "") {
						r.billingIDs[name] = strings.TrimSpace(model.Name)
					}
				}
				break
			}
		}
	}
	var result []modelBillingPrice
	for _, name := range slices.Sorted(maps.Values(r.billingIDs)) {
		item := modelBillingPrice{Name: name}
		if price, ok := doc.Price(name); ok {
			item.Price = &price
		}
		result = append(result, item)
	}
	return result
}

// Count keys matching the direct model and channel rules, independently of credential readiness.
func catalogEligibleKeys(cfg *config.Config, row modelCatalogRow) int {
	if cfg == nil {
		return 0
	}
	providers := row.RuntimeProviders
	if len(providers) == 0 && row.Channel != "" {
		providers = []string{row.Channel}
	}
	count := 0
	for _, key := range cfg.APIKeys {
		target, _, err := cfg.ResolveAPIKeyModel(key, row.Name)
		if err != nil || modelCatalogResponseKey(target) != modelCatalogResponseKey(row.Name) ||
			cfg.APIKeyBlocksModel(key, row.Name) || !cfg.APIKeyAllowsCanonicalModel(key, row.Name) ||
			len(cfg.FilterAPIKeyProviders(key, providers)) == 0 {
			continue
		}
		count++
	}
	return count
}

func (h *Handler) modelImpactRevision(revision string, cfg *config.Config, rows []modelCatalogRow) string {
	mac := hmac.New(sha256.New, []byte(h.managementProofKey))
	_, _ = mac.Write([]byte("model-impact\x00" + revision))
	enc := json.NewEncoder(mac)
	if cfg != nil {
		if enc.Encode(cfg.APIKeys) != nil || enc.Encode(cfg.APIKeyRules) != nil {
			return ""
		}
	}
	if enc.Encode(rows) != nil {
		return ""
	}
	return fmt.Sprintf(`"%x"`, mac.Sum(nil))
}

// PatchModelCatalogEnabled applies one reviewed set as a single catalog transaction.
func (h *Handler) PatchModelCatalogEnabled(c *gin.Context) {
	var body struct {
		Names   []string `json:"names"`
		Enabled *bool    `json:"enabled"`
	}
	if c.ShouldBindJSON(&body) != nil || body.Enabled == nil || len(body.Names) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "names and enabled are required"})
		return
	}
	expected := strings.TrimSpace(c.GetHeader("If-Match"))
	if expected == "" {
		c.JSON(http.StatusPreconditionRequired, gin.H{"error": "model impact revision required"})
		return
	}
	result, ok := h.mutateModelCatalog(
		c,
		modelCatalogMutationOptions{backup: true},
		func(doc *modelcatalog.File) error {
			catalog := h.modelCatalogResponse(h.cfg, *doc)
			if catalog.Meta["impact_revision"] != expected {
				rejectMutation(mutationRequestContext(c))
				return newConfigMutationError(http.StatusPreconditionFailed, "model impact changed; reload the catalog")
			}
			rows := make(map[string]modelCatalogRow, len(catalog.Models))
			for _, row := range catalog.Models {
				rows[modelCatalogResponseKey(row.Name)] = row
			}
			for _, name := range body.Names {
				key := modelCatalogResponseKey(name)
				row, exists := rows[key]
				if !exists || row.Enabled == *body.Enabled {
					return newConfigMutationError(http.StatusBadRequest, "invalid, duplicate or unchanged model")
				}
				delete(rows, key)
				model := doc.EnsureModel(row.Name, true)
				if row.RuntimeOnly {
					model.Provider, model.Channel, model.Group = row.Provider, row.Channel, row.Group
					model.DisplayName = row.DisplayName
				}
				model.Enabled = *body.Enabled
			}
			return nil
		},
	)
	if ok {
		c.JSON(http.StatusOK, h.modelCatalogResponse(result.config, result.doc))
	}
}
