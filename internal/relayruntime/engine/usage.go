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

	// countPeople is false while xray cannot tell connected credentials
	// apart (see sessionStarted); people and online are then not reported.
	countPeople bool
	online      int64
	// up and down are the totals; lastUp and lastDown the current xray
	// process's latest readings, which restart from zero with each xray.
	up, down         int64
	lastUp, lastDown int64
	// readAt is when the latest reading succeeded; zero until one has, so
	// a relay whose xray has no counters reports nothing rather than zeros.
	readAt time.Time
}

func newUsageTracker(now time.Time) *usageTracker {
	return &usageTracker{since: now, seed: maphash.MakeSeed(), seen: make(map[uint64]struct{})}
}

// sessionStarted marks a fresh xray process, whose traffic counters start
// over. countPeople says whether clients connect to this xray directly: its
// connected-credential map leaves out loopback sources, so behind the
// connection observer or a WSS sidecar every client would be missed, and the
// honest report is no people count rather than zero.
func (u *usageTracker) sessionStarted(countPeople bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastUp, u.lastDown, u.online = 0, 0, 0
	u.countPeople = countPeople
}

func (u *usageTracker) record(reading relayruntime.XrayUsage, now time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.readAt = now
	u.online = 0
	for _, label := range reading.Online {
		if !u.countPeople {
			break
		}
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

// report is the heartbeat's usage field as of now: nil until a reading has
// succeeded. While readings fail it keeps returning the last one, whose age
// then grows. Ages come from the monotonic clock, so stepping the wall clock
// does not move them.
func (u *usageTracker) report(now time.Time) *relay.UsageReport {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.readAt.IsZero() {
		return nil
	}
	report := &relay.UsageReport{
		UptimeSeconds:  int64(max(now.Sub(u.since), 0) / time.Second),
		ReadAgeSeconds: int64(max(now.Sub(u.readAt), 0) / time.Second),
		BytesUp:        u.up,
		BytesDown:      u.down,
	}
	if u.countPeople {
		people, online := int64(len(u.seen)), u.online
		report.People, report.OnlineNow = &people, &online
	}
	return report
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
		u.record(reading, time.Now())
	}
}

// Usage returns what the relay has carried since the engine was created, as
// the heartbeat reports it: nil until xray's counters have been read once,
// and for a session that has none.
func (e *Engine) Usage() *relay.UsageReport {
	return e.usage.report(time.Now())
}
