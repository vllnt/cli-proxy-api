package usagestats

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/budget"
	"go.etcd.io/bbolt"
)

// ErrDisabled is returned by queries while usage stats are disabled.
var ErrDisabled = errors.New("usage-stats is disabled")

// Totals is the TOTALS object of the API.
type Totals struct {
	Requests           int64    `json:"requests"`
	Failed             int64    `json:"failed"`
	InputTokens        int64    `json:"input_tokens"`
	CacheReadTokens    int64    `json:"cache_read_tokens"`
	CacheWriteTokens   int64    `json:"cache_write_tokens"`
	OutputTokens       int64    `json:"output_tokens"`
	ReasoningTokens    int64    `json:"reasoning_tokens"`
	UnclassifiedTokens int64    `json:"unclassified_tokens"`
	TotalTokens        int64    `json:"total_tokens"`
	WeightedTokens     float64  `json:"weighted_tokens"`
	EstCostUSD         float64  `json:"est_cost_usd"`
	UnpricedTokens     int64    `json:"unpriced_tokens"`
	UnpricedModels     []string `json:"unpriced_models"`
}

// KeyRef names a key id and its current label.
type KeyRef struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Dimensions lists the distinct values seen in the range, ignoring the filters.
type Dimensions struct {
	Keys      []KeyRef `json:"keys"`
	Models    []string `json:"models"`
	Providers []string `json:"providers"`
	Efforts   []string `json:"efforts"`
}

// Coverage tells which time range the store holds.
type Coverage struct {
	Since       *string `json:"since"`
	LiveSince   *string `json:"live_since"`
	ImportUntil *string `json:"import_until,omitempty"`
}

// Windows holds the fixed KPI windows.
type Windows struct {
	Today      Totals `json:"today"`
	SevenDays  Totals `json:"7d"`
	ThirtyDays Totals `json:"30d"`
}

// Effective is the range the numbers actually cover: from and to rounded out to the finest bucket
// still retained at each edge (5m unless that level has expired there).
type Effective struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func effective(lo, hi int64) Effective {
	return Effective{From: formatTime(time.Unix(lo, 0)), To: formatTime(time.Unix(hi, 0))}
}

// SummaryResponse is the /summary body.
type SummaryResponse struct {
	From        string     `json:"from"`
	To          string     `json:"to"`
	Effective   Effective  `json:"effective"`
	Granularity string     `json:"granularity"`
	Estimate    bool       `json:"estimate"`
	Totals      Totals     `json:"totals"`
	Windows     Windows    `json:"windows"`
	Dimensions  Dimensions `json:"dimensions"`
	Coverage    Coverage   `json:"coverage"`
}

// Series is one timeseries line.
type Series struct {
	ID     string    `json:"id"`
	Label  string    `json:"label"`
	Values []float64 `json:"values"`
	Total  float64   `json:"total"`
}

// TimeseriesResponse is the /timeseries body.
type TimeseriesResponse struct {
	From        string    `json:"from"`
	To          string    `json:"to"`
	Effective   Effective `json:"effective"`
	Granularity string    `json:"granularity"`
	Metric      string    `json:"metric"`
	Estimate    bool      `json:"estimate"`
	Buckets     []string  `json:"buckets"`
	Series      []Series  `json:"series"`
}

// BudgetInfo is the budget view of a key row.
type BudgetInfo struct {
	UsedPct float64 `json:"used_pct"`
	Window  string  `json:"window"`
	Limit   int64   `json:"limit"`
	Mode    string  `json:"mode"`
}

// PreviousTotals summarizes the window just before from.
type PreviousTotals struct {
	TotalTokens int64   `json:"total_tokens"`
	EstCostUSD  float64 `json:"est_cost_usd"`
}

// LeaderboardRow is one leaderboard entry.
type LeaderboardRow struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Totals
	ShareTokens              float64        `json:"share_tokens"`
	ShareCost                float64        `json:"share_cost"`
	ShareWeighted            float64        `json:"share_weighted"`
	Previous                 PreviousTotals `json:"previous"`
	ChangePct                *float64       `json:"change_pct"`
	Last24hTokens            int64          `json:"last_24h_tokens"`
	Baseline7dDailyAvgTokens float64        `json:"baseline_7d_daily_avg_tokens"`
	Budget                   *BudgetInfo    `json:"budget"`
}

// LeaderboardResponse is the /leaderboard body.
type LeaderboardResponse struct {
	From        string           `json:"from"`
	To          string           `json:"to"`
	Effective   Effective        `json:"effective"`
	Granularity string           `json:"granularity"`
	Estimate    bool             `json:"estimate"`
	Totals      Totals           `json:"totals"`
	Rows        []LeaderboardRow `json:"rows"`
}

func defaultBudgetLookup(label string) *BudgetInfo {
	u, ok := budget.Default().LabelUsage(label)
	if !ok {
		return nil
	}
	return &BudgetInfo{UsedPct: u.UsedPct, Window: u.Window, Limit: u.Limit, Mode: u.Mode}
}

// dimInfo is what a query needs to know about one distinct dimension tuple. Rows with the same
// tuple share it, so a scan does one map lookup per row instead of one per filter, price and set.
type dimInfo struct {
	parts   [4]string // key id, model, provider, effort
	matched bool
	price   *price
}

// acc accumulates counters, weighted tokens and cost.
type acc struct {
	Counters
	weighted       float64
	cost           float64
	unpricedTokens int64
	unpriced       map[string]struct{}
}

func (a *acc) add(p *pricer, d *dimInfo, c *Counters) {
	a.Counters.Add(*c)
	a.weighted += p.weighted(c)
	if v, ok := cost(d.price, c); ok {
		a.cost += v
		return
	}
	a.unpricedTokens += c.TotalTokens
	if _, seen := a.unpriced[d.parts[1]]; !seen {
		if a.unpriced == nil {
			a.unpriced = make(map[string]struct{})
		}
		a.unpriced[d.parts[1]] = struct{}{}
	}
}

func (a *acc) totals() Totals {
	return Totals{
		Requests: a.Requests, Failed: a.Failed, InputTokens: a.InputTokens,
		CacheReadTokens: a.CacheReadTokens, CacheWriteTokens: a.CacheWriteTokens,
		OutputTokens: a.OutputTokens, ReasoningTokens: a.ReasoningTokens,
		UnclassifiedTokens: a.UnclassifiedTokens, TotalTokens: a.TotalTokens,
		WeightedTokens: round(a.weighted, 3), EstCostUSD: round(a.cost, 6),
		UnpricedTokens: a.unpricedTokens, UnpricedModels: sortedSet(a.unpriced),
	}
}

func round(v float64, digits int) float64 {
	p := math.Pow10(digits)
	return math.Round(v*p) / p
}

func sortedSet(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// filter holds the exact-match filters; a nil set matches everything.
type filter [4]map[string]struct{}

func newFilter(q Query, set *settings) filter {
	var f filter
	toSet := func(values []string, resolve func(string) string) map[string]struct{} {
		if len(values) == 0 {
			return nil
		}
		m := make(map[string]struct{}, len(values))
		for _, v := range values {
			if resolve != nil {
				v = resolve(v)
			}
			m[v] = struct{}{}
		}
		return m
	}
	f[0] = toSet(q.Keys, func(v string) string {
		if id, ok := set.idByLabel[v]; ok {
			return id
		}
		return v
	})
	f[1] = toSet(q.Models, nil)
	f[2] = toSet(q.Providers, nil)
	f[3] = toSet(q.Efforts, nil)
	return f
}

func (f *filter) match(parts *[4]string) bool {
	for i, m := range f {
		if m == nil {
			continue
		}
		if _, ok := m[parts[i]]; !ok {
			return false
		}
	}
	return true
}

type pendingCell struct {
	start  int64
	suffix string // encoded dims, as in a stored key after the time prefix
	c      Counters
}

// reader answers scans over the store merged with this process's unflushed cells.
type reader struct {
	set     *settings
	tx      *bbolt.Tx
	meta    storeMeta
	pending []pendingCell
	now     time.Time
	filter  filter
	pricer  *pricer
	dims    map[string]*dimInfo
}

// withReader runs fn with a consistent view of the store plus pending cells.
func (s *Service) withReader(q Query, fn func(r *reader) error) error {
	set := s.cfg.Load()
	if !set.enabled || set.store == nil {
		return ErrDisabled
	}
	s.flushMu.RLock()
	defer s.flushMu.RUnlock()
	s.mu.Lock()
	snapshot := make([]pendingCell, 0, len(s.pending))
	for k, c := range s.pending {
		snapshot = append(snapshot, pendingCell{start: k.start, suffix: string(encodeKey(0, k.dims)[8:]), c: c})
	}
	s.mu.Unlock()
	return set.store.read(func(tx *bbolt.Tx) error {
		meta := readMeta(tx)
		// import_until is read in this transaction: a backfill that ran since the last flush owns the
		// range before it, and the next flush will drop pending cells there, so the query does too.
		until := s.importUntil.Load()
		if u := meta.importUntil.Unix(); !meta.importUntil.IsZero() && u > until {
			until = u
		}
		pending := snapshot[:0]
		for _, p := range snapshot {
			if until == 0 || p.start >= until {
				pending = append(pending, p)
			}
		}
		r := &reader{
			set:     set,
			tx:      tx,
			meta:    meta,
			pending: pending,
			now:     s.now(),
			filter:  newFilter(q, set),
			pricer:  newPricer(set.prices, set.weights),
			dims:    make(map[string]*dimInfo),
		}
		return fn(r)
	})
}

// info returns the shared dimInfo of an encoded dims suffix.
func (r *reader) info(suffix []byte) *dimInfo {
	if d, ok := r.dims[string(suffix)]; ok {
		return d
	}
	d := &dimInfo{}
	rest := suffix
	for i := 0; i < 3; i++ {
		j := bytes.IndexByte(rest, dimSep)
		if j < 0 {
			j = len(rest)
		}
		d.parts[i] = string(rest[:j])
		if j < len(rest) {
			rest = rest[j+1:]
		} else {
			rest = nil
		}
	}
	d.parts[3] = string(rest)
	d.matched = r.filter.match(&d.parts)
	d.price = matchPrice(r.set.prices, d.parts[1])
	r.dims[string(suffix)] = d
	return d
}

// scanFn receives one cell: its bucket start at the scanned level, its dims and its counters.
type scanFn func(start int64, d *dimInfo, c *Counters)

// scanAligned calls fn for each cell of level g with bucket start in [lo, hi). Cells that do not pass
// the filters are passed too when all is true (d.matched tells them apart).
func (r *reader) scanAligned(g Granularity, lo, hi int64, all bool, fn scanFn) {
	if lo >= hi {
		return
	}
	if r.tx != nil {
		if b := r.tx.Bucket(granularityInfo[g].bucket); b != nil {
			var c Counters
			cur := b.Cursor()
			for k, v := cur.Seek(timeKey(lo)); len(k) >= 8; k, v = cur.Next() {
				start := int64(binary.BigEndian.Uint64(k[:8]))
				if start >= hi {
					break
				}
				d := r.info(k[8:])
				if (d.matched || all) && decodeCounters(v, &c) {
					fn(start, d, &c)
				}
			}
		}
	}
	for i := range r.pending {
		p := &r.pending[i]
		start := g.Floor(p.start)
		if start < lo || start >= hi {
			continue
		}
		d := r.info([]byte(p.suffix))
		if d.matched || all {
			c := p.c
			fn(start, d, &c)
		}
	}
}

// usable reports whether level g still holds buckets that start at lo.
func (r *reader) usable(g Granularity, lo int64) bool {
	ret := r.set.retention[g]
	return ret <= 0 || lo >= r.now.Add(-ret).Unix()
}

// segment is one aligned part of a range, read whole from level g. side tells which edge of the range
// the part belongs to: -1 the from edge, +1 the to edge, 0 both (no coarser bucket fits in the range).
type segment struct {
	g      Granularity
	lo, hi int64
	side   int8
}

// segments splits the 5m-aligned [lo, hi) into parts read from the coarsest retained level, up to top,
// whose buckets fit in the range whole. Partial coarse buckets at the edges come from finer levels, and
// so does the part of a level that retention already removed (the split is at its first retained bucket).
func (r *reader) segments(top Granularity, lo, hi int64) []segment {
	var out []segment
	var split func(g Granularity, lo, hi int64, side int8)
	split = func(g Granularity, lo, hi int64, side int8) {
		if lo >= hi {
			return
		}
		if g == G5m {
			out = append(out, segment{g: G5m, lo: lo, hi: hi, side: side})
			return
		}
		cLo, cHi := ceilTo(g, lo), g.Floor(hi)
		if cLo < cHi && !r.usable(g, cLo) {
			cLo = r.firstRetained(g)
		}
		if cLo >= cHi {
			split(g-1, lo, hi, side)
			return
		}
		left, right := side, side
		if side == 0 {
			left, right = -1, 1
		}
		split(g-1, lo, cLo, left)
		out = append(out, segment{g: g, lo: cLo, hi: cHi, side: side})
		split(g-1, cHi, hi, right)
	}
	split(top, lo, hi, 0)
	return out
}

// firstRetained returns the start of the first level-g bucket that retention keeps.
func (r *reader) firstRetained(g Granularity) int64 {
	if r.set.retention[g] <= 0 {
		return math.MinInt64
	}
	return ceilTo(g, r.now.Add(-r.set.retention[g]).Unix())
}

// firstRetainedUpTo returns the earliest time that some level up to top still holds.
func (r *reader) firstRetainedUpTo(top Granularity) int64 {
	first := int64(math.MaxInt64)
	for g := G5m; g <= top; g++ {
		first = min(first, r.firstRetained(g))
	}
	return first
}

// effectiveRange returns the range that cover(top, ...) answers exactly for [from, to). It starts at
// [floor_5m(from), ceil_5m(to)); wherever a part would need buckets that retention already removed, the
// range is widened to the first coarser level (1h, then 1d) whose buckets cover it, so no expired level
// is read as if complete. Only where no level up to top holds the data any more does the range start
// after it instead.
func (r *reader) effectiveRange(top Granularity, from, to time.Time) (lo, hi int64) {
	lo, hi = G5m.Floor(from.Unix()), ceilTo(G5m, to.Unix())
	for i := 0; i < 4*int(numGranularities) && lo < hi; i++ {
		var bad *segment
		segs := r.segments(top, lo, hi)
		for j := range segs {
			if !r.usable(segs[j].g, segs[j].lo) {
				bad = &segs[j]
				break
			}
		}
		if bad == nil {
			return lo, hi
		}
		// Widen to the first coarser level (1h, then 1d) that changes the range: the edge holding the
		// part first, else the other edge, so that a bucket of that level fits.
		nLo, nHi := lo, hi
		for k := bad.g + 1; k <= top && nLo == lo && nHi == hi; k++ {
			wLo, wHi := k.Floor(lo), ceilTo(k, hi)
			switch {
			case bad.side > 0 && wHi != hi:
				nHi = wHi
			case wLo != lo:
				nLo = wLo
			default:
				nHi = wHi
			}
		}
		if nLo == lo && nHi == hi {
			// No level up to top retains this part any more, so the range starts where one does.
			if nLo = r.firstRetainedUpTo(top); nLo <= lo {
				break
			}
		}
		lo, hi = nLo, nHi
	}
	if lo > hi {
		lo = hi
	}
	return lo, hi
}

// cover visits every cell of [lo, hi) exactly once, reading each part from the level segments picks.
// Pass a range from effectiveRange with the same top. fn receives the start of the top-level bucket
// that holds the cell.
func (r *reader) cover(top Granularity, lo, hi int64, all bool, fn scanFn) {
	emit := func(start int64, d *dimInfo, c *Counters) { fn(top.Floor(start), d, c) }
	for _, seg := range r.segments(top, lo, hi) {
		r.scanAligned(seg.g, seg.lo, seg.hi, all, emit)
	}
}

// ceilTo rounds ts up to a level-g bucket boundary.
func ceilTo(g Granularity, ts int64) int64 {
	f := g.Floor(ts)
	if f == ts {
		return ts
	}
	return f + int64(g.Step()/time.Second)
}

func (r *reader) granularity(requested string, from, to time.Time) Granularity {
	return chooseGranularity(requested, from, to, r.now, r.set.retention)
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func optionalTime(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := formatTime(t)
	return &s
}

func groupIndex(groupBy string) int {
	switch groupBy {
	case GroupKey:
		return 0
	case GroupModel:
		return 1
	case GroupProvider:
		return 2
	case GroupEffort:
		return 3
	}
	return -1
}

func (r *reader) label(groupBy, id string) string {
	if groupBy == GroupKey {
		return r.set.labelByID[id]
	}
	return id
}

// Summary answers /summary.
func (s *Service) Summary(q Query) (*SummaryResponse, error) {
	v, err := s.cached(q, func() (any, error) { return s.summary(q) })
	if err != nil {
		return nil, err
	}
	return v.(*SummaryResponse), nil
}

func (s *Service) summary(q Query) (*SummaryResponse, error) {
	var out *SummaryResponse
	err := s.withReader(q, func(r *reader) error {
		g := r.granularity(q.Granularity, q.From, q.To)
		var total acc
		lo, hi := r.effectiveRange(G1d, q.From, q.To)
		r.cover(G1d, lo, hi, true, func(_ int64, d *dimInfo, c *Counters) {
			if d.matched {
				total.add(r.pricer, d, c)
			}
		})
		// Every dimInfo built so far was seen in the range, matched or not.
		var seen [4]map[string]struct{}
		for i := range seen {
			seen[i] = make(map[string]struct{})
		}
		for _, d := range r.dims {
			for i := range seen {
				seen[i][d.parts[i]] = struct{}{}
			}
		}

		day0 := time.Unix(G1d.Floor(r.now.Unix()), 0).UTC()
		var today, week, month acc
		r.scanAligned(G1d, day0.AddDate(0, 0, -29).Unix(), r.now.Unix()+1, false, func(start int64, d *dimInfo, c *Counters) {
			month.add(r.pricer, d, c)
			if start >= day0.AddDate(0, 0, -6).Unix() {
				week.add(r.pricer, d, c)
			}
			if start >= day0.Unix() {
				today.add(r.pricer, d, c)
			}
		})

		keys := sortedSet(seen[0])
		refs := make([]KeyRef, 0, len(keys))
		for _, id := range keys {
			refs = append(refs, KeyRef{ID: id, Label: r.set.labelByID[id]})
		}
		var since time.Time
		for _, t := range r.meta.earliest {
			if !t.IsZero() && (since.IsZero() || t.Before(since)) {
				since = t
			}
		}
		out = &SummaryResponse{
			From: formatTime(q.From), To: formatTime(q.To), Effective: effective(lo, hi), Granularity: g.String(), Estimate: true,
			Totals:     total.totals(),
			Windows:    Windows{Today: today.totals(), SevenDays: week.totals(), ThirtyDays: month.totals()},
			Dimensions: Dimensions{Keys: refs, Models: sortedSet(seen[1]), Providers: sortedSet(seen[2]), Efforts: sortedSet(seen[3])},
			Coverage:   Coverage{Since: optionalTime(since), LiveSince: optionalTime(r.meta.liveSince), ImportUntil: optionalTime(r.meta.importUntil)},
		}
		return nil
	})
	return out, err
}

// metricValue returns the metric of one cell.
func (r *reader) metricValue(metric string, d *dimInfo, c *Counters) float64 {
	switch metric {
	case MetricRequests:
		return float64(c.Requests)
	case MetricWeightedTokens:
		return r.pricer.weighted(c)
	case MetricCost:
		v, _ := cost(d.price, c)
		return v
	default:
		return float64(c.TotalTokens)
	}
}

func metricOf(metric string, t *Totals) float64 {
	switch metric {
	case MetricRequests:
		return float64(t.Requests)
	case MetricWeightedTokens:
		return t.WeightedTokens
	case MetricCost:
		return t.EstCostUSD
	default:
		return float64(t.TotalTokens)
	}
}

// Timeseries answers /timeseries.
func (s *Service) Timeseries(q Query) (*TimeseriesResponse, error) {
	v, err := s.cached(q, func() (any, error) { return s.timeseries(q) })
	if err != nil {
		return nil, err
	}
	return v.(*TimeseriesResponse), nil
}

func (s *Service) timeseries(q Query) (*TimeseriesResponse, error) {
	var out *TimeseriesResponse
	err := s.withReader(q, func(r *reader) error {
		g := r.granularity(q.Granularity, q.From, q.To)
		step := int64(g.Step() / time.Second)
		first := g.Floor(q.From.Unix())
		n := int((q.To.Unix() - first + step - 1) / step)
		if n > maxBuckets {
			return badRequest("the range has %d %s buckets; at most %d are allowed", n, g, maxBuckets)
		}
		buckets := make([]string, n)
		for i := range buckets {
			buckets[i] = formatTime(time.Unix(first+int64(i)*step, 0))
		}
		idx := groupIndex(q.GroupBy)
		series := make(map[string][]float64)
		var lastID string
		var last []float64
		lo, hi := r.effectiveRange(g, q.From, q.To)
		r.cover(g, lo, hi, false, func(start int64, d *dimInfo, c *Counters) {
			id := "total"
			if idx >= 0 {
				id = d.parts[idx]
			}
			values := last
			if values == nil || id != lastID {
				var ok bool
				if values, ok = series[id]; !ok {
					values = make([]float64, n)
					series[id] = values
				}
				lastID, last = id, values
			}
			values[(start-first)/step] += r.metricValue(q.Metric, d, c)
		})
		list := make([]Series, 0, len(series))
		for id, values := range series {
			var total float64
			for i, v := range values {
				values[i] = round(v, 6)
				total += v
			}
			label := id
			if idx >= 0 {
				label = r.label(q.GroupBy, id)
			}
			list = append(list, Series{ID: id, Label: label, Values: values, Total: round(total, 6)})
		}
		sortSeries(list)
		if len(list) > q.Top {
			other := Series{ID: "other", Label: "other", Values: make([]float64, n)}
			for _, sr := range list[q.Top:] {
				for i, v := range sr.Values {
					other.Values[i] += v
				}
				other.Total += sr.Total
			}
			for i, v := range other.Values {
				other.Values[i] = round(v, 6)
			}
			other.Total = round(other.Total, 6)
			list = append(list[:q.Top:q.Top], other)
		}
		out = &TimeseriesResponse{
			From: formatTime(q.From), To: formatTime(q.To), Effective: effective(lo, hi), Granularity: g.String(), Metric: q.Metric,
			Estimate: true, Buckets: buckets, Series: list,
		}
		return nil
	})
	return out, err
}

func sortSeries(list []Series) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].Total != list[j].Total {
			return list[i].Total > list[j].Total
		}
		return list[i].ID < list[j].ID
	})
}

// Leaderboard answers /leaderboard.
func (s *Service) Leaderboard(q Query) (*LeaderboardResponse, error) {
	v, err := s.cached(q, func() (any, error) { return s.leaderboard(q) })
	if err != nil {
		return nil, err
	}
	return v.(*LeaderboardResponse), nil
}

func (s *Service) leaderboard(q Query) (*LeaderboardResponse, error) {
	var out *LeaderboardResponse
	err := s.withReader(q, func(r *reader) error {
		idx := groupIndex(q.GroupBy)
		g := r.granularity(q.Granularity, q.From, q.To)
		groups := make(map[string]*acc)
		var total acc
		lo, hi := r.effectiveRange(G1d, q.From, q.To)
		r.cover(G1d, lo, hi, false, func(_ int64, d *dimInfo, c *Counters) {
			a := groups[d.parts[idx]]
			if a == nil {
				a = &acc{}
				groups[d.parts[idx]] = a
			}
			a.add(r.pricer, d, c)
			total.add(r.pricer, d, c)
		})

		// tokensBy sums total tokens (and cost) per listed group over another window.
		tokensBy := func(from, to time.Time) map[string]*PreviousTotals {
			res := make(map[string]*PreviousTotals)
			wLo, wHi := r.effectiveRange(G1d, from, to)
			r.cover(G1d, wLo, wHi, false, func(_ int64, d *dimInfo, c *Counters) {
				id := d.parts[idx]
				if _, ok := groups[id]; !ok {
					return
				}
				p := res[id]
				if p == nil {
					p = &PreviousTotals{}
					res[id] = p
				}
				p.TotalTokens += c.TotalTokens
				v, _ := cost(d.price, c)
				p.EstCostUSD += v
			})
			return res
		}
		span := q.To.Sub(q.From)
		previous := tokensBy(q.From.Add(-span), q.From)
		last24 := tokensBy(q.To.Add(-24*time.Hour), q.To)
		baseline := tokensBy(q.To.Add(-8*24*time.Hour), q.To.Add(-24*time.Hour))

		totals := total.totals()
		rows := make([]LeaderboardRow, 0, len(groups))
		for id, a := range groups {
			row := LeaderboardRow{ID: id, Label: r.label(q.GroupBy, id), Totals: a.totals()}
			// Shares divide the unrounded sums, so tiny costs do not round to a zero share.
			row.ShareTokens = share(float64(a.TotalTokens), float64(total.TotalTokens))
			row.ShareCost = share(a.cost, total.cost)
			row.ShareWeighted = share(a.weighted, total.weighted)
			if p := previous[id]; p != nil {
				row.Previous = PreviousTotals{TotalTokens: p.TotalTokens, EstCostUSD: round(p.EstCostUSD, 6)}
			}
			if row.Previous.TotalTokens > 0 {
				change := round(float64(row.TotalTokens-row.Previous.TotalTokens)/float64(row.Previous.TotalTokens), 6)
				row.ChangePct = &change
			}
			if p := last24[id]; p != nil {
				row.Last24hTokens = p.TotalTokens
			}
			if p := baseline[id]; p != nil {
				row.Baseline7dDailyAvgTokens = round(float64(p.TotalTokens)/7, 3)
			}
			if q.GroupBy == GroupKey && row.Label != "" && s.budgetFor != nil {
				row.Budget = s.budgetFor(row.Label)
			}
			rows = append(rows, row)
		}
		sort.Slice(rows, func(i, j int) bool {
			vi, vj := metricOf(q.Metric, &rows[i].Totals), metricOf(q.Metric, &rows[j].Totals)
			if vi != vj {
				return vi > vj
			}
			return rows[i].ID < rows[j].ID
		})
		if len(rows) > q.Limit {
			rows = rows[:q.Limit]
		}
		out = &LeaderboardResponse{
			From: formatTime(q.From), To: formatTime(q.To), Effective: effective(lo, hi), Granularity: g.String(), Estimate: true,
			Totals: totals, Rows: rows,
		}
		return nil
	})
	return out, err
}

func share(part, whole float64) float64 {
	if whole <= 0 {
		return 0
	}
	return round(part/whole, 6)
}
