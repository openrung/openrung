// SPDX-License-Identifier: GPL-3.0-or-later

package engine

import (
	"context"
	"hash/maphash"
	"strings"
	"sync"
	"time"

	"openrung/internal/relay"
	"openrung/internal/relayruntime"
)

const (
	// usagePollInterval is how often the relay reads xray's usage counters.
	// A credential that connects and disconnects between two reads is never
	// seen, which is one of the reasons the people count is an estimate.
	usagePollInterval = time.Minute

	// usageMaxPeople bounds the set of credentials remembered (8 bytes
	// each); past it the people count stops growing.
	usageMaxPeople = 1 << 20
)

// usageTracker accumulates what the relay has carried since the engine was
// created: the distinct per-client credentials seen connected, how many are
// connected now, and the traffic totals. It lives in memory only and so
// restarts from zero with the process. Every number comes from xray's own
// counters; the tracker keeps a hash of each credential label, never the
// label, and nothing about client addresses or destinations.
type usageTracker struct {
	mu    sync.Mutex
	since time.Time
	seed  maphash.Seed
	seen  map[uint64]struct{}

	online int64
	// up and down are the totals; lastUp and lastDown the current xray
	// process's latest readings, which restart from zero with each xray.
	up, down         int64
	lastUp, lastDown int64
	// read reports that at least one reading succeeded, so a relay whose
	// xray has no counters reports nothing rather than zeros.
	read bool
}

func newUsageTracker(now time.Time) *usageTracker {
	return &usageTracker{since: now, seed: maphash.MakeSeed(), seen: make(map[uint64]struct{})}
}

// xrayStarted marks a fresh xray process, whose traffic counters start over.
func (u *usageTracker) xrayStarted() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastUp, u.lastDown, u.online = 0, 0, 0
}

func (u *usageTracker) record(reading relayruntime.XrayUsage) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.read = true
	u.online = 0
	for _, label := range reading.Online {
		// Only per-client credentials stand for one client each; the shared
		// credential is one label for everybody using it.
		if !strings.HasPrefix(label, relay.LeaseEmailPrefix) {
			continue
		}
		u.online++
		if len(u.seen) < usageMaxPeople {
			u.seen[maphash.String(u.seed, label)] = struct{}{}
		}
	}
	u.up += counterDelta(reading.BytesUp, &u.lastUp)
	u.down += counterDelta(reading.BytesDown, &u.lastDown)
}

// counterDelta returns how far a cumulative counter moved since last and
// advances last. A reading below last means the counter restarted.
func counterDelta(reading int64, last *int64) int64 {
	delta := reading - *last
	if delta < 0 {
		delta = reading
	}
	*last = reading
	return max(delta, 0)
}

// report is the heartbeat's usage field: nil until a reading has succeeded.
func (u *usageTracker) report() *relay.UsageReport {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.read {
		return nil
	}
	return &relay.UsageReport{
		Since:     u.since.UTC().Truncate(time.Second),
		People:    int64(len(u.seen)),
		OnlineNow: u.online,
		BytesUp:   u.up,
		BytesDown: u.down,
	}
}

// poll reads the counters every usagePollInterval until ctx ends. A failure
// is logged when it starts and when it clears, not on every read.
func (u *usageTracker) poll(ctx context.Context, reader relayruntime.XrayUsageReader, interval time.Duration, logf func(string, ...any)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		reading, err := reader.Usage(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if !failing {
				logf("usage counters are unavailable: %v", err)
				failing = true
			}
			continue
		}
		if failing {
			logf("usage counters are available again")
			failing = false
		}
		u.record(reading)
	}
}
