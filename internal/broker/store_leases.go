// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"context"
	"crypto/subtle"
	"sort"
	"time"

	"github.com/openrung/openrung/brokerapi"
)

// In-memory LeaseStore. Every method runs under the store's single mutex, so
// each write is one atomic step exactly like the Postgres transaction it
// mirrors; the per-relay revision bookkeeping below is what both stores share.

// leaseStateLocked returns the relay's state row, creating it at revision 0.
func (s *Store) leaseStateLocked(relayID string) *leaseStateRow {
	state, ok := s.leaseStates[relayID]
	if !ok {
		state = &leaseStateRow{}
		s.leaseStates[relayID] = state
	}
	return state
}

// liveLeasesForUserLocked returns the user's live leases sorted by ID.
func (s *Store) liveLeasesForUserLocked(userID string, now time.Time) []Lease {
	var live []Lease
	for _, lease := range s.leases {
		if lease.UserID == userID && lease.Live(now) {
			live = append(live, lease)
		}
	}
	sort.Slice(live, func(i, j int) bool { return live[i].ID < live[j].ID })
	return live
}

func (s *Store) liveLeaseCountForRelayLocked(relayID string, now time.Time) int {
	count := 0
	for _, lease := range s.leases {
		if lease.RelayID == relayID && lease.Live(now) {
			count++
		}
	}
	return count
}

func (s *Store) IssueLeases(_ context.Context, req LeaseIssueRequest, now time.Time) (LeaseIssueResult, error) {
	req = req.normalized()
	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[req.UserID]
	if !ok {
		return LeaseIssueResult{}, ErrUserNotFound
	}
	if user.Status != brokerapi.UserStatusEnabled {
		return LeaseIssueResult{}, ErrUserDisabled
	}

	plan, err := planLeaseIssue(req, s.liveLeasesForUserLocked(req.UserID, now))
	if err != nil {
		return LeaseIssueResult{}, err
	}

	// Capacity decides which new leases can actually be issued; only those
	// count towards the user's cap, so a full relay never costs the user an
	// existing lease for nothing.
	eligible := make(map[string]bool, len(plan.create))
	for _, relayID := range plan.create {
		eligible[relayID] = s.liveLeaseCountForRelayLocked(relayID, now) < req.MaxPerRelay
	}
	if req.RequireAll {
		if full := plan.fullRelays(eligible); len(full) > 0 {
			return LeaseIssueResult{FullRelayIDs: full}, nil
		}
	}

	// Mint everything that can fail before touching state, so an error leaves
	// the store exactly as it was (the Postgres transaction rolls back).
	minted := make(map[string]Lease, len(plan.create))
	for _, relayID := range plan.create {
		if !eligible[relayID] {
			continue
		}
		id, err := newLeaseID()
		if err != nil {
			return LeaseIssueResult{}, err
		}
		credential, err := newLeaseCredential()
		if err != nil {
			return LeaseIssueResult{}, err
		}
		minted[relayID] = Lease{ID: id, UserID: req.UserID, RelayID: relayID, Credential: credential, CreatedAt: now, RenewedAt: now, ExpiresAt: now.Add(req.TTL)}
	}

	victims := plan.victims(eligible)

	var result LeaseIssueResult
	for _, relayID := range plan.affected {
		state := s.leaseStateLocked(relayID)
		revision := state.revision + 1
		changed := false
		for _, victim := range victims[relayID] {
			lease := s.leases[victim.ID]
			lease.RevokedAt = now
			lease.Revision = revision
			s.leases[lease.ID] = lease
			changed = true
		}
		if extend, ok := plan.extend[relayID]; ok {
			lease := s.leases[extend.ID]
			lease.RenewedAt = now
			lease.ExpiresAt = now.Add(req.TTL)
			lease.Revision = revision
			s.leases[lease.ID] = lease
			result.Leases = append(result.Leases, lease)
			changed = true
		}
		if lease, ok := minted[relayID]; ok {
			lease.Revision = revision
			s.leases[lease.ID] = lease
			result.Leases = append(result.Leases, lease)
			changed = true
		}
		if changed {
			state.revision = revision
			result.ChangedRelayIDs = append(result.ChangedRelayIDs, relayID)
		}
	}
	return result, nil
}

// leaseIssuePlan is the per-relay work IssueLeases derived from the user's
// live leases: which to extend, where to create, and — once the stores
// know which creates the relays can take — which to evict.
type leaseIssuePlan struct {
	extend map[string]Lease // requested relay → the live lease to extend
	create []string         // requested relays without a live lease
	// candidates are the user's live leases outside the request, least
	// recently renewed first: the eviction order.
	candidates []Lease
	liveCount  int
	maxPerUser int
	// affected is requested ∪ candidates' relays, sorted: the lock order.
	// Every relay an eviction could touch is locked up front, so the choice
	// of victims can wait until the relays' capacities are known.
	affected []string
}

// planLeaseIssue is the one decision procedure both stores run after locking
// the user and reading their live leases.
func planLeaseIssue(req LeaseIssueRequest, live []Lease) (leaseIssuePlan, error) {
	if len(req.RelayIDs) > req.MaxPerUser {
		return leaseIssuePlan{}, ErrLeaseCapExceeded
	}
	plan := leaseIssuePlan{extend: make(map[string]Lease), liveCount: len(live), maxPerUser: req.MaxPerUser}
	requested := make(map[string]struct{}, len(req.RelayIDs))
	byRelay := make(map[string]Lease, len(live))
	for _, lease := range live {
		byRelay[lease.RelayID] = lease
	}
	for _, relayID := range req.RelayIDs {
		requested[relayID] = struct{}{}
		if lease, ok := byRelay[relayID]; ok {
			plan.extend[relayID] = lease
		} else {
			plan.create = append(plan.create, relayID)
		}
	}
	affected := make(map[string]struct{}, len(req.RelayIDs))
	for relayID := range requested {
		affected[relayID] = struct{}{}
	}
	for _, lease := range live {
		if _, ok := requested[lease.RelayID]; !ok {
			plan.candidates = append(plan.candidates, lease)
			affected[lease.RelayID] = struct{}{}
		}
	}
	// Least recently renewed first; the ID breaks ties deterministically.
	sort.Slice(plan.candidates, func(i, j int) bool {
		if !plan.candidates[i].RenewedAt.Equal(plan.candidates[j].RenewedAt) {
			return plan.candidates[i].RenewedAt.Before(plan.candidates[j].RenewedAt)
		}
		return plan.candidates[i].ID < plan.candidates[j].ID
	})
	for relayID := range affected {
		plan.affected = append(plan.affected, relayID)
	}
	sort.Strings(plan.affected)
	return plan, nil
}

// Only creates need room. Renewals always fit, even on a full relay.
func (p leaseIssuePlan) fullRelays(eligible map[string]bool) []string {
	var full []string
	for _, id := range p.create {
		if !eligible[id] {
			full = append(full, id)
		}
	}
	return full
}

// victims picks the leases to evict so that the user's live leases plus the
// creates that can actually be issued (eligible[relay] is true when the relay
// has room) fit the cap, keyed by relay. A create the relay cannot take costs
// the user nothing.
func (p leaseIssuePlan) victims(eligible map[string]bool) map[string][]Lease {
	issuable := 0
	for _, relayID := range p.create {
		if eligible[relayID] {
			issuable++
		}
	}
	victims := make(map[string][]Lease)
	over := p.liveCount + issuable - p.maxPerUser
	if over <= 0 {
		return victims
	}
	if over > len(p.candidates) {
		// Unreachable once planLeaseIssue refused requests wider than the
		// cap: every requested relay either extends a live lease or adds one.
		over = len(p.candidates)
	}
	for _, victim := range p.candidates[:over] {
		victims[victim.RelayID] = append(victims[victim.RelayID], victim)
	}
	return victims
}

// leaseRelayAuthorizedLocked applies the shared guard: the relay must hold an
// identity-bearing, lease-capable registration whose lease token matches.
func (s *Store) leaseRelayAuthorizedLocked(relayID, leaseToken string) bool {
	desc, ok := s.relays[relayID]
	if !ok || desc.IdentityPublicKey == "" || desc.LeaseToken == "" || !desc.LeaseCapable {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(desc.LeaseToken), []byte(leaseToken)) == 1
}

func (s *Store) RelayLeaseChanges(_ context.Context, relayID, leaseToken string, after int64, limit int, now time.Time) (RelayLeaseChanges, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.leaseRelayAuthorizedLocked(relayID, leaseToken) {
		return RelayLeaseChanges{}, ErrRelayNotFound
	}
	var changes RelayLeaseChanges
	if state, ok := s.leaseStates[relayID]; ok {
		changes.Revision = state.revision
	}
	if after >= 0 && after <= changes.Revision {
		var changed []Lease
		for _, lease := range s.leases {
			if lease.RelayID == relayID && lease.Revision > after {
				changed = append(changed, lease)
			}
		}
		if len(changed) <= limit {
			changes.Leases, changes.Removed = splitLeaseChanges(changed, now)
			return changes, nil
		}
	}
	changes.Snapshot = true
	for _, lease := range s.leases {
		if lease.RelayID == relayID && lease.Live(now) {
			changes.Leases = append(changes.Leases, lease)
		}
	}
	sort.Slice(changes.Leases, func(i, j int) bool { return changes.Leases[i].ID < changes.Leases[j].ID })
	return changes, nil
}

func (s *Store) RelayLeaseRevision(_ context.Context, relayID, leaseToken string) (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.leaseRelayAuthorizedLocked(relayID, leaseToken) {
		return 0, ErrRelayNotFound
	}
	if state, ok := s.leaseStates[relayID]; ok {
		return state.revision, nil
	}
	return 0, nil
}

func (s *Store) RecordLeaseApplied(_ context.Context, relayID, leaseToken string, applied int64, _ time.Time) (int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.leaseRelayAuthorizedLocked(relayID, leaseToken) {
		return 0, false, ErrRelayNotFound
	}
	state, ok := s.leaseStates[relayID]
	if !ok {
		// Revision 0: no cursor can be above what is recorded and still
		// within the revision.
		return 0, false, nil
	}
	if applied <= state.applied || applied > state.revision {
		return state.revision, false, nil
	}
	state.applied = applied
	return state.revision, true, nil
}

func (s *Store) AppliedLeaseRevisions(_ context.Context, relayIDs []string) (map[string]int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	applied := make(map[string]int64, len(relayIDs))
	for _, relayID := range relayIDs {
		if state, ok := s.leaseStates[relayID]; ok {
			applied[relayID] = state.applied
		} else {
			applied[relayID] = 0
		}
	}
	return applied, nil
}

func (s *Store) LeaseByID(_ context.Context, id string) (Lease, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	lease, ok := s.leases[id]
	if !ok {
		return Lease{}, ErrLeaseNotFound
	}
	return lease, nil
}

// revokeUserLeasesLocked revokes the user's live leases, one revision step per
// relay, and returns the affected relay IDs sorted.
func (s *Store) revokeUserLeasesLocked(userID string, now time.Time) []string {
	byRelay := make(map[string][]Lease)
	for _, lease := range s.liveLeasesForUserLocked(userID, now) {
		byRelay[lease.RelayID] = append(byRelay[lease.RelayID], lease)
	}
	relayIDs := make([]string, 0, len(byRelay))
	for relayID := range byRelay {
		relayIDs = append(relayIDs, relayID)
	}
	sort.Strings(relayIDs)
	for _, relayID := range relayIDs {
		state := s.leaseStateLocked(relayID)
		state.revision++
		for _, lease := range byRelay[relayID] {
			lease.RevokedAt = now
			lease.Revision = state.revision
			s.leases[lease.ID] = lease
		}
	}
	return relayIDs
}

// pruneLeasesLocked drops leases past their retention. Relay state rows are
// kept: a relay's revision must keep counting across its leases' lifetimes.
func (s *Store) pruneLeasesLocked(now time.Time) {
	for id, lease := range s.leases {
		if !lease.ExpiresAt.Add(leaseRetention).After(now) {
			delete(s.leases, id)
		}
	}
}
