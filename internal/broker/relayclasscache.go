// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"sync"
	"time"
)

const (
	// relayClassCacheTTL bounds how long a cached class is served without
	// re-reading the descriptor. Changes this process makes invalidate the
	// cache at once (see reset), so the TTL only limits staleness against a
	// descriptor changed behind its back.
	relayClassCacheTTL = 10 * time.Second

	// relayClassCacheMaxEntries bounds cache memory. Only relays holding a
	// live lease are cached, so the fleet stays far below it.
	relayClassCacheMaxEntries = 4096
)

// relayClassCache holds the attested node class of relays that held a live
// lease when last read, so telemetry ingestion does not query the descriptor
// table once per upload.
//
// It caches active relays only. An ID with no live lease is never remembered:
// such a lookup always reaches the store, so a relay that registers or renews
// is attested on its next event, and telemetry naming fabricated IDs cannot
// fill the cache.
//
// An entry is served only while the lease it was read from is unexpired and
// the entry is younger than the TTL. A heartbeat only extends a lease and
// leaves the class and the ID alone, so it cannot make an entry wrong; an
// entry that outlives its recorded expiry is simply read again. A
// registration can change a class or displace another relay's descriptor, so
// it empties the cache.
type relayClassCache struct {
	ttl        time.Duration
	maxEntries int

	mu sync.Mutex
	// generation counts resets. A lookup that began before a reset must not
	// store what it read, since the registration may have changed it.
	generation uint64
	entries    map[string]relayClassEntry
}

type relayClassEntry struct {
	nodeClass string
	// leaseExpiresAt is the descriptor's expires_at when it was read.
	leaseExpiresAt time.Time
	cachedAt       time.Time
}

func newRelayClassCache(ttl time.Duration, maxEntries int) *relayClassCache {
	return &relayClassCache{ttl: ttl, maxEntries: maxEntries, entries: make(map[string]relayClassEntry)}
}

func (c *relayClassCache) live(entry relayClassEntry, now time.Time) bool {
	// A caller's clock earlier than the entry's is treated as a miss rather
	// than extending the TTL.
	age := now.Sub(entry.cachedAt)
	return entry.leaseExpiresAt.After(now) && age >= 0 && age < c.ttl
}

// lookup fills classes with every id it can vouch for at now and returns the
// ids it cannot, plus the generation to pass to store.
func (c *relayClassCache) lookup(ids []string, now time.Time, classes map[string]string) (missing []string, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		entry, ok := c.entries[id]
		if !ok {
			missing = append(missing, id)
			continue
		}
		if !c.live(entry, now) {
			delete(c.entries, id)
			missing = append(missing, id)
			continue
		}
		classes[id] = entry.nodeClass
	}
	return missing, c.generation
}

// store remembers a class read from a live descriptor at now. It is dropped
// when a reset happened since the lookup that returned generation. At
// capacity dead entries are swept first; if the cache is still full the entry
// is skipped, so the lookup stays correct and only repeats its read.
func (c *relayClassCache) store(id, nodeClass string, leaseExpiresAt, now time.Time, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	if _, exists := c.entries[id]; !exists && len(c.entries) >= c.maxEntries {
		for cachedID, entry := range c.entries {
			if !c.live(entry, now) {
				delete(c.entries, cachedID)
			}
		}
		if len(c.entries) >= c.maxEntries {
			return
		}
	}
	c.entries[id] = relayClassEntry{nodeClass: nodeClass, leaseExpiresAt: leaseExpiresAt, cachedAt: now}
}

// reset forgets every entry. Registration calls it: an upsert may change a
// relay's class, move its ID to another endpoint, or replace the descriptor
// another ID held.
func (c *relayClassCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	clear(c.entries)
}
