package cli

import (
	"strings"
	"sync"
	"time"
)

const (
	// probeCacheTTL bounds how long a probe outcome may be reused for one
	// target. A short window collapses repeated failures from a wait loop
	// without hiding a daemon that comes back up.
	probeCacheTTL = time.Second
	// probeCacheLimit bounds the number of targets retained by the
	// process-wide cache.
	probeCacheLimit = 64
)

// probeCache remembers recent liveness probe outcomes per target so a
// burst of failed commands does not spawn a probe for every failure.
type probeCache struct {
	mu      sync.Mutex
	entries map[string]probeCacheEntry

	now   func() time.Time
	ttl   time.Duration
	limit int
}

type probeCacheEntry struct {
	stdout []byte
	stderr []byte
	err    error
	expiry time.Time
	// keep pins a runner whose pointer is part of the target key until the
	// entry expires or is evicted, so a new runner cannot reuse that
	// address while the old entry is still live.
	keep any
}

func newProbeCache(ttl time.Duration, limit int) *probeCache {
	return &probeCache{
		entries: map[string]probeCacheEntry{},
		now:     time.Now,
		ttl:     ttl,
		limit:   limit,
	}
}

var probeResults = newProbeCache(probeCacheTTL, probeCacheLimit)

// probeCacheKey identifies a cached probe result. An empty Target disables
// caching, which keeps direct probe calls independent unless the caller
// names the target the result belongs to.
func probeCacheKey(probe Probe) string {
	if probe.Target == "" {
		return ""
	}
	operation := probe.Operation
	if operation == "" {
		operation = CommandOperation(probe.Args)
	}
	return probe.Target + "\x00" + probe.Binary + "\x00" + operation + "\x00" + strings.Join(probe.Args, "\x00")
}

func (c *probeCache) lookup(key string) (probeCacheEntry, bool) {
	if c == nil || key == "" || c.ttl <= 0 {
		return probeCacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return probeCacheEntry{}, false
	}
	if !c.now().Before(entry.expiry) {
		delete(c.entries, key)
		return probeCacheEntry{}, false
	}
	return entry, true
}

func (c *probeCache) store(key string, entry probeCacheEntry) {
	if c == nil || key == "" || c.ttl <= 0 {
		return
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for existing, cached := range c.entries {
		if !now.Before(cached.expiry) {
			delete(c.entries, existing)
		}
	}
	if c.limit > 0 && len(c.entries) >= c.limit {
		var oldestKey string
		var oldestExpiry time.Time
		found := false
		for existing, cached := range c.entries {
			if !found || cached.expiry.Before(oldestExpiry) {
				oldestKey, oldestExpiry, found = existing, cached.expiry, true
			}
		}
		if found {
			delete(c.entries, oldestKey)
		}
	}
	entry.expiry = now.Add(c.ttl)
	c.entries[key] = entry
}
