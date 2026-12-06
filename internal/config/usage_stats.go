package config

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"
)

// Usage stats defaults.
const (
	DefaultUsageStatsFile          = "usage-stats.db"
	DefaultUsageStatsFlushInterval = 10 * time.Second
	DefaultUsageStatsFiveMinute    = 7 * 24 * time.Hour
	DefaultUsageStatsHourly        = 90 * 24 * time.Hour
	DefaultUsageStatsDaily         = 400 * 24 * time.Hour
	minUsageStatsFlushInterval     = time.Second
	maxUsageStatsFlushInterval     = time.Hour
)

// UsageStatsRetention sets how long each bucket granularity is kept. "0" keeps it forever.
// Empty values take the defaults (7d, 90d, 400d).
type UsageStatsRetention struct {
	FiveMinute string `yaml:"five-minute,omitempty" json:"five-minute,omitempty"`
	Hourly     string `yaml:"hourly,omitempty" json:"hourly,omitempty"`
	Daily      string `yaml:"daily,omitempty" json:"daily,omitempty"`
}

// UsageStatsPrice is the USD price per 1M tokens for models matching Model ("*" wildcard).
type UsageStatsPrice struct {
	Model      string  `yaml:"model" json:"model"`
	Input      float64 `yaml:"input" json:"input"`
	Output     float64 `yaml:"output" json:"output"`
	CacheWrite float64 `yaml:"cache-write" json:"cache-write"`
	CacheRead  float64 `yaml:"cache-read" json:"cache-read"`
}

// UsageStatsConfig configures the persistent per-client-key usage statistics (top-level usage-stats).
type UsageStatsConfig struct {
	// Enabled defaults to true when unset.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Path of the bbolt file. Empty means <auth-dir>/usage-stats.db.
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
	// FlushInterval is how often pending counters are added to the file. Default 10s.
	FlushInterval string              `yaml:"flush-interval,omitempty" json:"flush-interval,omitempty"`
	Retention     UsageStatsRetention `yaml:"retention,omitempty" json:"retention,omitempty"`
	// Weights for the weighted quota share. Unset weights mirror the api-key-budgets defaults.
	Weights APIKeyBudgetWeights `yaml:"weights,omitempty" json:"weights,omitempty"`
	// Prices are matched in order; the first matching pattern wins.
	Prices []UsageStatsPrice `yaml:"prices,omitempty" json:"prices,omitempty"`
}

// IsEnabled reports whether usage stats are on (default true).
func (c UsageStatsConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// EffectivePath returns the configured file path, or <auth-dir>/usage-stats.db.
func (c UsageStatsConfig) EffectivePath(authDir string) string {
	if p := strings.TrimSpace(c.Path); p != "" {
		return p
	}
	base := strings.TrimSpace(authDir)
	if base == "" {
		base = DefaultAuthDir
	}
	return filepath.Join(base, DefaultUsageStatsFile)
}

// EffectiveFlushInterval returns the flush interval with the default applied.
// Call Validate first; an invalid value falls back to the default.
func (c UsageStatsConfig) EffectiveFlushInterval() time.Duration {
	d, err := parseUsageStatsDuration(c.FlushInterval, DefaultUsageStatsFlushInterval)
	if err != nil || d < minUsageStatsFlushInterval || d > maxUsageStatsFlushInterval {
		return DefaultUsageStatsFlushInterval
	}
	return d
}

// EffectiveRetention returns the 5m, 1h and 1d retention (0 = forever) with defaults applied.
func (c UsageStatsConfig) EffectiveRetention() (fiveMinute, hourly, daily time.Duration) {
	pick := func(raw string, def time.Duration) time.Duration {
		d, err := parseUsageStatsDuration(raw, def)
		if err != nil || d < 0 {
			return def
		}
		return d
	}
	return pick(c.Retention.FiveMinute, DefaultUsageStatsFiveMinute),
		pick(c.Retention.Hourly, DefaultUsageStatsHourly),
		pick(c.Retention.Daily, DefaultUsageStatsDaily)
}

func parseUsageStatsDuration(raw string, def time.Duration) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	return time.ParseDuration(raw)
}

// ValidateUsageStats checks the usage-stats section.
func (cfg *Config) ValidateUsageStats() error {
	if cfg == nil {
		return nil
	}
	c := cfg.UsageStats
	const path = "usage-stats"
	if raw := strings.TrimSpace(c.FlushInterval); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < minUsageStatsFlushInterval || d > maxUsageStatsFlushInterval {
			return fmt.Errorf("%s.flush-interval must be a duration between 1s and 1h", path)
		}
	}
	for _, r := range []struct{ name, value string }{
		{"five-minute", c.Retention.FiveMinute}, {"hourly", c.Retention.Hourly}, {"daily", c.Retention.Daily},
	} {
		if raw := strings.TrimSpace(r.value); raw != "" {
			if d, err := time.ParseDuration(raw); err != nil || d < 0 {
				return fmt.Errorf("%s.retention.%s must be a duration >= 0 (0 keeps forever)", path, r.name)
			}
		}
	}
	for _, w := range []struct {
		name  string
		value *float64
	}{
		{"input", c.Weights.Input}, {"output", c.Weights.Output},
		{"cache-write", c.Weights.CacheWrite}, {"cache-read", c.Weights.CacheRead},
	} {
		if w.value != nil && !finiteNonNegative(*w.value) {
			return fmt.Errorf("%s.weights.%s must be a finite number >= 0", path, w.name)
		}
	}
	for i, p := range c.Prices {
		if strings.TrimSpace(p.Model) == "" {
			return fmt.Errorf("%s.prices[%d].model must not be empty", path, i)
		}
		for _, v := range []float64{p.Input, p.Output, p.CacheWrite, p.CacheRead} {
			if !finiteNonNegative(v) {
				return fmt.Errorf("%s.prices[%d]: prices must be finite numbers >= 0", path, i)
			}
		}
	}
	return nil
}

func finiteNonNegative(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}
