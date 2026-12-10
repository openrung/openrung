// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openrung/openrung/connectcore"
)

// The engine connects when a declared host first needs a relay, not before,
// and the host sees each step as a state.
func TestEngineConnectsOnFirstNeedAndReportsEachState(t *testing.T) {
	h := newHarness(t)
	h.engine.relayed[declaredHost] = newBackend(t, answering("relayed"))
	h.engine.hold = make(chan struct{})
	if got := h.sdk.State(); got != StateIdle {
		t.Fatalf("state %q before Start, want idle", got)
	}
	h.start(ModeAuto, declaredHost)
	never(t, "a connect before any host needed a relay", func() bool {
		connects, _, _ := h.engine.count()
		return connects != 0
	})
	if got := h.sdk.State(); got != StateDirect {
		t.Fatalf("state %q after Start, want direct", got)
	}

	// The direct dial is refused, so this connection waits for the relay.
	answered := make(chan int, 1)
	go func() {
		_, status := h.connect(declaredHost)
		answered <- status
	}()
	eventually(t, "the engine to start connecting", func() bool { return h.sdk.State() == StateConnecting })
	select {
	case status := <-answered:
		t.Fatalf("the proxy answered %d before the relay was connected", status)
	case <-time.After(50 * time.Millisecond):
	}
	close(h.engine.hold)
	if status := <-answered; status != http.StatusOK {
		t.Fatalf("status %d once the relay was connected", status)
	}
	if got := h.sdk.State(); got != StateRelayed {
		t.Fatalf("state %q, want relayed", got)
	}
	if connects, _, _ := h.engine.count(); connects != 1 {
		t.Fatalf("%d connects, want 1", connects)
	}

	h.sdk.Stop()
	want := []State{StateDirect, StateConnecting, StateRelayed, StateIdle}
	eventually(t, "the state stream to be delivered", func() bool { return len(h.seenStates()) >= len(want) })
	if got := h.seenStates(); !slices.Equal(got, want) {
		t.Fatalf("states %v, want %v", got, want)
	}
}

// The relay connection is dropped after a period with no relayed connection
// open, and not while one is.
func TestEngineDisconnectsWhenIdle(t *testing.T) {
	h := newHarness(t)
	h.sdk.tunnelTiming.idleAfter = 150 * time.Millisecond
	h.engine.relayed[declaredHost] = newBackend(t, silent)
	h.start(ModeAlways, declaredHost)
	eventually(t, "the relay connection", func() bool { return h.sdk.State() == StateRelayed })

	conn := h.mustConnect(declaredHost) // nothing is sent, so no deadline runs
	time.Sleep(3 * h.sdk.tunnelTiming.idleAfter)
	if _, disconnects, _ := h.engine.count(); disconnects != 0 {
		t.Fatal("the engine disconnected while a relayed connection was open")
	}

	_ = conn.Close()
	eventually(t, "the idle disconnect", func() bool {
		_, disconnects, _ := h.engine.count()
		return disconnects == 1
	})
	eventually(t, "the state to return to direct", func() bool { return h.sdk.State() == StateDirect })

	// The next connection brings the relay back.
	h.mustConnect(declaredHost)
	if connects, _, _ := h.engine.count(); connects != 2 {
		t.Fatalf("%d connects, want 2", connects)
	}
}

// After a failed connect the engine is not asked again for a while, however
// many connections want a relay; a network change lifts that.
func TestFailedConnectIsNotRetriedOnEveryConnection(t *testing.T) {
	h := newHarness(t)
	h.engine.outcome = connectcore.StatusFailed
	h.start(ModeAuto, declaredHost)
	h.sdk.UpdateNetworkState(NetworkState{Up: true, Fingerprint: "wifi"})

	for attempt := 0; attempt < 4; attempt++ {
		if _, status := h.connect(declaredHost); status == http.StatusOK {
			t.Fatal("a declared host was carried with no relay and no direct path")
		}
	}
	if connects, _, _ := h.engine.count(); connects != 1 {
		t.Fatalf("%d connects for 4 connections, want 1", connects)
	}
	if got := h.sdk.State(); got != StateFailed {
		t.Fatalf("state %q, want failed", got)
	}

	h.engine.mu.Lock()
	h.engine.outcome = connectcore.StatusConnected
	h.engine.mu.Unlock()
	h.engine.relayed[declaredHost] = newBackend(t, answering("relayed"))
	h.sdk.UpdateNetworkState(NetworkState{Up: true, Fingerprint: "cellular"})
	if got := h.sdk.State(); got != StateDirect {
		t.Fatalf("state %q after the network change, want direct", got)
	}
	conn := h.mustConnect(declaredHost)
	send(t, conn, []byte("hello"))
	expect(t, conn, "relayed")
	if connects, _, _ := h.engine.count(); connects != 2 {
		t.Fatalf("%d connects, want 2", connects)
	}
}

// A connection that needs a relay does not wait for one for ever.
func TestWaitForTheRelayIsBounded(t *testing.T) {
	h := newHarness(t)
	h.sdk.tunnelTiming.waitLimit = 150 * time.Millisecond
	h.engine.hold = make(chan struct{}) // never finishes connecting
	defer close(h.engine.hold)
	h.start(ModeAuto, declaredHost)

	started := time.Now()
	if _, status := h.connect(declaredHost); status == http.StatusOK {
		t.Fatal("the proxy accepted a connection it could not carry")
	}
	if waited := time.Since(started); waited > 2*time.Second {
		t.Fatalf("waited %s for a relay", waited)
	}
}

// Stop ends the engine, and a connection that was waiting for it.
func TestStopEndsTheEngine(t *testing.T) {
	h := newHarness(t)
	h.engine.hold = make(chan struct{})
	defer close(h.engine.hold)
	h.start(ModeAlways, declaredHost)
	eventually(t, "the engine to start connecting", func() bool { return h.sdk.State() == StateConnecting })

	answered := make(chan int, 1)
	go func() {
		_, status := h.connect(declaredHost)
		answered <- status
	}()
	time.Sleep(50 * time.Millisecond)
	h.sdk.Stop()
	select {
	case status := <-answered:
		if status == http.StatusOK {
			t.Fatal("a waiting connection was accepted after Stop")
		}
	case <-time.After(testWait):
		t.Fatal("Stop left a connection waiting for the relay")
	}
	h.engine.mu.Lock()
	stops := h.engine.stops
	h.engine.mu.Unlock()
	if stops != 1 {
		t.Fatalf("engine stopped %d times, want 1", stops)
	}
}

// Telemetry that one session could not upload waits on disk for the next,
// which needs the file lock the last engine held. The engine releases it in
// Stop (connectcore tests that), so the SDK must have stopped one engine
// before it builds the next: on Stop followed by Start, as a wrapper changes
// mode, and on Start over a started SDK.
func TestEachEngineIsStoppedBeforeTheNextIsBuilt(t *testing.T) {
	var mu sync.Mutex
	var engines []*fakeEngine
	var runningAtBuild []int
	h := newHarnessWith(t, func(s *SDK) {
		s.newEngine = func(_ Config, sink connectcore.EventSink) relayEngine {
			mu.Lock()
			defer mu.Unlock()
			running := 0
			for _, engine := range engines {
				engine.mu.Lock()
				if engine.stops == 0 {
					running++
				}
				engine.mu.Unlock()
			}
			runningAtBuild = append(runningAtBuild, running)
			engine := &fakeEngine{sink: sink, outcome: connectcore.StatusConnected}
			engines = append(engines, engine)
			return engine
		}
	})
	h.start(ModeAlways, "api.example")
	h.sdk.Stop()
	h.start(ModeAuto, "api.example")
	h.start(ModeAlways, "api.example")
	h.sdk.Stop()

	mu.Lock()
	defer mu.Unlock()
	if len(engines) != 3 {
		t.Fatalf("%d engines were built, want one for each Start", len(engines))
	}
	for i, running := range runningAtBuild {
		if running != 0 {
			t.Errorf("engine %d was built while %d earlier engine(s) had not been stopped", i+1, running)
		}
	}
	for i, engine := range engines {
		engine.mu.Lock()
		if engine.stops != 1 {
			t.Errorf("engine %d was stopped %d times, want 1", i+1, engine.stops)
		}
		engine.mu.Unlock()
	}
}

// The real engine is wired the way every SDK host needs it: Xray-core in the
// process, proxy mode, no punch, and a platform value that is never one of
// the OpenRung apps'.
func TestEngineWiring(t *testing.T) {
	key := &fakeKey{}
	stateDir := t.TempDir()
	wired := newConnectEngine(Config{Key: key, StateDir: stateDir}, &tunnel{})
	engine, ok := wired.(*connectcore.Engine)
	if !ok {
		t.Fatalf("engine is a %T", wired)
	}
	if _, ok := engine.TunnelRuntime.(connectcore.SpecRuntime); !ok {
		t.Error("the tunnel runtime does not take a TunnelSpec")
	}
	if engine.PunchEnabled {
		t.Error("NAT punching is enabled")
	}
	if engine.Key != connectcore.InstallationKey(key) {
		t.Error("the installation key was not passed on")
	}
	if _, ok := engine.Persistence.(connectcore.UserIDPersistence); !ok {
		t.Error("the state directory does not keep the user ID")
	}
	if got, want := engine.TelemetryOutboxDirectory, filepath.Join(stateDir, "telemetry"); got != want {
		t.Errorf("telemetry outbox directory %q, want %q", got, want)
	}
	// The engine creates what it keeps, when it first has something to keep
	// (connectcore tests that, and that it creates nothing with telemetry
	// off). Wiring and starting an engine leaves the directory as it was.
	engine.Start()
	engine.Stop()
	if entries, err := os.ReadDir(stateDir); err != nil || len(entries) != 0 {
		t.Errorf("an engine that never connected left %d entries in the state directory (%v)", len(entries), err)
	}
	if engine.Mode() != connectcore.ModeProxy {
		t.Errorf("engine mode %v, want proxy", engine.Mode())
	}
	switch runtime.GOOS {
	case "android":
		if engine.Platform != connectcore.PlatformSDKAndroid {
			t.Errorf("platform %q", engine.Platform)
		}
	case "ios":
		if engine.Platform != connectcore.PlatformSDKIOS {
			t.Errorf("platform %q", engine.Platform)
		}
	default:
		if !strings.HasPrefix(string(engine.Platform), "sdk-") {
			t.Errorf("platform %q does not mark an SDK host", engine.Platform)
		}
	}
	// The two values the engine knows have the shape platform() produces.
	if connectcore.PlatformSDKAndroid != "sdk-android" || connectcore.PlatformSDKIOS != "sdk-ios" {
		t.Error("the engine's SDK platform values no longer match sdk-<GOOS>")
	}
}

// The client ID lives in the state directory, so an application whose process
// has no user configuration directory is still one client from one start to
// the next, and the host's telemetry switch reaches the engine.
func TestTelemetryWiring(t *testing.T) {
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData", "home"} {
		t.Setenv(name, "")
	}
	if dir, err := os.UserConfigDir(); err == nil {
		t.Skipf("the user configuration directory resolves without the environment: %s", dir)
	}
	wire := func(cfg Config) *connectcore.Engine {
		return newConnectEngine(cfg, &tunnel{}).(*connectcore.Engine)
	}

	dir := t.TempDir()
	first := wire(Config{StateDir: dir})
	if first.ClientIDDirectory != dir {
		t.Fatalf("client ID directory %q, want the state directory", first.ClientIDDirectory)
	}
	if first.TelemetryDisabled {
		t.Error("telemetry is off by default")
	}
	id, err := first.InstallID()
	if err != nil {
		t.Fatal(err)
	}
	again, err := wire(Config{StateDir: dir}).InstallID()
	if err != nil {
		t.Fatal(err)
	}
	if id == "" || again != id {
		t.Fatalf("two engines on one state directory are clients %q and %q", id, again)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "client-id")); err != nil || string(data) != id+"\n" {
		t.Fatalf("client-id in the state directory = %q, %v", data, err)
	}
	if other, err := wire(Config{StateDir: t.TempDir()}).InstallID(); err != nil || other == id {
		t.Fatalf("another state directory is client %q, %v", other, err)
	}

	if !wire(Config{StateDir: dir, DisableTelemetry: true}).TelemetryDisabled {
		t.Error("the telemetry switch did not reach the engine")
	}
	stateless := wire(Config{})
	if got := stateless.ClientIDDirectory; got != "" {
		t.Errorf("client ID directory %q without a state directory", got)
	}
	if got := stateless.TelemetryOutboxDirectory; got != "" {
		t.Errorf("telemetry outbox directory %q without a state directory", got)
	}
}

type fakeKey struct{}

func (*fakeKey) PublicKey() ([]byte, error)  { return nil, nil }
func (*fakeKey) Sign([]byte) ([]byte, error) { return nil, nil }

// Stop must not return while a connect is still on its way into the engine:
// that connect would begin a session on an engine nobody will stop again.
func TestStopWaitsForAConnectInFlight(t *testing.T) {
	h := newHarness(t)
	h.engine.entered = make(chan struct{}, 1)
	h.engine.gate = make(chan struct{})
	h.start(ModeAlways, declaredHost)
	select {
	case <-h.engine.entered:
	case <-time.After(testWait):
		t.Fatal("the engine was never asked to connect")
	}

	stopped := make(chan struct{})
	go func() {
		h.sdk.Stop()
		close(stopped)
	}()
	// Give Stop every chance to reach the engine first.
	time.Sleep(100 * time.Millisecond)
	close(h.engine.gate)
	select {
	case <-stopped:
	case <-time.After(testWait):
		t.Fatal("Stop did not return")
	}
	eventually(t, "the connect to finish", func() bool {
		connects, _, _ := h.engine.count()
		return connects == 1
	})

	h.engine.mu.Lock()
	defer h.engine.mu.Unlock()
	if h.engine.connectedAfterStop {
		t.Fatal("a connect began a session after the engine had been stopped")
	}
	if h.engine.stops != 1 {
		t.Fatalf("engine stopped %d times, want 1", h.engine.stops)
	}
}

// A connection that is waiting for a relay stops waiting when the
// application closes it: the relay is never dialed for it afterwards.
func TestClosingAConnectionEndsItsWaitForTheRelay(t *testing.T) {
	h := newHarness(t)
	h.engine.hold = make(chan struct{})
	// The direct path opens and is reset before anything is sent, so the
	// connection is accepted and then waits to continue through the relay.
	h.direct[declaredHost] = newBackend(t, func(conn net.Conn, _ func([]byte)) {
		_ = conn.(*net.TCPConn).SetLinger(0)
	})
	h.start(ModeAuto, declaredHost)

	conn := h.mustConnect(declaredHost)
	eventually(t, "the engine to start connecting", func() bool { return h.sdk.State() == StateConnecting })
	_ = conn.Close()
	// Let the proxy see the close before the relay becomes available.
	time.Sleep(100 * time.Millisecond)
	close(h.engine.hold)
	eventually(t, "the relay connection", func() bool { return h.sdk.State() == StateRelayed })
	never(t, "a relay dial for the closed connection", func() bool {
		_, _, dialed := h.engine.count()
		return len(dialed) != 0
	})
}

// The idle disconnect and a new relayed connection can arrive together. The
// connection must not be handed out on a relay connection that the idle
// timer has already decided to drop: it waits, and gets the next one.
func TestIdleDisconnectDoesNotTakeANewConnectionWithIt(t *testing.T) {
	h := newHarnessWith(t, func(s *SDK) { s.tunnelTiming.idleAfter = 100 * time.Millisecond })
	h.engine.relayed[declaredHost] = newBackend(t, answering("relayed"))
	h.engine.disconnectEntered = make(chan struct{}, 1)
	h.engine.disconnectGate = make(chan struct{})
	h.start(ModeAlways, declaredHost)
	eventually(t, "the relay connection", func() bool { return h.sdk.State() == StateRelayed })

	// The idle timer has decided, and its disconnect has not taken effect.
	select {
	case <-h.engine.disconnectEntered:
	case <-time.After(testWait):
		t.Fatal("the idle timer never disconnected")
	}
	answered := make(chan net.Conn, 1)
	go func() { answered <- h.mustConnect(declaredHost) }()
	select {
	case <-answered:
		t.Fatal("a connection was handed out on a relay connection that was being dropped")
	case <-time.After(150 * time.Millisecond):
	}

	close(h.engine.disconnectGate)
	var conn net.Conn
	select {
	case conn = <-answered:
	case <-time.After(testWait):
		t.Fatal("the connection was never carried")
	}
	send(t, conn, []byte("hello"))
	expect(t, conn, "relayed")
	if connects, disconnects, dialed := h.engine.count(); connects != 2 || disconnects != 1 || len(dialed) != 1 {
		t.Fatalf("connects %d, disconnects %d, relay dials %d; want 2, 1, 1", connects, disconnects, len(dialed))
	}
}
