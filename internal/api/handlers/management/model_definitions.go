package management

import (
	"cmp"
	"net/http"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/gin-gonic/gin"
)

// GetStaticModelDefinitions returns static model metadata for a given channel.
// Channel is provided via path param (:channel) or query param (?channel=...).
func (h *Handler) GetStaticModelDefinitions(c *gin.Context) {
	channel := strings.TrimSpace(c.Param("channel"))
	if channel == "" {
		channel = strings.TrimSpace(c.Query("channel"))
	}
	if channel == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "channel is required"})
		return
	}

	normalized := strings.ToLower(channel)
	models := registry.GetStaticModelDefinitionsByChannel(normalized)
	if models == nil && h != nil {
		h.mu.RLock()
		host, _ := h.pluginHost.(interface {
			ModelsForProvider(string) []*registry.ModelInfo
		})
		h.mu.RUnlock()
		if host != nil {
			models = host.ModelsForProvider(normalized)
		}
	}
	reg := registry.GetGlobalRegistry()
	if candidates := reg.GetModelCandidatesByProvider(normalized); len(candidates) > 0 {
		// Keep the catalog's metadata and append only newly discovered native IDs.
		seen := make(map[string]bool, len(models))
		for _, model := range models {
			if model != nil {
				seen[strings.ToLower(strings.TrimSpace(model.ID))] = true
			}
		}
		for _, model := range candidates {
			if !seen[strings.ToLower(model.ID)] {
				models = append(models, model)
			}
		}
	} else if len(models) == 0 {
		models = reg.GetAvailableModelsByProvider(normalized)
		slices.SortFunc(models, func(a, b *registry.ModelInfo) int { return cmp.Compare(a.ID, b.ID) })
	}
	if len(models) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown channel", "channel": channel})
		return
	}

	c.JSON(http.StatusOK, gin.H{"channel": normalized, "models": models})
}

// GetRuntimeModels returns the current registry models without API-key filtering.
func (h *Handler) GetRuntimeModels(c *gin.Context) {
	models := registry.GetGlobalRegistry().GetAvailableModels("openai")
	c.JSON(http.StatusOK, gin.H{"models": models})
}

// GetModelsCatalogMeta returns the current state of the remote model catalog
// so the UI can show the source URL and refresh timing.
func (h *Handler) GetModelsCatalogMeta(c *gin.Context) {
	c.JSON(http.StatusOK, registry.GetCatalogMeta())
}

// PostModelsCatalogRefresh triggers an immediate model catalog refresh.
func (h *Handler) PostModelsCatalogRefresh(c *gin.Context) {
	ctx := c.Request.Context()
	meta, catalogs, err := registry.RefreshModelCatalogs(ctx, h.configSnapshot().CatalogSources())
	published := false
	for _, status := range catalogs {
		if status.Refreshed {
			published = true
			break
		}
	}
	if err != nil && !published {
		failMutation(ctx)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error(), "meta": meta, "catalogs": catalogs})
		return
	}
	if published {
		RecordMutationEffect(ctx, "model.published", "model")
	}
	if err != nil {
		failMutation(ctx)
	} else {
		CompleteMutation(ctx)
	}
	c.JSON(
		http.StatusOK, struct {
			registry.CatalogMeta
			Catalogs map[string]registry.CatalogSourceStatus `json:"catalogs"`
		}{meta, catalogs},
	)
}
