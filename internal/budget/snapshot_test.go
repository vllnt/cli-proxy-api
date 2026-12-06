package budget

import (
	"context"
	"testing"
)

func TestLabelUsageReportsMostUsedRule(t *testing.T) {
	e, _, _ := newTestEngine(t, budgetsFor("team-x",
		rl("*", "day", 1000, "enforce"),
		rl("claude-*", "week", 100, ""),
	))
	if _, ok := e.LabelUsage("team-y"); ok {
		t.Fatal("a label without rules must report no budget")
	}
	got, ok := e.LabelUsage("team-x")
	if !ok || got.UsedPct != 0 {
		t.Fatalf("untouched budget = %+v ok=%v", got, ok)
	}
	e.HandleUsage(context.Background(), rec(keyX, "claude-fable-5", 50))
	got, ok = e.LabelUsage("team-x")
	if !ok || got.Window != "week" || got.Limit != 100 || got.Mode != "observe" || got.UsedPct != 0.5 {
		t.Fatalf("LabelUsage = %+v ok=%v, want the week rule at 50%%", got, ok)
	}
	if New().Enabled() {
		t.Fatal("a fresh engine must be disabled")
	}
	if _, ok := New().LabelUsage("team-x"); ok {
		t.Fatal("an engine without policy must report no budget")
	}
}
