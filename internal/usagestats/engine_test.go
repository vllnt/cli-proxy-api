package usagestats

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"net/url"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"go.etcd.io/bbolt"
)

const queryNow = "2026-12-01T12:00:00Z"

// seedQueryData stores a small fixed data set and returns the service.
//
//	team-a      model-pro-1 high  10:00  1000 in / 100 out  (priced 3/15)  previous window: 550, baseline: 700 (11-24)
//	ci-bot      model-lite  unset 11:00   500 in /  50 out  (priced 1/2)
//	batch-jobs  other-model unset 11:30   200 in /  20 out  (unpriced, unlabeled)
func seedQueryData(t *testing.T, mutate func(*config.UsageStatsConfig)) *Service {
	t.Helper()
	clock := newFakeClock(queryNow)
	s := newTestService(t, clock, mutate)
	ingest(s,
		record(credTeamA, "model-pro-1", "high", mustTime(t, "2026-12-01T10:00:00Z"), 1000, 100),
		record(credCIBot, "model-lite", "", mustTime(t, "2026-12-01T11:00:00Z"), 500, 50),
		record(credBatch, "other-model", "", mustTime(t, "2026-12-01T11:30:00Z"), 200, 20),
		record(credTeamA, "model-pro-1", "high", mustTime(t, "2026-11-30T20:00:00Z"), 500, 50),
		record(credTeamA, "model-pro-1", "high", mustTime(t, "2026-11-24T12:00:00Z"), 600, 100),
	)
	mustFlush(t, s)
	return s
}

const halfDay = "from=2026-12-01T00:00:00Z&to=2026-12-01T12:00:00Z"

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestSummaryTotalsCostAndDimensions(t *testing.T) {
	s := seedQueryData(t, nil)
	out := summary(t, s, halfDay)
	tot := out.Totals
	if out.Granularity != "5m" || !out.Estimate {
		t.Fatalf("granularity=%s estimate=%v", out.Granularity, out.Estimate)
	}
	if tot.Requests != 3 || tot.TotalTokens != 1870 || tot.InputTokens != 1700 || tot.OutputTokens != 170 {
		t.Fatalf("totals = %+v", tot)
	}
	if !approx(tot.EstCostUSD, 0.0051) || tot.UnpricedTokens != 220 || !reflect.DeepEqual(tot.UnpricedModels, []string{"other-model"}) {
		t.Fatalf("cost = %v unpriced = %d %v", tot.EstCostUSD, tot.UnpricedTokens, tot.UnpricedModels)
	}
	if tot.WeightedTokens != 1870 {
		t.Fatalf("weighted = %v", tot.WeightedTokens)
	}
	if out.Windows.Today.TotalTokens != 1870 || out.Windows.SevenDays.TotalTokens != 2420 || out.Windows.ThirtyDays.TotalTokens != 3120 {
		t.Fatalf("windows = today %d, 7d %d, 30d %d", out.Windows.Today.TotalTokens, out.Windows.SevenDays.TotalTokens, out.Windows.ThirtyDays.TotalTokens)
	}
	wantKeys := map[string]string{HashedKeyID(credTeamA): "team-a", HashedKeyID(credCIBot): "ci-bot", HashedKeyID(credBatch): ""}
	if len(out.Dimensions.Keys) != 3 {
		t.Fatalf("keys = %+v", out.Dimensions.Keys)
	}
	for _, k := range out.Dimensions.Keys {
		if label, ok := wantKeys[k.ID]; !ok || label != k.Label {
			t.Fatalf("key ref %+v", k)
		}
	}
	if !reflect.DeepEqual(out.Dimensions.Efforts, []string{"high", "unset"}) || !reflect.DeepEqual(out.Dimensions.Providers, []string{"claude"}) {
		t.Fatalf("dimensions = %+v", out.Dimensions)
	}
	if out.Coverage.LiveSince == nil || *out.Coverage.LiveSince != queryNow || out.Coverage.Since == nil {
		t.Fatalf("coverage = %+v", out.Coverage)
	}
}

func TestFiltersApplyToTotalsAndWindowsButNotDimensions(t *testing.T) {
	s := seedQueryData(t, nil)
	for params, want := range map[string]int64{
		"&keys=team-a":                        1100,
		"&keys=" + HashedKeyID(credTeamA):     1100,
		"&keys=" + HashedKeyID(credBatch):     220,
		"&keys=team-a,ci-bot":                 1650,
		"&models=model-lite":                  550,
		"&providers=claude&efforts=HIGH":      1100,
		"&efforts=unset&models=other-model":   220,
		"&keys=team-a&models=model-lite":      0,
		"&providers=unknown":                  0,
		"&keys=" + HashedKeyID(credCIBot)[:6]: 0,
	} {
		out := summary(t, s, halfDay+params)
		if out.Totals.TotalTokens != want || out.Windows.Today.TotalTokens != want {
			t.Errorf("%s: totals %d today %d, want %d", params, out.Totals.TotalTokens, out.Windows.Today.TotalTokens, want)
		}
		if len(out.Dimensions.Keys) != 3 {
			t.Errorf("%s: dimensions must ignore filters, got %d keys", params, len(out.Dimensions.Keys))
		}
	}
}

func TestPendingIsMergedIntoQueriesExactlyOnce(t *testing.T) {
	s := seedQueryData(t, nil)
	ingest(s, record(credTeamA, "model-pro-1", "high", mustTime(t, "2026-12-01T11:59:00Z"), 10, 0))
	if got := summary(t, s, halfDay).Totals.TotalTokens; got != 1880 {
		t.Fatalf("with pending = %d, want 1880", got)
	}
	mustFlush(t, s)
	if got := summary(t, s, halfDay).Totals.TotalTokens; got != 1880 {
		t.Fatalf("after flush = %d, want 1880", got)
	}
}

func TestChooseGranularityAutoAndRetentionFallback(t *testing.T) {
	now := mustTime(t, queryNow)
	ret := [numGranularities]time.Duration{7 * 24 * time.Hour, 90 * 24 * time.Hour, 0}
	for _, tc := range []struct {
		req  string
		span time.Duration
		want Granularity
	}{
		{"auto", 24 * time.Hour, G5m},
		{"auto", 48 * time.Hour, G5m},
		{"auto", 49 * time.Hour, G1h},
		{"auto", 31 * 24 * time.Hour, G1h},
		{"auto", 32 * 24 * time.Hour, G1d},
		{"5m", 6 * 24 * time.Hour, G5m},
		{"5m", 8 * 24 * time.Hour, G1h},  // older than the 5m retention cutoff
		{"5m", 91 * 24 * time.Hour, G1d}, // older than the 1h cutoff too
		{"1h", 100 * 24 * time.Hour, G1d},
		{"1d", time.Hour, G1d},
	} {
		if got := chooseGranularity(tc.req, now.Add(-tc.span), now, now, ret); got != tc.want {
			t.Errorf("%s over %v = %s, want %s", tc.req, tc.span, got, tc.want)
		}
	}
	forever := [numGranularities]time.Duration{}
	if got := chooseGranularity("5m", now.Add(-30*24*time.Hour), now, now, forever); got != G5m {
		t.Errorf("retention 0 keeps 5m, got %s", got)
	}
}

func TestParseQueryValidation(t *testing.T) {
	now := mustTime(t, queryNow)
	for _, tc := range []struct{ kind, params string }{
		{KindSummary, "from=yesterday"},
		{KindSummary, "to=2026-13-01T00:00:00Z"},
		{KindSummary, "from=2026-12-01T12:00:00Z&to=2026-12-01T00:00:00Z"},
		{KindSummary, "from=2025-01-01T00:00:00Z&to=2026-12-01T00:00:00Z"},
		{KindSummary, "granularity=1w"},
		{KindTimeseries, "group_by=team"},
		{KindTimeseries, "metric=cost"},
		{KindTimeseries, "top=26"},
		{KindTimeseries, "top=0"},
		{KindLeaderboard, "group_by=none"},
		{KindLeaderboard, "sort=latency"},
		{KindLeaderboard, "limit=abc"},
	} {
		values, _ := url.ParseQuery(tc.params)
		_, err := ParseQuery(tc.kind, values, now)
		var bad *BadRequestError
		if !errors.As(err, &bad) {
			t.Errorf("%s %q: error = %v, want a bad request", tc.kind, tc.params, err)
		}
	}
	q := query(t, KindSummary, now, "from=1796083200&to=1796126400")
	if q.From != mustTime(t, "2026-12-01T00:00:00Z") || q.To != mustTime(t, queryNow) {
		t.Fatalf("unix seconds = %v %v", q.From, q.To)
	}
	q = query(t, KindTimeseries, now, "")
	if q.To != now || q.From != now.Add(-24*time.Hour) || q.GroupBy != GroupNone || q.Metric != MetricTotalTokens || q.Top != 10 {
		t.Fatalf("defaults = %+v", q)
	}
	a := query(t, KindSummary, now, "keys=b,a")
	b := query(t, KindSummary, now.Add(5*time.Second), "keys=a,b")
	if a.cacheKey() != b.cacheKey() {
		t.Fatal("default-range queries with the same filters must share a cache key")
	}
}

func TestTimeseriesDenseTopNAndOther(t *testing.T) {
	s := seedQueryData(t, nil)
	out := timeseries(t, s, "from=2026-12-01T10:00:00Z&to=2026-12-01T12:00:00Z&granularity=1h&group_by=key&top=1")
	if !reflect.DeepEqual(out.Buckets, []string{"2026-12-01T10:00:00Z", "2026-12-01T11:00:00Z"}) {
		t.Fatalf("buckets = %v", out.Buckets)
	}
	if len(out.Series) != 2 {
		t.Fatalf("series = %+v", out.Series)
	}
	top, other := out.Series[0], out.Series[1]
	if top.ID != HashedKeyID(credTeamA) || top.Label != "team-a" || !reflect.DeepEqual(top.Values, []float64{1100, 0}) || top.Total != 1100 {
		t.Fatalf("top = %+v", top)
	}
	if other.ID != "other" || !reflect.DeepEqual(other.Values, []float64{0, 770}) || other.Total != 770 {
		t.Fatalf("other = %+v", other)
	}

	dense := timeseries(t, s, "from=2026-12-01T10:00:00Z&to=2026-12-01T12:00:00Z&group_by=none")
	if dense.Granularity != "5m" || len(dense.Buckets) != 24 || len(dense.Series) != 1 || len(dense.Series[0].Values) != 24 {
		t.Fatalf("dense 5m: %s %d buckets", dense.Granularity, len(dense.Buckets))
	}
	if dense.Series[0].Values[0] != 1100 || dense.Series[0].Values[12] != 550 || dense.Series[0].Values[18] != 220 || dense.Series[0].Total != 1870 {
		t.Fatalf("dense values = %v", dense.Series[0].Values)
	}

	cost := timeseries(t, s, halfDay+"&granularity=1d&group_by=model&metric=est_cost_usd")
	if cost.Series[0].ID != "model-pro-1" || !approx(cost.Series[0].Total, 0.0045) {
		t.Fatalf("cost series = %+v", cost.Series)
	}
	requests := timeseries(t, s, halfDay+"&granularity=1d&metric=requests")
	if requests.Series[0].Total != 3 {
		t.Fatalf("requests = %+v", requests.Series)
	}
}

func TestTimeseriesRejectsTooManyBuckets(t *testing.T) {
	s := seedQueryData(t, func(u *config.UsageStatsConfig) { u.Retention.FiveMinute = "0" })
	_, err := s.Timeseries(query(t, KindTimeseries, s.now(), "from=2026-11-20T00:00:00Z&to=2026-12-01T00:00:00Z&granularity=5m"))
	var bad *BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("error = %v, want a bad request for 3168 buckets", err)
	}
}

func TestCostPriceMatchingAndWeightedShare(t *testing.T) {
	prices := compilePrices([]config.UsageStatsPrice{
		{Model: "model-pro-*", Input: 3, Output: 15},
		{Model: "model-*", Input: 1, Output: 2},
	})
	for model, want := range map[string]float64{"model-pro-1": 3e-6, "MODEL-PRO-1": 3e-6, "model-lite": 1e-6, "vendor/model-pro-9": 3e-6} {
		if p := matchPrice(prices, model); p == nil || !approx(p.input, want) {
			t.Errorf("%s: price = %+v, want input %v", model, p, want)
		}
	}
	if matchPrice(prices, "other") != nil {
		t.Error("an unmatched model must be unpriced")
	}

	s := seedQueryData(t, func(u *config.UsageStatsConfig) {
		two, zero := 2.0, 0.0
		u.Weights = config.APIKeyBudgetWeights{Input: &zero, Output: &two}
	})
	p := newPricer(s.cfg.Load().prices, s.cfg.Load().weights)
	c := Counters{InputTokens: 1000, OutputTokens: 100, CacheReadTokens: 50, CacheWriteTokens: 10, UnclassifiedTokens: 5}
	if got := p.weighted(&c); got != 0*1000+2*100+0.1*50+1*10+5 {
		t.Fatalf("weighted = %v", got)
	}
	out := leaderboard(t, s, halfDay)
	byLabel := map[string]LeaderboardRow{}
	for _, r := range out.Rows {
		byLabel[r.Label] = r
	}
	// weighted = 2 * output tokens: team-a 200, ci-bot 100, batch 40.
	if out.Totals.WeightedTokens != 340 || byLabel["team-a"].WeightedTokens != 200 || !approx(byLabel["team-a"].ShareWeighted, round(200.0/340, 6)) {
		t.Fatalf("weighted totals %v, team-a %+v", out.Totals.WeightedTokens, byLabel["team-a"])
	}
	if !approx(byLabel["team-a"].ShareCost, round(0.0045/0.0051, 6)) || byLabel[""].ShareCost != 0 {
		t.Fatalf("share_cost team-a %v unpriced %v", byLabel["team-a"].ShareCost, byLabel[""].ShareCost)
	}
	if byLabel[""].UnpricedTokens != 220 || !reflect.DeepEqual(byLabel[""].UnpricedModels, []string{"other-model"}) {
		t.Fatalf("unpriced row = %+v", byLabel[""])
	}
}

func TestLeaderboardTrendSpikeInputsAndBudget(t *testing.T) {
	s := seedQueryData(t, nil)
	s.budgetFor = func(label string) *BudgetInfo {
		if label == "team-a" {
			return &BudgetInfo{UsedPct: 0.8, Window: "day", Limit: 1000000, Mode: "observe"}
		}
		return nil
	}
	out := leaderboard(t, s, halfDay)
	if len(out.Rows) != 3 || out.Totals.TotalTokens != 1870 {
		t.Fatalf("rows = %d totals = %+v", len(out.Rows), out.Totals)
	}
	a, ci, batch := out.Rows[0], out.Rows[1], out.Rows[2]
	if a.Label != "team-a" || ci.Label != "ci-bot" || batch.Label != "" || batch.ID != HashedKeyID(credBatch) {
		t.Fatalf("order = %s %s %s", a.Label, ci.Label, batch.ID)
	}
	if a.TotalTokens != 1100 || !approx(a.ShareTokens, round(1100.0/1870, 6)) {
		t.Fatalf("team-a = %+v", a)
	}
	if a.Previous.TotalTokens != 550 || !approx(a.Previous.EstCostUSD, 0.00225) || a.ChangePct == nil || *a.ChangePct != 1 {
		t.Fatalf("team-a previous = %+v change = %v", a.Previous, a.ChangePct)
	}
	if ci.ChangePct != nil {
		t.Fatalf("change_pct without a previous value must be null, got %v", *ci.ChangePct)
	}
	if a.Last24hTokens != 1650 || a.Baseline7dDailyAvgTokens != 100 {
		t.Fatalf("spike inputs = %d / %v", a.Last24hTokens, a.Baseline7dDailyAvgTokens)
	}
	if a.Budget == nil || a.Budget.UsedPct != 0.8 || ci.Budget != nil || batch.Budget != nil {
		t.Fatalf("budgets = %+v %+v %+v", a.Budget, ci.Budget, batch.Budget)
	}

	byCost := leaderboard(t, s, halfDay+"&group_by=model&sort=est_cost_usd&limit=1")
	if len(byCost.Rows) != 1 || byCost.Rows[0].ID != "model-pro-1" || byCost.Rows[0].Label != "model-pro-1" || byCost.Rows[0].Budget != nil {
		t.Fatalf("by cost = %+v", byCost.Rows)
	}
	byRequests := leaderboard(t, s, halfDay+"&group_by=effort&sort=requests")
	if byRequests.Rows[0].ID != "unset" || byRequests.Rows[0].Requests != 2 {
		t.Fatalf("by effort = %+v", byRequests.Rows)
	}
}

func TestCacheServesFreshThenRecomputesAndClearsOnApply(t *testing.T) {
	clock := newFakeClock(queryNow)
	s := newTestService(t, clock, nil)
	ingest(s, record(credTeamA, "model-a", "", clock.Now().Add(-time.Minute), 1, 1))
	q := query(t, KindSummary, clock.Now(), halfDay)
	first, err := s.Summary(q)
	if err != nil || first.Totals.TotalTokens != 2 {
		t.Fatalf("first = %+v %v", first, err)
	}
	ingest(s, record(credTeamA, "model-a", "", clock.Now().Add(-time.Minute), 1, 1))
	if again, _ := s.Summary(q); again.Totals.TotalTokens != 2 {
		t.Fatalf("within the TTL the cached response must be served, got %d", again.Totals.TotalTokens)
	}
	clock.Add(CacheTTL)
	if later, _ := s.Summary(q); later.Totals.TotalTokens != 4 {
		t.Fatalf("after the TTL = %d, want 4", later.Totals.TotalTokens)
	}
	ingest(s, record(credTeamA, "model-a", "", clock.Now().Add(-time.Minute), 1, 1))
	s.Apply(testConfig(filepath.Dir(storePath(s)), nil))
	if fresh, _ := s.Summary(q); fresh.Totals.TotalTokens != 6 {
		t.Fatalf("after Apply = %d, want 6", fresh.Totals.TotalTokens)
	}
}

func TestBusyStoreServesStaleCacheElseErrStoreBusy(t *testing.T) {
	s := seedQueryData(t, nil)
	store := s.cfg.Load().store
	store.readTimeout = 20 * time.Millisecond
	q := query(t, KindSummary, s.now(), halfDay)
	if _, err := s.Summary(q); err != nil {
		t.Fatal(err)
	}
	holder, err := bbolt.Open(store.path, 0o600, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if errClose := holder.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	s.now = func() time.Time { return mustTime(t, queryNow).Add(time.Hour) } // cache entry expired
	stale, err := s.Summary(q)
	if err != nil || stale.Totals.TotalTokens != 1870 {
		t.Fatalf("stale = %+v %v", stale, err)
	}
	other := query(t, KindLeaderboard, s.now(), halfDay)
	if _, err = s.Leaderboard(other); !errors.Is(err, ErrStoreBusy) {
		t.Fatalf("uncached busy read = %v, want ErrStoreBusy", err)
	}
}

func TestDisabledServiceIgnoresUsageAndRefusesQueries(t *testing.T) {
	clock := newFakeClock(queryNow)
	s := newTestService(t, clock, func(u *config.UsageStatsConfig) {
		off := false
		u.Enabled = &off
	})
	ingest(s, record(credTeamA, "model-a", "", clock.Now(), 1, 1))
	if s.Enabled() || s.pendingCount() != 0 {
		t.Fatal("a disabled service must not record usage")
	}
	if _, err := s.Summary(query(t, KindSummary, clock.Now(), "")); !errors.Is(err, ErrDisabled) {
		t.Fatalf("query error = %v, want ErrDisabled", err)
	}
	home := testConfig(t.TempDir(), nil)
	home.Home.Enabled = true
	s.Apply(home)
	if s.Enabled() {
		t.Fatal("Home mode must disable usage stats")
	}
}

func TestCoverMatchesFineScan(t *testing.T) {
	clock := newFakeClock("2026-12-05T12:00:00Z")
	s := newTestService(t, clock, func(u *config.UsageStatsConfig) {
		u.Retention = config.UsageStatsRetention{FiveMinute: "0", Hourly: "0", Daily: "0"}
	})
	rng := rand.New(rand.NewSource(7))
	start := mustTime(t, "2026-12-01T00:00:00Z")
	for i := 0; i < 3000; i++ {
		at := start.Add(time.Duration(rng.Int63n(int64(4*24*time.Hour + 12*time.Hour))))
		cred := []string{credTeamA, credCIBot, credBatch}[rng.Intn(3)]
		ingest(s, record(cred, fmt.Sprintf("model-%d", rng.Intn(4)), "", at, int64(rng.Intn(100)), 1))
		if i == 2000 {
			mustFlush(t, s) // the rest stays pending
		}
	}
	err := s.withReader(Query{}, func(r *reader) error {
		for i := 0; i < 200; i++ {
			from := start.Add(time.Duration(rng.Int63n(int64(4 * 24 * time.Hour))))
			to := from.Add(time.Duration(1 + rng.Int63n(int64(36*time.Hour))))
			lo, hi := G5m.Floor(from.Unix()), ceilTo(G5m, to.Unix())
			var fine Counters
			r.scanAligned(G5m, lo, hi, false, func(_ int64, _ *dimInfo, c *Counters) { fine.Add(*c) })
			for top := G5m; top < numGranularities; top++ {
				if eLo, eHi := r.effectiveRange(top, from, to); eLo != lo || eHi != hi {
					t.Fatalf("effective range with full retention must be 5m-aligned: %d %d", eLo, eHi)
				}
				var coarse Counters
				r.cover(top, lo, hi, false, func(start int64, _ *dimInfo, c *Counters) {
					if start != top.Floor(start) || start < top.Floor(lo) || start >= hi {
						t.Fatalf("bucket start %d outside the %s buckets of [%d, %d)", start, top, lo, hi)
					}
					coarse.Add(*c)
				})
				if fine != coarse {
					t.Fatalf("%s [%s, %s): fine %+v != cover %+v", top, from, to, fine, coarse)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
