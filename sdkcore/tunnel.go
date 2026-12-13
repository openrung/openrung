// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openrung/openrung/connectcore"
	"github.com/openrung/openrung/connectcore/client"

	"github.com/openrung/openrung/sdkcore/xrayrt"
)

// tunnelTiming paces the relay connection.
type tunnelTiming struct {
	// idleAfter is how long the relay connection is kept with no relayed
	// connection open before the engine disconnects.
	idleAfter time.Duration
	// waitLimit bounds how long a connection that needs a relay waits for
	// the engine to have one.
	waitLimit time.Duration
	// retryAfter is the least time between two connect attempts after one
	// failed, so a burst of connections does not become a burst of broker
	// requests. A network change lifts it.
	retryAfter time.Duration
	// suspectAgain is the least time between two reports to the engine that
	// the relay path is failing, so a burst of failing connections does not
	// become a burst of health checks. A change of relay or of network
	// lifts it.
	suspectAgain time.Duration
}

var defaultTunnelTiming = tunnelTiming{
	idleAfter:    10 * time.Minute,
	waitLimit:    30 * time.Second,
	retryAfter:   30 * time.Second,
	suspectAgain: 30 * time.Second,
}

// The relay path is reported to the engine as failing once this many
// connections through it have failed before a byte came back, with none
// answered in between. One destination that is down looks the same from here
// as a relay that is, so it takes more failures when they all went to one
// destination than when they went to two. Either way the report only makes
// the engine check the relay now; the engine's own check decides.
const (
	suspectAcrossDestinations = 2
	suspectOneDestination     = 3
)

var (
	errRelayUnavailable = errors.New("no relay is available")
	errSessionStopped   = errors.New("the SDK was stopped")
)

// relayEngine is what the SDK uses of the connection engine.
type relayEngine interface {
	Start()
	Stop()
	ConnectTarget(brokerURL string, target connectcore.RelayTarget) error
	Disconnect() error
	DialTunnel(ctx context.Context, network, address string) (net.Conn, error)
	UpdateNetworkState(state connectcore.NetworkState)
	SuspectTunnel()
}

// newConnectEngine wires the shared engine the way every SDK host does: proxy
// mode, Xray-core in the process as the tunnel runtime, no OS proxy, no OS
// DNS, no elevation, no NAT punch.
func newConnectEngine(cfg Config, sink connectcore.EventSink) relayEngine {
	client.SetAppVersion(Version())
	engine := connectcore.New()
	engine.Sink = sink
	engine.Platform = platform()
	engine.Key = cfg.Key
	engine.TunnelRuntime = xrayrt.New()
	engine.PunchEnabled = false
	engine.TelemetryDisabled = cfg.DisableTelemetry
	if cfg.StateDir != "" {
		engine.Persistence = &stateStore{dir: cfg.StateDir}
		// An application's process may have no user configuration directory
		// (Android), and that directory would not be the SDK's to write to
		// anyway: the client ID lives with the rest of the SDK's state.
		engine.ClientIDDirectory = cfg.StateDir
		// The engine creates this directory when a session first records an
		// event, so nothing appears with telemetry off, and holds the queue
		// in it until Stop. The SDK builds an engine for every Start and
		// stops the one before it first (see SDK.stopLocked), so each engine
		// finds what the last one could not upload.
		engine.TelemetryOutboxDirectory = filepath.Join(cfg.StateDir, "telemetry")
	}
	return engine
}

// tunnel owns the relay connection of one session: it connects the engine
// when a connection first needs a relay, hands out connections through it,
// and disconnects it once it has been idle for long enough. It is the
// engine's event sink.
type tunnel struct {
	engine    relayEngine
	brokerURL string
	publish   func(State)
	log       func(string)
	timing    tunnelTiming

	// connecting serializes every decision about the relay connection as a
	// whole, each taken together with the engine call that carries it out:
	// starting a connect, dropping an idle connection, handing a connection
	// out, and stopping. It is held across those engine calls and never
	// taken from the engine's callbacks, which only need mu.
	connecting sync.Mutex

	mu       sync.Mutex
	status   connectcore.Status
	changed  chan struct{} // closed and replaced on every status change
	failedAt time.Time
	relayed  int // open connections handed out by dial
	idle     *time.Timer
	stopped  bool

	// What the connections handed out say about the relay path (see
	// relayFailed). run advances on every status change and every network
	// change: a connection handed out before a failover says nothing about
	// the relay after it, and one opened on a network that is gone says
	// nothing about the path over the next.
	run         uint64
	unanswered  int    // failed before a byte came back, none answered since
	failedHost  string // where the first of those was going
	otherHost   bool   // whether a later one was going somewhere else
	suspectedAt time.Time
}

func newTunnel(brokerURL string, timing tunnelTiming, publish func(State), log func(string)) *tunnel {
	return &tunnel{
		brokerURL: brokerURL,
		publish:   publish,
		log:       log,
		timing:    timing,
		status:    connectcore.StatusDisconnected,
		changed:   make(chan struct{}),
	}
}

// StateChanged implements connectcore.EventSink. The engine calls it under
// its own lock, so it only records the status and never calls the engine.
func (t *tunnel) StateChanged(state connectcore.State) {
	t.mu.Lock()
	if t.stopped || state.Status == t.status {
		t.mu.Unlock()
		return
	}
	t.setStatusLocked(state.Status)
	t.mu.Unlock()
}

func (t *tunnel) setStatusLocked(status connectcore.Status) {
	t.status = status
	t.run++
	t.forgetFailuresLocked()
	t.suspectedAt = time.Time{}
	close(t.changed)
	t.changed = make(chan struct{})
	if status == connectcore.StatusFailed {
		t.failedAt = time.Now()
	}
	t.armIdleLocked()
	switch status {
	case connectcore.StatusPreparing, connectcore.StatusConnecting:
		t.publish(StateConnecting)
	case connectcore.StatusConnected:
		t.publish(StateRelayed)
	case connectcore.StatusFailed:
		t.publish(StateFailed)
	default:
		t.publish(StateDirect)
	}
}

// Log implements connectcore.EventSink.
func (t *tunnel) Log(entry connectcore.LogEntry) {
	if t.log != nil {
		t.log(entry.Line)
	}
}

// note writes one of the SDK's own lines to the host's log, beside the
// engine's. A line never names a destination.
func (t *tunnel) note(line string) {
	if t.log != nil {
		t.log(line)
	}
}

// armIdleLocked runs the idle timer exactly while the engine is connected and
// no relayed connection is open.
func (t *tunnel) armIdleLocked() {
	if t.idle != nil {
		t.idle.Stop()
		t.idle = nil
	}
	if t.stopped || t.status != connectcore.StatusConnected || t.relayed > 0 {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(t.timing.idleAfter, func() {
		// Decide and disconnect in one step with respect to dial. Otherwise
		// a connection could be handed out between the two and go down with
		// the relay connection it was just given.
		t.connecting.Lock()
		defer t.connecting.Unlock()
		t.mu.Lock()
		expired := t.idle == timer
		t.mu.Unlock()
		if expired {
			_ = t.engine.Disconnect()
		}
	})
	t.idle = timer
}

// need starts connecting if the engine is not connected or connecting. It
// returns at once; dial is what waits.
func (t *tunnel) need() {
	go func() { _ = t.connect() }()
}

func (t *tunnel) connect() error {
	t.connecting.Lock()
	defer t.connecting.Unlock()
	t.mu.Lock()
	status, stopped := t.status, t.stopped
	tooSoon := status == connectcore.StatusFailed && time.Since(t.failedAt) < t.timing.retryAfter
	t.mu.Unlock()
	switch {
	case stopped:
		return errSessionStopped
	case status != connectcore.StatusDisconnected && status != connectcore.StatusFailed:
		return nil
	case tooSoon:
		return errRelayUnavailable
	}
	// Publishes "preparing" through StateChanged before it returns.
	return t.engine.ConnectTarget(t.brokerURL, connectcore.RelayTarget{})
}

// dial opens a connection to address through the relay, connecting the engine
// first when needed and waiting up to waitLimit for it. The returned
// connection counts against the idle timer until it is closed.
//
// A connection comes back before the relay has been contacted (see
// connectcore.TunnelDialer), so the caller bounds the wait for the first
// byte itself.
func (t *tunnel) dial(ctx context.Context, address string) (*relayedConn, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timing.waitLimit)
	defer cancel()
	for {
		t.mu.Lock()
		status, changed, stopped := t.status, t.changed, t.stopped
		t.mu.Unlock()
		if stopped {
			return nil, errSessionStopped
		}
		switch status {
		case connectcore.StatusConnected:
			conn, err := t.handOut(ctx, address)
			if err == nil {
				return conn, nil
			}
			// The promoted run went away between the status and the dial:
			// the status change that says so is already on its way.
			if !errors.Is(err, connectcore.ErrTunnelNotConnected) {
				return nil, err
			}
		case connectcore.StatusDisconnected, connectcore.StatusFailed:
			if err := t.connect(); err != nil {
				return nil, err
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, errRelayUnavailable
		}
	}
}

// handOut dials through the engine and counts the connection, as one step
// with respect to the idle disconnect: either the connection is counted
// before the idle timer decides, and the timer finds it was re-armed, or the
// disconnect has already reached the engine and the dial reports that no
// tunnel is connected. The dial itself returns at once (see dial).
func (t *tunnel) handOut(ctx context.Context, address string) (*relayedConn, error) {
	t.connecting.Lock()
	defer t.connecting.Unlock()
	// Read before the dial: if the relay changes during it, the connection
	// belongs to the one that is gone.
	t.mu.Lock()
	run := t.run
	t.mu.Unlock()
	conn, err := t.engine.DialTunnel(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.relayed++
	t.armIdleLocked()
	t.mu.Unlock()
	return &relayedConn{Conn: conn, tunnel: t, run: run}, nil
}

func (t *tunnel) release() {
	t.mu.Lock()
	t.relayed--
	t.armIdleLocked()
	t.mu.Unlock()
}

// relayFailed records a connection through the relay that failed before a
// byte came back: the relay reported an error or reset it, or nothing arrived
// within the first-byte deadline. The engine learns that a relay has stopped
// answering only from its periodic health check, and until then every
// connection handed out goes into the same dead path. Enough of these in a
// row is the evidence that lets the engine check now instead.
//
// It is a report, not a verdict. The engine checks the relay itself, moves to
// another only if its own check fails, and keeps the relay if the local
// network is what went away.
func (t *tunnel) relayFailed(run uint64, host string) {
	t.mu.Lock()
	if t.stopped || run != t.run || t.status != connectcore.StatusConnected {
		t.mu.Unlock()
		return
	}
	t.unanswered++
	if t.unanswered == 1 {
		t.failedHost = host
	} else if host != t.failedHost {
		t.otherHost = true
	}
	enough := t.unanswered >= suspectOneDestination ||
		(t.otherHost && t.unanswered >= suspectAcrossDestinations)
	report := enough && (t.suspectedAt.IsZero() || time.Since(t.suspectedAt) >= t.timing.suspectAgain)
	if report {
		t.suspectedAt = time.Now()
	}
	t.mu.Unlock()
	// Outside the lock: the engine calls StateChanged under its own.
	if report {
		t.engine.SuspectTunnel()
	}
}

// relayAnswered records a connection through the relay on which a byte came
// back. Whatever failed before it, the relay path works.
func (t *tunnel) relayAnswered(run uint64) {
	t.mu.Lock()
	if run == t.run {
		t.forgetFailuresLocked()
	}
	t.mu.Unlock()
}

func (t *tunnel) forgetFailuresLocked() {
	t.unanswered, t.failedHost, t.otherHost = 0, "", false
}

// networkChanged lifts the retry interval and forgets a failure: both were
// verdicts on the previous network. So is everything the connections of that
// network say about the relay path: the ones that failed on it, the ones
// opened on it that fail from now on, and the last report made from them.
func (t *tunnel) networkChanged() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failedAt = time.Time{}
	t.run++
	t.forgetFailuresLocked()
	t.suspectedAt = time.Time{}
	if !t.stopped && t.status == connectcore.StatusFailed {
		t.setStatusLocked(connectcore.StatusDisconnected)
	}
}

// stop ends the engine. Connections handed out through it are closed by the
// engine's teardown.
//
// It marks the tunnel stopped under the lock connect holds across its call
// into the engine. A connect already on its way in therefore finishes before
// the engine is stopped, and is torn down with it; one that comes later sees
// the mark. Without that, a connect could begin a session on an engine that
// nobody would stop again.
func (t *tunnel) stop() {
	t.connecting.Lock()
	t.mu.Lock()
	t.stopped = true
	if t.idle != nil {
		t.idle.Stop()
		t.idle = nil
	}
	close(t.changed)
	t.changed = make(chan struct{})
	t.mu.Unlock()
	t.connecting.Unlock()
	t.engine.Stop()
}

// relayedConn releases its place in the tunnel's count when it is closed, and
// tells the tunnel once how the relay path served it.
type relayedConn struct {
	net.Conn
	tunnel *tunnel
	run    uint64 // the tunnel's run when it was handed out
	once   sync.Once
	judged atomic.Bool
}

// answered reports the first byte through the relay.
func (c *relayedConn) answered() {
	if c.judged.CompareAndSwap(false, true) {
		c.tunnel.relayAnswered(c.run)
	}
}

// failed reports that the relay path failed before any byte came back from
// host. A connection that has answered cannot fail this way.
func (c *relayedConn) failed(host string) {
	if c.judged.CompareAndSwap(false, true) {
		c.tunnel.relayFailed(c.run, host)
	}
}

func (c *relayedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.tunnel.release)
	return err
}

// stateStore is the engine's persistence for an SDK host. The engine's
// interface is shaped for the apps: recents are a user-interface list, and
// the proxy port and proxy snapshot belong to a loopback listener and an OS
// proxy setting the SDK does not have. What is left to keep is the
// broker-assigned user ID, so support can identify an installation.
type stateStore struct {
	dir string
}

var (
	_ connectcore.Persistence       = (*stateStore)(nil)
	_ connectcore.UserIDPersistence = (*stateStore)(nil)
)

func (*stateStore) LoadRecents() []connectcore.RecentNode      { return nil }
func (*stateStore) SaveRecents([]connectcore.RecentNode) error { return nil }
func (*stateStore) LoadProxyPort() (int, bool)                 { return 0, false }
func (*stateStore) LoadOrSaveProxyPort(candidate int) (int, error) {
	return candidate, nil
}
func (*stateStore) SaveProxySnapshot(connectcore.OSProxySnapshot) error { return nil }
func (*stateStore) LoadProxySnapshot() (connectcore.OSProxySnapshot, bool) {
	return nil, false
}
func (*stateStore) ClearProxySnapshot() error { return nil }

// SaveUserID implements connectcore.UserIDPersistence.
func (s *stateStore) SaveUserID(userID string) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.dir, "user-id"), []byte(userID+"\n"), 0o600)
}
