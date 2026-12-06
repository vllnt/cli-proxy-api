package usagestats

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// importChunkLines is how many lines one import write transaction covers.
const importChunkLines = 5000

const maxImportLine = 4 << 20

// ImportSummary is printed after a backfill.
type ImportSummary struct {
	Read              int
	Imported          int
	SkippedAfterUntil int
	Invalid           int
	From              string
	Until             string
}

// JSON renders the summary line printed by the CLI.
func (s ImportSummary) JSON() ([]byte, error) {
	doc := ojson.NewDocString("{}")
	for _, f := range []struct {
		path  string
		value any
	}{
		{"read", s.Read}, {"imported", s.Imported}, {"skipped_after_until", s.SkippedAfterUntil},
		{"invalid", s.Invalid}, {"from", s.From}, {"until", s.Until},
	} {
		if err := doc.Set(f.path, f.value); err != nil {
			return nil, fmt.Errorf("usage-stats import: encode summary: %w", err)
		}
	}
	return doc.Bytes(), nil
}

// rawLine reads the fields of one raw usage event. A field of the wrong JSON type makes the line invalid.
type rawLine struct {
	root  ojson.Result
	valid bool
}

func (l *rawLine) str(name string) string {
	v := l.root.Get(name)
	switch v.Type {
	case ojson.String:
		return v.String()
	case ojson.Null:
		return ""
	}
	l.valid = false
	return ""
}

// integer parses the field's raw number text, so fractions, exponents and int64 overflow are invalid
// instead of being rounded through a float.
func (l *rawLine) integer(name string) int64 {
	v := l.root.Get(name)
	switch v.Type {
	case ojson.Null:
		return 0
	case ojson.Number:
		if n, err := strconv.ParseInt(v.Raw, 10, 64); err == nil {
			return n
		}
	}
	l.valid = false
	return 0
}

func (l *rawLine) boolean(name string) bool {
	v := l.root.Get(name)
	switch v.Type {
	case ojson.True:
		return true
	case ojson.False, ojson.Null:
		return false
	}
	l.valid = false
	return false
}

// eventFromLine parses one line. It builds a Detail from the raw token fields without a breakdown,
// so normalizeEvent rebuilds the breakdown exactly as live ingestion does for such a record.
func eventFromLine(raw []byte) (Event, bool) {
	if !ojson.ValidBytes(raw) {
		return Event{}, false
	}
	l := &rawLine{root: ojson.ParseBytes(raw), valid: true}
	if !l.root.IsObject() {
		return Event{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(l.str("ts")))
	if err != nil {
		return Event{}, false
	}
	keyID := strings.TrimSpace(l.str("key_id"))
	ev := Event{
		TS:           ts.UTC(),
		KeyID:        keyID,
		Model:        l.str("model"),
		Provider:     l.str("provider"),
		ExecutorType: l.str("executor_type"),
		Effort:       l.str("reasoning_effort"),
		Failed:       l.boolean("failed"),
		Detail: coreusage.Detail{
			InputTokens:         l.integer("input_tokens"),
			OutputTokens:        l.integer("output_tokens"),
			ReasoningTokens:     l.integer("reasoning_tokens"),
			CachedTokens:        l.integer("cached_tokens"),
			CacheReadTokens:     l.integer("cache_read_tokens"),
			CacheCreationTokens: l.integer("cache_creation_tokens"),
			TotalTokens:         l.integer("total_tokens"),
		},
	}
	if !l.valid || !ValidKeyID(keyID) {
		return Event{}, false
	}
	return ev, true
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
	if until.Nanosecond() != 0 || until.Unix()%int64(G5m.Step()/time.Second) != 0 {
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
