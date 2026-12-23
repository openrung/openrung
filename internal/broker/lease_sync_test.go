// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"

	"openrung/internal/relay"
)

// leaseHarness drives the lease sync endpoints through the user harness's
// mux: a short poll hold, a controllable clock, and a registered relay.
type leaseHarness struct {
	*userTestHarness
	store *Store
	relay relay.Descriptor
}

func newLeaseHarness(t *testing.T) *leaseHarness {
	t.Helper()
	store := NewStore()
	h := &leaseHarness{userTestHarness: newUserTestHarness(t, store, Config{APIToken: "api-token"}), store: store}
	h.relay = registerLeaseRelay(t, store, 'P', "poll.example.com", h.now())
	return h
}

func (h *leaseHarness) poll(relayID, token, query string) (*httptest.ResponseRecorder, relay.LeaseSyncResponse) {
	h.t.Helper()
	rec := h.do(http.MethodGet, "/api/v1/relays/"+relayID+"/leases"+query, "", map[string]string{"Authorization": "Bearer " + token})
	var resp relay.LeaseSyncResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			h.t.Fatal(err)
		}
	}
	return rec, resp
}

// after is the query of a poll whose cursor is revision, handed out by this
// broker process.
func (h *leaseHarness) after(revision int64) string {
	return fmt.Sprintf("?after=%d&instance=%s", revision, h.access.instance)
}

type pollResult struct {
	rec     *httptest.ResponseRecorder
	resp    relay.LeaseSyncResponse
	elapsed time.Duration
}

// pollAsync starts a poll and returns a channel that yields its outcome and
// how long it took.
func (h *leaseHarness) pollAsync(query string) <-chan pollResult {
	out := make(chan pollResult, 1)
	started := time.Now()
	go func() {
		rec, resp := h.poll(h.relay.ID, h.relay.LeaseToken, query)
		out <- pollResult{rec, resp, time.Since(started)}
	}()
	return out
}

func (h *leaseHarness) applied() int64 {
	h.t.Helper()
	revisions, err := h.store.AppliedLeaseRevisions(context.Background(), []string{h.relay.ID})
	if err != nil {
		h.t.Fatal(err)
	}
	return revisions[h.relay.ID]
}

func (a *accessService) issueOne(userID, relayID string) ([]Lease, error) {
	result, err := a.issueLeases(context.Background(), LeaseIssueRequest{UserID: userID, RelayIDs: []string{relayID}}, true)
	return result.Leases, err
}

func (h *leaseHarness) issue(user User) Lease {
	h.t.Helper()
	leases, err := h.access.issueOne(user.ID, h.relay.ID)
	if err != nil || len(leases) != 1 {
		h.t.Fatalf("issue: %v %v", leases, err)
	}
	return leases[0]
}

func entryIDs(entries []relay.LeaseEntry) []string {
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}

func TestLeasePollFirstPollIsAnImmediateSnapshotEvenWhenEmpty(t *testing.T) {
	h := newLeaseHarness(t)
	started := time.Now()
	rec, resp := h.poll(h.relay.ID, h.relay.LeaseToken, "")
	if rec.Code != http.StatusOK || time.Since(started) > h.access.pollHold/2 {
		t.Fatalf("first poll: %d after %s: %s", rec.Code, time.Since(started), rec.Body.String())
	}
	if !resp.Snapshot || resp.Revision != 0 || len(resp.Leases) != 0 || len(resp.Removed) != 0 || !resp.ServerTime.Equal(h.now()) {
		t.Fatalf("first poll body = %+v", resp)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	// The body always carries a leases array, never null, so relays can
	// apply it without a nil check.
	if resp.LeaseSync != relay.LeaseSyncVersion || resp.Instance != h.access.instance || len(resp.Instance) != 16 {
		t.Fatalf("answer carries lease_sync %d instance %q, want %d and this process's instance", resp.LeaseSync, resp.Instance, relay.LeaseSyncVersion)
	}
	if !strings.Contains(rec.Body.String(), `"leases":[]`) || !strings.Contains(rec.Body.String(), `"snapshot":true`) {
		t.Fatalf("empty snapshot serialized as %s", rec.Body.String())
	}

	// With leases, the snapshot carries the whole live set and nothing else.
	user := enrollLeaseUser(t, h.store, h.now())
	lease := h.issue(user)
	rec, resp = h.poll(h.relay.ID, h.relay.LeaseToken, "")
	if rec.Code != http.StatusOK || !resp.Snapshot || resp.Revision != 1 || len(resp.Leases) != 1 || resp.Leases[0].ID != lease.ID || resp.Leases[0].Credential != lease.Credential || !resp.Leases[0].ExpiresAt.Equal(lease.ExpiresAt) {
		t.Fatalf("snapshot = %d %+v", rec.Code, resp)
	}
	if strings.Contains(rec.Body.String(), `"removed"`) {
		t.Fatalf("a snapshot carried removals: %s", rec.Body.String())
	}
	// A cursorless poll acknowledges nothing.
	if h.applied() != 0 {
		t.Fatalf("applied = %d after cursorless polls", h.applied())
	}
}

func TestLeasePollIdleHoldAnswersNoContent(t *testing.T) {
	h := newLeaseHarness(t)
	result := <-h.pollAsync(h.after(0))
	if result.rec.Code != http.StatusNoContent || result.elapsed < h.access.pollHold {
		t.Fatalf("after=0 on an empty set answered in %s with %d, want 204 after a full hold", result.elapsed, result.rec.Code)
	}
	if result.rec.Body.Len() != 0 {
		t.Fatalf("204 carried a body: %q", result.rec.Body.String())
	}
	if cc := result.rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
}

func TestLeasePollAnswersDeltasAfterTheCursor(t *testing.T) {
	h := newLeaseHarness(t)
	u1, u2 := enrollLeaseUser(t, h.store, h.now()), enrollLeaseUser(t, h.store, h.now())

	pending := h.pollAsync(h.after(0))
	time.Sleep(50 * time.Millisecond)
	l1 := h.issue(u1)
	result := <-pending
	if result.rec.Code != http.StatusOK || result.elapsed >= h.access.pollHold {
		t.Fatalf("poll after issue: %d in %s (hold %s)", result.rec.Code, result.elapsed, h.access.pollHold)
	}
	if result.resp.LeaseSync != relay.LeaseSyncVersion || result.resp.Snapshot || result.resp.Revision != 1 || len(result.resp.Leases) != 1 || result.resp.Leases[0].ID != l1.ID || result.resp.Leases[0].Credential != l1.Credential || !result.resp.Leases[0].ExpiresAt.Equal(l1.ExpiresAt) || len(result.resp.Removed) != 0 {
		t.Fatalf("woken poll body = %+v, want a delta of lease %+v", result.resp, l1)
	}
	if strings.Contains(result.rec.Body.String(), u1.ID) {
		t.Fatal("the relay response carried a user ID")
	}

	// The next change carries only the lease it touched.
	pending = h.pollAsync(h.after(1))
	time.Sleep(50 * time.Millisecond)
	l2 := h.issue(u2)
	result = <-pending
	if result.rec.Code != http.StatusOK || result.resp.Snapshot || result.resp.Revision != 2 || !equalStrings(entryIDs(result.resp.Leases), []string{l2.ID}) {
		t.Fatalf("second delta = %d %+v, want only %s", result.rec.Code, result.resp, l2.ID)
	}
	// A cursor behind the revision answers at once with everything since.
	stale := <-h.pollAsync(h.after(0))
	if stale.elapsed >= h.access.pollHold || stale.resp.Snapshot || stale.resp.Revision != 2 || !equalStrings(entryIDs(stale.resp.Leases), sortedUnique([]string{l1.ID, l2.ID})) {
		t.Fatalf("stale poll = %+v after %s", stale.resp, stale.elapsed)
	}

	// Disabling a user through the operational API revokes and wakes; the
	// revocation arrives as a removal.
	pending = h.pollAsync(h.after(2))
	time.Sleep(50 * time.Millisecond)
	if rec := h.setStatus(u1.ID, `{"status":"disabled","reason":"test"}`); rec.Code != http.StatusOK {
		t.Fatalf("disable: %d %s", rec.Code, rec.Body.String())
	}
	result = <-pending
	if result.elapsed >= h.access.pollHold || result.resp.Snapshot || result.resp.Revision != 3 || len(result.resp.Leases) != 0 || !equalStrings(result.resp.Removed, []string{l1.ID}) {
		t.Fatalf("poll after revoke = %+v in %s", result.resp, result.elapsed)
	}
}

func TestLeasePollListsLeasesThatExpiredBeforeDeliveryAsRemoved(t *testing.T) {
	h := newLeaseHarness(t)
	lease := h.issue(enrollLeaseUser(t, h.store, h.now()))
	h.advance(h.access.leaseTTL + time.Second)
	rec, resp := h.poll(h.relay.ID, h.relay.LeaseToken, h.after(0))
	if rec.Code != http.StatusOK || resp.Snapshot || resp.Revision != 1 || len(resp.Leases) != 0 || !equalStrings(resp.Removed, []string{lease.ID}) {
		t.Fatalf("delta after expiry = %d %+v", rec.Code, resp)
	}
}

func TestLeasePollCursorIsTheAcknowledgement(t *testing.T) {
	h := newLeaseHarness(t)
	h.issue(enrollLeaseUser(t, h.store, h.now()))

	applied := h.access.notifier.appliedC(h.relay.ID)
	defer applied.release()
	pending := h.pollAsync(h.after(1))
	select {
	case <-applied.C:
	case <-time.After(h.access.pollHold / 2):
		t.Fatal("the cursor did not wake applied waiters")
	}
	if h.applied() != 1 {
		t.Fatalf("applied = %d while the cursor's poll holds, want 1", h.applied())
	}
	if result := <-pending; result.rec.Code != http.StatusNoContent {
		t.Fatalf("held poll at the current revision: %d", result.rec.Code)
	}
	// Re-polling at a recorded cursor writes nothing and wakes nobody.
	again := h.access.notifier.appliedC(h.relay.ID)
	defer again.release()
	if result := <-h.pollAsync(h.after(1)); result.rec.Code != http.StatusNoContent {
		t.Fatalf("idle re-poll: %d", result.rec.Code)
	}
	select {
	case <-again.C:
		t.Fatal("an idle re-poll woke applied waiters")
	default:
	}
}

func TestLeasePollCursorAheadOfTheRevisionGetsASnapshot(t *testing.T) {
	h := newLeaseHarness(t)
	lease := h.issue(enrollLeaseUser(t, h.store, h.now()))
	started := time.Now()
	rec, resp := h.poll(h.relay.ID, h.relay.LeaseToken, h.after(5))
	if rec.Code != http.StatusOK || time.Since(started) >= h.access.pollHold || !resp.Snapshot || resp.Revision != 1 || !equalStrings(entryIDs(resp.Leases), []string{lease.ID}) {
		t.Fatalf("cursor ahead of the revision = %d %+v after %s", rec.Code, resp, time.Since(started))
	}
	// A cursor from another history is not an acknowledgement.
	if h.applied() != 0 {
		t.Fatalf("applied = %d after a cursor ahead of the revision", h.applied())
	}
}

// A cursor this broker process did not hand out — the relay's cursor from
// before a restart, which a restored backup always involves — is no
// acknowledgement, even at or below the current revision: the revisions up
// to it may name other changes now. The poll gets a snapshot at once and
// records nothing.
func TestLeasePollCursorFromAnotherBrokerProcessGetsASnapshot(t *testing.T) {
	h := newLeaseHarness(t)
	var leases []string
	for i := 0; i < 5; i++ {
		leases = append(leases, h.issue(enrollLeaseUser(t, h.store, h.now())).ID)
	}
	started := time.Now()
	rec, resp := h.poll(h.relay.ID, h.relay.LeaseToken, "?after=4&instance=a-previous-process")
	if rec.Code != http.StatusOK || time.Since(started) >= h.access.pollHold || !resp.Snapshot || resp.Revision != 5 || !equalStrings(entryIDs(resp.Leases), sortedUnique(leases)) {
		t.Fatalf("cursor from another process = %d %+v after %s", rec.Code, resp, time.Since(started))
	}
	if h.applied() != 0 {
		t.Fatalf("applied = %d after a cursor from another process", h.applied())
	}
	// A cursor with no instance at all is no acknowledgement either.
	if rec, resp := h.poll(h.relay.ID, h.relay.LeaseToken, "?after=4"); rec.Code != http.StatusOK || !resp.Snapshot || h.applied() != 0 {
		t.Fatalf("cursor without an instance = %d %+v, applied %d", rec.Code, resp, h.applied())
	}
	// The snapshot hands the relay this process's instance; with it the
	// cursor counts.
	if rec, _ := h.poll(h.relay.ID, h.relay.LeaseToken, h.after(5)); rec.Code != http.StatusNoContent || h.applied() != 5 {
		t.Fatalf("cursor from this process = %d, applied %d", rec.Code, h.applied())
	}
	// Each process mints its own instance.
	if other := newAccessService(h.store, Config{}); other.instance == h.access.instance {
		t.Fatal("two broker processes share an instance")
	}
}

func TestLeasePollDeltaOverflowGetsASnapshot(t *testing.T) {
	h := newLeaseHarness(t)
	h.access.deltaLimit = 1
	l1 := h.issue(enrollLeaseUser(t, h.store, h.now()))
	l2 := h.issue(enrollLeaseUser(t, h.store, h.now()))
	rec, resp := h.poll(h.relay.ID, h.relay.LeaseToken, h.after(0))
	if rec.Code != http.StatusOK || !resp.Snapshot || resp.Revision != 2 || !equalStrings(entryIDs(resp.Leases), sortedUnique([]string{l1.ID, l2.ID})) {
		t.Fatalf("overflowing delta = %d %+v", rec.Code, resp)
	}
	// One change fits the limit and stays a delta.
	rec, resp = h.poll(h.relay.ID, h.relay.LeaseToken, h.after(1))
	if rec.Code != http.StatusOK || resp.Snapshot || !equalStrings(entryIDs(resp.Leases), []string{l2.ID}) {
		t.Fatalf("delta within the limit = %d %+v", rec.Code, resp)
	}
}

// A superseded session cannot acknowledge anything: once a re-registration
// minted a new token and reset applied to 0, a poll with the old token is
// refused and leaves applied where the reset put it.
func TestLeasePollStaleTokenCannotRaiseAppliedAfterReRegistration(t *testing.T) {
	h := newLeaseHarness(t)
	h.issue(enrollLeaseUser(t, h.store, h.now()))
	if rec, _ := h.poll(h.relay.ID, h.relay.LeaseToken, h.after(1)); rec.Code != http.StatusNoContent || h.applied() != 1 {
		t.Fatalf("cursor before re-registration: %d, applied %d", rec.Code, h.applied())
	}
	again := registerLeaseRelay(t, h.store, 'P', "poll.example.com", h.now())
	if again.LeaseToken == h.relay.LeaseToken || h.applied() != 0 {
		t.Fatalf("re-registration: same token %v, applied %d", again.LeaseToken == h.relay.LeaseToken, h.applied())
	}
	rec, _ := h.poll(h.relay.ID, h.relay.LeaseToken, h.after(1))
	if rec.Code != http.StatusNotFound || h.applied() != 0 {
		t.Fatalf("stale-token poll: %d, applied %d", rec.Code, h.applied())
	}
	// The new session starts with a snapshot and acknowledges with its cursor.
	if rec, resp := h.poll(h.relay.ID, again.LeaseToken, ""); rec.Code != http.StatusOK || !resp.Snapshot || len(resp.Leases) != 1 {
		t.Fatalf("new session snapshot = %d %+v", rec.Code, resp)
	}
	if rec, _ := h.poll(h.relay.ID, again.LeaseToken, h.after(1)); rec.Code != http.StatusNoContent || h.applied() != 1 {
		t.Fatalf("new session cursor: %d, applied %d", rec.Code, h.applied())
	}
}

func TestLeasePollRefusesWrongTokenLegacyRowsAndUndeclaredProtocol(t *testing.T) {
	h := newLeaseHarness(t)
	legacy, err := h.store.Register(validRegisterRequest(), h.now(), 3*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	undeclared, err := h.store.Register(signedIdentityRequest(t, identitySeed('U'), func(r *relay.RegisterRequest) { r.PublicHost = "u.example.com" }, h.now()), h.now(), 3*time.Minute)
	if err != nil || undeclared.LeaseToken == "" || undeclared.LeaseCapable {
		t.Fatalf("undeclared registration = %+v, %v", undeclared, err)
	}
	for _, tc := range []struct {
		name    string
		relayID string
		token   string
	}{
		{"wrong token", h.relay.ID, "lease_" + strings.Repeat("0", 64)},
		{"missing token", h.relay.ID, ""},
		{"legacy identityless row", legacy.ID, "lease_" + strings.Repeat("0", 64)},
		{"no lease sync declared", undeclared.ID, undeclared.LeaseToken},
		{"unknown relay", "relay_" + strings.Repeat("f", 32), h.relay.LeaseToken},
		{"malformed relay id", "not-a-relay", h.relay.LeaseToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, query := range []string{"", h.after(0)} {
				rec, _ := h.poll(tc.relayID, tc.token, query)
				if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"relay not found"`) {
					t.Fatalf("poll%s: %d %s", query, rec.Code, rec.Body.String())
				}
			}
		})
	}
	if rec, _ := h.poll(h.relay.ID, h.relay.LeaseToken, "?after=-1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative after: %d", rec.Code)
	}
	if rec, _ := h.poll(h.relay.ID, h.relay.LeaseToken, "?after=abc"); rec.Code != http.StatusBadRequest {
		t.Fatalf("non-numeric after: %d", rec.Code)
	}
}

// Unauthenticated polls and abandoned holds leave nothing behind in the
// notifier: subscriptions exist only while an authenticated request waits.
func TestLeasePollRetainsNoStateForRefusedOrAbandonedRequests(t *testing.T) {
	h := newLeaseHarness(t)
	for i := 0; i < 50; i++ {
		id := "relay_" + strings.Repeat(fmt.Sprintf("%x", i%16), 32)
		if rec, _ := h.poll(id, "lease_"+strings.Repeat("0", 64), "?after=0"); rec.Code != http.StatusNotFound {
			t.Fatalf("poll %s: %d", id, rec.Code)
		}
	}
	if rec, _ := h.poll(h.relay.ID, "lease_wrong", h.after(0)); rec.Code != http.StatusNotFound {
		t.Fatalf("wrong token: %d", rec.Code)
	}
	if got := h.access.notifier.waiting(); got != 0 {
		t.Fatalf("%d notifier entries after refused polls", got)
	}
	// A hold that times out releases its subscription too, and a cancelled
	// request likewise.
	if rec, _ := h.poll(h.relay.ID, h.relay.LeaseToken, h.after(0)); rec.Code != http.StatusNoContent {
		t.Fatalf("held poll: %d", rec.Code)
	}
	if got := h.access.notifier.waiting(); got != 0 {
		t.Fatalf("%d notifier entries after a timed-out hold", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/relays/"+h.relay.ID+"/leases"+h.after(0), nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+h.relay.LeaseToken)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.server.ServeHTTP(httptest.NewRecorder(), req)
	}()
	time.Sleep(50 * time.Millisecond)
	if got := h.access.notifier.waiting(); got != 1 {
		t.Fatalf("%d notifier entries while one authenticated poll waits, want 1", got)
	}
	cancel()
	<-done
	if got := h.access.notifier.waiting(); got != 0 {
		t.Fatalf("%d notifier entries after a cancelled hold", got)
	}
}

func TestAdminLeaseLookupResolvesLabel(t *testing.T) {
	h := newLeaseHarness(t)
	user := enrollLeaseUser(t, h.store, h.now())
	leases, err := h.access.issueOne(user.ID, h.relay.ID)
	if err != nil {
		t.Fatal(err)
	}
	auth := map[string]string{"Authorization": "Bearer api-token"}
	for _, path := range []string{"/admin/api/leases/" + leases[0].ID, "/admin/api/leases/lease-" + leases[0].ID} {
		rec := h.do(http.MethodGet, path, "", auth)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		var view leaseView
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		if view.LeaseID != leases[0].ID || view.Label != "lease-"+leases[0].ID || view.UserID != user.ID || view.RelayID != h.relay.ID || view.Status != "live" || view.Revision != 1 || view.RevokedAt != nil {
			t.Fatalf("view = %+v", view)
		}
		if strings.Contains(rec.Body.String(), leases[0].Credential) {
			t.Fatal("the operator view leaked the credential")
		}
	}
	if rec := h.do(http.MethodGet, "/admin/api/leases/"+leases[0].ID, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec := h.do(http.MethodGet, "/admin/api/leases/"+strings.Repeat("0", 32), "", auth); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown lease: %d", rec.Code)
	}
	if rec := h.do(http.MethodGet, "/admin/api/leases/nope", "", auth); rec.Code != http.StatusNotFound {
		t.Fatalf("malformed lease id: %d", rec.Code)
	}
	if rec := h.do(http.MethodDelete, "/admin/api/leases/"+leases[0].ID, "", auth); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("delete: %d", rec.Code)
	}
	if rec := h.setStatus(user.ID, `{"status":"disabled","reason":"test"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	rec := h.do(http.MethodGet, "/admin/api/leases/"+leases[0].ID, "", auth)
	var view leaseView
	_ = json.Unmarshal(rec.Body.Bytes(), &view)
	if view.Status != "revoked" || view.RevokedAt == nil || view.Revision != 2 {
		t.Fatalf("revoked view = %+v", view)
	}
}

// Through the real server: the poll pattern wins over the heartbeat prefix
// pattern, registration echoes the capability, and the heartbeat keeps it.
// The retired ack route is gone: a POST there falls through to the heartbeat
// handler, which refuses the lease bearer.
func TestLeaseRoutesThroughNewServer(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), RegistrationToken: "reg-token", UserTokenKey: testUserTokenKey(), APIToken: "api-token"})
	priv, err := relay.ParseIdentitySeed(identityStoreSeedA)
	if err != nil {
		t.Fatal(err)
	}
	req := validRegisterRequest()
	req.LeaseSync = relay.LeaseSyncVersion
	req.IdentityPublicKey, req.IdentityProof, req.IdentityExpiresAt = relay.SignIdentity(priv, req, time.Now().Add(relay.IdentityProofTTLDirect))
	body, _ := json.Marshal(req)
	rec := httptest.NewRecorder()
	httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body))
	httpReq.Header.Set("Authorization", "Bearer reg-token")
	server.ServeHTTP(rec, httpReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var registered relay.RegisterResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &registered); err != nil {
		t.Fatal(err)
	}
	desc := registered.Descriptor
	if !desc.LeaseCapable || !strings.Contains(rec.Body.String(), fmt.Sprintf(`"lease_sync":%d`, relay.LeaseSyncVersion)) || strings.Contains(rec.Body.String(), "access_leases") {
		t.Fatalf("registration did not echo the lease capability: %s", rec.Body.String())
	}

	do := func(method, path, bearer, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		server.ServeHTTP(rec, r)
		return rec
	}
	if rec := do(http.MethodGet, "/api/v1/relays/"+desc.ID+"/leases", desc.LeaseToken, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"snapshot":true`) {
		t.Fatalf("poll through NewServer: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/relays/"+desc.ID+"/leases/ack", desc.LeaseToken, `{"revision":0}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("retired ack route: %d %s", rec.Code, rec.Body.String())
	}
	// The heartbeat itself still routes to the heartbeat handler and keeps
	// the capability it never carries.
	hb, _ := json.Marshal(relay.HeartbeatRequest{OK: true, LeaseToken: desc.LeaseToken})
	if rec := do(http.MethodPost, "/api/v1/relays/"+desc.ID+"/heartbeat", "reg-token", string(hb)); rec.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/relays/"+desc.ID+"/heartbeat", desc.LeaseToken, string(hb)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("heartbeat with the lease bearer: %d", rec.Code)
	}
	// Admin lease lookup is registered too.
	if rec := do(http.MethodGet, "/admin/api/leases/"+strings.Repeat("0", 32), "api-token", ""); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "lease not found") {
		t.Fatalf("admin lease route: %d %s", rec.Code, rec.Body.String())
	}
}

// A relay that declares only the retired access_leases flag registers fine
// but without the capability: the response echoes neither flag, so it never
// starts a syncer, and the lease endpoint refuses its token.
func TestRetiredLeaseCapabilityRegistersWithoutLeases(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), RegistrationToken: "reg-token", UserTokenKey: testUserTokenKey()})
	priv, err := relay.ParseIdentitySeed(identityStoreSeedA)
	if err != nil {
		t.Fatal(err)
	}
	req := validRegisterRequest()
	req.IdentityPublicKey, req.IdentityProof, req.IdentityExpiresAt = relay.SignIdentity(priv, req, time.Now().Add(relay.IdentityProofTTLDirect))
	// What a relay built before lease_sync sends: the signed request plus
	// the old flag, which the identity statement never covered.
	var raw map[string]any
	body, _ := json.Marshal(req)
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	raw["access_leases"] = true
	body, _ = json.Marshal(raw)
	rec := httptest.NewRecorder()
	httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body))
	httpReq.Header.Set("Authorization", "Bearer reg-token")
	server.ServeHTTP(rec, httpReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "access_leases") || strings.Contains(rec.Body.String(), "lease_sync") {
		t.Fatalf("a retired-capability registration was echoed a capability: %s", rec.Body.String())
	}
	var registered relay.RegisterResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &registered); err != nil {
		t.Fatal(err)
	}
	desc := registered.Descriptor
	if desc.LeaseCapable || desc.LeaseToken == "" {
		t.Fatalf("registration = capable %v token %q", desc.LeaseCapable, desc.LeaseToken)
	}
	for _, query := range []string{"", "?after=0"} {
		poll := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/relays/"+desc.ID+"/leases"+query, nil)
		r.Header.Set("Authorization", "Bearer "+desc.LeaseToken)
		server.ServeHTTP(poll, r)
		if poll.Code != http.StatusNotFound || !strings.Contains(poll.Body.String(), "relay not found") {
			t.Fatalf("poll%s from a retired-capability relay: %d %s", query, poll.Code, poll.Body.String())
		}
	}
}

// The capability is private registration state: a legacy identityless
// registration can never claim it, a heartbeat never changes it, and the
// public directory never carries it.
func TestLeaseCapabilityIsRegistrationOnly(t *testing.T) {
	store := NewStore()
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	legacyReq := validRegisterRequest()
	legacyReq.LeaseSync = relay.LeaseSyncVersion
	legacy, err := store.Register(legacyReq, now, 3*time.Minute)
	if err != nil || legacy.LeaseCapable {
		t.Fatalf("legacy registration lease_capable = %v, %v", legacy.LeaseCapable, err)
	}
	desc := registerLeaseRelay(t, store, 'Q', "q.example.com", now)
	renewed, err := store.Heartbeat(desc.ID, desc.LeaseToken, volunteerAuth, "", now.Add(time.Minute), 3*time.Minute)
	if err != nil || !renewed.LeaseCapable {
		t.Fatalf("heartbeat lost the capability: %v %v", renewed.LeaseCapable, err)
	}
	listed, err := store.List(now.Add(time.Minute), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range listed {
		body, _ := json.Marshal(d)
		if bytes.Contains(body, []byte("lease")) {
			t.Fatalf("public descriptor carries lease state: %s", body)
		}
	}
	// Re-registering without the declaration withdraws it.
	plain := signedIdentityRequest(t, identitySeed('Q'), func(r *relay.RegisterRequest) { r.PublicHost = "q.example.com" }, now.Add(2*time.Minute))
	again, err := store.Register(plain, now.Add(2*time.Minute), 3*time.Minute)
	if err != nil || again.LeaseCapable {
		t.Fatalf("re-registration without lease_sync kept lease_capable: %v %v", again.LeaseCapable, err)
	}
}

func TestLeaseServiceAppliesConfiguredCapsAndTTL(t *testing.T) {
	store := NewStore()
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	access := newAccessService(store, Config{AccessLeaseTTL: 10 * time.Minute, MaxLeasesPerUser: 1})
	access.now = func() time.Time { return now }
	user := enrollLeaseUser(t, store, now)
	a, b := "relay_"+strings.Repeat("a", 32), "relay_"+strings.Repeat("b", 32)
	first, err := access.issueOne(user.ID, a)
	if err != nil || len(first) != 1 || !first[0].ExpiresAt.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("issue = %+v, %v", first, err)
	}
	second, err := access.issueOne(user.ID, b)
	if err != nil || len(second) != 1 {
		t.Fatalf("second issue = %+v, %v", second, err)
	}
	if evicted, _ := store.LeaseByID(context.Background(), first[0].ID); evicted.RevokedAt.IsZero() {
		t.Fatal("the per-user cap of 1 did not evict the first lease")
	}
	if _, err := access.issueOne("user_"+strings.Repeat("0", 32), a); err == nil {
		t.Fatal("issuing for an unknown user succeeded")
	}
	if newAccessService(relayOnlyStore{store}, Config{}) != nil {
		t.Fatal("a relay-only store must yield no access service")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("an out-of-range lease TTL must panic at construction")
		}
	}()
	newAccessService(store, Config{AccessLeaseTTL: time.Second})
}

var _ = brokerapi.UserStatusEnabled
