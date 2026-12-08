package management

import (
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// Quota and usage lookups made through POST /api-call hit rate limited provider
// endpoints (for example Anthropic's OAuth usage endpoint answers 429 after a few
// requests per token). A quota page that refreshes on a timer, or several viewers
// at once, would otherwise turn every refresh into one live upstream call per
// account. This cache bounds that to at most one upstream call per credential and
// endpoint per TTL, coalesces concurrent identical calls, backs off after a 429 and
// serves the last good answer while the provider is limiting.

const (
	// apiCallCacheTTL is how long a good answer is served without asking upstream again.
	apiCallCacheTTL = 90 * time.Second
	// apiCallCacheMinRefresh is the minimum age before a client that asks for a fresh
	// answer (Cache-Control: no-cache) may trigger a new upstream call.
	apiCallCacheMinRefresh = 15 * time.Second
	// apiCallCacheStaleTTL is how long the last good answer may be served in place of
	// a failing upstream call.
	apiCallCacheStaleTTL = 30 * time.Minute
	// apiCallCacheLimitedBackoff is the minimum pause after an upstream 429. Providers
	// often send Retry-After: 0, which is not a usable hint.
	apiCallCacheLimitedBackoff = 2 * time.Minute
	// apiCallCacheMaxBackoff caps a provider supplied Retry-After.
	apiCallCacheMaxBackoff = 15 * time.Minute
	// apiCallCacheErrorBackoff is the pause after an upstream 5xx.
	apiCallCacheErrorBackoff = 10 * time.Second
	apiCallCacheMaxEntries   = 512
	apiCallCacheMaxBodyBytes = 1 << 20
)

const (
	apiCallCacheHeader         = "X-Cliproxy-Cache"
	apiCallCacheAgeHeader      = "X-Cliproxy-Cache-Age"
	apiCallCacheUpstreamHeader = "X-Cliproxy-Upstream-Status"
)

// apiCallCacheableEndpoints lists read-only quota endpoints, by host and exact path.
var apiCallCacheableEndpoints = map[string]map[string]struct{}{
	"api.anthropic.com": {"/api/oauth/usage": {}, "/api/oauth/profile": {}},
	"chatgpt.com": {
		"/backend-api/wham/usage":                    {},
		"/backend-api/wham/rate-limit-reset-credits": {},
		"/backend-api/subscriptions":                 {},
	},
}

func defaultAPICallCacheable(u *url.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	paths, ok := apiCallCacheableEndpoints[strings.ToLower(u.Hostname())]
	if !ok {
		return false
	}
	_, ok = paths[u.Path]
	return ok
}

type apiCallCacheEntry struct {
	good      *apiCallResponse
	goodAt    time.Time
	failed    *apiCallResponse
	blockedAt time.Time
	blockedTo time.Time
	touched   time.Time
}

type apiCallCache struct {
	mu        sync.Mutex
	entries   map[string]*apiCallCacheEntry
	flight    singleflight.Group
	epoch     uint64 // bumped by forget; reads begun before it are not saved
	now       func() time.Time
	cacheable func(*url.URL) bool
}

func newAPICallCache() *apiCallCache {
	return &apiCallCache{
		entries:   make(map[string]*apiCallCacheEntry),
		now:       time.Now,
		cacheable: defaultAPICallCacheable,
	}
}

func (h *Handler) apiCallCacheInstance() *apiCallCache {
	h.apiCallCacheMu.Lock()
	defer h.apiCallCacheMu.Unlock()
	if h.apiCache == nil {
		h.apiCache = newAPICallCache()
	}
	return h.apiCache
}

// key returns the cache key for a request, or false when it must not be cached.
// Only token-free read calls for a known credential qualify.
func (c *apiCallCache) key(method string, target *url.URL, authIndex, proxyURL, data string) (string, bool) {
	if c == nil || method != "GET" || data != "" || strings.TrimSpace(authIndex) == "" {
		return "", false
	}
	if !c.cacheable(target) {
		return "", false
	}
	return authIndex + "\x00" + proxyURL + "\x00" + target.String(), true
}

func cloneAPICallResponse(r *apiCallResponse) apiCallResponse {
	out := apiCallResponse{StatusCode: r.StatusCode, Body: r.Body, Header: make(map[string][]string, len(r.Header)+3)}
	for k, v := range r.Header {
		out.Header[k] = append([]string(nil), v...)
	}
	return out
}

func annotateAPICallResponse(r *apiCallResponse, state string, age time.Duration, upstreamStatus int, retryAfter time.Duration) apiCallResponse {
	out := cloneAPICallResponse(r)
	out.Header[apiCallCacheHeader] = []string{state}
	if age >= 0 {
		out.Header[apiCallCacheAgeHeader] = []string{strconv.Itoa(int(age / time.Second))}
	}
	if upstreamStatus != 0 && upstreamStatus != r.StatusCode {
		out.Header[apiCallCacheUpstreamHeader] = []string{strconv.Itoa(upstreamStatus)}
	}
	if retryAfter > 0 {
		out.Header["Retry-After"] = []string{strconv.Itoa(int((retryAfter + time.Second - 1) / time.Second))}
	}
	return out
}

// lookup returns a response that can be served without an upstream call.
func (c *apiCallCache) lookup(key string, forceFresh bool) (apiCallResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	e := c.entries[key]
	if e == nil {
		return apiCallResponse{}, false
	}
	e.touched = now
	if now.Before(e.blockedTo) {
		wait := e.blockedTo.Sub(now)
		if e.good != nil && now.Sub(e.goodAt) <= apiCallCacheStaleTTL {
			return annotateAPICallResponse(e.good, "stale", now.Sub(e.goodAt), e.failed.StatusCode, wait), true
		}
		return annotateAPICallResponse(e.failed, "negative", now.Sub(e.blockedAt), 0, wait), true
	}
	if e.good != nil {
		age := now.Sub(e.goodAt)
		limit := apiCallCacheTTL
		if forceFresh {
			limit = apiCallCacheMinRefresh
		}
		if age < limit {
			return annotateAPICallResponse(e.good, "hit", age, 0, 0), true
		}
	}
	return apiCallResponse{}, false
}

func parseRetryAfter(values []string, now time.Time) time.Duration {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
		if at, err := time.Parse(time.RFC1123, v); err == nil && at.After(now) {
			return at.Sub(now)
		}
	}
	return 0
}

func headerValues(h map[string][]string, name string) []string {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return nil
}

// begin marks the start of an upstream read; pass the result to store.
func (c *apiCallCache) begin() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch
}

// forget drops the saved answers of one credential for one host. A write through that
// credential (for example spending a Codex reset credit) can change what those reads
// return, so the next read asks upstream instead of serving an answer from before it.
func (c *apiCallCache) forget(authIndex, host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	for k := range c.entries {
		parts := strings.SplitN(k, "\x00", 3)
		if len(parts) != 3 || parts[0] != authIndex {
			continue
		}
		if u, err := url.Parse(parts[2]); err == nil && strings.EqualFold(u.Hostname(), host) {
			delete(c.entries, k)
		}
	}
}

// store records the result of an upstream call and returns what to hand to the
// caller. A nil upstream means the call itself failed (transport error). A read that
// began before a forget is handed to its caller but not saved: it may predate the write.
func (c *apiCallCache) store(key string, upstream *apiCallResponse, began uint64) (apiCallResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if began != c.epoch {
		if upstream == nil {
			return apiCallResponse{}, false
		}
		return annotateAPICallResponse(upstream, "miss", 0, 0, 0), true
	}
	e := c.entries[key]
	if e == nil {
		c.evictLocked(now)
		e = &apiCallCacheEntry{}
		c.entries[key] = e
	}
	e.touched = now
	staleOK := e.good != nil && now.Sub(e.goodAt) <= apiCallCacheStaleTTL

	switch {
	case upstream == nil:
		if staleOK {
			return annotateAPICallResponse(e.good, "stale", now.Sub(e.goodAt), 502, 0), true
		}
		return apiCallResponse{}, false
	case upstream.StatusCode >= 200 && upstream.StatusCode < 300:
		if len(upstream.Body) > apiCallCacheMaxBodyBytes {
			return *upstream, true
		}
		copyOf := cloneAPICallResponse(upstream)
		e.good, e.goodAt = &copyOf, now
		e.failed, e.blockedTo = nil, time.Time{}
		return annotateAPICallResponse(upstream, "miss", 0, 0, 0), true
	case upstream.StatusCode == 429 || upstream.StatusCode >= 500:
		backoff := apiCallCacheErrorBackoff
		if upstream.StatusCode == 429 {
			backoff = apiCallCacheLimitedBackoff
			if ra := parseRetryAfter(headerValues(upstream.Header, "Retry-After"), now); ra > backoff {
				backoff = ra
			}
			if backoff > apiCallCacheMaxBackoff {
				backoff = apiCallCacheMaxBackoff
			}
		}
		failed := cloneAPICallResponse(upstream)
		e.failed, e.blockedAt, e.blockedTo = &failed, now, now.Add(backoff)
		if staleOK {
			return annotateAPICallResponse(e.good, "stale", now.Sub(e.goodAt), upstream.StatusCode, backoff), true
		}
		return annotateAPICallResponse(upstream, "negative", 0, 0, backoff), true
	default:
		return *upstream, true
	}
}

// evictLocked drops idle entries; callers hold c.mu.
func (c *apiCallCache) evictLocked(now time.Time) {
	if len(c.entries) < apiCallCacheMaxEntries {
		return
	}
	var oldestKey string
	var oldest time.Time
	for k, e := range c.entries {
		if now.Sub(e.touched) > apiCallCacheStaleTTL {
			delete(c.entries, k)
			continue
		}
		if oldestKey == "" || e.touched.Before(oldest) {
			oldestKey, oldest = k, e.touched
		}
	}
	if len(c.entries) >= apiCallCacheMaxEntries && oldestKey != "" {
		delete(c.entries, oldestKey)
	}
}
