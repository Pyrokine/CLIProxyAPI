package management

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

// GetSpeedObservations reports the last 24 hours for one exact billing model, across its actual providers.
func (h *Handler) GetSpeedObservations(c *gin.Context) {
	model := strings.TrimSpace(c.Query("model"))
	if model == "" || len(model) > 512 || len(c.QueryArray("model")) != 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expected a single model name"})
		return
	}
	if h.usagePersister == nil {
		c.JSON(http.StatusOK, gin.H{"available": false})
		return
	}
	to := time.Now().UTC().Truncate(time.Second)
	from := to.Add(-24 * time.Hour)
	groups, err := h.usagePersister.SpeedObservations(c.Request.Context(), model, from, to)
	if err != nil {
		log.Errorf("usage: speed observations failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to query speed observations"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"available": true, "model": model, "from": from, "to": to, "groups": groups})
}
