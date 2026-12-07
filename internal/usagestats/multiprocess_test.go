package usagestats

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// Environment of a child process started by TestSeparateProcessesFlushToOneFile.
const (
	childDirEnv   = "USAGESTATS_TEST_CHILD_DIR"
	childCountEnv = "USAGESTATS_TEST_CHILD_COUNT"
)

const multiprocessNow = "2026-12-01T12:00:00Z"

// writeAndDrain ingests n records into a fresh service on dir and flushes until nothing is pending.
func writeAndDrain(dir string, n int) error {
	clock := newFakeClock(multiprocessNow)
	s := New(WithClock(clock.Now))
	s.Apply(testConfig(dir, nil))
	s.cfg.Load().store.writeTimeout = 10 * time.Second
	for i := 0; i < n; i++ {
		at := clock.Now().Add(-time.Duration(i%50) * 5 * time.Minute)
		ingest(s, record(credTeamA, "model-a", "", at, 3, 2))
		if i%50 == 49 {
			if err := s.Flush(); err != nil && !errors.Is(err, ErrStoreBusy) {
				return err
			}
		}
	}
	for attempt := 0; s.pendingCount() > 0; attempt++ {
		if attempt > 1000 {
			return fmt.Errorf("pending never drained")
		}
		if err := s.Flush(); err != nil && !errors.Is(err, ErrStoreBusy) {
			return err
		}
	}
	return nil
}

// TestSeparateProcessesFlushToOneFile runs real OS processes (blue/green or the importer next to the
// gateway) that share one bbolt file through short-lived opens; every record must be stored exactly once.
func TestSeparateProcessesFlushToOneFile(t *testing.T) {
	if dir := os.Getenv(childDirEnv); dir != "" {
		n, err := strconv.Atoi(os.Getenv(childCountEnv))
		if err != nil {
			t.Fatal(err)
		}
		if err := writeAndDrain(dir, n); err != nil {
			t.Fatal(err)
		}
		return
	}
	if testing.Short() {
		t.Skip("spawns processes")
	}
	dir := t.TempDir()
	const children, perChild, parentCount = 3, 600, 300
	cmds := make([]*exec.Cmd, 0, children)
	for i := 0; i < children; i++ {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSeparateProcessesFlushToOneFile$", "-test.count=1")
		cmd.Env = append(os.Environ(), childDirEnv+"="+dir, childCountEnv+"="+strconv.Itoa(perChild))
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	parentErr := writeAndDrain(dir, parentCount)
	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child %d: %v", i, err)
		}
	}
	if parentErr != nil {
		t.Fatal(parentErr)
	}

	reader := New(WithClock(newFakeClock(multiprocessNow).Now))
	reader.Apply(testConfig(dir, nil))
	total := int64(children*perChild + parentCount)
	want := Counters{Requests: total, InputTokens: 3 * total, OutputTokens: 2 * total, TotalTokens: 5 * total}
	totals := levelTotals(t, reader.cfg.Load().store)
	for g := G5m; g < numGranularities; g++ {
		if totals[g] != want {
			t.Errorf("%s totals = %+v, want %+v", g, totals[g], want)
		}
	}
}
