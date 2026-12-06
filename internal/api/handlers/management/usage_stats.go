package management

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestats"
	log "github.com/sirupsen/logrus"
)

// GetUsageStatsSummary answers GET /observability/usage/stats/summary.
func (h *Handler) GetUsageStatsSummary(c *gin.Context) {
	serveUsageStats(c, usagestats.KindSummary)
}

// GetUsageStatsTimeseries answers GET /observability/usage/stats/timeseries.
func (h *Handler) GetUsageStatsTimeseries(c *gin.Context) {
	serveUsageStats(c, usagestats.KindTimeseries)
}

// GetUsageStatsLeaderboard answers GET /observability/usage/stats/leaderboard.
func (h *Handler) GetUsageStatsLeaderboard(c *gin.Context) {
	serveUsageStats(c, usagestats.KindLeaderboard)
}

func serveUsageStats(c *gin.Context, kind string) {
	svc := usagestats.Default()
	if !svc.Enabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": usagestats.ErrDisabled.Error()})
		return
	}
	q, err := usagestats.ParseQuery(kind, c.Request.URL.Query(), svc.Now())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var body any
	switch kind {
	case usagestats.KindSummary:
		body, err = svc.Summary(q)
	case usagestats.KindTimeseries:
		body, err = svc.Timeseries(q)
	default:
		body, err = svc.Leaderboard(q)
	}
	var bad *usagestats.BadRequestError
	switch {
	case err == nil:
		c.Header("Cache-Control", "private, max-age=15")
		c.JSON(http.StatusOK, body)
	case errors.As(err, &bad):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, usagestats.ErrDisabled):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
	case errors.Is(err, usagestats.ErrStoreBusy):
		c.Header("Retry-After", "2")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "usage stats are busy, retry shortly"})
	default:
		log.WithError(err).Warn("usage-stats query failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "usage stats query failed"})
	}
}
