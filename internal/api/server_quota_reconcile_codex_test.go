package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type codexReconcileTransport struct {
	t      *testing.T
	status int
	body   string
	calls  int
}

func (p *codexReconcileTransport) RoundTripperFor(*coreauth.Auth) http.RoundTripper { return p }
func (p *codexReconcileTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	p.calls++
	if r.Method != "GET" || r.URL.String() != "https://chatgpt.com/backend-api/wham/usage" || r.Body != nil {
		p.t.Fatalf("unexpected upstream operation: %s %s", r.Method, r.URL)
	}
	if r.Header.Get("Authorization") != "Bearer synthetic-codex-token" || r.Header.Get("Chatgpt-Account-Id") != "synthetic-account" || r.Header.Get("X-Caller-Header") != "" {
		p.t.Fatal("provider request did not use only saved authorization")
	}
	return &http.Response{StatusCode: p.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(p.body))}, nil
}

type codexReconcileHandlerExecutor struct{ calls int }

func (*codexReconcileHandlerExecutor) Identifier() string { return "codex" }
func (e *codexReconcileHandlerExecutor) Execute(context.Context, *coreauth.Auth, executor.Request, executor.Options) (executor.Response, error) {
	e.calls++
	return executor.Response{Payload: []byte(`{"ok":true}`)}, nil
}
func (*codexReconcileHandlerExecutor) ExecuteStream(context.Context, *coreauth.Auth, executor.Request, executor.Options) (*executor.StreamResult, error) {
	return nil, errors.New("not used")
}
func (*codexReconcileHandlerExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	return a, nil
}
func (*codexReconcileHandlerExecutor) CountTokens(context.Context, *coreauth.Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, errors.New("not used")
}
func (*codexReconcileHandlerExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not used")
}

func codexReconcileUsage(allowed, limitReached bool, used int) string {
	reset := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	return `{"rate_limit":{"allowed":` + strconv.FormatBool(allowed) + `,"limit_reached":` + strconv.FormatBool(limitReached) +
		`,"primary_window":{"used_percent":` + strconv.Itoa(used) + `,"reset_at":` + reset + `},"secondary_window":{"used_percent":7,"reset_at":` + reset + `}},"additional_rate_limits":[]}`
}

func TestManagementQuotaReconcileCodex(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		status        int
		upstream      int
		usage         string
		cleared       bool
	}{
		{"headroom clears", "reconciled", 200, 200, codexReconcileUsage(true, false, 0), true},
		{"still exhausted", "blocked", 200, 200, codexReconcileUsage(false, true, 100), false},
		{"provider failure", "", 502, 500, `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MANAGEMENT_PASSWORD", "quota-management-test-key")
			ctx := context.Background()
			cfg := &config.Config{AuthDir: t.TempDir()}
			m := coreauth.NewManager(nil, nil, nil)
			m.SetConfig(cfg)
			id := "codex-route-" + strings.ReplaceAll(t.Name(), "/", "-")
			a, errRegister := m.Register(ctx, &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive,
				Attributes: map[string]string{coreauth.AttributeRuntimeOnly: "true"},
				Metadata:   map[string]any{"access_token": "synthetic-codex-token", "account_id": "synthetic-account"}})
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: "gpt-route-sol"}})
			t.Cleanup(func() { reg.UnregisterClient(id) })
			exec := &codexReconcileHandlerExecutor{}
			m.RegisterExecutor(exec)
			retry := 104 * time.Hour
			m.MarkResult(ctx, coreauth.Result{AuthID: id, Provider: "codex", Model: "gpt-route-sol", CredentialScope: true, RetryAfter: &retry,
				Error: &coreauth.Error{HTTPStatus: 429, Code: "usage_limit_reached", Message: "usage limit reached"}})
			provider := &codexReconcileTransport{t: t, status: tc.upstream, body: tc.usage}
			m.SetRoundTripperProvider(provider)
			s := &Server{cfg: cfg, engine: gin.New(), mgmt: management.NewHandlerWithoutConfigFilePath(cfg, m)}
			s.managementRoutesEnabled.Store(true)
			s.registerManagementRoutes()
			r := httptest.NewRequest("POST", "/v8/management/routing/quota/reconcile", strings.NewReader(`{"auth_index":"`+a.Index+`"}`))
			r.RemoteAddr = "127.0.0.1:1234"
			r.Header.Set("Authorization", "Bearer quota-management-test-key")
			r.Header.Set("X-Caller-Header", "untrusted")
			w := httptest.NewRecorder()
			s.engine.ServeHTTP(w, r)
			if w.Code != tc.status || provider.calls != 1 || strings.Contains(w.Body.String(), "synthetic-codex-token") {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, provider.calls, w.Body)
			}
			response := ojson.ParseBytes(w.Body.Bytes())
			if tc.status == 200 {
				if response.Get("status").String() != "ok" || response.Get("outcome").String() != tc.outcome || response.Get("auth_index").String() != a.Index ||
					response.Get("observed_at").String() == "" || response.Get("persistence").String() != "ok" || !response.Get("models").IsArray() {
					t.Fatalf("unexpected contract: %s", w.Body)
				}
			} else if response.Get("runtime_applied").Bool() {
				t.Fatalf("failed read reported runtime change: %s", w.Body)
			}
			_, errExecute := m.Execute(ctx, []string{"codex"}, executor.Request{Model: "gpt-route-sol"}, executor.Options{})
			if (errExecute == nil) != tc.cleared {
				t.Fatalf("cleared=%v dispatch error=%v", tc.cleared, errExecute)
			}
		})
	}
}
