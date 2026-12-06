package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestats"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"go.etcd.io/bbolt"
)

const usageStatsTestCredential = "fixture-credential-team-a"

func usageStatsTestConfig(t *testing.T, enabled bool) *config.Config {
	t.Helper()
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.APIKeyLabels = map[string]string{"team-a": usageStatsTestCredential}
	cfg.UsageStats.Enabled = &enabled
	return cfg
}

// installUsageStats makes svc the default service for the test.
func installUsageStats(t *testing.T, cfg *config.Config) *usagestats.Service {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	svc := usagestats.New(usagestats.WithClock(func() time.Time { return now }),
		usagestats.WithBudgetLookup(func(string) *usagestats.BudgetInfo { return nil }))
	svc.Apply(cfg)
	previous := usagestats.SetDefault(svc)
	t.Cleanup(func() { usagestats.SetDefault(previous) })
	svc.HandleUsage(context.Background(), coreusage.Record{
		APIKey: usageStatsTestCredential, Model: "model-a", Provider: "claude", RequestedAt: now.Add(-time.Hour),
		Detail: coreusage.Detail{InputTokens: 30, OutputTokens: 12, TotalTokens: 42},
	})
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	return svc
}

func usageStatsRouter(t *testing.T, cfg *config.Config) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &Handler{cfg: cfg, failedAttempts: make(map[string]*attemptInfo), envSecret: "test-secret"}
	router := gin.New()
	v8 := router.Group("/v8/management", h.Middleware())
	v8.GET("/observability/usage/stats/summary", h.GetUsageStatsSummary)
	v8.GET("/observability/usage/stats/timeseries", h.GetUsageStatsTimeseries)
	v8.GET("/observability/usage/stats/leaderboard", h.GetUsageStatsLeaderboard)
	return router
}

func getUsageStats(router *gin.Engine, path string, authorized bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v8/management/observability/usage/stats/"+path, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	if authorized {
		req.Header.Set("Authorization", "Bearer test-secret")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestUsageStatsEndpoints(t *testing.T) {
	cfg := usageStatsTestConfig(t, true)
	installUsageStats(t, cfg)
	router := usageStatsRouter(t, cfg)

	for _, path := range []string{"summary", "timeseries?group_by=key", "leaderboard"} {
		if rec := getUsageStats(router, path, false); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without a management key: status %d, want 401", path, rec.Code)
		}
		rec := getUsageStats(router, path, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d body %s", path, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "private, max-age=15" {
			t.Fatalf("%s: Cache-Control = %q", path, got)
		}
		if strings.Contains(rec.Body.String(), usageStatsTestCredential) {
			t.Fatalf("%s: response leaks the client credential", path)
		}
	}

	var summary usagestats.SummaryResponse
	if err := json.Unmarshal(getUsageStats(router, "summary", true).Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Totals.TotalTokens != 42 || len(summary.Dimensions.Keys) != 1 || summary.Dimensions.Keys[0].Label != "team-a" {
		t.Fatalf("summary = %+v", summary)
	}
	var board usagestats.LeaderboardResponse
	if err := json.Unmarshal(getUsageStats(router, "leaderboard?keys=team-a", true).Body.Bytes(), &board); err != nil {
		t.Fatal(err)
	}
	if len(board.Rows) != 1 || board.Rows[0].Label != "team-a" || board.Rows[0].ID != usagestats.HashedKeyID(usageStatsTestCredential) {
		t.Fatalf("leaderboard rows = %+v", board.Rows)
	}

	for _, path := range []string{
		"summary?from=yesterday",
		"summary?granularity=2h",
		"timeseries?metric=latency",
		"timeseries?top=99",
		"timeseries?from=2026-11-20T00:00:00Z&to=2026-11-28T00:00:00Z&granularity=1h&top=5&group_by=none&metric=requests&keys=a&efforts=x&models=y&providers=z&",
		"leaderboard?group_by=none",
	} {
		rec := getUsageStats(router, path, true)
		want := http.StatusBadRequest
		if strings.Contains(path, "2026-11-20") {
			want = http.StatusOK // a valid 8-day hourly request
		}
		if rec.Code != want {
			t.Fatalf("%s: status %d, want %d (body %s)", path, rec.Code, want, rec.Body.String())
		}
		if want == http.StatusBadRequest && !strings.Contains(rec.Body.String(), `"error"`) {
			t.Fatalf("%s: 400 body must carry an error: %s", path, rec.Body.String())
		}
	}
}

func TestUsageStatsDisabledReturns503(t *testing.T) {
	cfg := usageStatsTestConfig(t, false)
	installUsageStats(t, cfg)
	router := usageStatsRouter(t, cfg)
	for _, path := range []string{"summary", "timeseries", "leaderboard"} {
		if rec := getUsageStats(router, path, true); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status %d, want 503", path, rec.Code)
		}
	}
}

func TestUsageStatsBusyStoreReturns503WithRetryAfter(t *testing.T) {
	cfg := usageStatsTestConfig(t, true)
	installUsageStats(t, cfg)
	router := usageStatsRouter(t, cfg)
	path, err := usagestats.ResolvePath(cfg)
	if err != nil {
		t.Fatal(err)
	}
	holder, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if errClose := holder.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	rec := getUsageStats(router, "summary", true)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("busy store: status %d Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
}
