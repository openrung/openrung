// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"

	"openrung/internal/relay"
)

// leaseTestStore is a store that can both register relays and hold leases;
// the in-memory Store and PostgresStore both qualify.
type leaseTestStore interface {
	RelayStore
	AccessStore
}

func TestLeaseStoreConformance(t *testing.T) {
	t.Run("memory", func(t *testing.T) { leaseStoreConformance(t, NewStore()) })
	t.Run("postgres", func(t *testing.T) { leaseStoreConformance(t, newTestPostgresStore(t)) })
}

func TestLeaseStoreSurvivesDescriptorDeletion(t *testing.T) {
	t.Run("memory", func(t *testing.T) { leaseStateSurvivesDescriptorDeletion(t, NewStore()) })
	t.Run("postgres", func(t *testing.T) { leaseStateSurvivesDescriptorDeletion(t, newTestPostgresStore(t)) })
}

func TestLeaseStoreConcurrency(t *testing.T) {
	t.Run("memory", func(t *testing.T) { leaseStoreConcurrency(t, NewStore()) })
	t.Run("postgres", func(t *testing.T) { leaseStoreConcurrency(t, newTestPostgresStore(t)) })
}

func TestLeaseStoreDeltas(t *testing.T) {
	t.Run("memory", func(t *testing.T) { leaseStoreDeltas(t, NewStore()) })
	t.Run("postgres", func(t *testing.T) { leaseStoreDeltas(t, newTestPostgresStore(t)) })
}

func TestLeaseStoreDeadlockFreedom(t *testing.T) {
	t.Run("memory", func(t *testing.T) { leaseStoreDeadlockFreedom(t, NewStore()) })
	t.Run("postgres", func(t *testing.T) { leaseStoreDeadlockFreedom(t, newTestPostgresStore(t)) })
}

// identitySeed returns a distinct, valid identity seed per letter.
func identitySeed(c byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{c}, 32))
}

// registerLeaseRelay registers an identity-bearing, lease-capable relay at
// its own endpoint and returns the descriptor (with its lease token).
func registerLeaseRelay(t *testing.T, store RelayStore, seed byte, host string, now time.Time) relay.Descriptor {
	t.Helper()
	req := signedIdentityRequest(t, identitySeed(seed), func(r *relay.RegisterRequest) {
		r.PublicHost = host
		r.LeaseSync = relay.LeaseSyncVersion
	}, now)
	desc, err := store.Register(req, now, 3*time.Minute)
	if err != nil {
		t.Fatalf("register relay %s: %v", host, err)
	}
	if desc.LeaseToken == "" || !desc.LeaseCapable {
		t.Fatalf("identity registration with lease_sync: token %q, lease_capable %v", desc.LeaseToken, desc.LeaseCapable)
	}
	return desc
}

// testLeaseSet is a relay's whole live set with its revision and applied
// revision, as the tests below inspect it.
type testLeaseSet struct {
	Revision        int64
	AppliedRevision int64
	Leases          []Lease
}

// readLeaseSet reads the relay's snapshot (the whole live set) and its
// applied revision.
func readLeaseSet(store AccessStore, ctx context.Context, relayID, leaseToken string, now time.Time) (testLeaseSet, error) {
	changes, err := store.RelayLeaseChanges(ctx, relayID, leaseToken, -1, 1, now)
	if err != nil {
		return testLeaseSet{}, err
	}
	if !changes.Snapshot || len(changes.Removed) != 0 {
		return testLeaseSet{}, fmt.Errorf("a cursorless read was not a snapshot: %+v", changes)
	}
	applied, err := store.AppliedLeaseRevisions(ctx, []string{relayID})
	if err != nil {
		return testLeaseSet{}, err
	}
	return testLeaseSet{Revision: changes.Revision, AppliedRevision: applied[relayID], Leases: changes.Leases}, nil
}

// recordApplied records a poll cursor and drops the revision it returns.
func recordApplied(store AccessStore, ctx context.Context, relayID, leaseToken string, applied int64, now time.Time) error {
	_, _, err := store.RecordLeaseApplied(ctx, relayID, leaseToken, applied, now)
	return err
}

func enrollLeaseUser(t *testing.T, store AccessStore, now time.Time) User {
	t.Helper()
	canonical, err := brokerapi.CanonicalUserPublicKey(&newUserKey(t).PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	user, _, err := store.AuthenticateUser(context.Background(), canonical, "lease-src", nil, nil, now)
	if err != nil {
		t.Fatalf("enroll user: %v", err)
	}
	return user
}

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func leaseIDs(leases []Lease) []string {
	ids := make([]string, 0, len(leases))
	for _, lease := range leases {
		ids = append(ids, lease.ID)
	}
	sort.Strings(ids)
	return ids
}

func leaseStoreConformance(t *testing.T, store leaseTestStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	ttl := time.Hour

	relayA := registerLeaseRelay(t, store, 'A', "a.example.com", now)
	relayB := registerLeaseRelay(t, store, 'B', "b.example.com", now)
	legacy, err := store.Register(validRegisterRequest(), now, 3*time.Minute)
	if err != nil {
		t.Fatalf("register legacy relay: %v", err)
	}
	if legacy.LeaseCapable {
		t.Fatal("a legacy identityless registration must never be lease-capable")
	}
	user := enrollLeaseUser(t, store, now)

	// A fresh relay has an empty set at revision 0; the guard refuses wrong
	// tokens and legacy rows alike with ErrRelayNotFound.
	set, err := readLeaseSet(store, ctx, relayA.ID, relayA.LeaseToken, now)
	if err != nil || set.Revision != 0 || set.AppliedRevision != 0 || len(set.Leases) != 0 {
		t.Fatalf("fresh set = %+v, %v", set, err)
	}
	if _, err := readLeaseSet(store, ctx, relayA.ID, "lease_wrong", now); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("wrong token: %v", err)
	}
	if _, err := readLeaseSet(store, ctx, legacy.ID, "", now); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("legacy row: %v", err)
	}
	if _, err := readLeaseSet(store, ctx, "relay_"+strings.Repeat("0", 32), relayA.LeaseToken, now); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("unknown relay: %v", err)
	}

	// Issue on two relays: one lease each, both relays at revision 1.
	issue := func(userID string, relayIDs []string, at time.Time, maxPerUser, maxPerRelay int) (LeaseIssueResult, error) {
		return store.IssueLeases(ctx, LeaseIssueRequest{UserID: userID, RelayIDs: relayIDs, TTL: ttl, MaxPerUser: maxPerUser, MaxPerRelay: maxPerRelay}, at)
	}
	first, err := issue(user.ID, []string{relayB.ID, relayA.ID, relayA.ID}, now, 10, 2000)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if len(first.Leases) != 2 || !equalStrings(first.ChangedRelayIDs, sortedUnique([]string{relayA.ID, relayB.ID})) {
		t.Fatalf("first issue = %+v", first)
	}
	byRelay := map[string]Lease{}
	for _, lease := range first.Leases {
		byRelay[lease.RelayID] = lease
		if !wellFormedLeaseID(lease.ID) || !uuidV4.MatchString(lease.Credential) || lease.UserID != user.ID {
			t.Fatalf("lease shape = %+v", lease)
		}
		if lease.Revision != 1 || !lease.CreatedAt.Equal(now) || !lease.RenewedAt.Equal(now) || !lease.ExpiresAt.Equal(now.Add(ttl)) || !lease.RevokedAt.IsZero() {
			t.Fatalf("lease stamps = %+v", lease)
		}
	}
	set, err = readLeaseSet(store, ctx, relayA.ID, relayA.LeaseToken, now)
	if err != nil || set.Revision != 1 || len(set.Leases) != 1 || set.Leases[0].ID != byRelay[relayA.ID].ID {
		t.Fatalf("relay A set = %+v, %v", set, err)
	}

	// Renewal keeps the credential and the ID, extends the expiry, advances
	// only the renewed relay.
	later := now.Add(10 * time.Minute)
	renewed, err := issue(user.ID, []string{relayA.ID}, later, 10, 2000)
	if err != nil || len(renewed.Leases) != 1 || !equalStrings(renewed.ChangedRelayIDs, []string{relayA.ID}) {
		t.Fatalf("renew = %+v, %v", renewed, err)
	}
	if got, want := renewed.Leases[0], byRelay[relayA.ID]; got.ID != want.ID || got.Credential != want.Credential || !got.ExpiresAt.Equal(later.Add(ttl)) || !got.RenewedAt.Equal(later) || !got.CreatedAt.Equal(now) || got.Revision != 2 {
		t.Fatalf("renewed lease = %+v, original %+v", got, want)
	}
	set, _ = readLeaseSet(store, ctx, relayB.ID, relayB.LeaseToken, later)
	if set.Revision != 1 {
		t.Fatalf("relay B revision after renewing A = %d, want 1", set.Revision)
	}

	// Per-user cap: with 2 live leases (A renewed later, B older) and cap 3,
	// asking for two new relays evicts exactly one — the least recently
	// renewed lease outside the request, B — and bumps B's revision.
	relayC, relayD := "relay_"+strings.Repeat("c", 32), "relay_"+strings.Repeat("d", 32)
	capped, err := issue(user.ID, []string{relayC, relayD}, later.Add(time.Minute), 3, 2000)
	if err != nil || len(capped.Leases) != 2 {
		t.Fatalf("capped issue = %+v, %v", capped, err)
	}
	if !equalStrings(capped.ChangedRelayIDs, sortedUnique([]string{relayB.ID, relayC, relayD})) {
		t.Fatalf("changed relays = %v, want B (victim), C, D", capped.ChangedRelayIDs)
	}
	evicted, err := store.LeaseByID(ctx, byRelay[relayB.ID].ID)
	if err != nil || !evicted.RevokedAt.Equal(later.Add(time.Minute)) || evicted.Revision != 2 {
		t.Fatalf("evicted lease = %+v, %v", evicted, err)
	}
	set, _ = readLeaseSet(store, ctx, relayB.ID, relayB.LeaseToken, later.Add(time.Minute))
	if set.Revision != 2 || len(set.Leases) != 0 {
		t.Fatalf("relay B after eviction = %+v", set)
	}
	if stillA, _ := store.LeaseByID(ctx, byRelay[relayA.ID].ID); !stillA.RevokedAt.IsZero() {
		t.Fatal("the most recently renewed lease was evicted")
	}
	// A request wider than the cap cannot be satisfied by any eviction.
	if _, err := issue(user.ID, []string{relayA.ID, relayB.ID, relayC, relayD}, later, 3, 2000); !errors.Is(err, ErrLeaseCapExceeded) {
		t.Fatalf("over-wide request: %v", err)
	}

	// Per-relay cap: a relay at its cap is skipped, with no revision change.
	other := enrollLeaseUser(t, store, now)
	before, _ := readLeaseSet(store, ctx, relayA.ID, relayA.LeaseToken, later)
	full, err := issue(other.ID, []string{relayA.ID}, later, 10, 1)
	if err != nil || len(full.Leases) != 0 || len(full.ChangedRelayIDs) != 0 {
		t.Fatalf("issue on a full relay = %+v, %v", full, err)
	}
	after, _ := readLeaseSet(store, ctx, relayA.ID, relayA.LeaseToken, later)
	if after.Revision != before.Revision {
		t.Fatalf("a skipped relay advanced from %d to %d", before.Revision, after.Revision)
	}
	// A skipped relay costs the user nothing: at cap 1 with a live lease on
	// relay E, asking for full relay A evicts nothing and issues nothing.
	relayE := "relay_" + strings.Repeat("e", 32)
	held, err := issue(other.ID, []string{relayE}, later, 1, 2000)
	if err != nil || len(held.Leases) != 1 {
		t.Fatalf("seed lease on E = %+v, %v", held, err)
	}
	none, err := issue(other.ID, []string{relayA.ID}, later.Add(time.Second), 1, 1)
	if err != nil || len(none.Leases) != 0 || len(none.ChangedRelayIDs) != 0 {
		t.Fatalf("issue on a full relay at the user cap = %+v, %v", none, err)
	}
	if kept, _ := store.LeaseByID(ctx, held.Leases[0].ID); !kept.RevokedAt.IsZero() {
		t.Fatal("a lease was evicted to make room for a relay that could not take one")
	}
	// Mixed request at cap 2 with live leases on E (older) and G: one full
	// relay, one with room — exactly one eviction, of the oldest lease.
	relayF, relayG := "relay_"+strings.Repeat("f", 32), "relay_"+strings.Repeat("1", 32)
	heldG, err := issue(other.ID, []string{relayG}, later.Add(2*time.Second), 2, 2000)
	if err != nil || len(heldG.Leases) != 1 {
		t.Fatalf("seed lease on G = %+v, %v", heldG, err)
	}
	// With refills available, A prevents the entire page from committing.
	// F would evict E. G is full but the caller already holds a lease there.
	for _, id := range []string{relayF, relayG} {
		pending, err := store.IssueLeases(ctx, LeaseIssueRequest{
			UserID: other.ID, RelayIDs: []string{relayA.ID, id},
			MaxPerUser: 2, MaxPerRelay: 1, RequireAll: true,
		}, later.Add(3*time.Second))
		if err != nil || !equalStrings(pending.FullRelayIDs, []string{relayA.ID}) || len(pending.Leases) != 0 || len(pending.ChangedRelayIDs) != 0 {
			t.Fatalf("refillable page = %+v, %v", pending, err)
		}
	}
	for _, prior := range []Lease{held.Leases[0], heldG.Leases[0]} {
		got, err := store.LeaseByID(ctx, prior.ID)
		if err != nil || got.Revision != prior.Revision || !got.RevokedAt.IsZero() {
			t.Fatalf("refill changed a live lease: %+v, %v", got, err)
		}
	}
	mixed, err := issue(other.ID, []string{relayA.ID, relayF}, later.Add(3*time.Second), 2, 1)
	if err != nil || len(mixed.Leases) != 1 || mixed.Leases[0].RelayID != relayF {
		t.Fatalf("mixed issue = %+v, %v", mixed, err)
	}
	if evictedE, _ := store.LeaseByID(ctx, held.Leases[0].ID); evictedE.RevokedAt.IsZero() {
		t.Fatal("the issuable create did not evict the oldest lease")
	}
	if keptG, _ := store.LeaseByID(ctx, heldG.Leases[0].ID); !keptG.RevokedAt.IsZero() {
		t.Fatal("the full relay's skipped create evicted a second lease")
	}
	if !equalStrings(mixed.ChangedRelayIDs, sortedUnique([]string{relayE, relayF})) {
		t.Fatalf("mixed changed relays = %v", mixed.ChangedRelayIDs)
	}

	// Recorded cursors only rise and share the guard.
	if err := recordApplied(store, ctx, relayA.ID, relayA.LeaseToken, 2, later); err != nil {
		t.Fatalf("record applied: %v", err)
	}
	if err := recordApplied(store, ctx, relayA.ID, relayA.LeaseToken, 1, later); err != nil {
		t.Fatalf("lower cursor: %v", err)
	}
	if err := recordApplied(store, ctx, relayA.ID, "lease_wrong", 3, later); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("cursor with wrong token: %v", err)
	}
	if err := recordApplied(store, ctx, legacy.ID, "", 1, later); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("cursor on legacy row: %v", err)
	}
	applied, err := store.AppliedLeaseRevisions(ctx, []string{relayA.ID, relayB.ID, "relay_" + strings.Repeat("9", 32)})
	if err != nil || applied[relayA.ID] != 2 || applied[relayB.ID] != 0 || applied["relay_"+strings.Repeat("9", 32)] != 0 || len(applied) != 3 {
		t.Fatalf("applied = %v, %v", applied, err)
	}
	set, _ = readLeaseSet(store, ctx, relayA.ID, relayA.LeaseToken, later)
	if set.AppliedRevision != 2 {
		t.Fatalf("set applied = %d, want 2", set.AppliedRevision)
	}
	if _, err := store.LeaseByID(ctx, strings.Repeat("0", 32)); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("unknown lease: %v", err)
	}

	// Disabling revokes every live lease (A, C, D; B is already gone) one
	// revision step per relay, in sorted order, and refuses later issuance.
	disabledAt := later.Add(2 * time.Minute)
	_, changed, err := store.SetUserStatus(ctx, user.ID, brokerapi.UserStatusDisabled, "test", disabledAt)
	if err != nil || !equalStrings(changed, sortedUnique([]string{relayA.ID, relayC, relayD})) {
		t.Fatalf("disable changed = %v, %v", changed, err)
	}
	set, _ = readLeaseSet(store, ctx, relayA.ID, relayA.LeaseToken, disabledAt)
	if set.Revision != 3 || len(set.Leases) != 0 {
		t.Fatalf("relay A after disable = %+v", set)
	}
	revoked, _ := store.LeaseByID(ctx, byRelay[relayA.ID].ID)
	if !revoked.RevokedAt.Equal(disabledAt) || revoked.Revision != 3 {
		t.Fatalf("revoked lease = %+v", revoked)
	}
	if _, err := issue(user.ID, []string{relayA.ID}, disabledAt, 10, 2000); !errors.Is(err, ErrUserDisabled) {
		t.Fatalf("issue while disabled: %v", err)
	}
	if _, err := issue("user_"+strings.Repeat("0", 32), []string{relayA.ID}, disabledAt, 10, 2000); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("issue for unknown user: %v", err)
	}
	// Re-enabling revokes nothing more and changes no relay.
	if _, changed, err := store.SetUserStatus(ctx, user.ID, brokerapi.UserStatusEnabled, "", disabledAt.Add(time.Minute)); err != nil || len(changed) != 0 {
		t.Fatalf("enable changed = %v, %v", changed, err)
	}

	// Expiry is local to the relay (no revision), and retention keeps the
	// record resolvable for a week before Prune drops it.
	expired, err := issue(user.ID, []string{relayA.ID}, disabledAt.Add(2*time.Minute), 10, 2000)
	if err != nil || len(expired.Leases) != 1 {
		t.Fatalf("issue after enable = %+v, %v", expired, err)
	}
	pastExpiry := disabledAt.Add(2*time.Minute + ttl + time.Second)
	set, _ = readLeaseSet(store, ctx, relayA.ID, relayA.LeaseToken, pastExpiry)
	if set.Revision != 4 || len(set.Leases) != 0 {
		t.Fatalf("relay A after expiry = %+v", set)
	}
	if _, err := store.Prune(pastExpiry); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LeaseByID(ctx, expired.Leases[0].ID); err != nil {
		t.Fatalf("expired lease pruned inside its retention: %v", err)
	}
	if _, err := store.Prune(pastExpiry.Add(leaseRetention)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LeaseByID(ctx, expired.Leases[0].ID); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("lease past retention: %v", err)
	}
	// The relay re-registers after that prune and finds its revision intact.
	again := registerLeaseRelay(t, store, 'A', "a.example.com", pastExpiry.Add(leaseRetention))
	set, err = readLeaseSet(store, ctx, relayA.ID, again.LeaseToken, pastExpiry.Add(leaseRetention))
	if err != nil || set.Revision != 4 || set.AppliedRevision != 0 {
		t.Fatalf("state after prune and re-registration = %+v, %v", set, err)
	}
}

// Every path that deletes or replaces a descriptor — a fresh registration
// of the same identity, an endpoint move, and Prune of an expired descriptor
// — leaves relay_lease_state and the live leases intact and resets
// applied_revision to 0, so the relay's first poll after it re-installs the
// surviving leases and nothing is released against the stale cursor.
func leaseStateSurvivesDescriptorDeletion(t *testing.T, store leaseTestStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	user := enrollLeaseUser(t, store, now)

	paths := []struct {
		name string
		seed byte
		host string
		// disrupt deletes or replaces the descriptor and returns the time of
		// the re-registration and the re-registered descriptor.
		disrupt func(t *testing.T, desc relay.Descriptor) (relay.Descriptor, time.Time)
	}{
		{"fresh registration", 'E', "e.example.com", func(t *testing.T, desc relay.Descriptor) (relay.Descriptor, time.Time) {
			at := now.Add(time.Minute)
			return registerLeaseRelay(t, store, 'E', "e.example.com", at), at
		}},
		{"endpoint move", 'F', "f.example.com", func(t *testing.T, desc relay.Descriptor) (relay.Descriptor, time.Time) {
			at := now.Add(time.Minute)
			moved := registerLeaseRelay(t, store, 'F', "f2.example.com", at)
			if moved.ID != desc.ID {
				t.Fatalf("moved relay changed ID: %s → %s", desc.ID, moved.ID)
			}
			if _, err := readLeaseSet(store, ctx, desc.ID, desc.LeaseToken, at); !errors.Is(err, ErrRelayNotFound) {
				t.Fatalf("old token after the move: %v", err)
			}
			return moved, at
		}},
		{"prune", 'G', "g.example.com", func(t *testing.T, desc relay.Descriptor) (relay.Descriptor, time.Time) {
			at := now.Add(5 * time.Minute)
			pruned, err := store.Prune(at)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, p := range pruned {
				found = found || p.ID == desc.ID
			}
			if !found {
				t.Fatalf("Prune did not drop the expired descriptor %s", desc.ID)
			}
			if _, err := readLeaseSet(store, ctx, desc.ID, desc.LeaseToken, at); !errors.Is(err, ErrRelayNotFound) {
				t.Fatalf("pruned relay still readable: %v", err)
			}
			return registerLeaseRelay(t, store, 'G', "g.example.com", at), at
		}},
	}
	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			desc := registerLeaseRelay(t, store, path.seed, path.host, now)
			issued, err := store.IssueLeases(ctx, LeaseIssueRequest{UserID: user.ID, RelayIDs: []string{desc.ID}, TTL: time.Hour}, now)
			if err != nil || len(issued.Leases) != 1 {
				t.Fatalf("issue: %+v, %v", issued, err)
			}
			if err := recordApplied(store, ctx, desc.ID, desc.LeaseToken, 1, now); err != nil {
				t.Fatal(err)
			}
			set, _ := readLeaseSet(store, ctx, desc.ID, desc.LeaseToken, now)
			if set.Revision != 1 || set.AppliedRevision != 1 {
				t.Fatalf("before disruption = %+v", set)
			}

			again, at := path.disrupt(t, desc)
			if again.LeaseToken == desc.LeaseToken {
				t.Fatal("re-registration kept the lease token")
			}
			set, err = readLeaseSet(store, ctx, desc.ID, again.LeaseToken, at)
			if err != nil {
				t.Fatalf("set after %s: %v", path.name, err)
			}
			if set.Revision != 1 || set.AppliedRevision != 0 {
				t.Fatalf("after %s: revision %d applied %d, want revision kept at 1 and applied reset to 0", path.name, set.Revision, set.AppliedRevision)
			}
			if !equalStrings(leaseIDs(set.Leases), leaseIDs(issued.Leases)) {
				t.Fatalf("after %s: leases %v, want the surviving %v", path.name, leaseIDs(set.Leases), leaseIDs(issued.Leases))
			}
			applied, _ := store.AppliedLeaseRevisions(ctx, []string{desc.ID})
			if applied[desc.ID] != 0 {
				t.Fatalf("applied after %s = %d", path.name, applied[desc.ID])
			}
			// The stale session's cursor no longer counts.
			if err := recordApplied(store, ctx, desc.ID, desc.LeaseToken, 1, at); !errors.Is(err, ErrRelayNotFound) {
				t.Fatalf("stale cursor after %s: %v", path.name, err)
			}
		})
	}
}

// Parallel issuance for one (user, relay) yields one lease; parallel
// issuance and revocation on one relay yield strictly increasing revisions,
// and a reader that follows the relay's changes the way a relay does —
// applying deltas after its cursor — holds, at every revision it reaches, a
// set consistent with the final state of every lease stamped at or below
// that revision: the property a cursor of N acknowledges.
func leaseStoreConcurrency(t *testing.T, store leaseTestStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	target := registerLeaseRelay(t, store, 'H', "h.example.com", now)

	user := enrollLeaseUser(t, store, now)
	var wg sync.WaitGroup
	results := make([]LeaseIssueResult, 8)
	errs := make([]error, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = store.IssueLeases(ctx, LeaseIssueRequest{UserID: user.ID, RelayIDs: []string{target.ID}, TTL: time.Hour}, now.Add(time.Duration(i)*time.Second))
		}(i)
	}
	wg.Wait()
	for i := range results {
		if errs[i] != nil || len(results[i].Leases) != 1 || results[i].Leases[0].ID != results[0].Leases[0].ID {
			t.Fatalf("parallel issue %d = %+v, %v", i, results[i], errs[i])
		}
	}
	set, _ := readLeaseSet(store, ctx, target.ID, target.LeaseToken, now)
	if len(set.Leases) != 1 || set.Revision != 8 {
		t.Fatalf("after parallel issue for one user: %d leases at revision %d", len(set.Leases), set.Revision)
	}

	// Writers: 12 users each issue then get disabled; a reader follows the
	// changes and records cursors like a relay would, with a delta limit
	// small enough that some answers fall back to a snapshot. Every change
	// is one revision step.
	const writers = 12
	users := make([]User, writers)
	for i := range users {
		users[i] = enrollLeaseUser(t, store, now)
	}
	type snapshot struct {
		revision int64
		ids      map[string]struct{}
	}
	var snapshots []snapshot
	stopReader := make(chan struct{})
	readerDone := make(chan error, 1)
	go func() {
		cursor := int64(-1)
		local := map[string]struct{}{}
		for {
			// The writers are done once stopReader closes: one more round
			// catches up, and the set it reaches must be the final snapshot.
			stop := false
			select {
			case <-stopReader:
				stop = true
			default:
			}
			changes, err := store.RelayLeaseChanges(ctx, target.ID, target.LeaseToken, cursor, 3, now)
			if err != nil {
				readerDone <- err
				return
			}
			if changes.Snapshot {
				local = map[string]struct{}{}
			}
			for _, lease := range changes.Leases {
				local[lease.ID] = struct{}{}
			}
			for _, id := range changes.Removed {
				delete(local, id)
			}
			ids := make(map[string]struct{}, len(local))
			for id := range local {
				ids[id] = struct{}{}
			}
			snapshots = append(snapshots, snapshot{revision: changes.Revision, ids: ids})
			cursor = changes.Revision
			if err := recordApplied(store, ctx, target.ID, target.LeaseToken, cursor, now); err != nil {
				readerDone <- err
				return
			}
			if stop {
				final, err := readLeaseSet(store, ctx, target.ID, target.LeaseToken, now)
				if err == nil && (final.Revision != cursor || !equalStrings(leaseIDs(final.Leases), sortedKeys(local))) {
					err = fmt.Errorf("deltas reached %v at revision %d, the final snapshot is %v at %d", sortedKeys(local), cursor, leaseIDs(final.Leases), final.Revision)
				}
				readerDone <- err
				return
			}
		}
	}()

	var mu sync.Mutex
	var revisions []int64
	var issuedIDs []string
	for i := range users {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			result, err := store.IssueLeases(ctx, LeaseIssueRequest{UserID: users[i].ID, RelayIDs: []string{target.ID}, TTL: time.Hour}, now)
			if err != nil {
				t.Errorf("writer %d issue: %v", i, err)
				return
			}
			mu.Lock()
			revisions = append(revisions, result.Leases[0].Revision)
			issuedIDs = append(issuedIDs, result.Leases[0].ID)
			mu.Unlock()
			if i%2 == 0 {
				_, _, err := store.SetUserStatus(ctx, users[i].ID, brokerapi.UserStatusDisabled, "race", now)
				if err != nil {
					t.Errorf("writer %d disable: %v", i, err)
					return
				}
				revoked, err := store.LeaseByID(ctx, result.Leases[0].ID)
				if err != nil {
					t.Errorf("writer %d lease: %v", i, err)
					return
				}
				mu.Lock()
				revisions = append(revisions, revoked.Revision)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	close(stopReader)
	if err := <-readerDone; err != nil {
		t.Fatalf("reader: %v", err)
	}

	// Strictly increasing: every change got its own revision and together
	// they are exactly the steps after the first phase's 8.
	sort.Slice(revisions, func(i, j int) bool { return revisions[i] < revisions[j] })
	for i, revision := range revisions {
		if revision != 8+int64(i)+1 {
			t.Fatalf("revisions %v are not the consecutive steps after 8", revisions)
		}
	}
	final, _ := readLeaseSet(store, ctx, target.ID, target.LeaseToken, now)
	if final.Revision != 8+int64(len(revisions)) || final.AppliedRevision > final.Revision {
		t.Fatalf("final state = revision %d applied %d, want %d", final.Revision, final.AppliedRevision, 8+len(revisions))
	}
	// Consistency: a lease whose last change is ≤ a snapshot's revision must
	// appear in that snapshot exactly when its final state is live.
	var last int64 = -1
	for _, snap := range snapshots {
		if snap.revision < last {
			t.Fatalf("snapshot revisions went backwards: %d after %d", snap.revision, last)
		}
		last = snap.revision
		for _, id := range issuedIDs {
			lease, err := store.LeaseByID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if lease.Revision > snap.revision {
				continue
			}
			_, present := snap.ids[id]
			if live := lease.RevokedAt.IsZero(); present != live {
				t.Fatalf("snapshot at revision %d has lease %s present=%v, but its final state (revision %d) is live=%v", snap.revision, id, present, lease.Revision, live)
			}
		}
	}
}

// leaseStoreDeltas pins what a poll answer carries: a snapshot without a
// cursor; after a cursor only the leases stamped since, live ones to install
// and revoked, evicted or expired ones to remove; a snapshot when the cursor
// is ahead of the revision or the changes exceed the limit. Recording a
// cursor only ever raises applied_revision, never past the revision, and
// reports whether it wrote. Registrations that did not declare this lease
// sync protocol are refused like unknown relays.
func leaseStoreDeltas(t *testing.T, store leaseTestStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	later := now.Add(10 * time.Minute)
	target := registerLeaseRelay(t, store, 'D', "d.example.com", now)
	changes := func(after int64, limit int, at time.Time) RelayLeaseChanges {
		t.Helper()
		c, err := store.RelayLeaseChanges(ctx, target.ID, target.LeaseToken, after, limit, at)
		if err != nil {
			t.Fatalf("changes after %d: %v", after, err)
		}
		return c
	}
	issue := func(user User, at time.Time, maxPerUser int, relayID string) Lease {
		t.Helper()
		result, err := store.IssueLeases(ctx, LeaseIssueRequest{UserID: user.ID, RelayIDs: []string{relayID}, TTL: time.Hour, MaxPerUser: maxPerUser}, at)
		if err != nil || len(result.Leases) != 1 {
			t.Fatalf("issue: %+v, %v", result, err)
		}
		return result.Leases[0]
	}

	if c := changes(-1, 10, now); !c.Snapshot || c.Revision != 0 || len(c.Leases) != 0 || len(c.Removed) != 0 {
		t.Fatalf("fresh snapshot = %+v", c)
	}
	if c := changes(0, 10, now); c.Snapshot || c.Revision != 0 || len(c.Leases) != 0 || len(c.Removed) != 0 {
		t.Fatalf("delta at the current revision = %+v", c)
	}

	u1, u2, u3 := enrollLeaseUser(t, store, now), enrollLeaseUser(t, store, now), enrollLeaseUser(t, store, now)
	l1 := issue(u1, now, 10, target.ID) // revision 1
	l2 := issue(u2, now, 10, target.ID) // revision 2
	if c := changes(1, 10, now); c.Snapshot || c.Revision != 2 || !equalStrings(leaseIDs(c.Leases), []string{l2.ID}) || len(c.Removed) != 0 {
		t.Fatalf("delta after 1 = %+v, want only %s", c, l2.ID)
	} else if got := c.Leases[0]; got.Credential != l2.Credential || !got.ExpiresAt.Equal(l2.ExpiresAt) {
		t.Fatalf("delta lease = %+v, want %+v", got, l2)
	}

	// A renewal is a change: the extended lease, same credential.
	issue(u1, later, 10, target.ID) // revision 3
	if c := changes(2, 10, later); c.Revision != 3 || len(c.Leases) != 1 || c.Leases[0].ID != l1.ID || c.Leases[0].Credential != l1.Credential || !c.Leases[0].ExpiresAt.Equal(later.Add(time.Hour)) || len(c.Removed) != 0 {
		t.Fatalf("delta after a renewal = %+v", c)
	}
	// A revocation (the user disabled) arrives as a removal.
	if _, _, err := store.SetUserStatus(ctx, u2.ID, brokerapi.UserStatusDisabled, "test", later); err != nil { // revision 4
		t.Fatal(err)
	}
	if c := changes(3, 10, later); c.Revision != 4 || len(c.Leases) != 0 || !equalStrings(c.Removed, []string{l2.ID}) {
		t.Fatalf("delta after a revocation = %+v", c)
	}
	// So does a cap eviction: u1 at a cap of one takes a lease elsewhere.
	issue(u1, later, 1, "relay_"+strings.Repeat("e", 32)) // revision 5 here
	if c := changes(4, 10, later); c.Revision != 5 || len(c.Leases) != 0 || !equalStrings(c.Removed, []string{l1.ID}) {
		t.Fatalf("delta after an eviction = %+v", c)
	}
	// A lease that expired before the delta was read is a removal too.
	l3 := issue(u3, later, 10, target.ID) // revision 6
	if c := changes(5, 10, later.Add(time.Hour+time.Second)); c.Revision != 6 || len(c.Leases) != 0 || !equalStrings(c.Removed, []string{l3.ID}) {
		t.Fatalf("delta read after the lease expired = %+v", c)
	}
	// Everything since 0: the live lease and both tombstones, sorted.
	if c := changes(0, 10, later); c.Snapshot || c.Revision != 6 || !equalStrings(leaseIDs(c.Leases), []string{l3.ID}) || !equalStrings(c.Removed, sortedUnique([]string{l1.ID, l2.ID})) {
		t.Fatalf("delta after 0 = %+v", c)
	}
	// The snapshot holds the live set only.
	if c := changes(-1, 10, later); !c.Snapshot || c.Revision != 6 || !equalStrings(leaseIDs(c.Leases), []string{l3.ID}) || len(c.Removed) != 0 {
		t.Fatalf("snapshot = %+v", c)
	}
	// A cursor ahead of the revision (a restored backup) gets a snapshot.
	if c := changes(99, 10, later); !c.Snapshot || c.Revision != 6 || !equalStrings(leaseIDs(c.Leases), []string{l3.ID}) {
		t.Fatalf("cursor ahead of the revision = %+v", c)
	}
	// Three leases changed since 0: a limit of 2 overflows into a snapshot,
	// a limit of 3 does not.
	if c := changes(0, 2, later); !c.Snapshot || !equalStrings(leaseIDs(c.Leases), []string{l3.ID}) || len(c.Removed) != 0 {
		t.Fatalf("overflowing delta = %+v", c)
	}
	if c := changes(0, 3, later); c.Snapshot || len(c.Removed) != 2 {
		t.Fatalf("delta at the limit = %+v", c)
	}

	// Recording cursors.
	record := func(applied int64) (int64, bool) {
		t.Helper()
		revision, raised, err := store.RecordLeaseApplied(ctx, target.ID, target.LeaseToken, applied, later)
		if err != nil {
			t.Fatalf("record %d: %v", applied, err)
		}
		return revision, raised
	}
	appliedNow := func() int64 {
		t.Helper()
		applied, err := store.AppliedLeaseRevisions(ctx, []string{target.ID})
		if err != nil {
			t.Fatal(err)
		}
		return applied[target.ID]
	}
	if revision, raised := record(3); revision != 6 || !raised || appliedNow() != 3 {
		t.Fatalf("record 3: revision %d raised %v applied %d", revision, raised, appliedNow())
	}
	for _, cursor := range []int64{3, 2, 0, 7, 99} {
		if revision, raised := record(cursor); revision != 6 || raised || appliedNow() != 3 {
			t.Fatalf("record %d: revision %d raised %v applied %d, want no write", cursor, revision, raised, appliedNow())
		}
	}
	if _, raised := record(6); !raised || appliedNow() != 6 {
		t.Fatalf("record 6: raised %v applied %d", raised, appliedNow())
	}
	if revision, err := store.RelayLeaseRevision(ctx, target.ID, target.LeaseToken); err != nil || revision != 6 {
		t.Fatalf("revision = %d, %v", revision, err)
	}

	// The guard: identity-bearing registrations that declared no lease sync
	// protocol, or another version of it, get a lease token but no access.
	for i, version := range []int{0, relay.LeaseSyncVersion - 1, relay.LeaseSyncVersion + 1} {
		req := signedIdentityRequest(t, identitySeed(byte('V'+i)), func(r *relay.RegisterRequest) {
			r.PublicHost = fmt.Sprintf("v%d.example.com", i)
			r.LeaseSync = version
		}, now)
		desc, err := store.Register(req, now, 3*time.Minute)
		if err != nil || desc.LeaseToken == "" || desc.LeaseCapable {
			t.Fatalf("lease_sync %d registration: token %q capable %v, %v", version, desc.LeaseToken, desc.LeaseCapable, err)
		}
		if _, err := store.RelayLeaseChanges(ctx, desc.ID, desc.LeaseToken, -1, 10, now); !errors.Is(err, ErrRelayNotFound) {
			t.Fatalf("lease_sync %d changes: %v", version, err)
		}
		if _, err := store.RelayLeaseRevision(ctx, desc.ID, desc.LeaseToken); !errors.Is(err, ErrRelayNotFound) {
			t.Fatalf("lease_sync %d revision: %v", version, err)
		}
		if _, _, err := store.RecordLeaseApplied(ctx, desc.ID, desc.LeaseToken, 0, now); !errors.Is(err, ErrRelayNotFound) {
			t.Fatalf("lease_sync %d record: %v", version, err)
		}
	}
	// Re-registering the relay without the capability withdraws access.
	plain := signedIdentityRequest(t, identitySeed('D'), func(r *relay.RegisterRequest) { r.PublicHost = "d.example.com" }, later)
	again, err := store.Register(plain, later, 3*time.Minute)
	if err != nil || again.LeaseCapable {
		t.Fatalf("re-registration without lease_sync: capable %v, %v", again.LeaseCapable, err)
	}
	if _, err := store.RelayLeaseRevision(ctx, again.ID, again.LeaseToken); !errors.Is(err, ErrRelayNotFound) {
		t.Fatalf("revision after the capability was withdrawn: %v", err)
	}
}

// Two users whose requests and eviction victims overlap on the same relays,
// in opposite orders, must never deadlock: both stores take the state locks
// in sorted ID order after the user lock.
func leaseStoreDeadlockFreedom(t *testing.T, store leaseTestStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	relays := make([]string, 6)
	for i := range relays {
		relays[i] = "relay_" + strings.Repeat(fmt.Sprintf("%d", i), 32)
	}
	x, y := enrollLeaseUser(t, store, now), enrollLeaseUser(t, store, now)
	// X holds 0,1,2 and Y holds 2,3,4 at cap 3; X then asks for 4,5 (evicting
	// among 0,1,2) while Y asks for 0,5 (evicting among 2,3,4): the affected
	// sets overlap on 0, 2, 4 and 5 from both sides.
	seed := func(user User, ids []string) {
		for i, id := range ids {
			if _, err := store.IssueLeases(ctx, LeaseIssueRequest{UserID: user.ID, RelayIDs: []string{id}, TTL: time.Hour, MaxPerUser: 3}, now.Add(time.Duration(i)*time.Second)); err != nil {
				t.Fatalf("seed %s: %v", id, err)
			}
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for round := 0; round < 20; round++ {
			at := now.Add(time.Duration(round) * time.Minute)
			seed(x, relays[0:3])
			seed(y, relays[2:5])
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				if _, err := store.IssueLeases(ctx, LeaseIssueRequest{UserID: x.ID, RelayIDs: []string{relays[4], relays[5]}, TTL: time.Hour, MaxPerUser: 3}, at.Add(10*time.Second)); err != nil {
					t.Errorf("round %d X: %v", round, err)
				}
			}()
			go func() {
				defer wg.Done()
				if _, err := store.IssueLeases(ctx, LeaseIssueRequest{UserID: y.ID, RelayIDs: []string{relays[0], relays[5]}, TTL: time.Hour, MaxPerUser: 3}, at.Add(10*time.Second)); err != nil {
					t.Errorf("round %d Y: %v", round, err)
				}
			}()
			wg.Wait()
			for _, user := range []User{x, y} {
				if _, _, err := store.SetUserStatus(ctx, user.ID, brokerapi.UserStatusDisabled, "reset", at.Add(20*time.Second)); err != nil {
					t.Errorf("round %d reset: %v", round, err)
				}
				if _, _, err := store.SetUserStatus(ctx, user.ID, brokerapi.UserStatusEnabled, "", at.Add(21*time.Second)); err != nil {
					t.Errorf("round %d reset: %v", round, err)
				}
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("overlapping issuance deadlocked")
	}
}

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestLeaseNotifierBroadcastsPerKeyAndReleases(t *testing.T) {
	n := newLeaseNotifier()
	a1, a2, b := n.changedC("a"), n.changedC("a"), n.changedC("b")
	if a1.C != a2.C {
		t.Fatal("two subscribers before a broadcast must share one generation")
	}
	n.notifyChanged("a")
	select {
	case <-a1.C:
	default:
		t.Fatal("a subscriber was not woken")
	}
	select {
	case <-b.C:
		t.Fatal("an unrelated key was woken")
	default:
	}
	a3 := n.changedC("a")
	if a3.C == a1.C {
		t.Fatal("a woken generation was reused")
	}
	// Releasing after a broadcast is harmless and must not disturb the new
	// generation; releasing the last live subscriber drops the entry.
	a1.release()
	a2.release()
	a1.release()
	if n.waiting() != 2 {
		t.Fatalf("waiting = %d after releasing a closed generation, want a3 and b", n.waiting())
	}
	a3.release()
	b.release()
	if n.waiting() != 0 {
		t.Fatalf("waiting = %d after releasing everything", n.waiting())
	}
	n.notifyChanged("unknown") // no waiter: nothing to do, must not panic
	applied := n.appliedC("a")
	n.notifyApplied("a")
	<-applied.C
	applied.release()
	if n.waiting() != 0 {
		t.Fatalf("waiting = %d", n.waiting())
	}
}

func TestPlanLeaseIssueEvictsLeastRecentlyRenewedOutsideRequest(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	live := []Lease{
		{ID: "1", RelayID: "r1", RenewedAt: now.Add(3 * time.Minute)},
		{ID: "2", RelayID: "r2", RenewedAt: now.Add(time.Minute)},
		{ID: "3", RelayID: "r3", RenewedAt: now.Add(2 * time.Minute)},
		{ID: "4", RelayID: "r4", RenewedAt: now.Add(time.Minute)},
	}
	plan, err := planLeaseIssue(LeaseIssueRequest{RelayIDs: []string{"r1", "r5", "r6"}, MaxPerUser: 4}.normalized(), live)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plan.extend["r1"]; !ok || !equalStrings(plan.create, []string{"r5", "r6"}) {
		t.Fatalf("extend/create = %v / %v", plan.extend, plan.create)
	}
	// Every relay an eviction could touch is in the lock set.
	if !equalStrings(plan.affected, []string{"r1", "r2", "r3", "r4", "r5", "r6"}) {
		t.Fatalf("affected = %v", plan.affected)
	}
	// 4 live + 2 issuable − cap 4 = 2 victims: the two renewed earliest
	// outside the request, ties broken by ID (2 then 4, never the requested r1).
	victims := plan.victims(map[string]bool{"r5": true, "r6": true})
	if len(victims["r2"]) != 1 || len(victims["r4"]) != 1 || len(victims) != 2 {
		t.Fatalf("victims = %v", victims)
	}
	// A relay without room is not issuable and costs no eviction.
	if victims := plan.victims(map[string]bool{"r5": true}); len(victims) != 1 || len(victims["r2"]) != 1 {
		t.Fatalf("victims with one full relay = %v", victims)
	}
	if victims := plan.victims(map[string]bool{}); len(victims) != 0 {
		t.Fatalf("victims with every relay full = %v", victims)
	}
	if _, err := planLeaseIssue(LeaseIssueRequest{RelayIDs: []string{"a", "b", "c"}, MaxPerUser: 2}.normalized(), nil); !errors.Is(err, ErrLeaseCapExceeded) {
		t.Fatalf("over-wide = %v", err)
	}
}
