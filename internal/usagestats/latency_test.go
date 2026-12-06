package usagestats

import (
	"fmt"
	"math/rand"
	"net/url"
	"sort"
	"testing"
	"time"
)

// seedSyntheticMonth fills a store with 30 days of synthetic traffic: 20 keys x 10 models x 3 providers
// x 4 efforts as the dimension space, where each key uses a handful of combinations and about a third
// of them are active in any 5m bucket. It returns the number of 5m cells written.
func seedSyntheticMonth(t testing.TB, s *Service, now time.Time) int {
	t.Helper()
	rng := rand.New(rand.NewSource(42))
	models := make([]string, 10)
	for i := range models {
		models[i] = fmt.Sprintf("model-%02d", i)
	}
	providers := []string{"claude", "codex", "gemini"}
	efforts := []string{"unset", "low", "medium", "high"}
	type combo struct{ dims Dims }
	var combos []combo
	for k := 0; k < 20; k++ {
		keyID := fmt.Sprintf("key-%08x", k)
		for m := 0; m < 5; m++ {
			for e := 0; e < 3; e++ {
				combos = append(combos, combo{Dims{
					KeyID:    keyID,
					Model:    models[(k+m*3)%len(models)],
					Provider: providers[(k+m)%len(providers)],
					Effort:   efforts[(k+e)%len(efforts)],
				}})
			}
		}
	}
	store := s.cfg.Load().store
	end := G5m.Floor(now.Unix())
	start := end - 30*86400
	var opts writeOpts
	for g := G5m; g < numGranularities; g++ {
		if r := s.cfg.Load().retention[g]; r > 0 {
			opts.skipBefore[g] = now.Add(-r).Unix()
		}
	}
	written := 0
	for day := start; day < end; day += 86400 {
		cells := make(map[cell]Counters)
		for b := day; b < day+86400 && b < end; b += 300 {
			for _, c := range combos {
				if rng.Intn(3) != 0 {
					continue
				}
				in := int64(rng.Intn(20000))
				out := int64(rng.Intn(4000))
				cells[cell{start: b, dims: c.dims}] = Counters{
					Requests: 1 + int64(rng.Intn(4)), InputTokens: in, OutputTokens: out,
					CacheReadTokens: in / 3, ReasoningTokens: out / 4, TotalTokens: in + out + in/3,
				}
			}
		}
		if _, err := store.write(cells, opts); err != nil {
			t.Fatal(err)
		}
		written += len(cells)
	}
	return written
}

func p95(samples []time.Duration) time.Duration {
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	return samples[(len(samples)*95+99)/100-1]
}

// TestQueryLatencyOnSyntheticMonth asserts the p95 of uncached queries over a 30-day store.
func TestQueryLatencyOnSyntheticMonth(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 30-day store; skipped with -short")
	}
	if raceEnabled {
		t.Skip("the race detector slows queries several times; latency is measured without it")
	}
	clock := newFakeClock("2026-12-01T12:00:00Z")
	s := newTestService(t, clock, nil)
	cells := seedSyntheticMonth(t, s, clock.Now())
	t.Logf("seeded %d 5m cells", cells)

	month := "from=2026-11-01T12:00:00Z&to=2026-12-01T12:00:00Z"
	day := "from=2026-11-30T12:00:00Z&to=2026-12-01T12:00:00Z"
	cases := []struct {
		name, kind, params string
	}{
		{"summary 30d", KindSummary, month},
		{"timeseries 30d by key", KindTimeseries, month + "&group_by=key&metric=est_cost_usd"},
		{"leaderboard 30d by key", KindLeaderboard, month + "&group_by=key"},
		{"summary 24h", KindSummary, day},
		{"timeseries 24h by model", KindTimeseries, day + "&group_by=model"},
		{"leaderboard 24h by model filtered", KindLeaderboard, day + "&group_by=model&efforts=high,low"},
	}
	const runs = 20
	for _, tc := range cases {
		q := query(t, tc.kind, clock.Now(), tc.params)
		samples := make([]time.Duration, 0, runs)
		for i := 0; i < runs; i++ {
			s.cache.clear()
			started := time.Now()
			var err error
			switch tc.kind {
			case KindSummary:
				_, err = s.Summary(q)
			case KindTimeseries:
				_, err = s.Timeseries(q)
			default:
				_, err = s.Leaderboard(q)
			}
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			samples = append(samples, time.Since(started))
		}
		got := p95(samples)
		t.Logf("%-34s p95 %v", tc.name, got.Round(time.Millisecond))
		if got >= 300*time.Millisecond {
			t.Errorf("%s: p95 %v, want < 300ms", tc.name, got)
		}
	}
}

func BenchmarkLeaderboard30d(b *testing.B) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	s := New(WithClock(clock.Now), WithBudgetLookup(func(string) *BudgetInfo { return nil }))
	s.Apply(testConfig(b.TempDir(), nil))
	seedSyntheticMonth(b, s, clock.Now())
	values, _ := url.ParseQuery("from=2026-11-01T12:00:00Z&to=2026-12-01T12:00:00Z&group_by=key")
	q, err := ParseQuery(KindLeaderboard, values, clock.Now())
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.cache.clear()
		if _, err := s.Leaderboard(q); err != nil {
			b.Fatal(err)
		}
	}
}
