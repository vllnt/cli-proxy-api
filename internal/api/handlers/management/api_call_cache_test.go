package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type cacheHarness struct {
	router    *gin.Engine
	cache     *apiCallCache
	clock     *time.Time
	clockMu   sync.Mutex
	authIndex string
	upstream  *httptest.Server
	calls     atomic.Int32
	status    atomic.Int32
	retry     atomic.Value // string
	sawCC     atomic.Bool
	delay     time.Duration
}

func newCacheHarness(t *testing.T, delay time.Duration) *cacheHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ch := &cacheHarness{delay: delay}
	ch.status.Store(http.StatusOK)
	ch.retry.Store("")
	ch.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := ch.calls.Add(1)
		if r.Header.Get("Cache-Control") != "" {
			ch.sawCC.Store(true)
		}
		if ch.delay > 0 {
			time.Sleep(ch.delay)
		}
		if ra, _ := ch.retry.Load().(string); ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		w.WriteHeader(int(ch.status.Load()))
		_, _ = w.Write([]byte(`{"n":` + strconv.Itoa(int(n)) + `}`))
	}))
	t.Cleanup(ch.upstream.Close)

	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	a := &coreauth.Auth{ID: "q.json", Provider: "devin", Attributes: map[string]string{"api_key": "k"}, Metadata: map[string]any{"type": "devin", "api_key": "k"}}
	if _, err := manager.Register(context.Background(), a); err != nil {
		t.Fatalf("register: %v", err)
	}
	ch.authIndex = a.EnsureIndex()

	start := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	ch.clock = &start
	ch.cache = newAPICallCache()
	ch.cache.cacheable = func(u *url.URL) bool { return strings.HasSuffix(u.Path, "/usage") }
	ch.cache.now = func() time.Time { ch.clockMu.Lock(); defer ch.clockMu.Unlock(); return *ch.clock }
	h := &Handler{cfg: &config.Config{}, authManager: manager, apiCache: ch.cache}
	ch.router = gin.New()
	ch.router.POST("/", h.APICall)
	return ch
}

func (ch *cacheHarness) advance(d time.Duration) {
	ch.clockMu.Lock()
	*ch.clock = ch.clock.Add(d)
	ch.clockMu.Unlock()
}

func (ch *cacheHarness) call(t *testing.T, path string, hdr map[string]string) apiCallResponse {
	t.Helper()
	payload := map[string]any{"method": "GET", "url": ch.upstream.URL + path, "auth_index": ch.authIndex, "header": hdr}
	b, _ := json.Marshal(payload)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	ch.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("management status = %d body=%s", rec.Code, rec.Body.String())
	}
	var out apiCallResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func cacheState(r apiCallResponse) string {
	if v := r.Header[apiCallCacheHeader]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func TestAPICallCacheServesFreshAnswerWithoutUpstream(t *testing.T) {
	ch := newCacheHarness(t, 0)
	first := ch.call(t, "/usage", nil)
	second := ch.call(t, "/usage", nil)
	if got := ch.calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
	if cacheState(first) != "miss" || cacheState(second) != "hit" || second.Body != first.Body {
		t.Fatalf("states = %q/%q bodies %q/%q", cacheState(first), cacheState(second), first.Body, second.Body)
	}
	ch.advance(apiCallCacheTTL + time.Second)
	ch.call(t, "/usage", nil)
	if got := ch.calls.Load(); got != 2 {
		t.Fatalf("upstream calls after TTL = %d, want 2", got)
	}
}

func TestAPICallCacheDoesNotCacheOtherEndpoints(t *testing.T) {
	ch := newCacheHarness(t, 0)
	ch.call(t, "/other", nil)
	ch.call(t, "/other", nil)
	if got := ch.calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2", got)
	}
}

func TestAPICallCacheCoalescesConcurrentCalls(t *testing.T) {
	ch := newCacheHarness(t, 150*time.Millisecond)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); ch.call(t, "/usage", nil) }()
	}
	wg.Wait()
	if got := ch.calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func TestAPICallCacheServesStaleAndBacksOffOnRateLimit(t *testing.T) {
	ch := newCacheHarness(t, 0)
	good := ch.call(t, "/usage", nil)
	ch.advance(apiCallCacheTTL + time.Second)
	ch.status.Store(http.StatusTooManyRequests)
	ch.retry.Store("0")
	limited := ch.call(t, "/usage", nil)
	if limited.StatusCode != http.StatusOK || limited.Body != good.Body || cacheState(limited) != "stale" {
		t.Fatalf("limited = %d %q state %q", limited.StatusCode, limited.Body, cacheState(limited))
	}
	if got := limited.Header[apiCallCacheUpstreamHeader]; len(got) != 1 || got[0] != "429" {
		t.Fatalf("upstream status header = %v", got)
	}
	if ra, _ := strconv.Atoi(limited.Header["Retry-After"][0]); ra < int(apiCallCacheLimitedBackoff/time.Second) {
		t.Fatalf("Retry-After = %v, want >= backoff", limited.Header["Retry-After"])
	}
	before := ch.calls.Load()
	for i := 0; i < 5; i++ {
		ch.call(t, "/usage", nil)
	}
	if ch.calls.Load() != before {
		t.Fatalf("upstream was called %d more times during backoff", ch.calls.Load()-before)
	}
	// Once the backoff passes and the provider recovers, fresh data returns.
	ch.advance(apiCallCacheLimitedBackoff + time.Second)
	ch.status.Store(http.StatusOK)
	recovered := ch.call(t, "/usage", nil)
	if cacheState(recovered) != "miss" || recovered.Body == good.Body {
		t.Fatalf("recovered = %q state %q", recovered.Body, cacheState(recovered))
	}
}

func TestAPICallCacheNegativeAnswerWithoutPriorData(t *testing.T) {
	ch := newCacheHarness(t, 0)
	ch.status.Store(http.StatusTooManyRequests)
	first := ch.call(t, "/usage", nil)
	second := ch.call(t, "/usage", nil)
	if first.StatusCode != http.StatusTooManyRequests || second.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d/%d", first.StatusCode, second.StatusCode)
	}
	if cacheState(second) != "negative" || ch.calls.Load() != 1 {
		t.Fatalf("state %q upstream calls %d", cacheState(second), ch.calls.Load())
	}
	if ra, _ := strconv.Atoi(second.Header["Retry-After"][0]); ra <= 0 {
		t.Fatalf("Retry-After = %v", second.Header["Retry-After"])
	}
}

func TestAPICallCacheNoCacheHonoursMinimumRefresh(t *testing.T) {
	ch := newCacheHarness(t, 0)
	ch.call(t, "/usage", nil)
	nc := map[string]string{"Cache-Control": "no-cache"}
	if r := ch.call(t, "/usage", nc); cacheState(r) != "hit" {
		t.Fatalf("no-cache inside the minimum refresh window state = %q", cacheState(r))
	}
	ch.advance(apiCallCacheMinRefresh + time.Second)
	if r := ch.call(t, "/usage", nc); cacheState(r) != "miss" {
		t.Fatalf("no-cache after the minimum refresh window state = %q", cacheState(r))
	}
	if ch.calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", ch.calls.Load())
	}
	if ch.sawCC.Load() {
		t.Fatal("Cache-Control was forwarded upstream")
	}
}

func TestAPICallCacheDefaultMatcherOnlyAllowsKnownQuotaEndpoints(t *testing.T) {
	cases := map[string]bool{
		"https://api.anthropic.com/api/oauth/usage":                             true,
		"https://api.anthropic.com/api/oauth/profile":                           true,
		"https://chatgpt.com/backend-api/wham/usage":                            true,
		"https://chatgpt.com/backend-api/wham/rate-limit-reset-credits":         true,
		"https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume": false,
		"http://api.anthropic.com/api/oauth/usage":                              false,
		"https://api.anthropic.com/v1/messages":                                 false,
		"https://example.com/api/oauth/usage":                                   false,
	}
	for raw, want := range cases {
		u, _ := url.Parse(raw)
		if got := defaultAPICallCacheable(u); got != want {
			t.Errorf("%s cacheable = %v, want %v", raw, got, want)
		}
	}
}

func (ch *cacheHarness) callMethod(t *testing.T, method, path string) {
	t.Helper()
	payload := map[string]any{"method": method, "url": ch.upstream.URL + path, "auth_index": ch.authIndex, "data": "{}"}
	b, _ := json.Marshal(payload)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	ch.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("management status = %d body=%s", rec.Code, rec.Body.String())
	}
}

// Spending a reset credit is a POST through the same credential. The saved credit count
// predates it, so the next read must ask upstream even inside the minimum refresh window.
func TestAPICallCacheWriteForgetsSavedAnswersForCredential(t *testing.T) {
	ch := newCacheHarness(t, 0)
	before := ch.call(t, "/usage", nil)
	ch.callMethod(t, http.MethodPost, "/usage/consume")
	after := ch.call(t, "/usage", nil)
	if cacheState(after) != "miss" || after.Body == before.Body {
		t.Fatalf("read after a write state = %q body %q (before %q)", cacheState(after), after.Body, before.Body)
	}
	if got := ch.calls.Load(); got != 3 {
		t.Fatalf("upstream calls = %d, want 3", got)
	}
}

// A read already on its way upstream when the write happened may carry the old answer;
// it is handed to its caller but not saved for later readers.
func TestAPICallCacheDoesNotSaveReadThatRacedAWrite(t *testing.T) {
	ch := newCacheHarness(t, 0)
	epoch := ch.cache.begin()
	ch.cache.forget(ch.authIndex, "127.0.0.1")
	if _, ok := ch.cache.store("k", &apiCallResponse{StatusCode: 200, Body: `{}`}, epoch); !ok {
		t.Fatal("racing read was not handed to its caller")
	}
	if _, ok := ch.cache.lookup("k", false); ok {
		t.Fatal("a read that raced a write was saved")
	}
}
