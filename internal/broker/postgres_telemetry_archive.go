// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// telemetry_sessions_archive holds the sessions that have been silent for
// longer than telemetryRetention, so that a dashboard window of up to that
// length finds only recent sessions in telemetry_sessions and does not read a
// month of them. They have lost their IP-level fields by then, so the archive
// has no columns for those.
//
// A session is in one of the two tables. PruneTelemetry moves it to the archive
// (archiveSessions), and a flush that has a new event for it brings it back
// first (telemetrySessionReturnStatement). A broker from before the archive,
// running beside this one or during a rollback, does not look there and starts
// the session again; the next PruneTelemetry here puts the two rows together
// (telemetrySessionReuniteStatementFor). The longer windows read the two tables as
// one (telemetryAllSessions).

// telemetrySessionWalkBlocks is how many blocks of telemetry_sessions one step
// of the walk in archiveSessions covers. A variable so tests can walk a small
// table in several steps.
var telemetrySessionWalkBlocks int64 = 2500

// telemetrySessionReuniteOverlap is how far before the previous pass of
// archiveSessions the next one begins to look for sessions that are in both
// tables: an event may wait in a broker's memory before it is stored.
const telemetrySessionReuniteOverlap = time.Hour

// telemetrySessionArchiveColumns are the archive's columns:
// telemetrySessionColumns without the IP-level ones.
var telemetrySessionArchiveColumns = func() []string {
	var columns []string
	for _, column := range strings.Split(telemetrySessionColumns, ",") {
		if column = strings.TrimSpace(column); !slices.Contains(telemetrySessionIPFields, column) {
			columns = append(columns, column)
		}
	}
	return columns
}()

// telemetryAllSessions is every session of both tables, with
// telemetrySessionColumns, as an item of a FROM clause. Postgres applies a
// query's conditions to each table on its own, so a lookup by session_id still
// goes through both primary keys.
var telemetryAllSessions = func() string {
	columns := strings.Join(telemetrySessionArchiveColumns, ", ")
	return `(
		SELECT ` + columns + `, ` + strings.Join(telemetrySessionIPFields, ", ") + `
		FROM telemetry_sessions
		UNION ALL
		SELECT ` + columns + strings.Repeat(`, ''::text`, len(telemetrySessionIPFields)) + `
		FROM telemetry_sessions_archive
	) AS all_sessions`
}()

const (
	// telemetrySessionsByHour finds the sessions that may have been silent
	// since before $1 through the last_seen_hour index. A missing or outdated
	// hour (see prepareSessionHour) only adds candidates, so the statement
	// still has to compare last_seen_at itself.
	telemetrySessionsByHour = `(last_seen_hour < $1 OR last_seen_hour IS NULL)`

	// telemetrySessionsStartedSince finds the sessions first seen since $1, also
	// through that index: their last event is no older. A broker from before
	// last_seen_hour leaves it empty.
	telemetrySessionsStartedSince = `(last_seen_hour > $1::timestamptz - interval '1 hour' OR last_seen_hour IS NULL) AND first_seen_at >= $1`

	// A flush that met a session on its way out would not find it in the archive
	// yet, and would start it afresh. So a move and a flush each begin their
	// transaction with one of these: flushes run beside each other but never
	// beside a move, whichever broker on the database they come from. Bringing
	// sessions back outside a flush counts as one.
	telemetrySessionFlushLock = `SELECT pg_advisory_xact_lock_shared(hashtext('telemetry_sessions_archive'), 0)`
	telemetrySessionMoveLock  = `SELECT pg_advisory_xact_lock(hashtext('telemetry_sessions_archive'), 0)`
)

// telemetrySessionsByBlock finds the sessions stored between two blocks, which
// are the parameters `from` and from+1.
func telemetrySessionsByBlock(from int) string {
	return fmt.Sprintf(`ctid >= $%d AND ctid < $%d`, from, from+1)
}

// telemetrySessionArchiveStatementFor moves sessions to the archive, looking
// for them where `scope` says. It takes those silent since before $1, unless a
// window that starts at $1 still holds them: a client whose clock runs ahead
// dates its events after their receipt, so its session stays in the window for
// up to maxTelemetryFutureSkew longer ($2 is the window's receipt bound, as in
// telemetryWindowArgs).
//
// Sessions that are in both tables have to be reunited first. One that was missed
// fails the statement on the archive's primary key, and with that the pass, so
// the next pass looks for them among all sessions.
func telemetrySessionArchiveStatementFor(scope string) string {
	columns := strings.Join(telemetrySessionArchiveColumns, ", ")
	return `WITH aged AS (
	DELETE FROM telemetry_sessions
	WHERE ` + scope + ` AND last_seen_at < $1 AND NOT (last_seen_at > $2 AND last_occurred_at >= $1)
	RETURNING ` + columns + `
)
INSERT INTO telemetry_sessions_archive (` + columns + `)
SELECT ` + columns + ` FROM aged`
}

// telemetrySessionReturnStatementFor brings the archived ones among the sessions
// that `wanted` selects back into telemetry_sessions, and merges each with the
// row it may find there. The archive does not say when a value was supplied, so
// all of a session's are dated to its last event: whatever is in the other
// table, or merged later, was received after that. Its start stands in for its
// first event, to keep its first client.
//
// The IDs are gathered in an array so that Postgres looks them up in the archive
// one by one. It would read all of a large archive to join a long list with it.
func telemetrySessionReturnStatementFor(wanted string) string {
	columns := slices.Clone(telemetrySessionArchiveColumns)
	values := slices.Clone(telemetrySessionArchiveColumns)
	set := func(column, value string) {
		columns, values = append(columns, column), append(values, value)
	}
	supplied := func(column, condition string) {
		set(column+"_at", `CASE WHEN `+condition+` THEN last_seen_at END`)
		set(column+"_occurred_at", `CASE WHEN `+condition+` THEN last_occurred_at END`)
	}
	set("first_seen_at", "started_at")
	set("first_occurred_at", "started_at")
	supplied("relay", `relay_id <> ''`)
	supplied("ended", `ended_duration_ms <> 0`)
	for _, field := range telemetrySessionLatestFields {
		if slices.Contains(telemetrySessionIPFields, field.column) {
			set(field.column, `''`)
		} else {
			supplied(field.column, field.column+` <> ''`)
		}
	}
	return `WITH returned AS (
	DELETE FROM telemetry_sessions_archive WHERE session_id = ANY (ARRAY(
		` + wanted + `
	))
	RETURNING ` + strings.Join(telemetrySessionArchiveColumns, ", ") + `
)
INSERT INTO telemetry_sessions AS t (` + strings.Join(columns, ", ") + `)
SELECT ` + strings.Join(values, ", ") + ` FROM returned
ON CONFLICT (session_id) DO UPDATE SET
		` + telemetrySessionMerge
}

// telemetrySessionReturnStatement brings the sessions $1 back if they are
// archived, so that the events a flush is about to merge add to what is known
// of them.
var telemetrySessionReturnStatement = telemetrySessionReturnStatementFor(`
		SELECT id FROM unnest($1::text[]) AS id
		WHERE NOT EXISTS (SELECT 1 FROM telemetry_sessions WHERE session_id = id)`)

// telemetrySessionReuniteStatementFor brings the sessions back that are in both
// tables, looking for them in telemetry_sessions where `scope` says.
func telemetrySessionReuniteStatementFor(scope string) string {
	return telemetrySessionReturnStatementFor(`SELECT session_id FROM telemetry_sessions WHERE ` + scope)
}

// archiveSessions moves the sessions silent for longer than telemetryRetention
// to the archive, and reunites those that are in both tables.
//
// The first pass of a process may find any number of them, up to a month's
// worth right after an upgrade from a broker without the archive, so it walks
// the table in block ranges: each range takes short statements, with a pause
// after them that leaves the disk to ingestion and the relay store. Every later
// pass takes one statement each for what has aged and what was started again
// since the previous one, through last_seen_hour. If a pass fails, the next one
// walks again: what is due may have become too much for one statement.
//
// Nothing moves while the rollup backfill runs, which adds stored events to
// telemetry_sessions without looking in the archive.
func (s *PostgresTelemetrySink) archiveSessions(now time.Time) error {
	if !s.rollupReady.Load() {
		return nil
	}
	cutoff, previous := now.Add(-telemetryRetention), s.sessionsArchivedAt
	s.sessionsArchivedAt = time.Time{} // until this pass is through
	if previous.IsZero() {
		if done, err := s.archiveAllSessions(cutoff); !done {
			return err
		}
	} else {
		if err := s.reuniteSessionsIn(telemetrySessionsStartedSince, previous.Add(-telemetrySessionReuniteOverlap)); err != nil {
			return err
		}
		if _, err := s.archiveSessionsIn(telemetrySessionsByHour, cutoff); err != nil {
			return err
		}
	}
	s.sessionsArchivedAt = now
	return nil
}

// archiveAllSessions is a pass that walks telemetry_sessions from end to end. It
// is not done if the sink closes meanwhile.
func (s *PostgresTelemetrySink) archiveAllSessions(cutoff time.Time) (done bool, err error) {
	ctx, cancel := s.pruneContext(postgresTelemetryQueryTimeout)
	defer cancel()
	var blocks int64
	if err := s.pool.QueryRow(ctx, `SELECT pg_relation_size('telemetry_sessions') / current_setting('block_size')::bigint`).Scan(&blocks); err != nil {
		return false, fmt.Errorf("measure telemetry sessions: %w", err)
	}
	started, moved := time.Now(), int64(0)
	for block := int64(0); block < blocks; block += telemetrySessionWalkBlocks {
		from := pgtype.TID{BlockNumber: uint32(block), Valid: true}
		to := pgtype.TID{BlockNumber: uint32(block + telemetrySessionWalkBlocks), Valid: true}
		if err := s.reuniteSessionsIn(telemetrySessionsByBlock(1), from, to); err != nil {
			return false, err
		}
		archived, err := s.archiveSessionsIn(telemetrySessionsByBlock(3), cutoff, from, to)
		if err != nil {
			return false, err
		}
		moved += archived
		select {
		case <-time.After(telemetryRollupBackfillPause):
		case <-s.stop:
			return false, nil
		}
	}
	if moved > 0 {
		slog.Info("archived telemetry sessions", "sessions", moved, "elapsed", time.Since(started).Round(time.Millisecond).String())
	}
	return true, nil
}

// archiveSessionsIn moves the sessions in scope that have been silent since
// before cutoff, and returns how many it moved.
func (s *PostgresTelemetrySink) archiveSessionsIn(scope string, cutoff time.Time, scopeArgs ...any) (int64, error) {
	args := append([]any{cutoff, cutoff.Add(-maxTelemetryFutureSkew)}, scopeArgs...)
	moved, err := s.execLocked(postgresTelemetryQueryTimeout, telemetrySessionMoveLock, telemetrySessionArchiveStatementFor(scope), args...)
	if err != nil {
		return 0, fmt.Errorf("archive telemetry sessions: %w", err)
	}
	return moved, nil
}

// reuniteSessionsIn reunites the sessions in scope that are in both tables.
func (s *PostgresTelemetrySink) reuniteSessionsIn(scope string, scopeArgs ...any) error {
	reunited, err := s.execLocked(postgresTelemetrySessionPruneTimeout, telemetrySessionFlushLock, telemetrySessionReuniteStatementFor(scope), scopeArgs...)
	if err != nil {
		return fmt.Errorf("reunite telemetry sessions: %w", err)
	}
	if reunited > 0 {
		slog.Info("reunited telemetry sessions that an earlier broker version started again", "sessions", reunited)
	}
	return nil
}

// execLocked runs a statement in a transaction that begins with lock, and
// returns how many rows it wrote.
func (s *PostgresTelemetrySink) execLocked(timeout time.Duration, lock, statement string, args ...any) (rows int64, err error) {
	ctx, cancel := s.pruneContext(timeout)
	defer cancel()
	statements := &pgx.Batch{}
	statements.Queue(lock)
	statements.Queue(statement, args...).Exec(func(result pgconn.CommandTag) error {
		rows = result.RowsAffected()
		return nil
	})
	err = s.pool.SendBatch(ctx, statements).Close()
	return rows, err
}
