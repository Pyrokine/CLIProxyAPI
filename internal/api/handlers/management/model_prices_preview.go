package management

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/modelcatalog"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

func (h *Handler) pricingPreviewCatalog(c *gin.Context, requireRevision bool) (modelcatalog.File, bool) {
	if h == nil || h.usagePersister == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "usage persister not configured"})
		return modelcatalog.File{}, false
	}
	if requireRevision && strings.TrimSpace(c.GetHeader("If-Match")) == "" {
		c.JSON(http.StatusPreconditionRequired, gin.H{"error": "model catalog revision required"})
		return modelcatalog.File{}, false
	}
	doc, err := modelcatalog.ReadForPricingPreview(h.configFilePath)
	if err == nil {
		err = checkModelCatalogRevision(c, doc)
	}
	if err != nil {
		respondModelCatalogMutationError(c, err)
		return modelcatalog.File{}, false
	}
	return doc, true
}

func respondCostPreviewError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, usage.ErrCostPreviewStale):
		rejectMutation(mutationRequestContext(c))
		c.JSON(http.StatusPreconditionFailed, gin.H{"error": "cost_preview_changed"})
	case errors.Is(err, usage.ErrCostPreviewBusy):
		c.JSON(http.StatusConflict, gin.H{"error": "cost_recalculation_running"})
	default:
		log.WithError(err).Warn("usage: cost review failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "cost_preview_failed"})
	}
}

func (h *Handler) PreviewCostRecalculation(c *gin.Context) {
	var body struct {
		Scope      usage.CostRecalculationScope `json:"scope"`
		Price      *modelPriceEntry             `json:"price"`
		ClearPrice bool                         `json:"clear_price"`
	}
	if c.ShouldBindJSON(&body) != nil || !body.Scope.Valid() || body.Price != nil && body.ClearPrice {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid cost preview"})
		return
	}
	candidate := body.Price != nil || body.ClearPrice
	if candidate && modelCatalogResponseKey(body.Scope.Model) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "model is required for a candidate price"})
		return
	}
	doc, ok := h.pricingPreviewCatalog(c, candidate)
	if !ok {
		return
	}
	revision, err := modelcatalog.DefaultUpdateRevision(doc)
	if err != nil {
		respondCostPreviewError(c, err)
		return
	}
	if body.Price != nil {
		if err = validateModelPriceEntries(map[string]modelPriceEntry{body.Scope.Model: *body.Price}); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		doc.SetPrice(body.Scope.Model, *body.Price)
	} else if body.ClearPrice {
		doc.DeletePrice(body.Scope.Model)
	}
	if len(doc.Prices) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no model prices configured"})
		return
	}
	doc.Sanitize()
	preview, err := h.usagePersister.PreviewCostRecalculation(c.Request.Context(), doc, body.Scope)
	if err != nil {
		respondCostPreviewError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"preview": preview, "catalog_revision": revision})
}

func (h *Handler) ConfirmCostRecalculation(c *gin.Context) {
	var body struct {
		Preview usage.CostRecalculationPreview `json:"preview"`
		Confirm bool                           `json:"confirm"`
	}
	if c.ShouldBindJSON(&body) != nil || !body.Confirm || !body.Preview.Scope.Valid() || body.Preview.Revision == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "explicit confirmation and preview are required"})
		return
	}
	if _, ok := h.pricingPreviewCatalog(c, true); !ok {
		return
	}
	if err := h.usagePersister.StartReviewedCostRecalculation(c.Request.Context(), body.Preview); err != nil {
		respondCostPreviewError(c, err)
		return
	}
	RecordMutationEffect(c.Request.Context(), "task.queued", "task")
	CompleteMutation(c.Request.Context())
	c.JSON(http.StatusAccepted, gin.H{"status": "started", "running": true})
}
