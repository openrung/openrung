// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestRankingCacheWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c rankingCache
		calls := 0
		load := func(context.Context, time.Time) (map[string]RelayMetricsSnapshot, error) {
			calls++
			return map[string]RelayMetricsSnapshot{"r": {Successes: calls}}, nil
		}
		check := func(now time.Time, want int) {
			t.Helper()
			got, err := c.get(t.Context(), now, load)
			if err != nil || got["r"].Successes != want {
				t.Fatalf("got %v, %v; want refresh %d", got, err, want)
			}
			delete(got, "r")
		}
		now := time.Now()
		check(now, 1)
		check(now.Add(time.Second-time.Nanosecond), 1)
		check(now.Add(time.Second), 2)
		check(now, 3)
		time.Sleep(time.Second)
		check(now, 4)
	})
}

func TestRankingCacheConcurrentRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c rankingCache
		var calls atomic.Int32
		release := make(chan struct{})
		now := time.Now()
		failure := errors.New("metrics unavailable")
		load := func(context.Context, time.Time) (map[string]RelayMetricsSnapshot, error) {
			n := calls.Add(1)
			<-release
			data := map[string]RelayMetricsSnapshot{"r": {ActiveSessions: 1}}
			if n == 1 {
				return data, failure
			}
			return data, nil
		}
		for attempt := 1; attempt <= 2; attempt++ {
			for range 16 {
				go func() {
					got, err := c.get(t.Context(), now, load)
					if attempt == 1 {
						if err != failure || got != nil {
							t.Errorf("failed refresh returned %v, %v", got, err)
						}
					} else if err != nil || got["r"].ActiveSessions != 1 {
						t.Errorf("retry returned %v, %v", got, err)
					}
					delete(got, "r")
				}()
			}
			synctest.Wait()
			if n := calls.Load(); n != int32(attempt) {
				t.Fatalf("got %d loads after %d attempts", n, attempt)
			}
			close(release)
			synctest.Wait()
			release = make(chan struct{})
		}
	})
}

func TestPostgresClientRankingFreshness(t *testing.T) {
	store := newTestPostgresStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	a := registerPostgresRelayForRanking(t, store, now, "a.example.com", 8, 20)
	if _, _, err := listClientRelays(store, now); err != nil {
		t.Fatal(err)
	}
	// Simulate another broker's write, without invalidating this store.
	if _, err := store.pool.Exec(t.Context(), "INSERT INTO relay_metrics(event_id,relay_id,observed_at,success_count) VALUES ('remote',$1,$2,1)", a.ID, now); err != nil {
		t.Fatal(err)
	}
	b := registerPostgresRelayForRanking(t, store, now, "b.example.com", 8, 20)
	if _, err := store.SetRelayRankingWeight(t.Context(), a.ID, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateReachability(a.ID, "", false, now); err != nil {
		t.Fatal(err)
	}
	// Dashboard and operational inventory use ListRanked directly.
	_, fresh, err := store.ListRanked(now, 0)
	if err != nil || fresh.Snapshots[a.ID].Successes != 1 {
		t.Fatalf("operator ranking: %+v, %v", fresh, err)
	}
	page, inputs, err := listClientRelays(store, now)
	if err != nil || len(page) != 2 || page[0].ID != b.ID || !relayUnreachable(page[1]) {
		t.Fatalf("client page: %+v, %v", page, err)
	}
	if weight, ok := inputs.Weights[a.ID]; !ok || weight != 0 || len(inputs.Snapshots) != 0 {
		t.Fatalf("client inputs: %+v", inputs)
	}
	if err := store.RecordRelayTelemetry(t.Context(), []TelemetryRecord{relayHeartbeatRecord(now, a.ID, "local")}, now); err != nil {
		t.Fatal(err)
	}
	flushPostgresRelayTelemetry(t, store)
	_, inputs, err = listClientRelays(store, now)
	if got := inputs.Snapshots[a.ID]; err != nil || got.Successes != 1 || got.ActiveSessions != 1 {
		t.Fatalf("after flush: %+v, %v", got, err)
	}
}

func TestPostgresClientRankingRedrawsAndExpires(t *testing.T) {
	store := newTestPostgresStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	registerPostgresRelayForRanking(t, store, now.Add(-time.Minute+500*time.Millisecond), "short.example.com", 8, 20)
	live := registerPostgresRelayForRanking(t, store, now, "live.example.com", 8, 20)
	previous := rankingUniform
	t.Cleanup(func() { rankingUniform = previous })
	draws := 0
	rankingUniform = func() float64 { draws++; return 0.5 }
	for range 2 {
		if _, _, err := listClientRelays(store, now); err != nil {
			t.Fatal(err)
		}
	}
	if draws != 4 {
		t.Fatalf("got %d random draws, want two per request", draws)
	}
	page, _, err := listClientRelays(store, now.Add(500*time.Millisecond))
	if err != nil || len(page) != 1 || page[0].ID != live.ID {
		t.Fatalf("page at expiry: %+v, %v", page, err)
	}
}
