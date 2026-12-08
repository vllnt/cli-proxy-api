package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	codexWhamUsageURL   = "https://chatgpt.com/backend-api/wham/usage"
	codexReconcileModel = "gpt-test-sol"
	codexOtherModel     = "gpt-test-astra"
	codexWeeklyReset    = 104 * time.Hour
)

func codexUsageBody(allowed, limitReached bool, primary, secondary int, additional string) string {
	reset := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	if additional == "" {
		additional = "[]"
	}
	return `{"plan_type":"plus","rate_limit":{"allowed":` + strconv.FormatBool(allowed) + `,"limit_reached":` + strconv.FormatBool(limitReached) +
		`,"primary_window":{"used_percent":` + strconv.Itoa(primary) + `,"limit_window_seconds":18000,"reset_after_seconds":3600,"reset_at":` + reset + `}` +
		`,"secondary_window":{"used_percent":` + strconv.Itoa(secondary) + `,"limit_window_seconds":604800,"reset_after_seconds":3600,"reset_at":` + reset + `}}` +
		`,"additional_rate_limits":` + additional + `}`
}

var codexHeadroomUsage = codexUsageBody(true, false, 0, 12, "")

type codexReconcileExecutor struct{ calls int }

func (*codexReconcileExecutor) Identifier() string { return "codex" }
func (e *codexReconcileExecutor) Execute(context.Context, *Auth, executor.Request, executor.Options) (executor.Response, error) {
	e.calls++
	return executor.Response{Payload: []byte(`{"ok":true}`)}, nil
}
func (*codexReconcileExecutor) ExecuteStream(context.Context, *Auth, executor.Request, executor.Options) (*executor.StreamResult, error) {
	return nil, errors.New("not used")
}
func (*codexReconcileExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) { return a, nil }
func (*codexReconcileExecutor) CountTokens(context.Context, *Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, errors.New("not used")
}
func (*codexReconcileExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not used")
}

type codexReconcileStore struct {
	CooldownStateStore
	fail bool
}

func (s *codexReconcileStore) Save(ctx context.Context, records []CooldownStateRecord) error {
	if s.fail {
		return errors.New("synthetic disk failure")
	}
	return s.CooldownStateStore.Save(ctx, records)
}

func newCodexReconcileAuth(id string) *Auth {
	return &Auth{
		ID: id, Provider: "codex", Status: StatusActive,
		Metadata:   map[string]any{"access_token": "synthetic-codex-token", "account_id": "synthetic-account"},
		Attributes: map[string]string{AttributeRuntimeOnly: "true"},
	}
}

// codexQuotaHoldFixture reproduces the production path: a Codex OAuth
// credential receives an upstream 429 usage_limit_reached with a multi-day
// reset, and the manager records the quota hold and persists it.
func codexQuotaHoldFixture(t *testing.T, modelLevel bool) (*Manager, *Auth, *codexReconcileStore, *config.Config) {
	t.Helper()
	ctx := context.Background()
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.Codex.ModelLevelCooling = modelLevel
	m := NewManager(nil, nil, nil)
	m.SetConfig(cfg)
	store := &codexReconcileStore{CooldownStateStore: NewFileCooldownStateStoreWithAuthDir(cfg.AuthDir, cfg.AuthDir)}
	if !m.SwapCooldownStateStore(ctx, store, false) {
		t.Fatal("cooldown store setup failed")
	}
	a, errRegister := m.Register(ctx, newCodexReconcileAuth(t.Name()))
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: codexReconcileModel}, {ID: codexOtherModel}})
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	m.RegisterExecutor(&codexReconcileExecutor{})
	retry := codexWeeklyReset
	m.MarkResult(ctx, Result{
		AuthID: a.ID, Provider: "codex", Model: codexReconcileModel, CredentialScope: !modelLevel, RetryAfter: &retry,
		Error: &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "The usage limit has been reached"},
	})
	if _, errExecute := m.Execute(ctx, []string{"codex"}, executor.Request{Model: codexReconcileModel}, executor.Options{}); errExecute == nil {
		t.Fatal("quota hold was not applied by the result path")
	}
	m.SetRoundTripperProvider(quotaUsageTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.String() != codexWhamUsageURL || r.Body != nil {
			t.Fatalf("unexpected provider request: %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer synthetic-codex-token" || r.Header.Get("Chatgpt-Account-Id") != "synthetic-account" {
			t.Fatal("usage read did not use the saved Codex credential")
		}
		if _, ok := r.Context().Deadline(); !ok {
			t.Fatal("quota read is not bounded")
		}
		return quotaUsageResponse(codexHeadroomUsage), nil
	}))
	return m, a, store, cfg
}

func codexHoldActive(m *Manager, id string) bool {
	got, _ := m.GetByID(id)
	if got.Quota.Exceeded {
		return true
	}
	now := time.Now()
	for _, state := range got.ModelStates {
		if state != nil && state.Quota.Exceeded && isModelStateActiveCooldown(state, now) {
			return true
		}
	}
	return false
}

// TestCodexQuotaReconcileClearsHoldAfterReset is the production regression: a
// reset redeemed upstream must let the operator's reconcile clear the local
// hold in memory, in routing, and in the durable cooldown store.
func TestCodexQuotaReconcileClearsHoldAfterReset(t *testing.T) {
	for _, modelLevel := range []bool{false, true} {
		t.Run(map[bool]string{false: "credential level", true: "model level"}[modelLevel], func(t *testing.T) {
			ctx := context.Background()
			m, a, store, cfg := codexQuotaHoldFixture(t, modelLevel)
			result, errReconcile := m.ReconcileClaudeQuotaByIndex(ctx, a.Index)
			if errReconcile != nil {
				t.Fatalf("reconcile failed: %v", errReconcile)
			}
			if result.Outcome != "reconciled" || result.RemainingQuotaBlocks != 0 {
				t.Fatalf("result=%+v", result)
			}
			if codexHoldActive(m, a.ID) {
				t.Fatal("quota cooldown remains in memory")
			}
			if registry.GetGlobalRegistry().IsModelQuotaExceededForClient(a.ID, codexReconcileModel) {
				t.Fatal("registry still projects the quota hold")
			}
			if _, errExecute := m.Execute(ctx, []string{"codex"}, executor.Request{Model: codexReconcileModel}, executor.Options{}); errExecute != nil {
				t.Fatalf("credential not selectable after reconcile: %v", errExecute)
			}
			reloaded := NewManager(nil, nil, nil)
			reloaded.SetConfig(cfg)
			if _, errRegister := reloaded.Register(ctx, newCodexReconcileAuth(a.ID)); errRegister != nil {
				t.Fatal(errRegister)
			}
			if !reloaded.SwapCooldownStateStore(ctx, store, false) {
				t.Fatal("reload store setup failed")
			}
			if errRestore := reloaded.RestoreCooldownStates(ctx); errRestore != nil {
				t.Fatal(errRestore)
			}
			if codexHoldActive(reloaded, a.ID) {
				t.Fatal("restart resurrected the cleared quota hold")
			}
		})
	}
}
