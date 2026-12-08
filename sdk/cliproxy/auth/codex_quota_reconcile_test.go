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
			result, errReconcile := m.ReconcileQuotaByIndex(ctx, a.Index)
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

func codexServeUsage(m *Manager, status int, body string) *int {
	calls := new(int)
	m.SetRoundTripperProvider(quotaUsageTransport(func(*http.Request) (*http.Response, error) {
		*calls++
		response := quotaUsageResponse(body)
		response.StatusCode = status
		return response, nil
	}))
	return calls
}

func TestCodexQuotaReconcileKeepsUnprovenHolds(t *testing.T) {
	exhaustedLimit := func(name string) string {
		return `[{"limit_name":"` + name + `","metered_feature":"synthetic","rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"reset_at":null}}}]`
	}
	for _, tc := range []struct {
		name, body string
		modelLevel bool
		outcome    string
		cleared    []string // models selectable afterwards
	}{
		{"limit reached", codexUsageBody(true, true, 0, 0, ""), true, "blocked", nil},
		{"not allowed", codexUsageBody(false, false, 0, 0, ""), true, "blocked", nil},
		{"primary window full", codexUsageBody(true, false, 100, 0, ""), true, "blocked", nil},
		{"secondary window full", codexUsageBody(true, false, 0, 100, ""), false, "blocked", nil},
		{"matching additional limit exhausted", codexUsageBody(true, false, 0, 0, exhaustedLimit("GPT_Test_Sol")), true, "blocked", nil},
		{"unknown matching additional limit", codexUsageBody(true, false, 0, 0, `[{"limit_name":"gpt-test-sol","rate_limit":null}]`), true, "blocked", nil},
		{"unrelated additional limit exhausted", codexUsageBody(true, false, 0, 0, exhaustedLimit("other-family")), true, "reconciled", []string{codexReconcileModel}},
		// A credential-scoped 429 is a credential-level hold: base headroom
		// alone proves it, including its propagated copy on the 429 model.
		{"credential hold follows base headroom", codexUsageBody(true, false, 0, 0, exhaustedLimit("gpt-test-sol")), false, "reconciled", []string{codexReconcileModel, codexOtherModel}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			m, a, _, _ := codexQuotaHoldFixture(t, tc.modelLevel)
			codexServeUsage(m, http.StatusOK, tc.body)
			result, errReconcile := m.ReconcileQuotaByIndex(ctx, a.Index)
			if errReconcile != nil || result.Outcome != tc.outcome {
				t.Fatalf("result=%+v err=%v", result, errReconcile)
			}
			got, _ := m.GetByID(a.ID)
			if got.QuotaReconcile.Status != tc.outcome || got.Quota.Signals["X-Codex-Usage-Source"] != "wham_usage" {
				t.Fatalf("observation not recorded: %+v %v", got.QuotaReconcile, got.Quota.Signals)
			}
			for _, model := range []string{codexReconcileModel, codexOtherModel} {
				want := false
				for _, cleared := range tc.cleared {
					want = want || cleared == model
				}
				if tc.modelLevel && model == codexOtherModel {
					want = true // never held
				}
				_, errExecute := m.Execute(ctx, []string{"codex"}, executor.Request{Model: model}, executor.Options{})
				if (errExecute == nil) != want {
					t.Fatalf("model %s selectable=%v want %v: %v", model, errExecute == nil, want, errExecute)
				}
			}
		})
	}
}

func TestCodexQuotaReconcileProviderErrorsKeepHold(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"server error", codexHeadroomUsage, http.StatusInternalServerError},
		{"unauthorized", codexHeadroomUsage, http.StatusUnauthorized},
		{"redirect", codexHeadroomUsage, http.StatusFound},
		{"not json", `<html>`, http.StatusOK},
		{"missing rate limit", `{"plan_type":"plus"}`, http.StatusOK},
		{"no windows", `{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":null}}`, http.StatusOK},
		{"string bool", `{"rate_limit":{"allowed":"true","limit_reached":false,"primary_window":{"used_percent":0}}}`, http.StatusOK},
		{"string percent", `{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":"0"}}}`, http.StatusOK},
		{"negative percent", `{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":-1}}}`, http.StatusOK},
		{"string reset", `{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0,"reset_at":"soon"}}}`, http.StatusOK},
		{"duplicate flag", `{"rate_limit":{"allowed":true,"limit_reached":true,"limit_reached":false,"primary_window":{"used_percent":0}}}`, http.StatusOK},
		{"duplicate window", `{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":100},"primary_window":{"used_percent":0}}}`, http.StatusOK},
		{"additional not array", `{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0}},"additional_rate_limits":{}}`, http.StatusOK},
		{"additional bad name", `{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0}},"additional_rate_limits":[{"limit_name":7}]}`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, a, _, _ := codexQuotaHoldFixture(t, false)
			calls := codexServeUsage(m, tc.status, tc.body)
			result, errReconcile := m.ReconcileQuotaByIndex(context.Background(), a.Index)
			if result != nil || !errors.Is(errReconcile, ErrQuotaUsageUnavailable) || *calls != 1 {
				t.Fatalf("result=%+v err=%v calls=%d", result, errReconcile, *calls)
			}
			got, _ := m.GetByID(a.ID)
			if !codexHoldActive(m, a.ID) || got.QuotaReconcile.Status != "provider_error" {
				t.Fatalf("failed read changed routing: %+v", got.QuotaReconcile)
			}
		})
	}
}

func TestCodexQuotaReconcileRejectsStaleCredential(t *testing.T) {
	m, a, _, _ := codexQuotaHoldFixture(t, false)
	m.SetRoundTripperProvider(quotaUsageTransport(func(*http.Request) (*http.Response, error) {
		updated, _ := m.GetByID(a.ID)
		updated.Metadata["access_token"] = "replacement-codex-token"
		if _, errUpdate := m.Update(context.Background(), updated); errUpdate != nil {
			t.Fatal(errUpdate)
		}
		return quotaUsageResponse(codexHeadroomUsage), nil
	}))
	if result, errReconcile := m.ReconcileQuotaByIndex(context.Background(), a.Index); result != nil || !errors.Is(errReconcile, ErrQuotaObservationStale) {
		t.Fatalf("result=%+v err=%v", result, errReconcile)
	}
	if !codexHoldActive(m, a.ID) {
		t.Fatal("stale observation cleared the hold of a replaced credential")
	}
}

func TestCodexQuotaReconcilePersistenceFailureIsPartial(t *testing.T) {
	ctx := context.Background()
	m, a, store, _ := codexQuotaHoldFixture(t, false)
	store.fail = true
	result, errReconcile := m.ReconcileQuotaByIndex(ctx, a.Index)
	if result == nil || result.Outcome != "reconciled" || !errors.Is(errReconcile, ErrQuotaPersistence) {
		t.Fatalf("result=%+v err=%v", result, errReconcile)
	}
	if codexHoldActive(m, a.ID) {
		t.Fatal("runtime routing not applied before the failed write")
	}
	got, _ := m.GetByID(a.ID)
	if !got.QuotaReconcile.PersistencePending || got.QuotaReconcile.Status != "persistence_failed" {
		t.Fatalf("pending persistence hidden: %+v", got.QuotaReconcile)
	}
	records, errLoad := store.Load(ctx)
	if errLoad != nil || len(records) == 0 {
		t.Fatalf("durable hold should survive the failed write: %v %d", errLoad, len(records))
	}
	store.fail = false
	if _, errRetry := m.ReconcileQuotaByIndex(ctx, a.Index); errRetry != nil {
		t.Fatalf("persistence retry failed: %v", errRetry)
	}
	if got, _ = m.GetByID(a.ID); got.QuotaReconcile.PersistencePending {
		t.Fatal("persistence retry left the pending flag set")
	}
}

func TestCodexQuotaReconcilePreservesNonQuotaRestrictions(t *testing.T) {
	ctx := context.Background()
	m, a, _, _ := codexQuotaHoldFixture(t, true)
	retry := time.Hour
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: codexOtherModel, RetryAfter: &retry,
		Error: &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "independent capacity failure"}})
	m.mu.Lock()
	m.auths[a.ID].ModelStates[codexReconcileModel].forceCooldownSeeded = true
	m.auths[a.ID].ModelStates[codexReconcileModel].forceCooldownUntil = time.Now().Add(time.Hour)
	m.mu.Unlock()
	codexServeUsage(m, http.StatusOK, codexHeadroomUsage)
	result, errReconcile := m.ReconcileQuotaByIndex(ctx, a.Index)
	if errReconcile != nil || result.Outcome != "blocked" {
		t.Fatalf("result=%+v err=%v", result, errReconcile)
	}
	for _, model := range []string{codexReconcileModel, codexOtherModel} {
		if _, errExecute := m.Execute(ctx, []string{"codex"}, executor.Request{Model: model}, executor.Options{}); errExecute == nil {
			t.Fatalf("non-quota or forced restriction on %s was cleared", model)
		}
	}
}

func TestCodexQuotaReconcileEligibility(t *testing.T) {
	siwc := newCodexReconcileAuth("siwc")
	siwc.Attributes["use_siwc"] = "true"
	siwc.Metadata["siwc"] = map[string]any{"access_token": "synthetic-siwc-token"}
	apiKey := newCodexReconcileAuth("api-key")
	apiKey.Attributes[AttributeAuthKind] = AuthKindAPIKey
	for _, a := range []*Auth{siwc, apiKey} {
		if quotaReconcileEligible(a) {
			t.Fatalf("%s must not be reconcilable", a.ID)
		}
	}
	if !quotaReconcileEligible(newCodexReconcileAuth("oauth")) {
		t.Fatal("Codex OAuth credential must be reconcilable")
	}
}

// TestCodexQuotaAutomaticRevalidation runs the refresh loop's quota job, the
// same guarded read as the endpoint, so a held credential recovers unattended.
func TestCodexQuotaAutomaticRevalidation(t *testing.T) {
	m, a, _, _ := codexQuotaHoldFixture(t, false)
	now := time.Now()
	m.mu.Lock()
	m.auths[a.ID].Metadata["refresh_token"] = "synthetic-refresh-token"
	m.auths[a.ID].Quota.ObservedAt = now.Add(-time.Hour)
	m.auths[a.ID].NextRefreshAfter = now.Add(2 * time.Hour)
	m.mu.Unlock()
	calls := codexServeUsage(m, http.StatusOK, codexHeadroomUsage)
	loop := newAuthAutoRefreshLoop(m, time.Second, 1)
	loop.handleDueAuth(context.Background(), now, a.ID)
	var job *authRefreshJob
	select {
	case job = <-loop.jobs:
	default:
		t.Fatal("held Codex credential not queued for a usage read")
	}
	if !job.quotaReconcile {
		t.Fatal("queued token refresh instead of quota read")
	}
	loop.runRefreshJob(context.Background(), job)
	if *calls != 1 || codexHoldActive(m, a.ID) {
		t.Fatalf("automatic read calls=%d did not restore routing", *calls)
	}
}
