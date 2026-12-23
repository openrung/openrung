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
// A session is in one of the two tables, never in both. PruneTelemetry moves it
// to the archive (archiveSessions), and a flush that has a new event for it
// brings it back first (telemetrySessionReturnStatement). The longer windows
// read the two tables as one (telemetryAllSessions).

// telemetrySessionWalkBlocks is how many blocks of telemetry_sessions one step
// of the walk in archiveSessions covers. A variable so tests can walk a small
// table in several steps.
var telemetrySessionWalkBlocks int64 = 2500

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

	// telemetrySessionsByBlock finds the sessions stored between two blocks.
	telemetrySessionsByBlock = `ctid >= $3 AND ctid < $4`

	// A flush that met a session on its way out would not find it in the archive
	// yet, and would start it afresh. So a move and a flush each begin their
	// transaction with one of these: flushes run beside each other but never
	// beside a move, whichever broker on the database they come from.
	telemetrySessionFlushLock = `SELECT pg_advisory_xact_lock_shared(hashtext('telemetry_sessions_archive'), 0)`
	telemetrySessionMoveLock  = `SELECT pg_advisory_xact_lock(hashtext('telemetry_sessions_archive'), 0)`
)

// telemetrySessionArchiveStatementFor moves sessions to the archive, looking
// for them where `scope` says. It takes those silent since before $1, unless a
// window that starts at $1 still holds them: a client whose clock runs ahead
// dates its events after their receipt, so its session stays in the window for
// up to maxTelemetryFutureSkew longer ($2 is the window's receipt bound, as in
// telemetryWindowArgs).
//
// The archive can already hold the session if a broker from before the archive
// ran in between and started it afresh. The later row then replaces it.
func telemetrySessionArchiveStatementFor(scope string) string {
	columns := strings.Join(telemetrySessionArchiveColumns, ", ")
	var replace []string
	for _, column := range telemetrySessionArchiveColumns {
		replace = append(replace, column+" = EXCLUDED."+column)
	}
	return `WITH aged AS (
	DELETE FROM telemetry_sessions
	WHERE ` + scope + ` AND last_seen_at < $1 AND NOT (last_seen_at > $2 AND last_occurred_at >= $1)
	RETURNING ` + columns + `
)
INSERT INTO telemetry_sessions_archive (` + columns + `)
SELECT ` + columns + ` FROM aged
ON CONFLICT (session_id) DO UPDATE SET ` + strings.Join(replace, ", ")
}

// telemetrySessionReturnStatement brings the archived ones among the sessions
// $1 back into telemetry_sessions, so that the events about to be merged add to
// what is known of them. The merge fills in what the archive does not keep: it
// sets last_seen_hour itself, and with no ordering columns to compare it takes
// every value the new events carry, which were received later. Only the
// session's start has to stand in for its first event, to keep its first client.
//
// The CTE is materialized so that only sessions missing from telemetry_sessions
// are looked up in the archive.
var telemetrySessionReturnStatement = func() string {
	columns := strings.Join(telemetrySessionArchiveColumns, ", ")
	return `WITH missing AS MATERIALIZED (
	SELECT id FROM unnest($1::text[]) AS id
	WHERE NOT EXISTS (SELECT 1 FROM telemetry_sessions WHERE session_id = id)
), returned AS (
	DELETE FROM telemetry_sessions_archive USING missing WHERE session_id = missing.id
	RETURNING ` + columns + `
)
INSERT INTO telemetry_sessions (` + columns + `, ` + strings.Join(telemetrySessionIPFields, ", ") + `, first_seen_at, first_occurred_at)
SELECT ` + columns + strings.Repeat(`, ''`, len(telemetrySessionIPFields)) + `, started_at, started_at FROM returned`
}()

// archiveSessions moves the sessions silent since before cutoff to the archive.
//
// The first pass of a process may find any number of them, up to a month's
// worth right after an upgrade from a broker without the archive, so it walks
// the table in block ranges: each range is one short statement, with a pause
// after it that leaves the disk to ingestion and the relay store. Every later
// pass finds what has aged since through last_seen_hour, in one statement. If
// that fails, the next pass walks again: what is due may have become too much
// for one statement.
//
// Nothing moves while the rollup backfill runs, which adds stored events to
// telemetry_sessions without looking in the archive.
func (s *PostgresTelemetrySink) archiveSessions(cutoff time.Time) error {
	if !s.rollupReady.Load() {
		return nil
	}
	if s.sessionsWalked {
		_, err := s.archiveSessionsIn(telemetrySessionsByHour, cutoff)
		s.sessionsWalked = err == nil
		return err
	}

	ctx, cancel := s.pruneContext(postgresTelemetryQueryTimeout)
	defer cancel()
	var blocks int64
	if err := s.pool.QueryRow(ctx, `SELECT pg_relation_size('telemetry_sessions') / current_setting('block_size')::bigint`).Scan(&blocks); err != nil {
		return fmt.Errorf("measure telemetry sessions: %w", err)
	}
	started, moved := time.Now(), int64(0)
	for block := int64(0); block < blocks; block += telemetrySessionWalkBlocks {
		archived, err := s.archiveSessionsIn(telemetrySessionsByBlock, cutoff,
			pgtype.TID{BlockNumber: uint32(block), Valid: true},
			pgtype.TID{BlockNumber: uint32(block + telemetrySessionWalkBlocks), Valid: true})
		if err != nil {
			return err
		}
		moved += archived
		select {
		case <-time.After(telemetryRollupBackfillPause):
		case <-s.stop:
			return nil
		}
	}
	s.sessionsWalked = true
	if moved > 0 {
		slog.Info("archived telemetry sessions", "sessions", moved, "elapsed", time.Since(started).Round(time.Millisecond).String())
	}
	return nil
}

// archiveSessionsIn runs one move, for the sessions in scope.
func (s *PostgresTelemetrySink) archiveSessionsIn(scope string, cutoff time.Time, scopeArgs ...any) (int64, error) {
	ctx, cancel := s.pruneContext(postgresTelemetryQueryTimeout)
	defer cancel()
	args := append([]any{cutoff, cutoff.Add(-maxTelemetryFutureSkew)}, scopeArgs...)
	var moved int64
	statements := &pgx.Batch{}
	statements.Queue(telemetrySessionMoveLock)
	statements.Queue(telemetrySessionArchiveStatementFor(scope), args...).Exec(func(result pgconn.CommandTag) error {
		moved = result.RowsAffected()
		return nil
	})
	if err := s.pool.SendBatch(ctx, statements).Close(); err != nil {
		return 0, fmt.Errorf("archive telemetry sessions: %w", err)
	}
	return moved, nil
}
