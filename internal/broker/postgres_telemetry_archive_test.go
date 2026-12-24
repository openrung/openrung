// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// parityRecordsAt is the parity fixture as it was sent when the clock stood at
// `at`, with suffix added to its sessions and clients. Its
// application_connection events are left out, because their counts are kept for
// telemetryRetention only.
func parityRecordsAt(at time.Time, suffix string) []TelemetryRecord {
	var records []TelemetryRecord
	for _, record := range parityTelemetryRecords(at) {
		if record.Event.Event == telemetryAppConnectionEvent {
			continue
		}
		record.Event.EventID += at.Format("-20060102")
		record.Event.SessionID += suffix
		record.Event.ClientID += suffix
		records = append(records, record)
	}
	return records
}

// comingBack gives the history that four sessions report at `first`, and what
// they add when they come back at `back`: session-changed reports everything
// again with other values, session-handover a bare heartbeat under another client
// ID, session-grown everything after nothing but a bare heartbeat, and
// session-late an event that the app had held since before the others, which has
// neither a heartbeat nor a duration.
func comingBack(first, back time.Time, suffix string) (history, later []TelemetryRecord) {
	changed, handover, grown, late := "session-changed"+suffix, "session-handover"+suffix, "session-grown"+suffix, "session-late"+suffix
	everything := func(at time.Time, session, client, relayID, value, country string, amount int64) (records []TelemetryRecord) {
		attributes := map[string]string{"country": country}
		for _, name := range []string{"operating_system", "device_manufacturer", "device_model", "app_version", "city", "failure_stage", "failure_reason", "failure_detail"} {
			attributes[name] = name + " " + value
		}
		for i, event := range []string{"connection_attempted", "connection_succeeded", telemetryHeartbeatEvent, "connection_ended", "connection_failed"} {
			record := dashboardRecord(at, session+event+value, event, client, session, relayID, attributes,
				map[string]int64{"session_duration_ms": amount + int64(i), "bytes_sent": 2 * amount, "bytes_received": 3 * amount})
			record.RelayNodeClass = "class of " + relayID
			records = append(records, record)
		}
		return records
	}
	bare := func(at time.Time, session, client, event string) []TelemetryRecord {
		return []TelemetryRecord{dashboardRecord(at, session+event, event, client, session, "", nil, nil)}
	}
	history = slices.Concat(
		everything(first, changed, "client-changed", "relay-1", "one", "DE", 5000),
		everything(first, handover, "client-first", "relay-1", "one", "DE", 5000),
		bare(first, grown, "client-grown", telemetryHeartbeatEvent),
		everything(first, late, "client-late", "relay-1", "one", "DE", 5000))
	held := bare(back, late, "client-late", "client_seen")
	held[0].Event.OccurredAt = first.Add(-24 * time.Hour)
	later = slices.Concat(
		everything(back, changed, "client-changed", "relay-2", "two", "FR", 3000),
		bare(back, handover, "client-second", telemetryHeartbeatEvent),
		everything(back, grown, "client-grown", "relay-2", "two", "FR", 3000),
		held)
	return history, later
}

// withoutIPFields is what is left of records once their sessions are too old
// for IP-level fields.
func withoutIPFields(records []TelemetryRecord) []TelemetryRecord {
	var kept []TelemetryRecord
	for _, record := range records {
		record.SourceIP = ""
		attributes := make(map[string]string)
		for name, value := range record.Event.Attributes {
			if !slices.Contains([]string{"client_ip", "city", "isp", "organization", "asn"}, name) {
				attributes[name] = value
			}
		}
		record.Event.Attributes = attributes
		kept = append(kept, record)
	}
	return kept
}

func writeAndFlushTelemetry(t *testing.T, sink *PostgresTelemetrySink, records []TelemetryRecord) {
	t.Helper()
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	if err := sink.flush(); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}
}

// flushAsEarlierVersion stores records the way a broker from before the archive
// does, which does not look for their sessions there.
func flushAsEarlierVersion(t *testing.T, sink *PostgresTelemetrySink, records []TelemetryRecord, now time.Time) {
	t.Helper()
	ctx := context.Background()
	var counted []TelemetryRecord
	var args []any
	stored := 0
	for _, record := range records {
		if record.Event.Event == telemetryAppConnectionEvent {
			counted = append(counted, record) // never part of a session
			continue
		}
		if err := sink.ensurePartition(ctx, record.ReceivedAt); err != nil {
			t.Fatalf("ensure partition: %v", err)
		}
		args = append(args, telemetryInsertArgs(record, now)...)
		stored++
	}
	if _, err := sink.pool.Exec(ctx, telemetryRollupInsertStatement(stored), args...); err != nil {
		t.Fatalf("store telemetry as an earlier version: %v", err)
	}
	writeAndFlushTelemetry(t, sink, counted)
}

func pruneTelemetry(t *testing.T, sink *PostgresTelemetrySink, now time.Time) {
	t.Helper()
	if _, err := sink.PruneTelemetry(now); err != nil {
		t.Fatalf("prune telemetry: %v", err)
	}
}

func telemetrySessionIDs(t *testing.T, sink *PostgresTelemetrySink, table string) []string {
	t.Helper()
	var ids []string
	if err := sink.pool.QueryRow(context.Background(),
		`SELECT COALESCE(array_agg(session_id ORDER BY session_id), '{}') FROM `+table).Scan(&ids); err != nil {
		t.Fatalf("list the sessions of %s: %v", table, err)
	}
	return ids
}

func archivedSessionIDs(t *testing.T, sink *PostgresTelemetrySink) []string {
	t.Helper()
	return telemetrySessionIDs(t, sink, "telemetry_sessions_archive")
}

// sessionsInBothTables counts the sessions that an earlier version has started
// again.
func sessionsInBothTables(t *testing.T, sink *PostgresTelemetrySink) int {
	t.Helper()
	var count int
	if err := sink.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM telemetry_sessions JOIN telemetry_sessions_archive USING (session_id)`).Scan(&count); err != nil {
		t.Fatalf("count the sessions in both tables: %v", err)
	}
	return count
}

// TestPostgresTelemetryArchiveMatchesReference holds the 14d and 31d windows to
// the in-memory reading of the same events while sessions move between the two
// tables: with every session in the archive, after some of them have come back
// with new events, and after those have aged once more. A session that comes
// back must go on from what it had reported before, also when its events reach
// an earlier version first, which starts it again: the next prune here puts the
// two rows together.
func TestPostgresTelemetryArchiveMatchesReference(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	comeBackElsewhere := func(t *testing.T, sink *PostgresTelemetrySink, records []TelemetryRecord) {
		t.Helper()
		flushAsEarlierVersion(t, sink, records, now)
		if sessionsInBothTables(t, sink) == 0 {
			t.Fatal("no session is in both tables")
		}
		// The long windows count such a session twice until the prune, but a
		// page must not list more rows than it was asked for.
		for _, limit := range []int{1, 5, 100} {
			page, total, err := sink.TelemetrySessions(now, 14*24*time.Hour, 0, limit, sessionSort{})
			if err != nil || len(page) != min(limit, total) {
				t.Fatalf("a page of up to %d sessions lists %d out of %d, %v", limit, len(page), total, err)
			}
		}
	}
	for name, comeBack := range map[string]func(*testing.T, *PostgresTelemetrySink, []TelemetryRecord){
		"sessions come back to this version": writeAndFlushTelemetry,
		"sessions come back to an earlier version": func(t *testing.T, sink *PostgresTelemetrySink, records []TelemetryRecord) {
			t.Helper()
			comeBackElsewhere(t, sink, records)
			// Versions before last_seen_hour do not fill it.
			if _, err := sink.pool.Exec(context.Background(), `UPDATE telemetry_sessions SET last_seen_hour = NULL WHERE session_id LIKE '%a%'`); err != nil {
				t.Fatalf("clear the hour column: %v", err)
			}
			pruneTelemetry(t, sink, now)
		},
		"sessions came back to an earlier version during a rollback": func(t *testing.T, sink *PostgresTelemetrySink, records []TelemetryRecord) {
			t.Helper()
			comeBackElsewhere(t, sink, records)
			sink.sessionsArchivedAt = time.Time{} // the next pass is the first of a process
			pruneTelemetry(t, sink, now)
		},
	} {
		t.Run(name, func(t *testing.T) { testTelemetryArchiveMatchesReference(t, now, comeBack) })
	}
}

func testTelemetryArchiveMatchesReference(t *testing.T, now time.Time, comeBack func(*testing.T, *PostgresTelemetrySink, []TelemetryRecord)) {
	const day = 24 * time.Hour
	sink := newTestPostgresTelemetrySink(t, now)
	// assertWindow compares everything the dashboard shows for a window that
	// holds all or none of each session's events.
	assertWindow := func(at time.Time, window time.Duration, records []TelemetryRecord) {
		t.Helper()
		assertRollupWindowMatchesReference(t, sink, records, at, window)
		reference := newTelemetryReaderQuerier(rollupReferenceStore(t, records, at))
		for key := range sessionSortKeys {
			order := sessionSort{Key: key, Desc: true}
			want, wantTotal, err := reference.TelemetrySessions(at, window, 2, 9, order)
			if err != nil {
				t.Fatalf("reference sessions by %s: %v", key, err)
			}
			got, gotTotal, err := sink.TelemetrySessions(at, window, 2, 9, order)
			if err != nil {
				t.Fatalf("sessions by %s: %v", key, err)
			}
			if wantTotal != gotTotal {
				t.Fatalf("%s sessions by %s: reference counts %d, postgres %d", window, key, wantTotal, gotTotal)
			}
			assertSameJSON(t, fmt.Sprintf("%s sessions by %s", window, key), want, got)
		}
	}
	// assertSessions compares the sessions of a window that opened during the
	// life of some, which are listed with all they ever reported.
	assertSessions := func(at time.Time, window time.Duration, records []TelemetryRecord) {
		t.Helper()
		reference := newTelemetryReaderQuerier(recentWindowReferenceStore(t, records, at, window))
		want, wantTotal, err := reference.TelemetrySessions(at, telemetryRollupRetention, 0, 100, sessionSort{})
		if err != nil {
			t.Fatalf("reference sessions (%s): %v", window, err)
		}
		got, gotTotal, err := sink.TelemetrySessions(at, window, 0, 100, sessionSort{})
		if err != nil {
			t.Fatalf("sessions (%s): %v", window, err)
		}
		if wantTotal != gotTotal {
			t.Fatalf("%s sessions: reference counts %d, postgres %d", window, wantTotal, gotTotal)
		}
		assertSameJSON(t, fmt.Sprintf("%s sessions", window), want, got)
	}

	// The same fixture twice, 20 and 10 days ago, as different sessions.
	silent := parityRecordsAt(now.Add(-20*day), "-silent")
	history, back := comingBack(now.Add(-10*day), now.Add(-time.Minute), "")
	returning := append(parityRecordsAt(now.Add(-10*day), ""), history...)
	aged := slices.Concat(silent, returning)
	writeAndFlushTelemetry(t, sink, aged)
	stored := telemetrySessionIDs(t, sink, "telemetry_sessions")
	// Not long before the prune, some broker received the first of the events
	// below (200 minutes ago), and is yet to store it.
	pruneTelemetry(t, sink, now.Add(-150*time.Minute))
	if archived, left := archivedSessionIDs(t, sink), countRollupSessions(t, sink); !slices.Equal(archived, stored) || left != 0 {
		t.Fatalf("after the prune the archive holds %v and telemetry_sessions %d rows, want all of %v moved", archived, left, stored)
	}
	records := withoutIPFields(aged)
	assertWindow(now, 14*day, records)
	assertWindow(now, telemetryRollupRetention, records)

	// The fixture again, now, for the sessions of 10 days ago.
	recent := append(parityTelemetryRecords(now), back...)
	comeBack(t, sink, recent)
	for _, id := range archivedSessionIDs(t, sink) {
		if !strings.HasSuffix(id, "-silent") {
			t.Fatalf("%s has a new event but is still in the archive", id)
		}
	}
	records = slices.Concat(withoutIPFields(aged), recent)
	assertWindow(now, 14*day, records)
	assertWindow(now, telemetryRollupRetention, records)
	assertSessions(now, day, records)
	assertSessions(now, telemetryRetention, records)

	// Eight days on those have aged too, and four more days on the sessions of
	// 20 days ago leave the archive.
	later := now.Add(8 * day)
	pruneTelemetry(t, sink, later)
	if left := countRollupSessions(t, sink); left != 0 {
		t.Fatalf("%d sessions left in telemetry_sessions eight days on", left)
	}
	records = withoutIPFields(slices.Concat(aged, parityRecordsAt(now, ""), back))
	assertWindow(later, telemetryRollupRetention, records)
	assertSessions(later, 14*day, records)
	pruneTelemetry(t, sink, now.Add(12*day))
	if archived := archivedSessionIDs(t, sink); len(archived) == 0 || slices.ContainsFunc(archived, func(id string) bool { return strings.HasSuffix(id, "-silent") }) {
		t.Fatalf("32 days after their last events the archive holds %v, want only the sessions that came back", archived)
	}
}

// TestPostgresTelemetryArchiveFindsAgedSessions pins which sessions a prune
// moves, however it looks for them, and which it deletes whether it can move any
// or not. The first pass of a process walks the table block by block; the ones
// after it go through last_seen_hour. Neither may rely on that column: earlier
// versions left it empty, or behind on a session they updated.
func TestPostgresTelemetryArchiveFindsAgedSessions(t *testing.T) {
	blocks := telemetrySessionWalkBlocks
	telemetrySessionWalkBlocks = 1
	t.Cleanup(func() { telemetrySessionWalkBlocks = blocks })
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()

	// Interleaved, so that aged and recent sessions share blocks.
	ages := map[string]time.Duration{
		"expired": telemetryRollupRetention + time.Minute,
		"aged":    telemetryRetention + time.Minute,
		"ageing":  telemetryRetention - time.Hour, // aged two hours from now
		"recent":  time.Hour,
	}
	const each = 60
	var records []TelemetryRecord
	want := make(map[string][]string)
	for i := range each {
		for _, kind := range []string{"expired", "aged", "ageing", "recent"} {
			id := fmt.Sprintf("%s-%02d", kind, i)
			want[kind] = append(want[kind], id)
			records = append(records, dashboardRecord(now.Add(-ages[kind]), id, "connection_succeeded", "client-"+id, id, "relay-1", nil, nil))
		}
	}
	// Received six days ago about eight days ago: outside the 7d window, but
	// its IP-level fields are not that old.
	late := dashboardRecord(now.Add(-6*24*time.Hour), "late", "connection_succeeded", "client-late", "recent-late", "relay-1", nil, nil)
	late.Event.OccurredAt = now.Add(-8 * 24 * time.Hour)
	want["recent"] = append(want["recent"], "recent-late")
	writeAndFlushTelemetry(t, sink, append(records, late))
	if _, err := sink.pool.Exec(ctx, `UPDATE telemetry_sessions SET last_seen_hour = CASE WHEN session_id LIKE '%1' THEN last_seen_hour - interval '7 days' END
		WHERE session_id LIKE '%1' OR session_id LIKE '%2'`); err != nil {
		t.Fatalf("age the hour column: %v", err)
	}
	var tableBlocks int64
	if err := sink.pool.QueryRow(ctx, `SELECT pg_relation_size('telemetry_sessions') / current_setting('block_size')::bigint`).Scan(&tableBlocks); err != nil {
		t.Fatalf("measure telemetry_sessions: %v", err)
	}
	if tableBlocks < 3 {
		t.Fatalf("telemetry_sessions has %d blocks, too few to walk it in several steps", tableBlocks)
	}
	check := func(when string, archived, kept []string) {
		t.Helper()
		if got := archivedSessionIDs(t, sink); !slices.Equal(got, archived) {
			t.Fatalf("%s the archive holds %v, want %v", when, got, archived)
		}
		if got := telemetrySessionIDs(t, sink, "telemetry_sessions"); !slices.Equal(got, kept) {
			t.Fatalf("%s telemetry_sessions holds %v, want %v", when, got, kept)
		}
	}

	// While the rollup backfill may still add events to any session, none moves.
	sink.rollupReady.Store(false)
	pruneTelemetry(t, sink, now)
	check("during the backfill", []string{}, slices.Concat(want["aged"], want["ageing"], want["recent"]))
	sink.rollupReady.Store(true)

	pruneTelemetry(t, sink, now)
	check("after the walk", want["aged"], slices.Concat(want["ageing"], want["recent"]))
	if !sink.sessionsArchivedAt.Equal(now) {
		t.Fatal("the first pass did not finish its walk")
	}
	pruneTelemetry(t, sink, now.Add(2*time.Hour))
	check("after a later pass", slices.Concat(want["aged"], want["ageing"]), want["recent"])
}

// TestPostgresTelemetryArchiveMendsAMissedSession covers a session in both tables
// that a later pass had no reason to look for, because the row in
// telemetry_sessions is older than the pass before: it cannot be archived twice,
// so the pass fails, and the next one walks the table and finds it.
func TestPostgresTelemetryArchiveMendsAMissedSession(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	event := func(daysAgo int, relayID string) TelemetryRecord {
		return dashboardRecord(now.Add(-time.Duration(daysAgo)*24*time.Hour), fmt.Sprintf("d%d", daysAgo), "connection_succeeded", "client-a", "session-a", relayID, nil, nil)
	}
	first, last := event(20, "relay-old"), event(9, "relay-new")
	writeAndFlushTelemetry(t, sink, []TelemetryRecord{first})
	pruneTelemetry(t, sink, now)
	flushAsEarlierVersion(t, sink, []TelemetryRecord{last}, now)
	if _, err := sink.PruneTelemetry(now); err == nil {
		t.Fatal("the prune archived a session that is in the archive")
	}
	pruneTelemetry(t, sink, now)
	sessions, total, err := sink.TelemetrySessions(now, telemetryRollupRetention, 0, 10, sessionSort{})
	if err != nil || total != 1 || len(sessions) != 1 || sessions[0].RelayID != "relay-new" ||
		!sessions[0].StartedAt.Equal(first.Event.OccurredAt) || !sessions[0].LastSeenAt.Equal(last.ReceivedAt) {
		t.Fatalf("31d sessions = %+v (total %d), %v, want session-a once, from its first event to its last", sessions, total, err)
	}
}

// TestPostgresTelemetryArchiveWalksAgainAfterAFailure covers a later pass that
// fails: what it left may be too much for one statement by the next one, which
// therefore walks the table in steps. Sessions past the rollup's retention do not
// wait for that.
func TestPostgresTelemetryArchiveWalksAgainAfterAFailure(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	rename := func(from, to string) {
		t.Helper()
		if _, err := sink.pool.Exec(context.Background(), `ALTER TABLE IF EXISTS `+from+` RENAME TO `+to); err != nil {
			t.Fatalf("rename %s: %v", from, err)
		}
	}
	pruneTelemetry(t, sink, now)
	writeAndFlushTelemetry(t, sink, []TelemetryRecord{
		dashboardRecord(now.Add(-10*24*time.Hour), "aged", "connection_succeeded", "client-a", "session-a", "relay-1", nil, nil),
		dashboardRecord(now.Add(-40*24*time.Hour), "expired", "connection_succeeded", "client-b", "session-b", "relay-1", nil, nil),
	})
	defer rename("archive_away", "telemetry_sessions_archive")
	rename("telemetry_sessions_archive", "archive_away")
	if _, err := sink.PruneTelemetry(now); err == nil {
		t.Fatal("the prune succeeded without an archive")
	}
	if kept := telemetrySessionIDs(t, sink, "telemetry_sessions"); !slices.Equal(kept, []string{"session-a"}) {
		t.Fatalf("telemetry_sessions holds %v after the failure, want session-a", kept)
	}
	if !sink.sessionsArchivedAt.IsZero() {
		t.Fatal("the pass after a failed one will not walk the table")
	}
	rename("archive_away", "telemetry_sessions_archive")
	pruneTelemetry(t, sink, now)
	if archived := archivedSessionIDs(t, sink); !slices.Equal(archived, []string{"session-a"}) || !sink.sessionsArchivedAt.Equal(now) {
		t.Fatalf("after the walk the archive holds %v (pass finished=%t), want session-a", archived, sink.sessionsArchivedAt.Equal(now))
	}
}

// TestPostgresTelemetryArchiveKeepsOtherBrokersOut has one broker flush an event
// for a session that another is moving to the archive. The session must come
// back with all it had reported, and not be in both tables.
func TestPostgresTelemetryArchiveKeepsOtherBrokersOut(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	mover := newTestPostgresTelemetrySink(t, now)
	flusher := newTestPostgresTelemetrySinkWithoutCleanup(t, now)
	t.Cleanup(func() { flusher.Close() })
	ctx := context.Background()
	aged := dashboardRecord(now.Add(-10*24*time.Hour), "aged", "connection_succeeded", "client-a", "session-a", "relay-1", nil, nil)
	writeAndFlushTelemetry(t, mover, []TelemetryRecord{aged})
	// waitForBlocked waits until as many statements wait for a lock.
	waitForBlocked := func(want int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for blocked := 0; blocked != want; time.Sleep(10 * time.Millisecond) {
			if err := mover.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&blocked); err != nil {
				t.Fatalf("count the blocked statements: %v", err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d statements wait for a lock, want %d", blocked, want)
			}
		}
	}

	// An uncommitted row of the same ID holds the move up half way, with the
	// session deleted from telemetry_sessions and not yet in the archive.
	hold, err := mover.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer hold.Rollback(ctx)
	columns := strings.Join(telemetrySessionArchiveColumns, ", ")
	if _, err := hold.Exec(ctx, `INSERT INTO telemetry_sessions_archive (`+columns+`) SELECT `+columns+` FROM telemetry_sessions`); err != nil {
		t.Fatalf("hold the move up: %v", err)
	}
	moved, flushed := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := mover.PruneTelemetry(now)
		moved <- err
	}()
	waitForBlocked(1)
	if err := flusher.WriteTelemetry(ctx, []TelemetryRecord{
		dashboardRecord(now, "back", telemetryHeartbeatEvent, "client-a", "session-a", "", nil, nil),
	}); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	go func() { flushed <- flusher.flush() }()
	waitForBlocked(2)
	if err := hold.Rollback(ctx); err != nil {
		t.Fatalf("let the move go on: %v", err)
	}
	if err := errors.Join(<-moved, <-flushed); err != nil {
		t.Fatalf("move and flush: %v", err)
	}
	sessions, total, err := mover.TelemetrySessions(now, telemetryRollupRetention, 0, 10, sessionSort{})
	if err != nil || total != 1 || len(sessions) != 1 || !sessions[0].StartedAt.Equal(aged.Event.OccurredAt) || !sessions[0].LastSeenAt.Equal(now) {
		t.Fatalf("31d sessions = %+v (total %d), %v, want session-a once, from its first event to its last", sessions, total, err)
	}
}

// TestPostgresTelemetryArchiveLookupsUseKeys pins the plans that must not read
// a table from end to end: a step of the walk reads its own blocks, and sessions
// are looked up by ID to return or to reunite them, and for a page of the long
// windows.
func TestPostgresTelemetryArchiveLookupsUseKeys(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	cutoff := now.Add(-telemetryRetention)
	from, to := pgtype.TID{Valid: true}, pgtype.TID{BlockNumber: 1, Valid: true}
	eventArgs, _ := telemetryWindowArgs(now, telemetryRollupRetention)
	const (
		blocks     = "Tid Range Scan on telemetry_sessions"
		key        = "telemetry_sessions_pkey"
		archiveKey = "telemetry_sessions_archive_pkey"
	)
	for name, query := range map[string]struct {
		sql  string
		args []any
		want []string
	}{
		"archiving in a step of the walk": {telemetrySessionArchiveStatementFor(telemetrySessionsByBlock(3)),
			[]any{cutoff, cutoff.Add(-maxTelemetryFutureSkew), from, to}, []string{blocks}},
		"reuniting in a step of the walk": {telemetrySessionReuniteStatementFor(telemetrySessionsByBlock(1)),
			[]any{from, to}, []string{blocks, archiveKey}},
		"reuniting in a later pass": {telemetrySessionReuniteStatementFor(telemetrySessionsStartedSince),
			[]any{now.Add(-time.Hour)}, []string{telemetrySessionHourIndex, archiveKey}},
		"the return of a session": {telemetrySessionReturnStatement,
			[]any{[]string{"session-a"}}, []string{key, archiveKey}},
		"a 31d session page": {telemetrySessionPageRollupQueryFor(telemetryLongSessions, telemetrySessionDefaultOrder),
			append(append([]any{}, eventArgs...), 25, 0), []string{key, archiveKey}},
	} {
		plan := explainWithoutSeqScans(t, sink, query.sql, query.args...)
		for _, want := range query.want {
			if !strings.Contains(plan, want) {
				t.Fatalf("%s does not go through %s:\n%s", name, want, plan)
			}
		}
	}
}

// TestPostgresTelemetryArchiveLookupsFollowItsGrowth pins that a lookup repeated
// on one connection while the archive was empty goes through the archive's key
// once it has filled, as it does during the first pass after an upgrade.
func TestPostgresTelemetryArchiveLookupsFollowItsGrowth(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()
	conn, err := sink.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire a connection: %v", err)
	}
	defer conn.Release()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", strings.SplitN(sql, "\n", 2)[0], err)
		}
	}
	exec(`PREPARE lookup (text[]) AS ` + telemetrySessionReturnStatement)
	for range 10 { // Postgres considers a plan to keep from the sixth on
		exec(`EXECUTE lookup ('{session-a}')`)
	}
	exec(`INSERT INTO telemetry_sessions_archive
		SELECT 'archived-' || i, 'client', '{client}', at, at, at, 'relay-1', 'foundation', '', '', '', '', '', '', '', '',
			at, 1, 1, 1, 1, true, true, false, false
		FROM generate_series(1, 10000) AS i, (SELECT $1::timestamptz AS at) AS silent`, now.Add(-8*24*time.Hour))
	rows, err := conn.Query(ctx, `EXPLAIN EXECUTE lookup ('{session-a}')`)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "telemetry_sessions_archive_pkey") {
		t.Fatalf("the lookup reads the whole archive:\n%s", strings.Join(plan, "\n"))
	}
}

// TestPostgresTelemetryUploadsDoNotWaitForALockedTable pins that an upload is
// accepted while something, like the compaction after an upgrade, has
// telemetry_sessions locked, and that everything uploaded meanwhile is stored
// once it is free, without waiting for the flush loop's next tick (an hour away
// here).
func TestPostgresTelemetryUploadsDoNotWaitForALockedTable(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()
	lock, err := sink.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer lock.Rollback(ctx)
	if _, err := lock.Exec(ctx, `LOCK TABLE telemetry_sessions IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatalf("lock telemetry_sessions: %v", err)
	}

	const uploads = 3
	accepted := make(chan error, uploads)
	go func() {
		for upload := range uploads {
			var records []TelemetryRecord
			for i := range postgresTelemetryFlushThreshold {
				id := fmt.Sprintf("u%d-%d", upload, i)
				records = append(records, dashboardRecord(now, id, "connection_succeeded", "client-"+id, id, "relay-1", nil, nil))
			}
			accepted <- sink.WriteTelemetry(ctx, records)
		}
	}()
	for range uploads {
		select {
		case err := <-accepted:
			if err != nil {
				t.Fatalf("upload while the table is locked: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("an upload waits for the locked table")
		}
	}

	if err := lock.Rollback(ctx); err != nil {
		t.Fatalf("release the lock: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := countRollupSessions(t, sink)
		if got == uploads*postgresTelemetryFlushThreshold {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d sessions stored after the lock, want %d", got, uploads*postgresTelemetryFlushThreshold)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestPostgresTelemetryArchiveRollback runs the documented way back to a version
// without the archive: it must leave telemetry_sessions as that version would
// have it by now, had it never been away. Some sessions come back before the
// archive is copied, while they are still in it, and others after.
func TestPostgresTelemetryArchiveRollback(t *testing.T) {
	rollback, err := os.ReadFile("../../deploy/broker/session-archive-rollback.sql")
	if err != nil {
		t.Fatalf("read the rollback: %v", err)
	}
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()
	// Later tests, and this one's clean-up, need the archive back.
	defer func() {
		if _, err := sink.pool.Exec(ctx, postgresTelemetrySchema); err != nil {
			t.Fatalf("apply telemetry schema: %v", err)
		}
	}()
	exec := func(statements string, args ...any) {
		t.Helper()
		if _, err := sink.pool.Exec(ctx, statements, args...); err != nil {
			t.Fatalf("%v:\n%s", err, statements)
		}
	}
	stored := func() (sessions []map[string]any) {
		t.Helper()
		columns := strings.Replace(telemetrySessionColumns, "client_ids", "ARRAY(SELECT unnest(client_ids) ORDER BY 1) AS client_ids", 1)
		if err := sink.pool.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(s) ORDER BY session_id)
			FROM (SELECT `+columns+`, last_seen_hour FROM telemetry_sessions) AS s`).Scan(&sessions); err != nil {
			t.Fatalf("read telemetry_sessions: %v", err)
		}
		return sessions
	}

	then, later := now.Add(-10*24*time.Hour), now.Add(4*time.Hour)
	historyBefore, before := comingBack(then, now, "-before")
	historyAfter, after := comingBack(then, later, "-after")
	aged := slices.Concat(parityRecordsAt(then, "-silent"), historyBefore, historyAfter)
	// Received before session-handover-before came back, and stored after it.
	after = append(after, dashboardRecord(now.Add(-time.Hour), "held", telemetryHeartbeatEvent, "client-third", "session-handover-before", "", nil, nil))

	writeAndFlushTelemetry(t, sink, aged)
	exec(telemetrySessionBlankIPStatement, now.Add(-telemetryRetention))
	flushAsEarlierVersion(t, sink, before, now)
	flushAsEarlierVersion(t, sink, after, later)
	want := stored()
	cleanupPostgresTelemetry(t, sink)

	writeAndFlushTelemetry(t, sink, aged)
	pruneTelemetry(t, sink, now)
	flushAsEarlierVersion(t, sink, before, now)
	if sessionsInBothTables(t, sink) == 0 {
		t.Fatal("no session is in both tables")
	}
	exec(string(rollback))
	flushAsEarlierVersion(t, sink, after, later)
	assertSameJSON(t, "telemetry_sessions after a rollback", want, stored())
	var archive *string
	if err := sink.pool.QueryRow(ctx, `SELECT to_regclass('telemetry_sessions_archive')::text`).Scan(&archive); err != nil || archive != nil {
		t.Fatalf("the rollback left the archive behind (%v)", err)
	}
}
