package usagestats

import (
	"context"
	"os"
	"sync"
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

// Shutdown must not return while a flush holds accepted cells: if that flush fails, its cells come back
// to pending after shutdown would have returned, and are lost.
func TestShutdownWaitsForAFlushInFlight(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	dir := t.TempDir()
	s := New(WithClock(clock.Now))
	s.Apply(testConfig(dir, nil))
	store := s.cfg.Load().store
	store.writeTimeout = 10 * time.Millisecond
	mustFlush(t, s) // creates the file
	holder, err := bbolt.Open(store.path, 0o600, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	var holderOnce sync.Once
	closeHolder := func() {
		holderOnce.Do(func() {
			if errClose := holder.Close(); errClose != nil {
				t.Error(errClose)
			}
		})
	}
	defer closeHolder()

	ingest(s, record(credTeamA, "model-a", "", clock.Now(), 10, 0))
	s.Apply(testConfig(dir, func(u *config.UsageStatsConfig) {
		off := false
		u.Enabled = &off
	}))

	// A flush takes the cell and parks until shutdown has started.
	swapped, release := make(chan struct{}), make(chan struct{})
	var hookOnce, releaseOnce sync.Once
	s.testHookAfterSwap = func() { hookOnce.Do(func() { close(swapped); <-release }) }
	inflight := make(chan error, 1)
	go func() {
		err := s.Flush()
		closeHolder() // the store frees up once the in-flight flush has failed
		inflight <- err
	}()
	<-swapped
	s.runMu.Lock()
	s.stopRun = func() { releaseOnce.Do(func() { close(release) }) } // shutdown has passed its entry checks
	s.runMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.FlushOnShutdown(ctx)
	releaseOnce.Do(func() { close(release) })
	if errFlush := <-inflight; errFlush == nil {
		t.Fatal("the in-flight flush must fail while the file is held")
	}
	closeHolder()
	if got := levelTotals(t, store)[G1d]; got.Requests != 1 {
		t.Fatalf("requests = %d, want the accepted one written by shutdown", got.Requests)
	}
}

// The whole shutdown drain has one deadline, store open waits included: the drain budget, or the
// caller's deadline when that is earlier. The store's own open timeout (1s) must not apply per attempt.
func TestShutdownDrainHasOneDeadline(t *testing.T) {
	for _, tc := range []struct {
		name        string
		budget, ctx time.Duration
	}{
		{name: "drain budget", budget: 150 * time.Millisecond, ctx: 3 * time.Second},
		{name: "earlier caller deadline", budget: shutdownDrainBudget, ctx: 150 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock("2026-12-01T12:00:00Z")
			s := newTestService(t, clock, nil)
			store := s.cfg.Load().store
			mustFlush(t, s)
			holder, err := bbolt.Open(store.path, 0o600, &bbolt.Options{Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if errClose := holder.Close(); errClose != nil {
					t.Error(errClose)
				}
			}()
			ingest(s, record(credTeamA, "model-a", "", clock.Now(), 10, 0))
			s.shutdownBudget = tc.budget
			s.shutdownRetryWait = func(context.Context, time.Time) {}
			ctx, cancel := context.WithTimeout(context.Background(), tc.ctx)
			defer cancel()
			began := time.Now()
			s.FlushOnShutdown(ctx)
			if elapsed := time.Since(began); elapsed >= 600*time.Millisecond {
				t.Fatalf("shutdown took %s; its deadline was about 150ms", elapsed)
			}
			if n := s.pendingCount(); n != 1 {
				t.Fatalf("pending = %d, want the cell kept for the drop count", n)
			}
		})
	}
}

// A config applied while another Apply is publishing must leave the active config and the store that
// accepted usage drains to in agreement.
func TestApplyKeepsConfigAndDrainTogether(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	dirX, dirY := t.TempDir(), t.TempDir()
	s := New(WithClock(clock.Now))
	done := false
	s.testHookApplied = func() {
		if !done {
			done = true
			s.Apply(testConfig(dirY, nil)) // lands right after X is published
		}
	}
	s.Apply(testConfig(dirX, nil))
	s.testHookApplied = nil
	storeY := s.cfg.Load().store
	ingest(s, record(credTeamA, "model-a", "", clock.Now(), 10, 0))
	s.Apply(testConfig(dirY, func(u *config.UsageStatsConfig) {
		off := false
		u.Enabled = &off
	}))
	mustFlush(t, s)

	pathX, err := ResolvePath(testConfig(dirX, nil))
	if err != nil {
		t.Fatal(err)
	}
	if storeY.path == pathX {
		t.Fatal("X and Y must use different files")
	}
	if got := levelTotals(t, storeY)[G1d]; got.Requests != 1 {
		t.Fatalf("active store requests = %d, want 1", got.Requests)
	}
	if _, errStat := os.Stat(pathX); errStat == nil {
		if got := levelTotals(t, NewStore(pathX))[G1d]; got.Requests != 0 {
			t.Fatalf("stale store requests = %d, want 0", got.Requests)
		}
	}
}
