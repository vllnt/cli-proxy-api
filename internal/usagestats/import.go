package usagestats

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// importChunkLines is how many lines one import write transaction covers.
const importChunkLines = 5000

const maxImportLine = 4 << 20

// ImportSummary is printed after a backfill.
type ImportSummary struct {
	Read              int    `json:"read"`
	Imported          int    `json:"imported"`
	SkippedAfterUntil int    `json:"skipped_after_until"`
	Invalid           int    `json:"invalid"`
	From              string `json:"from"`
	Until             string `json:"until"`
}

// importLine is one raw usage event as the usage queue emits it.
type importLine struct {
	TS                  string `json:"ts"`
	KeyID               string `json:"key_id"`
	Model               string `json:"model"`
	Provider            string `json:"provider"`
	ExecutorType        string `json:"executor_type"`
	ReasoningEffort     string `json:"reasoning_effort"`
	Failed              bool   `json:"failed"`
	InputTokens         int64  `json:"input_tokens"`
	OutputTokens        int64  `json:"output_tokens"`
	ReasoningTokens     int64  `json:"reasoning_tokens"`
	CachedTokens        int64  `json:"cached_tokens"`
	CacheReadTokens     int64  `json:"cache_read_tokens"`
	CacheCreationTokens int64  `json:"cache_creation_tokens"`
	TotalTokens         int64  `json:"total_tokens"`
}

// eventFromLine parses one line. It builds a Detail from the raw token fields without a breakdown,
// so normalizeEvent rebuilds the breakdown exactly as live ingestion does for such a record.
func eventFromLine(raw []byte) (Event, bool) {
	var l importLine
	if err := json.Unmarshal(raw, &l); err != nil {
		return Event{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(l.TS))
	if err != nil {
		return Event{}, false
	}
	keyID := strings.TrimSpace(l.KeyID)
	if !ValidKeyID(keyID) {
		return Event{}, false
	}
	return Event{
		TS:           ts.UTC(),
		KeyID:        keyID,
		Model:        l.Model,
		Provider:     l.Provider,
		ExecutorType: l.ExecutorType,
		Effort:       l.ReasoningEffort,
		Failed:       l.Failed,
		Detail: coreusage.Detail{
			InputTokens:         l.InputTokens,
			OutputTokens:        l.OutputTokens,
			ReasoningTokens:     l.ReasoningTokens,
			CachedTokens:        l.CachedTokens,
			CacheReadTokens:     l.CacheReadTokens,
			CacheCreationTokens: l.CacheCreationTokens,
			TotalTokens:         l.TotalTokens,
		},
	}, true
}

// forEachLine calls fn for every non-empty line of the file.
func forEachLine(path string, fn func(line []byte) error) (err error) {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("usage-stats import: %w", err)
	}
	defer func() {
		if errClose := f.Close(); errClose != nil && err == nil {
			err = errClose
		}
	}()
	return scanLines(f, fn)
}

func scanLines(r io.Reader, fn func(line []byte) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxImportLine)
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		if err := fn(line); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("usage-stats import: read: %w", err)
	}
	return nil
}

// Import replaces the store's history before until with the events of the JSONL file at path.
//
// Let F be UTC midnight at or before the earliest valid event before until. One transaction removes
// the 5m buckets of [floor_day(until), until) from their parents, deletes every bucket in
// [F, floor_day(until)) and stores import_until; then the events in [F, until) are added in chunks.
// Running it again with the same file and until gives the same result.
func Import(store *Store, path string, until, now time.Time, retention [numGranularities]time.Duration) (ImportSummary, error) {
	var sum ImportSummary
	until = until.UTC()
	if until.IsZero() {
		return sum, fmt.Errorf("usage-stats import: --usage-stats-import-until is required")
	}
	if until.Unix()%int64(G5m.Step()/time.Second) != 0 {
		return sum, fmt.Errorf("usage-stats import: until must be aligned to 5 minutes")
	}
	if until.After(now) {
		return sum, fmt.Errorf("usage-stats import: until must not be in the future")
	}
	if r := retention[G5m]; r > 0 && G1d.Floor(until.Unix()) < now.Add(-r).Unix() {
		return sum, fmt.Errorf("usage-stats import: until is older than the 5m retention; its day can no longer be replaced exactly")
	}
	sum.Until = formatTime(until)

	// Pass 1: count lines and find the earliest valid event before until.
	earliest := until.Unix()
	err := forEachLine(path, func(line []byte) error {
		sum.Read++
		ev, ok := eventFromLine(line)
		switch {
		case !ok:
			sum.Invalid++
		case !ev.TS.Before(until):
			sum.SkippedAfterUntil++
		case ev.TS.Unix() < earliest:
			earliest = ev.TS.Unix()
		}
		return nil
	})
	if err != nil {
		return sum, err
	}
	from := G1d.Floor(earliest)
	sum.From = formatTime(time.Unix(from, 0))

	if err = store.resetForImport(from, until.Unix()); err != nil {
		return sum, err
	}

	// Pass 2: add the events in [F, until) in chunks.
	var opts writeOpts
	for g := G5m; g < numGranularities; g++ {
		if r := retention[g]; r > 0 {
			opts.skipBefore[g] = now.Add(-r).Unix()
		}
	}
	chunk := make(map[cell]Counters)
	lines, imported := 0, 0
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		if _, errWrite := store.write(chunk, opts); errWrite != nil {
			return errWrite
		}
		sum.Imported += imported
		chunk, lines, imported = make(map[cell]Counters), 0, 0
		return nil
	}
	err = forEachLine(path, func(line []byte) error {
		ev, ok := eventFromLine(line)
		if ok && ev.TS.Before(until) {
			k, c := cellFor(ev)
			existing := chunk[k]
			existing.Add(c)
			chunk[k] = existing
			imported++
		}
		lines++
		if lines >= importChunkLines {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	return sum, err
}

// RunImport imports a backfill file into the store configured by cfg.
func RunImport(cfg *config.Config, path string, until time.Time) (ImportSummary, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	if err := cfg.ValidateUsageStats(); err != nil {
		return ImportSummary{}, err
	}
	u := cfg.UsageStats
	storeFile, err := ResolvePath(cfg)
	if err != nil {
		return ImportSummary{}, err
	}
	store := NewStore(storeFile)
	var retention [numGranularities]time.Duration
	retention[G5m], retention[G1h], retention[G1d] = u.EffectiveRetention()
	return Import(store, path, until, time.Now().UTC(), retention)
}
