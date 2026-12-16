package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPostgresTelemetrySinkPersistsAndReadsBack(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)

	records := []TelemetryRecord{
		{
			ReceivedAt:     now,
			SourceIP:       "203.0.113.42",
			RelayNodeClass: "foundation",
			Event: TelemetryEvent{
				SchemaVersion: 1,
				EventID:       "event-1",
				Event:         "connection_succeeded",
				OccurredAt:    now.Add(-time.Second),
				ClientID:      "client-1",
				SessionID:     "session-1",
				RelayID:       "relay-1",
				Attributes:    map[string]string{"app_version": "1.2.3"},
				Measurements:  map[string]int64{"relay_tcp_ms": 42},
			},
		},
		{
			ReceivedAt: now,
			Event: TelemetryEvent{
				SchemaVersion: 1,
				EventID:       "event-2",
				Event:         "client_seen",
				OccurredAt:    now,
				ClientID:      "client-2",
				SessionID:     "session-2",
			},
		},
	}
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}

	// Writes buffer until the ticker or a full batch flushes them; the reader
	// flushes before selecting, so it sees them either way.
	if got := countTelemetryRows(t, sink); got != 0 {
		t.Fatalf("expected buffered records not yet inserted, found %d rows", got)
	}
	if got := sink.TelemetryRecords(now.Add(-time.Hour)); len(got) != 2 {
		t.Fatalf("expected reader to flush and return 2 records, got %d", len(got))
	}
	if got := countTelemetryRows(t, sink); got != 2 {
		t.Fatalf("expected 2 rows after read-triggered flush, found %d", got)
	}

	// A fresh instance must serve the same records straight from Postgres —
	// there is no startup backfill or in-memory copy to rely on.
	reopened := newTestPostgresTelemetrySinkWithoutCleanup(t, now.Add(time.Minute))
	t.Cleanup(func() { reopened.Close() })
	loaded := reopened.TelemetryRecords(now.Add(-time.Hour))
	if len(loaded) != 2 {
		t.Fatalf("expected 2 records from reopened sink, got %d", len(loaded))
	}
	byID := make(map[string]TelemetryRecord, len(loaded))
	for _, record := range loaded {
		byID[record.Event.EventID] = record
	}
	first, ok := byID["event-1"]
	if !ok {
		t.Fatalf("expected event-1 in read-back, got %+v", loaded)
	}
	if !first.ReceivedAt.Equal(now) || first.SourceIP != "203.0.113.42" || first.RelayNodeClass != "foundation" {
		t.Fatalf("unexpected read-back envelope: %+v", first)
	}
	want := records[0].Event
	got := first.Event
	if got.EventID != want.EventID || got.Event != want.Event || !got.OccurredAt.Equal(want.OccurredAt) ||
		got.ClientID != want.ClientID || got.SessionID != want.SessionID || got.RelayID != want.RelayID ||
		got.SchemaVersion != want.SchemaVersion || got.Attributes["app_version"] != "1.2.3" ||
		got.Measurements["relay_tcp_ms"] != 42 {
		t.Fatalf("read-back event does not round-trip: got %+v want %+v", got, want)
	}
	second, ok := byID["event-2"]
	if !ok {
		t.Fatalf("expected event-2 in read-back, got %+v", loaded)
	}
	if second.SourceIP != "" || second.Event.RelayID != "" {
		t.Fatalf("expected empty source IP and relay ID to round-trip as empty, got %+v", second)
	}
}

func TestPostgresTelemetrySinkCreatesDailyPartitions(t *testing.T) {
	now := time.Date(2026, 6, 24, 23, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)

	// Startup pre-creates today's and tomorrow's partitions.
	for _, day := range []string{"20260624", "20260625"} {
		if !telemetryPartitionExists(t, sink, day) {
			t.Fatalf("expected startup to create partition for %s", day)
		}
	}

	// A record beyond the pre-created days must create its partition on demand.
	record := validTelemetryRecord(now.Add(72*time.Hour), "event-later")
	if err := sink.WriteTelemetry(context.Background(), []TelemetryRecord{record}); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	if err := sink.flush(); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}
	if !telemetryPartitionExists(t, sink, "20260627") {
		t.Fatal("expected write path to create the partition for its day")
	}
	if got := countTelemetryRows(t, sink); got != 1 {
		t.Fatalf("expected 1 row after flush, found %d", got)
	}
}

func TestPostgresTelemetrySinkReaderIsWindowBounded(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)

	const total = 30
	records := make([]TelemetryRecord, 0, total)
	for i := 0; i < total; i++ {
		records = append(records, validTelemetryRecord(now.Add(-time.Duration(i)*time.Minute), fmt.Sprintf("event-%03d", i)))
	}
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	if err := sink.flush(); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}

	// The operational reader returns only the requested window, oldest first.
	loaded := sink.TelemetryRecords(now.Add(-5 * time.Minute))
	if len(loaded) != 6 {
		t.Fatalf("expected 6 records inside the 5-minute window, got %d", len(loaded))
	}
	for i := 1; i < len(loaded); i++ {
		if loaded[i].ReceivedAt.Before(loaded[i-1].ReceivedAt) {
			t.Fatal("expected records ordered oldest-received first")
		}
	}
}

// TestPostgresTelemetrySinkOperationalStats pins the status counters computed
// in Postgres: every rule of the in-memory accumulator, and the same answer
// as the accumulator gives over the records the sink reads back.
func TestPostgresTelemetrySinkOperationalStats(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	const window = 5 * time.Minute
	sink := newTestPostgresTelemetrySink(t, now)

	if got, err := sink.OperationalTelemetryStats(now, window); err != nil || got != (OperationalTelemetryStats{}) {
		t.Fatalf("stats of an empty store = %+v, %v", got, err)
	}

	records := operationalStatusRecords(now)
	for i := range records {
		// The payload is never read, whatever it holds.
		records[i].Event.Attributes = map[string]string{"city": "Somewhere"}
		records[i].Event.Measurements = map[string]int64{"bytes_sent": int64(i)}
	}
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}

	// The aggregate flushes the buffer itself, as the reader does.
	got, err := sink.OperationalTelemetryStats(now, window)
	if err != nil {
		t.Fatalf("operational stats: %v", err)
	}
	if got != operationalStatusWant {
		t.Fatalf("stats = %+v, want %+v", got, operationalStatusWant)
	}
	if fromRecords := BuildOperationalTelemetryStats(sink.TelemetryRecords(now.Add(-window)), now, window); got != fromRecords {
		t.Fatalf("stats = %+v, but the accumulator over the stored records gives %+v", got, fromRecords)
	}
	if got, err := OperationalTelemetry(sink, now, window); err != nil || got != operationalStatusWant {
		t.Fatalf("stats through OperationalTelemetry = %+v, %v, want %+v", got, err, operationalStatusWant)
	}

	// The window moves with now: a minute on, the oldest events have left it.
	later := now.Add(time.Minute)
	got, err = sink.OperationalTelemetryStats(later, window)
	if err != nil {
		t.Fatalf("operational stats a minute later: %v", err)
	}
	if fromRecords := BuildOperationalTelemetryStats(sink.TelemetryRecords(later.Add(-window)), later, window); got != fromRecords {
		t.Fatalf("stats a minute later = %+v, but the accumulator gives %+v", got, fromRecords)
	}
	if got == operationalStatusWant {
		t.Fatal("stats did not change when the window moved")
	}
}

func TestTelemetryInsertStatement(t *testing.T) {
	got := telemetryInsertStatement(2)
	want := `INSERT INTO telemetry_events (` + telemetryInsertColumns + `) VALUES ` +
		`($1,$2,$3,$4,$5,$6,$7,$8,$9,$10),($11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`
	if got != want {
		t.Fatalf("unexpected insert statement:\n got %s\nwant %s", got, want)
	}
	if count := strings.Count(telemetryInsertStatement(postgresTelemetryInsertChunk), "$"); count != postgresTelemetryInsertChunk*10 {
		t.Fatalf("expected %d placeholders for a full chunk, got %d", postgresTelemetryInsertChunk*10, count)
	}
}

func TestTelemetryInsertArgs(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	record := TelemetryRecord{
		ReceivedAt:     now,
		SourceIP:       "203.0.113.42",
		RelayNodeClass: "foundation",
		Event: TelemetryEvent{
			SchemaVersion:   1,
			EventID:         "event-1",
			Event:           "connection_succeeded",
			OccurredAt:      now.Add(-time.Second),
			ClientID:        "client-1",
			SessionID:       "session-1",
			RelayID:         "relay-1",
			Application:     "org.example.app",
			DestinationIP:   "198.51.100.7",
			DestinationPort: 443,
			Protocol:        "tcp",
			Attributes:      map[string]string{"k": "v"},
			Measurements:    map[string]int64{"relay_tcp_ms": 42},
		},
	}
	args := telemetryInsertArgs(record, now)
	if len(args) != 10 {
		t.Fatalf("expected 10 args, got %d", len(args))
	}
	if got := args[0].(time.Time); !got.Equal(now) {
		t.Fatalf("unexpected received_at: %v", got)
	}
	if got := args[1].(netip.Addr); got != netip.MustParseAddr("203.0.113.42") {
		t.Fatalf("unexpected source_ip: %v", got)
	}
	if args[7] != "relay-1" {
		t.Fatalf("unexpected relay_id: %v", args[7])
	}
	if args[8] != "foundation" {
		t.Fatalf("unexpected relay_node_class: %v", args[8])
	}
	var payload telemetryEventPayload
	if err := json.Unmarshal(args[9].([]byte), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.SchemaVersion != 1 || payload.Application != "org.example.app" ||
		payload.DestinationIP != "198.51.100.7" || payload.DestinationPort != 443 ||
		payload.Protocol != "tcp" || payload.Attributes["k"] != "v" || payload.Measurements["relay_tcp_ms"] != 42 {
		t.Fatalf("payload does not round-trip: %+v", payload)
	}

	// Missing envelope options become NULLs, and an unparseable source IP
	// must not fail the batch.
	minimal := telemetryInsertArgs(TelemetryRecord{SourceIP: "not-an-ip", Event: TelemetryEvent{OccurredAt: now}}, now)
	if minimal[1] != nil || minimal[7] != nil || minimal[8] != nil {
		t.Fatalf("expected NULL source_ip, relay_id, and relay_node_class; got %v, %v, and %v", minimal[1], minimal[7], minimal[8])
	}
	if got := minimal[0].(time.Time); !got.Equal(now) {
		t.Fatalf("expected occurred_at fallback for received_at, got %v", got)
	}
}

func TestPostgresTelemetrySinkPendingCapDropsOldest(t *testing.T) {
	sink := &PostgresTelemetrySink{pendingLimit: 30}
	for i := 0; i < 4; i++ {
		record := TelemetryRecord{Event: TelemetryEvent{EventID: fmt.Sprintf("event-%d", i)}}
		sink.pending = append(sink.pending, storedTelemetryRecord{record: record, bytes: 10})
		sink.pendingBytes += 10
	}
	if dropped := sink.dropOldestPendingOverCapLocked(); dropped != 1 {
		t.Fatalf("expected 1 dropped record, got %d", dropped)
	}
	if sink.pendingBytes != 30 || len(sink.pending) != 3 {
		t.Fatalf("unexpected pending state: %d bytes, %d records", sink.pendingBytes, len(sink.pending))
	}
	if sink.pending[0].record.Event.EventID != "event-1" {
		t.Fatalf("expected oldest record dropped first, got %q", sink.pending[0].record.Event.EventID)
	}
}

func TestPostgresTelemetrySinkPruneDropsAgedPartitions(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	dropAllTelemetryPartitions(t, sink)

	// retention is 7 days, so d8/d10 have aged out while today/d3 have not.
	records := []TelemetryRecord{
		validTelemetryRecord(now, "today"),
		validTelemetryRecord(now.Add(-3*24*time.Hour), "d3"),
		validTelemetryRecord(now.Add(-8*24*time.Hour), "d8"),
		validTelemetryRecord(now.Add(-10*24*time.Hour), "d10"),
	}
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	if err := sink.flush(); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}
	if got := countTelemetryRows(t, sink); got != 4 {
		t.Fatalf("expected 4 rows before prune, got %d", got)
	}

	dropped, err := sink.PruneTelemetry(now)
	if err != nil {
		t.Fatalf("prune telemetry: %v", err)
	}
	sort.Strings(dropped)
	want := []string{"telemetry_events_20260614", "telemetry_events_20260616"}
	if !slices.Equal(dropped, want) {
		t.Fatalf("dropped = %v, want %v", dropped, want)
	}
	for _, day := range []string{"20260614", "20260616"} {
		if telemetryPartitionExists(t, sink, day) {
			t.Fatalf("expected partition %s dropped", day)
		}
	}
	for _, day := range []string{"20260621", "20260624"} {
		if !telemetryPartitionExists(t, sink, day) {
			t.Fatalf("expected partition %s kept", day)
		}
	}
	if got := countTelemetryRows(t, sink); got != 2 {
		t.Fatalf("expected 2 rows after prune, got %d", got)
	}

	// Dropped partitions must leave the in-process cache so it never reports a
	// partition that no longer exists.
	sink.mu.RLock()
	_, cached := sink.partitions["telemetry_events_20260616"]
	sink.mu.RUnlock()
	if cached {
		t.Fatal("expected dropped partition removed from the cache")
	}

	// Nothing else has aged out, so a second prune drops nothing.
	again, err := sink.PruneTelemetry(now)
	if err != nil {
		t.Fatalf("second prune: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("expected no further drops, got %v", again)
	}
}

// TestPostgresTelemetrySchemaDropsSessionsLastSeenIndex pins the upgrade from
// a database an earlier broker created: the schema bootstrap removes the BRIN
// index on telemetry_sessions.last_seen_at and never recreates it.
func TestPostgresTelemetrySchemaDropsSessionsLastSeenIndex(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()
	if _, err := sink.pool.Exec(ctx, `CREATE INDEX telemetry_sessions_last_seen_brin
		ON telemetry_sessions USING brin (last_seen_at) WITH (autosummarize = on)`); err != nil {
		t.Fatalf("create legacy index: %v", err)
	}
	if _, err := sink.pool.Exec(ctx, postgresTelemetrySchema); err != nil {
		t.Fatalf("apply telemetry schema: %v", err)
	}
	var indexes []string
	rows, err := sink.pool.Query(ctx, `SELECT indexname FROM pg_indexes WHERE tablename = 'telemetry_sessions' ORDER BY indexname`)
	if err != nil {
		t.Fatalf("list telemetry_sessions indexes: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan index name: %v", err)
		}
		indexes = append(indexes, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list telemetry_sessions indexes: %v", err)
	}
	if want := []string{"telemetry_sessions_pkey"}; !slices.Equal(indexes, want) {
		t.Fatalf("telemetry_sessions indexes = %v, want %v", indexes, want)
	}
}

// TestPostgresTelemetrySinkPruneContextEndsOnClose pins that a prune step in
// flight is cancelled when the sink closes: its deadline is minutes long, and
// Close waits for every pooled connection to come back.
func TestPostgresTelemetrySinkPruneContextEndsOnClose(t *testing.T) {
	sink := &PostgresTelemetrySink{stop: make(chan struct{})}
	ctx, cancel := sink.pruneContext(time.Hour)
	defer cancel()
	select {
	case <-ctx.Done():
		t.Fatal("prune context ended before the sink closed")
	default:
	}
	close(sink.stop)
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("prune context outlived the sink")
	}
}

func TestPostgresTelemetrySinkPruneBoundaryIsInclusive(t *testing.T) {
	// Midnight now lands the retention cutoff exactly on a partition boundary.
	now := time.Date(2026, 6, 24, 0, 0, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	dropAllTelemetryPartitions(t, sink)

	// cutoff = now - 7d = 2026-06-17 00:00. Partition 20260616 spans
	// [06-16, 06-17): its upper bound equals the cutoff, so every row it can
	// hold is older than retention and it must be dropped. Partition 20260617
	// spans [06-17, 06-18): it still overlaps the window, so it must be kept.
	records := []TelemetryRecord{
		validTelemetryRecord(time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC), "edge-old"),
		validTelemetryRecord(time.Date(2026, 6, 17, 0, 0, 0, 0, time.UTC), "edge-keep"),
	}
	if err := sink.WriteTelemetry(context.Background(), records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	if err := sink.flush(); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}

	dropped, err := sink.PruneTelemetry(now)
	if err != nil {
		t.Fatalf("prune telemetry: %v", err)
	}
	if !slices.Equal(dropped, []string{"telemetry_events_20260616"}) {
		t.Fatalf("dropped = %v, want [telemetry_events_20260616]", dropped)
	}
	if telemetryPartitionExists(t, sink, "20260616") {
		t.Fatal("expected boundary-old partition dropped")
	}
	if !telemetryPartitionExists(t, sink, "20260617") {
		t.Fatal("expected boundary-keep partition retained")
	}
}

func TestTelemetryPartitionNameDay(t *testing.T) {
	day, ok := telemetryPartitionNameDay("telemetry_events_20260624")
	if !ok || !day.Equal(time.Date(2026, 6, 24, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("parse valid name: ok=%v day=%s", ok, day)
	}
	// A partition name always round-trips through the day helper.
	if got := telemetryPartitionName(day); got != "telemetry_events_20260624" {
		t.Fatalf("round-trip name = %q", got)
	}
	for _, name := range []string{
		"telemetry_events",          // the parent table, no day suffix
		"relay_metrics",             // an unrelated child table
		"telemetry_events_2026june", // malformed suffix
		"telemetry_events_",         // empty suffix
	} {
		if _, ok := telemetryPartitionNameDay(name); ok {
			t.Errorf("expected %q to be rejected", name)
		}
	}
}

func validTelemetryRecord(at time.Time, eventID string) TelemetryRecord {
	return TelemetryRecord{
		ReceivedAt: at,
		SourceIP:   "203.0.113.42",
		Event: TelemetryEvent{
			SchemaVersion: 1,
			EventID:       eventID,
			Event:         "client_seen",
			OccurredAt:    at,
			ClientID:      "client-1",
			SessionID:     "session-1",
		},
	}
}

func newTestPostgresTelemetrySink(t *testing.T, now time.Time) *PostgresTelemetrySink {
	t.Helper()
	sink := newTestPostgresTelemetrySinkWithoutCleanup(t, now)
	cleanupPostgresTelemetry(t, sink)
	t.Cleanup(func() {
		cleanupPostgresTelemetry(t, sink)
		sink.Close()
	})
	return sink
}

func newTestPostgresTelemetrySinkWithoutCleanup(t *testing.T, now time.Time) *PostgresTelemetrySink {
	t.Helper()
	databaseURL := os.Getenv("OPENRUNG_TEST_POSTGRES_URL")
	if databaseURL == "" {
		t.Skip("OPENRUNG_TEST_POSTGRES_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Earlier tests leave partitions behind, which every new sink offers to
	// backfill; run that flat out. Every sink is closed (and its backfill
	// goroutine joined) before the next test opens one, so the write is safe.
	unpauseRollupBackfill.Do(func() { telemetryRollupBackfillPause = 0 })
	// An hour-long flush interval keeps the ticker out of the way; tests
	// flush explicitly.
	sink, err := newPostgresTelemetrySink(ctx, databaseURL, func() time.Time { return now }, time.Hour)
	if err != nil {
		t.Fatalf("open postgres telemetry sink: %v", err)
	}
	waitForRollupBackfill(t, sink)
	return sink
}

// waitForRollupBackfill blocks until the sink serves long windows from the
// rollup tables, so tests exercise the rollup path deterministically.
func waitForRollupBackfill(t *testing.T, sink *PostgresTelemetrySink) {
	t.Helper()
	select {
	case <-sink.backfillDone:
	case <-time.After(30 * time.Second):
		t.Fatal("telemetry rollup backfill did not complete")
	}
}

var unpauseRollupBackfill sync.Once

func cleanupPostgresTelemetry(t *testing.T, sink *PostgresTelemetrySink) {
	t.Helper()
	if _, err := sink.pool.Exec(context.Background(), `TRUNCATE telemetry_events`); err != nil {
		t.Fatalf("cleanup telemetry events: %v", err)
	}
	if _, err := sink.pool.Exec(context.Background(), `TRUNCATE telemetry_app_counts, telemetry_sessions, telemetry_event_counts`); err != nil {
		t.Fatalf("cleanup telemetry rollups: %v", err)
	}
	sink.mu.Lock()
	sink.pending = nil
	sink.pendingBytes = 0
	sink.pendingAppCounts = telemetryAppRollup{}
	sink.mu.Unlock()
}

// dropAllTelemetryPartitions gives a test a clean partition slate regardless of
// what earlier tests left in the shared database, keeping the in-process cache
// in step so subsequent writes recreate partitions on demand.
func dropAllTelemetryPartitions(t *testing.T, sink *PostgresTelemetrySink) {
	t.Helper()
	rows, err := sink.pool.Query(context.Background(), `
		SELECT c.relname
		FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = 'telemetry_events'::regclass`)
	if err != nil {
		t.Fatalf("list telemetry partitions: %v", err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatalf("scan telemetry partition: %v", err)
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("list telemetry partitions: %v", err)
	}
	for _, name := range names {
		if _, err := sink.pool.Exec(context.Background(), `DROP TABLE IF EXISTS `+name); err != nil {
			t.Fatalf("drop telemetry partition %s: %v", name, err)
		}
	}
	sink.mu.Lock()
	sink.partitions = map[string]struct{}{}
	sink.mu.Unlock()
}

func countTelemetryRows(t *testing.T, sink *PostgresTelemetrySink) int {
	t.Helper()
	var count int
	if err := sink.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM telemetry_events`).Scan(&count); err != nil {
		t.Fatalf("count telemetry rows: %v", err)
	}
	return count
}

func telemetryPartitionExists(t *testing.T, sink *PostgresTelemetrySink, day string) bool {
	t.Helper()
	var exists *string
	if err := sink.pool.QueryRow(context.Background(), `SELECT to_regclass($1)::text`, "telemetry_events_"+day).Scan(&exists); err != nil {
		t.Fatalf("check partition: %v", err)
	}
	return exists != nil
}

func TestPostgresTelemetrySinkBuffersAggregatedApplicationCounts(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := &PostgresTelemetrySink{now: func() time.Time { return now }}
	if err := sink.WriteTelemetry(context.Background(), []TelemetryRecord{
		appConnectionRecordAt(now.Add(-time.Minute), "legacy-app", "com.example.app"),
		appConnectionRecordWithCountAt(now.Add(-2*time.Minute), "aggregated-app", "com.example.app", 41),
	}); err != nil {
		t.Fatalf("buffer application counts: %v", err)
	}

	hour := now.Truncate(time.Hour)
	if got := sink.pendingAppCounts.hours[hour]["com.example.app"]; got != 42 {
		t.Fatalf("buffered legacy + aggregated count = %d, want 42", got)
	}
	if len(sink.pending) != 0 {
		t.Fatalf("application events entered the row buffer: %+v", sink.pending)
	}
}

func TestPostgresTelemetrySinkRollsUpApplicationConnections(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	sink := newTestPostgresTelemetrySink(t, now)
	ctx := context.Background()

	records := []TelemetryRecord{
		telemetryRecordAt(now.Add(-time.Minute), "kept-1"),
		appConnectionRecordAt(now.Add(-2*time.Minute), "app-1", "com.instagram.android"),
		appConnectionRecordWithCountAt(now.Add(-3*time.Minute), "app-2", "com.instagram.android", 41),
		appConnectionRecordAt(now.Add(-70*time.Minute), "app-3", "org.telegram.messenger"),
	}
	if err := sink.WriteTelemetry(ctx, records); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}
	if err := sink.flush(); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}

	var eventRows int
	if err := sink.pool.QueryRow(ctx, `SELECT COUNT(*) FROM telemetry_events`).Scan(&eventRows); err != nil {
		t.Fatalf("count telemetry events: %v", err)
	}
	if eventRows != 1 {
		t.Fatalf("application_connection events must not be inserted as rows, got %d rows", eventRows)
	}
	var firstCount int64
	if err := sink.pool.QueryRow(
		ctx,
		`SELECT connections FROM telemetry_app_counts WHERE application = 'com.instagram.android'`,
	).Scan(&firstCount); err != nil {
		t.Fatalf("read first application count: %v", err)
	}
	if firstCount != 42 {
		t.Fatalf("legacy + aggregated application count = %d, want 42", firstCount)
	}

	// A second batch in the same hour must increment via the upsert's conflict
	// arm, not insert a second (hour, application) row.
	if err := sink.WriteTelemetry(ctx, []TelemetryRecord{
		appConnectionRecordWithCountAt(now.Add(-time.Minute), "app-4", "com.instagram.android", 8),
	}); err != nil {
		t.Fatalf("write second batch: %v", err)
	}
	if err := sink.flush(); err != nil {
		t.Fatalf("flush second batch: %v", err)
	}

	overview, err := sink.TelemetryOverview(now, time.Hour)
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	// The telegram event was received 70 minutes ago — before the window
	// opened, but inside the truncated start hour, so the hour-granular window
	// edge keeps it (matching telemetryAppRollup.countsIn).
	if len(overview.TopApps) != 2 || overview.TopApps[0].Name != "com.instagram.android" || overview.TopApps[0].Count != 50 || overview.TopApps[1].Count != 1 {
		t.Fatalf("unexpected top apps: %+v", overview.TopApps)
	}
	// The app-only events created no session rows.
	if overview.Totals.Sessions != 1 || overview.Totals.Clients != 1 {
		t.Fatalf("application_connection must not create sessions: %+v", overview.Totals)
	}

	// Retention: counts age out with the same cutoff as partitions.
	if _, err := sink.pool.Exec(ctx, `INSERT INTO telemetry_app_counts (hour, application, connections) VALUES ($1, 'com.aged.app', 7)`,
		now.Add(-telemetryRetention-2*time.Hour).Truncate(time.Hour)); err != nil {
		t.Fatalf("insert aged count: %v", err)
	}
	if _, err := sink.PruneTelemetry(now); err != nil {
		t.Fatalf("prune: %v", err)
	}
	var agedRows int
	if err := sink.pool.QueryRow(ctx, `SELECT COUNT(*) FROM telemetry_app_counts WHERE application = 'com.aged.app'`).Scan(&agedRows); err != nil {
		t.Fatalf("count aged rows: %v", err)
	}
	if agedRows != 0 {
		t.Fatalf("expected aged app counts to be pruned, %d rows remain", agedRows)
	}
}
