package executor

import "testing"

func TestClaudeSonnet56ModelRules(t *testing.T) {
	for _, model := range []string{"claude-sonnet-5-6", "claude-sonnet-5-6[1m]", "claude-sonnet-5-6-20261221", "Claude-Sonnet-5-6", "anthropic/claude-sonnet-5-6"} {
		if !isClaudeSonnet56Model(model) {
			t.Errorf("isClaudeSonnet56Model(%q) = false, want true", model)
		}
		if isClaudeSonnet5Model(model) {
			t.Errorf("isClaudeSonnet5Model(%q) = true: Sonnet 5.6 must not be treated as Sonnet 5", model)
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
		if claudeThinkingTypeAcceptsBlockBinding(model, "enabled") {
			t.Errorf("claudeThinkingTypeAcceptsBlockBinding(%q, enabled) = true, want false (adaptive-only)", model)
		}
		if !claudeThinkingTypeAcceptsBlockBinding(model, "adaptive") {
			t.Errorf("claudeThinkingTypeAcceptsBlockBinding(%q, adaptive) = false, want true", model)
		}
	}
	for _, model := range []string{"claude-opus-5-6", "claude-opus-5-6[1m]"} {
		if claudeThinkingTypeAcceptsBlockBinding(model, "enabled") {
			t.Errorf("claudeThinkingTypeAcceptsBlockBinding(%q, enabled) = true, want false (adaptive-only)", model)
		}
	}
	for _, model := range []string{"claude-sonnet-5", "claude-sonnet-5-20260401", "claude-sonnet-5[1m]"} {
		if !isClaudeSonnet5Model(model) {
			t.Errorf("isClaudeSonnet5Model(%q) = false, want true", model)
		}
	}
	for _, model := range []string{"claude-sonnet-5-5", "claude-sonnet-5", "claude-sonnet-5-60", "claude-opus-5-6"} {
		if isClaudeSonnet56Model(model) {
			t.Errorf("isClaudeSonnet56Model(%q) = true, want false", model)
		}
	}
}
