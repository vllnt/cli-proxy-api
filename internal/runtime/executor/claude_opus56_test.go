package executor

import "testing"

func TestClaudeOpus56ModelRules(t *testing.T) {
	for _, model := range []string{"claude-opus-5-6", "claude-opus-5-6[1m]", "claude-opus-5-6-20261221", "Claude-Opus-5-6", "anthropic/claude-opus-5-6"} {
		if !isClaudeOpus56Model(model) {
			t.Errorf("isClaudeOpus56Model(%q) = false, want true", model)
		}
		if isClaudeOpus55Model(model) {
			t.Errorf("isClaudeOpus55Model(%q) = true: Opus 5.6 must not get the Opus 5.5 refusal fallback", model)
		}
		if !isClaudePreservedThinkingModel(model) {
			t.Errorf("isClaudePreservedThinkingModel(%q) = false, want true", model)
		}
		if !claudeModelUsesProgressDisplay(model) {
			t.Errorf("claudeModelUsesProgressDisplay(%q) = false, want true", model)
		}
		if !claudeModelHasPerTurnEffort(model) {
			t.Errorf("claudeModelHasPerTurnEffort(%q) = false, want true", model)
		}
	}
	for _, model := range []string{"claude-opus-5-5", "claude-opus-5", "claude-opus-5-60", "claude-sonnet-5-6"} {
		if isClaudeOpus56Model(model) {
			t.Errorf("isClaudeOpus56Model(%q) = true, want false", model)
		}
	}
}
