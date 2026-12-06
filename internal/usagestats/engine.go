package usagestats

import (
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

// SummaryResponse is the /summary body.
type SummaryResponse struct {
	From        string     `json:"from"`
	To          string     `json:"to"`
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
	From        string   `json:"from"`
	To          string   `json:"to"`
	Granularity string   `json:"granularity"`
	Metric      string   `json:"metric"`
	Estimate    bool     `json:"estimate"`
	Buckets     []string `json:"buckets"`
	Series      []Series `json:"series"`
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

// acc accumulates counters, weighted tokens and cost.
type acc struct {
	Counters
	weighted       float64
	cost           float64
	unpricedTokens int64
	unpriced       map[string]struct{}
}

func (a *acc) add(p *pricer, model []byte, c *Counters) {
	a.Counters.Add(*c)
	a.weighted += p.weighted(c)
	if cost, ok := p.cost(model, c); ok {
		a.cost += cost
		return
	}
	a.unpricedTokens += c.TotalTokens
	if _, seen := a.unpriced[string(model)]; !seen {
		if a.unpriced == nil {
			a.unpriced = make(map[string]struct{})
		}
		a.unpriced[string(model)] = struct{}{}
	}
}

func (a *acc) totals() Totals {
	t := Totals{
		Requests: a.Requests, Failed: a.Failed, InputTokens: a.InputTokens,
		CacheReadTokens: a.CacheReadTokens, CacheWriteTokens: a.CacheWriteTokens,
		OutputTokens: a.OutputTokens, ReasoningTokens: a.ReasoningTokens,
		UnclassifiedTokens: a.UnclassifiedTokens, TotalTokens: a.TotalTokens,
		WeightedTokens: round(a.weighted, 3), EstCostUSD: round(a.cost, 6),
		UnpricedTokens: a.unpricedTokens, UnpricedModels: sortedSet(a.unpriced),
	}
	return t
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

func (f *filter) match(parts *[4][]byte) bool {
	for i, m := range f {
		if m == nil {
			continue
		}
		if _, ok := m[string(parts[i])]; !ok {
			return false
		}
	}
	return true
}

type pendingCell struct {
	start int64
	parts [4][]byte
	c     Counters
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
}

// withReader runs fn with a consistent view of the store plus pending cells.
func (s *Service) withReader(q Query, fn func(r *reader) error) error {
	set := s.cfg.Load()
	if !set.enabled || set.store == nil {
		return ErrDisabled
	}
	s.flushMu.RLock()
	defer s.flushMu.RUnlock()
	importUntil := s.importUntil.Load()
	s.mu.Lock()
	pending := make([]pendingCell, 0, len(s.pending))
	for k, c := range s.pending {
		if importUntil != 0 && k.start < importUntil {
			continue
		}
		pending = append(pending, pendingCell{start: k.start, c: c, parts: [4][]byte{
			[]byte(k.dims.KeyID), []byte(k.dims.Model), []byte(k.dims.Provider), []byte(k.dims.Effort)}})
	}
	s.mu.Unlock()
	return set.store.read(func(tx *bbolt.Tx) error {
		r := &reader{
			set:     set,
			tx:      tx,
			meta:    readMeta(tx),
			pending: pending,
			now:     s.now(),
			filter:  newFilter(q, set),
			pricer:  newPricer(set.prices, set.weights),
		}
		return fn(r)
	})
}

// scan calls fn for each cell of level g with bucket start in [from, to). matched reports whether the
// cell passes the filters; unmatched cells are only passed when all is true.
func (r *reader) scan(g Granularity, from, to time.Time, all bool, fn func(start int64, parts *[4][]byte, c *Counters, matched bool)) {
	lo, hi := g.Floor(from.Unix()), to.Unix()
	scanLevel(r.tx, g, lo, hi, func(start int64, parts [4][]byte, c *Counters) {
		matched := r.filter.match(&parts)
		if matched || all {
			fn(start, &parts, c, matched)
		}
	})
	for i := range r.pending {
		p := &r.pending[i]
		start := g.Floor(p.start)
		if start < lo || start >= hi {
			continue
		}
		matched := r.filter.match(&p.parts)
		if matched || all {
			c := p.c
			fn(start, &p.parts, &c, matched)
		}
	}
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
		seen := [4]map[string]struct{}{{}, {}, {}, {}}
		r.scan(g, q.From, q.To, true, func(_ int64, parts *[4][]byte, c *Counters, matched bool) {
			for i := range seen {
				if _, ok := seen[i][string(parts[i])]; !ok {
					seen[i][string(parts[i])] = struct{}{}
				}
			}
			if matched {
				total.add(r.pricer, parts[1], c)
			}
		})

		day0 := time.Unix(G1d.Floor(r.now.Unix()), 0).UTC()
		var today, week, month acc
		r.scan(G1d, day0.AddDate(0, 0, -29), r.now.Add(time.Second), false, func(start int64, parts *[4][]byte, c *Counters, _ bool) {
			month.add(r.pricer, parts[1], c)
			if start >= day0.AddDate(0, 0, -6).Unix() {
				week.add(r.pricer, parts[1], c)
			}
			if start >= day0.Unix() {
				today.add(r.pricer, parts[1], c)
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
			From: formatTime(q.From), To: formatTime(q.To), Granularity: g.String(), Estimate: true,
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
func (r *reader) metricValue(metric string, model []byte, c *Counters) float64 {
	switch metric {
	case MetricRequests:
		return float64(c.Requests)
	case MetricWeightedTokens:
		return r.pricer.weighted(c)
	case MetricCost:
		cost, _ := r.pricer.cost(model, c)
		return cost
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
		r.scan(g, q.From, q.To, false, func(start int64, parts *[4][]byte, c *Counters, _ bool) {
			id := "total"
			if idx >= 0 {
				id = string(parts[idx])
			}
			values, ok := series[id]
			if !ok {
				values = make([]float64, n)
				series[id] = values
			}
			values[(start-first)/step] += r.metricValue(q.Metric, parts[1], c)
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
			From: formatTime(q.From), To: formatTime(q.To), Granularity: g.String(), Metric: q.Metric,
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
		r.scan(g, q.From, q.To, false, func(_ int64, parts *[4][]byte, c *Counters, _ bool) {
			a := groups[string(parts[idx])]
			if a == nil {
				a = &acc{}
				groups[string(parts[idx])] = a
			}
			a.add(r.pricer, parts[1], c)
			total.add(r.pricer, parts[1], c)
		})

		// tokensBy sums total tokens (and cost) per group over another window.
		tokensBy := func(from, to time.Time, withCost bool) map[string]*PreviousTotals {
			res := make(map[string]*PreviousTotals)
			wg := r.granularity("auto", from, to)
			r.scan(wg, from, to, false, func(_ int64, parts *[4][]byte, c *Counters, _ bool) {
				id := string(parts[idx])
				if _, ok := groups[id]; !ok {
					return
				}
				p := res[id]
				if p == nil {
					p = &PreviousTotals{}
					res[id] = p
				}
				p.TotalTokens += c.TotalTokens
				if withCost {
					cost, _ := r.pricer.cost(parts[1], c)
					p.EstCostUSD += cost
				}
			})
			return res
		}
		span := q.To.Sub(q.From)
		previous := tokensBy(q.From.Add(-span), q.From, true)
		last24 := tokensBy(q.To.Add(-24*time.Hour), q.To, false)
		baseline := tokensBy(q.To.Add(-8*24*time.Hour), q.To.Add(-24*time.Hour), false)

		totals := total.totals()
		rows := make([]LeaderboardRow, 0, len(groups))
		for id, a := range groups {
			row := LeaderboardRow{ID: id, Label: r.label(q.GroupBy, id), Totals: a.totals()}
			row.ShareTokens = share(float64(row.TotalTokens), float64(totals.TotalTokens))
			row.ShareCost = share(row.EstCostUSD, totals.EstCostUSD)
			row.ShareWeighted = share(row.WeightedTokens, totals.WeightedTokens)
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
			From: formatTime(q.From), To: formatTime(q.To), Granularity: g.String(), Estimate: true,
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
