package usagestats

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Coarse buckets that only partly overlap the range must not leak events outside it.
func TestQueriesExcludeEventsOutsideTheRange(t *testing.T) {
	clock := newFakeClock("2026-12-01T20:00:00Z")
	s := newTestService(t, clock, nil)
	ingest(s,
		record(credTeamA, "model-a", "", mustTime(t, "2026-12-01T10:00:00Z"), 100, 0),
		record(credTeamA, "model-a", "", mustTime(t, "2026-12-01T14:00:00Z"), 200, 0),
	)
	mustFlush(t, s)
	const morning = "from=2026-12-01T00:00:00Z&to=2026-12-01T12:00:00Z&granularity=1d"
	if out := summary(t, s, morning); out.Totals.TotalTokens != 100 || out.Effective != (Effective{From: "2026-12-01T00:00:00Z", To: "2026-12-01T12:00:00Z"}) {
		t.Fatalf("summary = %d tokens, effective %+v; want 100 over [00:00, 12:00)", out.Totals.TotalTokens, out.Effective)
	}
	ts := timeseries(t, s, morning)
	if len(ts.Buckets) != 1 || len(ts.Series) != 1 || ts.Series[0].Values[0] != 100 {
		t.Fatalf("timeseries = %+v", ts.Series)
	}
	board := leaderboard(t, s, "from=2026-12-01T12:00:00Z&to=2026-12-01T20:00:00Z&granularity=1d")
	if len(board.Rows) != 1 || board.Rows[0].TotalTokens != 200 || board.Rows[0].Previous.TotalTokens != 100 {
		t.Fatalf("leaderboard rows = %+v", board.Rows)
	}
}

// Where 5m buckets have expired, the range is widened to whole hours and the response says so.
func TestEffectiveRangeIsReportedWhenFineBucketsExpired(t *testing.T) {
	clock := newFakeClock("2026-12-01T20:00:00Z")
	s := newTestService(t, clock, func(u *config.UsageStatsConfig) { u.Retention.FiveMinute = "2h" })
	ingest(s,
		record(credTeamA, "model-a", "", mustTime(t, "2026-12-01T10:01:00Z"), 100, 0),
		record(credTeamA, "model-a", "", mustTime(t, "2026-12-01T19:57:00Z"), 200, 0),
	)
	mustFlush(t, s)
	out := summary(t, s, "from=2026-12-01T10:07:00Z&to=2026-12-01T19:52:00Z")
	if out.Effective != (Effective{From: "2026-12-01T10:00:00Z", To: "2026-12-01T19:55:00Z"}) || out.Totals.TotalTokens != 100 {
		t.Fatalf("effective = %+v tokens = %d", out.Effective, out.Totals.TotalTokens)
	}
}

// A backfill that runs while this process holds pending usage for its range must not count it twice.
func TestQueryIgnoresPendingOwnedByAnExternalImport(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	s := newTestService(t, clock, nil)
	s.HandleUsage(context.Background(), record(credTeamA, "model-a", "", mustTime(t, "2026-12-01T10:00:00Z"), 10, 0))
	path := writeLines(t, importLineJSON("2026-12-01T10:00:00Z", HashedKeyID(credTeamA), "model-a", 10, 0))
	if _, err := Import(NewStore(storePath(s)), path, mustTime(t, "2026-12-01T11:00:00Z"), clock.Now(), defaultRetention()); err != nil {
		t.Fatal(err)
	}
	if got := summary(t, s, halfDay).Totals.Requests; got != 1 {
		t.Fatalf("requests = %d, want 1 (the imported copy only)", got)
	}
}

func TestRetentionFallbackUsesTheFirstBucketStart(t *testing.T) {
	now := mustTime(t, "2026-12-01T12:02:00Z")
	ret := [numGranularities]time.Duration{2 * time.Hour, 90 * 24 * time.Hour, 0}
	// The cutoff is 10:02; from 10:03 is after it but its 5m bucket starts at 10:00, before it.
	if g := chooseGranularity("auto", mustTime(t, "2026-12-01T10:03:00Z"), now, now, ret); g != G1h {
		t.Fatalf("granularity = %s, want 1h", g)
	}
	if g := chooseGranularity("auto", mustTime(t, "2026-12-01T10:05:00Z"), now, now, ret); g != G5m {
		t.Fatalf("granularity = %s, want 5m", g)
	}
}

// Shares must come from the unrounded sums: costs and weights below the display precision still split.
func TestSharesUseUnroundedSums(t *testing.T) {
	clock := newFakeClock(queryNow)
	s := newTestService(t, clock, func(u *config.UsageStatsConfig) {
		tiny, zero := 0.0001, 0.0
		u.Weights.Input, u.Weights.Output = &tiny, &zero
		u.Prices = []config.UsageStatsPrice{{Model: "model-*", Input: 0.1}}
	})
	at := mustTime(t, "2026-12-01T10:00:00Z")
	ingest(s, record(credTeamA, "model-a", "", at, 1, 0), record(credCIBot, "model-a", "", at, 1, 0))
	out := leaderboard(t, s, halfDay)
	if len(out.Rows) != 2 {
		t.Fatalf("rows = %+v", out.Rows)
	}
	for _, row := range out.Rows {
		if row.ShareCost != 0.5 || row.ShareWeighted != 0.5 || row.ShareTokens != 0.5 {
			t.Fatalf("%s shares = cost %v weighted %v tokens %v, want 0.5 each", row.Label, row.ShareCost, row.ShareWeighted, row.ShareTokens)
		}
	}
}
