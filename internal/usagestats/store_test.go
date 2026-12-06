package usagestats

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"go.etcd.io/bbolt"
)

func TestGranularityFloorIsUTCAligned(t *testing.T) {
	at := mustTime(t, "2026-12-01T13:47:59Z").Unix()
	for _, tc := range []struct {
		g    Granularity
		want string
	}{
		{G5m, "2026-12-01T13:45:00Z"},
		{G1h, "2026-12-01T13:00:00Z"},
		{G1d, "2026-12-01T00:00:00Z"},
	} {
		if got := formatTime(time.Unix(tc.g.Floor(at), 0)); got != tc.want {
			t.Errorf("%s.Floor = %s, want %s", tc.g, got, tc.want)
		}
	}
	// A non-UTC timestamp lands in the UTC bucket.
	paris := time.FixedZone("UTC+1", 3600)
	local := time.Date(2026, 12, 2, 0, 30, 0, 0, paris) // 2026-12-01T23:30Z
	if got := formatTime(time.Unix(G1d.Floor(local.Unix()), 0)); got != "2026-12-01T00:00:00Z" {
		t.Errorf("day bucket of a UTC+1 time = %s", got)
	}
	if G5m.Floor(-1) != -300 {
		t.Errorf("Floor must round negative times down")
	}
	for _, name := range []string{"5m", "1h", "1d"} {
		if g, ok := ParseGranularity(name); !ok || g.String() != name {
			t.Errorf("ParseGranularity(%q) = %v %v", name, g, ok)
		}
	}
	if _, ok := ParseGranularity("1w"); ok {
		t.Error("1w must not parse")
	}
}

func TestKeyEncodingRoundTripAndTimeOrder(t *testing.T) {
	d := Dims{KeyID: "key-0a1b2c3d", Model: "model-pro-2", Provider: "claude", Effort: "high"}
	k := encodeKey(1_800_000_000, d)
	start, parts, ok := splitKey(k)
	if !ok || start != 1_800_000_000 || string(parts[0]) != d.KeyID || string(parts[1]) != d.Model ||
		string(parts[2]) != d.Provider || string(parts[3]) != d.Effort {
		t.Fatalf("splitKey = %d %q %v", start, parts, ok)
	}
	later := encodeKey(1_800_000_300, Dims{KeyID: "a"})
	if bytes.Compare(k, later) >= 0 {
		t.Fatal("keys must sort by bucket start first")
	}
	var c Counters
	want := Counters{Requests: 3, Failed: 1, InputTokens: 1 << 40, TotalTokens: 7}
	if !decodeCounters(encodeCounters(want), &c) || c != want {
		t.Fatalf("counters round trip = %+v", c)
	}
}

func TestFlushDerivesParentsAndAddsAcrossFlushes(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	s := newTestService(t, clock, nil)
	base := mustTime(t, "2026-12-01T10:01:00Z")
	ingest(s,
		record(credTeamA, "model-pro-1", "high", base, 100, 10),
		record(credTeamA, "model-pro-1", "high", base.Add(6*time.Minute), 200, 20),
		record(credCIBot, "model-lite", "", base.Add(70*time.Minute), 5, 5),
	)
	mustFlush(t, s)
	ingest(s, record(credTeamA, "model-pro-1", "HIGH", base, 1, 1))
	mustFlush(t, s)

	totals := levelTotals(t, s.cfg.Load().store)
	want := Counters{Requests: 4, InputTokens: 306, OutputTokens: 36, TotalTokens: 342}
	for g := G5m; g < numGranularities; g++ {
		if totals[g] != want {
			t.Errorf("%s totals = %+v, want %+v", g, totals[g], want)
		}
	}
	if n := len(storedCells(t, s.cfg.Load().store, G5m)); n != 3 {
		t.Errorf("5m cells = %d, want 3 (two 5m buckets for team-a, one for ci-bot)", n)
	}
	if n := len(storedCells(t, s.cfg.Load().store, G1h)); n != 2 {
		t.Errorf("1h cells = %d, want 2", n)
	}
	if s.pendingCount() != 0 {
		t.Error("pending must be empty after a successful flush")
	}
}

func TestFailedFlushKeepsDeltasAndRetries(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	s := newTestService(t, clock, nil)
	store := s.cfg.Load().store
	store.writeTimeout = 20 * time.Millisecond
	mustFlush(t, s) // creates the file

	holder, err := bbolt.Open(store.path, 0o600, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ingest(s, record(credTeamA, "model-pro-1", "", clock.Now(), 10, 1))
	if err = s.Flush(); !errors.Is(err, ErrStoreBusy) {
		t.Fatalf("Flush() with a held file = %v, want ErrStoreBusy", err)
	}
	ingest(s, record(credTeamA, "model-pro-1", "", clock.Now(), 10, 1))
	if err = holder.Close(); err != nil {
		t.Fatal(err)
	}
	mustFlush(t, s)
	if got := levelTotals(t, store)[G1d]; got.Requests != 2 || got.TotalTokens != 22 {
		t.Fatalf("after retry totals = %+v, want 2 requests, 22 tokens", got)
	}
}

func TestPendingCapDropsInsteadOfGrowing(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	s := newTestService(t, clock, nil)
	s.softCap, s.hardCap = 1, 2
	at := clock.Now()
	ingest(s,
		record(credTeamA, "model-a", "", at, 1, 1),
		record(credTeamA, "model-b", "", at, 1, 1),
		record(credTeamA, "model-c", "", at, 1, 1), // new cell beyond the cap: dropped
		record(credTeamA, "model-a", "", at, 1, 1), // existing cell: still counted
	)
	if s.pendingCount() != 2 {
		t.Fatalf("pending = %d, want 2", s.pendingCount())
	}
	select {
	case <-s.kick:
	default:
		t.Fatal("reaching the soft cap must request an early flush")
	}
	mustFlush(t, s)
	if got := levelTotals(t, s.cfg.Load().store)[G1d]; got.Requests != 3 {
		t.Fatalf("requests = %d, want 3", got.Requests)
	}
}

func TestPruneDeletesExpiredBucketsHourly(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	s := newTestService(t, clock, func(u *config.UsageStatsConfig) {
		u.Retention = config.UsageStatsRetention{FiveMinute: "2h", Hourly: "48h", Daily: "0"}
	})
	ingest(s, record(credTeamA, "model-a", "", clock.Now(), 1, 1))
	mustFlush(t, s)
	store := s.cfg.Load().store

	clock.Add(3 * time.Hour) // the 5m bucket is past its 2h retention and the last prune is over an hour old
	mustFlush(t, s)
	if n := len(storedCells(t, store, G5m)); n != 0 {
		t.Fatalf("5m cells after prune = %d, want 0", n)
	}
	if n := len(storedCells(t, store, G1h)); n != 1 {
		t.Fatalf("1h cells = %d, want 1 (still retained)", n)
	}
	clock.Add(72 * time.Hour)
	mustFlush(t, s)
	if n := len(storedCells(t, store, G1h)); n != 0 {
		t.Fatalf("1h cells after prune = %d, want 0", n)
	}
	if n := len(storedCells(t, store, G1d)); n != 1 {
		t.Fatalf("1d cells = %d, want 1 (daily retention 0 keeps forever)", n)
	}
}

func TestTwoStoresFlushConcurrentlyToOneFile(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	dir := t.TempDir()
	newSvc := func() *Service {
		s := New(WithClock(clock.Now))
		s.Apply(testConfig(dir, nil))
		s.cfg.Load().store.writeTimeout = 5 * time.Second
		return s
	}
	a, b := newSvc(), newSvc()
	if a.cfg.Load().store == b.cfg.Load().store || storePath(a) != storePath(b) {
		t.Fatal("the two services must be independent stores on one file")
	}
	const perWorker = 400
	var wg sync.WaitGroup
	for _, svc := range []*Service{a, b} {
		for w := 0; w < 3; w++ {
			wg.Add(1)
			go func(svc *Service, w int) {
				defer wg.Done()
				for i := 0; i < perWorker; i++ {
					at := clock.Now().Add(-time.Duration(i%50) * 5 * time.Minute)
					svc.HandleUsage(context.Background(), record(credTeamA, "model-a", "", at, 3, 2))
					if i%97 == 0 {
						if err := svc.Flush(); err != nil && !errors.Is(err, ErrStoreBusy) {
							t.Errorf("Flush() error = %v", err)
						}
					}
				}
			}(svc, w)
		}
	}
	wg.Wait()
	for _, svc := range []*Service{a, b} {
		for svc.pendingCount() > 0 {
			if err := svc.Flush(); err != nil && !errors.Is(err, ErrStoreBusy) {
				t.Fatal(err)
			}
		}
	}
	want := Counters{Requests: 6 * perWorker, InputTokens: 18 * perWorker, OutputTokens: 12 * perWorker, TotalTokens: 30 * perWorker}
	totals := levelTotals(t, a.cfg.Load().store)
	for g := G5m; g < numGranularities; g++ {
		if totals[g] != want {
			t.Errorf("%s totals = %+v, want %+v", g, totals[g], want)
		}
	}
}

func TestReadOfMissingFileIsEmpty(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "absent.db"))
	called := false
	if err := store.read(func(tx *bbolt.Tx) error {
		called = tx == nil
		return nil
	}); err != nil || !called {
		t.Fatalf("read of a missing file: err=%v nil-tx=%v", err, called)
	}
}

func TestNormalizeEventFallbacksAndFailedRule(t *testing.T) {
	dims, c := normalizeEvent(Event{TS: time.Unix(0, 0)})
	if dims != (Dims{KeyID: NoKeyID, Model: UnknownValue, Provider: UnknownValue, Effort: UnsetEffort}) || c.Requests != 1 {
		t.Fatalf("fallbacks = %+v %+v", dims, c)
	}
	ev := eventFromRecord(context.Background(), coreusage.Record{
		APIKey: credBatch, Model: "model-a", Fail: coreusage.Failure{StatusCode: 502}, RequestedAt: time.Unix(10, 0),
	})
	if !ev.Failed || ev.KeyID != HashedKeyID(credBatch) || ev.KeyID == credBatch {
		t.Fatalf("event = %+v", ev)
	}
	if len(ev.KeyID) != len("key-")+8 {
		t.Fatalf("key id %q must be key- plus 8 hex digits", ev.KeyID)
	}
	ctx := coreusage.WithReasoningEffort(context.Background(), "Medium")
	if _, c := normalizeEvent(eventFromRecord(ctx, coreusage.Record{RequestedAt: time.Unix(10, 0)})); c.Failed != 0 {
		t.Fatal("a record without failure must not count as failed")
	}
	if d, _ := normalizeEvent(eventFromRecord(ctx, coreusage.Record{RequestedAt: time.Unix(10, 0)})); d.Effort != "medium" {
		t.Fatalf("context effort = %q, want medium", d.Effort)
	}
	// Inconsistent tokens: the canonical breakdown keeps the total as unclassified; the request counts.
	_, bad := normalizeEvent(Event{Provider: "claude", Detail: coreusage.Detail{InputTokens: 10, OutputTokens: 10, TotalTokens: 5}})
	if bad.Requests != 1 || bad.TotalTokens != 5 || bad.UnclassifiedTokens != 5 || bad.InputTokens != 0 {
		t.Fatalf("inconsistent breakdown counters = %+v", bad)
	}
	// A valid executor-supplied breakdown is kept as is.
	supplied := coreusage.NewIndependentTokenBreakdown(7, 3, 2, 4, 1, 17)
	_, kept := normalizeEvent(Event{Provider: "unknown", Detail: coreusage.Detail{TokenBreakdown: supplied, TotalTokens: 17}})
	if kept.InputTokens != 7 || kept.CacheReadTokens != 3 || kept.CacheWriteTokens != 2 || kept.OutputTokens != 5 ||
		kept.ReasoningTokens != 1 || kept.TotalTokens != 17 {
		t.Fatalf("supplied breakdown counters = %+v", kept)
	}
}
