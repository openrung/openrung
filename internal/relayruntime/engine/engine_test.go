package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"openrung/internal/relay"
	"openrung/internal/relayruntime"
	"openrung/internal/tunnel"
)

var testIdentity = Identity{
	ClientID:          "b831381d-6324-4d53-ad4f-8cda48b30811",
	RealityPrivateKey: "yBaw3qcPC-EBiVzTF-3EbLpDF-eZ0lZ2pkc6y7NkoE4",
	RealityPublicKey:  "1S86-yqTP6d76nEWXXWlNAci9c9uFhYaSOFAIUYIljI",
	ShortID:           "0123456789abcdef",
	// Tests that call run*Session directly bypass prepareIdentity, which is
	// what fills this in for real callers.
	IdentitySeed: "QkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkI=",
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// fakeBroker implements the relay endpoints with configurable heartbeat failures.
type fakeBroker struct {
	mu           sync.Mutex
	registers    int
	heartbeats   int
	nextRelayID  int
	lastRegister relay.RegisterRequest
	// notFoundOnce makes the next heartbeat return the broker's pruned-relay
	// 404, then clears.
	notFoundOnce bool
	// servedClientID is the credential the fake directory currently serves:
	// the last registered or heartbeat-announced client_id. Heartbeat
	// responses echo it unless legacyHeartbeat is set, which mimics a broker
	// that predates credential rotation (no client_id in the response).
	servedClientID  string
	legacyHeartbeat bool
	lastHeartbeat   relay.HeartbeatRequest
	// failHeartbeats answers every heartbeat 503 (broker outage);
	// failRegisters answers every registration 503.
	failHeartbeats bool
	failRegisters  bool

	// Lease synchronisation. leaseCapable makes registration echo the
	// lease_sync capability (a broker that speaks this protocol). setLeases
	// replaces the desired set and advances the revision; leaseHistory keeps
	// the set at every revision so a poll with a cursor gets the delta from
	// the set at that revision, as the broker computes it from its stamped
	// rows. leaseWake is closed and replaced on every change so a held poll
	// wakes. A poll's cursor is its acknowledgement: leaseApplied records the
	// broker-side applied revision as the broker would (only rising, reset to
	// 0 by a registration). failLeasePolls answers every poll 503;
	// leaseNotFoundOnce answers the next poll 404 then clears. Every poll's
	// bearer is appended to leaseBearers.
	leaseCapable      bool
	leaseRevision     int64
	leaseSet          []relay.LeaseEntry
	leaseHistory      map[int64][]relay.LeaseEntry
	leaseWake         chan struct{}
	leaseApplied      int64
	leasePolls        int
	leaseBearers      []string
	failLeasePolls    bool
	leaseNotFoundOnce bool
	// leaseAfters records each poll's `after` (-1 when omitted), and
	// leaseAnswers what each poll got: "snapshot", "delta" or "none" (204).
	leaseAfters  []int64
	leaseAnswers []string
	// rejectStaleLeaseTokens answers lease polls that present any token but
	// the latest registration's with 404, as the broker does; leaseHold
	// overrides fakeLeaseHold for polls with a current `after`.
	rejectStaleLeaseTokens bool
	leaseHold              time.Duration
	// legacyLeases makes the fake a broker rolled back to the retired
	// protocol: registration echoes no lease_sync, and a poll — whose token
	// such a broker never checked against a capability — is answered the old
	// way, with the whole set, no marker and no snapshot flag, after a hold
	// that ends in the unchanged set rather than 204.
	legacyLeases bool
	// legacyPolls answers polls the retired way while registration still
	// echoes lease_sync: two broker versions behind one address.
	legacyPolls bool
	// leaseInstance is the fake broker process's instance; restartLeases
	// replaces it, as a broker restart does.
	leaseInstance string
}

// restartLeases gives the fake broker a new process instance and wakes held
// polls, as a broker restart does.
func (f *fakeBroker) restartLeases() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leaseInstance = fmt.Sprintf("restarted-%d", f.leasePolls)
	if f.leaseWake != nil {
		close(f.leaseWake)
		f.leaseWake = nil
	}
}

func (f *fakeBroker) instanceLocked() string {
	if f.leaseInstance == "" {
		f.leaseInstance = "fake-1"
	}
	return f.leaseInstance
}

// currentLeaseToken is the token of the latest registration.
func (f *fakeBroker) currentLeaseToken() string {
	return fmt.Sprintf("lease_relay_%d", f.nextRelayID)
}

// fakeLeaseHold is how long the fake broker holds a poll whose `after` is
// current; short so outage tests move quickly.
const fakeLeaseHold = 200 * time.Millisecond

// setLeases replaces the served set, advances the revision and wakes polls.
func (f *fakeBroker) setLeases(entries ...relay.LeaseEntry) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leaseSet = append([]relay.LeaseEntry(nil), entries...)
	f.leaseRevision++
	if f.leaseHistory == nil {
		f.leaseHistory = map[int64][]relay.LeaseEntry{}
	}
	f.leaseHistory[f.leaseRevision] = f.leaseSet
	if f.leaseWake != nil {
		close(f.leaseWake)
		f.leaseWake = nil
	}
	return f.leaseRevision
}

// driftLeases replaces the served set without a revision change: state the
// relay can only learn from a snapshot.
func (f *fakeBroker) driftLeases(entries ...relay.LeaseEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leaseSet = append([]relay.LeaseEntry(nil), entries...)
	if f.leaseHistory == nil {
		f.leaseHistory = map[int64][]relay.LeaseEntry{}
	}
	f.leaseHistory[f.leaseRevision] = f.leaseSet
}

// leaseAnswerLocked builds the answer to a poll with cursor after: the delta
// from the set at after to the current set, or a snapshot without a cursor
// or with one ahead of the revision.
func (f *fakeBroker) leaseAnswerLocked(after int64) relay.LeaseSyncResponse {
	resp := relay.LeaseSyncResponse{LeaseSync: relay.LeaseSyncVersion, Instance: f.instanceLocked(), ServerTime: time.Now().UTC(), Revision: f.leaseRevision, Leases: []relay.LeaseEntry{}}
	if after < 0 || after > f.leaseRevision {
		resp.Snapshot = true
		resp.Leases = append(resp.Leases, f.leaseSet...)
		return resp
	}
	before := map[string]relay.LeaseEntry{}
	for _, entry := range f.leaseHistory[after] {
		before[entry.ID] = entry
	}
	current := map[string]struct{}{}
	for _, entry := range f.leaseSet {
		current[entry.ID] = struct{}{}
		if old, ok := before[entry.ID]; !ok || old.Credential != entry.Credential || !old.ExpiresAt.Equal(entry.ExpiresAt) {
			resp.Leases = append(resp.Leases, entry)
		}
	}
	for id := range before {
		if _, ok := current[id]; !ok {
			resp.Removed = append(resp.Removed, id)
		}
	}
	sort.Strings(resp.Removed)
	return resp
}

// applied returns the broker-side applied revision.
func (f *fakeBroker) applied() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leaseApplied
}

// cursors returns every cursor polled with, in order (snapshot polls left
// out).
func (f *fakeBroker) cursors() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var cursors []int64
	for _, after := range f.leaseAfters {
		if after >= 0 {
			cursors = append(cursors, after)
		}
	}
	return cursors
}

// lastCursor is the latest cursor polled with: the revision the relay most
// recently told the broker it applied.
func (f *fakeBroker) lastCursor() (int64, bool) {
	cursors := f.cursors()
	if len(cursors) == 0 {
		return 0, false
	}
	return cursors[len(cursors)-1], true
}

// acknowledged reports whether the relay's latest cursor is revision.
func (f *fakeBroker) acknowledged(revision int64) bool {
	cursor, ok := f.lastCursor()
	return ok && cursor == revision
}

func (f *fakeBroker) leaseStats() (polls int, bearers []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leasePolls, append([]string(nil), f.leaseBearers...)
}

func (f *fakeBroker) pollAfters() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.leaseAfters...)
}

func (f *fakeBroker) answers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.leaseAnswers...)
}

func (f *fakeBroker) leaseHandlers(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/relays/{id}/leases", func(w http.ResponseWriter, r *http.Request) {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		after := int64(-1)
		if raw := r.URL.Query().Get("after"); raw != "" {
			parsed, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || parsed < 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			after = parsed
		}
		f.mu.Lock()
		// A cursor another broker process handed out counts as none.
		if after >= 0 && r.URL.Query().Get("instance") != f.instanceLocked() && !f.legacyLeases && !f.legacyPolls {
			after = -1
		}
		f.leasePolls++
		f.leaseBearers = append(f.leaseBearers, bearer)
		f.leaseAfters = append(f.leaseAfters, after)
		notFound := f.leaseNotFoundOnce || (f.rejectStaleLeaseTokens && bearer != f.currentLeaseToken())
		f.leaseNotFoundOnce = false
		failing := f.failLeasePolls
		if !notFound && !failing && after > f.leaseApplied && after <= f.leaseRevision {
			f.leaseApplied = after
		}
		if f.leaseWake == nil {
			f.leaseWake = make(chan struct{})
		}
		wake := f.leaseWake
		revision := f.leaseRevision
		hold := fakeLeaseHold
		if f.leaseHold > 0 {
			hold = f.leaseHold
		}
		f.mu.Unlock()
		if failing {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"broker unavailable"}`))
			return
		}
		if notFound {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"relay not found"}`))
			return
		}
		if after >= 0 && revision == after {
			select {
			case <-wake:
			case <-time.After(hold):
			case <-r.Context().Done():
				return
			}
		}
		f.mu.Lock()
		if f.legacyLeases || f.legacyPolls {
			resp := relay.LeaseSyncResponse{ServerTime: time.Now().UTC(), Revision: f.leaseRevision, Leases: append([]relay.LeaseEntry{}, f.leaseSet...)}
			f.leaseAnswers = append(f.leaseAnswers, "legacy")
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		if after >= 0 && f.leaseRevision == after {
			f.leaseAnswers = append(f.leaseAnswers, "none")
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		resp := f.leaseAnswerLocked(after)
		if resp.Snapshot {
			f.leaseAnswers = append(f.leaseAnswers, "snapshot")
		} else {
			f.leaseAnswers = append(f.leaseAnswers, "delta")
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(resp)
	})
}

func (f *fakeBroker) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/relays/register", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.failRegisters {
			f.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"broker unavailable"}`))
			return
		}
		f.registers++
		f.nextRelayID++
		id := fmt.Sprintf("relay_%d", f.nextRelayID)
		var req relay.RegisterRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.lastRegister = req
		f.servedClientID = req.ClientID
		leaseCapable := req.LeaseSync == relay.LeaseSyncVersion && f.leaseCapable && !f.legacyLeases
		// A new lease token is a new session that has applied nothing.
		f.leaseApplied = 0
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(relay.RegisterResponse{Descriptor: relay.Descriptor{
			ID: id, Label: req.Label, PublicHost: req.PublicHost, PublicPort: req.PublicPort, ClientID: req.ClientID,
			LeaseToken: "lease_" + id, LeaseCapable: leaseCapable,
		}})
	})
	f.leaseHandlers(mux)
	mux.HandleFunc("/api/v1/relays/", func(w http.ResponseWriter, r *http.Request) {
		var hb relay.HeartbeatRequest
		_ = json.NewDecoder(r.Body).Decode(&hb)
		f.mu.Lock()
		f.heartbeats++
		f.lastHeartbeat = hb
		notFound := f.notFoundOnce
		f.notFoundOnce = false
		failing := f.failHeartbeats
		if !notFound && !failing && hb.ClientID != "" {
			f.servedClientID = hb.ClientID
		}
		resp := relay.HeartbeatResponse{OK: true}
		if !f.legacyHeartbeat {
			resp.ClientID = f.servedClientID
		}
		f.mu.Unlock()
		if failing {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"broker unavailable"}`))
			return
		}
		if notFound {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"relay not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	return mux
}

func (f *fakeBroker) stats() (registers, heartbeats int, last relay.RegisterRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.registers, f.heartbeats, f.lastRegister
}

func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestDirectSessionRegistersAndRecovers(t *testing.T) {
	broker := &fakeBroker{}
	ts := httptest.NewServer(broker.handler())
	defer ts.Close()

	var statuses []Status
	var mu sync.Mutex
	eng := New(Config{
		BrokerURL:   ts.URL,
		Mode:        ModeDirect,
		Label:       "test-relay",
		ListenPort:  freePort(t),
		Identity:    testIdentity,
		DisableXray: true,
		ConfigDir:   t.TempDir(),
	}, Events{
		OnStatus: func(s Status) {
			mu.Lock()
			statuses = append(statuses, s)
			mu.Unlock()
		},
	})
	// Direct mode auto-detects a public IPv6 which CI hosts may lack; pin the
	// session's public host through the auto-mode "observed" path instead by
	// injecting a fast heartbeat and running the exported surface only.
	eng.cfg.HeartbeatInterval = 50 * time.Millisecond
	brokerClient := &relayruntime.BrokerClient{BaseURL: ts.URL}
	// Bypass IPv6 detection: pretend probing already resolved us.
	go func() {
		_ = eng.runDirectSession(context.Background(), brokerClient, eng.cfg, "test-relay", testIdentity, "127.0.0.1", directOnlyListenHost)
	}()

	eventually(t, 5*time.Second, "online status", func() bool {
		return eng.Status().Phase == PhaseOnline && eng.Status().RelayID == "relay_1"
	})
	if got := eng.Status().Transport; got != relay.TransportDirect {
		t.Fatalf("transport = %q, want direct", got)
	}

	// Heartbeats flow.
	eventually(t, 5*time.Second, "heartbeats", func() bool {
		_, hb, _ := broker.stats()
		return hb >= 2
	})

	// A pruned lease (404) triggers transparent re-registration with a new ID.
	broker.mu.Lock()
	broker.notFoundOnce = true
	broker.mu.Unlock()
	eventually(t, 5*time.Second, "re-registration", func() bool {
		return eng.Status().RelayID == "relay_2"
	})

	regs, _, last := broker.stats()
	if regs != 2 {
		t.Fatalf("registers = %d, want 2", regs)
	}
	if last.PublicHost != "127.0.0.1" {
		t.Fatalf("registered public host = %q, want 127.0.0.1", last.PublicHost)
	}
	if last.Label != "test-relay" {
		t.Fatalf("registered label = %q", last.Label)
	}
	mu.Lock()
	sawRegistering := false
	for _, s := range statuses {
		if s.Phase == PhaseRegistering {
			sawRegistering = true
		}
	}
	mu.Unlock()
	if !sawRegistering {
		t.Fatal("never observed registering phase")
	}
}

// An explicitly configured public host is registered verbatim, with no
// dependency on (or rotation recheck of) the host's auto-detected IPv6.
func TestDirectSessionUsesConfiguredPublicHost(t *testing.T) {
	stubIPv6(t, "", fmt.Errorf("no global IPv6 on this host"))

	broker := &fakeBroker{}
	ts := httptest.NewServer(broker.handler())
	defer ts.Close()

	eng := New(Config{
		BrokerURL:   ts.URL,
		Mode:        ModeDirect,
		PublicHost:  "203.0.113.7",
		Label:       "pinned-host-relay",
		ListenPort:  freePort(t),
		Identity:    testIdentity,
		DisableXray: true,
		ConfigDir:   t.TempDir(),
	}, Events{})
	if err := eng.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	eventually(t, 5*time.Second, "pinned-host relay online", func() bool {
		s := eng.Status()
		return s.Phase == PhaseOnline && s.PublicHost == "203.0.113.7"
	})
	_, _, last := broker.stats()
	if last.PublicHost != "203.0.113.7" {
		t.Fatalf("registered public host = %q, want the configured 203.0.113.7", last.PublicHost)
	}
}

func TestEngineLifecycleStartStop(t *testing.T) {
	broker := &fakeBroker{}
	ts := httptest.NewServer(broker.handler())
	defer ts.Close()

	eng := New(Config{
		BrokerURL:   ts.URL,
		Mode:        ModeTunnel, // rejected: no hub → validation error path
		Identity:    testIdentity,
		DisableXray: true,
	}, Events{})
	if err := eng.Start(); err == nil {
		t.Fatal("expected validation error for tunnel mode without hub")
	}

	if eng.Running() {
		t.Fatal("engine should not be running after failed Start")
	}
	eng.Stop() // no-op on idle engine
}

func TestUpdateConfigRejectedWhileRunning(t *testing.T) {
	hub, addr := startTestHub(t)
	_ = hub

	eng := New(Config{
		Mode:         ModeTunnel,
		HubAddr:      addr,
		HubPlaintext: true,
		Label:        "tunnel-relay",
		Identity:     testIdentity,
		DisableXray:  true,
		ConfigDir:    t.TempDir(),
	}, Events{})
	if err := eng.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer eng.Stop()

	eventually(t, 5*time.Second, "tunnel online", func() bool {
		s := eng.Status()
		return s.Phase == PhaseOnline && s.Transport == relay.TransportTunnel && s.RelayID != ""
	})

	if err := eng.UpdateConfig(Config{}); err == nil {
		t.Fatal("expected UpdateConfig to fail while running")
	}

	s := eng.Status()
	if s.PublicHost != "127.0.0.1" || s.PublicPort == 0 {
		t.Fatalf("unexpected published endpoint %s:%d", s.PublicHost, s.PublicPort)
	}

	eng.Stop()
	if eng.Status().Phase != PhaseIdle {
		t.Fatalf("phase after stop = %q, want idle", eng.Status().Phase)
	}
	if eng.Running() {
		t.Fatal("engine still running after Stop")
	}

	if err := eng.UpdateConfig(Config{Mode: ModeDirect, BrokerURL: "http://localhost:1"}); err != nil {
		t.Fatalf("UpdateConfig after stop: %v", err)
	}
}

// hubRegistrar satisfies tunnel.Registrar with canned relay IDs.
type hubRegistrar struct {
	ids atomic.Uint64
}

func (h *hubRegistrar) Register(_ context.Context, req relay.RegisterRequest) (tunnel.RelayRegistration, error) {
	id := h.ids.Add(1)
	return tunnel.RelayRegistration{
		RelayID:    fmt.Sprintf("relay_hub_%d", id),
		PublicHost: req.PublicHost,
		PublicPort: req.PublicPort,
		ExpiresAt:  time.Now().Add(time.Minute),
	}, nil
}

func (h *hubRegistrar) Heartbeat(context.Context, string, string) error { return nil }

func startTestHub(t *testing.T) (*tunnel.Hub, string) {
	t.Helper()
	controlLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("control listen: %v", err)
	}
	port := freePort(t)
	alloc, err := tunnel.NewPortAllocator(port, port)
	if err != nil {
		t.Fatalf("allocator: %v", err)
	}
	hub := &tunnel.Hub{
		ControlListener:   controlLn,
		PublicHost:        "127.0.0.1",
		PublicBindHost:    "127.0.0.1",
		Allocator:         alloc,
		Registrar:         &hubRegistrar{},
		HeartbeatInterval: 50 * time.Millisecond,
		HandshakeTimeout:  2 * time.Second,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = hub.Serve(ctx) }()
	t.Cleanup(cancel)
	return hub, controlLn.Addr().String()
}

// TestPrepareIdentityBackfillsSeed pins the migration path for identity.json
// files written before IdentitySeed existed: the engine generates a seed,
// reports it through OnIdentity for persistence, and keeps every existing
// field untouched.
func TestPrepareIdentityBackfillsSeed(t *testing.T) {
	legacy := testIdentity
	legacy.IdentitySeed = ""
	var persisted []Identity
	eng := New(Config{
		BrokerURL: "http://127.0.0.1:1",
		Mode:      ModeDirect,
		Identity:  legacy,
	}, Events{OnIdentity: func(id Identity) { persisted = append(persisted, id) }})

	got, err := eng.prepareIdentity(eng.cfg)
	if err != nil {
		t.Fatalf("prepareIdentity: %v", err)
	}
	if got.IdentitySeed == "" {
		t.Fatal("expected a generated identity seed")
	}
	if _, err := got.identityKey(); err != nil {
		t.Fatalf("generated seed does not parse: %v", err)
	}
	if got.ClientID != legacy.ClientID || got.RealityPublicKey != legacy.RealityPublicKey || got.ShortID != legacy.ShortID {
		t.Fatalf("existing identity fields changed: %+v", got)
	}
	if len(persisted) != 1 || persisted[0].IdentitySeed != got.IdentitySeed {
		t.Fatalf("expected the backfilled identity to be reported for persistence, got %+v", persisted)
	}

	// A fully populated identity is reported nowhere and stays byte-identical.
	persisted = nil
	again, err := eng.prepareIdentity(eng.cfg)
	if err != nil {
		t.Fatalf("prepareIdentity (second): %v", err)
	}
	if again != got || len(persisted) != 0 {
		t.Fatalf("stable identity must be a no-op: %+v (persisted %d)", again, len(persisted))
	}

	// A corrupt persisted seed regenerates (a GUI volunteer cannot hand-reset
	// identity.json) and reports the fresh identity for persistence, rather
	// than bricking the app. prepareIdentity reads the stored identity, so
	// corrupt the engine's copy, as loading a mangled identity.json would.
	persisted = nil
	eng.mu.Lock()
	eng.cfg.Identity.IdentitySeed = "!!!not-base64!!!"
	eng.mu.Unlock()
	healed, err := eng.prepareIdentity(eng.currentConfig())
	if err != nil {
		t.Fatalf("corrupt seed must regenerate, not fail: %v", err)
	}
	if healed.IdentitySeed == "" || healed.IdentitySeed == "!!!not-base64!!!" {
		t.Fatalf("corrupt seed was not replaced: %q", healed.IdentitySeed)
	}
	if _, err := healed.identityKey(); err != nil {
		t.Fatalf("regenerated seed does not parse: %v", err)
	}
	if len(persisted) != 1 || persisted[0].IdentitySeed != healed.IdentitySeed {
		t.Fatalf("healed identity must be reported for persistence, got %+v", persisted)
	}
}
