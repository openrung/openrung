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

// TestPostgresTelemetryArchiveMatchesReference holds the 14d and 31d windows to
// the in-memory reading of the same events while sessions move between the two
// tables: with every session in the archive, after some of them have come back
// with new events, and after those have aged once more. A session that comes
// back must go on from what it had reported before.
func TestPostgresTelemetryArchiveMatchesReference(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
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

	// Two sessions will come back with next to nothing, and must keep all they
	// had reported: session-handover with a heartbeat under another client ID,
	// staying its first client's, and session-finished with an event that has
	// neither a heartbeat nor a duration.
	earlier := []TelemetryRecord{
		dashboardRecord(now.Add(-10*day), "finished-heartbeat", telemetryHeartbeatEvent, "client-finished", "session-finished", "", nil,
			map[string]int64{"session_duration_ms": 1000}),
		dashboardRecord(now.Add(-10*day), "finished-ended", "connection_ended", "client-finished", "session-finished", "", nil,
			map[string]int64{"session_duration_ms": 2000}),
	}
	for _, event := range []string{"connection_attempted", "connection_succeeded", telemetryHeartbeatEvent, "connection_failed"} {
		record := dashboardRecord(now.Add(-10*day), "handover-"+event, event, "client-first", "session-handover", "relay-1",
			map[string]string{"operating_system": "Windows 11", "device_manufacturer": "Example", "device_model": "One", "app_version": "1.0.0",
				"country": "DE", "city": "Berlin", "failure_stage": "tcp_connect", "failure_reason": "refused", "failure_detail": "ECONNREFUSED"},
			map[string]int64{"session_duration_ms": 1000, "bytes_sent": 100, "bytes_received": 200})
		record.RelayNodeClass = "foundation"
		earlier = append(earlier, record)
	}
	back := []TelemetryRecord{
		dashboardRecord(now.Add(-time.Minute), "handover-back", telemetryHeartbeatEvent, "client-second", "session-handover", "", nil, nil),
		dashboardRecord(now.Add(-time.Minute), "finished-back", "client_seen", "client-finished", "session-finished", "", nil, nil),
	}
	// The same fixture twice, 20 and 10 days ago, as different sessions.
	silent := parityRecordsAt(now.Add(-20*day), "-silent")
	returning := append(parityRecordsAt(now.Add(-10*day), ""), earlier...)
	aged := slices.Concat(silent, returning)
	writeAndFlushTelemetry(t, sink, aged)
	stored := telemetrySessionIDs(t, sink, "telemetry_sessions")
	pruneTelemetry(t, sink, now)
	if archived, left := archivedSessionIDs(t, sink), countRollupSessions(t, sink); !slices.Equal(archived, stored) || left != 0 {
		t.Fatalf("after the prune the archive holds %v and telemetry_sessions %d rows, want all of %v moved", archived, left, stored)
	}
	records := withoutIPFields(aged)
	assertWindow(now, 14*day, records)
	assertWindow(now, telemetryRollupRetention, records)

	// The fixture again, now, for the sessions of 10 days ago.
	recent := append(parityTelemetryRecords(now), back...)
	writeAndFlushTelemetry(t, sink, recent)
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
// moves, however it looks for them. The first pass of a process walks the table
// block by block; the ones after it go through last_seen_hour. Neither may rely
// on that column: earlier versions left it empty, or behind on a session they
// updated.
func TestPostgresTelemetryArchiveFindsAgedSessions(t *testing.T) {
	blocks := telemetrySessionWalkBlocks
	telemetrySessionWalkBlocks = 1
	t.Cleanup(func() { telemetrySessionWalkBlocks = blocks })
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()

	// Interleaved, so that aged and recent sessions share blocks.
	ages := map[string]time.Duration{
		"aged":   telemetryRetention + time.Minute,
		"ageing": telemetryRetention - time.Hour, // aged two hours from now
		"recent": time.Hour,
	}
	const each = 60
	var records []TelemetryRecord
	want := make(map[string][]string)
	for i := range each {
		for _, kind := range []string{"aged", "ageing", "recent"} {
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
	if _, err := sink.pool.Exec(ctx, `UPDATE telemetry_sessions SET last_seen_hour = CASE WHEN session_id LIKE '%1' THEN '2026-06-01T00:00:00Z'::timestamptz END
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

	// While the rollup backfill may still add events to any session, all stay.
	sink.rollupReady.Store(false)
	pruneTelemetry(t, sink, now)
	check("during the backfill", []string{}, slices.Concat(want["aged"], want["ageing"], want["recent"]))
	sink.rollupReady.Store(true)

	pruneTelemetry(t, sink, now)
	check("after the walk", want["aged"], slices.Concat(want["ageing"], want["recent"]))
	if !sink.sessionsWalked {
		t.Fatal("the first pass did not finish its walk")
	}
	pruneTelemetry(t, sink, now.Add(2*time.Hour))
	check("after a later pass", slices.Concat(want["aged"], want["ageing"]), want["recent"])
}

// TestPostgresTelemetryArchiveKeepsTheLaterRow covers a session that a broker
// from before the archive started afresh while it was archived, during a
// rollback: once the new row ages too, it replaces the old one.
func TestPostgresTelemetryArchiveKeepsTheLaterRow(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	event := func(daysAgo int, relayID string) TelemetryRecord {
		return dashboardRecord(now.Add(-time.Duration(daysAgo)*24*time.Hour), fmt.Sprintf("d%d", daysAgo), "connection_succeeded", "client-a", "session-a", relayID, nil, nil)
	}
	writeAndFlushTelemetry(t, sink, []TelemetryRecord{event(20, "relay-old")})
	pruneTelemetry(t, sink, now)
	fresh := event(9, "relay-new")
	if err := sink.ensurePartition(context.Background(), fresh.ReceivedAt); err != nil {
		t.Fatalf("ensure partition: %v", err)
	}
	if _, err := sink.pool.Exec(context.Background(), telemetryRollupInsertStatement(1), telemetryInsertArgs(fresh, now)...); err != nil {
		t.Fatalf("start the session afresh: %v", err)
	}
	pruneTelemetry(t, sink, now)
	sessions, total, err := sink.TelemetrySessions(now, telemetryRollupRetention, 0, 10, sessionSort{})
	if err != nil || total != 1 || len(sessions) != 1 || sessions[0].RelayID != "relay-new" || !sessions[0].LastSeenAt.Equal(fresh.ReceivedAt) {
		t.Fatalf("31d sessions = %+v (total %d), %v, want session-a once, as last reported", sessions, total, err)
	}
}

// TestPostgresTelemetryArchiveWalksAgainAfterAFailure covers a later pass that
// fails: what it left may be too much for one statement by the next one, which
// therefore walks the table in steps.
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
	})
	defer rename("archive_away", "telemetry_sessions_archive")
	rename("telemetry_sessions_archive", "archive_away")
	if _, err := sink.PruneTelemetry(now); err == nil {
		t.Fatal("the prune succeeded without an archive")
	}
	if sink.sessionsWalked {
		t.Fatal("the pass after a failed one will not walk the table")
	}
	rename("archive_away", "telemetry_sessions_archive")
	pruneTelemetry(t, sink, now)
	if archived := archivedSessionIDs(t, sink); !slices.Equal(archived, []string{"session-a"}) || !sink.sessionsWalked {
		t.Fatalf("after the walk the archive holds %v (walked=%t), want session-a", archived, sink.sessionsWalked)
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
// a table from end to end: a step of the walk reads its own blocks, and the
// return of a session and a page of the long windows look sessions up by ID.
func TestPostgresTelemetryArchiveLookupsUseKeys(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	cutoff := now.Add(-telemetryRetention)
	step := explainWithoutSeqScans(t, sink, telemetrySessionArchiveStatementFor(telemetrySessionsByBlock),
		cutoff, cutoff.Add(-maxTelemetryFutureSkew), pgtype.TID{Valid: true}, pgtype.TID{BlockNumber: 1, Valid: true})
	if !strings.Contains(step, "Tid Range Scan on telemetry_sessions") {
		t.Fatalf("a step of the walk reads more than its blocks:\n%s", step)
	}
	eventArgs, _ := telemetryWindowArgs(now, telemetryRollupRetention)
	for name, plan := range map[string]string{
		"the return of a session": explainWithoutSeqScans(t, sink, telemetrySessionReturnStatement, []string{"session-a"}),
		"a 31d session page": explainWithoutSeqScans(t, sink, telemetrySessionPageRollupQueryFor(telemetryLongSessions, telemetrySessionDefaultOrder),
			append(append([]any{}, eventArgs...), 25, 0)...),
	} {
		for _, key := range []string{"telemetry_sessions_pkey", "telemetry_sessions_archive_pkey"} {
			if !strings.Contains(plan, key) {
				t.Fatalf("%s does not go through %s:\n%s", name, key, plan)
			}
		}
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

// TestPostgresTelemetryArchiveRollback runs the statements that the broker's
// deployment README gives for going back to a version without the archive. That
// version reads telemetry_sessions alone, and must show what this one did.
func TestPostgresTelemetryArchiveRollback(t *testing.T) {
	readme, err := os.ReadFile("../../deploy/broker/README.md")
	if err != nil {
		t.Fatalf("read the deployment README: %v", err)
	}
	const marker = "```sql\nBEGIN;\nINSERT INTO telemetry_sessions ("
	if strings.Count(string(readme), marker) != 1 {
		t.Fatalf("the deployment README must give the rollback once, starting with %q", marker)
	}
	_, statements, _ := strings.Cut(string(readme), "```sql\nBEGIN;\nINSERT INTO telemetry_sessions (")
	statements, _, _ = strings.Cut("BEGIN;\nINSERT INTO telemetry_sessions ("+statements, "```")

	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()
	// Later tests, and this one's clean-up, need the archive back.
	defer func() {
		if _, err := sink.pool.Exec(ctx, postgresTelemetrySchema); err != nil {
			t.Fatalf("apply telemetry schema: %v", err)
		}
	}()
	writeAndFlushTelemetry(t, sink, slices.Concat(parityRecordsAt(now.Add(-10*24*time.Hour), "-aged"), parityTelemetryRecords(now)))
	stored := telemetrySessionIDs(t, sink, "telemetry_sessions")
	pruneTelemetry(t, sink, now)
	eventArgs, _ := telemetryWindowArgs(now, telemetryRollupRetention)
	page := func(sessions telemetrySessionScope) []sessionSummary {
		t.Helper()
		page, _, err := sink.queryTelemetrySessionPage(ctx, telemetrySessionPageRollupQueryFor(sessions, telemetrySessionDefaultOrder), eventArgs, now, 100, 0)
		if err != nil {
			t.Fatalf("31d sessions: %v", err)
		}
		return page
	}
	want := page(telemetryLongSessions)

	if _, err := sink.pool.Exec(ctx, statements); err != nil {
		t.Fatalf("run the documented rollback: %v", err)
	}
	if got := telemetrySessionIDs(t, sink, "telemetry_sessions"); !slices.Equal(got, stored) {
		t.Fatalf("telemetry_sessions holds %v after the rollback, want %v", got, stored)
	}
	assertSameJSON(t, "31d sessions of a broker without the archive", want, page(telemetryRollupSessions))
	var archive *string
	if err := sink.pool.QueryRow(ctx, `SELECT to_regclass('telemetry_sessions_archive')::text`).Scan(&archive); err != nil || archive != nil {
		t.Fatalf("the rollback left the archive behind (%v)", err)
	}
}
