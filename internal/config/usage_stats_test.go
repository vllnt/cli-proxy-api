package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const usageStatsYAML = `
usage-stats:
  enabled: true
  path: /tmp/usage-test.db
  flush-interval: 5s
  retention:
    five-minute: 24h
    hourly: 0s
  weights: {input: 2, cache-read: 0}
  prices:
    - model: "model-a-*"
      input: 3
      output: 15
      cache-write: 3.75
      cache-read: 0.3
`

func TestUsageStatsParseLegacyAndV8(t *testing.T) {
	for name, raw := range map[string]string{
		"legacy": "port: 8317\n" + usageStatsYAML,
		"v8":     "config-version: 8\nserver:\n  port: 8317\n" + usageStatsYAML,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := ParseConfigBytes([]byte(raw))
			if err != nil {
				t.Fatalf("ParseConfigBytes() error = %v", err)
			}
			u := cfg.UsageStats
			if !u.IsEnabled() || u.Path != "/tmp/usage-test.db" || u.EffectiveFlushInterval() != 5*time.Second {
				t.Fatalf("usage-stats = %+v", u)
			}
			five, hourly, daily := u.EffectiveRetention()
			if five != 24*time.Hour || hourly != 0 || daily != DefaultUsageStatsDaily {
				t.Fatalf("retention = %v %v %v", five, hourly, daily)
			}
			in, out, cw, cr := u.Weights.Resolved()
			if in != 2 || out != 1 || cw != 1 || cr != 0 {
				t.Fatalf("weights = %v %v %v %v", in, out, cw, cr)
			}
			if len(u.Prices) != 1 || u.Prices[0] != (UsageStatsPrice{Model: "model-a-*", Input: 3, Output: 15, CacheWrite: 3.75, CacheRead: 0.3}) {
				t.Fatalf("prices = %+v", u.Prices)
			}
		})
	}
}

func TestUsageStatsLoadFileKeepsSection(t *testing.T) {
	for name, raw := range map[string]string{
		"legacy": "port: 8317\n" + usageStatsYAML,
		"v8":     "config-version: 8\nserver:\n  port: 8317\n" + usageStatsYAML,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("LoadConfig() error = %v", err)
			}
			if cfg.Port != 8317 || len(cfg.UsageStats.Prices) != 1 {
				t.Fatalf("config not loaded: port=%d usage-stats=%+v", cfg.Port, cfg.UsageStats)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "usage-stats:") || strings.Contains(string(data), "# usage-stats:") {
				t.Fatalf("usage-stats section was not kept as is:\n%s", data)
			}
		})
	}
}

func TestUsageStatsMigrationKeepsSection(t *testing.T) {
	out, _, err := NormalizeConfigLayout([]byte("port: 8317\n"+usageStatsYAML), true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains("\n"+string(out), "\nusage-stats:") || strings.Contains(string(out), "# usage-stats") {
		t.Fatalf("migration did not keep usage-stats:\n%s", out)
	}
	cfg, err := ParseConfigBytes(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.UsageStats.Prices) != 1 || cfg.Port != 8317 {
		t.Fatalf("migrated config lost values: %+v", cfg.UsageStats)
	}
}

func TestUsageStatsDefaults(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte("port: 8317\n"))
	if err != nil {
		t.Fatal(err)
	}
	u := cfg.UsageStats
	if !u.IsEnabled() || u.EffectiveFlushInterval() != DefaultUsageStatsFlushInterval {
		t.Fatalf("defaults = %+v", u)
	}
	if got := u.EffectivePath("/data/auths"); got != filepath.Join("/data/auths", DefaultUsageStatsFile) {
		t.Fatalf("EffectivePath = %q", got)
	}
	five, hourly, daily := u.EffectiveRetention()
	if five != 7*24*time.Hour || hourly != 90*24*time.Hour || daily != 400*24*time.Hour {
		t.Fatalf("retention = %v %v %v", five, hourly, daily)
	}
}

func TestUsageStatsValidation(t *testing.T) {
	for name, section := range map[string]string{
		"flush too short": "usage-stats: {flush-interval: 10ms}",
		"bad retention":   "usage-stats: {retention: {hourly: soon}}",
		"neg retention":   "usage-stats: {retention: {daily: -1h}}",
		"neg weight":      "usage-stats: {weights: {input: -1}}",
		"empty model":     "usage-stats: {prices: [{model: '', input: 1}]}",
		"neg price":       "usage-stats: {prices: [{model: 'a', output: -1}]}",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseConfigBytes([]byte("port: 8317\n" + section + "\n")); err == nil || !strings.Contains(err.Error(), "usage-stats") {
				t.Fatalf("error = %v, want a usage-stats validation error", err)
			}
		})
	}
}

// Operators enable custom settings by uncommenting the example block; it must load as written.
func TestUsageStatsExampleUncommentsAndLoads(t *testing.T) {
	example, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.ReplaceAll(string(example), "\r\n", "\n"), "\n")
	start := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "# usage-stats:") {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatal("config.example.yaml is missing the usage-stats example")
	}
	for i := start; i < len(lines) && strings.HasPrefix(lines[i], "#"); i++ {
		lines[i] = strings.TrimPrefix(strings.TrimPrefix(lines[i], "#"), " ")
	}
	cfg, err := ParseConfigBytes([]byte(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatalf("uncommented example must load: %v", err)
	}
	u := cfg.UsageStats
	if !u.IsEnabled() || len(u.Prices) != 1 || u.Prices[0].Output != 15 || u.EffectiveFlushInterval() != 10*time.Second {
		t.Fatalf("usage-stats example = %+v", u)
	}
}
