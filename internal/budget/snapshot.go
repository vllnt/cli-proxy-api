package budget

import "github.com/router-for-me/CLIProxyAPI/v8/internal/config"

// LabelUsage is a read-only view of a label's most used budget rule in its current window.
type LabelUsage struct {
	// UsedPct is used / limit (1 = the limit is reached; it can exceed 1 in observe mode).
	UsedPct float64
	Window  string
	// Limit is in whole weighted tokens.
	Limit int64
	Mode  string
}

// LabelUsage returns the rule of label with the highest used share in its current window, and false
// when the label has no rule. It never creates counters, loads from the store or blocks on I/O, so it
// only sees what this process has counted (including a persisted total it has already loaded).
func (e *Engine) LabelUsage(label string) (usage LabelUsage, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			e.recovered("snapshot", r)
			usage, ok = LabelUsage{}, false
		}
	}()
	if e == nil {
		return LabelUsage{}, false
	}
	pol := e.pol.Load()
	if pol == nil {
		return LabelUsage{}, false
	}
	now := e.now()
	for _, r := range pol.rules[label] {
		start, _, inWindow := WindowBounds(r.window, pol.loc, now)
		if !inWindow || r.limitMilli <= 0 {
			continue
		}
		var used int64
		e.mu.RLock()
		if c := e.counters[counterKey{label: label, ruleID: r.id, start: start.Unix()}]; c != nil {
			used = c.used.Load()
		}
		e.mu.RUnlock()
		pct := float64(used) / float64(r.limitMilli)
		if !ok || pct > usage.UsedPct {
			mode := config.APIKeyBudgetModeObserve
			if r.enforce {
				mode = config.APIKeyBudgetModeEnforce
			}
			usage = LabelUsage{UsedPct: pct, Window: r.window, Limit: r.limitMilli / milliPerToken, Mode: mode}
			ok = true
		}
	}
	return usage, ok
}
