package usagestats

import (
	"context"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"go.etcd.io/bbolt"
)

// Synthetic client credentials; their stored ids are HashedKeyID(...).
const (
	credTeamA = "fixture-credential-team-a"
	credCIBot = "fixture-credential-ci-bot"
	credBatch = "fixture-credential-batch-jobs"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(rfc string) *fakeClock {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		panic(err)
	}
	return &fakeClock{now: t}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func mustTime(t *testing.T, rfc string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func testConfig(dir string, mutate func(*config.UsageStatsConfig)) *config.Config {
	cfg := &config.Config{AuthDir: dir}
	cfg.APIKeyLabels = map[string]string{"team-a": credTeamA, "ci-bot": credCIBot}
	cfg.UsageStats.Prices = []config.UsageStatsPrice{
		{Model: "model-pro-*", Input: 3, Output: 15, CacheWrite: 3.75, CacheRead: 0.3},
		{Model: "model-*", Input: 1, Output: 2},
	}
	if mutate != nil {
		mutate(&cfg.UsageStats)
	}
	return cfg
}

func newTestService(t *testing.T, clock *fakeClock, mutate func(*config.UsageStatsConfig)) *Service {
	t.Helper()
	s := New(WithClock(clock.Now), WithBudgetLookup(func(string) *BudgetInfo { return nil }))
	s.Apply(testConfig(t.TempDir(), mutate))
	return s
}

// record builds a live usage record with a raw (breakdown-free) Claude-style detail.
func record(cred, model, effort string, at time.Time, input, output int64) coreusage.Record {
	return coreusage.Record{
		APIKey:          cred,
		Model:           model,
		Provider:        "claude",
		ExecutorType:    "ClaudeExecutor",
		ReasoningEffort: effort,
		RequestedAt:     at,
		Detail:          coreusage.Detail{InputTokens: input, OutputTokens: output, TotalTokens: input + output},
	}
}

func ingest(s *Service, records ...coreusage.Record) {
	for _, r := range records {
		s.HandleUsage(context.Background(), r)
	}
}

func mustFlush(t *testing.T, s *Service) {
	t.Helper()
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
}

func query(t *testing.T, kind string, now time.Time, params string) Query {
	t.Helper()
	values, err := url.ParseQuery(params)
	if err != nil {
		t.Fatal(err)
	}
	q, err := ParseQuery(kind, values, now)
	if err != nil {
		t.Fatalf("ParseQuery(%s, %q) error = %v", kind, params, err)
	}
	return q
}

func summary(t *testing.T, s *Service, params string) *SummaryResponse {
	t.Helper()
	s.cache.clear()
	out, err := s.Summary(query(t, KindSummary, s.now(), params))
	if err != nil {
		t.Fatalf("Summary() error = %v", err)
	}
	return out
}

func timeseries(t *testing.T, s *Service, params string) *TimeseriesResponse {
	t.Helper()
	s.cache.clear()
	out, err := s.Timeseries(query(t, KindTimeseries, s.now(), params))
	if err != nil {
		t.Fatalf("Timeseries() error = %v", err)
	}
	return out
}

func leaderboard(t *testing.T, s *Service, params string) *LeaderboardResponse {
	t.Helper()
	s.cache.clear()
	out, err := s.Leaderboard(query(t, KindLeaderboard, s.now(), params))
	if err != nil {
		t.Fatalf("Leaderboard() error = %v", err)
	}
	return out
}

// levelTotals sums the stored counters of each level over the whole store.
func levelTotals(t *testing.T, store *Store) [numGranularities]Counters {
	t.Helper()
	var out [numGranularities]Counters
	err := store.read(func(tx *bbolt.Tx) error {
		for g := G5m; g < numGranularities; g++ {
			scanLevel(tx, g, 0, 1<<62, func(_ int64, _ [4][]byte, c *Counters) { out[g].Add(*c) })
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// storedCells returns every stored cell of level g keyed by its encoded key.
func storedCells(t *testing.T, store *Store, g Granularity) map[string]Counters {
	t.Helper()
	out := make(map[string]Counters)
	err := store.read(func(tx *bbolt.Tx) error {
		if tx == nil {
			return nil
		}
		scanBucket(tx.Bucket(granularityInfo[g].bucket), 0, 1<<62, func(_ int64, _ [4][]byte, k []byte, c *Counters) {
			out[string(k)] = *c
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func storePath(s *Service) string { return filepath.Clean(s.cfg.Load().store.path) }

// scanLevel calls fn for every stored cell of level g whose bucket start is in [from, to).
func scanLevel(tx *bbolt.Tx, g Granularity, from, to int64, fn func(start int64, parts [4][]byte, c *Counters)) {
	if tx == nil {
		return
	}
	scanBucket(tx.Bucket(granularityInfo[g].bucket), from, to, func(start int64, parts [4][]byte, _ []byte, c *Counters) {
		fn(start, parts, c)
	})
}
