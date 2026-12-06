package usagestats

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.etcd.io/bbolt"
)

// Granularity is a bucket size.
type Granularity uint8

// Bucket granularities, finest first.
const (
	G5m Granularity = iota
	G1h
	G1d
	numGranularities
)

var granularityInfo = [numGranularities]struct {
	name   string
	step   int64 // seconds
	bucket []byte
}{
	{"5m", 300, []byte("c5m")},
	{"1h", 3600, []byte("c1h")},
	{"1d", 86400, []byte("c1d")},
}

// String returns the API name of g ("5m", "1h", "1d").
func (g Granularity) String() string { return granularityInfo[g].name }

// Step returns the bucket length.
func (g Granularity) Step() time.Duration {
	return time.Duration(granularityInfo[g].step) * time.Second
}

// Floor returns the start of the UTC-aligned bucket that contains unix second ts.
func (g Granularity) Floor(ts int64) int64 {
	step := granularityInfo[g].step
	r := ts % step
	if r < 0 {
		r += step
	}
	return ts - r
}

// ParseGranularity parses "5m", "1h" or "1d".
func ParseGranularity(s string) (Granularity, bool) {
	for g := G5m; g < numGranularities; g++ {
		if granularityInfo[g].name == s {
			return g, true
		}
	}
	return 0, false
}

var (
	metaBucket     = []byte("meta")
	liveSinceKey   = []byte("live_since")
	importUntilKey = []byte("import_until")
)

const (
	// writeOpenTimeout bounds how long a flush or import waits for another process's transaction.
	writeOpenTimeout = time.Second
	// readOpenTimeout bounds how long an API read waits; on timeout it serves a cached response.
	readOpenTimeout = 250 * time.Millisecond
	dimSep          = 0
)

// cell identifies one 5m counter cell. Pending usage and imports are kept at 5m only; the 1h and 1d
// parents are derived when the cells are written, so they always equal the sum of their 5m children.
type cell struct {
	start int64 // 5m bucket start, unix seconds
	dims  Dims
}

// encodeKey builds the stored key: big-endian bucket start, then the dims separated by NUL.
// The time prefix makes a time range one contiguous cursor scan.
func encodeKey(start int64, d Dims) []byte {
	parts := [4]string{d.KeyID, d.Model, d.Provider, d.Effort}
	n := 8 + 3
	for _, p := range parts {
		n += len(p)
	}
	key := make([]byte, 8, n)
	binary.BigEndian.PutUint64(key, uint64(start))
	for i, p := range parts {
		if i > 0 {
			key = append(key, dimSep)
		}
		key = append(key, strings.ReplaceAll(p, "\x00", "")...)
	}
	return key
}

// splitKey returns the bucket start and the four dimension byte slices of a stored key.
func splitKey(key []byte) (start int64, parts [4][]byte, ok bool) {
	if len(key) < 8 {
		return 0, parts, false
	}
	start = int64(binary.BigEndian.Uint64(key[:8]))
	rest := key[8:]
	for i := 0; i < 3; i++ {
		j := bytes.IndexByte(rest, dimSep)
		if j < 0 {
			return 0, parts, false
		}
		parts[i] = rest[:j]
		rest = rest[j+1:]
	}
	parts[3] = rest
	return start, parts, true
}

func timeKey(start int64) []byte {
	var k [8]byte
	binary.BigEndian.PutUint64(k[:], uint64(start))
	return k[:]
}

func encodeCounters(c Counters) []byte {
	buf := make([]byte, 0, counterFields*3)
	for _, f := range c.fields() {
		v := *f
		if v < 0 {
			v = 0
		}
		buf = binary.AppendUvarint(buf, uint64(v))
	}
	return buf
}

func decodeCounters(b []byte, c *Counters) bool {
	for _, f := range c.fields() {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return false
		}
		*f = int64(v)
		b = b[n:]
	}
	return true
}

// Store is the bbolt file. It never keeps the file open: every operation opens it, runs one
// transaction and closes it, so other processes can use the file in between.
type Store struct {
	path         string
	writeTimeout time.Duration
	readTimeout  time.Duration
}

// NewStore returns a store for the file at path.
func NewStore(path string) *Store {
	return &Store{path: path, writeTimeout: writeOpenTimeout, readTimeout: readOpenTimeout}
}

// ErrStoreBusy is returned when the file could not be opened in time (another process holds it).
var ErrStoreBusy = errors.New("usage-stats: store is busy")

// Path returns the file path.
func (s *Store) Path() string { return s.path }

// writeOpts are the optional side effects of one write transaction.
type writeOpts struct {
	// liveSince is stored as live_since when no value is stored yet (live flushes only).
	liveSince time.Time
	// dropBeforeImportUntil skips cells that start before the stored import_until: the backfill
	// owns that range, so a late live record for it must not be counted twice.
	dropBeforeImportUntil bool
	// pruneBefore[g] deletes level g buckets that start before it (0 = keep).
	pruneBefore [numGranularities]int64
	// skipBefore[g] does not write level g parents of cells that start before it (already expired).
	skipBefore [numGranularities]int64
	// openTimeout, when > 0, replaces the store's write open timeout (the shutdown drain passes the
	// rest of its budget).
	openTimeout time.Duration
}

// writeResult reports what a write saw.
type writeResult struct {
	importUntil time.Time
	dropped     int
}

// open opens the file; timeout > 0 replaces the default open timeout.
func (s *Store) open(readOnly bool, timeout time.Duration) (*bbolt.DB, error) {
	if !readOnly {
		if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
			return nil, fmt.Errorf("usage-stats: create directory: %w", err)
		}
	}
	switch {
	case timeout > 0:
	case readOnly:
		timeout = s.readTimeout
	default:
		timeout = s.writeTimeout
	}
	db, err := bbolt.Open(s.path, 0o600, &bbolt.Options{Timeout: timeout, ReadOnly: readOnly})
	if err != nil {
		if errors.Is(err, bbolt.ErrTimeout) {
			return nil, ErrStoreBusy
		}
		return nil, fmt.Errorf("usage-stats: open store: %w", err)
	}
	return db, nil
}

// write adds cells (and their 1h and 1d parents) to the stored counters and applies opts, all in one
// transaction.
func (s *Store) write(cells map[cell]Counters, opts writeOpts) (res writeResult, err error) {
	db, err := s.open(false, opts.openTimeout)
	if err != nil {
		return res, err
	}
	defer func() {
		if errClose := db.Close(); errClose != nil && err == nil {
			err = fmt.Errorf("usage-stats: close store: %w", errClose)
		}
	}()
	err = db.Update(func(tx *bbolt.Tx) error {
		meta, errMeta := tx.CreateBucketIfNotExists(metaBucket)
		if errMeta != nil {
			return errMeta
		}
		res.importUntil = metaTime(meta, importUntilKey)
		if !opts.liveSince.IsZero() && meta.Get(liveSinceKey) == nil {
			if errPut := meta.Put(liveSinceKey, timeKey(opts.liveSince.Unix())); errPut != nil {
				return errPut
			}
		}
		levels, errLevels := createLevels(tx)
		if errLevels != nil {
			return errLevels
		}
		dropBefore := int64(math.MinInt64)
		if opts.dropBeforeImportUntil && !res.importUntil.IsZero() {
			dropBefore = res.importUntil.Unix()
		}
		var merged [numGranularities]map[string]Counters
		for g := range merged {
			merged[g] = make(map[string]Counters)
		}
		for k, delta := range cells {
			if k.start < dropBefore {
				res.dropped++
				continue
			}
			for g := G5m; g < numGranularities; g++ {
				start := g.Floor(k.start)
				if start < opts.skipBefore[g] {
					continue
				}
				key := string(encodeKey(start, k.dims))
				sum := merged[g][key]
				sum.Add(delta)
				merged[g][key] = sum
			}
		}
		for g := G5m; g < numGranularities; g++ {
			// Sorted puts append to bbolt pages instead of inserting in the middle of them.
			keys := make([]string, 0, len(merged[g]))
			for key := range merged[g] {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				if errAdd := addCounters(levels[g], []byte(key), merged[g][key], 1); errAdd != nil {
					return errAdd
				}
			}
			if cutoff := opts.pruneBefore[g]; cutoff > 0 {
				if errPrune := deleteRange(levels[g], math.MinInt64, cutoff); errPrune != nil {
					return errPrune
				}
			}
		}
		return nil
	})
	return res, err
}

func createLevels(tx *bbolt.Tx) ([numGranularities]*bbolt.Bucket, error) {
	var levels [numGranularities]*bbolt.Bucket
	for g := G5m; g < numGranularities; g++ {
		b, err := tx.CreateBucketIfNotExists(granularityInfo[g].bucket)
		if err != nil {
			return levels, err
		}
		levels[g] = b
	}
	return levels, nil
}

// addCounters adds sign*delta to the counters stored at key. A cell that reaches zero requests and
// zero tokens is deleted, and no counter goes below zero.
func addCounters(b *bbolt.Bucket, key []byte, delta Counters, sign int64) error {
	var stored Counters
	if old := b.Get(key); old != nil {
		decodeCounters(old, &stored)
	}
	dst, src := stored.fields(), delta.fields()
	empty := true
	for i := range dst {
		*dst[i] += sign * *src[i]
		if *dst[i] < 0 {
			*dst[i] = 0
		}
		if *dst[i] != 0 {
			empty = false
		}
	}
	if empty {
		return b.Delete(key)
	}
	return b.Put(key, encodeCounters(stored))
}

// deleteRange deletes every key whose bucket start is in [from, to).
func deleteRange(b *bbolt.Bucket, from, to int64) error {
	c := b.Cursor()
	var k []byte
	if from == math.MinInt64 {
		k, _ = c.First()
	} else {
		k, _ = c.Seek(timeKey(from))
	}
	for k != nil {
		start, _, ok := splitKey(k)
		if ok && start >= to {
			return nil
		}
		deleted := append([]byte(nil), k...)
		if err := c.Delete(); err != nil {
			return err
		}
		// After Delete the cursor may skip the next key, so seek again from the deleted position.
		k, _ = c.Seek(deleted)
	}
	return nil
}

func metaTime(meta *bbolt.Bucket, key []byte) time.Time {
	if meta == nil {
		return time.Time{}
	}
	if v := meta.Get(key); len(v) == 8 {
		return time.Unix(int64(binary.BigEndian.Uint64(v)), 0).UTC()
	}
	return time.Time{}
}

// resetForImport prepares the replace-import of [from, until): in one transaction it subtracts every
// 5m bucket in [floor_day(until), until) from its 1h and 1d parents and deletes it, deletes every
// bucket of every level that starts in [from, floor_day(until)), and stores import_until = until.
func (s *Store) resetForImport(from, until int64) (err error) {
	db, err := s.open(false, 0)
	if err != nil {
		return err
	}
	defer func() {
		if errClose := db.Close(); errClose != nil && err == nil {
			err = fmt.Errorf("usage-stats: close store: %w", errClose)
		}
	}()
	dayStart := G1d.Floor(until)
	return db.Update(func(tx *bbolt.Tx) error {
		meta, errMeta := tx.CreateBucketIfNotExists(metaBucket)
		if errMeta != nil {
			return errMeta
		}
		levels, errLevels := createLevels(tx)
		if errLevels != nil {
			return errLevels
		}
		type entry struct {
			key []byte
			c   Counters
		}
		var partial []entry
		scanBucket(levels[G5m], dayStart, until, func(_ int64, _ [4][]byte, k []byte, c *Counters) {
			partial = append(partial, entry{key: append([]byte(nil), k...), c: *c})
		})
		for _, e := range partial {
			start, parts, _ := splitKey(e.key)
			dims := Dims{KeyID: string(parts[0]), Model: string(parts[1]), Provider: string(parts[2]), Effort: string(parts[3])}
			for _, g := range []Granularity{G1h, G1d} {
				if errSub := addCounters(levels[g], encodeKey(g.Floor(start), dims), e.c, -1); errSub != nil {
					return errSub
				}
			}
			if errDel := levels[G5m].Delete(e.key); errDel != nil {
				return errDel
			}
		}
		if from < dayStart {
			for g := G5m; g < numGranularities; g++ {
				if errDel := deleteRange(levels[g], from, dayStart); errDel != nil {
					return errDel
				}
			}
		}
		return meta.Put(importUntilKey, timeKey(until))
	})
}

// storeMeta is the store metadata readers need.
type storeMeta struct {
	liveSince   time.Time
	importUntil time.Time
	// earliest bucket start per level, zero when the level is empty
	earliest [numGranularities]time.Time
}

// read runs fn in a read-only transaction. A missing file is an empty store: fn gets a nil tx.
func (s *Store) read(fn func(tx *bbolt.Tx) error) (err error) {
	if _, errStat := os.Stat(s.path); errors.Is(errStat, os.ErrNotExist) {
		return fn(nil)
	}
	db, err := s.open(true, 0)
	if err != nil {
		return err
	}
	defer func() {
		if errClose := db.Close(); errClose != nil && err == nil {
			err = fmt.Errorf("usage-stats: close store: %w", errClose)
		}
	}()
	return db.View(fn)
}

func readMeta(tx *bbolt.Tx) storeMeta {
	var m storeMeta
	if tx == nil {
		return m
	}
	if b := tx.Bucket(metaBucket); b != nil {
		m.liveSince = metaTime(b, liveSinceKey)
		m.importUntil = metaTime(b, importUntilKey)
	}
	for g := G5m; g < numGranularities; g++ {
		if b := tx.Bucket(granularityInfo[g].bucket); b != nil {
			if k, _ := b.Cursor().First(); len(k) >= 8 {
				m.earliest[g] = time.Unix(int64(binary.BigEndian.Uint64(k[:8])), 0).UTC()
			}
		}
	}
	return m
}

func scanBucket(b *bbolt.Bucket, from, to int64, fn func(start int64, parts [4][]byte, key []byte, c *Counters)) {
	if b == nil {
		return
	}
	var c Counters
	cur := b.Cursor()
	for k, v := cur.Seek(timeKey(from)); k != nil; k, v = cur.Next() {
		start, parts, ok := splitKey(k)
		if !ok {
			continue
		}
		if start >= to {
			return
		}
		if !decodeCounters(v, &c) {
			continue
		}
		fn(start, parts, k, &c)
	}
}
