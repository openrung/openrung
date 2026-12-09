// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"
	"github.com/openrung/openrung/connectcore/discovery"
	"github.com/openrung/openrung/connectcore/proxyconfig"
)

// memoryInternet is the far side of the fake tunnel: an HTTP server reached
// only over in-memory pipes, so a session that uses it opens no socket at
// all. Every request is recorded with the relay whose run carried it.
type memoryInternet struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once

	mu       sync.Mutex
	requests []memoryRequest
}

type memoryRequest struct {
	via  string // the relay whose run dialed the connection
	host string // the Host the request named
	path string
}

type memoryConn struct {
	net.Conn
	via string
}

type memoryVia struct{}

type memoryAddr struct{}

func (memoryAddr) Network() string { return "memory" }
func (memoryAddr) String() string  { return "memory" }

func newMemoryInternet(t *testing.T) *memoryInternet {
	t.Helper()
	internet := &memoryInternet{conns: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			if tagged, ok := conn.(*memoryConn); ok {
				return context.WithValue(ctx, memoryVia{}, tagged.via)
			}
			return ctx
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			via, _ := r.Context().Value(memoryVia{}).(string)
			internet.mu.Lock()
			internet.requests = append(internet.requests, memoryRequest{via: via, host: r.Host, path: r.URL.Path})
			internet.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}),
	}
	go func() { _ = server.Serve(internet) }()
	t.Cleanup(func() { _ = server.Close() })
	return internet
}

func (m *memoryInternet) Accept() (net.Conn, error) {
	select {
	case conn := <-m.conns:
		return conn, nil
	case <-m.closed:
		return nil, net.ErrClosed
	}
}

func (m *memoryInternet) Close() error {
	m.once.Do(func() { close(m.closed) })
	return nil
}

func (m *memoryInternet) Addr() net.Addr { return memoryAddr{} }

func (m *memoryInternet) dial(via string) (net.Conn, error) {
	near, far := net.Pipe()
	select {
	case m.conns <- &memoryConn{Conn: far, via: via}:
		return near, nil
	case <-m.closed:
		_ = near.Close()
		_ = far.Close()
		return nil, net.ErrClosed
	}
}

func (m *memoryInternet) seen() []memoryRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]memoryRequest(nil), m.requests...)
}

// requestsFor returns the requests that named host, in arrival order.
func (m *memoryInternet) requestsFor(host string) []memoryRequest {
	var out []memoryRequest
	for _, request := range m.seen() {
		if request.host == host {
			out = append(out, request)
		}
	}
	return out
}

// specTestRuntime is a fake SpecRuntime whose runs implement TunnelDialer.
// Like a real core, a run hands back a connection whether or not its relay
// answers: an outbound address marked silent yields connections that carry
// nothing, and only a request through the dialer can tell the difference.
type specTestRuntime struct {
	internet *memoryInternet

	mu       sync.Mutex
	runs     []*specTestRun
	launches int
	configs  int // sing-box configs handed to Run; must stay 0
	silent   map[string]bool
	// launch, when set, runs inside RunSpec before a run exists: it can hold
	// the launch or fail it.
	launch func(ctx context.Context, spec TunnelSpec) error
	// withoutDialer makes RunSpec return runs that break the seam's contract.
	withoutDialer bool
	// stopGate, when set, holds every Stop until it is closed, the way a core
	// can take its whole grace to stop; stopping receives one token per Stop
	// that is being held.
	stopGate chan struct{}
	stopping chan struct{}
}

func newSpecTestRuntime(t *testing.T) *specTestRuntime {
	t.Helper()
	return &specTestRuntime{internet: newMemoryInternet(t), silent: map[string]bool{}}
}

func (rt *specTestRuntime) Run(context.Context, []byte) (TunnelRun, error) {
	rt.mu.Lock()
	rt.configs++
	rt.mu.Unlock()
	return nil, errors.New("a SpecRuntime was handed a sing-box config")
}

func (rt *specTestRuntime) RunSpec(ctx context.Context, spec TunnelSpec) (TunnelRun, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rt.mu.Lock()
	rt.launches++
	launch := rt.launch
	rt.mu.Unlock()
	if launch != nil {
		if err := launch(ctx, spec); err != nil {
			return nil, err
		}
	}
	run := &specTestRun{rt: rt, spec: spec, done: make(chan error, 1)}
	rt.mu.Lock()
	rt.runs = append(rt.runs, run)
	withoutDialer := rt.withoutDialer
	rt.mu.Unlock()
	if withoutDialer {
		return runWithoutDialer{run: run}, nil
	}
	return run, nil
}

// setSilent marks an outbound address ("host:port") as one whose connections
// carry nothing, or clears the mark.
func (rt *specTestRuntime) setSilent(outbound string, silent bool) {
	rt.mu.Lock()
	rt.silent[outbound] = silent
	rt.mu.Unlock()
}

// holdStops makes every later Stop block until release is called. stopping
// delivers a token when a Stop starts waiting. release is idempotent and is
// also run at cleanup, so a held Stop never outlives the test.
func (rt *specTestRuntime) holdStops(t *testing.T) (stopping <-chan struct{}, release func()) {
	t.Helper()
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	rt.mu.Lock()
	rt.stopGate, rt.stopping = gate, entered
	rt.mu.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return entered, release
}

func (rt *specTestRuntime) isSilent(outbound string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.silent[outbound]
}

func (rt *specTestRuntime) snapshot() []*specTestRun {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]*specTestRun(nil), rt.runs...)
}

func (rt *specTestRuntime) counts() (launches, configs int) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.launches, rt.configs
}

type specTestRun struct {
	rt   *specTestRuntime
	spec TunnelSpec
	done chan error

	mu    sync.Mutex
	ended bool
	stops []time.Duration
	dials []string
	conns []net.Conn
}

func (r *specTestRun) Done() <-chan error { return r.done }

func (r *specTestRun) Stop(grace time.Duration) error {
	r.mu.Lock()
	r.stops = append(r.stops, grace)
	r.mu.Unlock()
	r.rt.mu.Lock()
	gate, stopping := r.rt.stopGate, r.rt.stopping
	r.rt.mu.Unlock()
	if gate != nil {
		select {
		case stopping <- struct{}{}:
		default:
		}
		<-gate
	}
	r.end(nil)
	return nil
}

// crash ends the run with an exit nobody requested.
func (r *specTestRun) crash(err error) { r.end(err) }

// end delivers the exit report once and closes every connection the run
// handed out, as stopping a core does.
func (r *specTestRun) end(err error) {
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return
	}
	r.ended = true
	conns := r.conns
	r.conns = nil
	r.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	r.done <- err
	close(r.done)
}

func (r *specTestRun) DialContext(_ context.Context, network, address string) (net.Conn, error) {
	host, port := r.spec.OutboundAddress()
	outbound := net.JoinHostPort(host, strconv.Itoa(port))
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return nil, errors.New("tunnel core stopped")
	}
	r.dials = append(r.dials, network+" "+address)
	r.mu.Unlock()

	var conn net.Conn
	if r.rt.isSilent(outbound) {
		// The dial succeeds although the relay never answers.
		near, far := net.Pipe()
		_ = far.Close()
		conn = near
	} else {
		var err error
		if conn, err = r.rt.internet.dial(r.spec.Relay.ID); err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended {
		_ = conn.Close()
		return nil, errors.New("tunnel core stopped")
	}
	r.conns = append(r.conns, conn)
	return conn, nil
}

func (r *specTestRun) stopCalls() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.stops...)
}

func (r *specTestRun) dialed() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.dials...)
}

// runWithoutDialer is a run that does not implement TunnelDialer.
type runWithoutDialer struct{ run *specTestRun }

func (r runWithoutDialer) Done() <-chan error             { return r.run.Done() }
func (r runWithoutDialer) Stop(grace time.Duration) error { return r.run.Stop(grace) }

const specProbeURL = "http://probe.test/generate_204"

// probeThroughDialer sends one real request through the run's dialer with the
// production probe client. The engine tests use it in place of the production
// sweep-and-retry loop, so a path that carries nothing fails its rung at once
// rather than after the probe's overall deadline.
func probeThroughDialer(ctx context.Context, dialer TunnelDialer) error {
	client := dialerProbeClient(dialer)
	defer closeIdle(client)
	return probeOnce(ctx, client, specProbeURL)
}

// specEngine is a ladder engine driven by a specTestRuntime. portChecks counts
// calls to the seams that belong to the loopback proxy path (the readiness
// dial and the port-based probes); none of them may run with a SpecRuntime.
type specEngine struct {
	*Engine
	rt         *specTestRuntime
	telemetry  *telemetrySink
	portChecks *atomic.Int32
}

func newSpecEngine(t *testing.T, relays ...brokerapi.RelayDescriptor) *specEngine {
	t.Helper()
	telemetry := newTelemetrySink(t)
	s, _ := newLadderService(t, func() []brokerapi.RelayDescriptor { return relays })
	rt := newSpecTestRuntime(t)
	s.TunnelRuntime = rt
	portChecks := &atomic.Int32{}
	s.tunnelReady = func(context.Context, int) error {
		portChecks.Add(1)
		return errors.New("readiness dialed a loopback port")
	}
	s.probeTunnel = func(context.Context, int) (int64, error) {
		portChecks.Add(1)
		return 0, errors.New("start-up probe used a loopback port")
	}
	s.healthProbe = func(context.Context, int) error {
		portChecks.Add(1)
		return errors.New("health probe used a loopback port")
	}
	s.probeDialer = func(ctx context.Context, dialer TunnelDialer) (int64, error) {
		return 1, probeThroughDialer(ctx, dialer)
	}
	s.healthDialer = probeThroughDialer
	t.Cleanup(func() {
		s.Stop()
		waitIdle(t, s)
	})
	return &specEngine{Engine: s, rt: rt, telemetry: telemetry, portChecks: portChecks}
}

func (e *specEngine) connect(t *testing.T) {
	t.Helper()
	if err := e.Connect(e.telemetry.srv.URL, "", ""); err != nil {
		t.Fatalf("Connect: %v", err)
	}
}

func (e *specEngine) disconnect(t *testing.T) {
	t.Helper()
	if err := e.Disconnect(); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	waitForStatus(t, e.Engine, StatusDisconnected)
	waitIdle(t, e.Engine)
}

// assertNoSingBoxPath fails if the engine built a sing-box config for the
// runtime or touched a loopback proxy port.
func (e *specEngine) assertNoSingBoxPath(t *testing.T) {
	t.Helper()
	if _, configs := e.rt.counts(); configs != 0 {
		t.Fatalf("the runtime was handed %d sing-box config(s); want none", configs)
	}
	if checks := e.portChecks.Load(); checks != 0 {
		t.Fatalf("%d readiness or probe call(s) used a loopback proxy port; want none", checks)
	}
	if port := e.proxyPortResolved(); port != 0 {
		t.Fatalf("the engine resolved local proxy port %d; want none", port)
	}
}

func (e *specEngine) proxyPortResolved() int {
	e.proxyPortMu.Lock()
	defer e.proxyPortMu.Unlock()
	return e.proxyPort
}

func waitForRelayLabel(t *testing.T, s *Engine, label string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		state := s.State()
		if state.Status == StatusConnected && state.RelayLabel != nil && *state.RelayLabel == label {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting to be connected via %q; state = %+v\nlogs:\n%s", label, s.State(), logLines(s))
}

// occupiedPort is a loopback port another process holds, with a count of the
// connections it was offered.
type occupiedPort struct {
	port    int
	accepts atomic.Int32
}

func occupyLoopbackPort(t *testing.T) *occupiedPort {
	t.Helper()
	listener, err := net.Listen("tcp", net.JoinHostPort(proxyconfig.Host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	occupied := &occupiedPort{port: listener.Addr().(*net.TCPAddr).Port}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			occupied.accepts.Add(1)
			_ = conn.Close()
		}
	}()
	return occupied
}

func sameRelay(got, want brokerapi.RelayDescriptor) bool {
	return got.ID == want.ID && got.PublicHost == want.PublicHost && got.PublicPort == want.PublicPort &&
		got.ClientID == want.ClientID && got.Flow == want.Flow && got.ServerName == want.ServerName &&
		got.RealityPublicKey == want.RealityPublicKey && got.ShortID == want.ShortID
}

// The ladder with a SpecRuntime: the first relay's run starts and hands back
// connections, but they carry nothing, so the probe through the dialer fails
// the rung and the ladder promotes the next relay. No sing-box config is
// built, and the stable loopback proxy port is neither resolved nor checked
// nor dialed, even though the stored one is taken by another process.
func TestSpecRuntimeLadderIsDecidedByTheProbeThroughTheDialer(t *testing.T) {
	relayA := relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")
	relayB := relayAt("b", "SG", "", "Singapore", "127.0.0.11")
	e := newSpecEngine(t, relayA, relayB)
	e.Platform = PlatformSDKAndroid
	e.rt.setSilent("127.0.0.10:443", true)

	occupied := occupyLoopbackPort(t)
	persistence := &fakePersistence{port: occupied.port}
	e.Persistence = persistence
	osProxy := &fakeProxyController{supported: true}
	e.OSProxy = osProxy

	e.connect(t)
	waitForRelayLabel(t, e.Engine, "Singapore")

	runs := e.rt.snapshot()
	if len(runs) != 2 {
		t.Fatalf("runtime started %d runs; want 2 (the failed rung, then the winner)", len(runs))
	}
	for index, want := range []brokerapi.RelayDescriptor{relayA, relayB} {
		spec := runs[index].spec
		if !sameRelay(spec.Relay, want) || spec.BridgeHost != "" || spec.BridgePort != 0 {
			t.Fatalf("run %d spec = %+v; want relay %s with its credential and no bridge", index+1, spec, want.ID)
		}
		host, port := spec.OutboundAddress()
		if host != want.PublicHost || port != want.PublicPort {
			t.Fatalf("run %d outbound = %s:%d; want the relay's own endpoint", index+1, host, port)
		}
		// The probe named its host; the engine resolved nothing itself.
		if dials := runs[index].dialed(); len(dials) == 0 || dials[0] != "tcp probe.test:80" {
			t.Fatalf("run %d dials = %v; want the start-up probe through its dialer", index+1, dials)
		}
	}
	if stops := runs[0].stopCalls(); len(stops) != 1 || stops[0] != LadderKillGrace {
		t.Fatalf("failed rung Stop calls = %v; want exactly one with the ladder grace", stops)
	}
	if probes := e.rt.internet.requestsFor("probe.test"); len(probes) != 1 || probes[0].via != "b" {
		t.Fatalf("probe requests that arrived = %+v; want one, through relay b", probes)
	}

	info, ok := e.ActiveConnectionInfo()
	if !ok || info.Relay.ID != "b" || info.Transport != brokerapi.TransportDirect || info.ProxyPort != 0 {
		t.Fatalf("connection info = %+v (ok=%t); want relay b, direct, no proxy port", info, ok)
	}
	if strings.Contains(logLines(e.Engine), "manual proxy") {
		t.Fatalf("a manual proxy endpoint was advertised with no listener:\n%s", logLines(e.Engine))
	}

	e.disconnect(t)
	e.assertNoSingBoxPath(t)
	if loads, saves := persistence.portCalls(); loads != 0 || saves != 0 {
		t.Fatalf("stable proxy port lookups = %d loads, %d saves; want none", loads, saves)
	}
	if accepts := occupied.accepts.Load(); accepts != 0 {
		t.Fatalf("the loopback proxy port was dialed %d time(s); want none", accepts)
	}
	if osProxy.sets != 0 || len(osProxy.restores) != 0 {
		t.Fatalf("OS proxy changed: %d set(s), %d restore(s); want none", osProxy.sets, len(osProxy.restores))
	}
	if stops := runs[1].stopCalls(); len(stops) != 1 {
		t.Fatalf("winning run Stop calls = %v; want exactly one", stops)
	}

	attempts := e.telemetry.named("relay_attempt_failed")
	if len(attempts) != 1 || attempts[0].RelayID != "a" || attempts[0].Measurements["attempt"] != 1 {
		t.Fatalf("relay_attempt_failed = %+v; want one, for relay a at rung 1", attempts)
	}
	succeeded := e.telemetry.named("connection_succeeded")
	if len(succeeded) != 1 || succeeded[0].RelayID != "b" || succeeded[0].Attributes["transport"] != brokerapi.TransportDirect {
		t.Fatalf("connection_succeeded = %+v", succeeded)
	}
	if got := succeeded[0].Attributes["platform"]; got != "sdk-android" {
		t.Fatalf("platform attribute = %q; want sdk-android", got)
	}
	for _, name := range []string{"tunnel_start_ms", "internet_probe_ms", "relay_tcp_ms"} {
		if _, present := succeeded[0].Measurements[name]; !present {
			t.Fatalf("connection_succeeded lacks %s: %+v", name, succeeded[0].Measurements)
		}
	}
}

func TestSpecRuntimeLadderFailsWhenNoRelayCarriesTraffic(t *testing.T) {
	relayA := relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")
	relayB := relayAt("b", "SG", "", "Singapore", "127.0.0.11")
	e := newSpecEngine(t, relayA, relayB)
	e.rt.setSilent("127.0.0.10:443", true)
	e.rt.setSilent("127.0.0.11:443", true)

	e.connect(t)
	state := waitForStatus(t, e.Engine, StatusFailed)
	waitIdle(t, e.Engine)
	if state.LastError == nil || !strings.Contains(*state.LastError, "All relay connection attempts failed") {
		t.Fatalf("lastError = %v; want the all-failed message", state.LastError)
	}
	runs := e.rt.snapshot()
	if len(runs) != 2 {
		t.Fatalf("runtime started %d runs; want one per relay", len(runs))
	}
	for index, run := range runs {
		if stops := run.stopCalls(); len(stops) != 1 {
			t.Fatalf("run %d Stop calls = %v; want exactly one", index+1, stops)
		}
	}
	e.assertNoSingBoxPath(t)
	if _, err := e.DialTunnel(t.Context(), "tcp", "app.example:80"); !errors.Is(err, ErrTunnelNotConnected) {
		t.Fatalf("DialTunnel after a failed connect = %v; want ErrTunnelNotConnected", err)
	}
	if attempts := e.telemetry.named("relay_attempt_failed"); len(attempts) != 2 {
		t.Fatalf("relay_attempt_failed = %+v; want one per relay", attempts)
	}
	failed := e.telemetry.named("connection_failed")
	if len(failed) != 1 || failed[0].Attributes["failure_stage"] != "relay_connect" {
		t.Fatalf("connection_failed = %+v; want one at relay_connect", failed)
	}
}

// A dial through the tunnel succeeds before the relay is contacted, so the
// only evidence against a direct path is the probe. That failure must carry
// the stage that unlocks the relay's WSS fronts, exactly as it does with the
// loopback proxy probe.
func TestSpecRuntimeProbeFailureIsADirectPathFailure(t *testing.T) {
	fixture := relayWithWSS("relay-a", "JP", "Tokyo", "Japan", "127.0.0.10")
	e := newSpecEngine(t, fixture)
	e.rt.setSilent("127.0.0.10:443", true)

	_, err := e.attemptDirectCandidate(t.Context(), &connection{brokerURL: "https://broker.example"}, fixture, 0, 1)
	if stage, direct := directPathErrorStage(err); !direct || stage != "internet_probe" {
		t.Fatalf("probe failure = %T %v (stage %q, direct=%t); want a direct-path failure at internet_probe", err, err, stage, direct)
	}
	if _, local := localCandidateErrorStage(err); local {
		t.Fatalf("probe failure was classified local: %v", err)
	}
	runs := e.rt.snapshot()
	if len(runs) != 1 || len(runs[0].stopCalls()) != 1 {
		t.Fatalf("the failed candidate's run was not stopped exactly once: %d run(s)", len(runs))
	}
}

// WSS fallback with a SpecRuntime: the direct rung fails at the probe, the
// engine opens the relay's WSS front, and the second spec names the bridge to
// dial while the relay's credential and REALITY parameters stay untouched.
func TestSpecRuntimeWSSFallbackCarriesTheBridgeAddress(t *testing.T) {
	fixture := relayWithWSS("relay-a", "JP", "Tokyo", "Japan", "127.0.0.10")
	fixture.ClientID = "reality-client-id"
	fixture.RealityPublicKey = "reality-public-key"
	fixture.ShortID = "0102030405060708"
	fixture.ServerName = "camouflage.example.com"
	e := newSpecEngine(t, fixture)
	e.rt.setSilent("127.0.0.10:443", true)

	var tickets atomic.Int32
	e.requestWSSTicket = func(_ context.Context, _ string, request brokerapi.WSSTicketRequest, _, _ string) (brokerapi.WSSTicketResponse, error) {
		tickets.Add(1)
		if request.RelayID != fixture.ID || request.FrontID != fixture.WSSFronts[0].ID {
			return brokerapi.WSSTicketResponse{}, errors.New("ticket requested for the wrong relay or front")
		}
		return successfulWSSTicket(fixture.WSSFronts[0], "opaque-ticket"), nil
	}
	bridge := newFakeWSSBridge()
	e.dialWSS = func(context.Context, string, string) (wssBridge, error) { return bridge, nil }

	e.connect(t)
	waitForRelayLabel(t, e.Engine, "Tokyo, Japan")
	waitWSSSignal(t, bridge.started, "WSS Serve")

	runs := e.rt.snapshot()
	if len(runs) != 2 {
		t.Fatalf("runtime started %d runs; want 2 (direct, then WSS)", len(runs))
	}
	direct, fallback := runs[0].spec, runs[1].spec
	if direct.BridgeHost != "" || direct.BridgePort != 0 {
		t.Fatalf("direct spec names a bridge: %+v", direct)
	}
	if fallback.BridgeHost != bridge.host || fallback.BridgePort != bridge.port {
		t.Fatalf("WSS spec bridge = %s:%d; want the adapter at %s:%d", fallback.BridgeHost, fallback.BridgePort, bridge.host, bridge.port)
	}
	if host, port := fallback.OutboundAddress(); host != bridge.host || port != bridge.port {
		t.Fatalf("WSS outbound = %s:%d; want the bridge", host, port)
	}
	if !sameRelay(direct.Relay, fixture) || !sameRelay(fallback.Relay, fixture) {
		t.Fatalf("the relay descriptor changed between paths: direct %+v, WSS %+v", direct.Relay, fallback.Relay)
	}
	if tickets.Load() != 1 {
		t.Fatalf("WSS tickets requested = %d; want 1", tickets.Load())
	}
	info, ok := e.ActiveConnectionInfo()
	if !ok || info.Transport != accessTransportWSS || info.FrontID != fixture.WSSFronts[0].ID || info.ProxyPort != 0 {
		t.Fatalf("connection info = %+v (ok=%t); want WSS through the relay's front, no proxy port", info, ok)
	}

	e.disconnect(t)
	waitWSSSignal(t, bridge.exited, "WSS exit")
	e.assertNoSingBoxPath(t)
	if bridge.closeCalls.Load() != 1 {
		t.Fatalf("bridge Close calls = %d; want 1", bridge.closeCalls.Load())
	}
	if attempts := e.telemetry.named("relay_attempt_failed"); len(attempts) != 1 || attempts[0].RelayID != fixture.ID {
		t.Fatalf("direct failure events = %+v; want one for the relay", attempts)
	}
	if fallbacks := e.telemetry.named("transport_fallback"); len(fallbacks) != 1 {
		t.Fatalf("transport_fallback = %+v; want one", fallbacks)
	}
	succeeded := e.telemetry.named("connection_succeeded")
	if len(succeeded) != 1 || succeeded[0].Attributes["transport"] != accessTransportWSS || succeeded[0].Attributes["front_id"] != fixture.WSSFronts[0].ID {
		t.Fatalf("connection_succeeded = %+v; want one over WSS", succeeded)
	}
}

// Mid-session failover with a SpecRuntime, by both triggers: the health sweep
// through the live run's dialer stops getting answers, and later the core
// exits on its own. DialTunnel follows the promoted run each time.
func TestSpecRuntimeFailsOverMidSession(t *testing.T) {
	relayA := relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")
	relayB := relayAt("b", "SG", "", "Singapore", "127.0.0.11")
	e := newSpecEngine(t, relayA, relayB)
	e.healthTick = 5 * time.Millisecond
	e.checkNetworkAlive = func(context.Context, []string) bool { return true }

	fetchThroughTunnel := func(host string) string {
		t.Helper()
		client := &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DialContext: e.DialTunnel, DisableKeepAlives: true},
		}
		defer closeIdle(client)
		response, err := client.Get("http://" + host + "/")
		if err != nil {
			t.Fatalf("request through DialTunnel: %v", err)
		}
		_ = response.Body.Close()
		requests := e.rt.internet.requestsFor(host)
		if len(requests) != 1 {
			t.Fatalf("requests for %s = %+v; want one", host, requests)
		}
		return requests[0].via
	}

	e.connect(t)
	waitForRelayLabel(t, e.Engine, "Tokyo, Japan")
	if via := fetchThroughTunnel("first.example"); via != "a" {
		t.Fatalf("first request went through relay %q; want a", via)
	}

	// Relay a stops answering: the run stays up and keeps handing out
	// connections, so only the health sweeps can notice.
	e.rt.setSilent("127.0.0.10:443", true)
	waitForRelayLabel(t, e.Engine, "Singapore")
	if via := fetchThroughTunnel("second.example"); via != "b" {
		t.Fatalf("request after the health failover went through relay %q; want b", via)
	}

	// Relay a recovers, then relay b's core exits unprompted.
	e.rt.setSilent("127.0.0.10:443", false)
	runs := e.rt.snapshot()
	runs[len(runs)-1].crash(errors.New("tunnel core stopped unexpectedly"))
	waitForRelayLabel(t, e.Engine, "Tokyo, Japan")
	if via := fetchThroughTunnel("third.example"); via != "a" {
		t.Fatalf("request after the crash failover went through relay %q; want a", via)
	}

	e.disconnect(t)
	e.assertNoSingBoxPath(t)
	for index, run := range e.rt.snapshot() {
		if stops := run.stopCalls(); len(stops) != 1 {
			t.Fatalf("run %d Stop calls = %v; want exactly one", index+1, stops)
		}
	}
	failovers := e.telemetry.named("relay_failover")
	if len(failovers) != 2 ||
		failovers[0].RelayID != "b" || failovers[0].Attributes["from_relay_id"] != "a" ||
		failovers[1].RelayID != "a" || failovers[1].Attributes["from_relay_id"] != "b" {
		t.Fatalf("relay_failover = %+v; want a to b, then b to a", failovers)
	}
	if succeeded := e.telemetry.named("connection_succeeded"); len(succeeded) != 1 || succeeded[0].RelayID != "a" {
		t.Fatalf("connection_succeeded = %+v; want only the initial connect", succeeded)
	}
	if failed := e.telemetry.named("connection_failed"); len(failed) != 0 {
		t.Fatalf("a failover ended the session: %+v", failed)
	}
}

// While a recovery stops the run that failed, the host must not be handed
// that run: stopping can take the whole grace, and a dial through a run that
// is going away would look like a working connection. DialTunnel and
// ActiveConnectionInfo report no tunnel from the moment the status says
// connecting.
func TestDialTunnelRefusesTheRunARecoveryIsStopping(t *testing.T) {
	relayA := relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")
	relayB := relayAt("b", "SG", "", "Singapore", "127.0.0.11")
	e := newSpecEngine(t, relayA, relayB)
	e.healthTick = 5 * time.Millisecond
	e.checkNetworkAlive = func(context.Context, []string) bool { return true }

	e.connect(t)
	waitForRelayLabel(t, e.Engine, "Tokyo, Japan")

	stopping, release := e.rt.holdStops(t)
	e.rt.setSilent("127.0.0.10:443", true)
	select {
	case <-stopping:
	case <-time.After(10 * time.Second):
		t.Fatalf("the recovery never stopped the failed run\nlogs:\n%s", logLines(e.Engine))
	}

	// The old run is still up: its Stop has not returned.
	if status := e.State().Status; status != StatusConnecting {
		t.Fatalf("status while the failed run is stopping = %s; want connecting", status)
	}
	if conn, err := e.DialTunnel(t.Context(), "tcp", "app.example:80"); !errors.Is(err, ErrTunnelNotConnected) {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatalf("DialTunnel while the failed run is stopping = %v; want ErrTunnelNotConnected", err)
	}
	if info, ok := e.ActiveConnectionInfo(); ok {
		t.Fatalf("connection info while the failed run is stopping = %+v; want none", info)
	}

	release()
	waitForRelayLabel(t, e.Engine, "Singapore")
	conn, err := e.DialTunnel(t.Context(), "tcp", "app.example:80")
	if err != nil {
		t.Fatalf("DialTunnel after the recovery: %v", err)
	}
	_ = conn.Close()
	e.disconnect(t)
	e.assertNoSingBoxPath(t)
}

// statusGate is a sink that holds the engine inside StateChanged the first
// time it publishes the gated status after arm. StateChanged runs under the
// engine's state lock, so a DialTunnel call made while the gate holds queues
// behind the publish and sees exactly what the engine committed with that
// status. Install it before Connect; the engine reads its sink unsynchronised.
type statusGate struct {
	*testSink
	status  Status
	armed   atomic.Bool
	holding chan struct{}
	release chan struct{}
	// promotedAtPublish records whether the engine still had a promoted
	// candidate at the instant it published the gated status. Read under the
	// state lock the engine holds across StateChanged.
	engine            *Engine
	promotedAtPublish atomic.Bool
}

func gateStatus(e *specEngine, status Status) *statusGate {
	gate := &statusGate{
		testSink: e.Sink.(*testSink), status: status, engine: e.Engine,
		holding: make(chan struct{}), release: make(chan struct{}),
	}
	e.Sink = gate
	return gate
}

func (g *statusGate) StateChanged(state State) {
	g.testSink.StateChanged(state)
	if state.Status == g.status && g.armed.CompareAndSwap(true, false) {
		g.promotedAtPublish.Store(g.engine.conn != nil && g.engine.conn.active != nil)
		close(g.holding)
		select {
		case <-g.release:
		case <-time.After(10 * time.Second):
		}
	}
}

// dialBehindPublish waits for the gate to hold, starts a DialTunnel that
// queues behind the held publish, lets the publish finish, and returns what
// that dial answered.
func (g *statusGate) dialBehindPublish(t *testing.T, e *specEngine) error {
	t.Helper()
	select {
	case <-g.holding:
	case <-time.After(10 * time.Second):
		t.Fatalf("the engine never published %s\nlogs:\n%s", g.status, g.testSink.logLines())
	}
	answered := make(chan error, 1)
	go func() {
		conn, err := e.DialTunnel(context.Background(), "tcp", "app.example:80")
		if conn != nil {
			_ = conn.Close()
		}
		answered <- err
	}()
	// Long enough for the dial to be waiting on the state lock, so it is the
	// next to take it when the publish returns.
	time.Sleep(50 * time.Millisecond)
	close(g.release)
	select {
	case err := <-answered:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("DialTunnel never answered")
		return nil
	}
}

// The status a host sees and what DialTunnel offers change together. A host
// that reacts to CONNECTING at the start of a recovery, or to DISCONNECTING,
// by dialing at once must be refused: the promoted run is on its way out,
// though nothing has stopped it yet.
func TestDialTunnelRefusesTheRunOnceTheStatusLeavesConnected(t *testing.T) {
	relayA := relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")
	relayB := relayAt("b", "SG", "", "Singapore", "127.0.0.11")

	t.Run("recovery publishes connecting", func(t *testing.T) {
		e := newSpecEngine(t, relayA, relayB)
		e.healthTick = 5 * time.Millisecond
		e.checkNetworkAlive = func(context.Context, []string) bool { return true }
		gate := gateStatus(e, StatusConnecting)
		e.connect(t)
		waitForRelayLabel(t, e.Engine, "Tokyo, Japan")

		gate.armed.Store(true)
		e.rt.setSilent("127.0.0.10:443", true)
		if err := gate.dialBehindPublish(t, e); !errors.Is(err, ErrTunnelNotConnected) {
			t.Fatalf("DialTunnel as the recovery published connecting = %v; want ErrTunnelNotConnected", err)
		}
		if gate.promotedAtPublish.Load() {
			t.Fatal("the recovery published connecting while the failed run was still the promoted candidate")
		}
		waitForRelayLabel(t, e.Engine, "Singapore")
		e.disconnect(t)
	})

	t.Run("disconnect publishes disconnecting", func(t *testing.T) {
		e := newSpecEngine(t, relayA)
		gate := gateStatus(e, StatusDisconnecting)
		e.connect(t)
		waitForRelayLabel(t, e.Engine, "Tokyo, Japan")

		gate.armed.Store(true)
		disconnected := make(chan error, 1)
		go func() { disconnected <- e.Disconnect() }()
		if err := gate.dialBehindPublish(t, e); !errors.Is(err, ErrTunnelNotConnected) {
			t.Fatalf("DialTunnel as the disconnect was requested = %v; want ErrTunnelNotConnected", err)
		}
		if err := <-disconnected; err != nil {
			t.Fatalf("Disconnect: %v", err)
		}
		waitForStatus(t, e.Engine, StatusDisconnected)
		waitIdle(t, e.Engine)
	})
}

// exitAtErrCheck is a candidate context that delivers the run's exit report
// the first time the engine consults Err, which it does only after it has
// picked up the probe result. That pins the one ordering that matters here:
// the probe result is received first, and the exit is already reported by
// the time the engine looks.
type exitAtErrCheck struct {
	context.Context
	exited chan<- error
	once   sync.Once
}

func (c *exitAtErrCheck) Err() error {
	c.once.Do(func() { c.exited <- errors.New("tunnel core crashed") })
	return c.Context.Err()
}

// A core reached through its dialer fails its dials the moment it exits, so
// the probe's failure and the exit report can arrive together. When the probe
// result is the one the engine receives, an exit already reported must still
// win: the failure is local, and must not be recorded against the relay or
// unlock its WSS fronts.
func TestSpecRunExitBeatsAProbeFailureThatArrivesWithIt(t *testing.T) {
	s := New()
	s.probeDialer = func(context.Context, TunnelDialer) (int64, error) {
		return 0, errors.New("dial through the tunnel failed: core stopped")
	}
	exited := make(chan error, 1)
	res := &candidateResult{
		relay: relayWithWSS("relay-a", "JP", "Tokyo", "Japan", "127.0.0.10"), accessTransport: brokerapi.TransportDirect,
		ctx: &exitAtErrCheck{Context: t.Context(), exited: exited}, dialer: stubDialer(nil), runDone: exited,
	}

	_, err := s.probeCandidate(res)
	if stage, local := localCandidateErrorStage(err); !local || stage != "tunnel_probe_process" {
		t.Fatalf("probe result with the core already exited = %T %v (stage %q, local=%t); want a local tunnel_probe_process failure", err, err, stage, local)
	}
	if !strings.Contains(err.Error(), "tunnel core crashed") {
		t.Fatalf("the local failure lost the core's own exit report: %v", err)
	}
}

// A disconnect that lands while the runtime is still launching is a clean
// stop, and no run survives it: neither when the runtime aborts the launch as
// the seam asks, nor when it returns a run anyway.
func TestSpecRuntimeStopDuringLaunch(t *testing.T) {
	for name, abort := range map[string]bool{"runtime aborts the launch": true, "runtime returns a run anyway": false} {
		t.Run(name, func(t *testing.T) {
			e := newSpecEngine(t, relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10"))
			launching := make(chan struct{}, 1)
			e.rt.launch = func(ctx context.Context, _ TunnelSpec) error {
				launching <- struct{}{}
				<-ctx.Done()
				if abort {
					return ctx.Err()
				}
				return nil
			}

			e.connect(t)
			select {
			case <-launching:
			case <-time.After(5 * time.Second):
				t.Fatal("the runtime was never asked to launch")
			}
			if _, err := e.DialTunnel(t.Context(), "tcp", "app.example:80"); !errors.Is(err, ErrTunnelNotConnected) {
				t.Fatalf("DialTunnel during a launch = %v; want ErrTunnelNotConnected", err)
			}
			e.disconnect(t)

			for index, run := range e.rt.snapshot() {
				if stops := run.stopCalls(); len(stops) != 1 {
					t.Fatalf("run %d outlived the disconnect: Stop calls = %v", index+1, stops)
				}
			}
			if abort && len(e.rt.snapshot()) != 0 {
				t.Fatalf("an aborted launch produced %d run(s)", len(e.rt.snapshot()))
			}
			for _, event := range []string{"connection_failed", "relay_attempt_failed", "connection_succeeded"} {
				if got := e.telemetry.named(event); len(got) != 0 {
					t.Fatalf("a disconnect during launch recorded %s: %+v", event, got)
				}
			}
			e.assertNoSingBoxPath(t)
		})
	}
}

// DialTunnel reaches the promoted run and nothing else: it refuses before a
// session, while the ladder is still deciding, and after a disconnect, and a
// connection it handed out ends with the run that carried it.
func TestDialTunnelBeforeDuringAndAfterASession(t *testing.T) {
	e := newSpecEngine(t, relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10"))
	dial := func() (net.Conn, error) { return e.DialTunnel(t.Context(), "tcp", "app.example:80") }

	if _, err := dial(); !errors.Is(err, ErrTunnelNotConnected) {
		t.Fatalf("DialTunnel before a session = %v; want ErrTunnelNotConnected", err)
	}

	// Hold the start-up probe: the run exists and could dial, but the
	// candidate is not proven, so the host must not get it yet.
	probing := make(chan struct{}, 1)
	release := make(chan struct{})
	e.probeDialer = func(ctx context.Context, dialer TunnelDialer) (int64, error) {
		probing <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		return 1, probeThroughDialer(ctx, dialer)
	}
	e.connect(t)
	select {
	case <-probing:
	case <-time.After(5 * time.Second):
		t.Fatal("the start-up probe never ran")
	}
	if _, err := dial(); !errors.Is(err, ErrTunnelNotConnected) {
		t.Fatalf("DialTunnel during the ladder = %v; want ErrTunnelNotConnected", err)
	}
	close(release)
	waitForRelayLabel(t, e.Engine, "Tokyo, Japan")

	conn, err := dial()
	if err != nil {
		t.Fatalf("DialTunnel while connected: %v", err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET /hello HTTP/1.1\r\nHost: app.example\r\n\r\n"); err != nil {
		t.Fatalf("write through the tunnel: %v", err)
	}
	status := make([]byte, len("HTTP/1.1 204"))
	if _, err := io.ReadFull(conn, status); err != nil || string(status) != "HTTP/1.1 204" {
		t.Fatalf("answer through the tunnel = %q (%v)", status, err)
	}
	requests := e.rt.internet.requestsFor("app.example")
	if len(requests) != 1 || requests[0].via != "a" || requests[0].path != "/hello" {
		t.Fatalf("requests that arrived = %+v; want one, through relay a", requests)
	}
	runs := e.rt.snapshot()
	if dials := runs[0].dialed(); dials[len(dials)-1] != "tcp app.example:80" {
		t.Fatalf("run dials = %v; want the host's address passed through unresolved", dials)
	}

	e.disconnect(t)
	if _, err := dial(); !errors.Is(err, ErrTunnelNotConnected) {
		t.Fatalf("DialTunnel after a disconnect = %v; want ErrTunnelNotConnected", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a connection from the stopped run still reads: %v", err)
	}
	e.assertNoSingBoxPath(t)
}

// A sing-box runtime has no dialer: its tunnel is the loopback proxy port.
func TestDialTunnelWithoutADialerRun(t *testing.T) {
	sink := newTelemetrySink(t)
	fixtures := []brokerapi.RelayDescriptor{relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")}
	s, _ := newLadderService(t, func() []brokerapi.RelayDescriptor { return fixtures })
	if err := s.Connect(sink.srv.URL, "", ""); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	waitForStatus(t, s, StatusConnected)
	if _, err := s.DialTunnel(t.Context(), "tcp", "app.example:80"); !errors.Is(err, ErrTunnelHasNoDialer) {
		t.Fatalf("DialTunnel with a sing-box runtime = %v; want ErrTunnelHasNoDialer", err)
	}
	if err := s.Disconnect(); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	waitForStatus(t, s, StatusDisconnected)
	waitIdle(t, s)
}

// A TunnelSpec describes proxy mode only. TUN mode with a SpecRuntime is
// refused as a local precondition: no elevation prompt, no broker fetch, no
// relay dialed, no run, and no telemetry session.
func TestSpecRuntimeRefusesTUNMode(t *testing.T) {
	e := newSpecEngine(t, relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10"))
	elevation := &failingElevation{}
	e.Elevation = elevation
	var fetched, dialed atomic.Int32
	e.fetchRelays = func(context.Context, string, int, string, string) (discovery.Fetch, error) {
		fetched.Add(1)
		return discovery.Fetch{}, errors.New("unexpected relay fetch")
	}
	e.dialRelay = func(context.Context, string, int) (int64, error) {
		dialed.Add(1)
		return 0, errors.New("unexpected relay dial")
	}
	if err := e.SetMode(ModeTUN); err != nil {
		t.Fatal(err)
	}

	e.connect(t)
	state := waitForStatus(t, e.Engine, StatusFailed)
	waitIdle(t, e.Engine)
	if state.LastError == nil || !strings.Contains(*state.LastError, "TUN mode is not available with this tunnel runtime") {
		t.Fatalf("lastError = %v; want the TUN refusal", state.LastError)
	}
	if launches, configs := e.rt.counts(); launches != 0 || configs != 0 {
		t.Fatalf("runtime saw %d launch(es) and %d config(s); want none", launches, configs)
	}
	if elevation.calls.Load() != 0 || fetched.Load() != 0 || dialed.Load() != 0 {
		t.Fatalf("refusal came late: %d elevation(s), %d fetch(es), %d relay dial(s)", elevation.calls.Load(), fetched.Load(), dialed.Load())
	}
	if events := e.telemetry.snapshot(); len(events) != 0 {
		t.Fatalf("a refused precondition recorded telemetry: %+v", events)
	}
}

// Failures of the runtime itself are local: they stop the ladder instead of
// blaming relays, and never unlock a WSS ticket.
func TestSpecRuntimeLocalFailuresStopTheLadder(t *testing.T) {
	tests := map[string]struct {
		arrange  func(rt *specTestRuntime)
		wantText string
		wantRuns int
	}{
		"the launch fails": {
			arrange: func(rt *specTestRuntime) {
				rt.launch = func(context.Context, TunnelSpec) error { return errors.New("core refused the configuration") }
			},
			wantText: "core refused the configuration",
		},
		"the run has no dialer": {
			arrange:  func(rt *specTestRuntime) { rt.withoutDialer = true },
			wantText: "without a dialer",
			wantRuns: 1,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			e := newSpecEngine(t,
				relayWithWSS("relay-a", "JP", "Tokyo", "Japan", "127.0.0.10"),
				relayAt("b", "SG", "", "Singapore", "127.0.0.11"),
			)
			test.arrange(e.rt)
			var tickets atomic.Int32
			e.requestWSSTicket = func(context.Context, string, brokerapi.WSSTicketRequest, string, string) (brokerapi.WSSTicketResponse, error) {
				tickets.Add(1)
				return brokerapi.WSSTicketResponse{}, errors.New("unexpected ticket request")
			}

			e.connect(t)
			state := waitForStatus(t, e.Engine, StatusFailed)
			waitIdle(t, e.Engine)
			if state.LastError == nil || !strings.Contains(*state.LastError, "local VPN setup failed") || !strings.Contains(*state.LastError, test.wantText) {
				t.Fatalf("lastError = %v; want a local failure naming %q", state.LastError, test.wantText)
			}
			if launches, _ := e.rt.counts(); launches != 1 {
				t.Fatalf("runtime was asked to launch %d time(s); want 1 (the ladder must stop)", launches)
			}
			runs := e.rt.snapshot()
			if len(runs) != test.wantRuns {
				t.Fatalf("runs = %d; want %d", len(runs), test.wantRuns)
			}
			for index, run := range runs {
				if stops := run.stopCalls(); len(stops) != 1 {
					t.Fatalf("run %d Stop calls = %v; want exactly one", index+1, stops)
				}
			}
			if tickets.Load() != 0 {
				t.Fatalf("a local failure requested %d WSS ticket(s)", tickets.Load())
			}
			if attempts := e.telemetry.named("relay_attempt_failed"); len(attempts) != 0 {
				t.Fatalf("a local failure was recorded against a relay: %+v", attempts)
			}
			e.assertNoSingBoxPath(t)
		})
	}
}

// With no seam in the way, the start-up probe is the production one: the
// configured endpoints, requested through the run's dialer.
func TestSpecRuntimeDefaultStartupProbeRidesTheDialer(t *testing.T) {
	e := newSpecEngine(t, relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10"))
	e.probeDialer = nil
	swapProbeURLs(t, "http://startup-probe.test/generate_204")

	e.connect(t)
	waitForRelayLabel(t, e.Engine, "Tokyo, Japan")
	probes := e.rt.internet.requestsFor("startup-probe.test")
	if len(probes) != 1 || probes[0].via != "a" || probes[0].path != "/generate_204" {
		t.Fatalf("start-up probe requests = %+v; want one through relay a", probes)
	}
	// Idle before swapProbeURLs restores the endpoints.
	e.disconnect(t)
	e.assertNoSingBoxPath(t)
}

// stubDialer adapts a function to TunnelDialer.
type stubDialer func(ctx context.Context, network, address string) (net.Conn, error)

func (d stubDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d(ctx, network, address)
}

func TestVerifyInternetViaDialerSendsTheProbeThroughTheDialer(t *testing.T) {
	internet := newMemoryInternet(t)
	swapProbeURLs(t, "http://probe.example/generate_204")
	// The environment's proxy describes the physical network; a probe that
	// honoured it would never touch the tunnel.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("http_proxy", "http://127.0.0.1:9")

	var dials []string
	dialer := stubDialer(func(_ context.Context, network, address string) (net.Conn, error) {
		dials = append(dials, network+" "+address)
		return internet.dial("probe")
	})
	ms, err := verifyInternetViaDialer(t.Context(), dialer)
	if err != nil || ms < 0 {
		t.Fatalf("probe through the dialer = %d ms, %v", ms, err)
	}
	if len(dials) != 1 || dials[0] != "tcp probe.example:80" {
		t.Fatalf("dials = %v; want one, naming the probe host unresolved", dials)
	}
	if requests := internet.requestsFor("probe.example"); len(requests) != 1 || requests[0].path != "/generate_204" {
		t.Fatalf("requests that arrived = %+v", requests)
	}
}

func TestHealthSweepViaDialerIsASingleSweep(t *testing.T) {
	swapProbeURLs(t, "http://probe.example/generate_204")
	var dials atomic.Int32
	dialer := stubDialer(func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("outbound refused")
	})
	if err := healthSweepViaDialer(t.Context(), dialer); err == nil {
		t.Fatal("a refused dial must fail the health sweep")
	}
	if dials.Load() != 1 {
		t.Fatalf("health sweep dialed %d time(s); want exactly 1 (no retry loop)", dials.Load())
	}
}

// A dialer may return a connection before its relay has been contacted. With
// a path that then swallows everything, the dial succeeds and the caller gives
// no deadline, so the probe's own request deadline is what ends the sweep.
func TestDialerProbeKeepsItsOwnDeadline(t *testing.T) {
	swapProbeURLs(t, "http://probe.example/generate_204")
	var dials atomic.Int32
	dialer := stubDialer(func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		near, far := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, far) }()
		t.Cleanup(func() { _ = far.Close() })
		return near, nil
	})

	started := time.Now()
	err := healthSweepViaDialer(context.Background(), dialer)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("a path that carries nothing passed the health sweep")
	}
	if dials.Load() != 1 {
		t.Fatalf("dials = %d; want the one that succeeded", dials.Load())
	}
	if elapsed < InternetProbeRequestTimeout/2 || elapsed > 2*InternetProbeRequestTimeout {
		t.Fatalf("sweep over a silent path took %s; want about the request deadline %s", elapsed, InternetProbeRequestTimeout)
	}
}

func TestTunnelSpecOutboundAddress(t *testing.T) {
	relay := relayAt("a", "JP", "Tokyo", "Japan", "192.0.2.10")
	if host, port := (TunnelSpec{Relay: relay}).OutboundAddress(); host != "192.0.2.10" || port != 443 {
		t.Fatalf("outbound without a bridge = %s:%d; want the relay endpoint", host, port)
	}
	bridged := TunnelSpec{Relay: relay, BridgeHost: "127.0.0.1", BridgePort: 43123}
	if host, port := bridged.OutboundAddress(); host != "127.0.0.1" || port != 43123 {
		t.Fatalf("outbound with a bridge = %s:%d; want the bridge", host, port)
	}
	// A bridge needs both halves, as it does in the sing-box config builder.
	portless := TunnelSpec{Relay: relay, BridgeHost: "127.0.0.1"}
	if host, port := portless.OutboundAddress(); host != "192.0.2.10" || port != 443 {
		t.Fatalf("outbound with a bridge host and no port = %s:%d; want the relay endpoint", host, port)
	}
}

// The SDK platform values must not make a session look like an OpenRung app
// to the broker: the engine's requests carry the application version and the
// identity pair, and none of the headers that name a platform.
func TestSDKPlatformsSendNoPlatformHeader(t *testing.T) {
	for _, platform := range []brokerapi.Platform{PlatformSDKAndroid, PlatformSDKIOS} {
		t.Run(string(platform), func(t *testing.T) {
			var mu sync.Mutex
			var seen []http.Header
			broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				mu.Lock()
				seen = append(seen, r.Header.Clone())
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(broker.Close)

			e := newSpecEngine(t, relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10"))
			e.Platform = platform
			if err := e.Connect(broker.URL, "", ""); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			waitForRelayLabel(t, e.Engine, "Tokyo, Japan")
			e.disconnect(t)

			mu.Lock()
			defer mu.Unlock()
			if len(seen) == 0 {
				t.Fatal("the engine made no broker request")
			}
			for _, header := range seen {
				if header.Get("X-OpenRung-Client-ID") == "" || header.Get("X-OpenRung-App-Version") == "" {
					t.Fatalf("request lacks the identity or application version: %v", header)
				}
				for _, name := range []string{"X-OpenRung-Desktop", "X-OpenRung-RN", "X-OpenRung-Android-API", "X-OpenRung-iOS-Version"} {
					if got := header.Get(name); got != "" {
						t.Fatalf("%s = %q; an SDK platform must send no platform header", name, got)
					}
				}
			}
		})
	}
}

// The SDK platform values name an embedded engine, not the OpenRung mobile
// apps: the mobile TUN host contract refuses them.
func TestSDKPlatformsAreNotMobileHosts(t *testing.T) {
	for _, platform := range []brokerapi.Platform{PlatformSDKAndroid, PlatformSDKIOS} {
		t.Run(string(platform), func(t *testing.T) {
			s, _, _ := mobileTestEngine(t)
			if err := s.validateMobile(); err != nil {
				t.Fatalf("baseline mobile host is invalid: %v", err)
			}
			s.Platform = platform
			if err := s.validateMobile(); err == nil || !strings.Contains(err.Error(), "Android/iOS") {
				t.Fatalf("validateMobile with platform %q = %v; want a refusal", platform, err)
			}
		})
	}
}
