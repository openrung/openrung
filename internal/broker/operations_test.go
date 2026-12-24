package broker

import (
	"errors"
	"testing"
	"time"
)

func TestBuildOperationalTelemetryStats(t *testing.T) {
	now := time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)
	records := []TelemetryRecord{
		operationalRecord(now.Add(-4*time.Minute), "client-1", "session-1", "connection_attempted"),
		operationalRecord(now.Add(-3*time.Minute), "client-1", "session-1", "connection_attempted"),
		operationalRecord(now.Add(-2*time.Minute), "client-2", "session-2", "connection_failed"),
		operationalRecord(now.Add(-6*time.Minute), "old-client", "old-session", "connection_attempted"),
		operationalRecord(now.Add(time.Minute), "future-client", "future-session", "connection_failed"),
		operationalRecord(now.Add(-time.Minute), "client-3", "active-session", "session_heartbeat"),
		operationalRecord(now.Add(-time.Minute), "client-4", "ended-session", "session_heartbeat"),
		operationalRecord(now.Add(-30*time.Second), "client-4", "ended-session", "connection_ended"),
	}

	stats := BuildOperationalTelemetryStats(records, now, 5*time.Minute)
	if stats.ClientsSeen != 4 || stats.SessionsStarted != 1 || stats.Failures != 1 || stats.ActiveClients != 1 || stats.ActiveSessions != 1 {
		t.Fatalf("unexpected operational telemetry stats: %+v", stats)
	}
}

func operationalRecord(at time.Time, clientID, sessionID, eventName string) TelemetryRecord {
	return TelemetryRecord{ReceivedAt: at, Event: TelemetryEvent{
		SchemaVersion: 1,
		EventID:       eventName + "-" + sessionID,
		Event:         eventName,
		OccurredAt:    at,
		ClientID:      clientID,
		SessionID:     sessionID,
	}}
}

// operationalStatusRecords is a window's worth of events covering each rule
// of the status counters. Both the in-memory accumulator and the Postgres
// aggregation are checked against operationalStatusWant for it.
func operationalStatusRecords(now time.Time) []TelemetryRecord {
	at := func(received, occurred time.Duration, clientID, sessionID, eventName, eventID string) TelemetryRecord {
		record := operationalRecord(now.Add(occurred), clientID, sessionID, eventName)
		record.ReceivedAt = now.Add(received)
		record.Event.EventID = eventID
		return record
	}
	same := func(offset time.Duration, clientID, sessionID, eventName, eventID string) TelemetryRecord {
		return at(offset, offset, clientID, sessionID, eventName, eventID)
	}
	return []TelemetryRecord{
		// A client that only heartbeats is seen and active.
		same(-4*time.Minute, "heartbeat-only", "s-heartbeat", "session_heartbeat", "hb-1"),
		same(-time.Minute, "heartbeat-only", "s-heartbeat", "session_heartbeat", "hb-2"),
		// One client, two active sessions: one active client, two sessions.
		same(-time.Minute, "two-sessions", "s-two-a", "session_heartbeat", "hb-3"),
		same(-30*time.Second, "two-sessions", "s-two-b", "session_heartbeat", "hb-4"),
		// A heartbeat before the window but within the active timeout: active,
		// not seen. At the timeout: neither.
		same(-6*time.Minute, "between-heartbeats", "s-between", "session_heartbeat", "hb-10"),
		same(-activeSessionTimeout, "gone-quiet", "s-quiet", "session_heartbeat", "hb-5"),
		// A terminal event anywhere in the window ends the session, whatever
		// arrives after it.
		same(-2*time.Minute, "ended", "s-ended", "connection_ended", "end-1"),
		same(-10*time.Second, "ended", "s-ended", "session_heartbeat", "hb-6"),
		same(-20*time.Second, "stopped", "s-stopped", "session_heartbeat", "hb-7"),
		same(-5*time.Second, "stopped", "s-stopped", "tunnel_stopped", "stop-1"),
		// Starts count once per session; failures once per event.
		same(-3*time.Minute, "starter", "s-start", "connection_attempted", "try-1"),
		same(-170*time.Second, "starter", "s-start", "connection_attempted", "try-2"),
		same(-160*time.Second, "starter", "s-start", "connection_failed", "fail-1"),
		same(-155*time.Second, "starter", "s-start", "connection_failed", "fail-2"),
		same(-155*time.Second, "starter", "s-start", "connection_failed", "fail-2"),
		// A session keeps the client its earliest received event named.
		same(-50*time.Second, "first-named", "s-renamed", "session_heartbeat", "hb-8"),
		same(-40*time.Second, "later-named", "s-renamed", "session_heartbeat", "hb-9"),
		// Seen without a session event of note.
		same(-time.Second, "browsing", "s-browse", "client_seen", "seen-1"),
		// A device clock running ahead: received long ago, occurred in the window.
		at(-20*time.Minute, -time.Minute, "clock-ahead", "s-ahead", "connection_attempted", "try-3"),
		// Outside the window on either side.
		same(-5*time.Minute-time.Second, "too-old", "s-old", "connection_attempted", "try-4"),
		at(-time.Minute, time.Second, "too-new", "s-new", "connection_failed", "fail-3"),
	}
}

// operationalStatusWant counts, for operationalStatusRecords: nine clients in
// the window (later-named included, too-old and too-new not); starts from
// s-start and s-ahead; failures fail-1 and fail-2; and the active sessions
// s-heartbeat, s-two-a, s-two-b, s-between and s-renamed under four clients.
var operationalStatusWant = OperationalTelemetryStats{
	ClientsSeen:     9,
	SessionsStarted: 2,
	Failures:        2,
	ActiveClients:   4,
	ActiveSessions:  5,
}

func TestBuildOperationalTelemetryStatsRules(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if got := BuildOperationalTelemetryStats(operationalStatusRecords(now), now, 5*time.Minute); got != operationalStatusWant {
		t.Fatalf("stats = %+v, want %+v", got, operationalStatusWant)
	}
}

type operationalRecordsReader struct {
	records []TelemetryRecord
	since   time.Time
}

func (r *operationalRecordsReader) TelemetryRecords(since time.Time) []TelemetryRecord {
	r.since = since
	return r.records
}

type operationalQuerierReader struct {
	operationalRecordsReader
	stats OperationalTelemetryStats
	err   error
}

func (r *operationalQuerierReader) OperationalTelemetryStats(time.Time, time.Duration) (OperationalTelemetryStats, error) {
	return r.stats, r.err
}

func TestOperationalTelemetryPrefersTheStoreAggregate(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	// A plain reader's records are counted in the broker.
	reader := &operationalRecordsReader{records: operationalStatusRecords(now)}
	got, err := OperationalTelemetry(reader, now, 5*time.Minute)
	if err != nil || got != operationalStatusWant {
		t.Fatalf("stats from records = %+v, %v, want %+v", got, err, operationalStatusWant)
	}
	if want := now.Add(-activeSessionTimeout); !reader.since.Equal(want) {
		t.Fatalf("records read since %s, want %s", reader.since, want)
	}

	// A store that aggregates is asked for the counters, not for its records.
	querier := &operationalQuerierReader{stats: OperationalTelemetryStats{ClientsSeen: 7, ActiveSessions: 3}}
	got, err = OperationalTelemetry(querier, now, 5*time.Minute)
	if err != nil || got != querier.stats {
		t.Fatalf("stats from the store = %+v, %v, want %+v", got, err, querier.stats)
	}
	if !querier.since.IsZero() {
		t.Fatal("the records were read although the store aggregates")
	}
	querier.err = errors.New("database is away")
	if _, err := OperationalTelemetry(querier, now, 5*time.Minute); !errors.Is(err, querier.err) {
		t.Fatalf("error = %v, want the store's", err)
	}
}
