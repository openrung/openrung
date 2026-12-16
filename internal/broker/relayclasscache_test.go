// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"
)

func relayClassLookup(cache *relayClassCache, now time.Time, ids ...string) (map[string]string, []string, uint64) {
	classes := make(map[string]string)
	missing, generation := cache.lookup(ids, now, classes)
	return classes, missing, generation
}

func TestRelayClassCacheServesLiveLeasesWithinTTL(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cache := newRelayClassCache(10*time.Second, 8)
	_, missing, generation := relayClassLookup(cache, now, "relay_a", "relay_b")
	if !slices.Equal(missing, []string{"relay_a", "relay_b"}) {
		t.Fatalf("missing from an empty cache = %v", missing)
	}
	cache.store("relay_a", "foundation", now.Add(time.Minute), now, generation)

	classes, missing, _ := relayClassLookup(cache, now.Add(9*time.Second), "relay_a", "relay_b")
	if classes["relay_a"] != "foundation" || len(classes) != 1 || !slices.Equal(missing, []string{"relay_b"}) {
		t.Fatalf("lookup within the TTL: classes = %v, missing = %v", classes, missing)
	}

	// The TTL bounds how long an entry is trusted without a fresh read.
	classes, missing, _ = relayClassLookup(cache, now.Add(10*time.Second), "relay_a")
	if len(classes) != 0 || !slices.Equal(missing, []string{"relay_a"}) {
		t.Fatalf("lookup at the TTL: classes = %v, missing = %v", classes, missing)
	}
}

func TestRelayClassCacheRespectsLeaseExpiry(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cache := newRelayClassCache(10*time.Second, 8)
	_, _, generation := relayClassLookup(cache, now)
	leaseExpiresAt := now.Add(3 * time.Second)
	cache.store("relay_a", "volunteer", leaseExpiresAt, now, generation)

	if classes, _, _ := relayClassLookup(cache, leaseExpiresAt.Add(-time.Nanosecond), "relay_a"); classes["relay_a"] != "volunteer" {
		t.Fatalf("a live lease was not served: %v", classes)
	}
	// The store attests a class only while expires_at > now, and so does the cache.
	classes, missing, _ := relayClassLookup(cache, leaseExpiresAt, "relay_a")
	if len(classes) != 0 || !slices.Equal(missing, []string{"relay_a"}) {
		t.Fatalf("an expired lease was served from the cache: classes = %v, missing = %v", classes, missing)
	}
}

func TestRelayClassCacheResetForgetsAndBlocksStaleStores(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cache := newRelayClassCache(10*time.Second, 8)
	_, _, before := relayClassLookup(cache, now)
	cache.store("relay_a", "volunteer", now.Add(time.Minute), now, before)

	cache.reset()
	if classes, _, _ := relayClassLookup(cache, now, "relay_a"); len(classes) != 0 {
		t.Fatalf("an entry survived a reset: %v", classes)
	}
	// A read that began before the registration must not put back what it saw.
	cache.store("relay_a", "volunteer", now.Add(time.Minute), now, before)
	classes, _, after := relayClassLookup(cache, now, "relay_a")
	if len(classes) != 0 {
		t.Fatalf("a read from before the reset was stored: %v", classes)
	}
	cache.store("relay_a", "foundation", now.Add(time.Minute), now, after)
	if classes, _, _ := relayClassLookup(cache, now, "relay_a"); classes["relay_a"] != "foundation" {
		t.Fatalf("a read from after the reset was not stored: %v", classes)
	}
}

func TestRelayClassCacheIsBounded(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cache := newRelayClassCache(10*time.Second, 3)
	_, _, generation := relayClassLookup(cache, now)
	for i := range 5 {
		cache.store(fmt.Sprintf("relay_%d", i), "volunteer", now.Add(time.Minute), now, generation)
	}
	if got := len(cache.entries); got != 3 {
		t.Fatalf("entries = %d, want the cap 3", got)
	}
	// A full cache still answers for what it holds and refreshes it.
	cache.store("relay_0", "foundation", now.Add(time.Minute), now, generation)
	if classes, _, _ := relayClassLookup(cache, now, "relay_0"); classes["relay_0"] != "foundation" {
		t.Fatalf("an existing entry could not be refreshed at capacity: %v", classes)
	}

	// Once the held entries are dead, a newcomer takes their room.
	later := now.Add(11 * time.Second)
	cache.store("relay_new", "volunteer", later.Add(time.Minute), later, generation)
	if got := slices.Collect(maps.Keys(cache.entries)); !slices.Equal(got, []string{"relay_new"}) {
		t.Fatalf("entries after sweeping dead ones = %v, want only relay_new", got)
	}
}
