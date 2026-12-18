package tools

import (
	"sync"
	"time"
)

const (
	webSearchCacheMaxEntries = 64
	webSearchCacheTTL        = 2 * time.Minute
	webSearchRateWindow      = 60 * time.Second
	webSearchMaxPerWindow    = 20
)

type cachedSearchEntry struct {
	output    string
	expiresAt time.Time
	addedAt   time.Time
}

type webSearchCache struct {
	mu      sync.Mutex
	entries map[string]cachedSearchEntry
	hits    map[string][]time.Time
}

func newWebSearchCache() *webSearchCache {
	return &webSearchCache{
		entries: make(map[string]cachedSearchEntry),
		hits:    make(map[string][]time.Time),
	}
}

func (c *webSearchCache) get(key string, now time.Time) (string, bool) {
	if c == nil || key == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[key]
	if !ok {
		return "", false
	}
	if !now.Before(ent.expiresAt) {
		delete(c.entries, key)
		return "", false
	}
	return ent.output, true
}

func (c *webSearchCache) put(key, output string, now time.Time) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, ent := range c.entries {
		if !now.Before(ent.expiresAt) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) >= webSearchCacheMaxEntries {
		evictOldestSearchEntry(c.entries)
	}
	c.entries[key] = cachedSearchEntry{
		output:    output,
		expiresAt: now.Add(webSearchCacheTTL),
		addedAt:   now,
	}
}

func (c *webSearchCache) allowSearch(sessionID string, now time.Time) (bool, time.Duration) {
	if c == nil || sessionID == "" {
		return true, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	cutoff := now.Add(-webSearchRateWindow)
	prev := c.hits[sessionID]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= webSearchMaxPerWindow {
		c.hits[sessionID] = kept
		wait := max(kept[0].Add(webSearchRateWindow).Sub(now), time.Second)
		return false, wait
	}
	c.hits[sessionID] = append(kept, now)
	return true, 0
}

func evictOldestSearchEntry(entries map[string]cachedSearchEntry) {
	var oldestKey string
	var oldestTime time.Time
	first := true
	for k, v := range entries {
		if first || v.addedAt.Before(oldestTime) {
			oldestKey = k
			oldestTime = v.addedAt
			first = false
		}
	}
	if !first {
		delete(entries, oldestKey)
	}
}
