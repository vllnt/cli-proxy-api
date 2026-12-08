package auth

import (
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const codexUsageURL = "https://chatgpt.com/backend-api/wham/usage"

// codexCapacityCooldownKey marks, in a model's LastError metadata, a transient
// capacity cooldown that a later model-local quota limit merged with.
const codexCapacityCooldownKey = "capacity_cooldown_until"

// codexRateLimit is one rate_limit object of the Codex usage read.
type codexRateLimit struct {
	allowed, limitReached bool
	used                  map[string]float64 // window name -> used_percent
	resetAt               map[string]int64   // window name -> unix seconds, when present
}

// headroom reports proven headroom at now: allowed, not reached, at least one
// window, and every window below 100%. A window whose reset_at is not after now
// describes an elapsed window, so it is unknown rather than proof. A nil limit
// is unknown.
func (r *codexRateLimit) headroom(now time.Time) bool {
	if r == nil || !r.allowed || r.limitReached || len(r.used) == 0 {
		return false
	}
	for window, used := range r.used {
		if used >= 100 {
			return false
		}
		if reset, ok := r.resetAt[window]; ok && !time.Unix(reset, 0).After(now) {
			return false
		}
	}
	return true
}

type codexAdditionalLimit struct {
	name string
	rate *codexRateLimit // nil when the limit has no rate_limit object
}

type codexQuotaUsage struct {
	base       codexRateLimit
	additional []codexAdditionalLimit
}

// observation proves headroom only when the base rate limit has it and so do
// the additional limits that could have caused the hold: all of them for a
// credential-level hold, those whose name matches the model for a model hold.
func (u codexQuotaUsage) observation() quotaObservation {
	return quotaObservation{
		signals: u.signals(),
		restored: func(_ QuotaState, model string, now time.Time) bool {
			if !u.base.headroom(now) {
				return false
			}
			for _, limit := range u.additional {
				if (model == "" || codexLimitMatchesModel(limit.name, model)) && !limit.rate.headroom(now) {
					return false
				}
			}
			return true
		},
		modelQuotaOnly: codexModelHoldIsQuotaOnly,
	}
}

// codexModelHoldIsQuotaOnly reports whether a model's cooldown is explained by
// its quota hold alone. A transient capacity rejection recorded before or after
// the quota limit, or any deadline beyond the quota recovery, belongs to
// another cause that clearing the model state would erase.
func codexModelHoldIsQuotaOnly(state *ModelState, now time.Time) bool {
	return !isTransientRateLimitResultError(state.LastError) && !state.NextRetryAfter.After(state.Quota.NextRecoverAt) &&
		!codexCapacityCooldownUntil(state.LastError).After(now)
}

// markCodexCapacityCooldown keeps a live transient capacity cooldown on record
// when a model-local quota limit replaces the model's last error. LastError is
// persisted with the cooldown, so the cause survives a restart.
func markCodexCapacityCooldown(state *ModelState, prev *Error, prevRetryAfter, now time.Time) {
	until := codexCapacityCooldownUntil(prev)
	if isTransientRateLimitResultError(prev) && prevRetryAfter.After(until) {
		until = prevRetryAfter
	}
	if state.LastError == nil || !until.After(now) {
		return
	}
	if state.LastError.Metadata == nil {
		state.LastError.Metadata = make(map[string]string, 1)
	}
	state.LastError.Metadata[codexCapacityCooldownKey] = until.UTC().Format(time.RFC3339Nano)
}

func codexCapacityCooldownUntil(err *Error) time.Time {
	if err == nil {
		return time.Time{}
	}
	until, _ := time.Parse(time.RFC3339Nano, err.Metadata[codexCapacityCooldownKey])
	return until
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
			// A limit without a rate_limit object stays unknown (nil).
			limit := codexAdditionalLimit{name: name.String()}
			if rate := item.Get("rate_limit"); rate.Exists() && rate.Type != ojson.Null {
				parsed, okLimit := parseCodexRateLimit(rate)
				if !okLimit {
					valid = false
					return false
				}
				limit.rate = &parsed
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
