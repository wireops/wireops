package tools

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"sync"
	"time"
)

// ttlCache is a tiny per-process cache for responses that are stable for the
// life of a session but needed by many tool calls — today only
// GET /api/custom/me, whose scan_period_seconds every stack listing uses to
// resolve a stack's inherited sync interval.
//
// Keyed by API key, never shared across keys: the cached value includes the
// caller's own role and capabilities, so a shared entry would report one key's
// permissions to another.
type ttlCache struct {
	ttl     time.Duration
	hashKey []byte

	mu      sync.Mutex
	entries map[[sha256.Size]byte]ttlEntry
}

type ttlEntry struct {
	value    map[string]interface{}
	storedAt time.Time
	expires  time.Time
}

func newTTLCache(ttl time.Duration) *ttlCache {
	return &ttlCache{ttl: ttl, hashKey: []byte(rand.Text()), entries: make(map[[sha256.Size]byte]ttlEntry)}
}

func (c *ttlCache) keyDigest(key string) [sha256.Size]byte {
	mac := hmac.New(sha256.New, c.hashKey)
	mac.Write([]byte(key))
	var digest [sha256.Size]byte
	mac.Sum(digest[:0])
	return digest
}

func (c *ttlCache) get(key string) (map[string]interface{}, bool) {
	value, _, ok := c.getWithAge(key)
	return value, ok
}

// getWithAge also reports how long ago the entry was stored, so callers that
// surface freshness (whoami) can say exactly how stale a cache hit is.
func (c *ttlCache) getWithAge(key string) (map[string]interface{}, time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	hash := c.keyDigest(key)
	entry, ok := c.entries[hash]
	if !ok {
		return nil, 0, false
	}
	if !time.Now().Before(entry.expires) {
		delete(c.entries, hash)
		return nil, 0, false
	}
	return entry.value, time.Since(entry.storedAt), true
}

func (c *ttlCache) put(key string, value map[string]interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Opportunistic sweep: the key set is bounded by the number of distinct
	// API keys that have connected, but a long-lived process should not hold
	// an entry for a credential that stopped calling.
	now := time.Now()
	for k, entry := range c.entries {
		if now.After(entry.expires) {
			delete(c.entries, k)
		}
	}
	c.entries[c.keyDigest(key)] = ttlEntry{value: value, storedAt: now, expires: now.Add(c.ttl)}
}
