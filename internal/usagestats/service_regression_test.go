package usagestats

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"go.etcd.io/bbolt"
)

// Repeated failed flushes must not grow pending past the cap: cells taken by a running flush count too.
func TestFailedFlushesStayWithinPendingCap(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	s := newTestService(t, clock, nil)
	s.hardCap = 2
	store := s.cfg.Load().store
	store.writeTimeout = 10 * time.Millisecond
	mustFlush(t, s) // creates the file
	holder, err := bbolt.Open(store.path, 0o600, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	at := clock.Now()
	ingest(s, record(credTeamA, "model-a", "", at, 1, 0), record(credTeamA, "model-b", "", at, 1, 0))
	arrivals := 0
	s.testHookAfterSwap = func() {
		arrivals++
		ingest(s, record(credCIBot, "model-new", "", at.Add(time.Duration(arrivals)*5*time.Minute), 1, 0))
	}
	for i := 0; i < 3; i++ {
		if err = s.Flush(); err == nil {
			t.Fatal("flush must fail while the file is held")
		}
		s.mu.Lock()
		pending, dropped := len(s.pending), s.dropped
		s.mu.Unlock()
		if pending != 2 || dropped != 1 {
			t.Fatalf("failed flush %d: pending = %d dropped = %d, want 2 and the 1 arrival", i+1, pending, dropped)
		}
	}
	s.testHookAfterSwap = nil
	if err = holder.Close(); err != nil {
		t.Fatal(err)
	}
	mustFlush(t, s)
	if got := levelTotals(t, store)[G1d]; got.Requests != 2 {
		t.Fatalf("requests = %d, want the 2 accepted ones", got.Requests)
	}
}

// Usage accepted before enabled: false is applied is still written on shutdown.
func TestDisablingKeepsAcceptedUsageForShutdown(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	dir := t.TempDir()
	s := New(WithClock(clock.Now))
	s.Apply(testConfig(dir, nil))
	ingest(s, record(credTeamA, "model-a", "", clock.Now(), 10, 0))
	s.Apply(testConfig(dir, func(u *config.UsageStatsConfig) {
		off := false
		u.Enabled = &off
	}))
	ingest(s, record(credTeamA, "model-a", "", clock.Now(), 10, 0)) // ignored: disabled
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.FlushOnShutdown(ctx)

	reader := New(WithClock(clock.Now))
	reader.Apply(testConfig(dir, nil))
	if got := levelTotals(t, reader.cfg.Load().store)[G1d]; got.Requests != 1 {
		t.Fatalf("requests = %d, want the 1 accepted before disabling", got.Requests)
	}
}
