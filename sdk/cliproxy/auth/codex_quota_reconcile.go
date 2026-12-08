package auth

import (
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const codexUsageURL = "https://chatgpt.com/backend-api/wham/usage"

// codexRateLimit is one rate_limit object of the Codex usage read.
type codexRateLimit struct {
	allowed, limitReached bool
	used                  map[string]float64 // window name -> used_percent
	resetAt               map[string]int64   // window name -> unix seconds, when present
}

func (r codexRateLimit) exhausted() bool {
	if !r.allowed || r.limitReached {
		return true
	}
	for _, used := range r.used {
		if used >= 100 {
			return true
		}
	}
	return false
}

type codexAdditionalLimit struct {
	name      string
	exhausted bool
}

type codexQuotaUsage struct {
	base       codexRateLimit
	additional []codexAdditionalLimit
}

// observation proves headroom for a credential-level hold only from the base
// rate limit. A model-scoped hold also needs every additional limit whose name
// matches that model to have headroom.
func (u codexQuotaUsage) observation() quotaObservation {
	return quotaObservation{
		signals: u.signals(),
		restored: func(_ QuotaState, model string, _ time.Time) bool {
			if u.base.exhausted() {
				return false
			}
			if model == "" {
				return true
			}
			for _, limit := range u.additional {
				if limit.exhausted && codexLimitMatchesModel(limit.name, model) {
					return false
				}
			}
			return true
		},
	}
}

func (u codexQuotaUsage) signals() map[string]string {
	signals := map[string]string{
		"X-Codex-Usage-Source":  "wham_usage",
		"X-Codex-Allowed":       strconv.FormatBool(u.base.allowed),
		"X-Codex-Limit-Reached": strconv.FormatBool(u.base.limitReached),
	}
	for window, used := range u.base.used {
		prefix := "X-Codex-" + strings.ToUpper(window[:1]) + window[1:] + "-"
		signals[prefix+"Used-Percent"] = strconv.FormatFloat(used, 'f', -1, 64)
		if reset, ok := u.base.resetAt[window]; ok {
			signals[prefix+"Reset-At"] = strconv.FormatInt(reset, 10)
		}
	}
	return signals
}

// codexLimitMatchesModel matches loosely on purpose: an overlap keeps a hold,
// so a false match is conservative. An unnamed limit matches every model.
func codexLimitMatchesModel(limit, model string) bool {
	normalize := func(s string) string {
		return strings.Trim(strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
				return r
			}
			return '-'
		}, strings.ToLower(strings.TrimSpace(s))), "-")
	}
	l, m := normalize(limit), normalize(model)
	return l == "" || strings.Contains(m, l) || strings.Contains(l, m)
}

// parseCodexQuotaUsage accepts only an unambiguous body: strict field types,
// no duplicate keys, and a base rate limit with at least one window. Anything
// else is unknown and never clears a hold.
func parseCodexQuotaUsage(body []byte) (codexQuotaUsage, error) {
	root := ojson.ParseBytes(body)
	if !ojson.ValidBytes(body) || !codexUniqueObject(root) {
		return codexQuotaUsage{}, ErrQuotaUsageUnavailable
	}
	base, ok := parseCodexRateLimit(root.Get("rate_limit"))
	if !ok || len(base.used) == 0 {
		return codexQuotaUsage{}, ErrQuotaUsageUnavailable
	}
	usage := codexQuotaUsage{base: base}
	additional := root.Get("additional_rate_limits")
	if additional.Exists() && additional.Type != ojson.Null {
		valid := additional.IsArray()
		additional.ForEach(func(_, item ojson.Result) bool {
			name := item.Get("limit_name")
			if !codexUniqueObject(item) || name.Exists() && name.Type != ojson.Null && name.Type != ojson.String {
				valid = false
				return false
			}
			// A limit without a rate_limit object is unknown, so it counts as
			// exhausted for any model it matches.
			limit := codexAdditionalLimit{name: name.String(), exhausted: true}
			if rate := item.Get("rate_limit"); rate.Exists() && rate.Type != ojson.Null {
				parsed, okLimit := parseCodexRateLimit(rate)
				if !okLimit {
					valid = false
					return false
				}
				limit.exhausted = parsed.exhausted()
			}
			usage.additional = append(usage.additional, limit)
			return true
		})
		if !valid {
			return codexQuotaUsage{}, ErrQuotaUsageUnavailable
		}
	}
	return usage, nil
}

func parseCodexRateLimit(v ojson.Result) (codexRateLimit, bool) {
	allowed, limitReached := v.Get("allowed"), v.Get("limit_reached")
	if !codexUniqueObject(v) || !allowed.IsBool() || !limitReached.IsBool() {
		return codexRateLimit{}, false
	}
	r := codexRateLimit{allowed: allowed.Bool(), limitReached: limitReached.Bool(), used: map[string]float64{}, resetAt: map[string]int64{}}
	for _, window := range []string{"primary", "secondary"} {
		w := v.Get(window + "_window")
		if !w.Exists() || w.Type == ojson.Null {
			continue
		}
		used, reset := w.Get("used_percent"), w.Get("reset_at")
		if !codexUniqueObject(w) || used.Type != ojson.Number || used.Float() < 0 {
			return codexRateLimit{}, false
		}
		r.used[window] = used.Float()
		if reset.Exists() && reset.Type != ojson.Null {
			if reset.Type != ojson.Number {
				return codexRateLimit{}, false
			}
			r.resetAt[window] = reset.Int()
		}
	}
	return r, true
}

// codexUniqueObject rejects non-objects and repeated keys, so a duplicate field
// can never mask an exhausted value.
func codexUniqueObject(v ojson.Result) bool {
	if !v.IsObject() {
		return false
	}
	seen := make(map[string]bool)
	unique := true
	v.ForEach(func(key, _ ojson.Result) bool {
		if seen[key.String()] {
			unique = false
			return false
		}
		seen[key.String()] = true
		return true
	})
	return unique
}
