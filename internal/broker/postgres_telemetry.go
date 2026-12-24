package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// postgresTelemetryFlushThreshold flushes the write buffer as soon as it
	// holds one full HTTP batch, so the 5s ticker only has to sweep up the
	// trickle of single records (e.g. client_seen pings from relay-list polls).
	postgresTelemetryFlushThreshold = maxTelemetryEvents

	// postgresTelemetryInsertChunk bounds the rows per multi-row INSERT; at 9
	// parameters per row this stays far below Postgres's 65535-parameter cap.
	postgresTelemetryInsertChunk = 500

	// maxTelemetryPendingBytes bounds records buffered while Postgres is
	// unreachable or a flush is waiting for it; the oldest unwritten records
	// are dropped beyond it.
	maxTelemetryPendingBytes = 16 << 20

	postgresTelemetryFlushTimeout = 15 * time.Second
	postgresTelemetryQueryTimeout = 30 * time.Second

	// postgresTelemetryLongQueryTimeout is the limit for the dashboard windows
	// longer than telemetryRetention, which read up to a month of sessions. It
	// is well inside the time the broker gives a response (cmd/broker).
	postgresTelemetryLongQueryTimeout = time.Minute

	// postgresTelemetrySessionPruneTimeout bounds each statement that may read
	// all of telemetry_sessions or its archive, which outgrows the
	// request-sized query timeout. Those run off the request path, on the
	// prune's own cadence, so a long deadline costs nothing.
	postgresTelemetrySessionPruneTimeout = 10 * time.Minute

	// telemetryDashboardWorkMem is the per-connection work_mem for the telemetry
	// pool, raised from the 4MB default so the dashboard's aggregation sorts stay
	// in memory instead of spilling to disk (see newPostgresTelemetrySink).
	telemetryDashboardWorkMem = "32MB"

	// telemetryLongWindow is the shortest dashboard window served wholly from
	// the rollup tables. A shorter one (1h) counts its connection events
	// directly, where the rollup's hour-granular edge would be coarse.
	telemetryLongWindow = 24 * time.Hour

	// telemetrySessionHourWindow is the longest dashboard window that finds
	// its sessions through last_seen_hour. A longer one holds so much of
	// telemetry_sessions that it scans the table.
	telemetrySessionHourWindow = 24 * time.Hour

	// telemetryHeartbeatEvent is folded into its session's rollup row at
	// ingestion and never stored as a telemetry_events row (see
	// telemetryRollupInsertStatement).
	telemetryHeartbeatEvent = "session_heartbeat"

	// telemetrySessionHourIndex finds the sessions of a window up to
	// telemetrySessionHourWindow long (see prepareSessionHour for why it is
	// not in the schema).
	telemetrySessionHourIndex = "telemetry_sessions_last_seen_hour_idx"

	// telemetrySessionHourRepairWindow is how far back each start brings
	// last_seen_hour up to date on rows this version did not write. It spans
	// the longest window that uses the column, the receipt bound's extra hour
	// and an hour to spare; a window reaching further back scans the table
	// instead (see sessionHourCovers).
	telemetrySessionHourRepairWindow = telemetrySessionHourWindow + maxTelemetryFutureSkew + time.Hour
	telemetrySessionHourRetry        = time.Minute

	// telemetryRollupRetention is how long the rollup tables outlive the raw
	// events (telemetryRetention), so the long dashboard windows keep counts
	// and trends after the partitions are dropped. Rollup sessions older than
	// telemetryRetention move to telemetry_sessions_archive and keep no
	// IP-level fields (see PruneTelemetry).
	telemetryRollupRetention = 31 * 24 * time.Hour

	// The rollup backfill folds stored events into the rollup tables one
	// received_at hour at a time, backing off on errors.
	telemetryRollupBackfillChunk = time.Hour
	telemetryRollupBackfillRetry = 10 * time.Second

	// maxTelemetrySessionClientIDs caps the distinct client IDs one
	// telemetry_sessions row retains for the headline clients total.
	maxTelemetrySessionClientIDs = 32

	// telemetryPartitionPrefix is the fixed prefix of a daily partition's
	// table name; the suffix is the UTC day as YYYYMMDD. Both creating a
	// partition and finding aged-out ones to drop route through it, so the
	// naming scheme lives in exactly one place.
	telemetryPartitionPrefix = "telemetry_events_"
)

// telemetryRollupBackfillPause separates backfill chunks, and the steps of the
// walk in archiveSessions, so the two production vCPUs keep serving relay polls
// meanwhile. A variable so tests can run both flat out.
var telemetryRollupBackfillPause = 250 * time.Millisecond

// PostgresTelemetrySink drops whole aged-out daily partitions rather than
// pruning on write, so it satisfies TelemetryPruner for the broker's prune loop.
var _ TelemetryPruner = (*PostgresTelemetrySink)(nil)

// The envelope every query filters or sorts on lives in real columns; the
// flexible remainder (attributes, measurements, destination, app identity,
// schema_version) rides in one jsonb payload. Daily partitions on received_at
// make retention a cheap DROP TABLE instead of a bulk DELETE (see
// PruneTelemetry); partitions themselves are created on demand (see
// ensurePartition), since CREATE TABLE cannot be templated here. Indexes are
// defined on the parent so every partition inherits them. Deliberately NO GIN
// index on payload — the production box is small and nothing queries into the
// payload yet.
const postgresTelemetrySchema = `
CREATE TABLE IF NOT EXISTS telemetry_events (
	received_at timestamptz NOT NULL,
	source_ip inet,
	event_id text NOT NULL,
	event text NOT NULL,
	occurred_at timestamptz NOT NULL,
	client_id text NOT NULL,
	session_id text NOT NULL,
	relay_id text,
	relay_node_class text,
	payload jsonb NOT NULL
) PARTITION BY RANGE (received_at);

ALTER TABLE telemetry_events
	ADD COLUMN IF NOT EXISTS relay_node_class text;

CREATE INDEX IF NOT EXISTS telemetry_events_received_at_idx
	ON telemetry_events (received_at);

CREATE INDEX IF NOT EXISTS telemetry_events_session_occurred_idx
	ON telemetry_events (session_id, occurred_at);

-- application_connection events are never stored as telemetry_events rows —
-- only this hourly per-application rollup survives ingestion (see
-- telemetryAppConnectionEvent). It is what the dashboard's top-apps panel
-- reads, and it is tiny: one row per (hour, application) seen. connections is
-- the sum of each event's bounded connection_count (one for legacy events).
CREATE TABLE IF NOT EXISTS telemetry_app_counts (
	hour timestamptz NOT NULL,
	application text NOT NULL,
	connections bigint NOT NULL,
	PRIMARY KEY (hour, application)
);

-- The dashboard rollup (see telemetryRollupStatement): one row per session
-- carrying the sessions CTE's raw accumulation, and hourly event-grain counts
-- keyed by (hour, kind, k1, k2). Both are maintained in the same statement
-- that inserts a batch's events, and backfilled from stored partitions on the
-- first start after their introduction (telemetry_rollup_state tracks it).
-- Every heartbeat updates its telemetry_sessions row, and the lower fillfactor
-- keeps those updates HOT so the table does not bloat. That rules out an index
-- on last_seen_at, which every heartbeat changes. The only secondary index is
-- on last_seen_hour, the UTC hour of last_seen_at, whose value changes once per
-- session per hour (it is built outside this schema, see prepareSessionHour).
-- Short windows find their sessions through it; the 7d window scans the whole
-- table, which holds little else, because older sessions move to the archive
-- below. Rows do not stay in last_seen_at order (space freed in old pages is
-- reused by new sessions), so the BRIN index earlier versions kept on
-- last_seen_at matched most of the table and read it block by block, slower
-- than the sequential scan it replaced; it is dropped below.
CREATE TABLE IF NOT EXISTS telemetry_sessions (
	session_id text PRIMARY KEY,
	client_id text NOT NULL,
	client_ids text[] NOT NULL,
	started_at timestamptz NOT NULL,
	last_occurred_at timestamptz NOT NULL,
	last_seen_at timestamptz NOT NULL,
	-- NULL on rows last written before the column existed.
	last_seen_hour timestamptz,
	relay_id text NOT NULL,
	relay_node_class text NOT NULL,
	operating_system text NOT NULL,
	device_manufacturer text NOT NULL,
	device_model text NOT NULL,
	app_version text NOT NULL,
	country text NOT NULL,
	city text NOT NULL,
	organization text NOT NULL,
	asn text NOT NULL,
	isp text NOT NULL,
	failure_stage text NOT NULL,
	failure_reason text NOT NULL,
	failure_detail text NOT NULL,
	observed_client_ip text NOT NULL,
	reported_client_ip text NOT NULL,
	fallback_source_ip text NOT NULL,
	last_heartbeat_at timestamptz,
	running_duration_ms bigint NOT NULL,
	ended_duration_ms bigint NOT NULL,
	bytes_sent bigint NOT NULL,
	bytes_received bigint NOT NULL,
	attempted boolean NOT NULL,
	succeeded boolean NOT NULL,
	failed boolean NOT NULL,
	terminal boolean NOT NULL,
	-- Per-field (received_at, occurred_at) of the supplying event, which the
	-- incremental merge orders on (see telemetrySessionOrderColumns); NULL
	-- where the value is blank.
	first_seen_at timestamptz NOT NULL,
	first_occurred_at timestamptz NOT NULL,
	relay_at timestamptz,
	relay_occurred_at timestamptz,
	ended_at timestamptz,
	ended_occurred_at timestamptz,
	operating_system_at timestamptz,
	operating_system_occurred_at timestamptz,
	device_manufacturer_at timestamptz,
	device_manufacturer_occurred_at timestamptz,
	device_model_at timestamptz,
	device_model_occurred_at timestamptz,
	app_version_at timestamptz,
	app_version_occurred_at timestamptz,
	country_at timestamptz,
	country_occurred_at timestamptz,
	city_at timestamptz,
	city_occurred_at timestamptz,
	organization_at timestamptz,
	organization_occurred_at timestamptz,
	asn_at timestamptz,
	asn_occurred_at timestamptz,
	isp_at timestamptz,
	isp_occurred_at timestamptz,
	failure_stage_at timestamptz,
	failure_stage_occurred_at timestamptz,
	failure_reason_at timestamptz,
	failure_reason_occurred_at timestamptz,
	failure_detail_at timestamptz,
	failure_detail_occurred_at timestamptz,
	observed_client_ip_at timestamptz,
	observed_client_ip_occurred_at timestamptz,
	reported_client_ip_at timestamptz,
	reported_client_ip_occurred_at timestamptz,
	fallback_source_ip_at timestamptz,
	fallback_source_ip_occurred_at timestamptz
) WITH (fillfactor = 80);

DROP INDEX IF EXISTS telemetry_sessions_last_seen_brin;

ALTER TABLE telemetry_sessions
	ADD COLUMN IF NOT EXISTS last_seen_hour timestamptz;

-- The sessions silent for longer than the raw events are kept (see
-- telemetrySessionArchiveColumns): telemetry_sessions without the IP-level
-- fields, which are blank by then, and the columns only the merge needs.
CREATE TABLE IF NOT EXISTS telemetry_sessions_archive (
	session_id text PRIMARY KEY,
	client_id text NOT NULL,
	client_ids text[] NOT NULL,
	started_at timestamptz NOT NULL,
	last_occurred_at timestamptz NOT NULL,
	last_seen_at timestamptz NOT NULL,
	relay_id text NOT NULL,
	relay_node_class text NOT NULL,
	operating_system text NOT NULL,
	device_manufacturer text NOT NULL,
	device_model text NOT NULL,
	app_version text NOT NULL,
	country text NOT NULL,
	failure_stage text NOT NULL,
	failure_reason text NOT NULL,
	failure_detail text NOT NULL,
	last_heartbeat_at timestamptz,
	running_duration_ms bigint NOT NULL,
	ended_duration_ms bigint NOT NULL,
	bytes_sent bigint NOT NULL,
	bytes_received bigint NOT NULL,
	attempted boolean NOT NULL,
	succeeded boolean NOT NULL,
	failed boolean NOT NULL,
	terminal boolean NOT NULL
);

CREATE TABLE IF NOT EXISTS telemetry_event_counts (
	hour timestamptz NOT NULL,
	kind text NOT NULL,
	k1 text NOT NULL,
	k2 text NOT NULL,
	n bigint NOT NULL,
	s1 bigint NOT NULL,
	s2 bigint NOT NULL,
	last_at timestamptz,
	v text,
	v_at timestamptz,
	v_occurred_at timestamptz,
	PRIMARY KEY (hour, kind, k1, k2)
);

CREATE TABLE IF NOT EXISTS telemetry_rollup_state (
	key text PRIMARY KEY,
	value timestamptz NOT NULL
);
`

const telemetryInsertColumns = `received_at, source_ip, event_id, event, occurred_at, client_id, session_id, relay_id, relay_node_class, payload`

// telemetryEventPayload is the jsonb remainder of a TelemetryEvent — every
// field that is not an envelope column on telemetry_events.
type telemetryEventPayload struct {
	SchemaVersion   int               `json:"schema_version"`
	Application     string            `json:"application_package,omitempty"`
	ApplicationID   int               `json:"application_uid,omitempty"`
	DestinationIP   string            `json:"destination_ip,omitempty"`
	DestinationPort int               `json:"destination_port,omitempty"`
	Protocol        string            `json:"protocol,omitempty"`
	Attributes      map[string]string `json:"attributes,omitempty"`
	Measurements    map[string]int64  `json:"measurements,omitempty"`
}

// PostgresTelemetrySink persists telemetry events to a partitioned Postgres
// table. Writes are buffered and inserted in batches (flushed every
// telemetryFlushInterval, or immediately at a full HTTP batch). Reads happen
// in Postgres too — TelemetryQuerier aggregation for the dashboard and a
// short-window SELECT for the operational status log — so broker memory never
// scales with telemetry volume and startup reads no old events.
//
// Two kinds of event are folded into a rollup at ingestion and never stored
// as rows: application_connection (see telemetryAppConnectionEvent) and
// session_heartbeat, by far the most frequent event, whose state lives on in
// its session's telemetry_sessions row.
type PostgresTelemetrySink struct {
	pool *pgxpool.Pool
	now  func() time.Time

	mu           sync.RWMutex
	pending      []storedTelemetryRecord
	pendingBytes int64
	pendingLimit int64
	// pendingAppCounts buffers the hourly application-connection rollup between
	// flushes (see telemetryAppConnectionEvent); flush upserts it into
	// telemetry_app_counts. The telemetryAppRollup entry cap bounds it while
	// Postgres is unreachable, the analog of the pending byte cap for records.
	pendingAppCounts telemetryAppRollup
	// partitions caches the daily partitions this process has already ensured
	// so steady-state flushes skip the DDL round-trip.
	partitions map[string]struct{}
	closed     bool

	// rollupReady reports that telemetry_sessions / telemetry_event_counts
	// cover every stored event, i.e. the one-off backfill has completed (this
	// process or an earlier one ran it to the end); until then the dashboard
	// aggregates every window from the stored events. backfillDone is closed
	// at that point; backfillExited when the backfill goroutine has returned.
	rollupReady    atomic.Bool
	backfillDone   chan struct{}
	backfillExited chan struct{}

	// sessionHourFrom is the receipt time, in Unix nanoseconds, after which
	// every telemetry_sessions row is known to carry its last_seen_hour: zero
	// until prepareSessionHour has run in this process. sessionHourExited is
	// closed when its goroutine has returned.
	sessionHourFrom   atomic.Int64
	sessionHourExited chan struct{}

	// sessionsArchivedAt is when the last pass of archiveSessions began, or
	// zero if this process has not finished one or the last one failed. Only
	// PruneTelemetry, which runs one pass at a time, touches it.
	sessionsArchivedAt time.Time

	// flushMu serialises flushes so a background flush and one ahead of a read
	// cannot reorder or interleave batches.
	flushMu sync.Mutex
	// flushNow has the flush loop flush ahead of its next tick.
	flushNow  chan struct{}
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func NewPostgresTelemetrySink(ctx context.Context, databaseURL string) (*PostgresTelemetrySink, error) {
	return newPostgresTelemetrySink(ctx, databaseURL, time.Now, telemetryFlushInterval)
}

// newPostgresTelemetrySink is the full constructor; the flush interval is a
// parameter so tests can keep the ticker out of the way and flush explicitly.
func newPostgresTelemetrySink(ctx context.Context, databaseURL string, now func() time.Time, flushInterval time.Duration) (*PostgresTelemetrySink, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, errors.New("telemetry database URL is required")
	}
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse telemetry database URL: %w", err)
	}
	// The dashboard aggregation sorts a lot: the sessions CTE runs ~15
	// array_agg(... ORDER BY ...) per session group and the window's CTEs
	// materialize, both of which spill to disk at the stock 4MB work_mem and
	// dominate the multi-second query time. Raise it pool-wide — the insert
	// path never sorts, so it consumes none of this, and dashboard concurrency
	// is tiny (one admin, a 30s refresh), so the extra memory ceiling is safe
	// on the small production box.
	config.ConnConfig.RuntimeParams["work_mem"] = telemetryDashboardWorkMem
	// Plan each statement for the tables as they are now. The plan that Postgres
	// may cache for a repeated one stays while its tables grow: made for an empty
	// telemetry_sessions_archive, it reads the whole table, which the first pass
	// after an upgrade fills with up to a month of sessions.
	config.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_custom_plan"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("open telemetry database: %w", err)
	}
	sink := &PostgresTelemetrySink{
		pool:           pool,
		now:            now,
		pendingLimit:   maxTelemetryPendingBytes,
		partitions:     make(map[string]struct{}),
		flushNow:       make(chan struct{}, 1),
		stop:           make(chan struct{}),
		done:           make(chan struct{}),
		backfillDone:   make(chan struct{}),
		backfillExited: make(chan struct{}),

		sessionHourExited: make(chan struct{}),
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping telemetry database: %w", err)
	}
	if _, err := pool.Exec(ctx, postgresTelemetrySchema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate telemetry database: %w", err)
	}
	// Pre-create today's and tomorrow's partitions so the first write after
	// startup — and the first one after a midnight rollover — never pays (or
	// races on) partition DDL.
	today := now().UTC()
	for _, day := range []time.Time{today, today.Add(24 * time.Hour)} {
		if err := sink.ensurePartition(ctx, day); err != nil {
			pool.Close()
			return nil, err
		}
	}
	complete, err := sink.initRollupBackfill(ctx)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if complete {
		sink.markRollupReady()
		close(sink.backfillExited)
	} else {
		go sink.backfillLoop()
	}
	go sink.sessionHourLoop()
	go sink.flushLoop(flushInterval)
	return sink, nil
}

// telemetryRecordSize is the record's encoded JSON size, used to bound the
// unflushed write buffer.
func telemetryRecordSize(record TelemetryRecord) int64 {
	line, err := json.Marshal(record)
	if err != nil {
		return int64(len(record.SourceIP) + len(record.Event.EventID))
	}
	return int64(len(line) + 1)
}

func (s *PostgresTelemetrySink) WriteTelemetry(ctx context.Context, records []TelemetryRecord) error {
	now := s.now().UTC()
	dropped := 0
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("telemetry storage is closed")
	}
	evictedBefore := s.pendingAppCounts.evictedEntries
	appCounts := make(telemetryAppConnectionBatchCounter)
	for _, record := range records {
		if record.Event.Event == telemetryAppConnectionEvent {
			// Rolled up, never inserted as a row — see telemetryAppConnectionEvent.
			if !s.pendingAppCounts.add(
				telemetryAppRollupHour(record, now),
				record.Event.Application,
				appCounts.take(record.Event),
			) {
				dropped++
			}
			continue
		}
		size := telemetryRecordSize(record)
		s.pending = append(s.pending, storedTelemetryRecord{record: record, bytes: size})
		s.pendingBytes += size
	}
	overCap := s.dropOldestPendingOverCapLocked()
	shouldFlush := len(s.pending) >= postgresTelemetryFlushThreshold
	evicted := s.pendingAppCounts.evictedEntries - evictedBefore
	s.mu.Unlock()
	if overCap > 0 {
		slog.Warn("dropped buffered telemetry records over pending cap", "dropped", overCap)
	}
	if dropped > 0 {
		slog.Warn("dropped application-connection counts over rollup entry cap", "dropped", dropped)
	}
	if evicted > 0 {
		slog.Warn("evicted oldest application-connection rollup entries to preserve current counts", "evicted", evicted, "store", "postgres-buffer")
	}

	// The insert itself is asynchronous (buffered like the JSONL sink's
	// bufio writer): the flush loop does it and retries a failed one, so the
	// handler acks batches without waiting on Postgres, even while a
	// maintenance command has a telemetry table locked.
	if shouldFlush {
		select {
		case s.flushNow <- struct{}{}:
		default: // already asked
		}
	}
	return nil
}

// TelemetryRecords satisfies TelemetryReader with the stored events received
// since a time; result size scales with that window, not with stored history.
// Heartbeats are not among them: this store keeps their state per session, not
// as events. Neither the dashboard nor the status log goes through this: they
// use the aggregated TelemetryQuerier and OperationalTelemetryQuerier methods. Reads
// are best-effort like the JSONL sink's: on query failure it logs and reports
// no activity rather than failing the caller.
func (s *PostgresTelemetrySink) TelemetryRecords(since time.Time) []TelemetryRecord {
	if err := s.flush(); err != nil {
		slog.Error("could not flush telemetry before read", "error", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), postgresTelemetryQueryTimeout)
	defer cancel()

	// received_at prunes partitions; the extra hour mirrors
	// maxTelemetryFutureSkew so no event the occurred_at filter keeps is lost.
	rows, err := s.pool.Query(ctx, `
		SELECT received_at, COALESCE(host(source_ip), ''), event_id, event, occurred_at, client_id, session_id,
			COALESCE(relay_id, ''), COALESCE(relay_node_class, ''), payload
		FROM telemetry_events
		WHERE received_at > $1 AND occurred_at >= $2
			AND event <> 'application_connection'
		ORDER BY received_at
	`, since.Add(-maxTelemetryFutureSkew), since)
	if err != nil {
		slog.Error("could not read telemetry records", "error", err)
		return nil
	}
	defer rows.Close()

	var records []TelemetryRecord
	for rows.Next() {
		record, err := scanTelemetryRecord(rows)
		if err != nil {
			slog.Error("could not scan telemetry record", "error", err)
			return nil
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		slog.Error("could not read telemetry records", "error", err)
		return nil
	}
	return records
}

// telemetryOperationalStatsQueryFor computes the status counters in Postgres:
// $1 is the partition-pruning receipt bound, $2 and $3 the window, $4 the
// heartbeat threshold for an active session, which may lie before the window.
// Only envelope columns are read; the payload never leaves the table.
//
// Starts, failures and the clients that sent any stored event come from the
// window's events, as BuildOperationalTelemetryStats counts them: a failure is
// keyed by event_id, falling back to the session. Heartbeats are not stored as
// events, so what they contribute comes from telemetry_sessions instead. As in
// the accumulator, an active session's client is the one its earliest received
// event named. Two things read a little differently:
//
//   - a session's clients are seen when its latest heartbeat was received in
//     the window (the accumulator goes by when a heartbeat occurred), so a
//     client that only sent heartbeats is still counted;
//   - a session is active while that heartbeat is recent and no terminal event
//     has ever arrived for it, the dashboard's rule (the accumulator only
//     knows the terminal events inside the window).
//
// byHour finds the sessions through last_seen_hour, which is less than an
// hour before the latest heartbeat a row has seen; without it the table is
// scanned (see sessionHourCovers).
func telemetryOperationalStatsQueryFor(byHour bool) string {
	recent := `last_heartbeat_at > LEAST($2::timestamptz, $4::timestamptz)`
	if byHour {
		recent = `last_seen_hour > LEAST($2::timestamptz, $4::timestamptz) - interval '1 hour' AND ` + recent
	}
	return `
WITH events AS (
	SELECT event, event_id, client_id, session_id
	FROM telemetry_events
	WHERE received_at > $1 AND occurred_at >= $2 AND occurred_at <= $3
		AND event <> 'application_connection'
), recent AS (
	SELECT client_id, client_ids, terminal, last_heartbeat_at
	FROM telemetry_sessions
	WHERE ` + recent + `
), active AS (
	SELECT client_id FROM recent WHERE NOT terminal AND last_heartbeat_at > $4
), clients AS (
	SELECT client_id FROM events
	UNION
	SELECT c FROM recent CROSS JOIN LATERAL unnest(recent.client_ids) AS c
	WHERE recent.last_heartbeat_at > $2
)
SELECT
	(SELECT COUNT(*) FROM clients WHERE client_id <> ''),
	(SELECT COUNT(DISTINCT session_id) FROM events WHERE event = 'connection_attempted' AND session_id <> ''),
	(SELECT COUNT(DISTINCT CASE WHEN event_id <> '' THEN event_id ELSE session_id END) FROM events WHERE event = 'connection_failed'),
	(SELECT COUNT(DISTINCT client_id) FROM active),
	(SELECT COUNT(*) FROM active)`
}

// OperationalTelemetryStats implements OperationalTelemetryQuerier for the
// periodic status log.
func (s *PostgresTelemetrySink) OperationalTelemetryStats(now time.Time, window time.Duration) (OperationalTelemetryStats, error) {
	if err := s.flush(); err != nil {
		slog.Error("could not flush telemetry before read", "error", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), postgresTelemetryQueryTimeout)
	defer cancel()

	since := now.Add(-window)
	var stats OperationalTelemetryStats
	// The extra hour on the receipt bound mirrors maxTelemetryFutureSkew, as
	// in TelemetryRecords.
	err := s.pool.QueryRow(ctx, telemetryOperationalStatsQueryFor(s.sessionHourCovers(operationalSince(now, window))),
		since.Add(-maxTelemetryFutureSkew), since, now, now.Add(-activeSessionTimeout),
	).Scan(&stats.ClientsSeen, &stats.SessionsStarted, &stats.Failures, &stats.ActiveClients, &stats.ActiveSessions)
	if err != nil {
		return OperationalTelemetryStats{}, fmt.Errorf("aggregate operational telemetry: %w", err)
	}
	return stats, nil
}

func scanTelemetryRecord(row pgx.Row) (TelemetryRecord, error) {
	var record TelemetryRecord
	var payload []byte
	if err := row.Scan(
		&record.ReceivedAt,
		&record.SourceIP,
		&record.Event.EventID,
		&record.Event.Event,
		&record.Event.OccurredAt,
		&record.Event.ClientID,
		&record.Event.SessionID,
		&record.Event.RelayID,
		&record.RelayNodeClass,
		&payload,
	); err != nil {
		return TelemetryRecord{}, fmt.Errorf("scan telemetry event: %w", err)
	}
	var remainder telemetryEventPayload
	if err := json.Unmarshal(payload, &remainder); err != nil {
		return TelemetryRecord{}, fmt.Errorf("decode telemetry payload: %w", err)
	}
	record.ReceivedAt = record.ReceivedAt.UTC()
	record.Event.OccurredAt = record.Event.OccurredAt.UTC()
	record.Event.SchemaVersion = remainder.SchemaVersion
	record.Event.Application = remainder.Application
	record.Event.ApplicationID = remainder.ApplicationID
	record.Event.DestinationIP = remainder.DestinationIP
	record.Event.DestinationPort = remainder.DestinationPort
	record.Event.Protocol = remainder.Protocol
	record.Event.Attributes = remainder.Attributes
	record.Event.Measurements = remainder.Measurements
	return record, nil
}

func (s *PostgresTelemetrySink) flushLoop(flushInterval time.Duration) {
	ticker := time.NewTicker(flushInterval)
	defer func() {
		ticker.Stop()
		close(s.done)
	}()
	for {
		select {
		case <-ticker.C:
		case <-s.flushNow:
		case <-s.stop:
			return
		}
		if err := s.flush(); err != nil {
			slog.Error("could not flush telemetry to postgres", "error", err)
		}
	}
}

// flush writes the pending buffer and upserts the pending app-count rollup.
// On failure each is put back (records at the front of the buffer, capped by
// pendingLimit; counts re-merged into the rollup, capped by its entry limit)
// so the next flush retries it — a chunk that had already been written before
// a later chunk failed is retried too and may duplicate rows or double-count
// (its rollup included: the rollup rides in the chunk's insert statement),
// which the store tolerates by design (no unique constraint spans partitions,
// and the counts are dashboard-grade aggregates).
func (s *PostgresTelemetrySink) flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.mu.Lock()
	batch, batchBytes := s.pending, s.pendingBytes
	s.pending, s.pendingBytes = nil, 0
	counts := s.pendingAppCounts
	s.pendingAppCounts = telemetryAppRollup{}
	s.mu.Unlock()
	if len(batch) == 0 && counts.entries == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), postgresTelemetryFlushTimeout)
	defer cancel()
	var errs []error
	if len(batch) > 0 {
		if err := s.insertBatch(ctx, batch); err != nil {
			s.mu.Lock()
			s.pending = append(batch, s.pending...)
			s.pendingBytes += batchBytes
			dropped := s.dropOldestPendingOverCapLocked()
			s.mu.Unlock()
			if dropped > 0 {
				slog.Warn("dropped buffered telemetry records over pending cap", "dropped", dropped)
			}
			errs = append(errs, err)
		}
	}
	if counts.entries > 0 {
		if err := s.upsertAppCounts(ctx, counts); err != nil {
			s.mu.Lock()
			dropped := 0
			evictedBefore := s.pendingAppCounts.evictedEntries
			for hour, apps := range counts.hours {
				for application, count := range apps {
					if !s.pendingAppCounts.add(hour, application, count) {
						dropped++
					}
				}
			}
			evicted := s.pendingAppCounts.evictedEntries - evictedBefore
			s.mu.Unlock()
			if dropped > 0 {
				slog.Warn("dropped application-connection counts over rollup entry cap", "dropped", dropped)
			}
			if evicted > 0 {
				slog.Warn("evicted oldest application-connection rollup entries while restoring a failed flush", "evicted", evicted, "store", "postgres-buffer")
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// upsertAppCounts adds the flushed rollup into telemetry_app_counts, chunked
// like record inserts so a giant rollup cannot approach the parameter cap.
func (s *PostgresTelemetrySink) upsertAppCounts(ctx context.Context, counts telemetryAppRollup) error {
	type appCountRow struct {
		hour        time.Time
		application string
		connections int64
	}
	rows := make([]appCountRow, 0, counts.entries)
	for hour, apps := range counts.hours {
		for application, count := range apps {
			rows = append(rows, appCountRow{hour: hour, application: application, connections: count})
		}
	}
	for start := 0; start < len(rows); start += postgresTelemetryInsertChunk {
		chunk := rows[start:min(start+postgresTelemetryInsertChunk, len(rows))]
		var b strings.Builder
		b.WriteString(`INSERT INTO telemetry_app_counts (hour, application, connections) VALUES `)
		args := make([]any, 0, len(chunk)*3)
		for i, row := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, "($%d,$%d,$%d)", i*3+1, i*3+2, i*3+3)
			args = append(args, row.hour, row.application, row.connections)
		}
		b.WriteString(` ON CONFLICT (hour, application) DO UPDATE SET connections = telemetry_app_counts.connections + EXCLUDED.connections`)
		if _, err := s.pool.Exec(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("upsert telemetry app counts: %w", err)
		}
	}
	return nil
}

func (s *PostgresTelemetrySink) dropOldestPendingOverCapLocked() int {
	drop := 0
	for drop < len(s.pending) && s.pendingBytes > s.pendingLimit {
		s.pendingBytes -= s.pending[drop].bytes
		drop++
	}
	if drop == 0 {
		return 0
	}
	s.pending = append(s.pending[:0], s.pending[drop:]...)
	return drop
}

func (s *PostgresTelemetrySink) insertBatch(ctx context.Context, batch []storedTelemetryRecord) error {
	now := s.now().UTC()
	days := make(map[time.Time]struct{})
	for _, stored := range batch {
		days[telemetryPartitionDay(insertReceivedAt(stored.record, now))] = struct{}{}
	}
	for day := range days {
		if err := s.ensurePartition(ctx, day); err != nil {
			return err
		}
	}

	for start := 0; start < len(batch); start += postgresTelemetryInsertChunk {
		chunk := batch[start:min(start+postgresTelemetryInsertChunk, len(batch))]
		sessionIDs := make([]string, 0, len(chunk))
		args := make([]any, 0, len(chunk)*len(telemetryInsertTypes))
		for _, stored := range chunk {
			sessionIDs = append(sessionIDs, stored.record.Event.SessionID)
			args = append(args, telemetryInsertArgs(stored.record, now)...)
		}
		// One statement folds the chunk into the dashboard rollup and inserts
		// the events it keeps as rows, so they land (or fail) together, and
		// with them the return of the chunk's archived sessions: a batch is one
		// transaction.
		statements := &pgx.Batch{}
		statements.Queue(telemetrySessionFlushLock)
		statements.Queue(telemetrySessionReturnStatement, sessionIDs)
		statements.Queue(telemetryRollupInsertStatement(len(chunk)), args...)
		if err := s.pool.SendBatch(ctx, statements).Close(); err != nil {
			return fmt.Errorf("insert telemetry events: %w", err)
		}
	}
	return nil
}

// insertReceivedAt is the value stored in the partition key: the
// server-assigned receipt time, falling back to the event time and finally
// the current time so a record can never miss every partition.
func insertReceivedAt(record TelemetryRecord, now time.Time) time.Time {
	if at := retentionTime(record); !at.IsZero() {
		return at.UTC()
	}
	return now
}

// telemetryInsertTypes are the types of telemetryInsertColumns, in order.
var telemetryInsertTypes = [...]string{"timestamptz", "inet", "text", "text", "timestamptz", "text", "text", "text", "text", "jsonb"}

// telemetryBatchCTE is a flush chunk as a CTE named batch, one row of
// telemetryInsertArgs per record. The first row is cast, which types the
// parameters of every row under it.
func telemetryBatchCTE(rows int) string {
	var b strings.Builder
	b.WriteString(`batch (` + telemetryInsertColumns + `) AS (VALUES `)
	for row := 0; row < rows; row++ {
		if row > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('(')
		for column, columnType := range telemetryInsertTypes {
			if column > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, "$%d", row*len(telemetryInsertTypes)+column+1)
			if row == 0 {
				b.WriteString("::" + columnType)
			}
		}
		b.WriteByte(')')
	}
	b.WriteByte(')')
	return b.String()
}

func telemetryInsertArgs(record TelemetryRecord, now time.Time) []any {
	event := record.Event
	// The payload marshals maps, strings and ints only, so this cannot fail.
	payload, _ := json.Marshal(telemetryEventPayload{
		SchemaVersion:   event.SchemaVersion,
		Application:     event.Application,
		ApplicationID:   event.ApplicationID,
		DestinationIP:   event.DestinationIP,
		DestinationPort: event.DestinationPort,
		Protocol:        event.Protocol,
		Attributes:      event.Attributes,
		Measurements:    event.Measurements,
	})
	var relayID any
	if event.RelayID != "" {
		relayID = event.RelayID
	}
	var relayNodeClass any
	if record.RelayNodeClass != "" {
		relayNodeClass = record.RelayNodeClass
	}
	return []any{
		insertReceivedAt(record, now),
		telemetrySourceIP(record.SourceIP),
		event.EventID,
		event.Event,
		event.OccurredAt.UTC(),
		event.ClientID,
		event.SessionID,
		relayID,
		relayNodeClass,
		payload,
	}
}

// telemetrySourceIP maps the resolver's source string onto the nullable inet
// column; anything unparseable is stored as NULL rather than failing a batch.
func telemetrySourceIP(source string) any {
	addr, err := netip.ParseAddr(strings.TrimSpace(source))
	if err != nil {
		return nil
	}
	return addr.WithZone("")
}

func telemetryPartitionDay(at time.Time) time.Time {
	return at.UTC().Truncate(24 * time.Hour)
}

func telemetryPartitionName(day time.Time) string {
	return telemetryPartitionPrefix + telemetryPartitionDay(day).Format("20060102")
}

// telemetryPartitionNameDay recovers the UTC day a partition covers from its
// table name, reporting false for any name that is not one of ours (so a
// hand-created or unrelated child table is never mistaken for a drop target).
func telemetryPartitionNameDay(name string) (time.Time, bool) {
	suffix, ok := strings.CutPrefix(name, telemetryPartitionPrefix)
	if !ok {
		return time.Time{}, false
	}
	day, err := time.ParseInLocation("20060102", suffix, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return day, true
}

func (s *PostgresTelemetrySink) ensurePartition(ctx context.Context, at time.Time) error {
	day := telemetryPartitionDay(at)
	name := telemetryPartitionName(day)

	s.mu.Lock()
	_, ensured := s.partitions[name]
	s.mu.Unlock()
	if ensured {
		return nil
	}

	// The identifier and bounds are derived from a time.Time, never from
	// client input, so string-building the DDL is safe (DDL cannot take bind
	// parameters).
	ddl := fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s PARTITION OF telemetry_events FOR VALUES FROM ('%s') TO ('%s')`,
		name,
		day.Format(time.RFC3339),
		day.Add(24*time.Hour).Format(time.RFC3339),
	)
	if _, err := s.pool.Exec(ctx, ddl); err != nil {
		// Two brokers racing the same CREATE can fail one of them even with
		// IF NOT EXISTS; the partition existing is all that matters.
		var exists *string
		if checkErr := s.pool.QueryRow(ctx, `SELECT to_regclass($1)::text`, name).Scan(&exists); checkErr != nil || exists == nil {
			return fmt.Errorf("create telemetry partition %s: %w", name, err)
		}
	}

	s.mu.Lock()
	s.partitions[name] = struct{}{}
	s.mu.Unlock()
	return nil
}

// PruneTelemetry drops the daily partitions whose entire received_at range has
// aged out of the retention window, reclaiming their storage with a cheap DROP
// TABLE rather than a bulk DELETE. It returns the names of the partitions it
// dropped. Today's and any partition still holding a row inside the window are
// left untouched, so the dashboard's 7-day view and the status-log reader
// never lose data they would query. The dashboard rollup is kept for the
// longer telemetryRollupRetention, minus the IP-level fields of every session
// older than telemetryRetention, which spends the rest of that time in
// telemetry_sessions_archive.
//
// Every step runs under its own deadline and a failed step does not stop the
// ones after it, so one slow statement cannot starve the rest of the pass.
func (s *PostgresTelemetrySink) PruneTelemetry(now time.Time) ([]string, error) {
	cutoff := now.UTC().Add(-telemetryRetention)
	dropped, err := s.dropExpiredPartitions(cutoff)
	errs := []error{err}
	step := func(what string, timeout time.Duration, statement string, arg time.Time) {
		ctx, cancel := s.pruneContext(timeout)
		defer cancel()
		if _, err := s.pool.Exec(ctx, statement, arg); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
		}
	}
	// The app-count rollup ages out with the same cutoff as the partitions its
	// events would have landed in; hour-truncating mirrors the in-memory
	// rollup's prune so an hour bucket straddling the cutoff survives.
	step("prune telemetry app counts", postgresTelemetryQueryTimeout,
		`DELETE FROM telemetry_app_counts WHERE hour < $1`, cutoff.Truncate(time.Hour))
	// The dashboard rollup ages out the same way at its own, longer cutoff:
	// event-grain hours like the app counts, and a session once its latest
	// event is older than the cutoff (no window can still include it).
	rollupCutoff := now.UTC().Add(-telemetryRollupRetention)
	step("prune telemetry event counts", postgresTelemetryQueryTimeout,
		`DELETE FROM telemetry_event_counts WHERE hour < $1`, rollupCutoff.Truncate(time.Hour))
	// Sessions reach that age in the archive, except those that have not been
	// able to move there: none outlives the cutoff in either table.
	step("prune telemetry sessions", postgresTelemetrySessionPruneTimeout,
		`DELETE FROM telemetry_sessions WHERE `+telemetrySessionsByHour+` AND last_seen_at < $1`, rollupCutoff)
	// Sessions past the raw-event retention keep their counts but not their
	// IP-level fields, so per-client network detail is held no longer than the
	// events it came from. Moving to the archive leaves those fields behind;
	// the ones that cannot move yet are blanked where they are.
	errs = append(errs, s.archiveSessions(now.UTC()))
	step("blank aged telemetry session IPs", postgresTelemetrySessionPruneTimeout,
		telemetrySessionBlankIPStatement, cutoff)
	step("prune archived telemetry sessions", postgresTelemetrySessionPruneTimeout,
		`DELETE FROM telemetry_sessions_archive WHERE last_seen_at < $1`, rollupCutoff)
	return dropped, errors.Join(errs...)
}

// pruneContext bounds one prune step and ends it early when the sink closes,
// so a table scan in flight never holds Close open.
func (s *PostgresTelemetrySink) pruneContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	go func() {
		select {
		case <-s.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// dropExpiredPartitions drops every daily partition that lies wholly before
// cutoff and returns the names it dropped, including on a partial failure.
func (s *PostgresTelemetrySink) dropExpiredPartitions(cutoff time.Time) ([]string, error) {
	ctx, cancel := s.pruneContext(postgresTelemetryQueryTimeout)
	defer cancel()

	// A partition covers [day, day+24h). It is safe to drop once its upper
	// bound has reached the retention cutoff: every row it can hold is then
	// strictly older than the window anything ever reads.
	expired, err := s.expiredPartitions(ctx, cutoff)
	if err != nil {
		return nil, err
	}

	var dropped []string
	for _, name := range expired {
		// name came from the catalog and matched the daily-partition pattern,
		// so interpolating it into the DDL is safe (DROP takes no parameters).
		if _, err := s.pool.Exec(ctx, `DROP TABLE IF EXISTS `+name); err != nil {
			return dropped, fmt.Errorf("drop telemetry partition %s: %w", name, err)
		}
		dropped = append(dropped, name)
		s.mu.Lock()
		delete(s.partitions, name)
		s.mu.Unlock()
	}
	return dropped, nil
}

// expiredPartitions lists the telemetry partitions whose day is fully older
// than cutoff. It enumerates the catalog rather than the in-process cache so
// partitions left behind by an earlier broker process are collected too.
func (s *PostgresTelemetrySink) expiredPartitions(ctx context.Context, cutoff time.Time) ([]string, error) {
	names, err := s.listPartitions(ctx)
	if err != nil {
		return nil, err
	}
	var expired []string
	for _, name := range names {
		if day, ok := telemetryPartitionNameDay(name); ok && !day.Add(24*time.Hour).After(cutoff) {
			expired = append(expired, name)
		}
	}
	return expired, nil
}

// listPartitions names every child table of telemetry_events in the catalog.
func (s *PostgresTelemetrySink) listPartitions(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.relname
		FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = 'telemetry_events'::regclass
	`)
	if err != nil {
		return nil, fmt.Errorf("list telemetry partitions: %w", err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan telemetry partition: %w", err)
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// rollupSessions is where a dashboard window finds its sessions, and whether
// the rollup tables can serve it at all: they cover every stored event only once
// the backfill has completed, and until then a window is aggregated from the
// stored events instead. A window of up to telemetrySessionHourWindow goes
// through last_seen_hour where that is known to be set, and one longer than
// telemetryRetention reads the archive too.
func (s *PostgresTelemetrySink) rollupSessions(now time.Time, window time.Duration) (sessions telemetrySessionScope, ok bool) {
	switch {
	case !s.rollupReady.Load():
		return telemetrySessionScope{}, false
	case window > telemetryRetention:
		return telemetryLongSessions, true
	// The window's receipt bound is widened as in telemetryWindowArgs.
	case window <= telemetrySessionHourWindow && s.sessionHourCovers(now.Add(-window-maxTelemetryFutureSkew)):
		return telemetryRecentSessions, true
	default:
		return telemetryRollupSessions, true
	}
}

// rollupPathCTEs is the preamble the overview and relay statistics of a
// window are aggregated under, when the rollup tables can serve it: the
// recent path for a short window, the rollup path for a long one.
func (s *PostgresTelemetrySink) rollupPathCTEs(now time.Time, window time.Duration) (ctes string, ok bool) {
	sessions, ok := s.rollupSessions(now, window)
	switch {
	case !ok:
		return "", false
	case window < telemetryLongWindow:
		return telemetryRecentPathCTEs(sessions), true
	default:
		return telemetryRollupPathCTEs(sessions), true
	}
}

// sessionHourCovers reports whether sessions last seen after `since` can be
// found through last_seen_hour. Rows this version writes always carry it, and
// prepareSessionHour fills it in on the recent rows an earlier version left,
// so it holds from that pass's horizon on.
func (s *PostgresTelemetrySink) sessionHourCovers(since time.Time) bool {
	from := s.sessionHourFrom.Load()
	return from != 0 && since.UnixNano() >= from
}

// sessionHourLoop runs prepareSessionHour until it succeeds.
func (s *PostgresTelemetrySink) sessionHourLoop() {
	defer close(s.sessionHourExited)
	for {
		err := s.prepareSessionHour()
		if err == nil {
			return
		}
		select {
		case <-s.stop:
			return
		default:
		}
		slog.Error("could not prepare the telemetry session hour index", "error", err)
		select {
		case <-time.After(telemetrySessionHourRetry):
		case <-s.stop:
			return
		}
	}
}

// prepareSessionHour makes last_seen_hour usable for the dashboard: it builds
// the index, then sets the column on every recently seen row that lacks the
// right value. Those are the rows a version without the column wrote, whether
// before the upgrade or during a rollback, which leaves the column untouched.
// The index builds CONCURRENTLY so ingestion keeps writing meanwhile, which is
// why it is not in the schema (see ensureConcurrentIndex). The repair reads
// the whole table once, off the request path.
func (s *PostgresTelemetrySink) prepareSessionHour() error {
	ctx, cancel := s.pruneContext(postgresTelemetrySessionPruneTimeout)
	defer cancel()
	if err := ensureConcurrentIndex(ctx, s.pool, telemetrySessionHourIndex, `telemetry_sessions (last_seen_hour)`); err != nil {
		return err
	}
	from := s.now().UTC().Add(-telemetrySessionHourRepairWindow)
	started := time.Now()
	repaired, err := s.pool.Exec(ctx, telemetrySessionHourRepairStatement, from)
	if err != nil {
		return fmt.Errorf("repair telemetry session hours: %w", err)
	}
	s.sessionHourFrom.Store(from.UnixNano())
	if repaired.RowsAffected() > 0 {
		slog.Info("repaired telemetry session hours", "sessions", repaired.RowsAffected(), "elapsed", time.Since(started).Round(time.Millisecond).String())
	}
	return nil
}

func (s *PostgresTelemetrySink) markRollupReady() {
	if s.rollupReady.CompareAndSwap(false, true) {
		close(s.backfillDone)
	}
}

// initRollupBackfill records, once per database, the range of stored events
// the rollup tables must be backfilled from: everything received before this
// start (`backfill_until`), walked upwards from the oldest partition's day
// (`backfill_done_through`). Rows this process inserts from now on are rolled
// up as they land, so the two ranges never overlap. A later start finds the
// rows already present and resumes (or, when done_through has reached until,
// reports completion at once); a fresh database with no partitions completes
// immediately. The state is deliberately never cleared, so a redeploy does
// not re-fold events that are already in the rollup.
func (s *PostgresTelemetrySink) initRollupBackfill(ctx context.Context) (complete bool, err error) {
	now := s.now().UTC()
	names, err := s.listPartitions(ctx)
	if err != nil {
		return false, err
	}
	from := now
	for _, name := range names {
		if day, ok := telemetryPartitionNameDay(name); ok && day.Before(from) {
			from = day
		}
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO telemetry_rollup_state (key, value)
		VALUES ('backfill_until', $1), ('backfill_done_through', $2)
		ON CONFLICT (key) DO NOTHING
	`, now, from); err != nil {
		return false, fmt.Errorf("initialise telemetry rollup state: %w", err)
	}
	var until, through time.Time
	if err := s.pool.QueryRow(ctx, `
		SELECT u.value, d.value
		FROM telemetry_rollup_state u, telemetry_rollup_state d
		WHERE u.key = 'backfill_until' AND d.key = 'backfill_done_through'
	`).Scan(&until, &through); err != nil {
		return false, fmt.Errorf("read telemetry rollup state: %w", err)
	}
	return !through.Before(until), nil
}

// backfillLoop drives rollupBackfillChunk until the watermark reaches the
// end, then switches the dashboard's long windows over to the rollup.
func (s *PostgresTelemetrySink) backfillLoop() {
	defer close(s.backfillExited)
	slog.Info("telemetry rollup backfill started")
	for {
		done, err := s.rollupBackfillChunk()
		wait := telemetryRollupBackfillPause
		switch {
		case err != nil:
			slog.Error("could not backfill telemetry rollup", "error", err)
			wait = telemetryRollupBackfillRetry
		case done:
			slog.Info("telemetry rollup backfill complete")
			s.markRollupReady()
			return
		}
		select {
		case <-time.After(wait):
		case <-s.stop:
			return
		}
	}
}

// rollupBackfillChunk folds the next hour of stored events into the rollup in
// one short transaction. The watermark row is locked for the transaction, so
// two brokers sharing a database take turns and never fold the same hour
// twice; the chunk statement and the watermark advance commit together, so a
// crash between them re-runs nothing. It reports done once the watermark has
// reached the end of the backfill range.
func (s *PostgresTelemetrySink) rollupBackfillChunk() (done bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), postgresTelemetryQueryTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin telemetry rollup backfill: %w", err)
	}
	defer tx.Rollback(ctx)

	var until, through time.Time
	if err := tx.QueryRow(ctx, `
		SELECT u.value, d.value
		FROM telemetry_rollup_state u, telemetry_rollup_state d
		WHERE u.key = 'backfill_until' AND d.key = 'backfill_done_through'
		FOR UPDATE OF d
	`).Scan(&until, &through); err != nil {
		return false, fmt.Errorf("read telemetry rollup state: %w", err)
	}
	if !through.Before(until) {
		return true, nil
	}
	end := through.Add(telemetryRollupBackfillChunk)
	if end.After(until) {
		end = until
	}
	if _, err := tx.Exec(ctx, telemetryRollupBackfillStatement, through, end); err != nil {
		return false, fmt.Errorf("backfill telemetry rollup %s..%s: %w", through.Format(time.RFC3339), end.Format(time.RFC3339), err)
	}
	if _, err := tx.Exec(ctx, `UPDATE telemetry_rollup_state SET value = $1 WHERE key = 'backfill_done_through'`, end); err != nil {
		return false, fmt.Errorf("advance telemetry rollup backfill: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit telemetry rollup backfill: %w", err)
	}
	return !end.Before(until), nil
}

func (s *PostgresTelemetrySink) Close() error {
	s.closeOnce.Do(func() {
		close(s.stop)
		<-s.done
		<-s.backfillExited
		<-s.sessionHourExited
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.closeErr = s.flush()
		s.pool.Close()
	})
	return s.closeErr
}
