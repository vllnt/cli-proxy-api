package registry

import "testing"

// Sonnet 5.6 must be in the embedded Claude catalog: the deployment runs with
// --local-model, so a model missing here answers "unknown provider".
func TestClaudeSonnet56InEmbeddedCatalog(t *testing.T) {
	info := LookupStaticModelInfoByChannel("claude-sonnet-5-6", "claude")
	if info == nil {
		t.Fatal("claude-sonnet-5-6 missing from the embedded Claude catalog")
	}
	if info.ContextLength != 1000000 || info.MaxCompletionTokens != 128000 {
		t.Fatalf("limits = %d/%d, want 1000000/128000", info.ContextLength, info.MaxCompletionTokens)
	}
	if info.Thinking == nil || info.Thinking.ZeroAllowed || !info.Thinking.DynamicAllowed {
		t.Fatalf("thinking = %+v, want adaptive-only (zero not allowed, dynamic allowed)", info.Thinking)
	}
	for _, id := range []string{"claude-sonnet-5-5", "claude-opus-5-6"} {
		if prev := LookupStaticModelInfoByChannel(id, "claude"); prev == nil || prev.ID != id {
			t.Fatalf("%s must stay in the catalog, got %+v", id, prev)
		}
	}
}
