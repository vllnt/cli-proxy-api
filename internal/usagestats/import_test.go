package usagestats

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func defaultRetention() [numGranularities]time.Duration {
	var r [numGranularities]time.Duration
	r[G5m], r[G1h], r[G1d] = (config.UsageStatsConfig{}).EffectiveRetention()
	return r
}

func importLineJSON(ts, keyID, model string, input, output int64) string {
	return fmt.Sprintf(`{"ts":%q,"key_id":%q,"model":%q,"provider":"claude","executor_type":"ClaudeExecutor","reasoning_effort":"","failed":false,"input_tokens":%d,"output_tokens":%d,"reasoning_tokens":0,"cached_tokens":0,"cache_read_tokens":0,"cache_creation_tokens":0,"total_tokens":%d}`,
		ts, keyID, model, input, output, input+output)
}

func writeLines(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backfill.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImportLineAndLiveRecordStoreIdenticalCounters(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	at := "2026-12-01T11:02:03Z"
	line := fmt.Sprintf(`{"ts":%q,"key_id":%q,"model":"model-pro-1","provider":"codex","executor_type":"CodexExecutor","reasoning_effort":"High","failed":true,"input_tokens":100,"output_tokens":40,"reasoning_tokens":10,"cached_tokens":30,"cache_read_tokens":30,"cache_creation_tokens":0,"total_tokens":140}`,
		at, HashedKeyID(credTeamA))
	live := coreusage.Record{
		APIKey: credTeamA, Model: "model-pro-1", Provider: "codex", ExecutorType: "CodexExecutor",
		ReasoningEffort: "High", RequestedAt: mustTime(t, at), Fail: coreusage.Failure{StatusCode: 500},
		Detail: coreusage.Detail{InputTokens: 100, OutputTokens: 40, ReasoningTokens: 10, CachedTokens: 30, CacheReadTokens: 30, TotalTokens: 140},
	}

	ev, ok := eventFromLine([]byte(line))
	if !ok {
		t.Fatal("line must parse")
	}
	lineCell, lineCounters := cellFor(ev)
	liveCell, liveCounters := cellFor(eventFromRecord(context.Background(), live))
	if lineCell != liveCell || lineCounters != liveCounters {
		t.Fatalf("line %+v %+v != live %+v %+v", lineCell, lineCounters, liveCell, liveCounters)
	}
	if lineCounters.CacheReadTokens != 30 || lineCounters.InputTokens != 70 || lineCounters.ReasoningTokens != 10 || lineCounters.Failed != 1 {
		t.Fatalf("subset semantics not applied: %+v", lineCounters)
	}

	// Through the stores: one imported, one live, same stored cells at every level.
	imported := NewStore(filepath.Join(t.TempDir(), "imported.db"))
	if _, err := Import(imported, writeLines(t, line), mustTime(t, "2026-12-01T11:05:00Z"), clock.Now(), defaultRetention()); err != nil {
		t.Fatal(err)
	}
	s := newTestService(t, clock, nil)
	ingest(s, live)
	mustFlush(t, s)
	for g := G5m; g < numGranularities; g++ {
		if a, b := storedCells(t, imported, g), storedCells(t, s.cfg.Load().store, g); !reflect.DeepEqual(a, b) {
			t.Fatalf("%s: imported %v != live %v", g, a, b)
		}
	}
}

func TestImportReplacesHistoryBeforeUntilAndIsIdempotent(t *testing.T) {
	clock := newFakeClock("2026-12-01T12:00:00Z")
	s := newTestService(t, clock, nil)
	ingest(s,
		record(credTeamA, "model-a", "", mustTime(t, "2026-11-29T10:00:00Z"), 1, 0),  // before F: kept
		record(credTeamA, "model-a", "", mustTime(t, "2026-11-30T10:00:00Z"), 10, 0), // in [F, day(T)): replaced
		record(credTeamA, "model-a", "", mustTime(t, "2026-12-01T09:00:00Z"), 20, 0), // in [day(T), T): replaced
		record(credTeamA, "model-a", "", mustTime(t, "2026-12-01T11:10:00Z"), 40, 0), // after T: kept
	)
	mustFlush(t, s)

	teamA := HashedKeyID(credTeamA)
	path := writeLines(t,
		importLineJSON("2026-11-30T09:00:00Z", teamA, "model-a", 100, 0),
		importLineJSON("2026-12-01T08:00:00Z", teamA, "model-a", 200, 0),
		importLineJSON("2026-12-01T10:55:00Z", "unknown-0a1b2c", "model-a", 400, 0),
		importLineJSON("2026-12-01T11:00:00Z", teamA, "model-a", 800, 0), // ts >= T: skipped
		`{"ts":"not-a-time","key_id":"team-a"}`,
		importLineJSON("2026-12-01T08:00:00Z", "bad key/id", "model-a", 1600, 0),
		"",
	)
	until := mustTime(t, "2026-12-01T11:00:00Z")
	store := NewStore(storePath(s))
	for run := 0; run < 2; run++ {
		sum, err := Import(store, path, until, clock.Now(), defaultRetention())
		if err != nil {
			t.Fatalf("run %d: Import() error = %v", run, err)
		}
		want := ImportSummary{Read: 6, Imported: 3, SkippedAfterUntil: 1, Invalid: 2, From: "2026-11-30T00:00:00Z", Until: "2026-12-01T11:00:00Z"}
		if sum != want {
			t.Fatalf("run %d: summary = %+v, want %+v", run, sum, want)
		}
		if sum.Imported != sum.Read-sum.SkippedAfterUntil-sum.Invalid {
			t.Fatalf("imported must equal read - skipped - invalid")
		}
		totals := levelTotals(t, store)
		for g := G5m; g < numGranularities; g++ {
			// kept: 1 (11-29) + 40 (after T); imported: 100 + 200 + 400.
			if totals[g].Requests != 5 || totals[g].InputTokens != 741 {
				t.Fatalf("run %d: %s totals = %+v, want 5 requests / 741 input", run, g, totals[g])
			}
		}
		hours := storedCells(t, store, G1h)
		if c := hours[string(encodeKey(mustTime(t, "2026-12-01T11:00:00Z").Unix(), Dims{KeyID: teamA, Model: "model-a", Provider: "claude", Effort: UnsetEffort}))]; c.InputTokens != 40 {
			t.Fatalf("run %d: the 11:00 hour must keep only the live data after T, got %+v", run, c)
		}
	}

	// Imported range is queryable and matches the raw count.
	out := summary(t, s, "from=2026-11-30T00:00:00Z&to=2026-12-01T11:00:00Z&granularity=1h")
	if out.Totals.Requests != 3 || out.Coverage.ImportUntil == nil || *out.Coverage.ImportUntil != "2026-12-01T11:00:00Z" {
		t.Fatalf("backfill range requests = %d coverage = %+v", out.Totals.Requests, out.Coverage)
	}

	// A stream that straddled T finishes after the import: it is dropped, at flush or at ingest.
	ingest(s, record(credTeamA, "model-a", "", mustTime(t, "2026-12-01T10:58:00Z"), 3200, 0))
	mustFlush(t, s)
	ingest(s,
		record(credTeamA, "model-a", "", mustTime(t, "2026-12-01T10:59:00Z"), 6400, 0),
		record(credTeamA, "model-a", "", mustTime(t, "2026-12-01T11:20:00Z"), 80, 0),
	)
	if s.pendingCount() != 1 {
		t.Fatalf("pending = %d, want only the record after T", s.pendingCount())
	}
	mustFlush(t, s)
	if got := levelTotals(t, store)[G1d]; got.Requests != 6 || got.InputTokens != 821 {
		t.Fatalf("after straddle = %+v, want 6 requests / 821 input", got)
	}
}

func TestImportValidatesUntil(t *testing.T) {
	now := mustTime(t, "2026-12-01T12:00:00Z")
	store := NewStore(filepath.Join(t.TempDir(), "s.db"))
	path := writeLines(t, importLineJSON("2026-12-01T08:00:00Z", "team-a", "model-a", 1, 1))
	for name, until := range map[string]time.Time{
		"missing":        {},
		"not aligned":    mustTime(t, "2026-12-01T11:02:00Z"),
		"future":         mustTime(t, "2026-12-01T12:05:00Z"),
		"past retention": mustTime(t, "2026-11-20T00:00:00Z"),
	} {
		if _, err := Import(store, path, until, now, defaultRetention()); err == nil {
			t.Errorf("%s: Import() must fail", name)
		}
	}
	if _, err := os.Stat(store.path); !os.IsNotExist(err) {
		t.Fatal("a rejected import must not create the store")
	}
	if _, err := Import(store, filepath.Join(t.TempDir(), "absent.jsonl"), mustTime(t, "2026-12-01T11:00:00Z"), now, defaultRetention()); err == nil {
		t.Fatal("a missing file must fail")
	}
}

func TestValidKeyID(t *testing.T) {
	for id, want := range map[string]bool{
		"team-a": true, "key-0a1b2c3d": true, "no-key": true, "unknown-0a1b2c": true, "a.b_c": true,
		"": false, "-lead": false, "has space": false, "slash/id": false, strings.Repeat("a", 65): false,
	} {
		if ValidKeyID(id) != want {
			t.Errorf("ValidKeyID(%q) = %v, want %v", id, !want, want)
		}
	}
}

func TestRunImportUsesConfiguredStore(t *testing.T) {
	cfg := &config.Config{AuthDir: t.TempDir()}
	until := time.Unix(G5m.Floor(time.Now().Add(-10*time.Minute).Unix()), 0).UTC()
	path := writeLines(t, importLineJSON(formatTime(until.Add(-time.Hour)), "team-a", "model-a", 10, 5))
	sum, err := RunImport(cfg, path, until)
	if err != nil {
		t.Fatalf("RunImport() error = %v", err)
	}
	if sum.Read != 1 || sum.Imported != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	storeFile, err := ResolvePath(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := levelTotals(t, NewStore(storeFile))[G1d]; got.Requests != 1 || got.TotalTokens != 15 {
		t.Fatalf("stored = %+v", got)
	}
}
