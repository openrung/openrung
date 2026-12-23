// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"openrung/internal/relay"
)

// accessService owns lease issuance and relay lease synchronisation: the
// store writes, the in-process wakeups that make long polls and applied waits
// prompt, and the HTTP handlers relays and operators call. It exists whenever
// the relay store implements AccessStore; the client-facing access endpoint
// that issues leases on behalf of users is layered on it separately.
type accessService struct {
	store    AccessStore
	notifier *leaseNotifier
	leaseTTL time.Duration
	// maxLeasesPerUser / maxLeasesPerRelay are the live-lease caps.
	maxLeasesPerUser  int
	maxLeasesPerRelay int
	// pollHold bounds a long poll with ?after=N.
	pollHold time.Duration
	// deltaLimit is the most changed leases a poll answers with as a delta;
	// past it the answer is the whole live set, which maxLeasesPerRelay
	// bounds, so a delta is never the larger answer.
	deltaLimit int
	// instance identifies this process in every lease answer; a cursor that
	// comes back without it was handed out by another process (see
	// relay.LeaseSyncResponse.Instance). It is per process, like notifier:
	// see newBrokerInstance before running more than one broker process.
	instance string
	now      func() time.Time
}

// newAccessService returns nil when the store has no access support, in
// which case no lease route is registered (an old-style relay-only store
// answers 404 on them, like every other optional surface).
func newAccessService(store RelayStore, cfg Config) *accessService {
	access, ok := store.(AccessStore)
	if !ok {
		return nil
	}
	ttl := cfg.AccessLeaseTTL
	if ttl == 0 {
		ttl = defaultAccessLeaseTTL
	}
	if ttl < minAccessLeaseTTL || ttl > maxAccessLeaseTTL {
		panic(fmt.Sprintf("broker: access lease TTL must be within [%s, %s]", minAccessLeaseTTL, maxAccessLeaseTTL))
	}
	perUser, perRelay := cfg.MaxLeasesPerUser, cfg.MaxLeasesPerRelay
	if perUser == 0 {
		perUser = defaultMaxLeasesPerUser
	}
	if perRelay == 0 {
		perRelay = defaultMaxLeasesPerRelay
	}
	if perUser < 1 || perRelay < 1 {
		panic("broker: lease caps must be positive")
	}
	return &accessService{
		store:             access,
		notifier:          newLeaseNotifier(),
		leaseTTL:          ttl,
		maxLeasesPerUser:  perUser,
		maxLeasesPerRelay: perRelay,
		pollHold:          leasePollHold,
		deltaLimit:        perRelay,
		instance:          newBrokerInstance(),
		now:               time.Now,
	}
}

// newBrokerInstance mints the random per-process value lease answers carry.
// Because it is per process, every restart costs each relay one snapshot, and
// several processes serving lease polls would refuse each other's cursors (nor
// do they share leaseNotifier wakeups); deploy/broker/README.md lists what
// would have to change before running more than one.
func newBrokerInstance() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("broker: mint lease sync instance: %v", err))
	}
	return hex.EncodeToString(b[:])
}

// issueLeases issues or extends the user's leases on relayIDs and wakes every
// relay whose desired set changed. New leases for an untargeted request stop
// short of the relay's cap, by the share kept for targeted ones
// (targetedLeaseReserve).
func (a *accessService) issueLeases(ctx context.Context, userID string, relayIDs []string, targeted bool) ([]Lease, error) {
	maxPerRelay := a.maxLeasesPerRelay
	if !targeted {
		maxPerRelay -= maxPerRelay / targetedLeaseReserve
	}
	result, err := a.store.IssueLeases(ctx, LeaseIssueRequest{
		UserID: userID, RelayIDs: relayIDs, TTL: a.leaseTTL,
		MaxPerUser: a.maxLeasesPerUser, MaxPerRelay: maxPerRelay,
	}, a.now().UTC())
	if err != nil {
		return nil, err
	}
	a.notifier.notifyChanged(result.ChangedRelayIDs...)
	return result.Leases, nil
}

// setUserStatus applies an operator decision and wakes the relays whose
// leases a disable revoked.
func (a *accessService) setUserStatus(ctx context.Context, id, status, reason string) (User, error) {
	user, changed, err := a.store.SetUserStatus(ctx, id, status, reason, a.now().UTC())
	if err != nil {
		return User{}, err
	}
	a.notifier.notifyChanged(changed...)
	return user, nil
}

// leaseBearer extracts the relay lease token presented as a bearer.
func leaseBearer(r *http.Request) string {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(token)
}

// leasePollHandler serves GET /api/v1/relays/{id}/leases[?after=N].
//
// Without `after` the relay has nothing applied (first poll of a session,
// after a re-registration, or after an apply that failed): answer at once
// with the whole live set marked as a snapshot, even an empty one at
// revision 0. A cursor without this process's instance counts as none. With
// `after=N` the relay has applied revision N, and the cursor is its
// acknowledgement: record it (waking access requests waiting for the
// relay to apply), then hold until the revision moves past N and answer with
// the changes after N — or with a snapshot when N is ahead of the broker or
// the changes outgrow a snapshot — or answer 204 when the hold elapses with
// nothing changed. Wrong token, unknown relay, legacy identityless rows and
// registrations that did not declare this lease sync protocol are all 404
// "relay not found" so the relay's re-registration path takes over.
func (a *accessService) leasePollHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		token := leaseBearer(r)
		if !relay.WellFormedRelayID(id) || token == "" {
			writeError(w, http.StatusNotFound, "relay not found")
			return
		}
		after := int64(-1)
		if raw := r.URL.Query().Get("after"); raw != "" {
			parsed, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || parsed < 0 {
				writeError(w, http.StatusBadRequest, "after must be a non-negative integer revision")
				return
			}
			after = parsed
			// A cursor another broker process handed out is no
			// acknowledgement: answer as if there were none.
			if r.URL.Query().Get("instance") != a.instance {
				after = -1
			}
		}

		if after >= 0 {
			// Recording the cursor authenticates the request before any
			// waiter state is allocated, so unknown relays and wrong tokens
			// retain nothing.
			revision, raised, err := a.store.RecordLeaseApplied(r.Context(), id, token, after, a.now().UTC())
			if err != nil {
				leaseReadFailed(w, id, err)
				return
			}
			if raised {
				a.notifier.notifyApplied(id)
			}
			deadline := time.Now().Add(a.pollHold)
			for revision == after {
				// Subscribe, then re-read: a change landing before the
				// subscription shows up in this read, and one landing after
				// it closes the channel we wait on. The subscription is
				// released on every exit so an abandoned hold leaves no
				// entry. A hold that ran out still reads once more, so a
				// change racing the deadline is answered rather than left to
				// the next poll.
				wake := a.notifier.changedC(id)
				revision, err = a.store.RelayLeaseRevision(r.Context(), id, token)
				if err != nil || revision != after {
					wake.release()
					if err != nil {
						leaseReadFailed(w, id, err)
						return
					}
					break
				}
				remaining := time.Until(deadline)
				if remaining <= 0 {
					wake.release()
					w.WriteHeader(http.StatusNoContent)
					return
				}
				hold := time.NewTimer(remaining)
				select {
				case <-wake.C:
				case <-hold.C:
				case <-r.Context().Done():
				}
				hold.Stop()
				wake.release()
				if r.Context().Err() != nil {
					return
				}
			}
		}

		now := a.now().UTC()
		changes, err := a.store.RelayLeaseChanges(r.Context(), id, token, after, a.deltaLimit, now)
		if err != nil {
			leaseReadFailed(w, id, err)
			return
		}
		writeJSON(w, http.StatusOK, leaseSyncResponse(changes, a.instance, now))
	}
}

// leaseReadFailed answers a failed lease store call: 404 for a request the
// guard refused, 503 for anything else.
func leaseReadFailed(w http.ResponseWriter, id string, err error) {
	if errors.Is(err, ErrRelayNotFound) {
		writeError(w, http.StatusNotFound, "relay not found")
		return
	}
	slog.Error("could not read relay lease changes", "relay_id", id, "error", err)
	writeError(w, http.StatusServiceUnavailable, "could not read relay leases")
}

func leaseSyncResponse(changes RelayLeaseChanges, instance string, now time.Time) relay.LeaseSyncResponse {
	entries := make([]relay.LeaseEntry, 0, len(changes.Leases))
	for _, lease := range changes.Leases {
		entries = append(entries, relay.LeaseEntry{ID: lease.ID, Credential: lease.Credential, ExpiresAt: lease.ExpiresAt})
	}
	return relay.LeaseSyncResponse{LeaseSync: relay.LeaseSyncVersion, Instance: instance, ServerTime: now, Revision: changes.Revision, Snapshot: changes.Snapshot, Leases: entries, Removed: changes.Removed}
}

// leaseView is the operator-facing lease record: enough to go from a relay
// log label to the user and the window, never the credential.
type leaseView struct {
	LeaseID   string     `json:"lease_id"`
	Label     string     `json:"label"`
	UserID    string     `json:"user_id"`
	RelayID   string     `json:"relay_id"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	RenewedAt time.Time  `json:"renewed_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	Revision  int64      `json:"revision"`
}

func leaseViewOf(lease Lease, now time.Time) leaseView {
	view := leaseView{
		LeaseID: lease.ID, Label: lease.Email(), UserID: lease.UserID, RelayID: lease.RelayID,
		CreatedAt: lease.CreatedAt, RenewedAt: lease.RenewedAt, ExpiresAt: lease.ExpiresAt, Revision: lease.Revision,
	}
	switch {
	case !lease.RevokedAt.IsZero():
		revokedAt := lease.RevokedAt
		view.RevokedAt = &revokedAt
		view.Status = "revoked"
	case !lease.ExpiresAt.After(now):
		view.Status = "expired"
	default:
		view.Status = "live"
	}
	return view
}

// adminLeaseHandler serves GET /admin/api/leases/{id}; id may be the bare
// lease ID or the relay-log label ("lease-<id>").
func (a *accessService) adminLeaseHandler(apiToken string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !bearerMatches(r, apiToken) {
			writeError(w, http.StatusUnauthorized, "missing or invalid operational API token")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimPrefix(r.PathValue("id"), relay.LeaseEmailPrefix)
		if !wellFormedLeaseID(id) {
			writeError(w, http.StatusNotFound, "lease not found")
			return
		}
		lease, err := a.store.LeaseByID(r.Context(), id)
		if errors.Is(err, ErrLeaseNotFound) {
			writeError(w, http.StatusNotFound, "lease not found")
			return
		}
		if err != nil {
			slog.Error("could not load lease", "lease_id", id, "error", err)
			writeError(w, http.StatusServiceUnavailable, "could not load lease")
			return
		}
		writeJSON(w, http.StatusOK, leaseViewOf(lease, a.now().UTC()))
	}
}
