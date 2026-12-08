package auth

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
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

// newCodexReconcileManager builds a manager the way a (re)start does: config,
// durable cooldown store, the registered credential, and the Codex executor.
func newCodexReconcileManager(t *testing.T, cfg *config.Config, store CooldownStateStore, auth *Auth) (*Manager, *Auth) {
	t.Helper()
	ctx := context.Background()
	m := NewManager(nil, nil, nil)
	m.SetConfig(cfg)
	if !m.SwapCooldownStateStore(ctx, store, false) {
		t.Fatal("cooldown store setup failed")
	}
	a, errRegister := m.Register(ctx, auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	m.RegisterExecutor(&codexReconcileExecutor{})
	return m, a
}

// codexQuotaHoldFixture reproduces the production path: a Codex OAuth
// credential receives an upstream 429 usage_limit_reached with a multi-day
// reset, and the manager records the quota hold and persists it.
func codexQuotaHoldFixture(t *testing.T, modelLevel bool) (*Manager, *Auth, *codexReconcileStore, *config.Config) {
	return codexQuotaHoldFixtureRetry(t, modelLevel, codexWeeklyReset)
}

func codexQuotaHoldFixtureRetry(t *testing.T, modelLevel bool, retry time.Duration) (*Manager, *Auth, *codexReconcileStore, *config.Config) {
	t.Helper()
	ctx := context.Background()
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.Codex.ModelLevelCooling = modelLevel
	store := &codexReconcileStore{CooldownStateStore: NewFileCooldownStateStoreWithAuthDir(cfg.AuthDir, cfg.AuthDir)}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(t.Name(), "codex", []*registry.ModelInfo{{ID: codexReconcileModel}, {ID: codexOtherModel}})
	t.Cleanup(func() { reg.UnregisterClient(t.Name()) })
	m, a := newCodexReconcileManager(t, cfg, store, newCodexReconcileAuth(t.Name()))
	// Both models served traffic before the limit, so sibling model states
	// exist and receive the credential-level propagation, as in production.
	for _, model := range []string{codexReconcileModel, codexOtherModel} {
		m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: model, Success: true})
	}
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

func codexWindow(used int, reset time.Time) string {
	return `{"used_percent":` + strconv.Itoa(used) + `,"limit_window_seconds":18000,"reset_after_seconds":3600,"reset_at":` + strconv.FormatInt(reset.Unix(), 10) + `}`
}

// codexUsageJSON assembles a usage body from a raw base rate_limit object and
// a raw additional_rate_limits value.
func codexUsageJSON(base, additional string) string {
	return `{"plan_type":"plus","rate_limit":` + base + `,"additional_rate_limits":` + additional + `}`
}

// codexRestart simulates a new process: a fresh model registration (a restart
// starts with an empty registry) and a manager restored from the durable store.
func codexRestart(t *testing.T, cfg *config.Config, store CooldownStateStore, id string) *Manager {
	t.Helper()
	reg := registry.GetGlobalRegistry()
	reg.UnregisterClient(id)
	reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: codexReconcileModel}, {ID: codexOtherModel}})
	m, _ := newCodexReconcileManager(t, cfg, store, newCodexReconcileAuth(id))
	if errRestore := m.RestoreCooldownStates(context.Background()); errRestore != nil {
		t.Fatal(errRestore)
	}
	return m
}

// TestCodexQuotaReconcileClearsHoldAfterReset is the production regression: a
// reset redeemed upstream must let the operator's reconcile clear the local
// hold in memory, in routing, and in the durable cooldown store. The hold is
// restored from the store before reconcile, as after a gateway restart.
func TestCodexQuotaReconcileClearsHoldAfterReset(t *testing.T) {
	future := time.Now().Add(3 * time.Hour)
	for _, modelLevel := range []bool{false, true} {
		for name, secondary := range map[string]string{"secondary null": `,"secondary_window":null`, "secondary absent": ``} {
			t.Run(map[bool]string{false: "credential level", true: "model level"}[modelLevel]+"/"+name, func(t *testing.T) {
				ctx := context.Background()
				_, a, store, cfg := codexQuotaHoldFixture(t, modelLevel)
				m := codexRestart(t, cfg, store, a.ID)
				if _, errExecute := m.Execute(ctx, []string{"codex"}, executor.Request{Model: codexReconcileModel}, executor.Options{}); errExecute == nil {
					t.Fatal("restart lost the quota hold")
				}
				// Shape observed live after a reset: a future primary reset, no
				// secondary window, and no additional limits.
				body := codexUsageJSON(`{"allowed":true,"limit_reached":false,"primary_window":`+codexWindow(0, future)+secondary+`}`, `null`)
				calls := codexServeUsage(m, http.StatusOK, body)
				result, errReconcile := m.ReconcileQuotaByIndex(ctx, a.Index)
				if errReconcile != nil {
					t.Fatalf("reconcile failed: %v", errReconcile)
				}
				if *calls != 1 || result.Outcome != "reconciled" || result.RemainingQuotaBlocks != 0 {
					t.Fatalf("calls=%d result=%+v", *calls, result)
				}
				if codexHoldActive(m, a.ID) {
					t.Fatal("quota cooldown remains in memory")
				}
				for _, model := range []string{codexReconcileModel, codexOtherModel} {
					if registry.GetGlobalRegistry().IsModelQuotaExceededForClient(a.ID, model) {
						t.Fatalf("registry still projects the quota hold on %s", model)
					}
					if _, errExecute := m.Execute(ctx, []string{"codex"}, executor.Request{Model: model}, executor.Options{}); errExecute != nil {
						t.Fatalf("%s not selectable after reconcile: %v", model, errExecute)
					}
				}
				reloaded := codexRestart(t, cfg, store, a.ID)
				if codexHoldActive(reloaded, a.ID) {
					t.Fatal("restart resurrected the cleared quota hold")
				}
				if _, errExecute := reloaded.Execute(ctx, []string{"codex"}, executor.Request{Model: codexReconcileModel}, executor.Options{}); errExecute != nil {
					t.Fatalf("not selectable after second restart: %v", errExecute)
				}
			})
		}
	}
}

// codexExpectReconcile reconciles against body and checks the outcome and
// whether the held model is selectable afterwards.
func codexExpectReconcile(t *testing.T, m *Manager, a *Auth, body, outcome string, selectable bool) {
	t.Helper()
	ctx := context.Background()
	codexServeUsage(m, http.StatusOK, body)
	result, errReconcile := m.ReconcileQuotaByIndex(ctx, a.Index)
	if errReconcile != nil || result.Outcome != outcome {
		t.Fatalf("result=%+v err=%v", result, errReconcile)
	}
	_, errExecute := m.Execute(ctx, []string{"codex"}, executor.Request{Model: codexReconcileModel}, executor.Options{})
	if (errExecute == nil) != selectable {
		t.Fatalf("selectable=%v want %v: %v", errExecute == nil, selectable, errExecute)
	}
}

// A window whose reset_at has already passed describes an elapsed window, not
// the current one, so its low percentage proves nothing.
func TestCodexQuotaReconcileElapsedWindowKeepsHold(t *testing.T) {
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	headroomLimit := func(name string, reset time.Time) string {
		return `[{"limit_name":"` + name + `","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":` + codexWindow(0, reset) + `}}]`
	}
	for _, tc := range []struct {
		name, body string
		modelLevel bool
	}{
		{"credential level elapsed primary", codexUsageJSON(`{"allowed":true,"limit_reached":false,"primary_window":`+codexWindow(0, past)+`,"secondary_window":null}`, `null`), false},
		{"model level elapsed secondary", codexUsageJSON(`{"allowed":true,"limit_reached":false,"primary_window":`+codexWindow(0, future)+`,"secondary_window":`+codexWindow(0, past)+`}`, `null`), true},
		{"model level elapsed matching additional", codexUsageJSON(`{"allowed":true,"limit_reached":false,"primary_window":`+codexWindow(0, future)+`}`, headroomLimit("gpt-test-sol", past)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, a, _, _ := codexQuotaHoldFixture(t, tc.modelLevel)
			codexExpectReconcile(t, m, a, tc.body, "blocked", false)
		})
	}
}

// Additional limits guard every hold: an exhausted or unknown additional limit
// blocks a credential-level clear, and a model-level clear needs its matching
// limit to be absent or proven to have headroom.
func TestCodexQuotaReconcileAdditionalLimitsGuardHolds(t *testing.T) {
	future := time.Now().Add(time.Hour)
	base := `{"allowed":true,"limit_reached":false,"primary_window":` + codexWindow(0, future) + `}`
	exhausted := func(name string) string {
		return `[{"limit_name":"` + name + `","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":` + codexWindow(100, future) + `}}]`
	}
	noWindows := `[{"limit_name":"gpt-test-sol","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":null,"secondary_window":null}}]`
	healthy := `[{"limit_name":"gpt-test-sol","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":` + codexWindow(5, future) + `}}]`
	for _, tc := range []struct {
		name, additional, outcome string
		modelLevel, selectable    bool
	}{
		{"credential level matching exhausted", exhausted("gpt-test-sol"), "blocked", false, false},
		{"credential level unrelated exhausted", exhausted("other-family"), "blocked", false, false},
		{"credential level unknown windows", noWindows, "blocked", false, false},
		{"credential level healthy additional", healthy, "reconciled", false, true},
		{"model level matching without windows", noWindows, "blocked", true, false},
		{"model level matching healthy", healthy, "reconciled", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, a, _, _ := codexQuotaHoldFixture(t, tc.modelLevel)
			codexExpectReconcile(t, m, a, codexUsageJSON(base, tc.additional), tc.outcome, tc.selectable)
		})
	}
}

// A transient capacity rejection recorded after a short quota hold owns the
// model's retry deadline; quota headroom must not erase it in memory or on disk.
func TestCodexQuotaReconcileKeepsCapacityCooldown(t *testing.T) {
	ctx := context.Background()
	m, a, store, cfg := codexQuotaHoldFixtureRetry(t, true, time.Minute)
	capacity := 2 * time.Minute
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: codexReconcileModel, RetryAfter: &capacity,
		Error: &Error{HTTPStatus: http.StatusTooManyRequests, Code: transientRateLimitErrorCode, Message: "selected model is at capacity"}})
	codexExpectReconcile(t, m, a, codexHeadroomUsage, "blocked", false)
	reloaded := codexRestart(t, cfg, store, a.ID)
	if _, errExecute := reloaded.Execute(ctx, []string{"codex"}, executor.Request{Model: codexReconcileModel}, executor.Options{}); errExecute == nil {
		t.Fatal("durable capacity cooldown was deleted")
	}
}

// The file fence must cover every identity field the usage read sends: an
// adopted-later account change makes the runtime observation stale.
func TestCodexQuotaReconcileFencesAccountBinding(t *testing.T) {
	for _, tc := range []struct {
		name, account string
		stale         bool
	}{
		{"account changed on disk", "replacement-account", true},
		{"account unchanged", "synthetic-account", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, a, _, _ := codexQuotaHoldFixture(t, false)
			path := filepath.Join(t.TempDir(), "credential.json")
			if errWrite := os.WriteFile(path, []byte(`{"type":"codex","access_token":"synthetic-codex-token","account_id":"`+tc.account+`"}`), 0600); errWrite != nil {
				t.Fatal(errWrite)
			}
			m.mu.Lock()
			delete(m.auths[a.ID].Attributes, AttributeRuntimeOnly)
			m.auths[a.ID].Attributes[AttributePath] = path
			m.mu.Unlock()
			calls := codexServeUsage(m, http.StatusOK, codexHeadroomUsage)
			result, errReconcile := m.ReconcileQuotaByIndex(context.Background(), a.Index)
			if tc.stale {
				if result != nil || !errors.Is(errReconcile, ErrQuotaObservationStale) || *calls != 0 || !codexHoldActive(m, a.ID) {
					t.Fatalf("result=%+v err=%v calls=%d", result, errReconcile, *calls)
				}
				return
			}
			if errReconcile != nil || result.Outcome != "reconciled" || codexHoldActive(m, a.ID) {
				t.Fatalf("result=%+v err=%v", result, errReconcile)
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
		// A credential-level hold could stem from any additional limit, so an
		// exhausted one keeps the whole hold.
		{"credential hold needs additional headroom", codexUsageBody(true, false, 0, 0, exhaustedLimit("gpt-test-sol")), false, "blocked", nil},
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

// Two in-flight requests on one model can return a transient capacity 429 and
// a usage_limit_reached 429 in either order. The merged cooldown must keep the
// capacity cause, in memory and across a restart, so reconcile leaves it.
func TestCodexQuotaReconcileKeepsCapacityCooldownEitherOrder(t *testing.T) {
	capacity, quota := 2*time.Minute, 4*time.Minute
	capacityResult := func(id string) Result {
		return Result{AuthID: id, Provider: "codex", Model: codexReconcileModel, RetryAfter: &capacity,
			Error: &Error{HTTPStatus: http.StatusTooManyRequests, Code: transientRateLimitErrorCode, Message: "selected model is at capacity"}}
	}
	quotaResult := func(id string) Result {
		return Result{AuthID: id, Provider: "codex", Model: codexReconcileModel, RetryAfter: &quota,
			Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "The usage limit has been reached"}}
	}
	for _, order := range []string{"capacity then quota", "quota then capacity"} {
		for _, restartFirst := range []bool{false, true} {
			t.Run(order+map[bool]string{false: "/in memory", true: "/after restart"}[restartFirst], func(t *testing.T) {
				ctx := context.Background()
				cfg := &config.Config{AuthDir: t.TempDir()}
				cfg.Codex.ModelLevelCooling = true
				store := &codexReconcileStore{CooldownStateStore: NewFileCooldownStateStoreWithAuthDir(cfg.AuthDir, cfg.AuthDir)}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(t.Name(), "codex", []*registry.ModelInfo{{ID: codexReconcileModel}, {ID: codexOtherModel}})
				t.Cleanup(func() { reg.UnregisterClient(t.Name()) })
				m, a := newCodexReconcileManager(t, cfg, store, newCodexReconcileAuth(t.Name()))
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: codexReconcileModel, Success: true})
				first, second := capacityResult(a.ID), quotaResult(a.ID)
				if order == "quota then capacity" {
					first, second = second, first
				}
				m.MarkResult(ctx, first)
				m.MarkResult(ctx, second)
				if restartFirst {
					m = codexRestart(t, cfg, store, a.ID)
				}
				codexExpectReconcile(t, m, a, codexHeadroomUsage, "blocked", false)
				reloaded := codexRestart(t, cfg, store, a.ID)
				if _, errExecute := reloaded.Execute(ctx, []string{"codex"}, executor.Request{Model: codexReconcileModel}, executor.Options{}); errExecute == nil {
					t.Fatal("durable capacity cooldown was deleted")
				}
			})
		}
	}
}
