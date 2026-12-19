package management

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

type performanceResponse struct {
	usage.PerformanceResult
	usageSpeedFilterResponse
}

// GetUsagePerformance returns bucketed throughput, first-response and duration statistics.
//
//	GET /v0/management/usage/performance?from=...&to=...&granularity=hourly|daily
//	    &model=...&credential=...&api_key=...&speed=fast&speed=ultrafast&group_by=model|credential|api_key
func (h *Handler) GetUsagePerformance(c *gin.Context) {
	now := time.Now().UTC()
	from, errFrom := parseTimeParam(c.Query("from"), now.Add(-24*time.Hour))
	to, errTo := parseTimeParam(c.Query("to"), now)
	if errFrom != nil || errTo != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from/to parameter"})
		return
	}
	if from.After(to) {
		from, to = to, from
	}

	granularity := strings.ToLower(strings.TrimSpace(c.Query("granularity")))
	if granularity != "" && granularity != "hourly" && granularity != "daily" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid granularity parameter"})
		return
	}
	if granularity == "" {
		granularity = "hourly"
		if to.Sub(from) > 7*24*time.Hour {
			granularity = "daily"
		}
	}

	groupBy := strings.TrimSpace(c.Query("group_by"))
	switch groupBy {
	case "", "model", "credential", "api_key":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid group_by parameter"})
		return
	}

	apiKeyIdentity := strings.TrimSpace(c.Query("api_key_identity"))
	if apiKeyIdentity != "" && apiKeyIdentity != "canonical" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid api_key_identity parameter"})
		return
	}
	canonicalAPIKeys := apiKeyIdentity == "canonical"

	speeds, errSpeed := usage.ParseRequestSpeedFilters(c.QueryArray("speed"))
	if errSpeed != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid speed parameter"})
		return
	}

	apiKeyFilter, apiKeyFilters := newUsageAPIKeyPresenter(h.configSnapshot()).expandFilters(
		c.Query("api_key"),
		c.QueryArray("api_key"),
		canonicalAPIKeys,
	)
	filters := usage.EventFilters{
		Model:            c.Query("model"),
		Source:           c.Query("credential"),
		APIKey:           apiKeyFilter,
		APIKeys:          apiKeyFilters,
		CanonicalAPIKeys: canonicalAPIKeys,
		Speeds:           speeds,
	}

	period := usage.PerformancePeriod{
		From:        from.UTC().Format(time.RFC3339),
		To:          to.UTC().Format(time.RFC3339),
		Granularity: granularity,
	}
	if h.usagePersister == nil {
		result := usage.PerformanceResult{Period: period, Buckets: []usage.PerformanceBucket{}, GroupBy: groupBy}
		if groupBy != "" {
			result.Groups = make(map[string][]usage.PerformanceBucket)
		}
		c.JSON(
			http.StatusOK, performanceResponse{
				PerformanceResult: result, usageSpeedFilterResponse: appliedUsageSpeeds(speeds),
			},
		)
		return
	}
	result, err := h.usagePersister.QueryPerformanceContext(
		c.Request.Context(), from, to, filters, granularity, groupBy,
	)
	if err != nil {
		if errors.Is(err, usage.ErrPerformanceRangeTooLarge) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "performance range is too large"})
			return
		}
		log.Errorf("usage: QueryPerformance failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to query usage performance"})
		return
	}
	c.JSON(
		http.StatusOK, performanceResponse{
			PerformanceResult:        result,
			usageSpeedFilterResponse: appliedUsageSpeeds(speeds),
		},
	)
}
