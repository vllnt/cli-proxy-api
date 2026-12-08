package usagestats

import (
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// A display name from access.api-key-names replaces the policy label in every response, applies on
// hot reload without splitting history, and both the name and the old label still work as filters.
func TestAPIKeyNamesOverrideLabelsAndFilter(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "usage-stats.db")
	s := seedQueryData(t, func(u *config.UsageStatsConfig) { u.Path = storePath })

	cfg := testConfig(dir, func(u *config.UsageStatsConfig) { u.Path = storePath })
	cfg.APIKeyNames = map[string]string{
		HashedKeyID(credTeamA): "build box",
		HashedKeyID(credBatch): "batch runner",
		"key-00000000":         "stale entry",
	}
	s.Apply(cfg)

	want := map[string]string{HashedKeyID(credTeamA): "build box", HashedKeyID(credCIBot): "ci-bot", HashedKeyID(credBatch): "batch runner"}
	out := summary(t, s, halfDay)
	if len(out.Dimensions.Keys) != len(want) {
		t.Fatalf("keys = %+v", out.Dimensions.Keys)
	}
	for _, k := range out.Dimensions.Keys {
		if want[k.ID] != k.Label {
			t.Fatalf("key %s label = %q, want %q", k.ID, k.Label, want[k.ID])
		}
	}
	board := leaderboard(t, s, halfDay+"&group_by=key")
	for _, row := range board.Rows {
		if want[row.ID] != row.Label {
			t.Fatalf("leaderboard row %s label = %q, want %q", row.ID, row.Label, want[row.ID])
		}
	}
	series := timeseries(t, s, halfDay+"&group_by=key")
	for _, sr := range series.Series {
		if sr.ID != "other" && want[sr.ID] != sr.Label {
			t.Fatalf("series %s label = %q, want %q", sr.ID, sr.Label, want[sr.ID])
		}
	}

	for _, filter := range []string{"build%20box", "team-a", HashedKeyID(credTeamA)} {
		got := summary(t, s, halfDay+"&keys="+filter)
		if got.Totals.Requests != 1 || got.Totals.TotalTokens != 1100 {
			t.Fatalf("keys=%s totals = %+v", filter, got.Totals)
		}
	}
}
