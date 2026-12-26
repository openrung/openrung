package broker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openrung/internal/relay"
)

type heartbeatMissRow func(...any) error

func (row heartbeatMissRow) Scan(dest ...any) error {
	return row(dest...)
}

func TestHeartbeatMissError(t *testing.T) {
	lookupErr := errors.New("lookup failed")
	tests := []struct {
		name     string
		row      heartbeatMissRow
		maxClass string
		want     error
	}{
		{
			name: "foundation row exists",
			row: func(dest ...any) error {
				*dest[0].(*bool) = true
				*dest[1].(*bool) = true
				return nil
			},
			want: ErrNodeClassForbidden,
		},
		{
			name: "authorized foundation registration mismatch",
			row: func(dest ...any) error {
				*dest[0].(*bool) = true
				*dest[1].(*bool) = true
				return nil
			},
			maxClass: relay.NodeClassFoundation,
			want:     ErrRelayNotFound,
		},
		{
			name: "volunteer registration mismatch",
			row: func(dest ...any) error {
				*dest[0].(*bool) = true
				*dest[1].(*bool) = false
				return nil
			},
			want: ErrRelayNotFound,
		},
		{
			name: "relay is missing",
			row: func(dest ...any) error {
				*dest[0].(*bool) = false
				*dest[1].(*bool) = false
				return nil
			},
			want: ErrRelayNotFound,
		},
		{
			name: "lookup fails",
			row:  func(...any) error { return lookupErr },
			want: lookupErr,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := heartbeatMissError(test.row, test.maxClass); !errors.Is(err, test.want) {
				t.Fatalf("heartbeat miss error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestPostgresStoreSharesRelayStateAcrossInstances(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	storeA := newTestPostgresStore(t)
	storeB := newTestPostgresStore(t)

	desc, err := storeA.Register(validRegisterRequest(), now, time.Minute)
	if err != nil {
		t.Fatalf("register relay: %v", err)
	}
	listed, err := storeB.List(now.Add(time.Second), 10)
	if err != nil {
		t.Fatalf("list relays from second store: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != desc.ID {
		t.Fatalf("second store did not see registered relay: %+v", listed)
	}

	updated, err := storeB.Heartbeat(desc.ID, desc.LeaseToken, volunteerAuth, "", now.Add(30*time.Second), time.Minute)
	if err != nil {
		t.Fatalf("heartbeat from second store: %v", err)
	}
	if !updated.ExpiresAt.Equal(now.Add(90 * time.Second)) {
		t.Fatalf("unexpected heartbeat expiration: %s", updated.ExpiresAt)
	}
	if updated.ClientID != desc.ClientID {
		t.Fatalf("an empty heartbeat credential changed client_id to %q", updated.ClientID)
	}

	// This is a legacy identityless row: its tokenless heartbeat must not be
	// able to change the served credential.
	legacy, err := storeB.Heartbeat(desc.ID, "", volunteerAuth, "0f5c2f58-5d1e-4f1a-9a52-4e8a5d2b7c11", now.Add(time.Minute), time.Minute)
	if err != nil {
		t.Fatalf("legacy heartbeat with credential: %v", err)
	}
	if legacy.ClientID != desc.ClientID {
		t.Fatalf("a legacy heartbeat changed client_id to %q", legacy.ClientID)
	}
	served, err := storeA.List(now.Add(time.Minute), 10)
	if err != nil {
		t.Fatalf("list relays from first store: %v", err)
	}
	if len(served) != 1 || served[0].ClientID != desc.ClientID {
		t.Fatalf("first store serves %+v, want the registered credential", served)
	}
}

func TestPostgresStorePreservesActiveRelaysAcrossRestart(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStoreWithoutCleanup(t)
	cleanupPostgresStore(t, store)
	desc, err := store.Register(validRegisterRequest(), now, time.Minute)
	if err != nil {
		t.Fatalf("register relay: %v", err)
	}
	store.Close()

	reopened := newTestPostgresStoreWithoutCleanup(t)
	t.Cleanup(func() { cleanupPostgresStore(t, reopened) })
	listed, err := reopened.List(now.Add(time.Second), 10)
	if err != nil {
		t.Fatalf("list relays after reopen: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != desc.ID {
		t.Fatalf("reopened store did not preserve relay: %+v", listed)
	}
}

func TestPostgresStorePruneIsShared(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	storeA := newTestPostgresStore(t)
	storeB := newTestPostgresStore(t)

	desc, err := storeA.Register(validRegisterRequest(), now, time.Minute)
	if err != nil {
		t.Fatalf("register relay: %v", err)
	}
	expired, err := storeB.Prune(desc.ExpiresAt.Add(time.Nanosecond))
	if err != nil {
		t.Fatalf("prune from second store: %v", err)
	}
	if len(expired) != 1 || expired[0].ID != desc.ID {
		t.Fatalf("unexpected expired relays: %+v", expired)
	}
	listed, err := storeA.List(desc.ExpiresAt.Add(time.Nanosecond), 10)
	if err != nil {
		t.Fatalf("list after shared prune: %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("expected pruned relay to disappear from first store, got %+v", listed)
	}
}

func postgresRelaySessionIDs(t *testing.T, store *PostgresStore) []string {
	t.Helper()
	rows, err := store.pool.Query(context.Background(), `SELECT session_id FROM relay_sessions ORDER BY session_id`)
	if err != nil {
		t.Fatalf("list relay sessions: %v", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("scan relay sessions: %v", err)
	}
	return ids
}

func TestPostgresStorePrunesAbandonedAndEndedSessions(t *testing.T) {
	store := newTestPostgresStore(t)
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	relayDesc := registerPostgresRelayForRanking(t, store, now, "sessions.example.com", 8, 20)
	for _, record := range relaySessionPruneRecords(now, relayDesc.ID) {
		if err := store.RecordRelayTelemetry(context.Background(), []TelemetryRecord{record}, record.ReceivedAt); err != nil {
			t.Fatalf("record relay telemetry: %v", err)
		}
	}
	flushPostgresRelayTelemetry(t, store)

	if _, err := store.Prune(now.Add(31 * time.Minute)); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if got, want := postgresRelaySessionIDs(t, store), []string{"ended-recent", "live"}; !slices.Equal(got, want) {
		t.Fatalf("sessions after prune = %v, want %v", got, want)
	}
}

// TestPostgresStorePruneLeavesLockedRows pins that a prune does not wait for a
// flush that is writing an expired report or session, which could deadlock the
// two.
func TestPostgresStorePruneLeavesLockedRows(t *testing.T) {
	store := newTestPostgresStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, relayID := range []string{"relay_locked", "relay_free"} {
		recordAndFlushRelayTelemetry(t, store, now, TelemetryRecord{ReceivedAt: now, Event: TelemetryEvent{
			EventID: "report-" + relayID, Event: "connection_succeeded", OccurredAt: now, RelayID: relayID,
		}}, relayHeartbeatRecord(now, relayID, "session-"+relayID))
	}
	flush, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = flush.Rollback(ctx) }()
	if _, err := flush.Exec(ctx, `UPDATE relay_metrics SET tcp_ms = 1 WHERE relay_id = 'relay_locked'`); err != nil {
		t.Fatalf("lock report: %v", err)
	}
	if _, err := flush.Exec(ctx, `UPDATE relay_sessions SET updated_at = now() WHERE relay_id = 'relay_locked'`); err != nil {
		t.Fatalf("lock session: %v", err)
	}

	if _, err := store.Prune(now.Add(rankingWindow + time.Minute)); err != nil {
		t.Fatalf("prune: %v", err)
	}
	rows, err := store.pool.Query(ctx, `SELECT relay_id FROM relay_metrics`)
	if err != nil {
		t.Fatalf("list reports: %v", err)
	}
	if left, err := pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || !slices.Equal(left, []string{"relay_locked"}) {
		t.Fatalf("reports after prune = %v (%v), want only the locked one", left, err)
	}
	if left := postgresRelaySessionIDs(t, store); !slices.Equal(left, []string{"session-relay_locked"}) {
		t.Fatalf("sessions after prune = %v, want only the locked one", left)
	}
}

// TestPostgresStoreRankingTablesHoldNoAddress pins that they name a source by
// its sourceKey, which cannot be looked up outside the process that wrote it.
func TestPostgresStoreRankingTablesHoldNoAddress(t *testing.T) {
	store := newTestPostgresStore(t)
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	var records []TelemetryRecord
	for i, source := range []string{"203.0.113.7", "2001:db8:1:2::3"} {
		heartbeat := relayHeartbeatRecord(now, "relay_a", fmt.Sprintf("session-%d", i))
		heartbeat.SourceIP = source
		report := heartbeat
		report.Event.Event = "connection_succeeded"
		records = append(records, heartbeat, report)
	}
	recordAndFlushRelayTelemetry(t, store, now, records...)

	var stored string
	if err := store.pool.QueryRow(context.Background(), `
		SELECT (SELECT json_agg(s)::text FROM relay_sessions s) || (SELECT json_agg(m)::text FROM relay_metrics m)
	`).Scan(&stored); err != nil {
		t.Fatalf("read ranking tables: %v", err)
	}
	if strings.Contains(stored, "203.0.113") || strings.Contains(stored, "2001:db8") {
		t.Fatalf("ranking tables hold a source address: %s", stored)
	}
	if newTestPostgresStore(t).sourceKey(records[0]) == store.sourceKey(records[0]) {
		t.Fatal("two processes give a source the same key")
	}
}

// postgresRelayClass reads one relay's attested class through the store.
func postgresRelayClass(t *testing.T, store *PostgresStore, id string, now time.Time) (string, bool) {
	t.Helper()
	classes, err := store.RelayNodeClasses(context.Background(), []string{id}, now)
	if err != nil {
		t.Fatalf("relay node classes: %v", err)
	}
	class, ok := classes[id]
	return class, ok
}

// TestPostgresStoreRelayNodeClassesAreCached pins that repeat lookups are
// answered without reading the descriptor, for no longer than the TTL and
// never past the lease.
func TestPostgresStoreRelayNodeClassesAreCached(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)
	desc, err := store.Register(validRegisterRequest(), now, time.Minute)
	if err != nil {
		t.Fatalf("register relay: %v", err)
	}
	if class, ok := postgresRelayClass(t, store, desc.ID, now); !ok || class != relay.NodeClassVolunteer {
		t.Fatalf("class = %q, %v, want volunteer", class, ok)
	}

	// A change made behind the store's back shows the cache answering, then
	// the TTL ending that.
	if _, err := store.pool.Exec(context.Background(),
		`UPDATE relay_descriptors SET node_class = $2 WHERE id = $1`, desc.ID, relay.NodeClassFoundation); err != nil {
		t.Fatalf("change class out of band: %v", err)
	}
	if class, _ := postgresRelayClass(t, store, desc.ID, now.Add(relayClassCacheTTL-time.Second)); class != relay.NodeClassVolunteer {
		t.Fatalf("class within the TTL = %q, want the cached volunteer", class)
	}
	if class, _ := postgresRelayClass(t, store, desc.ID, now.Add(relayClassCacheTTL)); class != relay.NodeClassFoundation {
		t.Fatalf("class at the TTL = %q, want the stored foundation", class)
	}

	// An ID without a live lease is attested by neither path, cached or not.
	if _, ok := postgresRelayClass(t, store, desc.ID, desc.ExpiresAt); ok {
		t.Fatal("a relay was attested at its lease expiry")
	}
	if _, ok := postgresRelayClass(t, store, "relay_unknown", now); ok {
		t.Fatal("an unregistered relay ID was attested")
	}
	if cached := len(store.classes.entries); cached > 1 {
		t.Fatalf("cache holds %d entries, want none for IDs without a live lease", cached)
	}
}

// TestPostgresStoreRelayNodeClassesFollowLeaseExpiry pins a short lease: the
// cached class is not served once the lease it was read from has run out,
// even inside the TTL.
func TestPostgresStoreRelayNodeClassesFollowLeaseExpiry(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)
	desc, err := store.Register(validRegisterRequest(), now, 3*time.Second)
	if err != nil {
		t.Fatalf("register relay: %v", err)
	}
	if _, ok := postgresRelayClass(t, store, desc.ID, now); !ok {
		t.Fatal("a live relay was not attested")
	}
	if _, ok := postgresRelayClass(t, store, desc.ID, now.Add(3*time.Second)); ok {
		t.Fatal("a relay was attested from the cache after its lease expired")
	}

	// A heartbeat that renews the lease is seen on the next lookup.
	if _, err := store.Heartbeat(desc.ID, desc.LeaseToken, registrationAuth{}, "", now.Add(4*time.Second), time.Minute); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if _, ok := postgresRelayClass(t, store, desc.ID, now.Add(4*time.Second)); !ok {
		t.Fatal("a renewed relay was not attested")
	}
}

// TestPostgresStoreRelayNodeClassesFollowRegistration pins that a
// registration is visible at once: the ID it displaced stops being attested
// and the new one carries its own class, with no wait for the TTL.
func TestPostgresStoreRelayNodeClassesFollowRegistration(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)
	first, err := store.Register(validRegisterRequest(), now, time.Minute)
	if err != nil {
		t.Fatalf("register relay: %v", err)
	}
	if class, _ := postgresRelayClass(t, store, first.ID, now); class != relay.NodeClassVolunteer {
		t.Fatalf("class = %q, want volunteer", class)
	}

	// The same endpoint registers again as a foundation relay and gets a new ID.
	req := validRegisterRequest()
	req.NodeClass = relay.NodeClassFoundation
	second, err := store.Register(req, now.Add(time.Second), time.Minute)
	if err != nil {
		t.Fatalf("re-register endpoint: %v", err)
	}
	if second.ID == first.ID {
		t.Fatal("expected the second registration to mint a new relay ID")
	}
	if _, ok := postgresRelayClass(t, store, first.ID, now.Add(time.Second)); ok {
		t.Fatal("the displaced relay ID was still attested from the cache")
	}
	if class, _ := postgresRelayClass(t, store, second.ID, now.Add(time.Second)); class != relay.NodeClassFoundation {
		t.Fatalf("new registration's class = %q, want foundation", class)
	}
}

func postgresIndexValid(t *testing.T, store *PostgresStore, name string) (valid, exists bool) {
	t.Helper()
	err := store.pool.QueryRow(context.Background(),
		`SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, name).Scan(&valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false
	}
	if err != nil {
		t.Fatalf("inspect index %s: %v", name, err)
	}
	return valid, true
}

// TestPostgresStoreBuildsLeaseExpiryIndex pins the index the lease prune
// reads, on a fresh database and on one where a build was cut short.
func TestPostgresStoreBuildsLeaseExpiryIndex(t *testing.T) {
	store := newTestPostgresStore(t)
	ctx := context.Background()
	var definition string
	if err := store.pool.QueryRow(ctx,
		`SELECT indexdef FROM pg_indexes WHERE indexname = $1`, leaseExpiryIndex).Scan(&definition); err != nil {
		t.Fatalf("read lease expiry index: %v", err)
	}
	if !strings.HasSuffix(definition, "ON public.access_leases USING btree (expires_at)") {
		t.Fatalf("lease expiry index = %q", definition)
	}
	if valid, _ := postgresIndexValid(t, store, leaseExpiryIndex); !valid {
		t.Fatal("lease expiry index is not valid after startup")
	}

	// Without the index, the build runs again.
	if _, err := store.pool.Exec(ctx, `DROP INDEX `+leaseExpiryIndex); err != nil {
		t.Fatalf("drop lease expiry index: %v", err)
	}
	if err := store.ensureLeaseExpiryIndex(ctx); err != nil {
		t.Fatalf("rebuild missing lease expiry index: %v", err)
	}
	if valid, _ := postgresIndexValid(t, store, leaseExpiryIndex); !valid {
		t.Fatal("lease expiry index was not rebuilt")
	}

	// An interrupted concurrent build leaves the index invalid; marking it so
	// needs a superuser, which a test database normally grants.
	if _, err := store.pool.Exec(ctx,
		`UPDATE pg_index SET indisvalid = false WHERE indexrelid = to_regclass($1)`, leaseExpiryIndex); err != nil {
		t.Skipf("cannot mark the index invalid as this database user: %v", err)
	}
	if valid, exists := postgresIndexValid(t, store, leaseExpiryIndex); valid || !exists {
		t.Fatalf("index valid = %v, exists = %v after marking it invalid", valid, exists)
	}
	if err := store.ensureLeaseExpiryIndex(ctx); err != nil {
		t.Fatalf("replace invalid lease expiry index: %v", err)
	}
	if valid, _ := postgresIndexValid(t, store, leaseExpiryIndex); !valid {
		t.Fatal("an invalid lease expiry index was left in place")
	}
}

// TestPostgresStoreRelayTelemetryIsBuffered pins the buffered write: an
// upload returns without a statement reaching Postgres, the flush writes
// every buffered upload, and an upload carrying no ranking events buffers
// nothing.
func TestPostgresStoreRelayTelemetryIsBuffered(t *testing.T) {
	store := newTestPostgresStore(t)
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	relayDesc := registerPostgresRelayForRanking(t, store, now, "buffered.example.com", 8, 20)

	ignored := TelemetryRecord{ReceivedAt: now, Event: TelemetryEvent{EventID: "app", Event: "application_connection", OccurredAt: now}}
	if err := store.RecordRelayTelemetry(context.Background(), []TelemetryRecord{ignored}, now); err != nil {
		t.Fatalf("upload without ranking events: %v", err)
	}
	if pending := pendingPostgresRelayTelemetry(store); pending != 0 {
		t.Fatalf("an upload without ranking events buffered %d statements", pending)
	}

	// A context that is already cancelled shows the upload does not use it.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.RecordRelayTelemetry(cancelled, []TelemetryRecord{relayHeartbeatRecord(now, relayDesc.ID, "a"), ignored}, now); err != nil {
		t.Fatalf("record relay telemetry: %v", err)
	}
	if err := store.RecordRelayTelemetry(context.Background(), []TelemetryRecord{relayHeartbeatRecord(now, relayDesc.ID, "b")}, now); err != nil {
		t.Fatalf("record relay telemetry: %v", err)
	}
	flushPostgresRelayTelemetry(t, store)
	if got, want := postgresRelaySessionIDs(t, store), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Fatalf("sessions = %v, want %v", got, want)
	}
	if pending := pendingPostgresRelayTelemetry(store); pending != 0 {
		t.Fatalf("%d statements still buffered after a flush", pending)
	}
}

// TestPostgresStoreRelayTelemetryDiscardsUnstorableWrites pins that a
// statement Postgres can never store costs only itself: the writes buffered
// around it land, and nothing is left to fail the next flush.
func TestPostgresStoreRelayTelemetryDiscardsUnstorableWrites(t *testing.T) {
	store := newTestPostgresStore(t)
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	relayDesc := registerPostgresRelayForRanking(t, store, now, "unstorable.example.com", 8, 20)

	// Postgres text cannot hold NUL, so the middle statement is rejected.
	records := []TelemetryRecord{
		relayHeartbeatRecord(now, relayDesc.ID, "before"),
		relayHeartbeatRecord(now, relayDesc.ID, "bad\x00"),
		relayHeartbeatRecord(now, relayDesc.ID, "after"),
	}
	if err := store.RecordRelayTelemetry(context.Background(), records, now); err != nil {
		t.Fatalf("record relay telemetry: %v", err)
	}
	flushPostgresRelayTelemetry(t, store)
	if got, want := postgresRelaySessionIDs(t, store), []string{"after", "before"}; !slices.Equal(got, want) {
		t.Fatalf("sessions = %v, want %v", got, want)
	}
	if pending := pendingPostgresRelayTelemetry(store); pending != 0 {
		t.Fatalf("%d statements still buffered after discarding the unstorable one", pending)
	}
}

// TestPostgresStoreLogsDiscardsWhenSingleWritesStopEarly pins that statements
// discarded as unstorable are reported even when a later statement fails in a
// way worth retrying and ends the pass.
func TestPostgresStoreLogsDiscardsWhenSingleWritesStopEarly(t *testing.T) {
	store := newTestPostgresStore(t)
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	var ops relayTelemetryOps
	queueRelayTelemetry(&ops, relayHeartbeatRecord(now, "relay_log", "bad\x00"), "source", now)
	// A statement that fails for a reason other than its data.
	ops.Queue(`INSERT INTO relay_sessions_missing (session_id) VALUES ($1)`, "retryable")
	queueRelayTelemetry(&ops, relayHeartbeatRecord(now, "relay_log", "never-reached"), "source", now)

	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	settled, err := store.writeRelayTelemetrySingly(context.Background(), ops)
	if err == nil || settled != 1 {
		t.Fatalf("settled = %d, err = %v, want the pass to stop at the second statement", settled, err)
	}
	if out := logged.String(); !strings.Contains(out, "discarded relay telemetry writes") || !strings.Contains(out, "discarded=1") {
		t.Fatalf("the discarded statement was not logged: %q", out)
	}
	if got := postgresRelaySessionIDs(t, store); len(got) != 0 {
		t.Fatalf("sessions = %v, want none written", got)
	}
}

// TestPostgresStoreRelayTelemetrySurvivesFailedFlush pins the retry: a flush
// that cannot reach Postgres keeps its statements, in order, for the next.
func TestPostgresStoreRelayTelemetrySurvivesFailedFlush(t *testing.T) {
	store := newTestPostgresStore(t)
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	relayDesc := registerPostgresRelayForRanking(t, store, now, "retry.example.com", 8, 20)
	if err := store.RecordRelayTelemetry(context.Background(), []TelemetryRecord{
		relayHeartbeatRecord(now, relayDesc.ID, "first"),
		relayHeartbeatRecord(now, relayDesc.ID, "second"),
	}, now); err != nil {
		t.Fatalf("record relay telemetry: %v", err)
	}

	// A missing table stands in for a database that cannot take the write
	// right now: Postgres reports an error that is not about the data.
	rename := func(from, to string) {
		t.Helper()
		if _, err := store.pool.Exec(context.Background(), `ALTER TABLE IF EXISTS `+from+` RENAME TO `+to); err != nil {
			t.Fatalf("rename %s: %v", from, err)
		}
	}
	rename("relay_sessions", "relay_sessions_away")
	t.Cleanup(func() { rename("relay_sessions_away", "relay_sessions") })
	if err := store.flushRelayTelemetry(); err == nil {
		t.Fatal("expected the flush to fail while relay_sessions is missing")
	}
	if pending := pendingPostgresRelayTelemetry(store); pending != 2 {
		t.Fatalf("%d statements buffered after a failed flush, want 2", pending)
	}

	rename("relay_sessions_away", "relay_sessions")
	flushPostgresRelayTelemetry(t, store)
	if got, want := postgresRelaySessionIDs(t, store), []string{"first", "second"}; !slices.Equal(got, want) {
		t.Fatalf("sessions = %v, want %v", got, want)
	}
}

// TestPostgresStoreCloseFlushesRelayTelemetry pins that a shutdown does not
// lose the writes still waiting for the flush loop.
func TestPostgresStoreCloseFlushesRelayTelemetry(t *testing.T) {
	store := newTestPostgresStore(t)
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	relayDesc := registerPostgresRelayForRanking(t, store, now, "close.example.com", 8, 20)

	closing := newTestPostgresStoreWithoutCleanup(t)
	if err := closing.RecordRelayTelemetry(context.Background(), []TelemetryRecord{relayHeartbeatRecord(now, relayDesc.ID, "at-close")}, now); err != nil {
		t.Fatalf("record relay telemetry: %v", err)
	}
	if err := closing.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if err := closing.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if got, want := postgresRelaySessionIDs(t, store), []string{"at-close"}; !slices.Equal(got, want) {
		t.Fatalf("sessions after close = %v, want %v", got, want)
	}
}

// postgresRelaySession reads one stored session row.
func postgresRelaySession(t *testing.T, store *PostgresStore, sessionID string) (clientID, relayID string, lastHeartbeatAt time.Time, terminalAt *time.Time) {
	t.Helper()
	if err := store.pool.QueryRow(context.Background(),
		`SELECT client_id, relay_id, last_heartbeat_at, terminal_at FROM relay_sessions WHERE session_id = $1`,
		sessionID).Scan(&clientID, &relayID, &lastHeartbeatAt, &terminalAt); err != nil {
		t.Fatalf("read relay session %s: %v", sessionID, err)
	}
	return clientID, relayID, lastHeartbeatAt, terminalAt
}

// recordAndFlushRelayTelemetry buffers records in one store and writes them,
// so a test can choose the order two brokers' buffers reach the database in.
func recordAndFlushRelayTelemetry(t *testing.T, store *PostgresStore, now time.Time, records ...TelemetryRecord) {
	t.Helper()
	if err := store.RecordRelayTelemetry(context.Background(), records, now); err != nil {
		t.Fatalf("record relay telemetry: %v", err)
	}
	flushPostgresRelayTelemetry(t, store)
}

// TestPostgresStoreLateHeartbeatKeepsNewerSessionOwner pins the merge when
// two stores sharing a database flush out of event order: a session's relay
// and client are those of its latest heartbeat, whichever was written last.
func TestPostgresStoreLateHeartbeatKeepsNewerSessionOwner(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	newerStore := newTestPostgresStore(t)
	olderStore := newTestPostgresStore(t)
	before := registerPostgresRelayForRanking(t, newerStore, now, "before-failover.example.com", 8, 20)
	after := registerPostgresRelayForRanking(t, newerStore, now, "after-failover.example.com", 8, 20)

	older := relayHeartbeatRecord(now, before.ID, "moved")
	older.Event.ClientID = "client-before"
	newer := relayHeartbeatRecord(now.Add(time.Minute), after.ID, "moved")
	newer.Event.ClientID = "client-after"

	recordAndFlushRelayTelemetry(t, newerStore, now.Add(time.Minute), newer)
	recordAndFlushRelayTelemetry(t, olderStore, now.Add(time.Minute), older)

	clientID, relayID, lastHeartbeatAt, terminalAt := postgresRelaySession(t, newerStore, "moved")
	if relayID != after.ID || clientID != "client-after" {
		t.Fatalf("session owner = relay %s client %s, want the newer heartbeat's relay %s client client-after", relayID, clientID, after.ID)
	}
	if !lastHeartbeatAt.Equal(now.Add(time.Minute)) || terminalAt != nil {
		t.Fatalf("last heartbeat = %s, terminal = %v, want the newer heartbeat and no terminal", lastHeartbeatAt, terminalAt)
	}
	snapshots, _, err := newerStore.metricSnapshots(context.Background(), now.Add(time.Minute))
	if err != nil {
		t.Fatalf("metric snapshots: %v", err)
	}
	if snapshots[after.ID].ActiveSessions != 1 || snapshots[before.ID].ActiveSessions != 0 {
		t.Fatalf("active sessions: after = %d, before = %d, want 1 and 0",
			snapshots[after.ID].ActiveSessions, snapshots[before.ID].ActiveSessions)
	}
}

// TestPostgresStoreLateHeartbeatDoesNotResurrectEndedSession pins that a
// terminal event counts even when it names no relay and reaches the database
// before the session's earlier heartbeat does.
func TestPostgresStoreLateHeartbeatDoesNotResurrectEndedSession(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	newerStore := newTestPostgresStore(t)
	olderStore := newTestPostgresStore(t)
	relayDesc := registerPostgresRelayForRanking(t, newerStore, now, "ended.example.com", 8, 20)

	heartbeat := relayHeartbeatRecord(now, relayDesc.ID, "ended")
	stoppedAt := now.Add(30 * time.Second)
	stopped := TelemetryRecord{ReceivedAt: stoppedAt, Event: TelemetryEvent{
		EventID:    "stopped-ended",
		Event:      "tunnel_stopped",
		OccurredAt: stoppedAt,
		ClientID:   "client",
		SessionID:  "ended",
	}}

	recordAndFlushRelayTelemetry(t, newerStore, stoppedAt, stopped)
	recordAndFlushRelayTelemetry(t, olderStore, stoppedAt, heartbeat)

	_, _, _, terminalAt := postgresRelaySession(t, newerStore, "ended")
	if terminalAt == nil || !terminalAt.Equal(stoppedAt) {
		t.Fatalf("terminal = %v, want %s: the earlier heartbeat resurrected the session", terminalAt, stoppedAt)
	}
	snapshots, _, err := newerStore.metricSnapshots(context.Background(), now.Add(time.Minute))
	if err != nil {
		t.Fatalf("metric snapshots: %v", err)
	}
	if active := snapshots[relayDesc.ID].ActiveSessions; active != 0 {
		t.Fatalf("active sessions = %d, want 0 for a session that ended", active)
	}

	// A heartbeat after the terminal event still resumes the session.
	recordAndFlushRelayTelemetry(t, olderStore, now.Add(time.Minute), relayHeartbeatRecord(now.Add(time.Minute), relayDesc.ID, "ended"))
	if _, relayID, _, terminalAt := postgresRelaySession(t, newerStore, "ended"); terminalAt != nil || relayID != relayDesc.ID {
		t.Fatalf("after a later heartbeat: terminal = %v, relay = %q, want a live session on %s", terminalAt, relayID, relayDesc.ID)
	}
}

// TestPostgresStoreLateTerminalDoesNotEndLiveSession pins the other
// direction: a terminal event from before a session's latest heartbeat,
// written after it, neither ends the session nor takes over its relay and
// client. That holds whether or not the terminal event names a relay.
func TestPostgresStoreLateTerminalDoesNotEndLiveSession(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	newerStore := newTestPostgresStore(t)
	olderStore := newTestPostgresStore(t)
	before := registerPostgresRelayForRanking(t, newerStore, now, "before-resume.example.com", 8, 20)
	after := registerPostgresRelayForRanking(t, newerStore, now, "after-resume.example.com", 8, 20)

	terminal := func(at time.Time, eventName, sessionID, relayID string) TelemetryRecord {
		return TelemetryRecord{ReceivedAt: at, Event: TelemetryEvent{
			EventID:    eventName + "-" + sessionID + "-" + at.Format("150405"),
			Event:      eventName,
			OccurredAt: at,
			ClientID:   "client-before",
			SessionID:  sessionID,
			RelayID:    relayID,
		}}
	}
	heartbeatAt := now.Add(time.Minute)
	heartbeat := func(sessionID string) TelemetryRecord {
		record := relayHeartbeatRecord(heartbeatAt, after.ID, sessionID)
		record.Event.ClientID = "client-after"
		return record
	}
	endedAt := now.Add(30 * time.Second)

	recordAndFlushRelayTelemetry(t, newerStore, heartbeatAt, heartbeat("with-relay"), heartbeat("without-relay"))
	recordAndFlushRelayTelemetry(t, olderStore, heartbeatAt,
		terminal(endedAt, "connection_ended", "with-relay", before.ID),
		terminal(endedAt, "tunnel_stopped", "without-relay", ""))

	for _, sessionID := range []string{"with-relay", "without-relay"} {
		clientID, relayID, lastHeartbeatAt, terminalAt := postgresRelaySession(t, newerStore, sessionID)
		if terminalAt != nil {
			t.Fatalf("%s: terminal = %s, want none: an earlier terminal event ended a session with a later heartbeat", sessionID, terminalAt)
		}
		if relayID != after.ID || clientID != "client-after" || !lastHeartbeatAt.Equal(heartbeatAt) {
			t.Fatalf("%s: relay %s client %s heartbeat %s, want the heartbeat's relay %s client client-after at %s",
				sessionID, relayID, clientID, lastHeartbeatAt, after.ID, heartbeatAt)
		}
	}
	snapshots, _, err := newerStore.metricSnapshots(context.Background(), heartbeatAt)
	if err != nil {
		t.Fatalf("metric snapshots: %v", err)
	}
	if snapshots[after.ID].ActiveSessions != 2 || snapshots[before.ID].ActiveSessions != 0 {
		t.Fatalf("active sessions: after = %d, before = %d, want 2 and 0",
			snapshots[after.ID].ActiveSessions, snapshots[before.ID].ActiveSessions)
	}

	// A terminal event at or after the latest heartbeat still ends the session.
	recordAndFlushRelayTelemetry(t, olderStore, heartbeatAt,
		terminal(heartbeatAt, "connection_ended", "with-relay", before.ID),
		terminal(heartbeatAt.Add(time.Second), "tunnel_stopped", "without-relay", ""))
	for sessionID, want := range map[string]time.Time{"with-relay": heartbeatAt, "without-relay": heartbeatAt.Add(time.Second)} {
		if _, _, _, terminalAt := postgresRelaySession(t, newerStore, sessionID); terminalAt == nil || !terminalAt.Equal(want) {
			t.Fatalf("%s: terminal = %v, want %s", sessionID, terminalAt, want)
		}
	}
}

// TestPostgresStoreDelayedTerminalKeepsLaterTerminal pins a terminal event
// written after a later one for the same session: the session keeps the
// later event's time and, when the delayed event names a relay, its own relay
// and client.
func TestPostgresStoreDelayedTerminalKeepsLaterTerminal(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	newerStore := newTestPostgresStore(t)
	olderStore := newTestPostgresStore(t)
	earlier := registerPostgresRelayForRanking(t, newerStore, now, "earlier-end.example.com", 8, 20)
	later := registerPostgresRelayForRanking(t, newerStore, now, "later-end.example.com", 8, 20)

	terminal := func(at time.Time, eventName, sessionID, clientID, relayID string) TelemetryRecord {
		return TelemetryRecord{ReceivedAt: at, Event: TelemetryEvent{
			EventID:    eventName + "-" + sessionID + "-" + at.Format("150405"),
			Event:      eventName,
			OccurredAt: at,
			ClientID:   clientID,
			SessionID:  sessionID,
			RelayID:    relayID,
		}}
	}
	// Each session's last heartbeat precedes both terminal events, so only
	// the order of the two terminal events is in question.
	heartbeat := func(sessionID string) TelemetryRecord {
		record := relayHeartbeatRecord(now, later.ID, sessionID)
		record.Event.ClientID = "client-later"
		return record
	}
	laterAt := now.Add(time.Minute)
	earlierAt := now.Add(30 * time.Second)

	recordAndFlushRelayTelemetry(t, newerStore, laterAt,
		heartbeat("with-relay"), heartbeat("without-relay"),
		terminal(laterAt, "connection_ended", "with-relay", "client-later", later.ID),
		terminal(laterAt, "tunnel_stopped", "without-relay", "client-later", ""))
	recordAndFlushRelayTelemetry(t, olderStore, laterAt,
		terminal(earlierAt, "connection_failed", "with-relay", "client-earlier", earlier.ID),
		terminal(earlierAt, "tunnel_stopped", "without-relay", "client-earlier", ""))

	for _, sessionID := range []string{"with-relay", "without-relay"} {
		clientID, relayID, _, terminalAt := postgresRelaySession(t, newerStore, sessionID)
		if terminalAt == nil || !terminalAt.Equal(laterAt) {
			t.Fatalf("%s: terminal = %v, want the later event's %s", sessionID, terminalAt, laterAt)
		}
		if relayID != later.ID || clientID != "client-later" {
			t.Fatalf("%s: relay %s client %s, want the later event's relay %s client client-later", sessionID, relayID, clientID, later.ID)
		}
	}
}

// TestRelayTelemetryBufferIsBounded pins the cap on writes buffered while
// Postgres is away: the oldest go first. It needs no database, since an
// upload never touches one.
func TestRelayTelemetryBufferIsBounded(t *testing.T) {
	store := &PostgresStore{}
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	records := make([]TelemetryRecord, 0, maxPendingRelayTelemetry+3)
	for i := range maxPendingRelayTelemetry + 3 {
		records = append(records, relayHeartbeatRecord(now, "relay_bound", fmt.Sprintf("session-%d", i)))
	}
	if err := store.RecordRelayTelemetry(context.Background(), records, now); err != nil {
		t.Fatalf("record relay telemetry: %v", err)
	}
	if got := len(store.pendingTelemetry); got != maxPendingRelayTelemetry {
		t.Fatalf("buffered statements = %d, want the cap %d", got, maxPendingRelayTelemetry)
	}
	if got := store.pendingTelemetry[0].args[0]; got != "session-3" {
		t.Fatalf("oldest buffered session = %v, want session-3", got)
	}

	// Each further upload at the cap drops only as many as it adds.
	for i := range 3 {
		late := relayHeartbeatRecord(now, "relay_bound", fmt.Sprintf("late-%d", i))
		if err := store.RecordRelayTelemetry(context.Background(), []TelemetryRecord{late}, now); err != nil {
			t.Fatalf("record relay telemetry: %v", err)
		}
	}
	pending := store.pendingTelemetry
	if len(pending) != maxPendingRelayTelemetry {
		t.Fatalf("buffered statements = %d after more uploads, want the cap %d", len(pending), maxPendingRelayTelemetry)
	}
	if first, last := pending[0].args[0], pending[len(pending)-1].args[0]; first != "session-6" || last != "late-2" {
		t.Fatalf("buffer runs from %v to %v, want session-6 to late-2", first, last)
	}
}

func relayHeartbeatRecord(at time.Time, relayID, sessionID string) TelemetryRecord {
	return TelemetryRecord{ReceivedAt: at, Event: TelemetryEvent{
		EventID:    "heartbeat-" + sessionID,
		Event:      "session_heartbeat",
		OccurredAt: at,
		ClientID:   "client",
		SessionID:  sessionID,
		RelayID:    relayID,
	}}
}

func pendingPostgresRelayTelemetry(store *PostgresStore) int {
	store.telemetryMu.Lock()
	defer store.telemetryMu.Unlock()
	return len(store.pendingTelemetry)
}

// TestPostgresStoreSessionPruneIsBatched pins the cap on one pass: a backlog
// larger than relaySessionPruneBatch drains over successive prunes.
func TestPostgresStoreSessionPruneIsBatched(t *testing.T) {
	store := newTestPostgresStore(t)
	previous := relaySessionPruneBatch
	relaySessionPruneBatch = 2
	t.Cleanup(func() { relaySessionPruneBatch = previous })

	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	relayDesc := registerPostgresRelayForRanking(t, store, now, "backlog.example.com", 8, 20)
	for i := range 5 {
		if err := store.RecordRelayTelemetry(context.Background(), []TelemetryRecord{{
			ReceivedAt: now,
			Event: TelemetryEvent{
				EventID:    fmt.Sprintf("backlog-heartbeat-%d", i),
				Event:      "session_heartbeat",
				OccurredAt: now,
				ClientID:   "client",
				SessionID:  fmt.Sprintf("backlog-%d", i),
				RelayID:    relayDesc.ID,
			},
		}}, now); err != nil {
			t.Fatalf("record relay telemetry: %v", err)
		}
	}
	flushPostgresRelayTelemetry(t, store)

	for _, want := range []int{3, 1, 0} {
		if _, err := store.Prune(now.Add(31 * time.Minute)); err != nil {
			t.Fatalf("prune: %v", err)
		}
		if got := len(postgresRelaySessionIDs(t, store)); got != want {
			t.Fatalf("sessions after prune = %d, want %d", got, want)
		}
	}
}

// TestPostgresStoreSchemaAddsSourceKey pins the upgrade from a broker that did
// not record sources: its sessions count as one source's until each one's next
// heartbeat.
func TestPostgresStoreSchemaAddsSourceKey(t *testing.T) {
	store := newTestPostgresStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	if _, err := store.pool.Exec(ctx, `ALTER TABLE relay_sessions DROP COLUMN source_key`); err != nil {
		t.Fatalf("restore legacy table: %v", err)
	}
	const sessions = rankingMaxSourceSessions + 3
	var heartbeats []TelemetryRecord
	for i := range sessions {
		heartbeat := relayHeartbeatRecord(now.Add(time.Minute), "relay_a", fmt.Sprintf("session-%d", i))
		heartbeat.SourceIP = fmt.Sprintf("203.0.113.%d", i)
		heartbeats = append(heartbeats, heartbeat)
		if _, err := store.pool.Exec(ctx, `
			INSERT INTO relay_sessions (session_id, client_id, relay_id, last_heartbeat_at, updated_at)
			VALUES ($1, 'client', 'relay_a', $2, $2)
		`, heartbeat.Event.SessionID, now); err != nil {
			t.Fatalf("insert legacy session: %v", err)
		}
	}
	if err := store.migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	wantActive := func(at time.Time, want int) {
		t.Helper()
		snapshots, _, err := store.metricSnapshots(ctx, at)
		if err != nil {
			t.Fatalf("metric snapshots: %v", err)
		}
		if got := snapshots["relay_a"].ActiveSessions; got != want {
			t.Fatalf("active sessions = %d, want %d", got, want)
		}
	}
	wantActive(now, rankingMaxSourceSessions)
	recordAndFlushRelayTelemetry(t, store, now.Add(time.Minute), heartbeats...)
	wantActive(now.Add(time.Minute), sessions)
}

// TestPostgresStoreSchemaDropsRelaySessionsIndex pins the upgrade from a
// database an earlier broker created: the schema bootstrap removes the index
// on relay_sessions (relay_id, last_heartbeat_at) and never recreates it.
func TestPostgresStoreSchemaDropsRelaySessionsIndex(t *testing.T) {
	store := newTestPostgresStore(t)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `CREATE INDEX relay_sessions_active_by_relay_idx
		ON relay_sessions (relay_id, last_heartbeat_at DESC) WHERE terminal_at IS NULL`); err != nil {
		t.Fatalf("create legacy index: %v", err)
	}
	if err := store.migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	rows, err := store.pool.Query(ctx, `SELECT indexname FROM pg_indexes WHERE tablename = 'relay_sessions' ORDER BY indexname`)
	if err != nil {
		t.Fatalf("list relay_sessions indexes: %v", err)
	}
	indexes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("scan relay_sessions indexes: %v", err)
	}
	if want := []string{"relay_sessions_pkey"}; !slices.Equal(indexes, want) {
		t.Fatalf("relay_sessions indexes = %v, want %v", indexes, want)
	}
}

// The schema retires the first lease sync protocol's lease_capable column:
// a registration recorded under it (lease_capable set, no lease_sync) ends up
// without the capability and without its lease token, so its relay cannot
// poll, is handed no leases, and fails its next heartbeat — which makes it
// register again (and an old relay drain its leases). So does an
// identity-bearing registration recorded without a capability, which may be
// a lease_sync relay the older broker registered: it gets to negotiate. An
// identityless registration keeps heartbeating. A second migration changes
// nothing.
func TestPostgresStoreSchemaRetiresLeaseCapableColumn(t *testing.T) {
	store := newTestPostgresStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	desc := registerLeaseRelay(t, store, 'R', "r.example.com", now)
	plain, err := store.Register(signedIdentityRequest(t, identitySeed('S'), func(r *relay.RegisterRequest) { r.PublicHost = "s.example.com" }, now), now, 3*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	identityless, err := store.Register(validRegisterRequest(), now, 3*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `ALTER TABLE relay_descriptors ADD COLUMN lease_capable boolean NOT NULL DEFAULT false`); err != nil {
		t.Fatalf("restore the retired column: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE relay_descriptors SET lease_capable = true, lease_sync = 0 WHERE id = $1`, desc.ID); err != nil {
		t.Fatalf("model a registration recorded under the retired protocol: %v", err)
	}
	if err := store.migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := store.migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if _, err := store.Heartbeat(desc.ID, desc.LeaseToken, volunteerAuth, "", now.Add(time.Second), 3*time.Minute); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("heartbeat of a retired-protocol registration: %v, want ErrRelayNotFound", err)
	}
	if _, err := store.Heartbeat(plain.ID, plain.LeaseToken, volunteerAuth, "", now.Add(time.Second), 3*time.Minute); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("heartbeat of an identity-bearing registration without a capability: %v, want ErrRelayNotFound", err)
	}
	if _, err := store.Heartbeat(identityless.ID, "", volunteerAuth, "", now.Add(time.Second), 3*time.Minute); err != nil {
		t.Fatalf("heartbeat of an identityless registration: %v", err)
	}
	var columns int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'relay_descriptors' AND column_name = 'lease_capable'`).Scan(&columns); err != nil || columns != 0 {
		t.Fatalf("lease_capable columns after migrate = %d, %v", columns, err)
	}
	if _, err := store.RelayLeaseRevision(ctx, desc.ID, desc.LeaseToken); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("a retired-protocol registration polled: %v", err)
	}
	listed, err := store.List(now, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range listed {
		if d.ID == desc.ID && d.LeaseCapable {
			t.Fatal("a retired-protocol registration is still lease-capable")
		}
	}
	again := registerLeaseRelay(t, store, 'R', "r.example.com", now.Add(time.Second))
	if _, err := store.RelayLeaseRevision(ctx, again.ID, again.LeaseToken); err != nil {
		t.Fatalf("re-registration with lease_sync: %v", err)
	}
}

// simulateLegacyBroker applies, to the rows named, the writes a broker that
// predates lease_sync makes (checked against broker-v0.19.0): its schema
// re-creates lease_capable, and its registration upsert mints a new lease
// token and sets lease_capable from the request's access_leases flag while
// leaving lease_sync, a column it does not know, as it was.
func simulateLegacyBroker(t *testing.T, store *PostgresStore, reRegistrations map[string]bool) map[string]string {
	t.Helper()
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `ALTER TABLE relay_descriptors ADD COLUMN IF NOT EXISTS lease_capable boolean NOT NULL DEFAULT false`); err != nil {
		t.Fatalf("legacy schema: %v", err)
	}
	tokens := make(map[string]string, len(reRegistrations))
	for id, accessLeases := range reRegistrations {
		token := "lease_legacy_" + id
		if _, err := store.pool.Exec(ctx, `UPDATE relay_descriptors SET lease_token = $2, lease_capable = $3 WHERE id = $1`, id, token, accessLeases); err != nil {
			t.Fatalf("legacy re-registration of %s: %v", id, err)
		}
		tokens[id] = token
	}
	return tokens
}

// A rollback to a broker that predates lease_sync and a re-upgrade: the
// legacy broker re-registers a lease_sync relay (keeping its stale lease_sync)
// and a relay that declared the retired flag, and registers a lease_sync
// relay fresh — a row it inserts without lease_sync, so the row looks like one
// that never had a capability. The re-upgrade's migration resets every
// identity-bearing direct registration, so none of them can heartbeat, poll,
// or be handed leases on what the legacy broker recorded; each renegotiates
// by registering again, and only those declaring lease_sync get the
// capability back. An identityless registration keeps heartbeating, and a
// restart with no rollback in between changes nothing.
func TestPostgresStoreReUpgradeAfterRollbackRenegotiatesLeaseSync(t *testing.T) {
	store := newTestPostgresStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	v2 := registerLeaseRelay(t, store, 'T', "t.example.com", now)
	v1, err := store.Register(signedIdentityRequest(t, identitySeed('U'), func(r *relay.RegisterRequest) { r.PublicHost = "u.example.com" }, now), now, 3*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	identityless, err := store.Register(validRegisterRequest(), now, 3*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// A restart with no legacy broker in between keeps every registration.
	if err := store.migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := store.Heartbeat(v2.ID, v2.LeaseToken, volunteerAuth, "", now.Add(time.Second), 3*time.Minute); err != nil {
		t.Fatalf("heartbeat after a plain restart: %v", err)
	}
	if _, err := store.RelayLeaseRevision(ctx, v2.ID, v2.LeaseToken); err != nil {
		t.Fatalf("lease sync after a plain restart: %v", err)
	}

	// Rollback: the legacy broker re-registers the lease_sync relay (which
	// sends no access_leases) and the retired-flag relay (which does), and
	// registers another lease_sync relay fresh: no capability recorded, and
	// lease_sync at its default.
	legacyTokens := simulateLegacyBroker(t, store, map[string]bool{v2.ID: false, v1.ID: true})
	fresh, err := store.Register(signedIdentityRequest(t, identitySeed('W'), func(r *relay.RegisterRequest) { r.PublicHost = "w.example.com" }, now), now, 3*time.Minute)
	if err != nil || fresh.LeaseCapable {
		t.Fatalf("fresh legacy registration: capable %v, %v", fresh.LeaseCapable, err)
	}
	legacyTokens[fresh.ID] = fresh.LeaseToken
	var staleSync int
	if err := store.pool.QueryRow(ctx, `SELECT lease_sync FROM relay_descriptors WHERE id = $1`, v2.ID).Scan(&staleSync); err != nil || staleSync != relay.LeaseSyncVersion {
		t.Fatalf("the simulated legacy re-registration did not leave lease_sync stale: %d, %v", staleSync, err)
	}

	// Re-upgrade.
	if err := store.migrate(ctx); err != nil {
		t.Fatalf("re-upgrade migrate: %v", err)
	}
	at := now.Add(2 * time.Second)
	for _, desc := range []relay.Descriptor{v2, v1, fresh} {
		token := legacyTokens[desc.ID]
		if _, err := store.Heartbeat(desc.ID, token, volunteerAuth, "", at, 3*time.Minute); !errors.Is(err, ErrRelayNotFound) {
			t.Fatalf("%s heartbeat on the legacy broker's token: %v, want ErrRelayNotFound", desc.ID, err)
		}
		if _, err := store.RelayLeaseRevision(ctx, desc.ID, token); !errors.Is(err, ErrRelayNotFound) {
			t.Fatalf("%s polled on the legacy broker's token: %v", desc.ID, err)
		}
	}
	listed, err := store.List(at, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range listed {
		if d.LeaseCapable {
			t.Fatalf("%s is lease-capable on a registration the legacy broker recorded", d.ID)
		}
	}
	if _, err := store.Heartbeat(identityless.ID, "", volunteerAuth, "", at, 3*time.Minute); err != nil {
		t.Fatalf("heartbeat of an identityless registration: %v", err)
	}

	// Renegotiation: each relay registers again with what it speaks.
	renewed := registerLeaseRelay(t, store, 'T', "t.example.com", at)
	if renewedFresh := registerLeaseRelay(t, store, 'W', "w.example.com", at); !renewedFresh.LeaseCapable {
		t.Fatal("the freshly registered lease_sync relay did not get the capability back")
	}
	if _, err := store.RelayLeaseChanges(ctx, renewed.ID, renewed.LeaseToken, -1, 10, at); err != nil {
		t.Fatalf("lease sync after renegotiation: %v", err)
	}
	if applied, _ := store.AppliedLeaseRevisions(ctx, []string{renewed.ID}); applied[renewed.ID] != 0 {
		t.Fatalf("applied after renegotiation = %d, want 0", applied[renewed.ID])
	}
	retired, err := store.Register(signedIdentityRequest(t, identitySeed('U'), func(r *relay.RegisterRequest) { r.PublicHost = "u.example.com" }, at), at, 3*time.Minute)
	if err != nil || retired.LeaseCapable {
		t.Fatalf("retired-flag relay after renegotiation: capable %v, %v", retired.LeaseCapable, err)
	}
	// A further restart keeps the renegotiated capability.
	if err := store.migrate(ctx); err != nil {
		t.Fatalf("migrate after renegotiation: %v", err)
	}
	if _, err := store.Heartbeat(renewed.ID, renewed.LeaseToken, volunteerAuth, "", at.Add(time.Second), 3*time.Minute); err != nil {
		t.Fatalf("heartbeat after renegotiation and restart: %v", err)
	}
	if _, err := store.RelayLeaseRevision(ctx, renewed.ID, renewed.LeaseToken); err != nil {
		t.Fatalf("lease sync after renegotiation and restart: %v", err)
	}
}

func TestPostgresStoreDuplicateEndpointReplacesOldDescriptor(t *testing.T) {
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)

	first, err := store.Register(validRegisterRequest(), now, time.Minute)
	if err != nil {
		t.Fatalf("register first relay: %v", err)
	}
	req := validRegisterRequest()
	req.ClientID = "1b5cceef-64f2-462b-b729-b89c3a63e6e2"
	second, err := store.Register(req, now.Add(time.Second), time.Minute)
	if err != nil {
		t.Fatalf("register replacement relay: %v", err)
	}
	if first.ID == second.ID {
		t.Fatal("expected replacement to receive a new relay ID")
	}
	if _, err := store.Heartbeat(first.ID, first.LeaseToken, volunteerAuth, "", now.Add(2*time.Second), time.Minute); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("expected old relay ID to be forgotten, got %v", err)
	}
	listed, err := store.List(now.Add(2*time.Second), 10)
	if err != nil {
		t.Fatalf("list replacement relay: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != second.ID || listed[0].ClientID != req.ClientID {
		t.Fatalf("unexpected replacement list: %+v", listed)
	}
}

func TestPostgresStoreRankingUsesSharedMetrics(t *testing.T) {
	pinRankingOrder(t)
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	storeA := newTestPostgresStore(t)
	storeB := newTestPostgresStore(t)
	crowded := registerPostgresRelayForRanking(t, storeA, now, "crowded.example.com", 1, 20)
	open := registerPostgresRelayForRanking(t, storeA, now.Add(time.Second), "open.example.com", 8, 20)

	if err := storeB.RecordRelayTelemetry(context.Background(), []TelemetryRecord{{
		ReceivedAt: now.Add(10 * time.Second),
		Event: TelemetryEvent{
			EventID:    "postgres-heartbeat-1",
			Event:      "session_heartbeat",
			OccurredAt: now.Add(10 * time.Second),
			ClientID:   "client-1",
			SessionID:  "session-1",
			RelayID:    crowded.ID,
		},
	}}, now.Add(10*time.Second)); err != nil {
		t.Fatalf("record shared metrics: %v", err)
	}
	flushPostgresRelayTelemetry(t, storeB)
	listed, err := storeA.List(now.Add(20*time.Second), 10)
	if err != nil {
		t.Fatalf("list ranked relays: %v", err)
	}
	if len(listed) < 2 || listed[0].ID != open.ID {
		t.Fatalf("expected open relay first from shared metrics, got %+v", listed)
	}
}

func TestPostgresStoreGeoSurvivesReRegistration(t *testing.T) {
	now := time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)

	desc, err := store.Register(validRegisterRequest(), now, time.Minute)
	if err != nil {
		t.Fatalf("register relay: %v", err)
	}
	geo := RelayGeo{GeoLocation: relay.GeoLocation{City: "Tokyo", Country: "Japan", CountryCode: "JP"}, Network: "AS64500 Example Hosting"}
	if err := store.UpdateGeo(desc.ID, desc.LeaseToken, geo); err != nil {
		t.Fatalf("update geo: %v", err)
	}
	listed, err := store.List(now.Add(time.Second), 10)
	if err != nil {
		t.Fatalf("list relays: %v", err)
	}
	if len(listed) != 1 || relayGeoOf(listed[0]) != geo {
		t.Fatalf("expected listed relay to carry geo, got %+v", listed)
	}

	// Re-registering the same host:port must keep the resolved location.
	replacement, err := store.Register(validRegisterRequest(), now.Add(2*time.Second), time.Minute)
	if err != nil {
		t.Fatalf("re-register relay: %v", err)
	}
	if relayGeoOf(replacement) != geo {
		t.Fatalf("expected re-registered relay to keep geo, got %+v", replacement.GeoLocation)
	}

	if err := store.UpdateGeo("relay_missing", "", geo); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("expected ErrRelayNotFound for unknown relay, got %v", err)
	}
}

func TestPostgresStoreExitHostChangeClearsGeo(t *testing.T) {
	now := time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)

	req := validRegisterRequest()
	req.Transport = relay.TransportTunnel
	req.ExitHost = "198.51.100.7"
	desc, err := store.Register(req, now, time.Minute)
	if err != nil {
		t.Fatalf("register tunnel relay: %v", err)
	}
	if desc.ExitHost != "198.51.100.7" {
		t.Fatalf("expected stored exit host, got %q", desc.ExitHost)
	}
	geo := RelayGeo{GeoLocation: relay.GeoLocation{City: "Tehran", Country: "Iran", CountryCode: "IR"}, Network: "AS64500 Example Hosting"}
	if err := store.UpdateGeo(desc.ID, desc.LeaseToken, geo); err != nil {
		t.Fatalf("update geo: %v", err)
	}

	// Same hub endpoint, same exit host: the location sticks.
	sameExit, err := store.Register(req, now.Add(time.Second), time.Minute)
	if err != nil {
		t.Fatalf("re-register same exit: %v", err)
	}
	if relayGeoOf(sameExit) != geo {
		t.Fatalf("expected geo to survive same-exit re-registration, got %+v", sameExit.GeoLocation)
	}

	// Same hub endpoint reused by a different relay: stale location cleared.
	req.ExitHost = "198.51.100.99"
	newExit, err := store.Register(req, now.Add(2*time.Second), time.Minute)
	if err != nil {
		t.Fatalf("re-register new exit: %v", err)
	}
	if relayGeoOf(newExit) != (RelayGeo{}) {
		t.Fatalf("expected geo cleared after exit host change, got %+v", newExit.GeoLocation)
	}
	if newExit.ExitHost != "198.51.100.99" {
		t.Fatalf("expected updated exit host, got %q", newExit.ExitHost)
	}
}

func newTestPostgresStore(t *testing.T) *PostgresStore {
	t.Helper()
	store := newTestPostgresStoreWithoutCleanup(t)
	cleanupPostgresStore(t, store)
	t.Cleanup(func() {
		cleanupPostgresStore(t, store)
		store.Close()
	})
	return store
}

func newTestPostgresStoreWithoutCleanup(t *testing.T) *PostgresStore {
	t.Helper()
	databaseURL := os.Getenv("OPENRUNG_TEST_POSTGRES_URL")
	if databaseURL == "" {
		t.Skip("OPENRUNG_TEST_POSTGRES_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, err := NewPostgresStore(ctx, databaseURL)
	if err != nil {
		t.Fatalf("open postgres store: %v", err)
	}
	// The lease expiry index builds in the background; wait for it so no test
	// truncates or inspects the table mid-build.
	select {
	case <-store.leaseIndexDone:
	case <-time.After(30 * time.Second):
		t.Fatal("lease expiry index build did not finish")
	}
	return store
}

// flushPostgresRelayTelemetry writes the store's buffered relay session and
// metric statements, which otherwise wait for the flush loop.
func flushPostgresRelayTelemetry(t *testing.T, store *PostgresStore) {
	t.Helper()
	if err := store.flushRelayTelemetry(); err != nil {
		t.Fatalf("flush relay telemetry: %v", err)
	}
}

func cleanupPostgresStore(t *testing.T, store *PostgresStore) {
	t.Helper()
	if _, err := store.pool.Exec(context.Background(), `TRUNCATE relay_metrics, relay_sessions, relay_descriptors, relay_ranking_weights, access_leases, relay_lease_state, users, user_enrollment_counters`); err != nil {
		t.Fatalf("cleanup postgres store: %v", err)
	}
}

func registerPostgresRelayForRanking(t *testing.T, store *PostgresStore, now time.Time, host string, maxSessions, maxMbps int) relay.Descriptor {
	t.Helper()
	req := validRegisterRequest()
	req.PublicHost = host
	req.MaxSessions = maxSessions
	req.MaxMbps = maxMbps
	desc, err := store.Register(req, now, time.Minute)
	if err != nil {
		t.Fatalf("register relay: %v", err)
	}
	return desc
}

func TestPostgresStoreRoundTripsNodeClass(t *testing.T) {
	now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)

	req := validRegisterRequest()
	req.NodeClass = relay.NodeClassFoundation
	desc, err := store.Register(req, now, time.Minute)
	if err != nil {
		t.Fatalf("register foundation relay: %v", err)
	}
	if desc.NodeClass != relay.NodeClassFoundation {
		t.Fatalf("registered node_class = %q, want %q", desc.NodeClass, relay.NodeClassFoundation)
	}

	listed, err := store.List(now.Add(time.Second), 10)
	if err != nil {
		t.Fatalf("list relays: %v", err)
	}
	if len(listed) != 1 || listed[0].NodeClass != relay.NodeClassFoundation {
		t.Fatalf("listed node_class not preserved: %+v", listed)
	}
	classes, err := store.RelayNodeClasses(context.Background(), []string{desc.ID, "relay_missing"}, now.Add(time.Second))
	if err != nil {
		t.Fatalf("resolve relay node classes: %v", err)
	}
	if len(classes) != 1 || classes[desc.ID] != relay.NodeClassFoundation {
		t.Fatalf("resolved relay node classes = %+v, want only foundation relay", classes)
	}
	expiredClasses, err := store.RelayNodeClasses(context.Background(), []string{desc.ID}, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("resolve expired relay node class: %v", err)
	}
	if len(expiredClasses) != 0 {
		t.Fatalf("expired relay still resolved a node class: %+v", expiredClasses)
	}

	// A volunteer-class relay registration at a DIFFERENT endpoint round-trips
	// with node_class=volunteer. (A registration at the SAME endpoint is refused
	// by the foundation guard; see TestPostgresStoreRegisterGuardsFoundationEndpoint.)
	vol := validRegisterRequest()
	vol.PublicHost = "2001:db8::abcd"
	volDesc, err := store.Register(vol, now.Add(2*time.Second), time.Minute)
	if err != nil {
		t.Fatalf("register volunteer-class relay: %v", err)
	}
	if volDesc.NodeClass != relay.NodeClassVolunteer {
		t.Fatalf("volunteer-class node_class = %q, want %q", volDesc.NodeClass, relay.NodeClassVolunteer)
	}
}

func TestPostgresStoreHeartbeatGuardsFoundationLease(t *testing.T) {
	now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)

	req := validRegisterRequest()
	req.NodeClass = relay.NodeClassFoundation
	desc, err := store.Register(req, now, time.Minute)
	if err != nil {
		t.Fatalf("register foundation relay: %v", err)
	}

	if _, err := store.Heartbeat(desc.ID, desc.LeaseToken, volunteerAuth, "", now.Add(time.Second), time.Minute); !errors.Is(err, ErrNodeClassForbidden) {
		t.Fatalf("volunteer-class credential heartbeat of foundation relay: err = %v, want ErrNodeClassForbidden", err)
	}
	// The refused heartbeat must not have extended the lease: past the
	// original TTL the relay is gone.
	if listed, err := store.List(now.Add(2*time.Minute), 10); err != nil || len(listed) != 0 {
		t.Fatalf("foundation relay lease was extended by refused heartbeat: %+v %v", listed, err)
	}

	updated, err := store.Heartbeat(desc.ID, desc.LeaseToken, foundationAuth, "", now.Add(30*time.Second), time.Minute)
	if err != nil {
		t.Fatalf("foundation-credential heartbeat: %v", err)
	}
	if updated.NodeClass != relay.NodeClassFoundation {
		t.Fatalf("heartbeat descriptor node_class = %q, want %q", updated.NodeClass, relay.NodeClassFoundation)
	}

	if _, err := store.Heartbeat("relay_missing", "", foundationAuth, "", now, time.Minute); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("missing relay: err = %v, want ErrRelayNotFound", err)
	}
}

func TestPostgresStoreRegisterGuardsFoundationEndpoint(t *testing.T) {
	now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)

	foundation := validRegisterRequest()
	foundation.NodeClass = relay.NodeClassFoundation
	foundation.RealityPublicKey = "foundation-key"
	original, err := store.Register(foundation, now, time.Minute)
	if err != nil {
		t.Fatalf("register foundation relay: %v", err)
	}

	// Anonymous/volunteer-class registration at the same host:port must be
	// refused, not overwrite the foundation descriptor.
	attacker := validRegisterRequest() // same public_host:public_port
	attacker.RealityPublicKey = "attacker-key"
	if _, err := store.Register(attacker, now.Add(time.Second), time.Minute); !errors.Is(err, ErrNodeClassForbidden) {
		t.Fatalf("attacker overwrite: err = %v, want ErrNodeClassForbidden", err)
	}

	listed, err := store.List(now.Add(2*time.Second), 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("expected exactly the foundation relay, got %d: %+v", len(listed), listed)
	}
	got := listed[0]
	if got.ID != original.ID || got.NodeClass != relay.NodeClassFoundation || got.RealityPublicKey != "foundation-key" {
		t.Fatalf("foundation descriptor was disturbed: %+v", got)
	}

	// The foundation operator can still refresh its own endpoint with a
	// foundation-class registration.
	refreshed, err := store.Register(foundation, now.Add(3*time.Second), time.Minute)
	if err != nil {
		t.Fatalf("foundation refresh: %v", err)
	}
	if refreshed.NodeClass != relay.NodeClassFoundation {
		t.Fatalf("refresh node_class = %q, want foundation", refreshed.NodeClass)
	}
}

// An expired-but-unpruned foundation row must not block a fresh registration
// at the same endpoint: the postgres guard checks liveness, matching the
// in-memory store (parity for the "live foundation endpoint" contract).
func TestPostgresStoreExpiredFoundationEndpointIsReclaimable(t *testing.T) {
	now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)

	foundation := validRegisterRequest()
	foundation.NodeClass = relay.NodeClassFoundation
	if _, err := store.Register(foundation, now, time.Minute); err != nil {
		t.Fatalf("register foundation relay: %v", err)
	}

	// A live foundation row still blocks a volunteer-class relay takeover.
	vol := validRegisterRequest()
	if _, err := store.Register(vol, now.Add(30*time.Second), time.Minute); !errors.Is(err, ErrNodeClassForbidden) {
		t.Fatalf("live foundation endpoint: err = %v, want ErrNodeClassForbidden", err)
	}

	// Past the foundation lease (but before any prune), the same volunteer-class
	// relay registration succeeds and reclaims the endpoint as that class.
	reclaimed, err := store.Register(vol, now.Add(2*time.Minute), time.Minute)
	if err != nil {
		t.Fatalf("reclaim expired foundation endpoint: %v", err)
	}
	if reclaimed.NodeClass != relay.NodeClassVolunteer {
		t.Fatalf("reclaimed node_class = %q, want %q", reclaimed.NodeClass, relay.NodeClassVolunteer)
	}
}

func TestPostgresStoreRankingIgnoresSpeedTests(t *testing.T) {
	now := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)
	if err := store.RecordRelayTelemetry(context.Background(), []TelemetryRecord{{ReceivedAt: now, Event: TelemetryEvent{
		EventID:      "speed-ignored",
		Event:        "speed_test_completed",
		OccurredAt:   now,
		RelayID:      "relay_speed",
		Measurements: map[string]int64{"download_mbps_milli": 20_000, "time_to_first_byte_ms": 120},
	}}}, now); err != nil {
		t.Fatalf("record telemetry: %v", err)
	}
	flushPostgresRelayTelemetry(t, store)
	snapshots, _, err := store.metricSnapshots(context.Background(), now.Add(time.Minute))
	if err != nil {
		t.Fatalf("metric snapshots: %v", err)
	}
	if len(snapshots) != 0 {
		t.Fatalf("speed test produced ranking inputs: %+v", snapshots)
	}
}

func TestPostgresStoreMetricSnapshotsUseLatencyMedians(t *testing.T) {
	now := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	store := newTestPostgresStore(t)
	if err := store.RecordRelayTelemetry(context.Background(), latencyMedianEvents("relay_median", now), now); err != nil {
		t.Fatalf("record telemetry: %v", err)
	}
	flushPostgresRelayTelemetry(t, store)
	snapshots, _, err := store.metricSnapshots(context.Background(), now.Add(time.Minute))
	if err != nil {
		t.Fatalf("metric snapshots: %v", err)
	}
	assertLatencyMedians(t, snapshots["relay_median"])
}
