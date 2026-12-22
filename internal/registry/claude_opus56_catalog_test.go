package registry

import "testing"

// Opus 5.6 must be in the embedded Claude catalog: the deployment runs with
// --local-model, so a model missing here answers "unknown provider".
func TestClaudeOpus56InEmbeddedCatalog(t *testing.T) {
	info := LookupStaticModelInfoByChannel("claude-opus-5-6", "claude")
	if info == nil {
		t.Fatal("claude-opus-5-6 missing from the embedded Claude catalog")
	}
	if info.ContextLength != 1000000 || info.MaxCompletionTokens != 128000 {
		t.Fatalf("limits = %d/%d, want 1000000/128000", info.ContextLength, info.MaxCompletionTokens)
	}
	if info.Thinking == nil || info.Thinking.ZeroAllowed || !info.Thinking.DynamicAllowed {
		t.Fatalf("thinking = %+v, want adaptive-only (zero not allowed, dynamic allowed)", info.Thinking)
	}
	if prev := LookupStaticModelInfoByChannel("claude-opus-5-5", "claude"); prev == nil || prev.ID != "claude-opus-5-5" {
		t.Fatalf("claude-opus-5-5 must stay in the catalog, got %+v", prev)
	}
}
