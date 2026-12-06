package usagestats

import (
	"errors"
	"sync"
	"time"
)

const (
	// CacheTTL is how long a response is served from the cache.
	CacheTTL        = 15 * time.Second
	maxCacheEntries = 256
)

type cacheEntry struct {
	at    time.Time
	value any
}

// responseCache keeps recent responses per normalized query. Expired entries are kept (up to the cap)
// so a busy store can still be answered with the last known response.
type responseCache struct {
	now     func() time.Time
	mu      sync.Mutex
	entries map[string]cacheEntry
}

func newResponseCache(now func() time.Time) *responseCache {
	return &responseCache{now: now, entries: make(map[string]cacheEntry)}
}

func (c *responseCache) get(key string) (value any, fresh, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false, false
	}
	return e.value, c.now().Sub(e.at) < CacheTTL, true
}

func (c *responseCache) put(key string, value any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= maxCacheEntries {
		var oldestKey string
		var oldest time.Time
		for k, e := range c.entries {
			if oldestKey == "" || e.at.Before(oldest) {
				oldestKey, oldest = k, e.at
			}
		}
		delete(c.entries, oldestKey)
	}
	c.entries[key] = cacheEntry{at: c.now(), value: value}
}

// clear drops every entry (config changes alter labels, prices and weights).
func (c *responseCache) clear() {
	c.mu.Lock()
	c.entries = make(map[string]cacheEntry)
	c.mu.Unlock()
}

// cached returns a fresh cached response or computes one. When the store is busy it falls back to the
// last cached response for the same query, even if expired.
func (s *Service) cached(q Query, compute func() (any, error)) (any, error) {
	key := q.cacheKey()
	stale, fresh, ok := s.cache.get(key)
	if ok && fresh {
		return stale, nil
	}
	value, err := compute()
	if err != nil {
		if errors.Is(err, ErrStoreBusy) && ok {
			return stale, nil
		}
		return nil, err
	}
	s.cache.put(key, value)
	return value, nil
}
