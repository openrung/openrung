package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"openrung/internal/relay"
)

// The parity tests feed one synthetic event set through the in-memory
// aggregator (the JSONL sink's dashboard path) and the SQL aggregation, then
// require byte-identical JSON. Only the two orderings that were already
// nondeterministic in the in-memory path (top-relay ties) are
// kept tie-free in the fixture.

// parityTelemetryRecords exercises the semantics the SQL path must reproduce:
// latest-non-empty attribute precedence (including the android_api/ios_version
// OS fallbacks and country_code), status transitions, cumulative byte maxima,
// running-vs-final duration, source-IP preference, window boundaries (events
// before the window, after "now", and received before the window started),
// speed tests, and multi-client sessions.
func parityTelemetryRecords(now time.Time) []TelemetryRecord {
	sequence := 0
	relayClasses := map[string]string{
		"relay-1": relay.NodeClassFoundation,
		"relay-2": relay.NodeClassVolunteer,
		"relay-3": relay.NodeClassFoundation,
		"relay-4": relay.NodeClassFoundation,
	}
	record := func(occurredMinutesAgo, receivedMinutesAgo int, event, clientID, sessionID, relayID, sourceIP string, attributes map[string]string, measurements map[string]int64) TelemetryRecord {
		sequence++
		return TelemetryRecord{
			ReceivedAt:     now.Add(-time.Duration(receivedMinutesAgo) * time.Minute),
			SourceIP:       sourceIP,
			RelayNodeClass: relayClasses[relayID],
			Event: TelemetryEvent{
				SchemaVersion: 1,
				EventID:       fmt.Sprintf("parity-%03d", sequence),
				Event:         event,
				OccurredAt:    now.Add(-time.Duration(occurredMinutesAgo) * time.Minute),
				ClientID:      clientID,
				SessionID:     sessionID,
				RelayID:       relayID,
				Application:   attributes["_app"],
				Attributes:    withoutKey(attributes, "_app"),
				Measurements:  measurements,
			},
		}
	}

	records := []TelemetryRecord{
		// session-android: succeeded then still heartbeating (active). In the
		// 1h window only the heartbeat survives, so its status degrades to
		// "seen" with no attributes — a window-boundary case in itself.
		record(85, 85, "client_seen", "client-android", "session-android", "", "203.0.113.10",
			map[string]string{"android_api": "34", "device_manufacturer": "Google", "device_model": "Pixel 7", "app_version": "1.2.0", "country": "DE", "city": "Berlin", "isp": "Deutsche Telekom"}, nil),
		record(84, 84, "connection_attempted", "client-android", "session-android", "relay-1", "203.0.113.10",
			map[string]string{"client_ip": "10.1.2.3"}, nil),
		record(83, 83, "connection_succeeded", "client-android", "session-android", "relay-1", "203.0.113.10",
			map[string]string{"_app": "org.mozilla.firefox", "access_outcome": "granted", "relay_source": "access"}, map[string]int64{"bytes_sent": 100, "bytes_received": 200}),
		record(1, 1, "session_heartbeat", "client-android", "session-android", "relay-1", "203.0.113.10",
			nil, map[string]int64{"session_duration_ms": 500000, "bytes_sent": 5000, "bytes_received": 9000}),

		// session-ios: attempted then failed (terminal), OS from ios_version,
		// country from country_code, a relay failure for top-relay counts.
		record(80, 80, "connection_attempted", "client-ios", "session-ios", "", "198.51.100.20",
			map[string]string{"ios_version": "17.5", "app_version": "2.0.1", "country_code": "IR", "city": "Tehran", "_app": "org.mozilla.firefox"}, nil),
		record(79, 79, "relay_attempt_failed", "client-ios", "session-ios", "relay-2", "198.51.100.20",
			nil, map[string]int64{"relay_tcp_ms": 300}),
		// error_type stands in for the not-yet-sent failure_reason, and a
		// failure_detail rides along — both surface on the session and the
		// failure_reasons panel keys on "tcp_connect · connection_refused".
		record(78, 78, "connection_failed", "client-ios", "session-ios", "", "198.51.100.20",
			map[string]string{"failure_stage": "tcp_connect", "error_type": "connection_refused", "failure_detail": "ECONNREFUSED", "access_outcome": "fallback_public"}, nil),

		// session-desktop: full lifecycle plus a measured relay failover. The
		// failover credits relay-4 without adding another connection-trend success.
		// The heartbeat reports larger byte counters than the final
		// connection_ended (maxima must win), while connection_ended's duration
		// overrides the running one. ISP falls back to organization.
		record(30, 30, "client_seen", "client-desktop", "session-desktop", "", "198.51.100.7",
			map[string]string{"operating_system": "macOS (arm64)", "organization": "Example Org", "asn": "AS64500", "app_version": "0.9.0"}, nil),
		record(29, 29, "connection_attempted", "client-desktop", "session-desktop", "relay-2", "198.51.100.7", nil, nil),
		record(28, 28, "connection_succeeded", "client-desktop", "session-desktop", "relay-2", "198.51.100.7",
			map[string]string{"_app": "com.brave.browser", "access_outcome": "no_key", "relay_source": "public"}, map[string]int64{"bytes_sent": 700}),
		record(27, 27, "relay_failover", "client-desktop", "session-desktop", "relay-4", "198.51.100.7",
			map[string]string{"from_relay_id": "relay-2"}, map[string]int64{"relay_tcp_ms": 75, "internet_probe_ms": 140}),
		record(25, 25, "session_heartbeat", "client-desktop", "session-desktop", "relay-2", "198.51.100.7",
			nil, map[string]int64{"session_duration_ms": 60000, "bytes_sent": 900, "bytes_received": 1500}),
		record(20, 20, "connection_ended", "client-desktop", "session-desktop", "relay-2", "198.51.100.7",
			nil, map[string]int64{"session_duration_ms": 540000, "bytes_sent": 800, "bytes_received": 1200}),

		// session-precedence: latest non-empty attribute wins (city updated,
		// country kept, then country_code), reported client_ip beats the
		// transport source because no client_seen carries a source, and the
		// session spans two client IDs (the first one names the session).
		record(70, 70, "connection_attempted", "client-p1", "session-precedence", "", "192.0.2.50",
			map[string]string{"operating_system": "Windows 11", "country": "US", "city": "Austin", "isp": "AT&T", "client_ip": "10.9.8.7"}, nil),
		record(60, 60, "connection_attempted", "client-p1", "session-precedence", "", "192.0.2.50",
			map[string]string{"city": "Dallas"}, nil),
		record(50, 50, "connection_attempted", "client-p2", "session-precedence", "", "192.0.2.51",
			map[string]string{"country_code": "CA"}, nil),

		// session-boundary: attempted long ago (outside the 1h window), then a
		// stale heartbeat — attempting-but-inactive in 24h, bare "seen" in 1h.
		record(200, 200, "connection_attempted", "client-boundary", "session-boundary", "relay-1", "203.0.113.99", nil, nil),
		record(55, 55, "session_heartbeat", "client-boundary", "session-boundary", "relay-1", "203.0.113.99",
			nil, map[string]int64{"session_duration_ms": 120000}),
		// Occurred after "now" (allowed by ingest skew): excluded everywhere.
		// If either path counted it, session-boundary would turn failed.
		record(-10, 5, "connection_failed", "client-boundary", "session-boundary", "", "203.0.113.99",
			map[string]string{"failure_stage": "phantom"}, nil),

		// session-skew: received before the 1h window opened but occurred
		// inside it — the SQL received_at pruning margin must keep it.
		record(50, 65, "client_seen", "client-skew", "session-skew", "", "192.0.2.99",
			map[string]string{"operating_system": "Linux"}, nil),

		// session-speed: speed tests from older apps, stored but not summarised.
		record(40, 40, "speed_test_completed", "client-speed", "session-speed", "relay-1", "192.0.2.60",
			nil, map[string]int64{"download_mbps_milli": 45000, "time_to_first_byte_ms": 120}),
		record(39, 39, "speed_test_completed", "client-speed", "session-speed", "relay-3", "192.0.2.60",
			nil, map[string]int64{"download_mbps_milli": 90000, "time_to_first_byte_ms": 80}),
		record(38, 38, "speed_test_completed", "client-speed", "session-speed", "relay-3", "192.0.2.60",
			nil, map[string]int64{"download_mbps_milli": 70000, "time_to_first_byte_ms": 100}),

		// session-failwin: two connection_failed events. The first carries a
		// classified failure_reason (preferred over its error_type) plus a
		// stage and detail; the later one presents an empty failure_stage and
		// no reason, so per field the earlier non-empty value must survive
		// (latest-non-empty-wins). The empty one still keys the panel as
		// "unknown · unknown".
		record(45, 45, "connection_failed", "client-failwin", "session-failwin", "", "192.0.2.70",
			map[string]string{"failure_stage": "tls_handshake", "failure_reason": "cert_expired", "error_type": "tls_error", "failure_detail": "certificate expired"}, nil),
		record(44, 44, "connection_failed", "client-failwin", "session-failwin", "", "192.0.2.70",
			map[string]string{"failure_stage": ""}, nil),

		// relay-ghost is telemetry-only and never carries a broker-attested
		// class — the anonymous API accepts any relay_id string. It still
		// feeds the overview's relay rankings (existing semantics), but the
		// relays page must drop its row and keep its active client out of the
		// connected-clients sentinel, identically on both backends.
		record(20, 20, "connection_succeeded", "client-ghost", "session-ghost", "relay-ghost", "192.0.2.80", nil, nil),
		record(19, 19, "speed_test_completed", "client-ghost", "session-ghost", "relay-ghost", "192.0.2.80",
			nil, map[string]int64{"download_mbps_milli": 99000, "time_to_first_byte_ms": 10}),
		record(2, 2, "session_heartbeat", "client-ghost", "session-ghost", "relay-ghost", "192.0.2.80",
			nil, map[string]int64{"session_duration_ms": 60000}),

		// relay-current is registered right now, but none of its window events
		// carry a stamp — they all arrived during a lease gap. The relay-stats
		// parity test passes it in the registered set, so both backends must
		// keep its row (class empty) and count its active client.
		record(6, 6, "connection_succeeded", "client-current", "session-current", "relay-current", "192.0.2.81", nil, nil),
		record(1, 1, "session_heartbeat", "client-current", "session-current", "relay-current", "192.0.2.81",
			nil, map[string]int64{"session_duration_ms": 30000}),

		// session-relayfail: three relay_attempt_failed against relay-4 with
		// distinct reasons (the first prefers failure_reason over error_type,
		// the rest fall back to error_type). All tie at one, so relay-4's
		// TopFailureReason resolves to the lexicographically smallest, "alpha".
		record(35, 35, "relay_attempt_failed", "client-relayfail", "session-relayfail", "relay-4", "192.0.2.71",
			map[string]string{"failure_reason": "alpha", "error_type": "zzz"}, nil),
		record(34, 34, "relay_attempt_failed", "client-relayfail", "session-relayfail", "relay-4", "192.0.2.71",
			map[string]string{"error_type": "beta"}, nil),
		record(33, 33, "relay_attempt_failed", "client-relayfail", "session-relayfail", "relay-4", "192.0.2.71",
			map[string]string{"error_type": "gamma"}, nil),

		// client-p2, which joined session-precedence above, comes back with three
		// sessions active at once, two of them on relay-1. Each is a session of
		// its own, but the client counts once in the window, once per relay and
		// once in the relays page's connected clients. Its blank city is no city.
		record(10, 10, "client_seen", "client-p2", "session-return-1", "", "192.0.2.51",
			map[string]string{"country": "CA", "city": " "}, nil),
		record(1, 1, "session_heartbeat", "client-p2", "session-return-1", "relay-1", "192.0.2.51",
			nil, map[string]int64{"session_duration_ms": 480000}),
		record(1, 1, "session_heartbeat", "client-p2", "session-return-2", "relay-1", "192.0.2.51",
			nil, map[string]int64{"session_duration_ms": 240000}),
		record(1, 1, "session_heartbeat", "client-p2", "session-return-3", "relay-3", "192.0.2.51",
			nil, map[string]int64{"session_duration_ms": 120000}),

		// application_connection events: stored by neither backend — both fold
		// them into the hourly top-apps rollup keyed by receipt hour and drop
		// the record. The first is a legacy one-flow event; the second represents
		// 41 client-aggregated flows. session-apponly/client-apponly exist only
		// here, so they must appear in no total or panel besides
		// top_applications. With
		// now=12:30, the two events received 3–4 minutes ago bucket to 12:00
		// and the one received 70 minutes ago buckets to 11:00 — inside the 1h
		// window's truncated start hour even though it was received before the
		// window opened, pinning the hour-granular window edge in both paths.
		record(3, 3, "application_connection", "client-apponly", "session-apponly", "relay-1", "203.0.113.10",
			map[string]string{"_app": "com.instagram.android", "country": "IR", "client_ip": "203.0.113.77"}, nil),
		record(4, 4, "application_connection", "client-apponly", "session-apponly", "relay-1", "203.0.113.10",
			map[string]string{"_app": "com.instagram.android"}, map[string]int64{telemetryAppConnectionCountMeasurement: 41}),
		record(70, 70, "application_connection", "client-apponly", "session-apponly", "", "192.0.2.50",
			map[string]string{"_app": "org.telegram.messenger"}, nil),
	}
	// The desktop heartbeat loses its class stamp, as if it was received while
	// relay-2's registration had briefly lapsed. Relay-2 stays attested through
	// its neighbouring stamped records — including the later connection_ended,
	// which keeps the session's latest relay-bearing event stamped — and the
	// unstamped event must still count toward relay-2's aggregates.
	for i := range records {
		if records[i].Event.Event == "session_heartbeat" && records[i].Event.SessionID == "session-desktop" {
			records[i].RelayNodeClass = ""
		}
	}
	return records
}

func withoutKey(values map[string]string, key string) map[string]string {
	if _, ok := values[key]; !ok {
		return values
	}
	trimmed := make(map[string]string, len(values))
	for name, value := range values {
		if name != key {
			trimmed[name] = value
		}
	}
	if len(trimmed) == 0 {
		return nil
	}
	return trimmed
}

func TestPostgresTelemetryQuerierMatchesInMemoryOverview(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	records := parityTelemetryRecords(now)
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	// Every window is served from the rollup, so the reference is the rollup's
	// reading of the fixture (see rollupReferenceStore). The 1h window, which
	// the fixture straddles, has its own test below.
	reference := newTelemetryReaderQuerier(rollupReferenceStore(t, records, now))

	for _, window := range []time.Duration{24 * time.Hour, telemetryRetention, 14 * 24 * time.Hour, telemetryRollupRetention} {
		want, err := reference.TelemetryOverview(now, window)
		if err != nil {
			t.Fatalf("in-memory overview (%s): %v", window, err)
		}
		got, err := sink.TelemetryOverview(now, window)
		if err != nil {
			t.Fatalf("postgres overview (%s): %v", window, err)
		}
		assertSameJSON(t, fmt.Sprintf("overview window=%s", window), want, got)
	}
}

func TestPostgresTelemetryQuerierMatchesInMemorySessions(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	records := parityTelemetryRecords(now)
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	// Every window is served from the rollup, so the reference is the
	// rollup's reading of the fixture (see rollupReferenceStore).
	memory := newTelemetryReaderQuerier(rollupReferenceStore(t, records, now))

	for window, want := range map[time.Duration]telemetrySessionScope{
		24 * time.Hour:      telemetryRecentSessions, // through last_seen_hour
		telemetryRetention:  telemetryRollupSessions, // by a scan
		14 * 24 * time.Hour: telemetryLongSessions,   // and the archive
	} {
		if sessions, ok := sink.rollupSessions(now, window); !ok || sessions != want {
			t.Fatalf("window %s is served from %+v (ok=%t), want %+v", window, sessions, ok, want)
		}
		for _, page := range []struct{ offset, limit int }{
			{0, 3},    // first page
			{3, 3},    // middle page
			{0, 100},  // everything
			{6, 2},    // tail page
			{100, 10}, // offset beyond the window's sessions
		} {
			name := fmt.Sprintf("sessions window=%s offset=%d limit=%d", window, page.offset, page.limit)
			wantSessions, wantTotal, err := memory.TelemetrySessions(now, window, page.offset, page.limit, sessionSort{})
			if err != nil {
				t.Fatalf("in-memory %s: %v", name, err)
			}
			gotSessions, gotTotal, err := sink.TelemetrySessions(now, window, page.offset, page.limit, sessionSort{})
			if err != nil {
				t.Fatalf("postgres %s: %v", name, err)
			}
			if wantTotal != gotTotal {
				t.Fatalf("%s: total in-memory %d, postgres %d", name, wantTotal, gotTotal)
			}
			assertSameJSON(t, name, wantSessions, gotSessions)
		}
	}
}

// Every column sort must page identically on both queriers, for a window that
// scans the rollup (7d), one that also reads the archive (14d) and the ones that
// go through last_seen_hour (1h and 24h), in both directions.
func TestPostgresTelemetryQuerierMatchesInMemorySortedSessions(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	records := parityTelemetryRecords(now)
	// Device names that begin and end with whitespace-escape letters: trimming
	// must leave them whole, or "vivo" would sort ahead of "samsung".
	for i, manufacturer := range []string{"vivo", "samsung", "tecno"} {
		id := fmt.Sprintf("device-%d", i)
		records = append(records, dashboardRecord(now.Add(-time.Duration(10+i)*time.Minute), id, "connection_succeeded", "client-"+id, "session-"+id, "",
			map[string]string{"device_manufacturer": manufacturer, "device_model": "v"}, nil))
	}
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	// The 1h reference holds only the window's sessions, so it is read over
	// a window long enough for every one of their events.
	references := map[time.Duration]struct {
		querier telemetryReaderQuerier
		window  time.Duration
	}{
		time.Hour:           {newTelemetryReaderQuerier(recentWindowReferenceStore(t, records, now, time.Hour)), telemetryRollupRetention},
		24 * time.Hour:      {newTelemetryReaderQuerier(rollupReferenceStore(t, records, now)), 24 * time.Hour},
		telemetryRetention:  {newTelemetryReaderQuerier(rollupReferenceStore(t, records, now)), telemetryRetention},
		14 * 24 * time.Hour: {newTelemetryReaderQuerier(rollupReferenceStore(t, records, now)), 14 * 24 * time.Hour},
	}
	if sessions, ok := sink.rollupSessions(now, time.Hour); !ok || sessions != telemetryRecentSessions {
		t.Fatal("expected the 1h window to find its sessions through last_seen_hour")
	}
	for window, reference := range references {
		for key := range sessionSortKeys {
			for _, desc := range []bool{false, true} {
				order := sessionSort{Key: key, Desc: desc}
				for _, page := range []struct{ offset, limit int }{{0, 100}, {2, 3}, {100, 10}} {
					name := fmt.Sprintf("window=%s sort=%s desc=%v offset=%d", window, key, desc, page.offset)
					want, wantTotal, err := reference.querier.TelemetrySessions(now, reference.window, page.offset, page.limit, order)
					if err != nil {
						t.Fatalf("in-memory %s: %v", name, err)
					}
					got, gotTotal, err := sink.TelemetrySessions(now, window, page.offset, page.limit, order)
					if err != nil {
						t.Fatalf("postgres %s: %v", name, err)
					}
					if wantTotal != gotTotal {
						t.Fatalf("%s: total in-memory %d, postgres %d", name, wantTotal, gotTotal)
					}
					assertSameJSON(t, name, want, got)
				}
			}
		}
	}
}

func TestPostgresTelemetryQuerierMatchesInMemoryRelayStats(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	records := parityTelemetryRecords(now)
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	reference := newTelemetryReaderQuerier(rollupReferenceStore(t, records, now))

	// relay-current is trusted only through this set; relay-ghost is in
	// neither the set nor stamped, so it must vanish from both backends.
	registered := []string{"relay-current"}
	for _, window := range []time.Duration{24 * time.Hour, telemetryRetention, 14 * 24 * time.Hour, telemetryRollupRetention} {
		want, err := reference.TelemetryRelayStats(now, window, registered)
		if err != nil {
			t.Fatalf("in-memory relay stats (%s): %v", window, err)
		}
		got, err := sink.TelemetryRelayStats(now, window, registered)
		if err != nil {
			t.Fatalf("postgres relay stats (%s): %v", window, err)
		}
		assertSameJSON(t, fmt.Sprintf("relay stats window=%s", window), want, got)

		kept := make(map[string]bool, len(got.Relays))
		for _, row := range got.Relays {
			kept[row.RelayID] = true
		}
		if !kept["relay-current"] || kept["relay-ghost"] {
			t.Fatalf("trust gate wrong (window=%s): relay-current kept=%t, relay-ghost kept=%t", window, kept["relay-current"], kept["relay-ghost"])
		}
	}
}

// rollupReferenceStore is the in-memory store the rollup-served windows are
// held to. The rollup folds every event into its session the moment it is
// ingested, so an event dated up to maxTelemetryFutureSkew ahead of the
// broker clock counts at once, whereas the per-event path hides it until the
// window reaches it. The
// reference therefore reads a future-dated event as occurring now, which is
// what the rollup shows for one landing in the current hour. Everything else
// in the fixture lies well inside both long windows, so the rollup's
// per-session window membership and hour-granular event edge are not
// exercised here — only its field-merge semantics.
func rollupReferenceStore(t *testing.T, records []TelemetryRecord, now time.Time) *dashboardTelemetryStore {
	t.Helper()
	clamped := make([]TelemetryRecord, 0, len(records))
	for _, record := range records {
		if record.Event.OccurredAt.After(now) {
			record.Event.OccurredAt = now
		}
		clamped = append(clamped, record)
	}
	store := &dashboardTelemetryStore{}
	if err := store.WriteTelemetry(context.Background(), clamped); err != nil {
		t.Fatalf("write telemetry to in-memory reference store: %v", err)
	}
	return store
}

// TestPostgresTelemetryRollupMergesAcrossFlushes writes the parity fixture in
// several chronological flushes, so sessions straddle batches and the rollup's
// ON CONFLICT merge — rather than one batch's array_agg — has to reproduce the
// latest-non-empty-wins, first-client, maxima and flag semantics.
func TestPostgresTelemetryRollupMergesAcrossFlushes(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	records := parityTelemetryRecords(now)
	chronological := append([]TelemetryRecord{}, records...)
	sort.SliceStable(chronological, func(i, j int) bool {
		a, b := chronological[i], chronological[j]
		if !a.ReceivedAt.Equal(b.ReceivedAt) {
			return a.ReceivedAt.Before(b.ReceivedAt)
		}
		return a.Event.OccurredAt.Before(b.Event.OccurredAt)
	})
	const flushes = 4
	for i := 0; i < flushes; i++ {
		batch := chronological[i*len(chronological)/flushes : (i+1)*len(chronological)/flushes]
		if err := sink.WriteTelemetry(context.Background(), batch); err != nil {
			t.Fatalf("write telemetry batch %d: %v", i, err)
		}
		if err := sink.flush(); err != nil {
			t.Fatalf("flush telemetry batch %d: %v", i, err)
		}
	}
	assertRollupMatchesReference(t, sink, records, now)
}

// TestPostgresTelemetryRollupBackfill stores the parity fixture the way an
// older broker left it — event rows only, no rollup — then opens a new sink
// whose startup backfill must fold those rows into the rollup, chunk by chunk
// under the watermark, before the long windows switch over to it.
func TestPostgresTelemetryRollupBackfill(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()
	records := parityTelemetryRecords(now)
	var stored []TelemetryRecord
	for _, record := range records {
		if record.Event.Event == telemetryAppConnectionEvent {
			continue // never a row in any broker version
		}
		stored = append(stored, record)
		if err := sink.ensurePartition(ctx, insertReceivedAt(record, now)); err != nil {
			t.Fatalf("ensure partition: %v", err)
		}
	}
	var args []any
	for _, record := range stored {
		args = append(args, telemetryInsertArgs(record, now)...)
	}
	if _, err := sink.pool.Exec(ctx, telemetryRawInsertStatement(len(stored)), args...); err != nil {
		t.Fatalf("insert rows without rollup: %v", err)
	}
	if got := countRollupSessions(t, sink); got != 0 {
		t.Fatalf("expected no rollup rows before backfill, found %d", got)
	}
	// Forget the completed backfill so the next start redoes it from the
	// oldest partition up to its own start time.
	if _, err := sink.pool.Exec(ctx, `DELETE FROM telemetry_rollup_state`); err != nil {
		t.Fatalf("reset rollup state: %v", err)
	}

	reopened := newTestPostgresTelemetrySinkWithoutCleanup(t, now.Add(time.Minute))
	t.Cleanup(func() { reopened.Close() })
	if got := countRollupSessions(t, sink); got == 0 {
		t.Fatal("expected the backfill to populate the rollup")
	}
	var until, through time.Time
	if err := sink.pool.QueryRow(ctx, `
		SELECT u.value, d.value FROM telemetry_rollup_state u, telemetry_rollup_state d
		WHERE u.key = 'backfill_until' AND d.key = 'backfill_done_through'`).Scan(&until, &through); err != nil {
		t.Fatalf("read rollup state: %v", err)
	}
	if !until.Equal(now.Add(time.Minute)) || through.Before(until) {
		t.Fatalf("backfill watermark did not reach its end: until=%s done_through=%s", until, through)
	}
	// The top-apps rollup is fed by ingestion, not the backfill, and the
	// application_connection records above were never stored; feed them so
	// the overview's top_applications panel has its usual input.
	var appRecords []TelemetryRecord
	for _, record := range records {
		if record.Event.Event == telemetryAppConnectionEvent {
			appRecords = append(appRecords, record)
		}
	}
	if err := reopened.WriteTelemetry(ctx, appRecords); err != nil {
		t.Fatalf("write application records: %v", err)
	}
	assertRollupMatchesReference(t, reopened, records, now)
}

// assertRollupMatchesReference holds every rollup-served query (overview,
// every sessions page, relay stats) for every rollup window to the in-memory
// reading of the fixture.
func assertRollupMatchesReference(t *testing.T, sink *PostgresTelemetrySink, records []TelemetryRecord, now time.Time) {
	t.Helper()
	for _, window := range []time.Duration{24 * time.Hour, telemetryRetention, 14 * 24 * time.Hour, telemetryRollupRetention} {
		assertRollupWindowMatchesReference(t, sink, records, now, window)
	}
}

func assertRollupWindowMatchesReference(t *testing.T, sink *PostgresTelemetrySink, records []TelemetryRecord, now time.Time, window time.Duration) {
	t.Helper()
	reference := newTelemetryReaderQuerier(rollupReferenceStore(t, records, now))
	if _, ok := sink.rollupSessions(now, window); !ok {
		t.Fatalf("expected the %s window to be served from the rollup", window)
	}
	want, err := reference.TelemetryOverview(now, window)
	if err != nil {
		t.Fatalf("reference overview (%s): %v", window, err)
	}
	got, err := sink.TelemetryOverview(now, window)
	if err != nil {
		t.Fatalf("rollup overview (%s): %v", window, err)
	}
	assertSameJSON(t, fmt.Sprintf("rollup overview window=%s", window), want, got)

	wantSessions, wantTotal, err := reference.TelemetrySessions(now, window, 0, 100, sessionSort{})
	if err != nil {
		t.Fatalf("reference sessions (%s): %v", window, err)
	}
	gotSessions, gotTotal, err := sink.TelemetrySessions(now, window, 0, 100, sessionSort{})
	if err != nil {
		t.Fatalf("rollup sessions (%s): %v", window, err)
	}
	if wantTotal != gotTotal {
		t.Fatalf("rollup sessions total (%s): reference %d, rollup %d", window, wantTotal, gotTotal)
	}
	assertSameJSON(t, fmt.Sprintf("rollup sessions window=%s", window), wantSessions, gotSessions)

	registered := []string{"relay-current"}
	wantRelays, err := reference.TelemetryRelayStats(now, window, registered)
	if err != nil {
		t.Fatalf("reference relay stats (%s): %v", window, err)
	}
	gotRelays, err := sink.TelemetryRelayStats(now, window, registered)
	if err != nil {
		t.Fatalf("rollup relay stats (%s): %v", window, err)
	}
	assertSameJSON(t, fmt.Sprintf("rollup relay stats window=%s", window), wantRelays, gotRelays)
}

func countRollupSessions(t *testing.T, sink *PostgresTelemetrySink) int {
	t.Helper()
	var count int
	if err := sink.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM telemetry_sessions`).Scan(&count); err != nil {
		t.Fatalf("count rollup sessions: %v", err)
	}
	return count
}

// TestPostgresTelemetryRollupMergeIsOrderIndependent pins the merge against
// the interleaving the backfill produces in practice: a live event for a
// session lands first (the broker is already ingesting while it backfills),
// then the session's older history arrives chunk by chunk. The later history
// chunk must still override the earlier one — a merge keyed on the whole
// session's last_seen_at would freeze the first chunk's value because the
// live row stays "newer" — while neither may override what the live event
// itself supplied. Whichever order the chunks are applied in, the result
// must equal a single-pass aggregation of the same events.
func TestPostgresTelemetryRollupMergeIsOrderIndependent(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()
	history := []TelemetryRecord{
		// 09:xx: first chunk, country DE, city Berlin, relay-1 stamped.
		dashboardRecord(now.Add(-3*time.Hour), "h1", "connection_attempted", "client-first", "session-x", "relay-1",
			map[string]string{"country": "DE", "city": "Berlin", "app_version": "1.0"}, nil),
		// 10:xx: second chunk, country CA, no city, relay-2.
		dashboardRecord(now.Add(-2*time.Hour), "h2", "connection_succeeded", "client-second", "session-x", "relay-2",
			map[string]string{"country": "CA"}, map[string]int64{"bytes_sent": 10}),
	}
	history[0].RelayNodeClass = relay.NodeClassFoundation
	live := dashboardRecord(now.Add(-time.Minute), "l1", "session_heartbeat", "client-second", "session-x", "",
		map[string]string{"app_version": "1.1"}, map[string]int64{"session_duration_ms": 5000, "bytes_sent": 5})

	for _, order := range [][]int{{0, 1}, {1, 0}} {
		cleanupPostgresTelemetry(t, sink)
		for _, record := range history {
			if err := sink.ensurePartition(ctx, record.ReceivedAt); err != nil {
				t.Fatalf("ensure partition: %v", err)
			}
			if _, err := sink.pool.Exec(ctx, telemetryRawInsertStatement(1), telemetryInsertArgs(record, now)...); err != nil {
				t.Fatalf("insert history row: %v", err)
			}
		}
		// Live ingestion first, then the history in the given chunk order.
		if err := sink.WriteTelemetry(ctx, []TelemetryRecord{live}); err != nil {
			t.Fatalf("write live record: %v", err)
		}
		if err := sink.flush(); err != nil {
			t.Fatalf("flush live record: %v", err)
		}
		for _, i := range order {
			from := history[i].ReceivedAt.Truncate(time.Hour)
			if _, err := sink.pool.Exec(ctx, telemetryRollupBackfillStatement, from, from.Add(time.Hour)); err != nil {
				t.Fatalf("backfill chunk %d: %v", i, err)
			}
		}
		sessions, _, err := sink.TelemetrySessions(now, 24*time.Hour, 0, 10, sessionSort{})
		if err != nil {
			t.Fatalf("rollup sessions: %v", err)
		}
		memory := newTelemetryReaderQuerier(rollupReferenceStore(t, append(append([]TelemetryRecord{}, history...), live), now))
		want, _, err := memory.TelemetrySessions(now, 24*time.Hour, 0, 10, sessionSort{})
		if err != nil {
			t.Fatalf("reference sessions: %v", err)
		}
		assertSameJSON(t, fmt.Sprintf("merge order %v", order), want, sessions)
		got := sessions[0]
		if got.Country != "CA" || got.City != "Berlin" || got.AppVersion != "1.1" || got.ClientID != "client-first" ||
			got.RelayID != "relay-2" || got.RelayNodeClass != "" || got.BytesSent != 10 || got.DurationMS != 5000 {
			t.Fatalf("merge order %v produced %+v", order, got)
		}
	}
}

// TestPostgresTelemetryRollupMergeBreaksReceiptTiesOnOccurrence covers an
// upload split across the insert chunk boundary. Every event of one upload
// shares a received_at, and the batch is not in occurred_at order, so the
// later chunk can hold an event that occurred EARLIER than one in the first
// chunk. The merge must resolve the receipt-time tie on occurred_at — the
// canonical event order — rather than let the later chunk win, exactly as
// the event path's single-pass aggregation of the whole upload does. (The
// in-memory aggregator folds an upload in arrival order instead, so it is
// not the reference here; the event path is.)
func TestPostgresTelemetryRollupMergeBreaksReceiptTiesOnOccurrence(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	received := now.Add(-time.Minute)
	record := func(id string, occurredMinutesAgo int, event string, attributes map[string]string, relayID string) TelemetryRecord {
		r := dashboardRecord(now.Add(-time.Duration(occurredMinutesAgo)*time.Minute), id, event, "client-t", "session-t", relayID, attributes, nil)
		r.ReceivedAt = received
		return r
	}
	// First chunk: the latest-occurring event (CA, relay-new stamped
	// foundation) leads, then filler to reach the chunk boundary.
	batch := []TelemetryRecord{record("lead", 2, "connection_attempted", map[string]string{"country": "CA"}, "relay-new")}
	batch[0].RelayNodeClass = relay.NodeClassFoundation
	for i := 1; i < postgresTelemetryInsertChunk; i++ {
		// Filler both paths read alike: an event stored as a row (a heartbeat
		// is not) that feeds no count without a relay.
		batch = append(batch, record(fmt.Sprintf("fill-%d", i), 20+i, "relay_failover", nil, ""))
	}
	// Second chunk: an older-occurring event with a different country, relay
	// and class (volunteer stamp on relay-old).
	tail := record("tail", 10, "client_seen", map[string]string{"country": "DE", "city": "Bonn"}, "relay-old")
	tail.RelayNodeClass = relay.NodeClassVolunteer
	batch = append(batch, tail)
	if err := sink.WriteTelemetry(context.Background(), batch); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	if err := sink.flush(); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}
	for _, window := range []time.Duration{24 * time.Hour, telemetryRetention} {
		// The event path aggregates the whole upload in one pass.
		sink.rollupReady.Store(false)
		wantOverview, err := sink.TelemetryOverview(now, window)
		if err != nil {
			t.Fatalf("event-path overview (%s): %v", window, err)
		}
		wantSessions, _, err := sink.TelemetrySessions(now, window, 0, 10, sessionSort{})
		if err != nil {
			t.Fatalf("event-path sessions (%s): %v", window, err)
		}
		wantRelays, err := sink.TelemetryRelayStats(now, window, nil)
		if err != nil {
			t.Fatalf("event-path relay stats (%s): %v", window, err)
		}
		sink.rollupReady.Store(true)
		gotOverview, err := sink.TelemetryOverview(now, window)
		if err != nil {
			t.Fatalf("rollup overview (%s): %v", window, err)
		}
		gotSessions, _, err := sink.TelemetrySessions(now, window, 0, 10, sessionSort{})
		if err != nil {
			t.Fatalf("rollup sessions (%s): %v", window, err)
		}
		gotRelays, err := sink.TelemetryRelayStats(now, window, nil)
		if err != nil {
			t.Fatalf("rollup relay stats (%s): %v", window, err)
		}
		assertSameJSON(t, fmt.Sprintf("tie overview window=%s", window), wantOverview, gotOverview)
		assertSameJSON(t, fmt.Sprintf("tie sessions window=%s", window), wantSessions, gotSessions)
		assertSameJSON(t, fmt.Sprintf("tie relay stats window=%s", window), wantRelays, gotRelays)
		if got := gotSessions[0]; got.Country != "CA" || got.City != "Bonn" || got.RelayID != "relay-new" || got.RelayNodeClass != relay.NodeClassFoundation {
			t.Fatalf("receipt tie resolved wrongly (%s): %+v", window, got)
		}
	}
}

// TestPostgresTelemetryRollupRelayClassFollowsReceipt pins the retained relay
// class to receipt order, like the accumulator: a delayed upload whose event
// occurred in an earlier hour but arrived later carries the current stamp,
// and must win over the stamp received earlier, on both query paths.
func TestPostgresTelemetryRollupRelayClassFollowsReceipt(t *testing.T) {
	now := time.Date(2026, 6, 24, 11, 0, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	prompt := dashboardRecord(now.Add(-30*time.Minute), "p", "connection_succeeded", "client-a", "session-a", "relay-x", nil, nil)
	prompt.RelayNodeClass = relay.NodeClassVolunteer
	// Occurred at 09:50 (the previous hour bucket) but received at 10:40,
	// after the volunteer stamp — the relay was re-registered as foundation
	// in between, and that is the class the dashboard must show.
	delayed := dashboardRecord(now.Add(-70*time.Minute), "d", "connection_succeeded", "client-b", "session-b", "relay-x", nil, nil)
	delayed.ReceivedAt = now.Add(-20 * time.Minute)
	delayed.RelayNodeClass = relay.NodeClassFoundation
	records := []TelemetryRecord{prompt, delayed}
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	memory := newTelemetryReaderQuerier(rollupReferenceStore(t, records, now))
	// 1h: only the prompt event occurred in-window, so volunteer; 24h: both,
	// and the later-received foundation stamp wins.
	for window, wantClass := range map[time.Duration]string{time.Hour: relay.NodeClassVolunteer, 24 * time.Hour: relay.NodeClassFoundation} {
		overview, err := sink.TelemetryOverview(now, window)
		if err != nil {
			t.Fatalf("overview (%s): %v", window, err)
		}
		if len(overview.TopRelays) != 1 || overview.TopRelays[0].NodeClass != wantClass {
			t.Fatalf("window %s top relays = %+v, want class %s", window, overview.TopRelays, wantClass)
		}
		want, err := memory.TelemetryOverview(now, window)
		if err != nil {
			t.Fatalf("reference overview (%s): %v", window, err)
		}
		assertSameJSON(t, fmt.Sprintf("class overview window=%s", window), want, overview)
		stats, err := sink.TelemetryRelayStats(now, window, nil)
		if err != nil {
			t.Fatalf("relay stats (%s): %v", window, err)
		}
		if len(stats.Relays) != 1 || stats.Relays[0].NodeClass != wantClass {
			t.Fatalf("window %s relay stats = %+v, want class %s", window, stats.Relays, wantClass)
		}
	}
}

// TestPostgresTelemetryRollupWindowSelection pins where a window's sessions
// come from: the stored events until the backfill has completed, then the
// rollup, which a window of up to a day reads through last_seen_hour once that
// is known to be set as far back as the window reaches, and which only a window
// of more than a week reads together with the archive.
func TestPostgresTelemetryRollupWindowSelection(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	windows := []time.Duration{time.Hour, 24 * time.Hour, telemetryRetention, 14 * 24 * time.Hour, telemetryRollupRetention}
	sink := &PostgresTelemetrySink{backfillDone: make(chan struct{})}
	sink.sessionHourFrom.Store(now.Add(-telemetrySessionHourRepairWindow).UnixNano())
	for _, window := range windows {
		if _, ok := sink.rollupSessions(now, window); ok {
			t.Fatalf("window %s must not use the rollup before the backfill completes", window)
		}
	}
	sink.markRollupReady()
	for _, window := range windows {
		want := telemetryRollupSessions
		switch {
		case window <= 24*time.Hour:
			want = telemetryRecentSessions
		case window > telemetryRetention:
			want = telemetryLongSessions
		}
		if sessions, ok := sink.rollupSessions(now, window); !ok || sessions != want {
			t.Fatalf("window %s is served from %+v (ok=%t), want %+v", window, sessions, ok, want)
		}
	}
	// A window's receipt bound reaches an hour further back than the window;
	// an hour column vouched for over less than that sends it to the scan.
	for _, window := range []time.Duration{time.Hour, 24 * time.Hour} {
		reach := window + time.Hour
		for from, want := range map[time.Duration]telemetrySessionScope{
			0:                   telemetryRollupSessions, // not prepared yet
			reach:               telemetryRecentSessions,
			reach - time.Second: telemetryRollupSessions,
		} {
			sink.sessionHourFrom.Store(0)
			if from != 0 {
				sink.sessionHourFrom.Store(now.Add(-from).UnixNano())
			}
			if sessions, _ := sink.rollupSessions(now, window); sessions != want {
				t.Fatalf("hour column set from %s back: window %s served from %+v, want %+v", from, window, sessions, want)
			}
		}
	}
}

// TestPostgresTelemetryRollupPrune ages rollup rows out at the rollup's own
// retention (sessions by their latest event, hourly counts by their hour) and
// moves sessions older than the raw-event retention to the archive, which has
// no IP-level fields, and where the long windows still count them. A session
// that age which a client clock running ahead keeps in the 7d window stays, but
// loses its IP-level fields (including the ISP label's organization and ASN
// fallbacks) all the same.
func TestPostgresTelemetryRollupPrune(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()
	expired := now.Add(-telemetryRollupRetention - 2*time.Hour)
	aged := now.Add(-telemetryRetention - 2*time.Hour)
	recent := now.Add(-time.Hour)
	located := map[string]string{"city": "Berlin", "isp": "ExampleNet", "organization": "Example Org", "asn": "AS64500", "client_ip": "198.51.100.7", "country": "DE"}
	// The ISP label falls back to organization, then asn, so each fallback
	// must go too: these sessions carry only one of them.
	orgOnly := map[string]string{"organization": "Fallback Org"}
	asnOnly := map[string]string{"asn": "AS64501"}
	ahead := func(session string, attributes map[string]string) TelemetryRecord {
		record := dashboardRecord(now.Add(-telemetryRetention-20*time.Minute), session+"-1", "connection_succeeded", "client-ahead", session, "relay-1", attributes, nil)
		record.Event.OccurredAt = record.ReceivedAt.Add(40 * time.Minute)
		return record
	}
	records := []TelemetryRecord{
		dashboardRecord(expired, "expired-1", "connection_succeeded", "client-expired", "session-expired", "relay-1", nil, nil),
		dashboardRecord(aged, "aged-1", "client_seen", "client-aged", "session-aged", "", located, nil),
		dashboardRecord(aged.Add(time.Minute), "aged-2", "connection_succeeded", "client-aged", "session-aged", "relay-1", located, nil),
		ahead("session-ahead", located),
		ahead("session-ahead-org", orgOnly),
		ahead("session-ahead-asn", asnOnly),
		dashboardRecord(recent, "recent-1", "client_seen", "client-recent", "session-recent", "", located, nil),
		dashboardRecord(recent.Add(time.Minute), "recent-2", "connection_succeeded", "client-recent", "session-recent", "relay-1", located, nil),
	}
	if err := sink.WriteTelemetry(ctx, records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	if err := sink.flush(); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}
	if got := countRollupSessions(t, sink); got != 6 {
		t.Fatalf("expected 6 rollup sessions before prune, got %d", got)
	}
	// Twice: the second pass must find nothing left to move, blank or delete.
	for pass := 0; pass < 2; pass++ {
		if _, err := sink.PruneTelemetry(now); err != nil {
			t.Fatalf("prune: %v", err)
		}
	}

	ordering := ""
	for _, column := range telemetrySessionIPFields {
		ordering += " AND " + column + "_at IS NULL AND " + column + "_occurred_at IS NULL"
	}
	rows, err := sink.pool.Query(ctx, `SELECT session_id, observed_client_ip, reported_client_ip, fallback_source_ip, city, isp, organization, asn, country,
		TRUE`+ordering+`
		FROM telemetry_sessions ORDER BY session_id`)
	if err != nil {
		t.Fatalf("read rollup sessions: %v", err)
	}
	type kept struct {
		observed, reported, fallback, city, isp, organization, asn, country string
		orderingBlank                                                       bool
	}
	got := make(map[string]kept)
	for rows.Next() {
		var id string
		var row kept
		if err := rows.Scan(&id, &row.observed, &row.reported, &row.fallback, &row.city, &row.isp, &row.organization, &row.asn, &row.country, &row.orderingBlank); err != nil {
			t.Fatalf("scan rollup session: %v", err)
		}
		got[id] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read rollup sessions: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("telemetry_sessions after prune = %v, want session-recent and the three whose clock ran ahead", got)
	}
	if ahead := got["session-ahead"]; ahead != (kept{country: "DE", orderingBlank: true}) {
		t.Fatalf("session-ahead = %+v, want IP fields, city, ISP, organization and ASN blanked and country kept", ahead)
	}
	for _, id := range []string{"session-ahead-org", "session-ahead-asn"} {
		if ahead := got[id]; ahead != (kept{orderingBlank: true}) {
			t.Fatalf("%s = %+v, want its ISP fallback blanked", id, ahead)
		}
	}
	if recent := got["session-recent"]; recent != (kept{observed: "203.0.113.20", reported: "198.51.100.7", fallback: "203.0.113.20", city: "Berlin", isp: "ExampleNet", organization: "Example Org", asn: "AS64500", country: "DE"}) {
		t.Fatalf("recent session = %+v, want its IP-level fields intact", recent)
	}
	if archived := archivedSessionIDs(t, sink); !slices.Equal(archived, []string{"session-aged"}) {
		t.Fatalf("archived sessions = %v, want session-aged: session-expired is past the rollup's retention", archived)
	}
	var hours int
	if err := sink.pool.QueryRow(ctx, `SELECT COUNT(DISTINCT hour) FROM telemetry_event_counts`).Scan(&hours); err != nil {
		t.Fatalf("count event-count hours: %v", err)
	}
	if hours != 3 {
		t.Fatalf("expected the counts of the aged, the ahead and the recent hour after prune, got %d hours", hours)
	}

	// The 7d window still holds what lies in it by the clients' clocks.
	if sessions, total, err := sink.TelemetrySessions(now, telemetryRetention, 0, 10, sessionSort{}); err != nil || total != 4 || len(sessions) != 4 {
		t.Fatalf("7d sessions = %+v (total %d), %v, want every one but session-aged", sessions, total, err)
	}
	// The 14d window still counts the aged session too, without its location.
	overview, err := sink.TelemetryOverview(now, 14*24*time.Hour)
	if err != nil {
		t.Fatalf("14d overview: %v", err)
	}
	if overview.Totals.Sessions != 5 || overview.Totals.Successes != 5 {
		t.Fatalf("14d totals = %+v, want every surviving session", overview.Totals)
	}
	if len(overview.TopCities) != 1 || overview.TopCities[0] != (countSummary{Name: "Berlin", Count: 1}) {
		t.Fatalf("14d top cities = %+v, want only the recent session's city", overview.TopCities)
	}
	if len(overview.TopISPs) != 1 || overview.TopISPs[0] != (countSummary{Name: "ExampleNet", Count: 1}) {
		t.Fatalf("14d top ISPs = %+v, want only the recent session's ISP", overview.TopISPs)
	}
	sessions, total, err := sink.TelemetrySessions(now, 14*24*time.Hour, 0, 10, sessionSort{})
	if err != nil {
		t.Fatalf("14d sessions: %v", err)
	}
	if total != 5 || len(sessions) != 5 || sessions[0].SessionID != "session-recent" || sessions[4].SessionID != "session-aged" {
		t.Fatalf("14d sessions = %+v (total %d), want recent first and the aged one last", sessions, total)
	}
	for _, aged := range sessions[1:] {
		if aged.SourceIP != "" || aged.City != "" || aged.ISP != "" || aged.Organization != "" || aged.ASN != "" {
			t.Fatalf("aged session summary = %+v, want no source IP, city, ISP, organization or ASN", aged)
		}
	}

	// An hour on, no clock keeps an aged session in the 7d window.
	if _, err := sink.PruneTelemetry(now.Add(time.Hour)); err != nil {
		t.Fatalf("prune an hour later: %v", err)
	}
	if archived := archivedSessionIDs(t, sink); !slices.Equal(archived, []string{"session-aged", "session-ahead", "session-ahead-asn", "session-ahead-org"}) {
		t.Fatalf("archived sessions an hour later = %v", archived)
	}
}

// TestPostgresTelemetryLongWindowTrendIsDaily pins the long windows' daily
// trend buckets: UTC-day aligned, spanning the window, with each day summing
// its hours.
func TestPostgresTelemetryLongWindowTrendIsDaily(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()
	day := 24 * time.Hour
	tenDaysAgo := now.Add(-10 * day)
	records := []TelemetryRecord{
		dashboardRecord(tenDaysAgo, "old-1", "connection_attempted", "client-1", "session-1", "relay-1", nil, nil),
		dashboardRecord(tenDaysAgo.Add(2*time.Hour), "old-2", "connection_attempted", "client-2", "session-2", "relay-1", nil, nil),
		dashboardRecord(tenDaysAgo.Add(2*time.Hour), "old-3", "connection_succeeded", "client-2", "session-2", "relay-1", nil, nil),
		dashboardRecord(now.Add(-time.Minute), "new-1", "connection_failed", "client-3", "session-3", "relay-1", nil, nil),
	}
	if err := sink.WriteTelemetry(ctx, records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	for _, window := range []time.Duration{14 * day, 31 * day} {
		overview, err := sink.TelemetryOverview(now, window)
		if err != nil {
			t.Fatalf("overview (%s): %v", window, err)
		}
		first := now.Add(-window).Truncate(day)
		if len(overview.Trend) != int(window/day)+1 || !overview.Trend[0].Time.Equal(first) {
			t.Fatalf("window %s trend has %d buckets from %s, want %d daily buckets from %s",
				window, len(overview.Trend), overview.Trend[0].Time, int(window/day)+1, first)
		}
		for i, point := range overview.Trend {
			if want := first.Add(time.Duration(i) * day); !point.Time.Equal(want) {
				t.Fatalf("window %s bucket %d at %s, want %s", window, i, point.Time, want)
			}
			var want trendPoint
			switch point.Time {
			case tenDaysAgo.Truncate(day):
				want = trendPoint{Time: point.Time, Attempts: 2, Successes: 1}
			case now.Truncate(day):
				want = trendPoint{Time: point.Time, Failures: 1}
			default:
				want = trendPoint{Time: point.Time}
			}
			if point != want {
				t.Fatalf("window %s bucket %s = %+v, want %+v", window, point.Time, point, want)
			}
		}
	}
}

func TestPostgresTelemetryQuerierMatchesInMemoryWhenEmpty(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	memory := newTelemetryReaderQuerier(&dashboardTelemetryStore{})

	want, err := memory.TelemetryOverview(now, time.Hour)
	if err != nil {
		t.Fatalf("in-memory empty overview: %v", err)
	}
	got, err := sink.TelemetryOverview(now, time.Hour)
	if err != nil {
		t.Fatalf("postgres empty overview: %v", err)
	}
	assertSameJSON(t, "empty overview", want, got)

	wantSessions, wantTotal, err := memory.TelemetrySessions(now, time.Hour, 0, 25, sessionSort{})
	if err != nil {
		t.Fatalf("in-memory empty sessions: %v", err)
	}
	gotSessions, gotTotal, err := sink.TelemetrySessions(now, time.Hour, 0, 25, sessionSort{})
	if err != nil {
		t.Fatalf("postgres empty sessions: %v", err)
	}
	if wantTotal != 0 || gotTotal != 0 {
		t.Fatalf("expected zero totals, got in-memory %d, postgres %d", wantTotal, gotTotal)
	}
	assertSameJSON(t, "empty sessions", wantSessions, gotSessions)

	wantRelayStats, err := memory.TelemetryRelayStats(now, time.Hour, nil)
	if err != nil {
		t.Fatalf("in-memory empty relay stats: %v", err)
	}
	gotRelayStats, err := sink.TelemetryRelayStats(now, time.Hour, nil)
	if err != nil {
		t.Fatalf("postgres empty relay stats: %v", err)
	}
	assertSameJSON(t, "empty relay stats", wantRelayStats, gotRelayStats)
}

// TestPostgresTelemetryFailureDiagnostics asserts the SQL path's failure fields
// directly (the parity tests only prove the two backends agree). It exercises
// the error_type fallback, latest-non-empty-wins across two connection_failed
// events, the attribute-less "unknown · unknown" panel key, and a relay
// TopFailureReason tie resolved lexicographically.
func TestPostgresTelemetryFailureDiagnostics(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	records := []TelemetryRecord{
		// session-a: the first failure classifies a stage and (via error_type,
		// no failure_reason yet) a reason plus a detail; the later failure
		// reports an empty stage and nothing else, so the earlier non-empty
		// values must survive.
		dashboardRecord(now.Add(-5*time.Minute), "a1", "connection_failed", "client-a", "session-a", "",
			map[string]string{"failure_stage": "tls_handshake", "error_type": "cert_error", "failure_detail": "certificate expired"}, nil),
		dashboardRecord(now.Add(-4*time.Minute), "a2", "connection_failed", "client-a", "session-a", "",
			map[string]string{"failure_stage": ""}, nil),
		// session-b: a bare connection_failed with no diagnostics keys the panel
		// as "unknown · unknown".
		dashboardRecord(now.Add(-3*time.Minute), "b1", "connection_failed", "client-b", "session-b", "", nil, nil),
		// relay-tie: bravo via error_type, alpha via failure_reason (preferred
		// over its own error_type). One each ties, so alpha wins the tiebreak.
		dashboardRecord(now.Add(-6*time.Minute), "r1", "relay_attempt_failed", "client-c", "session-c", "relay-tie",
			map[string]string{"error_type": "bravo"}, nil),
		dashboardRecord(now.Add(-2*time.Minute), "r2", "relay_attempt_failed", "client-d", "session-d", "relay-tie",
			map[string]string{"failure_reason": "alpha", "error_type": "zzz"}, nil),
	}
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}

	overview, err := sink.TelemetryOverview(now, time.Hour)
	if err != nil {
		t.Fatalf("postgres overview: %v", err)
	}
	// The overview no longer carries the session list; the per-session failure
	// fields come from the sessions endpoint the dashboard reads.
	sessions, _, err := sink.TelemetrySessions(now, time.Hour, 0, 100, sessionSort{})
	if err != nil {
		t.Fatalf("postgres sessions: %v", err)
	}

	session := recentByID(sessions)["session-a"]
	if session.Status != "failed" {
		t.Fatalf("session-a status = %q, want failed", session.Status)
	}
	if session.FailureStage != "tls_handshake" || session.FailureReason != "cert_error" || session.FailureDetail != "certificate expired" {
		t.Fatalf("session-a failure fields wrong (latest-empty must not clobber): %+v", session)
	}

	if got := countByName(overview.FailureReasons, "tls_handshake · cert_error"); got != 1 {
		t.Fatalf("failure_reasons 'tls_handshake · cert_error' = %d, want 1: %+v", got, overview.FailureReasons)
	}
	// session-a's empty second failure and session-b's bare failure both key here.
	if got := countByName(overview.FailureReasons, "unknown · unknown"); got != 2 {
		t.Fatalf("failure_reasons 'unknown · unknown' = %d, want 2: %+v", got, overview.FailureReasons)
	}

	byRelay := make(map[string]relaySummary, len(overview.TopRelays))
	for _, relay := range overview.TopRelays {
		byRelay[relay.RelayID] = relay
	}
	if got := byRelay["relay-tie"]; got.Failures != 2 || got.TopFailureReason != "alpha" {
		t.Fatalf("relay-tie summary = %+v, want failures=2 top=alpha", got)
	}
}

// recentWindowReferenceStore is the in-memory store a short window's sessions
// are held to. A window served from the rollup holds each session whose latest
// event lies in it, with everything the session ever reported, so the
// reference keeps every event of those sessions and no other (and is then read
// over a window long enough for all of them).
func recentWindowReferenceStore(t *testing.T, records []TelemetryRecord, now time.Time, window time.Duration) *dashboardTelemetryStore {
	t.Helper()
	type span struct{ started, lastOccurred, lastSeen time.Time }
	spans := make(map[string]*span)
	for _, record := range records {
		if record.Event.Event == telemetryAppConnectionEvent {
			continue // never part of a session
		}
		at := spans[record.Event.SessionID]
		if at == nil {
			at = &span{started: record.Event.OccurredAt}
			spans[record.Event.SessionID] = at
		}
		if record.Event.OccurredAt.Before(at.started) {
			at.started = record.Event.OccurredAt
		}
		if record.Event.OccurredAt.After(at.lastOccurred) {
			at.lastOccurred = record.Event.OccurredAt
		}
		if record.ReceivedAt.After(at.lastSeen) {
			at.lastSeen = record.ReceivedAt
		}
	}
	start := now.Add(-window)
	var members []TelemetryRecord
	for _, record := range records {
		at := spans[record.Event.SessionID]
		if at == nil || record.Event.Event == telemetryAppConnectionEvent {
			continue
		}
		if at.lastSeen.After(start.Add(-maxTelemetryFutureSkew)) && !at.lastOccurred.Before(start) && !at.started.After(now) {
			members = append(members, record)
		}
	}
	return rollupReferenceStore(t, members, now)
}

// TestPostgresTelemetryRecentWindowMatchesReference holds the 1h window, which
// finds its sessions through last_seen_hour, to the in-memory reading of the
// fixture: its sessions are the ones whose latest event is in the window,
// each with everything it ever reported (session-android is active on the
// strength of one heartbeat, and keeps the attributes it sent before the
// window opened), while everything that counts connection events counts the
// window's own, edge exact. It must also answer exactly as a scan of the
// table.
func TestPostgresTelemetryRecentWindowMatchesReference(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	records := parityTelemetryRecords(now)
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	const window = time.Hour
	if sessions, ok := sink.rollupSessions(now, window); !ok || sessions != telemetryRecentSessions {
		t.Fatal("expected the 1h window to find its sessions through last_seen_hour")
	}
	registered := []string{"relay-current"}

	sessionReference := newTelemetryReaderQuerier(recentWindowReferenceStore(t, records, now, window))
	wantSessions, wantTotal, err := sessionReference.TelemetrySessions(now, telemetryRollupRetention, 0, 100, sessionSort{})
	if err != nil {
		t.Fatalf("reference sessions: %v", err)
	}
	gotSessions, gotTotal, err := sink.TelemetrySessions(now, window, 0, 100, sessionSort{})
	if err != nil {
		t.Fatalf("postgres sessions: %v", err)
	}
	if wantTotal != gotTotal {
		t.Fatalf("sessions total: reference %d, postgres %d", wantTotal, gotTotal)
	}
	assertSameJSON(t, "1h sessions", wantSessions, gotSessions)
	android := recentByID(gotSessions)["session-android"]
	if !android.Active || android.Status != "succeeded" || android.AppVersion != "1.2.0" || android.Country != "DE" || android.BytesReceived != 9000 {
		t.Fatalf("session-android in the 1h window = %+v", android)
	}

	// Who is in the window (sessions, clients, places, activity) reads the
	// window's sessions; what happened in it (attempts, successes, failures
	// and every event-grain panel) reads the window's events alone, as the
	// in-memory aggregation of the same hour does.
	bySession, err := sessionReference.TelemetryOverview(now, telemetryRollupRetention)
	if err != nil {
		t.Fatalf("reference session overview: %v", err)
	}
	memoryStore := &dashboardTelemetryStore{}
	if err := memoryStore.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry to in-memory store: %v", err)
	}
	want, err := newTelemetryReaderQuerier(memoryStore).TelemetryOverview(now, window)
	if err != nil {
		t.Fatalf("reference event overview: %v", err)
	}
	want.Totals.Clients, want.Totals.Sessions = bySession.Totals.Clients, bySession.Totals.Sessions
	want.Totals.ActiveClients, want.Totals.ActiveSessions = bySession.Totals.ActiveClients, bySession.Totals.ActiveSessions
	want.TopCountries, want.TopCities, want.TopISPs = bySession.TopCountries, bySession.TopCities, bySession.TopISPs
	want.ActiveRelays, want.ActiveCountries, want.ActiveCities = bySession.ActiveRelays, bySession.ActiveCountries, bySession.ActiveCities
	want.ActiveISPs, want.ActiveOS = bySession.ActiveISPs, bySession.ActiveOS
	got, err := sink.TelemetryOverview(now, window)
	if err != nil {
		t.Fatalf("postgres overview: %v", err)
	}
	// An active relay's class comes from the window's events, which the two
	// references split between them; its name and count are what is compared.
	withoutClass := func(relays []countSummary) []countSummary {
		bare := append([]countSummary{}, relays...)
		for i := range bare {
			bare[i].NodeClass = ""
		}
		return bare
	}
	wantBare, gotBare := want, got
	wantBare.ActiveRelays, gotBare.ActiveRelays = withoutClass(want.ActiveRelays), withoutClass(got.ActiveRelays)
	assertSameJSON(t, "1h overview", wantBare, gotBare)
	if got.Totals.ActiveSessions == 0 || len(got.ActiveRelays) == 0 {
		t.Fatalf("expected active sessions in the 1h window, got totals %+v", got.Totals)
	}

	gotRelays, err := sink.TelemetryRelayStats(now, window, registered)
	if err != nil {
		t.Fatalf("postgres relay stats: %v", err)
	}

	// The same window by a scan of the table, as before the hour column is
	// known to be set.
	hourFrom := sink.sessionHourFrom.Swap(0)
	defer sink.sessionHourFrom.Store(hourFrom)
	if sessions, ok := sink.rollupSessions(now, window); !ok || sessions != telemetryRollupSessions {
		t.Fatal("expected the 1h window to scan the rollup without the hour column")
	}
	scanOverview, err := sink.TelemetryOverview(now, window)
	if err != nil {
		t.Fatalf("scan overview: %v", err)
	}
	assertSameJSON(t, "1h overview by scan", scanOverview, got)
	scanSessions, scanTotal, err := sink.TelemetrySessions(now, window, 0, 100, sessionSort{})
	if err != nil {
		t.Fatalf("scan sessions: %v", err)
	}
	if scanTotal != gotTotal {
		t.Fatalf("sessions total: scan %d, hour index %d", scanTotal, gotTotal)
	}
	assertSameJSON(t, "1h sessions by scan", scanSessions, gotSessions)
	scanRelays, err := sink.TelemetryRelayStats(now, window, registered)
	if err != nil {
		t.Fatalf("scan relay stats: %v", err)
	}
	assertSameJSON(t, "1h relay stats by scan", scanRelays, gotRelays)
}

// TestPostgresTelemetryRecentWindowCountsItsOwnConnections pins the 1h
// window's connection statistics to the window: sessions that connected
// hours ago and are still running belong to it and are active, but their old
// successes are not this hour's, and an event earlier in the window's first
// clock hour is not in the window at all.
func TestPostgresTelemetryRecentWindowCountsItsOwnConnections(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	var records []TelemetryRecord
	for i := 0; i < 9; i++ {
		client, session := fmt.Sprintf("client-%d", i), fmt.Sprintf("session-%d", i)
		records = append(records,
			dashboardRecord(now.Add(-3*time.Hour), "try-"+session, "connection_attempted", client, session, "relay-1", nil, nil),
			dashboardRecord(now.Add(-3*time.Hour), "ok-"+session, "connection_succeeded", client, session, "relay-1", nil, nil),
			dashboardRecord(now.Add(-time.Minute), "hb-"+session, telemetryHeartbeatEvent, client, session, "relay-1", nil, nil))
	}
	records = append(records,
		dashboardRecord(now.Add(-10*time.Minute), "try-new", "connection_attempted", "client-new", "session-new", "relay-1", nil, nil),
		dashboardRecord(now.Add(-10*time.Minute), "fail-new", "connection_failed", "client-new", "session-new", "",
			map[string]string{"failure_stage": "tcp_connect"}, nil),
		// 11:15, in the window's first clock hour but before the window.
		dashboardRecord(now.Add(-75*time.Minute), "try-early", "connection_attempted", "client-early", "session-early", "relay-1", nil, nil),
		dashboardRecord(now.Add(-75*time.Minute), "fail-early", "connection_failed", "client-early", "session-early", "", nil, nil),
		dashboardRecord(now.Add(-75*time.Minute), "relay-early", "relay_attempt_failed", "client-early", "session-early", "relay-1", nil, nil))
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}

	check := func(path string) {
		t.Helper()
		overview, err := sink.TelemetryOverview(now, time.Hour)
		if err != nil {
			t.Fatalf("%s overview: %v", path, err)
		}
		want := overviewTotals{Clients: 10, Sessions: 10, Attempts: 1, Successes: 0, Failures: 1, ActiveClients: 9, ActiveSessions: 9}
		if overview.Totals != want {
			t.Fatalf("%s totals = %+v, want %+v", path, overview.Totals, want)
		}
		var trend trendPoint
		for _, point := range overview.Trend {
			trend.Attempts += point.Attempts
			trend.Successes += point.Successes
			trend.Failures += point.Failures
		}
		if trend.Attempts != 1 || trend.Successes != 0 || trend.Failures != 1 {
			t.Fatalf("%s trend sums to %+v, want one attempt and one failure", path, trend)
		}
		if len(overview.FailureStages) != 1 || overview.FailureStages[0] != (countSummary{Name: "tcp_connect", Count: 1}) {
			t.Fatalf("%s failure stages = %+v", path, overview.FailureStages)
		}
		if len(overview.TopRelays) != 0 {
			t.Fatalf("%s top relays = %+v, want none: no relay outcome lies in the window", path, overview.TopRelays)
		}
		relays, err := sink.TelemetryRelayStats(now, time.Hour, []string{"relay-1"})
		if err != nil {
			t.Fatalf("%s relay stats: %v", path, err)
		}
		if len(relays.Relays) != 1 || relays.Relays[0].Failures != 0 || relays.Relays[0].ActiveSessions != 9 ||
			!relays.Relays[0].LastSeenAt.Equal(now.Add(-time.Minute)) {
			t.Fatalf("%s relay stats = %+v", path, relays)
		}
	}
	check("hour index")
	hourFrom := sink.sessionHourFrom.Swap(0)
	defer sink.sessionHourFrom.Store(hourFrom)
	check("scan")

	// The longer windows keep the rollup's reading: every session's whole life.
	overview, err := sink.TelemetryOverview(now, 24*time.Hour)
	if err != nil {
		t.Fatalf("24h overview: %v", err)
	}
	if overview.Totals.Attempts != 11 || overview.Totals.Successes != 9 || overview.Totals.Failures != 2 {
		t.Fatalf("24h totals = %+v", overview.Totals)
	}
}

// TestPostgresTelemetryRecentQueriesUseHourIndex pins that the predicates of
// the 1h and 24h windows, and of the hourly prune, can be answered from the
// last_seen_hour index: with sequential scans priced out, every query that
// carries one plans an index scan on it. It also pins that Postgres streams the
// window's sessions instead of storing them for a second reader (see
// telemetrySessionsCTE); the longer windows share these query bodies.
func TestPostgresTelemetryRecentQueriesUseHourIndex(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	eventArgs, sessionArgs := telemetryWindowArgs(now, time.Hour)
	pageArgs := append(append([]any{}, eventArgs...), 25, 0)
	relayArgs := append(append([]any{}, sessionArgs...), []string{})
	since := now.Add(-5 * time.Minute)
	cutoff := now.Add(-telemetryRetention)
	for name, query := range map[string]struct {
		sql  string
		args []any
	}{
		"1h overview":     {telemetryRecentPathCTEs(telemetryRecentSessions) + telemetryOverviewBody, sessionArgs},
		"1h relay stats":  {telemetryRecentPathCTEs(telemetryRecentSessions) + telemetryRelayStatsBody, relayArgs},
		"24h overview":    {telemetryRollupPathCTEs(telemetryRecentSessions) + telemetryOverviewBody, sessionArgs},
		"24h relay stats": {telemetryRollupPathCTEs(telemetryRecentSessions) + telemetryRelayStatsBody, relayArgs},
		"sessions":        {telemetrySessionPageRollupQueryFor(telemetryRecentSessions, telemetrySessionDefaultOrder), pageArgs},
		"status":          {telemetryOperationalStatsQueryFor(true), []any{since.Add(-maxTelemetryFutureSkew), since, now, now.Add(-activeSessionTimeout)}},
		"archiving":       {telemetrySessionArchiveStatementFor(telemetrySessionsByHour), []any{cutoff, cutoff.Add(-maxTelemetryFutureSkew)}},
		"IP blanking":     {telemetrySessionBlankIPStatement, []any{cutoff}},
	} {
		plan := explainWithoutSeqScans(t, sink, query.sql, query.args...)
		if !strings.Contains(plan, telemetrySessionHourIndex) {
			t.Fatalf("%s does not plan through %s:\n%s", name, telemetrySessionHourIndex, plan)
		}
		if strings.Contains(plan, "CTE Scan on sessions") {
			t.Fatalf("%s stores the window's sessions to read them more than once:\n%s", name, plan)
		}
	}
}

// explainWithoutSeqScans is the plan Postgres makes for a statement when it may
// only read a table from end to end if it has no other way: the test tables
// are too small for it to bother with an index otherwise.
func explainWithoutSeqScans(t *testing.T, sink *PostgresTelemetrySink, sql string, args ...any) string {
	t.Helper()
	ctx := context.Background()
	tx, err := sink.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatalf("disable sequential scans: %v", err)
	}
	rows, err := tx.Query(ctx, `EXPLAIN `+sql, args...)
	if err != nil {
		t.Fatalf("explain %s: %v", sql, err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan += line + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain %s: %v", sql, err)
	}
	return plan
}

// TestTelemetrySessionPageRollupReadsWindowOnce pins that the page and its
// total come from one pass over the window: a second one doubles the disk reads
// once the table has outgrown memory.
func TestTelemetrySessionPageRollupReadsWindowOnce(t *testing.T) {
	for _, sessions := range []telemetrySessionScope{telemetryRecentSessions, telemetryRollupSessions, telemetryLongSessions} {
		query := telemetrySessionPageRollupQueryFor(sessions, telemetrySessionDefaultOrder)
		if got := strings.Count(query, sessions.where); got != 1 {
			t.Fatalf("the page query applies the window predicate %d times, want once:\n%s", got, query)
		}
	}
}

func assertSameJSON(t *testing.T, context string, want, got any) {
	t.Helper()
	wantJSON, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		t.Fatalf("marshal in-memory %s: %v", context, err)
	}
	gotJSON, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatalf("marshal postgres %s: %v", context, err)
	}
	if string(wantJSON) != string(gotJSON) {
		t.Fatalf("%s diverges between backends:\n--- in-memory ---\n%s\n--- postgres ---\n%s", context, wantJSON, gotJSON)
	}
}
