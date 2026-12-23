// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"openrung/internal/relay"
)

// Access leases (ADR-006 "Client enrollment and relay authorization").
//
// A lease is one broker-issued, short-lived VLESS credential for one (user,
// relay) pair. Relays install leases through their Xray management API and
// learn what to change through an outbound long poll; disabling a user
// revokes their leases, and the next poll removes the credentials.
//
// Synchronisation contract (shared by both stores):
//   - every change to a relay's desired set — issue, renewal, revocation, cap
//     eviction — runs in one transaction that locks that relay's
//     relay_lease_state row, advances its revision by one and stamps the new
//     revision on every lease it touched, revoked ones included: a revoked
//     row is the tombstone that tells the relay to remove the credential;
//   - multi-relay writes lock the user first, compute the complete affected
//     relay set (requested relays and eviction victims' relays), then lock
//     those state rows in sorted ID order;
//   - a poll answer is read in one snapshot with the revision: either the
//     relay's whole live set, or every lease stamped after the poll's cursor
//     (live ones to install, the rest to remove), so a relay that applied the
//     answer at revision N has applied every change stamped ≤ N, and its
//     next poll's cursor N is the acknowledgement the broker records;
//   - expiry is not a revision change: relays expire leases locally, and a
//     lease that expired before a delta reached the relay is listed as
//     removed. Tombstones are retained for leaseRetention past their expiry,
//     far longer than any relay keeps a lease, so pruning one never hides a
//     removal from a relay still holding the credential;
//   - relay_lease_state outlives descriptors: Prune and the endpoint-move
//     delete in Register never touch it, and a registration that mints a new
//     relay lease token resets applied_revision to 0, so the new session's
//     first poll takes a snapshot and nothing is relied upon before it
//     acknowledges one.

const (
	defaultAccessLeaseTTL = time.Hour
	minAccessLeaseTTL     = time.Minute
	maxAccessLeaseTTL     = 24 * time.Hour

	defaultMaxLeasesPerUser  = 10
	defaultMaxLeasesPerRelay = 4000

	// targetedLeaseReserve is the share (one in N) of a relay's lease cap
	// kept for requests that name the relay or its country. An untargeted
	// request takes another relay instead; one that names its target cannot.
	targetedLeaseReserve = 5

	// leaseRetention keeps expired and revoked leases resolvable through the
	// operational API for as long as relay logs plausibly refer to them.
	leaseRetention = 7 * 24 * time.Hour

	leaseIDBytes = 16

	// leasePollHold is how long GET /api/v1/relays/{id}/leases?after=N waits
	// for a change before answering 204. It sits well under the broker's
	// 2-minute server timeouts and CloudFront's 30 s origin timeout (relays
	// talk to the origin directly, but the margin is cheap).
	leasePollHold = 20 * time.Second
)

var (
	ErrUserDisabled  = errors.New("user is disabled")
	ErrLeaseNotFound = errors.New("lease not found")
	// ErrLeaseCapExceeded is returned when a request asks for more relays
	// than one user may hold live leases on, so no eviction could satisfy it.
	ErrLeaseCapExceeded = errors.New("request exceeds the per-user lease cap")
)

// Lease is one issued per-client credential.
type Lease struct {
	ID         string
	UserID     string
	RelayID    string
	Credential string
	CreatedAt  time.Time
	// RenewedAt is the last issue or extension; the per-user cap evicts the
	// least recently renewed leases first.
	RenewedAt time.Time
	ExpiresAt time.Time
	// RevokedAt is zero while the lease has not been revoked.
	RevokedAt time.Time
	// Revision is the relay's revision at this lease's last change.
	Revision int64
}

// Live reports whether the lease should currently be accepted.
func (l Lease) Live(now time.Time) bool {
	return l.RevokedAt.IsZero() && l.ExpiresAt.After(now)
}

// Email is the Xray user label relays install the lease under.
func (l Lease) Email() string {
	return relay.LeaseEmailPrefix + l.ID
}

// RelayLeaseChanges is what one lease poll hands a relay, read in one
// snapshot with the relay's revision.
type RelayLeaseChanges struct {
	Revision int64
	// Snapshot marks Leases as the relay's whole live set; otherwise Leases
	// and Removed are the changes after the poll's cursor.
	Snapshot bool
	// Leases are live leases, sorted by ID.
	Leases []Lease
	// Removed are the IDs, sorted, of leases stamped after the cursor that
	// are no longer live (revoked, or expired). Empty in a snapshot.
	Removed []string
}

// splitLeaseChanges sorts leases stamped after a cursor into the live ones
// and the IDs of the rest, both sorted by ID.
func splitLeaseChanges(changed []Lease, now time.Time) ([]Lease, []string) {
	var live []Lease
	var removed []string
	for _, lease := range changed {
		if lease.Live(now) {
			live = append(live, lease)
		} else {
			removed = append(removed, lease.ID)
		}
	}
	sort.Slice(live, func(i, j int) bool { return live[i].ID < live[j].ID })
	sort.Strings(removed)
	return live, removed
}

// LeaseIssueRequest parameterises IssueLeases.
type LeaseIssueRequest struct {
	UserID string
	// RelayIDs are the relays the client wants a lease on; duplicates are
	// ignored.
	RelayIDs []string
	TTL      time.Duration
	// MaxPerUser caps a user's live leases across the fleet; MaxPerRelay caps
	// one relay's live leases. Zero applies the defaults.
	MaxPerUser  int
	MaxPerRelay int
	// RequireAll leaves the store unchanged if any new lease cannot fit.
	// The caller can then replace full relays before committing the page.
	RequireAll bool
}

func (r LeaseIssueRequest) normalized() LeaseIssueRequest {
	if r.TTL <= 0 {
		r.TTL = defaultAccessLeaseTTL
	}
	if r.MaxPerUser <= 0 {
		r.MaxPerUser = defaultMaxLeasesPerUser
	}
	if r.MaxPerRelay <= 0 {
		r.MaxPerRelay = defaultMaxLeasesPerRelay
	}
	r.RelayIDs = sortedUnique(r.RelayIDs)
	return r
}

// LeaseIssueResult is what IssueLeases hands back: the leases now live on the
// requested relays (a relay at its cap yields none) and every relay whose
// desired set changed, which the caller wakes.
type LeaseIssueResult struct {
	Leases []Lease
	// ChangedRelayIDs is sorted and includes eviction victims' relays.
	ChangedRelayIDs []string
	// FullRelayIDs is set only when RequireAll prevented issuance. In that
	// case both Leases and ChangedRelayIDs are empty.
	FullRelayIDs []string
}

// LeaseStore is the lease half of AccessStore, split out for documentation;
// AccessStore embeds it so one assertion covers both.
type LeaseStore interface {
	// IssueLeases gives the user a live lease on every requested relay in
	// one transaction: a live lease on a requested relay is extended to
	// now+TTL keeping its credential, otherwise — after evicting the least
	// recently renewed leases outside the request when the user is at
	// MaxPerUser — a new lease is inserted unless the relay already holds
	// MaxPerRelay live leases, in which case that relay is skipped.
	// With RequireAll, a full relay instead returns the full relay IDs
	// without issuing, extending or evicting any leases.
	// ErrUserNotFound, ErrUserDisabled and ErrLeaseCapExceeded are the
	// refusals; nothing changes on any error.
	IssueLeases(ctx context.Context, req LeaseIssueRequest, now time.Time) (LeaseIssueResult, error)
	// RelayLeaseChanges reads, in one snapshot with the relay's revision,
	// what a relay that applied revision after must change: every lease
	// stamped above after, live ones as Leases and the rest as Removed. It
	// answers with the whole live set and Snapshot set instead when after is
	// negative (nothing applied yet), above the revision (the store went
	// back, as after a restored backup), or when more than limit leases
	// changed; limit must be positive. The lease token must match the relay's current
	// identity-bearing, lease-capable registration; anything else (unknown
	// relay, wrong token, legacy identityless row, a registration that did
	// not declare relay.LeaseSyncVersion) is ErrRelayNotFound.
	RelayLeaseChanges(ctx context.Context, relayID, leaseToken string, after int64, limit int, now time.Time) (RelayLeaseChanges, error)
	// RelayLeaseRevision returns the relay's current revision under the same
	// guard: the cheap read a held poll waits on.
	RelayLeaseRevision(ctx context.Context, relayID, leaseToken string) (int64, error)
	// RecordLeaseApplied records applied — a poll's cursor — as the
	// revision the relay has applied, under the same guard, and returns the
	// relay's current revision. applied_revision only rises, a cursor above
	// the current revision (one from before a restored backup) is ignored,
	// and nothing is written unless the value rises; raised reports a write.
	// A re-registration's reset of applied_revision is ordered against the
	// write, so a superseded token's cursor never lands after the reset.
	RecordLeaseApplied(ctx context.Context, relayID, leaseToken string, applied int64, now time.Time) (revision int64, raised bool, err error)
	// AppliedLeaseRevisions returns applied_revision per relay (0 for relays
	// without state).
	AppliedLeaseRevisions(ctx context.Context, relayIDs []string) (map[string]int64, error)
	// LeaseByID resolves a lease label to its record, live or not, for as
	// long as it is retained. ErrLeaseNotFound otherwise.
	LeaseByID(ctx context.Context, id string) (Lease, error)
}

// leaseStateRow is the in-memory relay_lease_state row.
type leaseStateRow struct {
	revision int64
	applied  int64
}

func newLeaseID() (string, error) {
	var b [leaseIDBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// wellFormedLeaseID reports whether id has the shape newLeaseID mints.
func wellFormedLeaseID(id string) bool {
	if len(id) != 2*leaseIDBytes {
		return false
	}
	for _, c := range []byte(id) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// newLeaseCredential mints a random version-4 UUID, the VLESS client ID form
// xray accepts.
func newLeaseCredential() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func sortedUnique(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// leaseNotifier wakes long polls and applied waiters in process. It is a hint,
// not state: a woken waiter re-reads the store, which is the truth, and a
// missed wakeup costs at most one poll hold. Entries exist only while someone
// waits: a subscriber that leaves without a broadcast releases its
// subscription, so unauthenticated or abandoned requests retain nothing.
type leaseNotifier struct {
	mu      sync.Mutex
	changed map[string]*leaseWaiters
	applied map[string]*leaseWaiters
}

// leaseWaiters is one generation of subscribers to one key.
type leaseWaiters struct {
	ch   chan struct{}
	refs int
}

// leaseSubscription is one subscriber's handle: C closes on the next
// broadcast; release drops the subscription (idempotent, safe after a
// broadcast).
type leaseSubscription struct {
	C       <-chan struct{}
	release func()
}

func newLeaseNotifier() *leaseNotifier {
	return &leaseNotifier{changed: make(map[string]*leaseWaiters), applied: make(map[string]*leaseWaiters)}
}

// changedC subscribes to the next desired-set change of relayID. Subscribe
// before re-reading the set so a change between the read and the wait cannot
// be lost, and release the subscription when done waiting.
func (n *leaseNotifier) changedC(relayID string) leaseSubscription {
	return subscribe(&n.mu, n.changed, relayID)
}

// notifyChanged wakes every waiter on the relays' desired sets.
func (n *leaseNotifier) notifyChanged(relayIDs ...string) {
	broadcast(&n.mu, n.changed, relayIDs)
}

// appliedC subscribes to the next rise of relayID's applied revision.
func (n *leaseNotifier) appliedC(relayID string) leaseSubscription {
	return subscribe(&n.mu, n.applied, relayID)
}

// notifyApplied wakes every waiter on the relay's applied revision.
func (n *leaseNotifier) notifyApplied(relayID string) {
	broadcast(&n.mu, n.applied, []string{relayID})
}

// waiting reports how many keys currently have subscribers (tests).
func (n *leaseNotifier) waiting() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.changed) + len(n.applied)
}

func subscribe(mu *sync.Mutex, waiters map[string]*leaseWaiters, key string) leaseSubscription {
	mu.Lock()
	defer mu.Unlock()
	entry, ok := waiters[key]
	if !ok {
		entry = &leaseWaiters{ch: make(chan struct{})}
		waiters[key] = entry
	}
	entry.refs++
	released := false
	return leaseSubscription{C: entry.ch, release: func() {
		mu.Lock()
		defer mu.Unlock()
		if released {
			return
		}
		released = true
		entry.refs--
		// Only the generation still registered is removable; a broadcast
		// already dropped and replaced closed ones.
		if entry.refs == 0 && waiters[key] == entry {
			delete(waiters, key)
		}
	}}
}

func broadcast(mu *sync.Mutex, waiters map[string]*leaseWaiters, keys []string) {
	mu.Lock()
	defer mu.Unlock()
	for _, key := range keys {
		if entry, ok := waiters[key]; ok {
			close(entry.ch)
			delete(waiters, key)
		}
	}
}
