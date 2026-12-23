// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/openrung/openrung/brokerapi"

	"openrung/internal/relay"
)

// Postgres LeaseStore. Schema lives in postgresSchema (postgres_store.go).
// Locking follows the contract in leases.go: user row first, then the
// affected relay_lease_state rows in sorted ID order, every change to a
// relay's set in one transaction that advances that relay's revision.

var _ AccessStore = (*PostgresStore)(nil)
var _ AccessStore = (*Store)(nil)

const leaseColumns = `id, user_id, relay_id, credential, created_at, renewed_at, expires_at, revoked_at, revision`

func (s *PostgresStore) IssueLeases(parent context.Context, req LeaseIssueRequest, now time.Time) (LeaseIssueResult, error) {
	req = req.normalized()
	ctx, cancel := context.WithTimeout(parent, postgresOperationTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return LeaseIssueResult{}, fmt.Errorf("begin lease issuance: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The user row lock serialises every multi-relay write for this user, so
	// two concurrent requests cannot both see "no live lease here" and insert
	// two leases on one relay.
	var status string
	err = tx.QueryRow(ctx, `SELECT status FROM users WHERE id = $1 FOR UPDATE`, req.UserID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return LeaseIssueResult{}, ErrUserNotFound
	}
	if err != nil {
		return LeaseIssueResult{}, fmt.Errorf("lock user: %w", err)
	}
	if status != brokerapi.UserStatusEnabled {
		return LeaseIssueResult{}, ErrUserDisabled
	}

	live, err := scanLeases(tx.Query(ctx, `
		SELECT `+leaseColumns+` FROM access_leases
		WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > $2
		ORDER BY id`, req.UserID, now))
	if err != nil {
		return LeaseIssueResult{}, fmt.Errorf("read live leases: %w", err)
	}
	plan, err := planLeaseIssue(req, live)
	if err != nil {
		return LeaseIssueResult{}, err
	}
	revisions, err := lockLeaseStates(ctx, tx, plan.affected, now)
	if err != nil {
		return LeaseIssueResult{}, err
	}

	// With every affected relay locked, capacity is exact; it decides which
	// creates are issuable, and only those count against the user's cap.
	eligible := make(map[string]bool, len(plan.create))
	for _, relayID := range plan.create {
		var count int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM access_leases
			WHERE relay_id = $1 AND revoked_at IS NULL AND expires_at > $2`, relayID, now).Scan(&count); err != nil {
			return LeaseIssueResult{}, fmt.Errorf("count relay leases: %w", err)
		}
		eligible[relayID] = count < req.MaxPerRelay
	}
	if req.RequireAll {
		if full := plan.fullRelays(eligible); len(full) > 0 {
			// The deferred rollback releases the locks and any new state rows.
			return LeaseIssueResult{FullRelayIDs: full}, nil
		}
	}
	victimsByRelay := plan.victims(eligible)

	var result LeaseIssueResult
	expiresAt := now.Add(req.TTL)
	for _, relayID := range plan.affected {
		revision := revisions[relayID] + 1
		changed := false
		if victims := victimsByRelay[relayID]; len(victims) > 0 {
			ids := make([]string, 0, len(victims))
			for _, victim := range victims {
				ids = append(ids, victim.ID)
			}
			if _, err := tx.Exec(ctx, `
				UPDATE access_leases SET revoked_at = $2, revision = $3
				WHERE id = ANY($1) AND revoked_at IS NULL`, ids, now, revision); err != nil {
				return LeaseIssueResult{}, fmt.Errorf("evict leases: %w", err)
			}
			changed = true
		}
		if extend, ok := plan.extend[relayID]; ok {
			lease, err := scanLease(tx.QueryRow(ctx, `
				UPDATE access_leases SET renewed_at = $2, expires_at = $3, revision = $4
				WHERE id = $1 RETURNING `+leaseColumns, extend.ID, now, expiresAt, revision))
			if err != nil {
				return LeaseIssueResult{}, fmt.Errorf("extend lease: %w", err)
			}
			result.Leases = append(result.Leases, lease)
			changed = true
		}
		if eligible[relayID] {
			id, err := newLeaseID()
			if err != nil {
				return LeaseIssueResult{}, err
			}
			credential, err := newLeaseCredential()
			if err != nil {
				return LeaseIssueResult{}, err
			}
			lease, err := scanLease(tx.QueryRow(ctx, `
				INSERT INTO access_leases (`+leaseColumns+`)
				VALUES ($1, $2, $3, $4, $5, $5, $6, NULL, $7)
				RETURNING `+leaseColumns, id, req.UserID, relayID, credential, now, expiresAt, revision))
			if err != nil {
				return LeaseIssueResult{}, fmt.Errorf("insert lease: %w", err)
			}
			result.Leases = append(result.Leases, lease)
			changed = true
		}
		if changed {
			if _, err := tx.Exec(ctx, `
				UPDATE relay_lease_state SET revision = $2, updated_at = $3 WHERE relay_id = $1`,
				relayID, revision, now); err != nil {
				return LeaseIssueResult{}, fmt.Errorf("advance relay revision: %w", err)
			}
			result.ChangedRelayIDs = append(result.ChangedRelayIDs, relayID)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return LeaseIssueResult{}, fmt.Errorf("commit lease issuance: %w", err)
	}
	return result, nil
}

// lockLeaseStates takes FOR UPDATE on the state rows of relayIDs in the given
// (sorted) order, creating missing rows at revision 0 first, and returns each
// relay's current revision. Every multi-relay writer locks in this order, so
// overlapping writers queue instead of deadlocking.
func lockLeaseStates(ctx context.Context, tx pgx.Tx, relayIDs []string, now time.Time) (map[string]int64, error) {
	revisions := make(map[string]int64, len(relayIDs))
	for _, relayID := range relayIDs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO relay_lease_state (relay_id, revision, applied_revision, updated_at)
			VALUES ($1, 0, 0, $2) ON CONFLICT (relay_id) DO NOTHING`, relayID, now); err != nil {
			return nil, fmt.Errorf("create relay lease state: %w", err)
		}
		var revision int64
		if err := tx.QueryRow(ctx, `SELECT revision FROM relay_lease_state WHERE relay_id = $1 FOR UPDATE`, relayID).Scan(&revision); err != nil {
			return nil, fmt.Errorf("lock relay lease state: %w", err)
		}
		revisions[relayID] = revision
	}
	return revisions, nil
}

// leaseRelayGuard matches the one registration a lease token authorizes:
// the relay's identity-bearing descriptor (aliased d) that declared the lease
// sync protocol this broker serves and holds the presented token. Its
// parameters are $1 relay ID, $2 lease token and $3 relay.LeaseSyncVersion.
const leaseRelayGuard = `d.id = $1 AND d.identity_public_key <> '' AND d.lease_token <> '' AND d.lease_token = $2 AND d.lease_sync = $3`

// leaseRelayRevisionQuery reads an authorized relay's revision and applied
// revision (0 for a relay without state).
const leaseRelayRevisionQuery = `
	SELECT COALESCE(s.revision, 0), COALESCE(s.applied_revision, 0)
	FROM relay_descriptors d
	LEFT JOIN relay_lease_state s ON s.relay_id = d.id
	WHERE ` + leaseRelayGuard

func (s *PostgresStore) RelayLeaseChanges(parent context.Context, relayID, leaseToken string, after int64, limit int, now time.Time) (RelayLeaseChanges, error) {
	ctx, cancel := context.WithTimeout(parent, postgresOperationTimeout)
	defer cancel()
	// One REPEATABLE READ snapshot covers the guard, the revision and the
	// leases, so an answer at revision N carries exactly the changes stamped
	// ≤ N — the property the relay's next cursor acknowledges.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return RelayLeaseChanges{}, fmt.Errorf("begin relay lease read: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var changes RelayLeaseChanges
	var applied int64
	err = tx.QueryRow(ctx, leaseRelayRevisionQuery, relayID, leaseToken, relay.LeaseSyncVersion).Scan(&changes.Revision, &applied)
	if errors.Is(err, pgx.ErrNoRows) {
		return RelayLeaseChanges{}, ErrRelayNotFound
	}
	if err != nil {
		return RelayLeaseChanges{}, fmt.Errorf("read relay lease state: %w", err)
	}
	if after >= 0 && after <= changes.Revision {
		// access_leases_relay_revision_idx serves the range; one row past
		// the limit is enough to know the delta overflows. The ORDER BY is
		// for the planner, not the caller: revisions count per relay, so the
		// table-wide statistics overestimate the range, and an unordered
		// LIMIT then reads the whole table instead of the index.
		changed, err := scanLeases(tx.Query(ctx, `
			SELECT `+leaseColumns+` FROM access_leases
			WHERE relay_id = $1 AND revision > $2
			ORDER BY revision
			LIMIT $3`, relayID, after, limit+1))
		if err != nil {
			return RelayLeaseChanges{}, fmt.Errorf("read relay lease changes: %w", err)
		}
		if len(changed) <= limit {
			changes.Leases, changes.Removed = splitLeaseChanges(changed, now)
			return changes, tx.Commit(ctx)
		}
	}
	changes.Snapshot = true
	changes.Leases, err = scanLeases(tx.Query(ctx, `
		SELECT `+leaseColumns+` FROM access_leases
		WHERE relay_id = $1 AND revoked_at IS NULL AND expires_at > $2
		ORDER BY id`, relayID, now))
	if err != nil {
		return RelayLeaseChanges{}, fmt.Errorf("read relay leases: %w", err)
	}
	return changes, tx.Commit(ctx)
}

func (s *PostgresStore) RelayLeaseRevision(parent context.Context, relayID, leaseToken string) (int64, error) {
	ctx, cancel := context.WithTimeout(parent, postgresOperationTimeout)
	defer cancel()
	var revision, applied int64
	err := s.pool.QueryRow(ctx, leaseRelayRevisionQuery, relayID, leaseToken, relay.LeaseSyncVersion).Scan(&revision, &applied)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrRelayNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("read relay lease revision: %w", err)
	}
	return revision, nil
}

func (s *PostgresStore) RecordLeaseApplied(parent context.Context, relayID, leaseToken string, applied int64, now time.Time) (int64, bool, error) {
	ctx, cancel := context.WithTimeout(parent, postgresOperationTimeout)
	defer cancel()
	// A plain read decides whether anything needs writing, so the common
	// idle re-poll (a cursor already recorded) takes no lock and writes
	// nothing.
	var revision, recorded int64
	err := s.pool.QueryRow(ctx, leaseRelayRevisionQuery, relayID, leaseToken, relay.LeaseSyncVersion).Scan(&revision, &recorded)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, ErrRelayNotFound
	}
	if err != nil {
		return 0, false, fmt.Errorf("read relay lease state: %w", err)
	}
	if applied <= recorded || applied > revision {
		return revision, false, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("begin lease applied write: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// FOR SHARE on the descriptor row orders this write against a
	// concurrent re-registration: the registration's upsert waits for the
	// share lock, or the guard re-evaluates against the new row and misses.
	// Either way a stale cursor can never land after the reset it would
	// undo.
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM relay_descriptors d WHERE `+leaseRelayGuard+` FOR SHARE`,
		relayID, leaseToken, relay.LeaseSyncVersion).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, ErrRelayNotFound
	}
	if err != nil {
		return 0, false, fmt.Errorf("check relay lease token: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE relay_lease_state SET applied_revision = $2, updated_at = $3
		WHERE relay_id = $1 AND applied_revision < $2 AND revision >= $2`, relayID, applied, now)
	if err != nil {
		return 0, false, fmt.Errorf("record lease applied revision: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, fmt.Errorf("commit lease applied revision: %w", err)
	}
	return revision, tag.RowsAffected() > 0, nil
}

func (s *PostgresStore) AppliedLeaseRevisions(parent context.Context, relayIDs []string) (map[string]int64, error) {
	applied := make(map[string]int64, len(relayIDs))
	for _, relayID := range relayIDs {
		applied[relayID] = 0
	}
	if len(relayIDs) == 0 {
		return applied, nil
	}
	ctx, cancel := context.WithTimeout(parent, postgresOperationTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT relay_id, applied_revision FROM relay_lease_state WHERE relay_id = ANY($1)`, relayIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var relayID string
		var revision int64
		if err := rows.Scan(&relayID, &revision); err != nil {
			return nil, err
		}
		applied[relayID] = revision
	}
	return applied, rows.Err()
}

func (s *PostgresStore) LeaseByID(parent context.Context, id string) (Lease, error) {
	ctx, cancel := context.WithTimeout(parent, postgresOperationTimeout)
	defer cancel()
	lease, err := scanLease(s.pool.QueryRow(ctx, `SELECT `+leaseColumns+` FROM access_leases WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Lease{}, ErrLeaseNotFound
	}
	return lease, err
}

// revokeUserLeases revokes the user's live leases inside tx, one revision
// step per relay in sorted order, and returns the affected relay IDs. The
// caller must already hold the user's row lock.
func revokeUserLeases(ctx context.Context, tx pgx.Tx, userID string, now time.Time) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT relay_id FROM access_leases
		WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > $2
		ORDER BY relay_id`, userID, now)
	if err != nil {
		return nil, fmt.Errorf("list user relays: %w", err)
	}
	var relayIDs []string
	for rows.Next() {
		var relayID string
		if err := rows.Scan(&relayID); err != nil {
			rows.Close()
			return nil, err
		}
		relayIDs = append(relayIDs, relayID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	revisions, err := lockLeaseStates(ctx, tx, relayIDs, now)
	if err != nil {
		return nil, err
	}
	for _, relayID := range relayIDs {
		revision := revisions[relayID] + 1
		if _, err := tx.Exec(ctx, `
			UPDATE access_leases SET revoked_at = $3, revision = $4
			WHERE user_id = $1 AND relay_id = $2 AND revoked_at IS NULL AND expires_at > $3`,
			userID, relayID, now, revision); err != nil {
			return nil, fmt.Errorf("revoke leases: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE relay_lease_state SET revision = $2, updated_at = $3 WHERE relay_id = $1`,
			relayID, revision, now); err != nil {
			return nil, fmt.Errorf("advance relay revision: %w", err)
		}
	}
	return relayIDs, nil
}

// leaseExpiryIndex serves pruneLeases, which otherwise reads every retained
// lease on each pass to find the few that aged out.
const leaseExpiryIndex = "access_leases_expires_at_idx"

// ensureLeaseExpiryIndex builds leaseExpiryIndex unless a valid one exists.
// It is not part of postgresSchema because it builds CONCURRENTLY (see
// ensureConcurrentIndex).
func (s *PostgresStore) ensureLeaseExpiryIndex(ctx context.Context) error {
	return ensureConcurrentIndex(ctx, s.pool, leaseExpiryIndex, `access_leases (expires_at)`)
}

// ensureConcurrentIndex builds the named index on `target` (a table and its
// column list, both compile-time strings) unless a valid one exists. It builds
// CONCURRENTLY, which keeps writes to the table flowing during the build but
// cannot run inside a schema transaction. A concurrent build that was
// interrupted leaves an invalid index that Postgres maintains and never uses,
// and IF NOT EXISTS would accept it, so one found here is dropped and built
// again.
func ensureConcurrentIndex(ctx context.Context, pool *pgxpool.Pool, name, target string) error {
	var valid bool
	err := pool.QueryRow(ctx,
		`SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, name).Scan(&valid)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fmt.Errorf("inspect index %s: %w", name, err)
	case valid:
		return nil
	default:
		if _, err := pool.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+name); err != nil {
			return fmt.Errorf("drop invalid index %s: %w", name, err)
		}
	}
	started := time.Now()
	if _, err := pool.Exec(ctx, `CREATE INDEX CONCURRENTLY IF NOT EXISTS `+name+` ON `+target); err != nil {
		return fmt.Errorf("build index %s: %w", name, err)
	}
	slog.Info("built index", "index", name, "elapsed", time.Since(started).Round(time.Millisecond).String())
	return nil
}

// pruneLeases drops leases past their retention; relay_lease_state is kept.
func (s *PostgresStore) pruneLeases(ctx context.Context, now time.Time) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM access_leases WHERE expires_at <= $1`, now.Add(-leaseRetention))
	return err
}

func scanLease(row pgx.Row) (Lease, error) {
	var lease Lease
	var revokedAt sql.NullTime
	if err := row.Scan(&lease.ID, &lease.UserID, &lease.RelayID, &lease.Credential, &lease.CreatedAt, &lease.RenewedAt, &lease.ExpiresAt, &revokedAt, &lease.Revision); err != nil {
		return Lease{}, err
	}
	lease.CreatedAt = lease.CreatedAt.UTC()
	lease.RenewedAt = lease.RenewedAt.UTC()
	lease.ExpiresAt = lease.ExpiresAt.UTC()
	if revokedAt.Valid {
		lease.RevokedAt = revokedAt.Time.UTC()
	}
	return lease, nil
}

func scanLeases(rows pgx.Rows, err error) ([]Lease, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var leases []Lease
	for rows.Next() {
		lease, err := scanLease(rows)
		if err != nil {
			return nil, err
		}
		leases = append(leases, lease)
	}
	return leases, rows.Err()
}
