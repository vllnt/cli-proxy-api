package usagestats

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const (
	// softPendingCells triggers an early flush; hardPendingCells drops new cells instead of growing.
	softPendingCells = 50_000
	hardPendingCells = 200_000
	pruneEvery       = time.Hour
	// shutdownDrainBudget bounds the whole final flush, store open waits included.
	shutdownDrainBudget = 5 * time.Second
	warnEvery           = time.Minute
)

// settings is an immutable snapshot of the config the service runs with.
type settings struct {
	enabled       bool
	store         *Store
	flushInterval time.Duration
	retention     [numGranularities]time.Duration
	weights       weights
	prices        []price
	// labelByID maps a stored key id to its current label; idByLabel is the reverse.
	labelByID  map[string]string
	idByLabel  map[string]string
	generation uint64
	// drain is the config that accepted usage is flushed to: this one when enabled, else the last
	// enabled one. It lives in the same snapshot as enabled, so a flush never pairs a config with
	// another one's store.
	drain *settings
}

// Service ingests usage records, flushes them to the store and answers queries.
type Service struct {
	now func() time.Time

	cfg        atomic.Pointer[settings]
	generation atomic.Uint64
	// applyMu serializes Apply, which derives the next snapshot from the current one.
	applyMu sync.Mutex

	mu      sync.Mutex
	pending map[cell]Counters
	// inflight is the number of cells a running flush has taken out of pending. They come back on
	// failure, so the cap counts them too.
	inflight int
	dropped  int64
	kick     chan struct{}
	// softCap triggers an early flush; hardCap drops new cells instead of growing.
	softCap, hardCap int

	// importUntil is the stored import_until (unix seconds, 0 = none), refreshed by each flush.
	importUntil atomic.Int64

	// flushMu is held for writing by a flush and for reading by queries, so a query never sees a
	// cell both in pending and in the store, or in neither.
	flushMu        sync.RWMutex
	lastPrune      time.Time
	liveSinceWrite bool

	cache *responseCache

	// budgetFor returns the budget view of a label, nil when it has no rule.
	budgetFor func(label string) *BudgetInfo

	runMu   sync.Mutex
	stopRun context.CancelFunc

	lastWarn atomic.Int64

	// testHookAfterSwap runs in Flush after pending was taken and before the write (tests only).
	testHookAfterSwap func()
	// testHookApplied runs at the end of Apply, after the new config is published (tests only).
	testHookApplied func()
	// shutdownBudget bounds the final flush; shutdownRetryWait waits between its attempts until the
	// deadline (both replaced in tests).
	shutdownBudget    time.Duration
	shutdownRetryWait func(ctx context.Context, deadline time.Time)
}

// Option configures a Service.
type Option func(*Service)

// WithClock sets the time source (tests use a controllable clock).
func WithClock(now func() time.Time) Option {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// WithBudgetLookup sets how leaderboard rows find a label's budget.
func WithBudgetLookup(fn func(label string) *BudgetInfo) Option {
	return func(s *Service) { s.budgetFor = fn }
}

// New returns a disabled service; Apply enables it.
func New(opts ...Option) *Service {
	s := &Service{
		now:               time.Now,
		pending:           make(map[cell]Counters),
		kick:              make(chan struct{}, 1),
		softCap:           softPendingCells,
		hardCap:           hardPendingCells,
		budgetFor:         defaultBudgetLookup,
		shutdownBudget:    shutdownDrainBudget,
		shutdownRetryWait: waitForRetry,
	}
	s.cache = newResponseCache(func() time.Time { return s.now() })
	s.cfg.Store(&settings{})
	for _, opt := range opts {
		opt(s)
	}
	return s
}

var defaultService atomic.Pointer[Service]

func init() { defaultService.Store(New()) }

// Default returns the process-wide service.
func Default() *Service { return defaultService.Load() }

// SetDefault installs s as the process-wide service and returns the previous one. nil is ignored.
func SetDefault(s *Service) *Service {
	previous := Default()
	if s != nil {
		defaultService.Store(s)
	}
	return previous
}

// Apply installs the usage-stats config. A nil config, Home mode or enabled: false disables the
// service; records are then ignored and the API answers 503.
func (s *Service) Apply(cfg *config.Config) {
	s.applyMu.Lock()
	s.cfg.Store(s.nextSettings(cfg, s.cfg.Load()))
	s.applyMu.Unlock()
	s.cache.clear()
	if s.testHookApplied != nil {
		s.testHookApplied()
	}
}

// nextSettings builds the snapshot that follows prev for cfg.
func (s *Service) nextSettings(cfg *config.Config, prev *settings) *settings {
	next := &settings{generation: s.generation.Add(1), drain: prev.drain}
	if cfg == nil || cfg.Home.Enabled || !cfg.UsageStats.IsEnabled() {
		return next
	}
	u := cfg.UsageStats
	path, err := ResolvePath(cfg)
	if err != nil {
		log.WithError(err).Warn("usage-stats disabled: cannot resolve its file path")
		return next
	}
	next.enabled = true
	next.drain = next
	next.store = NewStore(path)
	if prev.store != nil && prev.store.path == next.store.path {
		next.store = prev.store
	}
	next.flushInterval = u.EffectiveFlushInterval()
	next.retention[G5m], next.retention[G1h], next.retention[G1d] = u.EffectiveRetention()
	next.weights = compileWeights(u.Weights)
	next.prices = compilePrices(u.Prices)
	next.labelByID = make(map[string]string, len(cfg.APIKeyLabels))
	next.idByLabel = make(map[string]string, len(cfg.APIKeyLabels))
	for label, key := range cfg.APIKeyLabels {
		key = strings.TrimSpace(key)
		label = strings.TrimSpace(label)
		if key == "" || label == "" {
			continue
		}
		id := HashedKeyID(key)
		next.labelByID[id] = label
		next.idByLabel[label] = id
	}
	// A display name (access.api-key-names) is shown instead of the policy label of the same key.
	// Both stay usable as a filter; a name already taken by another key's label is not.
	ids := make([]string, 0, len(cfg.APIKeyNames))
	for id := range cfg.APIKeyNames {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		name := strings.TrimSpace(cfg.APIKeyNames[id])
		if name == "" {
			continue
		}
		next.labelByID[id] = name
		if _, taken := next.idByLabel[name]; !taken {
			next.idByLabel[name] = id
		}
	}
	return next
}

// ResolvePath returns the absolute usage-stats file path for cfg ("~" expands to the home directory).
func ResolvePath(cfg *config.Config) (string, error) {
	return kvstore.ResolvePath(cfg.UsageStats.EffectivePath(cfg.AuthDir))
}

// Now returns the service clock's current time.
func (s *Service) Now() time.Time { return s.now() }

// Enabled reports whether the service records and serves usage stats.
func (s *Service) Enabled() bool {
	return s != nil && s.cfg.Load().enabled
}

// HandleUsage implements coreusage.Plugin. It only touches memory and never panics.
func (s *Service) HandleUsage(ctx context.Context, record coreusage.Record) {
	if !s.Enabled() {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			s.warn("usage-stats: recovered from a panic while recording usage", nil)
		}
	}()
	s.ingest(eventFromRecord(ctx, record))
}

// ingest adds a live event to pending. Records of the range owned by a backfill are dropped.
func (s *Service) ingest(ev Event) {
	if until := s.importUntil.Load(); until != 0 && ev.TS.Unix() < until {
		return
	}
	k, c := cellFor(ev)
	s.mu.Lock()
	existing, ok := s.pending[k]
	if !ok && len(s.pending)+s.inflight >= s.hardCap {
		s.dropped++
		s.mu.Unlock()
		s.warn("usage-stats: pending cap reached, dropping usage until the next flush succeeds", nil)
		return
	}
	existing.Add(c)
	s.pending[k] = existing
	n := len(s.pending)
	s.mu.Unlock()
	if n >= s.softCap {
		select {
		case s.kick <- struct{}{}:
		default:
		}
	}
}

// cellFor maps an event to its 5m cell and counters. Live ingestion and the importer both use it.
func cellFor(ev Event) (cell, Counters) {
	dims, c := normalizeEvent(ev)
	return cell{start: G5m.Floor(ev.TS.Unix()), dims: dims}, c
}

// Start runs the periodic flusher until ctx ends. Calling it again replaces the running flusher.
func (s *Service) Start(ctx context.Context) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.stopRun != nil {
		s.stopRun()
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.stopRun = cancel
	go s.run(runCtx)
}

func (s *Service) run(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			s.warn("usage-stats: flusher stopped after a panic", nil)
		}
	}()
	for {
		interval := s.cfg.Load().flushInterval
		if interval <= 0 {
			interval = config.DefaultUsageStatsFlushInterval
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-s.kick:
			timer.Stop()
		}
		if err := s.Flush(); err != nil {
			s.warn("usage-stats: flush failed, will retry", err)
		}
	}
}

// HasPending reports whether accepted usage is waiting to be flushed or is being flushed.
func (s *Service) HasPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)+s.inflight > 0
}

// Running reports whether the flusher started by Start is running (FlushOnShutdown stops it).
func (s *Service) Running() bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.stopRun != nil
}

// Flush adds pending counters to the store. On failure they stay pending for the next attempt.
func (s *Service) Flush() error { return s.flush(0) }

// flush writes pending cells; openTimeout > 0 bounds the store open wait.
func (s *Service) flush(openTimeout time.Duration) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("usage-stats: flush panicked")
		}
	}()
	set := s.cfg.Load()
	// Disabled: drain what was accepted while enabled into that config's store, and prune nothing.
	// It still waits for a running flush, whose cells come back to pending if it fails.
	draining := !set.enabled
	if set = set.drain; set == nil || set.store == nil {
		return nil
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.mu.Lock()
	cells := s.pending
	s.pending = make(map[cell]Counters, len(cells))
	s.inflight = len(cells)
	dropped := s.dropped
	s.dropped = 0
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inflight = 0
		s.mu.Unlock()
	}()
	if s.testHookAfterSwap != nil {
		s.testHookAfterSwap()
	}
	if dropped > 0 {
		log.WithField("dropped", dropped).Warn("usage-stats: usage records were dropped because pending was full")
	}

	now := s.now()
	opts := writeOpts{dropBeforeImportUntil: true, openTimeout: openTimeout}
	prune := !draining && (s.lastPrune.IsZero() || now.Sub(s.lastPrune) >= pruneEvery)
	for g := G5m; g < numGranularities; g++ {
		if r := set.retention[g]; r > 0 {
			cutoff := now.Add(-r).Unix()
			opts.skipBefore[g] = cutoff
			if prune {
				opts.pruneBefore[g] = cutoff
			}
		}
	}
	if len(cells) == 0 {
		// Nothing to add: only prune, and never create the file just for that.
		if _, errStat := os.Stat(set.store.path); !prune || errStat != nil {
			return nil
		}
	}
	if len(cells) > 0 && !s.liveSinceWrite {
		opts.liveSince = now
	}
	res, err := set.store.write(cells, opts)
	if err != nil {
		s.restore(cells) // pending + restored stays within the cap: arrivals counted the in-flight cells
		return err
	}
	if prune {
		s.lastPrune = now
	}
	if !opts.liveSince.IsZero() {
		s.liveSinceWrite = true
	}
	if !res.importUntil.IsZero() {
		s.importUntil.Store(res.importUntil.Unix())
	}
	return nil
}

// restore merges cells that could not be written back into pending.
func (s *Service) restore(cells map[cell]Counters) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, c := range cells {
		existing := s.pending[k]
		existing.Add(c)
		s.pending[k] = existing
	}
	s.inflight = 0
}

// FlushOnShutdown flushes pending counters. Call it after the usage manager has delivered its queued
// records. It waits for a running flush and retries cells a failed flush put back, all within one
// deadline: shutdownDrainBudget, or ctx's deadline when that is earlier. Each store open waits at most
// the time left. When the deadline passes it logs how many cells were lost.
func (s *Service) FlushOnShutdown(ctx context.Context) {
	s.runMu.Lock()
	if s.stopRun != nil {
		s.stopRun()
		s.stopRun = nil
	}
	s.runMu.Unlock()
	deadline := time.Now().Add(s.shutdownBudget)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	var err error
	for {
		// The first attempt runs even past the deadline; a free file opens at once.
		if err = s.flush(max(time.Until(deadline), time.Millisecond)); err == nil {
			return
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			break
		}
		s.shutdownRetryWait(ctx, deadline)
	}
	log.WithError(err).WithField("lost_cells", s.pendingCount()).Warn("usage-stats: final flush failed; the last usage counters are lost")
}

// waitForRetry waits 100ms between final flush attempts, or less when ctx ends or the deadline comes.
func waitForRetry(ctx context.Context, deadline time.Time) {
	timer := time.NewTimer(min(100*time.Millisecond, time.Until(deadline)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// pendingCount returns the number of pending cells.
func (s *Service) pendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

func (s *Service) warn(msg string, err error) {
	now := time.Now().UnixNano()
	last := s.lastWarn.Load()
	if now-last < int64(warnEvery) || !s.lastWarn.CompareAndSwap(last, now) {
		return
	}
	entry := log.NewEntry(log.StandardLogger())
	if err != nil {
		entry = entry.WithError(err)
	}
	entry.Warn(msg)
}
