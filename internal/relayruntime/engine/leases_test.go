// SPDX-License-Identifier: GPL-3.0-or-later

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"openrung/internal/relay"
	"openrung/internal/relayruntime"
)

// shortLeaseTiming runs the lease syncer's backoff and expiry sweep in
// milliseconds for the test's lifetime.
func shortLeaseTiming(t *testing.T) {
	t.Helper()
	minBackoff, maxBackoff, expiry := leaseSyncMinBackoff, leaseSyncMaxBackoff, leaseExpiryInterval
	leaseSyncMinBackoff, leaseSyncMaxBackoff, leaseExpiryInterval = 20*time.Millisecond, 100*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { leaseSyncMinBackoff, leaseSyncMaxBackoff, leaseExpiryInterval = minBackoff, maxBackoff, expiry })
}

// leaseEmails returns the lease-* labels xray currently accepts.
func (r *recordingUsers) leaseEmails() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var emails []string
	for email := range r.accepted {
		if strings.HasPrefix(email, relay.LeaseEmailPrefix) {
			emails = append(emails, email)
		}
	}
	return emails
}

// count returns how many adds and removes touched labels with prefix.
func (r *recordingUsers) count(prefix string) (adds, removes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, email := range r.adds {
		if strings.HasPrefix(email, prefix) {
			adds++
		}
	}
	for _, email := range r.removes {
		if strings.HasPrefix(email, prefix) {
			removes++
		}
	}
	return adds, removes
}

func leaseEntry(id, credential string, expiresIn time.Duration) relay.LeaseEntry {
	return relay.LeaseEntry{ID: id, Credential: credential, ExpiresAt: time.Now().UTC().Add(expiresIn)}
}

// A lease-capable session declares lease_sync, starts with a snapshot,
// installs the broker's leases under lease-<id> labels, acknowledges each
// applied revision with its next poll's cursor, and is online once the first
// (empty) set is applied.
func TestDirectSessionInstallsLeasesAndAcknowledgesWithItsCursor(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)

	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	_, _, registered := broker.stats()
	if registered.LeaseSync != relay.LeaseSyncVersion {
		t.Fatalf("a rotating session declared lease_sync %d, want %d", registered.LeaseSync, relay.LeaseSyncVersion)
	}
	if afters := broker.pollAfters(); len(afters) == 0 || afters[0] != -1 {
		t.Fatalf("the first poll of a session must ask for a snapshot: afters %v", afters)
	}
	eventually(t, 3*time.Second, "the empty set acknowledged", func() bool { return broker.acknowledged(0) })
	if len(users.leaseEmails()) != 0 {
		t.Fatalf("leases installed from an empty set: %v", users.leaseEmails())
	}

	revision := broker.setLeases(leaseEntry("aaaa", "11111111-2222-4333-8444-555555555551", time.Hour))
	eventually(t, 3*time.Second, "lease installed and acknowledged", func() bool {
		return broker.acknowledged(revision) && broker.applied() == revision
	})
	if !users.has("11111111-2222-4333-8444-555555555551") || len(users.leaseEmails()) != 1 || users.leaseEmails()[0] != "lease-aaaa" {
		t.Fatalf("accepted after install: %v / %v", users.acceptedIDs(), users.leaseEmails())
	}
	// After the first snapshot the session follows deltas: never another
	// snapshot while every apply succeeds.
	for i, answer := range broker.answers() {
		if answer == "snapshot" && i > 0 {
			t.Fatalf("answers %v: a snapshot after the first with nothing failing", broker.answers())
		}
	}
	// The shared rotating credentials are untouched by lease traffic.
	if _, removes := users.count("cred-"); removes != 0 {
		t.Fatalf("lease sync retired %d shared credentials", removes)
	}
}

// Deltas touch only what changed: a revocation removes exactly that user,
// an expiry-only change updates the local window with no xray call, and a
// lease the delta does not mention stays installed.
func TestDirectSessionAppliesDeltas(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })

	a := leaseEntry("aaaa", "11111111-2222-4333-8444-555555555551", time.Hour)
	b := leaseEntry("bbbb", "11111111-2222-4333-8444-555555555552", time.Hour)
	revision := broker.setLeases(a, b)
	eventually(t, 3*time.Second, "both installed", func() bool { return broker.acknowledged(revision) })
	if adds, _ := users.count("lease-"); adds != 2 {
		t.Fatalf("lease adds = %d, want 2", adds)
	}

	// Expiry-only change of a: the delta carries a alone, b stays.
	a2 := a
	a2.ExpiresAt = a.ExpiresAt.Add(time.Hour)
	revision = broker.setLeases(a2, b)
	eventually(t, 3*time.Second, "extension acknowledged", func() bool { return broker.acknowledged(revision) })
	if adds, removes := users.count("lease-"); adds != 2 || removes != 0 || !users.has(b.Credential) {
		t.Fatalf("an expiry-only change touched xray: adds %d removes %d, b installed %v", adds, removes, users.has(b.Credential))
	}

	// Revocation of b.
	revision = broker.setLeases(a2)
	eventually(t, 3*time.Second, "revocation acknowledged", func() bool { return broker.acknowledged(revision) })
	emails := users.leaseEmails()
	if len(emails) != 1 || emails[0] != "lease-aaaa" || users.has(b.Credential) {
		t.Fatalf("after revocation xray accepts %v", users.acceptedIDs())
	}
	if adds, removes := users.count("lease-"); adds != 2 || removes != 1 {
		t.Fatalf("revocation adds %d removes %d, want 2 / 1", adds, removes)
	}
	// Cursors never go backwards.
	cursors := broker.cursors()
	for i := 1; i < len(cursors); i++ {
		if cursors[i] < cursors[i-1] {
			t.Fatalf("cursors went backwards: %v", cursors)
		}
	}
	for _, answer := range broker.answers()[1:] {
		if answer == "snapshot" {
			t.Fatalf("answers %v: a snapshot after the first with nothing failing", broker.answers())
		}
	}
}

// Through a broker outage leases keep working until their local expiry,
// which is computed against the broker's server_time so a clock offset
// between the two never shifts the window; then they are removed with no
// broker contact.
func TestDirectSessionExpiresLeasesLocallyDuringOutage(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })

	// The fake stamps server_time with its own clock, so an entry expiring
	// 400 ms after now expires 400 ms after the relay saw it.
	short := leaseEntry("cccc", "11111111-2222-4333-8444-555555555553", 400*time.Millisecond)
	long := leaseEntry("dddd", "11111111-2222-4333-8444-555555555554", time.Hour)
	revision := broker.setLeases(short, long)
	eventually(t, 3*time.Second, "installed", func() bool { return broker.acknowledged(revision) })
	broker.mu.Lock()
	broker.failLeasePolls = true
	broker.failHeartbeats = true
	broker.mu.Unlock()
	eventually(t, 3*time.Second, "short lease expired locally", func() bool { return !users.has(short.Credential) })
	if !users.has(long.Credential) {
		t.Fatal("the long lease was removed with it")
	}
	if cursor, _ := broker.lastCursor(); cursor != revision {
		t.Fatalf("local expiry moved the cursor: %v", broker.cursors())
	}
}

// A 404 on the lease channel means the registration is gone: the syncer
// waits for the heartbeat to re-register and continues with the new lease
// token, starting with a snapshot and acknowledging it.
func TestDirectSessionLeaseSyncFollowsReRegistration(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	revision := broker.setLeases(leaseEntry("eeee", "11111111-2222-4333-8444-555555555555", time.Hour))
	eventually(t, 3*time.Second, "installed", func() bool { return broker.acknowledged(revision) })
	pollsBefore := len(broker.pollAfters())

	broker.mu.Lock()
	broker.notFoundOnce = true
	broker.leaseNotFoundOnce = true
	broker.mu.Unlock()
	eventually(t, 5*time.Second, "re-registration", func() bool { return eng.Status().RelayID == "relay_2" })
	eventually(t, 5*time.Second, "snapshot and acknowledgement on the new token", func() bool {
		_, bearers := broker.leaseStats()
		afters := broker.pollAfters()
		snapshot := false
		for _, after := range afters[pollsBefore:] {
			snapshot = snapshot || after < 0
		}
		return snapshot && broker.applied() == revision && bearers[len(bearers)-1] == "lease_relay_2"
	})
	if !users.has("11111111-2222-4333-8444-555555555555") {
		t.Fatalf("lease dropped across re-registration: %v", users.acceptedIDs())
	}
}

// A broker that does not echo the capability — or a session that disabled
// leases, or one with no managed xray — never polls, and goes online right
// after registration as before.
func TestDirectSessionSkipsLeasesWithoutCapability(t *testing.T) {
	shortRotation(t, time.Hour)
	t.Run("broker without leases", func(t *testing.T) {
		broker := &fakeBroker{}
		users := newRecordingUsers()
		eng, _ := startRotatingSession(t, broker, users)
		eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
		_, _, registered := broker.stats()
		if registered.LeaseSync != relay.LeaseSyncVersion {
			t.Fatal("the session did not offer the capability")
		}
		time.Sleep(100 * time.Millisecond)
		if polls, _ := broker.leaseStats(); polls != 0 {
			t.Fatalf("polled %d times with no capability echo", polls)
		}
	})
	t.Run("leases disabled", func(t *testing.T) {
		broker := &fakeBroker{leaseCapable: true}
		users := newRecordingUsers()
		ts := httptest.NewServer(broker.handler())
		t.Cleanup(ts.Close)
		eng := New(Config{BrokerURL: ts.URL, Mode: ModeDirect, ListenPort: freePort(t), Identity: testIdentity, DisableXray: true, DisableAccessLeases: true, ConfigDir: t.TempDir()}, Events{})
		eng.cfg.HeartbeatInterval = 50 * time.Millisecond
		eng.newXrayUsers = func(Config, string) relayruntime.XrayUserManager { return users }
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = eng.runDirectSession(ctx, &relayruntime.BrokerClient{BaseURL: ts.URL}, eng.cfg, "no-leases", testIdentity, "127.0.0.1", directOnlyListenHost)
		}()
		t.Cleanup(func() { cancel(); <-done })
		eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
		_, _, registered := broker.stats()
		if registered.LeaseSync != 0 {
			t.Fatal("a session with leases disabled declared the capability")
		}
		if polls, _ := broker.leaseStats(); polls != 0 {
			t.Fatalf("polled %d times with leases disabled", polls)
		}
	})
	t.Run("static credential", func(t *testing.T) {
		broker := &fakeBroker{leaseCapable: true}
		ts := httptest.NewServer(broker.handler())
		t.Cleanup(ts.Close)
		eng := New(Config{BrokerURL: ts.URL, Mode: ModeDirect, ListenPort: freePort(t), Identity: testIdentity, DisableXray: true, DisableCredentialRotation: true, ConfigDir: t.TempDir()}, Events{})
		eng.cfg.HeartbeatInterval = 50 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = eng.runDirectSession(ctx, &relayruntime.BrokerClient{BaseURL: ts.URL}, eng.cfg, "static", testIdentity, "127.0.0.1", directOnlyListenHost)
		}()
		t.Cleanup(func() { cancel(); <-done })
		eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
		_, _, registered := broker.stats()
		if registered.LeaseSync != 0 {
			t.Fatal("a static session declared the capability it cannot honour")
		}
	})
}

// Ending the session removes every installed lease user, so a stopped relay
// leaves no per-client credential behind in a still-running xray.
func TestDirectSessionRemovesLeasesOnStop(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, cancel := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	revision := broker.setLeases(leaseEntry("ffff", "11111111-2222-4333-8444-555555555556", time.Hour))
	eventually(t, 3*time.Second, "installed", func() bool { return broker.acknowledged(revision) })
	cancel()
	eventually(t, 3*time.Second, "lease removed at stop", func() bool { return len(users.leaseEmails()) == 0 })
}

// A partial xray failure never advances the cursor: the syncer drops it,
// retries with snapshots until every user is installed, and only then
// acknowledges the revision.
func TestDirectSessionNeverAcknowledgesPartialInstalls(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	eventually(t, 3*time.Second, "the empty set acknowledged", func() bool { return broker.acknowledged(0) })
	pollsBefore := len(broker.pollAfters())

	users.mu.Lock()
	users.failAddsPrefix = relay.LeaseEmailPrefix
	users.mu.Unlock()
	revision := broker.setLeases(leaseEntry("gggg", "11111111-2222-4333-8444-555555555557", time.Hour))
	eventually(t, 3*time.Second, "a snapshot retry after the failed delta", func() bool {
		afters := broker.pollAfters()
		for _, after := range afters[pollsBefore:] {
			if after < 0 {
				return true
			}
		}
		return false
	})
	time.Sleep(200 * time.Millisecond)
	for _, cursor := range broker.cursors() {
		if cursor == revision {
			t.Fatal("a revision was acknowledged while xray refused the install")
		}
	}
	if broker.applied() == revision {
		t.Fatal("the broker recorded a revision the relay never applied")
	}
	users.mu.Lock()
	users.failAddsPrefix = ""
	users.mu.Unlock()
	eventually(t, 3*time.Second, "install retried and acknowledged", func() bool {
		return broker.acknowledged(revision) && users.has("11111111-2222-4333-8444-555555555557")
	})
}

// The session goes online only once its first set is applied: while xray
// refuses the first snapshot's lease it stays offline and keeps retrying,
// and it goes online on the apply that succeeds.
func TestDirectSessionGoesOnlineOnlyAfterTheFirstApply(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	revision := broker.setLeases(leaseEntry("hhhh", "11111111-2222-4333-8444-555555555558", time.Hour))
	users := newRecordingUsers()
	users.failAddsPrefix = relay.LeaseEmailPrefix
	eng, _ := startRotatingSession(t, broker, users)

	eventually(t, 5*time.Second, "two snapshot attempts", func() bool { polls, _ := broker.leaseStats(); return polls >= 2 })
	if eng.Status().Phase == PhaseOnline {
		t.Fatal("online while the first set could not be applied")
	}
	if cursors := broker.cursors(); len(cursors) != 0 {
		t.Fatalf("acknowledged %v without applying anything", cursors)
	}
	users.mu.Lock()
	users.failAddsPrefix = ""
	users.mu.Unlock()
	eventually(t, 5*time.Second, "online after the first apply", func() bool { return eng.Status().Phase == PhaseOnline })
	eventually(t, 3*time.Second, "acknowledged", func() bool { return broker.acknowledged(revision) })
}

// A re-registration the lease channel never saw as a 404 (the heartbeat
// re-registered between polls) still restarts synchronisation on the new
// token: the next poll is a snapshot and the cursor after it acknowledges
// the set again, so the broker's reset applied revision is covered even at
// an unchanged revision.
func TestDirectSessionReRegistrationWithoutLease404TakesASnapshot(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	revision := broker.setLeases(leaseEntry("iiii", "11111111-2222-4333-8444-555555555559", time.Hour))
	eventually(t, 3*time.Second, "installed", func() bool { return broker.acknowledged(revision) && broker.applied() == revision })
	pollsBefore := len(broker.pollAfters())

	// Only the heartbeat sees the 404; lease polls keep succeeding.
	broker.mu.Lock()
	broker.notFoundOnce = true
	broker.mu.Unlock()
	eventually(t, 5*time.Second, "re-registration", func() bool { return eng.Status().RelayID == "relay_2" })
	eventually(t, 5*time.Second, "snapshot and acknowledgement on the new token", func() bool {
		afters := broker.pollAfters()
		_, bearers := broker.leaseStats()
		snapshotOnNew := false
		for i, after := range afters[pollsBefore:] {
			snapshotOnNew = snapshotOnNew || (after < 0 && bearers[pollsBefore+i] == "lease_relay_2")
		}
		return snapshotOnNew && broker.applied() == revision && bearers[len(bearers)-1] == "lease_relay_2"
	})
}

// Roughly once per leaseSnapshotInterval the syncer takes a snapshot even
// though every delta applied, which repairs drift no delta would mention: a
// lease the broker dropped without a revision step is removed.
func TestDirectSessionTakesAnAntiEntropySnapshot(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	previous := leaseSnapshotInterval
	leaseSnapshotInterval = 400 * time.Millisecond
	t.Cleanup(func() { leaseSnapshotInterval = previous })
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	keep := leaseEntry("nnnn", "11111111-2222-4333-8444-555555555590", time.Hour)
	stray := leaseEntry("oooo", "11111111-2222-4333-8444-555555555591", time.Hour)
	revision := broker.setLeases(keep, stray)
	eventually(t, 3*time.Second, "installed", func() bool { return broker.acknowledged(revision) })

	broker.driftLeases(keep)
	eventually(t, 3*time.Second, "the snapshot removed the stray lease", func() bool { return !users.has(stray.Credential) })
	if !users.has(keep.Credential) {
		t.Fatal("the snapshot removed a lease the broker still lists")
	}
	snapshots := 0
	for _, answer := range broker.answers() {
		if answer == "snapshot" {
			snapshots++
		}
	}
	_, bearers := broker.leaseStats()
	if snapshots < 2 || eng.Status().RelayID != "relay_1" || bearers[len(bearers)-1] != "lease_relay_1" {
		t.Fatalf("%d snapshots on relay %s: the drift was repaired some other way", snapshots, eng.Status().RelayID)
	}
}

// Local expiry is not held up by a slow reconcile: with a management API
// that takes 150 ms per add and a batch of five new leases, an installed
// lease that expires during the batch is removed between operations rather
// than after the whole batch.
func TestDirectSessionExpiresLeasesBetweenSlowReconcileOperations(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })

	// Thirty long-lived leases are installed first: the sweep must not wait
	// behind a slow install once per installed entry.
	short := leaseEntry("ssss", "11111111-2222-4333-8444-555555555560", 250*time.Millisecond)
	installed := []relay.LeaseEntry{short}
	for i := 0; i < 30; i++ {
		installed = append(installed, leaseEntry(fmt.Sprintf("l%03d", i), fmt.Sprintf("11111111-2222-4333-8444-5555555556%02d", i), time.Hour))
	}
	revision := broker.setLeases(installed...)
	eventually(t, 3*time.Second, "short lease installed", func() bool { return broker.acknowledged(revision) })

	users.mu.Lock()
	users.addDelay = 150 * time.Millisecond
	users.mu.Unlock()
	batch := installed
	for i := 0; i < 5; i++ {
		batch = append(batch, leaseEntry(fmt.Sprintf("b%03d", i), fmt.Sprintf("11111111-2222-4333-8444-55555555556%d", i+1), time.Hour))
	}
	broker.setLeases(batch...)
	eventually(t, 2*time.Second, "short lease expired mid-batch", func() bool { return !users.has(short.Credential) })
	if adds, _ := users.count("lease-b"); adds >= 5 {
		t.Fatalf("the expiry waited for the whole batch (%d of 5 adds done)", adds)
	}
	eventually(t, 3*time.Second, "batch finished", func() bool { adds, _ := users.count("lease-b"); return adds == 5 })
}

// A withdrawn capability keeps the lease worker alive in drain mode: a
// removal that fails is retried until it succeeds, and the expiry sweep
// keeps running, so no credential is left installed with nothing enforcing
// its end. Re-confirming the capability resumes synchronisation.
func TestDirectSessionDrainsWithRetriesWhenCapabilityWithdrawn(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	long := leaseEntry("kkkk", "11111111-2222-4333-8444-555555555580", time.Hour)
	short := leaseEntry("mmmm", "11111111-2222-4333-8444-555555555581", 400*time.Millisecond)
	revision := broker.setLeases(long, short)
	eventually(t, 3*time.Second, "installed", func() bool { return broker.acknowledged(revision) })

	users.mu.Lock()
	users.failRemoves = true
	users.mu.Unlock()
	broker.mu.Lock()
	broker.leaseCapable = false
	broker.notFoundOnce = true
	broker.mu.Unlock()
	eventually(t, 5*time.Second, "re-registration without the capability", func() bool { return eng.Status().RelayID == "relay_2" })
	time.Sleep(600 * time.Millisecond)
	if !users.has(long.Credential) || !users.has(short.Credential) {
		t.Fatalf("removals failed yet leases disappeared: %v", users.acceptedIDs())
	}
	polls, _ := broker.leaseStats()

	users.mu.Lock()
	users.failRemoves = false
	users.mu.Unlock()
	eventually(t, 3*time.Second, "drain retried until empty", func() bool { return len(users.leaseEmails()) == 0 })
	time.Sleep(200 * time.Millisecond)
	if after, _ := broker.leaseStats(); after != polls {
		t.Fatalf("drain mode polled the broker (%d → %d)", polls, after)
	}

	// Re-confirmation resumes: a snapshot on the new token, acknowledged.
	cursorsBefore := len(broker.cursors())
	broker.mu.Lock()
	broker.leaseCapable = true
	broker.notFoundOnce = true
	broker.mu.Unlock()
	eventually(t, 5*time.Second, "resumed on relay_3", func() bool {
		_, bearers := broker.leaseStats()
		return eng.Status().RelayID == "relay_3" && len(broker.cursors()) > cursorsBefore && bearers[len(bearers)-1] == "lease_relay_3"
	})
	eventually(t, 3*time.Second, "set re-installed", func() bool { return users.has(long.Credential) })
}

// A broker upgraded mid-session starts echoing the capability on the next
// re-registration; the syncer starts then, without a relay restart.
func TestDirectSessionStartsLeaseSyncWhenReRegistrationGainsCapability(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	time.Sleep(100 * time.Millisecond)
	if polls, _ := broker.leaseStats(); polls != 0 {
		t.Fatalf("polled %d times before the broker understood leases", polls)
	}
	onlineAt := eng.Status().StartedAtMs

	broker.mu.Lock()
	broker.leaseCapable = true
	broker.notFoundOnce = true
	broker.mu.Unlock()
	eventually(t, 5*time.Second, "re-registration", func() bool { return eng.Status().RelayID == "relay_2" })
	eventually(t, 5*time.Second, "lease sync started on the new session", func() bool {
		_, bearers := broker.leaseStats()
		return broker.acknowledged(0) && len(bearers) > 0 && bearers[0] == "lease_relay_2"
	})
	revision := broker.setLeases(leaseEntry("jjjj", "11111111-2222-4333-8444-555555555570", time.Hour))
	eventually(t, 3*time.Second, "lease installed", func() bool {
		return broker.acknowledged(revision) && users.has("11111111-2222-4333-8444-555555555570")
	})
	if eng.Status().StartedAtMs != onlineAt {
		t.Fatal("a later syncer start reset the online time")
	}

	// And a broker that stops echoing it ends the syncer, which removes the
	// leases it installed.
	broker.mu.Lock()
	broker.leaseCapable = false
	broker.notFoundOnce = true
	broker.mu.Unlock()
	eventually(t, 5*time.Second, "re-registration without the capability", func() bool { return eng.Status().RelayID == "relay_3" })
	eventually(t, 3*time.Second, "leases removed", func() bool { return len(users.leaseEmails()) == 0 })
	polls, _ := broker.leaseStats()
	time.Sleep(300 * time.Millisecond)
	if after, _ := broker.leaseStats(); after != polls {
		t.Fatalf("the syncer kept polling after the capability was withdrawn (%d → %d)", polls, after)
	}
}

// A drain whose removals keep failing backs off even when the session has
// moved past the generation the syncer last polled with (a re-registration
// while leases are off): the session-change shortcut is for polling only.
func TestFailingDrainKeepsItsBackoffAcrossSessionChanges(t *testing.T) {
	minBackoff, maxBackoff, expiry := leaseSyncMinBackoff, leaseSyncMaxBackoff, leaseExpiryInterval
	leaseSyncMinBackoff, leaseSyncMaxBackoff, leaseExpiryInterval = 200*time.Millisecond, time.Second, time.Hour
	t.Cleanup(func() { leaseSyncMinBackoff, leaseSyncMaxBackoff, leaseExpiryInterval = minBackoff, maxBackoff, expiry })

	users := newRecordingUsers()
	users.failRemoves = true
	session := &leaseSession{}
	session.set("relay_1", "lease_relay_1") // generation 1; the syncer never polled it
	syncer := newLeaseSync(&relayruntime.BrokerClient{BaseURL: "http://127.0.0.1:1"}, session, users, time.Hour, func(string, ...any) {})
	syncer.installed["0123456789abcdef0123456789abcdef"] = installedLease{credential: "44444444-2222-4333-8444-555555555555", expiresAt: time.Now().Add(time.Hour)}
	// Inactive from the start: the worker drains, and every removal fails.

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); syncer.run(ctx) }()
	time.Sleep(500 * time.Millisecond)
	session.set("relay_1", "lease_relay_2") // a re-registration while draining
	time.Sleep(500 * time.Millisecond)
	users.mu.Lock()
	attempts := users.removeAttempts
	users.mu.Unlock()
	cancel()
	<-done
	// Backoff 200 ms doubling to 1 s over one second allows a handful of
	// attempts; a loop that skips the backoff makes thousands.
	if attempts > 10 {
		t.Fatalf("%d removal attempts in one second: the failing drain spun without backoff", attempts)
	}
	if attempts == 0 {
		t.Fatal("the drain never tried to remove the lease")
	}
}

// The cursor moves only with an answer that applied in full: a 204 leaves
// it, a delta advances it, a delta whose apply failed drops it so the next
// poll asks for a snapshot, and an answer to a snapshot request that is not
// a snapshot (a delta or a 204) is refused. A delta installs and removes only what it lists
// (an entry already expired by the broker's clock counts as a removal), and
// onApplied fires once, after the first apply.
func TestLeaseSyncCursorFollowsOnlyFullyAppliedAnswers(t *testing.T) {
	at := time.Now().UTC()
	entry := func(id, credential string, expiresIn time.Duration) relay.LeaseEntry {
		return relay.LeaseEntry{ID: id, Credential: credential, ExpiresAt: at.Add(expiresIn)}
	}
	a := entry("aaaa", "11111111-2222-4333-8444-5555555555a1", time.Hour)
	b := entry("bbbb", "11111111-2222-4333-8444-5555555555a2", time.Hour)
	c := entry("cccc", "11111111-2222-4333-8444-5555555555a3", time.Hour)
	d := entry("dddd", "11111111-2222-4333-8444-5555555555a4", time.Hour)
	e := entry("eeee", "11111111-2222-4333-8444-5555555555a5", time.Hour)
	expiredD := d
	expiredD.ExpiresAt = at.Add(-time.Second)
	v := relay.LeaseSyncVersion
	script := []*relay.LeaseSyncResponse{
		{LeaseSync: v, Instance: "i1", ServerTime: at, Revision: 3, Snapshot: true, Leases: []relay.LeaseEntry{a, b, d}},
		nil, // 204
		{LeaseSync: v, Instance: "i1", ServerTime: at, Revision: 5, Leases: []relay.LeaseEntry{c, expiredD}, Removed: []string{a.ID}},
		{LeaseSync: v, Instance: "i1", ServerTime: at, Revision: 6, Leases: []relay.LeaseEntry{e}},
		{LeaseSync: v, Instance: "i1", ServerTime: at, Revision: 6, Leases: []relay.LeaseEntry{b, c, e}},
		nil, // 204 to a snapshot request
		{LeaseSync: v, Instance: "i1", ServerTime: at, Revision: 6, Snapshot: true, Leases: []relay.LeaseEntry{b, c, e}},
	}
	var mu sync.Mutex
	var afters []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		afters = append(afters, r.URL.Query().Get("after"))
		next := script[0]
		script = script[1:]
		mu.Unlock()
		if next == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(next)
	}))
	t.Cleanup(server.Close)

	users := newRecordingUsers()
	session := &leaseSession{}
	session.set("relay_1", "lease_relay_1")
	syncer := newLeaseSync(&relayruntime.BrokerClient{BaseURL: server.URL}, session, users, time.Hour, func(string, ...any) {})
	syncer.setActive(true)
	announced := 0
	syncer.onApplied = func() { announced++ }
	installed := func() []string {
		emails := users.leaseEmails()
		sort.Strings(emails)
		return emails
	}
	ctx := context.Background()

	if !syncer.step(ctx) || !reflect.DeepEqual(installed(), []string{"lease-aaaa", "lease-bbbb", "lease-dddd"}) || announced != 1 {
		t.Fatalf("snapshot: installed %v, announced %d", installed(), announced)
	}
	if !syncer.step(ctx) {
		t.Fatal("a 204 counted as a failure")
	}
	if !syncer.step(ctx) || !reflect.DeepEqual(installed(), []string{"lease-bbbb", "lease-cccc"}) {
		t.Fatalf("delta: installed %v, want b kept, c added, a and the expired d removed", installed())
	}
	users.mu.Lock()
	users.failAdds = true
	users.mu.Unlock()
	if syncer.step(ctx) {
		t.Fatal("a delta that could not be installed counted as applied")
	}
	users.mu.Lock()
	users.failAdds = false
	users.mu.Unlock()
	if syncer.step(ctx) {
		t.Fatal("a delta answering a snapshot request was applied")
	}
	if syncer.step(ctx) {
		t.Fatal("a 204 answering a snapshot request counted as success (the loop would skip its backoff)")
	}
	if !syncer.step(ctx) || !reflect.DeepEqual(installed(), []string{"lease-bbbb", "lease-cccc", "lease-eeee"}) {
		t.Fatalf("snapshot after the failures: installed %v", installed())
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"", "3", "3", "5", "", "", ""}; !reflect.DeepEqual(afters, want) {
		t.Fatalf("cursors sent = %q, want %q", afters, want)
	}
	if announced != 1 {
		t.Fatalf("onApplied ran %d times", announced)
	}
}

// The anti-entropy interval is jittered by up to a quarter either way.
func TestJitteredSnapshotIntervalStaysWithinAQuarter(t *testing.T) {
	low, high := leaseSnapshotInterval*3/4, leaseSnapshotInterval*5/4
	seen := map[time.Duration]bool{}
	for i := 0; i < 200; i++ {
		got := jitteredSnapshotInterval()
		if got < low || got > high {
			t.Fatalf("interval %s outside [%s, %s]", got, low, high)
		}
		seen[got] = true
	}
	if len(seen) < 2 {
		t.Fatal("the interval is not jittered")
	}
}

// An answer without this relay's lease_sync marker — what a broker rolled
// back to the retired protocol sends: its whole set, no snapshot flag — is
// never applied, not even as the delta it would read as. The syncer switches
// to draining at once and asks the session to register again.
func TestLeaseSyncRefusesAnswersOfAnotherProtocol(t *testing.T) {
	at := time.Now().UTC()
	a := relay.LeaseEntry{ID: "aaaa", Credential: "11111111-2222-4333-8444-5555555555b1", ExpiresAt: at.Add(time.Hour)}
	b := relay.LeaseEntry{ID: "bbbb", Credential: "11111111-2222-4333-8444-5555555555b2", ExpiresAt: at.Add(time.Hour)}
	c := relay.LeaseEntry{ID: "cccc", Credential: "11111111-2222-4333-8444-5555555555b3", ExpiresAt: at.Add(time.Hour)}
	script := []*relay.LeaseSyncResponse{
		{LeaseSync: relay.LeaseSyncVersion, Instance: "i1", ServerTime: at, Revision: 1, Snapshot: true, Leases: []relay.LeaseEntry{a, b}},
		// The legacy broker revoked b and added c: its whole set, unmarked.
		{ServerTime: at, Revision: 2, Leases: []relay.LeaseEntry{a, c}},
	}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		next := script[0]
		script = script[1:]
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(next)
	}))
	t.Cleanup(server.Close)

	users := newRecordingUsers()
	session := &leaseSession{}
	session.set("relay_1", "lease_relay_1")
	syncer := newLeaseSync(&relayruntime.BrokerClient{BaseURL: server.URL}, session, users, time.Hour, func(string, ...any) {})
	syncer.setActive(true)
	mismatches := 0
	syncer.onMismatch = func() { mismatches++ }
	ctx := context.Background()
	if !syncer.step(ctx) || len(users.leaseEmails()) != 2 {
		t.Fatalf("snapshot: installed %v", users.leaseEmails())
	}
	if syncer.step(ctx) {
		t.Fatal("an unmarked answer counted as applied")
	}
	if users.has(c.Credential) {
		t.Fatal("an unmarked answer's lease was installed")
	}
	if mismatches != 1 || syncer.isActive() {
		t.Fatalf("after the mismatch: %d renegotiation requests, active %v", mismatches, syncer.isActive())
	}
	// Draining removes every installed lease, the revoked one included.
	if !syncer.removeAll(ctx) || len(users.leaseEmails()) != 0 {
		t.Fatalf("drain left %v installed", users.leaseEmails())
	}
}

// A broker rolled back to the retired protocol, then upgraded again. On the
// rollback the relay's next poll gets an unmarked whole-set answer: it
// applies none of it, removes every lease — the one the legacy broker revoked
// included — registers again, and with no lease_sync echo stops polling.
// When the upgraded broker makes it register again (the re-upgrade clears
// the token the legacy broker minted), the capability is renegotiated and
// synchronisation resumes with a snapshot.
func TestDirectSessionSurvivesBrokerRollbackAndReUpgrade(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	kept := leaseEntry("pppp", "11111111-2222-4333-8444-5555555555c1", time.Hour)
	revoked := leaseEntry("qqqq", "11111111-2222-4333-8444-5555555555c2", time.Hour)
	revision := broker.setLeases(kept, revoked)
	eventually(t, 3*time.Second, "installed", func() bool { return broker.acknowledged(revision) })

	// Rollback; the legacy broker then revokes one lease.
	broker.mu.Lock()
	broker.legacyLeases = true
	broker.mu.Unlock()
	legacyRevision := broker.setLeases(kept)
	eventually(t, 5*time.Second, "renegotiated with the legacy broker", func() bool { return eng.Status().RelayID == "relay_2" })
	eventually(t, 3*time.Second, "every lease removed", func() bool { return len(users.leaseEmails()) == 0 })
	if users.has(revoked.Credential) {
		t.Fatal("the revoked credential stayed installed")
	}
	_, _, registered := broker.stats()
	if registered.LeaseSync != relay.LeaseSyncVersion {
		t.Fatal("the renegotiating registration did not offer lease_sync")
	}
	polls, _ := broker.leaseStats()
	time.Sleep(300 * time.Millisecond)
	if after, _ := broker.leaseStats(); after != polls {
		t.Fatalf("kept polling the legacy broker (%d → %d)", polls, after)
	}
	if eng.Status().Phase != PhaseOnline {
		t.Fatal("the relay went offline instead of serving the shared credential")
	}

	// Re-upgrade: the broker speaks lease_sync again and the relay's token
	// was cleared, so its next heartbeat fails and it registers again.
	broker.mu.Lock()
	broker.legacyLeases = false
	broker.notFoundOnce = true
	broker.mu.Unlock()
	eventually(t, 5*time.Second, "renegotiated with the upgraded broker", func() bool {
		_, bearers := broker.leaseStats()
		return eng.Status().RelayID == "relay_3" && broker.applied() == legacyRevision && len(bearers) > 0 && bearers[len(bearers)-1] == "lease_relay_3"
	})
	eventually(t, 3*time.Second, "the broker's set re-installed", func() bool {
		return users.has(kept.Credential) && !users.has(revoked.Credential)
	})
	snapshotOnNew := false
	answers := broker.answers()
	_, bearers := broker.leaseStats()
	for i, answer := range answers {
		snapshotOnNew = snapshotOnNew || (answer == "snapshot" && bearers[i] == "lease_relay_3")
	}
	if !snapshotOnNew {
		t.Fatalf("no snapshot on the renegotiated session: answers %v", answers)
	}
}

// Two broker versions behind one address: registration confirms lease_sync,
// polls answer the retired way. Every round renegotiates (each minting a new
// token and removing the installed leases), so rounds are spaced: the first
// at once, the rest at most one per heartbeat interval — never as fast as
// round trips allow.
func TestDirectSessionSpacesLeaseRenegotiations(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	eventually(t, 3*time.Second, "the empty set acknowledged", func() bool { return broker.acknowledged(0) })

	broker.mu.Lock()
	broker.legacyPolls = true
	broker.mu.Unlock()
	broker.setLeases(leaseEntry("rrrr", "11111111-2222-4333-8444-5555555555d1", time.Hour))
	eventually(t, 3*time.Second, "the first renegotiation", func() bool { registers, _, _ := broker.stats(); return registers >= 2 })
	before, _, _ := broker.stats()
	const window = time.Second
	time.Sleep(window)
	after, _, _ := broker.stats()
	// The engine's heartbeat interval in startRotatingSession is 50 ms.
	if limit := int(window/(50*time.Millisecond)) + 3; after-before > limit {
		t.Fatalf("%d renegotiations in %s, want at most %d (one per heartbeat interval)", after-before, window, limit)
	}
	if after == before {
		t.Fatal("renegotiation stopped while the mismatch persisted")
	}
}

// A broker restart (a new process instance) makes the relay's cursor count
// for nothing: its next poll gets a snapshot, which it applies, and it
// acknowledges with the new instance — all without registering again.
func TestDirectSessionTakesASnapshotAfterABrokerRestart(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := newRecordingUsers()
	eng, _ := startRotatingSession(t, broker, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	revision := broker.setLeases(leaseEntry("ssss", "11111111-2222-4333-8444-5555555555e1", time.Hour))
	eventually(t, 3*time.Second, "installed", func() bool { return broker.acknowledged(revision) })
	answersBefore := len(broker.answers())
	broker.mu.Lock()
	broker.leaseApplied = 0 // the restored state had not recorded it
	broker.mu.Unlock()

	broker.restartLeases()
	eventually(t, 3*time.Second, "a snapshot after the restart, acknowledged", func() bool {
		answers := broker.answers()
		snapshot := false
		for _, answer := range answers[answersBefore:] {
			snapshot = snapshot || answer == "snapshot"
		}
		return snapshot && broker.applied() == revision
	})
	if eng.Status().RelayID != "relay_1" {
		t.Fatalf("a broker restart made the relay register again (%s)", eng.Status().RelayID)
	}
	if !users.has("11111111-2222-4333-8444-5555555555e1") {
		t.Fatal("the lease was lost across the broker restart")
	}
}

// A delta that answers a cursor with another broker instance is not applied
// (only a snapshot can answer for a broker that restarted); the next poll
// takes a snapshot.
func TestLeaseSyncRefusesDeltasFromAnotherInstance(t *testing.T) {
	at := time.Now().UTC()
	a := relay.LeaseEntry{ID: "aaaa", Credential: "11111111-2222-4333-8444-5555555555f1", ExpiresAt: at.Add(time.Hour)}
	b := relay.LeaseEntry{ID: "bbbb", Credential: "11111111-2222-4333-8444-5555555555f2", ExpiresAt: at.Add(time.Hour)}
	v := relay.LeaseSyncVersion
	script := []*relay.LeaseSyncResponse{
		{LeaseSync: v, Instance: "i1", ServerTime: at, Revision: 1, Snapshot: true, Leases: []relay.LeaseEntry{a}},
		{LeaseSync: v, Instance: "i2", ServerTime: at, Revision: 2, Leases: []relay.LeaseEntry{b}},
		{LeaseSync: v, Instance: "i2", ServerTime: at, Revision: 2, Snapshot: true, Leases: []relay.LeaseEntry{a, b}},
	}
	var mu sync.Mutex
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.RawQuery)
		next := script[0]
		script = script[1:]
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(next)
	}))
	t.Cleanup(server.Close)
	users := newRecordingUsers()
	session := &leaseSession{}
	session.set("relay_1", "lease_relay_1")
	syncer := newLeaseSync(&relayruntime.BrokerClient{BaseURL: server.URL}, session, users, time.Hour, func(string, ...any) {})
	ctx := context.Background()
	if !syncer.step(ctx) {
		t.Fatal("snapshot not applied")
	}
	if syncer.step(ctx) || users.has(b.Credential) {
		t.Fatal("a delta from another instance was applied")
	}
	if !syncer.step(ctx) || !users.has(b.Credential) {
		t.Fatal("the snapshot after it was not applied")
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"", "after=1&instance=i1", ""}; !reflect.DeepEqual(queries, want) {
		t.Fatalf("queries = %q, want %q", queries, want)
	}
}
