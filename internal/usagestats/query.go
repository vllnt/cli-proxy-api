package usagestats

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Query limits.
const (
	maxRange          = 400 * 24 * time.Hour
	maxBuckets        = 2000
	defaultTop        = 10
	maxTop            = 25
	defaultLimit      = 50
	maxLimit          = 500
	autoFiveMinuteMax = 48 * time.Hour
	autoHourlyMax     = 31 * 24 * time.Hour
)

// Query kinds.
const (
	KindSummary     = "summary"
	KindTimeseries  = "timeseries"
	KindLeaderboard = "leaderboard"
)

// Group dimensions.
const (
	GroupKey      = "key"
	GroupModel    = "model"
	GroupProvider = "provider"
	GroupEffort   = "effort"
	GroupNone     = "none"
)

// Metrics.
const (
	MetricTotalTokens    = "total_tokens"
	MetricCost           = "est_cost_usd"
	MetricRequests       = "requests"
	MetricWeightedTokens = "weighted_tokens"
)

// BadRequestError is a query parameter error; the API answers 400 with its message.
type BadRequestError struct{ msg string }

func (e *BadRequestError) Error() string { return e.msg }

func badRequest(format string, args ...any) error {
	return &BadRequestError{msg: fmt.Sprintf(format, args...)}
}

// Query is a parsed and validated request.
type Query struct {
	Kind        string
	From, To    time.Time
	Granularity string // 5m, 1h, 1d or auto
	// Filters hold stored values; key labels are resolved to ids when the query runs.
	Keys, Models, Providers, Efforts []string
	GroupBy                          string
	Metric                           string
	Top, Limit                       int
	// relativeFrom/relativeTo are set when from/to were defaulted from now; the cache key then
	// says "now" so repeated default queries share one cached response.
	relativeFrom, relativeTo bool
}

// ParseQuery parses the query parameters of a kind of request.
func ParseQuery(kind string, values url.Values, now time.Time) (Query, error) {
	q := Query{Kind: kind, Granularity: "auto"}
	var err error
	q.To = now.UTC().Truncate(time.Second)
	q.relativeTo = true
	if raw := strings.TrimSpace(values.Get("to")); raw != "" {
		q.relativeTo = false
		if q.To, err = parseTime(raw); err != nil {
			return q, badRequest("to: %v", err)
		}
	}
	q.From = q.To.Add(-24 * time.Hour)
	q.relativeFrom = q.relativeTo
	if raw := strings.TrimSpace(values.Get("from")); raw != "" {
		q.relativeFrom = false
		if q.From, err = parseTime(raw); err != nil {
			return q, badRequest("from: %v", err)
		}
	}
	if !q.From.Before(q.To) {
		return q, badRequest("from must be before to")
	}
	if q.To.Sub(q.From) > maxRange {
		return q, badRequest("to - from must be at most 400d")
	}
	if raw := strings.TrimSpace(values.Get("granularity")); raw != "" {
		if _, ok := ParseGranularity(raw); !ok && raw != "auto" {
			return q, badRequest("granularity must be one of 5m, 1h, 1d, auto")
		}
		q.Granularity = raw
	}
	q.Keys = splitList(values.Get("keys"))
	q.Models = splitList(values.Get("models"))
	q.Providers = splitList(values.Get("providers"))
	q.Efforts = splitList(values.Get("efforts"))
	for i := range q.Efforts {
		q.Efforts[i] = strings.ToLower(q.Efforts[i])
	}

	switch kind {
	case KindTimeseries:
		q.GroupBy = pick(values.Get("group_by"), GroupNone)
		if !oneOf(q.GroupBy, GroupKey, GroupModel, GroupProvider, GroupEffort, GroupNone) {
			return q, badRequest("group_by must be one of key, model, provider, effort, none")
		}
		q.Metric = pick(values.Get("metric"), MetricTotalTokens)
		if q.Top, err = parseInt(values.Get("top"), defaultTop, 1, maxTop); err != nil {
			return q, badRequest("top: %v", err)
		}
	case KindLeaderboard:
		q.GroupBy = pick(values.Get("group_by"), GroupKey)
		if !oneOf(q.GroupBy, GroupKey, GroupModel, GroupProvider, GroupEffort) {
			return q, badRequest("group_by must be one of key, model, provider, effort")
		}
		q.Metric = pick(values.Get("sort"), MetricTotalTokens)
		if q.Limit, err = parseInt(values.Get("limit"), defaultLimit, 1, maxLimit); err != nil {
			return q, badRequest("limit: %v", err)
		}
	}
	if kind != KindSummary && !oneOf(q.Metric, MetricTotalTokens, MetricCost, MetricRequests, MetricWeightedTokens) {
		name := "metric"
		if kind == KindLeaderboard {
			name = "sort"
		}
		return q, badRequest("%s must be one of total_tokens, est_cost_usd, requests, weighted_tokens", name)
	}
	return q, nil
}

// cacheKey is the normalized form of q.
func (q Query) cacheKey() string {
	norm := func(v []string) string {
		c := append([]string(nil), v...)
		sort.Strings(c)
		return strings.Join(c, ",")
	}
	from, to := strconv.FormatInt(q.From.Unix(), 10), strconv.FormatInt(q.To.Unix(), 10)
	if q.relativeTo {
		to = "now"
	}
	if q.relativeFrom {
		from = "now-24h"
	}
	return strings.Join([]string{q.Kind, from, to,
		q.Granularity, norm(q.Keys), norm(q.Models), norm(q.Providers), norm(q.Efforts),
		q.GroupBy, q.Metric, strconv.Itoa(q.Top), strconv.Itoa(q.Limit)}, "|")
}

func parseTime(raw string) (time.Time, error) {
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return time.Unix(n, 0).UTC(), nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("must be RFC3339 or unix seconds")
	}
	return t.UTC().Truncate(time.Second), nil
}

func parseInt(raw string, def, lo, hi int) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("must be an integer between %d and %d", lo, hi)
	}
	return n, nil
}

func splitList(raw string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" && !seen[part] {
			seen[part] = true
			out = append(out, part)
		}
	}
	return out
}

func pick(raw, def string) string {
	if raw = strings.TrimSpace(raw); raw != "" {
		return raw
	}
	return def
}

func oneOf(v string, options ...string) bool {
	for _, o := range options {
		if v == o {
			return true
		}
	}
	return false
}

// chooseGranularity resolves the requested granularity for [from, to) and falls back to a coarser
// level while the bucket holding from starts before the level's retention cutoff.
func chooseGranularity(requested string, from, to, now time.Time, retention [numGranularities]time.Duration) Granularity {
	g, ok := ParseGranularity(requested)
	if !ok {
		switch span := to.Sub(from); {
		case span <= autoFiveMinuteMax:
			g = G5m
		case span <= autoHourlyMax:
			g = G1h
		default:
			g = G1d
		}
	}
	// The first bucket starts at g.Floor(from); it must still be retained, not just from itself.
	for g < G1d && retention[g] > 0 && g.Floor(from.Unix()) < now.Add(-retention[g]).Unix() {
		g++
	}
	return g
}
