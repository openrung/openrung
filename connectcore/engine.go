// Package connectcore is the UI-agnostic client connection engine
// (ADR-001): the connect state machine, candidate ladder and ranking,
// WSS front fallback, punch attempt, mid-session health monitoring and
// failover, directory cache, and probes. The state machine semantics mirror
// the mobile native bridge contract (openrung-mobile-app
// src/native/types.ts, docs/CONTRACT.md §3) so every client that drives this
// engine behaves like the mobile reference implementation.
//
// Everything platform-specific arrives through the narrow interfaces in
// interfaces.go; the desktop webview adapter lives in desktop/vpnservice, and
// this package must not import a UI toolkit or anything under desktop/.
//
// This package is the root of the nested connectcore module (ADR-001 D3), so
// mobile consumers can fetch it: it may depend only on its own subpackages
// and the sibling nested modules (brokerapi, wsscore, punchcore) — never on
// the root module's internal packages. Relay wire types come from brokerapi's
// exported relay schema, and the QUIC punch transport stays behind the
// PunchEstablisher seam (implemented by the root module's internal/punch).
package connectcore

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"net/http"

	"github.com/openrung/openrung/brokerapi"
	"github.com/openrung/openrung/wsscore"

	"github.com/openrung/openrung/connectcore/client"
	"github.com/openrung/openrung/connectcore/clienttelemetry"
	"github.com/openrung/openrung/connectcore/discovery"
	"github.com/openrung/openrung/connectcore/proxyconfig"
)

type Status string

const (
	StatusDisconnected  Status = "disconnected"
	StatusPreparing     Status = "preparing"
	StatusConnecting    Status = "connecting"
	StatusConnected     Status = "connected"
	StatusDisconnecting Status = "disconnecting"
	StatusFailed        Status = "failed"
)

// RecentNode mirrors the contract's RecentNode (openrung-mobile-app
// src/native/types.ts): a recently used exit location.
type RecentNode struct {
	RelayID     string `json:",omitempty"`
	RelayName   string `json:",omitempty"`
	CountryCode string
	Label       string
	Latitude    float64
	Longitude   float64
}

// State is the engine's connection state as delivered to the EventSink. It is
// the contract's NativeVpnState minus the log lines, whose ring buffering and
// coalescing belong to the platform sink.
type State struct {
	// Details is an atomic, credential-free snapshot; callbacks need not reenter Engine.
	Details    *StateDetails `json:",omitempty"`
	Status     Status
	RelayLabel *string
	LastError  *string
	Recents    []RecentNode
}

// clientID resolves the stable per-install identifier. It is a package var so
// tests can stub it; it wraps clienttelemetry.ClientID, which persists to
// os.UserConfigDir()/openrung/client-id with correct per-OS paths.
var clientID = clienttelemetry.ClientID

// installClientID is the identifier of this installation on broker requests
// and telemetry for a non-mobile host: the one kept in ClientIDDirectory when
// the host set it, else the one under the user configuration directory.
func (s *Engine) installClientID() (string, error) {
	if s.ClientIDDirectory != "" {
		return clienttelemetry.ClientIDIn(s.ClientIDDirectory)
	}
	return clientID()
}

// defaultGeoLookup resolves the client's public-IP geo for telemetry
// (ipwho.is, best-effort). Tests stub the per-engine lookupGeo seam instead:
// a mutable package global cannot be swapped and restored safely around a
// lookup goroutine that is abandoned rather than awaited.
var defaultGeoLookup = clienttelemetry.LookupGeoAttributes

// PlatformCLI identifies the terminal client (cmd/client) on the engine's
// broker traffic. brokerapi maps only the GUI/mobile platforms to fixed
// identification headers, so CLI requests carry no platform header; the label
// instead rides every telemetry event as a "platform" attribute (see
// newManager), which the broker stores as an ordinary free-form attribute.
const PlatformCLI = brokerapi.Platform("cli")

// PlatformSDKAndroid and PlatformSDKIOS identify an engine embedded in another
// application, as opposed to the OpenRung apps. Like PlatformCLI they carry no
// platform header and ride telemetry as the "platform" attribute. They are
// deliberately not brokerapi's PlatformAndroid and PlatformIOS: those select
// the headers that describe the OpenRung mobile apps, and the mobile host
// contract (MobileHost) accepts only them.
const (
	PlatformSDKAndroid = brokerapi.Platform("sdk-android")
	PlatformSDKIOS     = brokerapi.Platform("sdk-ios")
)

// coreState is the mutable slice of State the engine owns directly.
type coreState struct {
	details    *StateDetails
	status     Status
	relayLabel *string
	lastError  *string
	recents    []RecentNode
}

// connection tracks one active connect goroutine so Disconnect (and a switch)
// can cancel it and so cleanup runs exactly once on exit.
type connection struct {
	cancel        context.CancelFunc
	done          chan struct{}
	disconnecting bool // set under mu before cancel: a clean stop, not a crash
	finalized     bool // set under mu once finalizeConn owns the terminal status
	// ended is set under mu in the same critical section that publishes the
	// terminal status: the tunnel is torn down and the OS setting restored,
	// and only the terminal telemetry flush still holds the connection. From
	// here nothing of this session reads the capture mode (see SetMode).
	ended         bool
	proxySet      bool // OS proxy may differ from the snapshot and still needs restore
	snapshotTaken bool // snapshot captured once; survives a recovery proxy release
	snapshot      OSProxySnapshot
	mgr           *clienttelemetry.Manager
	// geo is the in-flight public-IP geo lookup; nil until it starts. Only the
	// runConnect goroutine touches it. Nothing waits on it (telemetry never
	// delays connecting or teardown): it is abandoned before the candidate
	// ladder — from the first dial a TUN candidate can capture traffic, and a
	// lookup finishing after that would record the relay's geo as the
	// client's — and again in finalizeConn so no lookup outlives its session.
	geo *geoLookup

	// active is the promoted (live) candidate's resources; nil while the ladder
	// is still trying candidates or after a teardown. Only the runConnect
	// goroutine assigns and tears it down; mu guards the pointer for readers.
	active *candidateResult
	// candidates is the last fetched usable+filtered list in ladder order —
	// client-latency ranked, with a recovery's failed relay demoted last. A
	// recovery re-ladder replaces it.
	candidates    []brokerapi.RelayDescriptor
	activeRelayID string
	brokerURL     string // the front that served this session's fetch (health-monitor liveness reference)
	// wssTicketRetryUsed permits at most one bounded all-front Retry-After wait
	// per ladder pass, rather than one sleep for every relay and front.
	wssTicketRetryUsed bool
	// heartbeatOnce starts the telemetry heartbeat loop at most once per
	// session, however many times a recovery re-ladder promotes a new relay.
	heartbeatOnce sync.Once
	heartbeatDone chan struct{}
	// netNotify wakes the session's supervisor (or its recovery gate) when
	// the platform network tracker crosses an epoch boundary; capacity one,
	// coalesced — the epoch counter carries what the wake cannot.
	netNotify chan struct{}
	// suspect carries the host's report that connections through the
	// promoted run are failing (see SuspectTunnel) to that run's health
	// loop; capacity one, coalesced.
	suspect chan struct{}
	// discoveryPrimary is the configured primary, retained even if a fallback
	// wins. Written in connectFlow and read in reladder; touched only by the
	// runConnect goroutine, not protected by mu.
	discoveryPrimary string
	// accessFront is the broker front per-user access requests go to (the
	// discovery race winner, pinned for recovery and renewal), with its Azure
	// TLS mode; accessUnsupported lists the brokers (accessTokenScopeFor
	// values) that answered they have no access endpoints, which are not
	// asked again for the rest of the session; lease describes the
	// credentials of the last fetch (zero when it came from the public
	// list). All are touched only by the runConnect goroutine (see access.go).
	accessFront       string
	accessAzureSNI    bool
	accessUnsupported []string
	lease             accessLease
	// accessOutcome is how the access path went for the latest fetch (an
	// access_outcome token, see access_outcome.go); empty until the fetch
	// decided it. exchange is that fetch's access exchange: its time budget,
	// the fronts it asked and its first failure. Both are touched only by
	// the runConnect goroutine.
	accessOutcome string
	exchange      accessExchange
	// publicFallback is the public list the discovery race returned when
	// per-user access then succeeded: the candidates tried after the leased
	// ones fail (see runPublicFallback). Nil when no race ran.
	publicFallback *discovery.Fetch
	// publicEndpoints is each relay's public endpoint from the public lists
	// this connection fetched, kept across recoveries: the fallback for a
	// relay an access answer names by IPv6 (see family.go). Touched only by
	// the runConnect goroutine.
	publicEndpoints map[string]relayEndpoint
	// handledNetEpoch is the network epoch the supervisor has accounted for.
	// Touched only by the runConnect goroutine.
	handledNetEpoch uint64
	// punchBreaker damps punch recovery per relay (see punchbreaker.go). Its
	// lifetime IS the reset policy: a user connect builds a fresh connection
	// and so a fresh breaker; automatic recovery re-ladders share it.
	punchBreaker punchRecoveryBreaker
	// flushBudget bounds the terminal telemetry flush (see Shutdown); zero
	// keeps the 5s default. flushCancel is set while that flush runs, so a
	// Shutdown arriving mid-flush can shorten it to its own budget instead of
	// waiting out one that captured an earlier (longer) budget. flushErr
	// stores the flush's outcome. All under the engine's mu.
	flushBudget time.Duration
	flushCancel context.CancelFunc
	flushErr    error
	// flushFrontCancel ends the dedicated telemetry front's part of that
	// flush; set and shortened together with flushCancel.
	flushFrontCancel context.CancelFunc
}

// candidateResult owns one connect-ladder candidate's live resources and the
// measurements that feed connection_succeeded. teardown releases the resources
// in the pinned order and is idempotent.
type candidateResult struct {
	relay brokerapi.RelayDescriptor
	// accessTransport is the client-to-relay path, distinct from the relay's
	// registration transport. frontID is set only for relay-local WSS fallback.
	accessTransport string
	frontID         string
	ctx             context.Context
	cancel          context.CancelFunc
	// run is the live tunnel run from the TunnelRuntime seam; runDone is its
	// single exit report (run.Done() captured once). stopGrace is the graceful
	// budget teardown passes to run.Stop, pinned when the run starts.
	healthDone <-chan struct{}
	mobileRun  MobileTunnelRun
	reporter   *RunTelemetry
	run        TunnelRun
	runDone    <-chan error
	stopGrace  time.Duration
	torndown   bool
	punch      *PunchPath // live punched path, nil when using the hub

	// dialer is the run's own way into the tunnel, set only for the runs of a
	// SpecRuntime (see tunnelspec.go). When set, nothing listens on proxyPort:
	// readiness, the start-up probe and the health loop go through it.
	dialer TunnelDialer

	// fakeIPCache is the fake-IP cache the live run opened ("" when none),
	// and fakeIPBlock the block it answers from; teardown records a clean
	// close of that run (see beginFakeIPRun).
	fakeIPCache string
	fakeIPBlock int
	// Held before any cache/state access, through Stop and clean-close recording,
	// including a real-DNS retry or a run with LAN/country bypass enabled.
	fakeIPLock *os.File

	// The WSS adapter remains alive until the tunnel run has been stopped.
	// Its separate context preserves that teardown order.
	wssBridge    wssBridge
	wssDone      chan struct{}
	wssCancel    context.CancelFunc
	transportErr chan error
	proxyPort    int
	tcpMS        int64
	hasTCPMS     bool
	transportMS  int64
	startMS      int64
	probeMS      int64
	attempt      int64 // 1-based index in the ladder that produced it
	// brokerIndex is where this relay sat in the broker's order before client
	// ranking reordered the ladder; -1 until ladderOrder.annotate stamps it, so
	// an unannotated result never claims it was the broker's first choice.
	brokerIndex int64
	// rankProbeMS is the ranker's measured TCP latency, nil when this relay was
	// not probed or its probe failed.
	rankProbeMS *int64
	// netEpoch is the network epoch when this candidate's attempt began —
	// before any of its sockets existed. promote adopts it as the session's
	// baseline, so an epoch that lands anywhere between the first dial and
	// promote still retires (or health-checks) the fresh session instead of
	// being absorbed: the transport may be bound to the network that just
	// died.
	netEpoch uint64
}

// localCandidateError marks failures independent of the selected relay path:
// config generation, temp state, sing-box startup/early exit, and local inbound
// readiness. Retrying a relay or minting a ticket cannot repair them.
type localCandidateError struct {
	stage string
	err   error
}

func (e *localCandidateError) Error() string { return e.err.Error() }
func (e *localCandidateError) Unwrap() error { return e.err }

func markLocalCandidateError(stage string, err error) error {
	if err == nil {
		err = errors.New("local VPN setup failed")
	}
	return &localCandidateError{stage: stage, err: err}
}

func localCandidateErrorStage(err error) (string, bool) {
	var localErr *localCandidateError
	if !errors.As(err, &localErr) {
		return "", false
	}
	return localErr.stage, true
}

// teardown releases a candidate's resources in the pinned order: cancel the
// candidate context, stop the tunnel run (Stop blocks until the core has
// exited or the forced-stop budget expires), close the punched path (only
// after that — the bridge must not close while sing-box could still read it).
// The runtime owns the config's lifetime. Safe to call more than once and on
// nil.
func (c *candidateResult) teardown() {
	if c == nil || c.torndown {
		return
	}
	c.torndown = true
	if c.cancel != nil {
		c.cancel()
	}
	if c.healthDone != nil {
		<-c.healthDone
	}
	stopErr := c.stopRun()
	if lock := c.fakeIPLock; lock != nil {
		c.fakeIPLock = nil
		if stopErr == nil {
			_ = lock.Close()
		} else {
			// A failed Stop can leave the runtime alive. Retain ownership until
			// its exit is confirmed, even though this candidate is retired.
			run, done, cache, block := c.run, c.runDone, c.fakeIPCache, c.fakeIPBlock
			go func() {
				for range done {
				}
				recordFakeIPClose(run, cache, block)
				_ = lock.Close()
			}()
		}
	}
	c.reporter.retire()
	if c.punch != nil {
		_ = c.punch.Close()
	}
	if c.wssBridge != nil {
		if c.wssCancel != nil {
			c.wssCancel()
		}
		_ = c.wssBridge.Close()
	}
	if c.wssDone != nil {
		<-c.wssDone
	}
}

// stopRun stops the live tunnel run, and records a clean close of the fake-IP
// cache when the run reports one; anything else leaves the cache's run state
// "not closed", so the next run moves to another block.
func (c *candidateResult) stopRun() error {
	if c.run == nil {
		return nil
	}
	if err := c.run.Stop(c.stopGrace); err != nil {
		return err
	}
	recordFakeIPClose(c.run, c.fakeIPCache, c.fakeIPBlock)
	return nil
}

func recordFakeIPClose(run TunnelRun, cache string, block int) {
	if cache != "" {
		if reporter, ok := run.(CleanExitReporter); ok && reporter.ExitedCleanly() {
			_ = endFakeIPRun(cache, block)
		}
	}
}

// Engine is the connection engine. The platform hooks (Sink, Persistence,
// OSProxy, Elevation) and options must be assigned before
// Start or the first Connect; the engine never mutates them. The capture mode
// is the one setting a host may change later, through SetMode (see mode.go),
// which the TUI's Settings toggle uses.
type Engine struct {
	// Mobile selects the supported mobile host contract; nil keeps desktop defaults.
	Mobile *MobileHost

	// RelayDetails gives a non-mobile host the relay-level state mobile hosts
	// always receive: State.Details is populated, and recents pin the exact
	// relay (RelayID, RelayName) and deduplicate per relay rather than per
	// country. The desktop GUI sets it to drive the app UI it shares with
	// mobile; the terminal client leaves it off.
	RelayDetails bool

	// Sink receives the engine's typed state and log events. A nil Sink drops
	// them (headless drivers that only poll State).
	Sink EventSink

	// Persistence stores recents and the crash-recovery proxy snapshot. Nil
	// disables persistence.
	Persistence Persistence

	// Key is the installation's identity key (ADR-006). With a key the engine
	// asks the broker for per-user relay credentials before connecting and
	// renews them while connected; without one (or against a broker that
	// does not issue them) it uses the public relay list. Mobile hosts set
	// MobileHost.Key instead.
	Key InstallationKey

	// OSProxy points the OS system proxy at the tunnel while connected. Nil
	// behaves like an unsupported platform.
	OSProxy OSProxy

	// OSDNS points the OS resolver at the tunnel's DNS address while a TUN
	// session is connected. Nil leaves the resolver configuration alone.
	OSDNS OSDNS

	// Elevation acquires TUN privileges; unused in proxy mode (see Prepare).
	Elevation Elevation

	// TunnelMTU overrides the generated TUN inbound's MTU. Zero keeps the
	// sing-box config default. Proxy mode has no TUN device and ignores it.
	TunnelMTU int

	// FakeIPCachePath opts desktop/CLI TUN runs into relay-side resolution.
	// The host supplies a stable path in private storage. sing-box owns the
	// hostname/address cache. The engine holds path + ".lock" for the entire
	// TUN run and rejects a concurrent owner before accessing the cache or
	// state, including when bypass uses real DNS. It keeps a run-state
	// file beside it (path + ".run") and, after a run that did not close the
	// cache cleanly, starts the next one on another address block with an
	// empty cache (see beginFakeIPRun); a run that cannot start with the
	// cache retries once with DNS through the tunnel.
	FakeIPCachePath string

	// SingBoxPath overrides the sing-box binary path (defaults to "sing-box"
	// resolved via PATH). Packaging points this at the bundled binary.
	SingBoxPath string

	// SingBoxStopsOnStdinClose declares that the binary at SingBoxPath speaks
	// the bundled runtime's stdin-close stop protocol
	// (client.StopOnStdinCloseFlag): hosts that self-exec the bundled runtime
	// set it. It is the graceful-stop channel that works on Windows, where no
	// interrupt can reach the child, and on every platform it lets a tunnel
	// child orphaned by a crashed host unwind its own routes and DNS. Leave
	// false for an external sing-box binary — it does not know the flag and
	// would refuse to start.
	SingBoxStopsOnStdinClose bool

	// Platform identifies this host on every broker request the engine makes
	// (relay-list fetches, WSS session tickets, telemetry). Empty means
	// PlatformDesktop: the desktop app predates the field and its wire
	// behavior must stay unchanged.
	Platform brokerapi.Platform

	// PunchEnabled attempts a direct NAT-punched path to punch-capable
	// relays before falling back to the relay hub's data plane. PunchURL
	// overrides the hub punch coordinator base URL (else the relay's
	// advertised punch_endpoint is used). PunchInsecure skips TLS
	// verification of the hub's self-signed punch coordination endpoint
	// (relay hubs on bare IPs cannot get a CA cert); it defaults to false,
	// so a host opts out of hub TLS verification deliberately — see
	// punchHTTPClient for why that stays safe.
	PunchEnabled  bool
	PunchURL      string
	PunchInsecure bool

	// PunchEstablisher is the host's punch implementation (in this repository
	// the root module's internal/enginepunch, whose Establish the desktop
	// and terminal hosts assign here). Nil disables punching regardless of
	// PunchEnabled — the engine takes the hub path and records punch_skipped
	// (reason no_establisher) for punch-capable relays — so a host without a
	// QUIC punch transport still runs the full ladder.
	PunchEstablisher PunchEstablisher

	// TunnelRuntime executes the tunnel core for each connect-ladder
	// candidate (ADR-003 A1). Nil selects the subprocess default, shaped by
	// SingBoxPath and SingBoxStopsOnStdinClose; the mobile binding injects
	// its in-process libbox runtime here. A runtime that also implements
	// SpecRuntime runs a core other than sing-box: it is handed a TunnelSpec
	// instead of a sing-box config, and the host carries traffic through
	// DialTunnel (see tunnelspec.go).
	TunnelRuntime TunnelRuntime

	// TelemetryOutboxDirectory, when set, gives the engine's telemetry the
	// durable on-disk outbox (clienttelemetry.Outbox, ADR-003 A3): events a
	// session could not flush — a killed process, an expired Shutdown budget
	// — are uploaded by the next session instead of dying with the process.
	// The engine creates the directory when it first opens the outbox, and
	// owns the outbox it opened: it holds the outbox's file lock from the
	// first session that records an event until Stop, so the next engine on
	// the same directory, in this process or a later one, finds the queue.
	// A host that ends an engine without Stop keeps the lock until the
	// process exits. Hosts that leave this empty (desktop, the TUI) keep the
	// in-memory queue their single foreground sessions have always had; a
	// mobile host lends its own outbox instead (MobileHost.Outbox).
	// Assign before Start or the first Connect.
	TelemetryOutboxDirectory string

	// ClientIDDirectory, when set, is where the engine keeps the
	// installation's client ID (the file client-id, created on first use), in
	// place of os.UserConfigDir()/openrung. A host sets it when its process
	// has no user configuration directory, or when it runs inside another
	// application and keeps its files in a directory of its own; without it
	// such a host reports a new ID in every process. A mobile host supplies
	// the ID itself (MobileHost.InstallID) and must leave this empty. Assign
	// before Start or the first Connect.
	ClientIDDirectory string

	// TelemetryDisabled turns the engine's telemetry off. No telemetry
	// session is begun, so no event is recorded, queued or uploaded and no
	// heartbeat is sent; the outbox in TelemetryOutboxDirectory is not
	// opened and its directory is not created; the public-address lookup that labels events with a location
	// is not made; a connect reads or creates no client ID; and discovery
	// and WSS ticket requests carry no client or session identifier.
	// Connecting, failover and per-user access are unaffected. Assign before
	// Start or the first Connect.
	TelemetryDisabled bool

	// SocketProtector keeps the engine's own physical-network sockets out of
	// the host's device-wide tunnel capture (ADR-003 A2): the Android adapter
	// implements Protect with VpnService.protect(fd); hosts that own their
	// sockets by other means (PacketTunnel) and desktop/TUI leave it nil,
	// which keeps every network construction byte-identical to before the
	// seam. See sockets.go for exactly which sockets it covers — and which
	// (through-tunnel probes) it deliberately never touches. Assign before
	// Start or the first Connect, like every other hook; once the engine is
	// running, replace it only through SetSocketProtector (a VpnService
	// recreate), never by writing this field — engine goroutines read the
	// live protector concurrently.
	SocketProtector wsscore.SocketProtector

	// protectedHTTP caches the protector-derived HTTP clients (see
	// sockets.go), rebuilt when the protector changes.
	protectedHTTP protectedHTTPClients

	// outbox is the persistent outbox this engine opened (nil when
	// TelemetryOutboxDirectory is unset, before the first session, after
	// Stop, or when the open failed). Every session's manager attaches to
	// it, so the cross-process file lock is taken once and held until Stop
	// releases it. outboxMu guards the field.
	outboxMu sync.Mutex
	outbox   *clienttelemetry.Outbox

	// connectMu serializes the Connect/Disconnect mutation surface. Hosts may
	// dispatch every call on its own goroutine (the desktop webview bridge
	// does), so without this two overlapping Connects could both pass
	// teardownExisting and orphan a live connection whose supervisor keeps a
	// tunnel alive forever. mu still guards the finer-grained fields;
	// connectMu only orders whole connect/disconnect operations.
	connectMu sync.Mutex

	mu        sync.Mutex
	core      coreState
	sessionID string
	conn      *connection
	// mode is the capture mode (see mode.go). Its zero value is ModeProxy, so
	// a host that never calls SetMode keeps the pre-B3 behavior.
	mode Mode
	// splitTunnel is the desktop hosts' split-tunnel input (see
	// splittunnel.go); nil means off.
	splitTunnel *client.SplitTunnelRules

	directory *directoryCache

	// diagnostics is the bounded, redacted-on-export record of recent broker
	// requests and engine events behind Diagnostics (see diagnostics.go).
	diagnostics diagnosticLog

	// netMu guards the platform network-signal tracker (see network.go):
	// the baseline-absorbed last observation and the epoch counter.
	netMu        sync.Mutex
	netBaselined bool
	netLast      NetworkState
	netEpoch     uint64

	// pauseMu guards resumedCh: nil while running, non-nil while paused
	// (closed by Resume). See lifecycle.go.
	pauseMu     sync.Mutex
	resumedCh   chan struct{}
	resumeEpoch uint64 // advances on an actual Resume; renews mobile outage budgets

	// protectorMu guards the mid-life protector replacement and the
	// host-supplied DNS servers (see SetSocketProtector / SetDNSServers) —
	// engine goroutines read them while adapters update them from platform
	// callbacks.
	protectorMu       sync.Mutex
	protectorReplaced bool
	protectorOverride wsscore.SocketProtector
	dnsServers        []string

	// accessMu guards the cached broker access token (see access.go). It is
	// process-local on purpose: the token is a bearer credential and is never
	// persisted; a restart authenticates again. accessTokenScope names the
	// broker that issued it (see accessTokenScopeFor), and the token is only
	// ever presented to that broker.
	accessMu          sync.Mutex
	accessToken       string
	accessTokenExpiry time.Time
	accessTokenScope  string

	// proxyPortMu pins only a successfully resolved endpoint for this process.
	// A transient resolution failure remains retryable on the next call.
	// Persistence carries automatic selections across launches.
	proxyPortMu   sync.Mutex
	proxyPort     int
	proxyPortWarn error

	// telemetryFront is tried before the discovery front for every telemetry
	// upload (see setTelemetryFronts). It belongs to the engine rather than to
	// a session so that a failure is remembered across reconnects. Nil, as in
	// an Engine made without New, means there is none.
	telemetryFront *clienttelemetry.DedicatedFront

	// Test seams (nil means the production implementation). They mirror the
	// platform-hook injection pattern above so ladder tests need no network,
	// no broker, and no sing-box binary (the tunnel itself is faked through
	// the exported TunnelRuntime seam).
	probeTunnel          func(ctx context.Context, proxyPort int) (int64, error)
	healthProbe          func(ctx context.Context, proxyPort int) error
	probeDialer          func(ctx context.Context, dialer TunnelDialer) (int64, error)
	healthDialer         func(ctx context.Context, dialer TunnelDialer) error
	dialRelay            func(ctx context.Context, host string, port int) (int64, error)
	ipv6Probe            func() ipv6State
	fetchRelays          func(ctx context.Context, brokerURL string, limit int, clientID, sessionID string) (discovery.Fetch, error)
	tunnelReady          func(ctx context.Context, proxyPort int) error
	requestWSSTicket     func(ctx context.Context, brokerURL string, request brokerapi.WSSTicketRequest, clientID, sessionID string) (brokerapi.WSSTicketResponse, error)
	dialWSS              func(ctx context.Context, rawURL, ticket string) (wssBridge, error)
	waitWSSRetry         func(ctx context.Context, delay time.Duration) error
	checkNetworkAlive    func(ctx context.Context, fronts []string) bool
	lookupGeo            func(ctx context.Context, httpClient *http.Client) map[string]string
	healthTick           time.Duration      // 0 means HealthProbeInterval
	suspectTick          time.Duration      // 0 means SuspectProbeInterval
	heartbeatTick        time.Duration      // 0 means the randomized heartbeat cadence
	wssTicketBudget      time.Duration      // 0 means wssTicketTotalDeadline
	punchBreakerConfig   punchBreakerConfig // zero means the mobile constants
	networkRetryDelay    time.Duration      // 0 means networkRecoveryPollInterval
	networkRecoveryLimit time.Duration      // 0 means mobileNetworkRecoveryLimit
	physicalLivenessURLs []string           // nil means the fixed neutral mobile endpoints (per-engine test seam)
	tunnelReadyLimit     time.Duration      // 0 means TunnelReadyTimeout
	leaseClock           func() time.Time   // nil means the wall clock (lease renewal and token expiry)
	leaseTimer           func(time.Duration) <-chan time.Time
	accessBudget         time.Duration                         // 0 means accessBudget (the constant)
	accessTryTimeout     time.Duration                         // 0 means accessTryTimeout (the constant)
	accessFrontsFor      func(first accessFront) []accessFront // nil means accessFailoverFronts
}

func (s *Engine) tunnelReadyProbe() func(context.Context, int) error {
	if s.tunnelReady != nil {
		return s.tunnelReady
	}
	if s.tunMode() {
		return tunInterfaceReady
	}
	return loopbackReady
}

// candidateStopGrace is the graceful-stop budget a candidate's teardown
// passes to TunnelRun.Stop. A TUN candidate holds a device plus the routes
// and DNS settings that go with it, so it gets the longer grace to unwind
// them on the stop request; hard killing it would leave the host's routing
// table pointing at a gone interface.
func (s *Engine) candidateStopGrace() time.Duration {
	if s.tunMode() {
		return TUNKillGrace
	}
	return LadderKillGrace
}

func (s *Engine) tunnelProber() func(context.Context, int) (int64, error) {
	if s.probeTunnel != nil {
		return s.probeTunnel
	}
	if s.tunMode() {
		return verifyInternetViaTUN
	}
	return verifyInternetViaProxy
}

func (s *Engine) healthProber() func(context.Context, int) error {
	if s.healthProbe != nil {
		return s.healthProbe
	}
	if s.tunMode() {
		return healthSweepViaTUN
	}
	return healthSweepViaProxy
}

// dialerProber and dialerHealthProber are tunnelProber and healthProber for a
// run that exposes a TunnelDialer: the same requests, sent through the dialer
// instead of a loopback proxy port.
func (s *Engine) dialerProber() func(context.Context, TunnelDialer) (int64, error) {
	if s.probeDialer != nil {
		return s.probeDialer
	}
	return verifyInternetViaDialer
}

func (s *Engine) dialerHealthProber() func(context.Context, TunnelDialer) error {
	if s.healthDialer != nil {
		return s.healthDialer
	}
	return healthSweepViaDialer
}

// geoResolver resolves the lookupGeo seam (named apart from the geoLookup
// handle type in helpers.go, which tracks one in-flight lookup).
func (s *Engine) geoResolver() func(context.Context, *http.Client) map[string]string {
	if s.lookupGeo != nil {
		return s.lookupGeo
	}
	return defaultGeoLookup
}

func (s *Engine) relayDialer() func(context.Context, string, int) (int64, error) {
	if s.dialRelay != nil {
		return s.dialRelay
	}
	dialer := s.protectedNetDialer(RelayTCPTimeout)
	return func(ctx context.Context, host string, port int) (int64, error) {
		return relayTCPReachable(ctx, host, port, dialer)
	}
}

func (s *Engine) relayFetcher() func(context.Context, string, int, string, string) (discovery.Fetch, error) {
	if s.fetchRelays != nil {
		return s.fetchRelays
	}
	return func(ctx context.Context, brokerURL string, limit int, clientID, sessionID string) (discovery.Fetch, error) {
		return discovery.FirstReachable(ctx, brokerapi.BrokerCandidates(brokerURL), discovery.Options{
			Limit:           limit,
			ClientID:        clientID,
			SessionID:       sessionID,
			Platform:        s.telemetryPlatform(),
			AppVersion:      s.appVersion(),
			PlatformVersion: s.platformVersion(),
			HTTPClient:      s.tracedBrokerClient(),
		})
	}
}

// telemetryPlatform resolves the platform identity for the engine's broker
// requests. Empty defaults to PlatformDesktop (see the Platform field).
func (s *Engine) telemetryPlatform() brokerapi.Platform {
	if s.Platform == "" {
		return brokerapi.PlatformDesktop
	}
	return s.Platform
}

// notify hands a typed Notice to the sink when it implements NoticeSink. The
// desktop sink predates notices and keeps receiving only state and log events;
// every notice is also described by a log line, so no host loses information.
func (s *Engine) notify(notice Notice) {
	if sink, ok := s.Sink.(NoticeSink); ok {
		sink.Notice(notice)
	}
}

func New() *Engine {
	return &Engine{
		core:         coreState{status: StatusDisconnected},
		directory:    newDirectoryCache(),
		PunchEnabled: true,

		telemetryFront: clienttelemetry.NewDedicatedFront(brokerapi.TelemetryFrontURL),
	}
}

// Start runs crash recovery and loads persisted recents. It emits nothing;
// the host reads State() afterwards to publish the initial snapshot, exactly
// like the pre-extraction desktop startup did.
func (s *Engine) Start() {
	if s.Persistence != nil {
		// Crash recovery: a leftover proxy snapshot means a prior session died
		// without restoring the OS proxy. Undo it before doing anything else.
		if !s.restoreLeftoverSnapshot() {
			s.appendLog("could not restore the saved system proxy or DNS settings; will retry on next launch")
		}
		recents := s.Persistence.LoadRecents()
		s.mu.Lock()
		s.core.recents = recents
		s.mu.Unlock()
	}
}

// restoreLeftoverSnapshot restores a snapshot that an earlier session
// persisted and never restored, and reports whether none is left. The slot
// holds whichever setting that session pointed at the tunnel (the OS proxy,
// or OS DNS in TUN mode), so it goes to both hooks; each restores its own part
// and leaves the rest alone. The snapshot is cleared only once every hook
// succeeded.
func (s *Engine) restoreLeftoverSnapshot() bool {
	if s.Persistence == nil {
		return true
	}
	snap, ok := s.Persistence.LoadProxySnapshot()
	if !ok {
		return true
	}
	restored := s.OSProxy != nil || s.OSDNS != nil
	if s.OSProxy != nil && s.OSProxy.Restore(snap) != nil {
		restored = false
	}
	if s.OSDNS != nil && s.OSDNS.Restore(snap) != nil {
		restored = false
	}
	if restored {
		_ = s.Persistence.ClearProxySnapshot()
	}
	return restored
}

// Stop tears down any live tunnel so the OS proxy is restored on quit. It is
// Shutdown with the engine's default flush budget, its outcome dropped — a
// desktop quit has no one left to tell — followed by the release of the
// telemetry outbox this engine opened in TelemetryOutboxDirectory, so that
// another engine on the same directory can take the queue over without
// waiting for this process to exit. Events that did not flush stay in the
// file. An engine connected again after Stop opens the outbox again. Held
// under connectMu like Connect/Disconnect so a connect racing app-quit can't
// slip a new connection in behind the teardown, or open the outbox between
// the teardown and the release.
func (s *Engine) Stop() {
	s.connectMu.Lock()
	defer s.connectMu.Unlock()
	_ = s.shutdownLocked(0)
	s.releaseTelemetryOutbox()
}

// Prepare mirrors the mobile bridge's OS-consent step: proxy mode needs no OS
// consent, while TUN mode performs the elevation handshake through the
// Elevation hook. The connect flow runs the same step itself, so a host that
// never calls Prepare is still gated.
func (s *Engine) Prepare() (bool, error) {
	return s.prepare(context.Background())
}

// Connect starts (or switches) the tunnel. targetRelayID takes precedence over
// targetCountry; empty strings stand in for the contract's nulls. It resolves
// once the start has been dispatched — completion is reported via events.
func (s *Engine) Connect(brokerURL, targetCountry, targetRelayID string) error {
	return s.ConnectTarget(brokerURL, RelayTarget{Country: targetCountry, RelayID: targetRelayID})
}

// ConnectTarget is Connect with the full RelayTarget surface: the TUI and the
// headless CLI driver target by label too (-relay-label may name several
// relays), which the contract-shaped Connect signature cannot express.
//
// connectMu serializes the whole teardown-then-install so two overlapping
// Connect calls can never both tear down the old connection and then race to
// install, which would orphan a live connection with no way to cancel it.
func (s *Engine) ConnectTarget(brokerURL string, target RelayTarget) error {
	s.connectMu.Lock()
	defer s.connectMu.Unlock()

	s.teardownExisting()

	ctx, cancel := context.WithCancel(context.Background())
	conn := &connection{cancel: cancel, done: make(chan struct{}), netNotify: make(chan struct{}, 1), suspect: make(chan struct{}, 1)}
	conn.punchBreaker.config = s.punchBreakerConfig
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()

	s.setStatus(StatusPreparing, keepLabel, clearError)
	go s.runConnect(ctx, conn, brokerURL, target)
	return nil
}

func (s *Engine) Disconnect() error {
	s.connectMu.Lock()
	defer s.connectMu.Unlock()

	s.mu.Lock()
	conn := s.conn
	if conn == nil {
		s.mu.Unlock()
		return nil
	}
	conn.disconnecting = true
	// Check finalized and write DISCONNECTING under the SAME lock the finalizer
	// uses for its terminal write: if the flow already claimed the terminal
	// status, skip; otherwise our transient write is ordered before it, so a
	// self-terminating flow racing this Disconnect can never leave the UI stuck
	// on DISCONNECTING.
	if !conn.finalized {
		s.emitStatusLocked(StatusDisconnecting, keepLabel, keepError)
	}
	s.mu.Unlock()

	conn.cancel() // runConnect's supervisor finalizes state + proxy restore
	return nil
}

// State returns the current engine state.
func (s *Engine) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stateLocked()
}

// ConnectionInfo describes the live tunnel's access path for host status UIs:
// which relay carries the session, over which access transport, and where the
// local mixed inbound listens. State stays the contract's NativeVpnState shape;
// this is the host-facing detail view beside it.
type ConnectionInfo struct {
	Relay     brokerapi.RelayDescriptor
	Transport string // brokerapi.TransportDirect, "punch", or "wss"
	FrontID   string // set only on the relay-local WSS fallback path
	ProxyPort int    // 0 in TUN mode and with a SpecRuntime, which bind no local inbound
}

// ActiveConnectionInfo returns the promoted candidate's path details, or false
// while no candidate is live (idle, mid-ladder, or a recovery gap).
func (s *Engine) ActiveConnectionInfo() (ConnectionInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil || s.conn.active == nil {
		return ConnectionInfo{}, false
	}
	active := s.conn.active
	return ConnectionInfo{
		Relay:     active.relay,
		Transport: active.accessTransport,
		FrontID:   active.frontID,
		ProxyPort: active.proxyPort,
	}, true
}

// SessionID returns the live telemetry session id, or "" when idle.
func (s *Engine) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// tunnelReadyPollInterval is how often awaitTunnelReady dials the mixed inbound
// while waiting for sing-box to bind it.
const tunnelReadyPollInterval = 25 * time.Millisecond

// awaitTunnelReady blocks until the mixed inbound on 127.0.0.1:port accepts a
// loopback connection (sing-box came up), the run exits (crash — a bad
// config or a bind failure), or TunnelReadyTimeout elapses. It returns
// the real start-to-ready duration for tunnel_start_ms. On the ready path it
// does NOT consume runDone, so the supervisor still owns the live run's exit
// report.
//
// A run that exposes a TunnelDialer has no listener to wait for: it is ready
// once it has started, and only an exit already reported decides it here.
// Whether it carries traffic is the start-up probe's question.
func (s *Engine) awaitTunnelReady(ctx context.Context, res *candidateResult, port int) (int64, error) {
	started := time.Now()
	if res.mobileRun != nil {
		return s.awaitMobileReady(ctx, res)
	}
	if res.dialer != nil {
		select {
		case runErr := <-res.runDone:
			if runErr == nil {
				runErr = errors.New("tunnel core exited")
			}
			return 0, runErr
		case transportErr := <-res.transportErr:
			if transportErr == nil {
				transportErr = errors.New("WSS access transport stopped")
			}
			return 0, transportErr
		case <-ctx.Done():
			return 0, ctx.Err()
		default:
			return time.Since(started).Milliseconds(), nil
		}
	}
	deadline := started.Add(s.readyLimit())
	ticker := time.NewTicker(tunnelReadyPollInterval)
	defer ticker.Stop()
	for {
		select {
		case runErr := <-res.runDone:
			if runErr == nil {
				runErr = errors.New("sing-box exited")
			}
			return 0, runErr
		case transportErr := <-res.transportErr:
			if transportErr == nil {
				transportErr = errors.New("WSS access transport stopped")
			}
			return 0, transportErr
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
			if s.tunnelReadyProbe()(ctx, port) == nil {
				return time.Since(started).Milliseconds(), nil
			}
			if time.Now().After(deadline) {
				return 0, errors.New("tunnel did not become ready in time")
			}
		}
	}
}

// readyLimit bounds how long a candidate has to come up. TUN mode gets the
// longer window: its readiness waits for sing-box to install routes, not just
// to bind a socket (see tunInterfaceReady).
func (s *Engine) readyLimit() time.Duration {
	if s.tunnelReadyLimit > 0 {
		return s.tunnelReadyLimit
	}
	if s.tunMode() {
		return TUNTunnelReadyTimeout
	}
	return TunnelReadyTimeout
}

// loopbackReady dials the mixed inbound once to confirm sing-box is accepting
// connections. The connection is closed immediately; sing-box treats it as a
// client that connected and went away.
func loopbackReady(ctx context.Context, port int) error {
	dialer := net.Dialer{Timeout: InternetProbeRequestTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return conn.Close()
}

// runConnect is the connect flow — fetch, filter, candidate ladder, promote,
// then mid-session supervision — finalized exactly once on exit. The ladder
// semantics are ported from the mobile OpenRungVpnService.connect /
// connectFirstAvailable (the contract's reference implementation).
func (s *Engine) runConnect(ctx context.Context, conn *connection, brokerURL string, target RelayTarget) {
	defer close(conn.done)
	// Cancel the connect context on every exit — including a terminal failure,
	// which neither Disconnect nor teardownExisting reaches — so the heartbeat
	// loop goroutine (bound to this ctx) never outlives the session.
	defer conn.cancel()
	stage, err := s.connectFlow(ctx, conn, brokerURL, target)
	if s.Mobile != nil {
		conn.cancel()
		if conn.heartbeatDone != nil {
			<-conn.heartbeatDone
		}
	}
	s.finalizeConn(conn, stage, err)
}

// connectFlow runs the connect phases and returns ("", nil) on a clean end (a
// user disconnect or shutdown, at any phase) or the terminal (stage, error).
func (s *Engine) connectFlow(ctx context.Context, conn *connection, brokerURL string, target RelayTarget) (string, error) {
	conn.discoveryPrimary = brokerURL
	// OS consent while the state machine is still PREPARING, before a telemetry
	// session exists: a refused elevation is a local precondition, not a
	// connection attempt, and nothing has been dialed yet.
	if err := s.validateMobile(); err != nil {
		return "mobile_config", err
	}
	if err := s.validateTunnelRuntime(); err != nil {
		return "tunnel_runtime", err
	}
	if ok, err := s.prepare(ctx); err != nil {
		return "elevation", err
	} else if !ok {
		return "elevation", errors.New("TUN mode was not permitted")
	}

	if s.Mobile == nil {
		s.setStatus(StatusConnecting, keepLabel, clearError)
	}

	mgr := s.newManager(brokerURL)
	conn.mgr = mgr
	if mgr != nil {
		if session, err := mgr.BeginSession(); err == nil && session != nil {
			s.mu.Lock()
			s.sessionID = session.ID
			s.mu.Unlock()
		}
		mgr.Record("connection_attempted", "", nil, nil)
		// Concurrent with the broker fetch and ranking; abandoned (never
		// waited for) at the ladder and finalize boundaries below.
		conn.geo = attachGeoAttributes(mgr, s.geoHTTPClient(), s.geoResolver())
	}

	if s.Mobile != nil {
		s.setStatus(StatusConnecting, keepLabel, clearError)
	}

	// TUN mode binds no local port, and neither does a SpecRuntime, so they
	// neither resolve nor reserve the stable endpoint; port stays 0 and every
	// downstream user of it is mode-aware.
	port := 0
	if s.reservesProxyPort() {
		resolved, err := s.LocalProxyPort()
		if err != nil {
			return "proxy_port", err
		}
		if err := EnsureProxyPortAvailable(resolved); err != nil {
			return "proxy_port", err
		}
		port = resolved
	}

	fetch, fetchMS, err := s.fetchCandidates(ctx, conn, brokerURL, target)
	if err != nil {
		if ctx.Err() != nil {
			return "", nil
		}
		if errors.Is(err, ErrAccessDisabled) {
			return "access_denied", err
		}
		return "broker_fetch", err
	}

	cands, stage, err := s.candidatesFor(fetch.Response, target)
	if err != nil {
		return stage, err
	}
	cands = s.adaptToAddressFamily(conn, cands)
	order := s.rankLadder(ctx, cands, target)
	ladder := order.candidates()
	s.mu.Lock()
	conn.candidates = ladder
	conn.brokerURL = fetch.BrokerURL
	s.mu.Unlock()

	// Discovery and ranking can take long enough for another process to claim
	// the bind-and-close checked port. Recheck immediately before the ladder so
	// a local collision is not recorded against every relay candidate.
	if err := ctx.Err(); err != nil {
		return "", nil
	}
	if s.reservesProxyPort() {
		if err := EnsureProxyPortAvailable(port); err != nil {
			return "proxy_port", err
		}
	}
	// Telemetry must never delay connecting: an unfinished geo lookup is
	// cancelled here, not waited for. A TUN candidate installs routes as it
	// is tried (readiness waits for them), so from the first dial on a
	// still-running lookup could ride the tunnel and report the relay's geo,
	// not the client's; a result that already arrived is pre-tunnel and kept.
	conn.geo.abandon()
	res, err := s.runLadder(ctx, conn, ladder, port)
	if err != nil {
		if fallback, fallbackOrder, ok, fallbackErr := s.runPublicFallback(ctx, conn, brokerURL, target, ladder, port, "", err); ok {
			res, order, err = fallback, fallbackOrder, fallbackErr
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", nil
		}
		return "relay_connect", err
	}
	order.annotate(res)
	// The OS proxy is pointed at the tunnel only once a candidate is proven, so
	// a fully failing ladder never blackholes the user's traffic — it falls
	// back to the normal network instead (contract: availability over leak).
	if !s.promote(ctx, conn, res, fetchMS, true) {
		return "", nil // user disconnected as the winner came up
	}

	return s.supervise(ctx, conn, res, port, target)
}

// fetchCandidates fetches the relay list, using the full directory page size
// for targeted connects so the target is present (the default page may miss
// it), like the mobile client. Returns the fetch duration for broker_fetch_ms.
func (s *Engine) fetchCandidates(ctx context.Context, conn *connection, brokerURL string, target RelayTarget) (discovery.Fetch, int64, error) {
	displayURL := brokerapi.BrokerCandidates(brokerURL).URLs[0]
	s.appendLog(fmt.Sprintf("fetching relays from %s", displayURL))

	limit := RelayLimit
	if target.Targeted() {
		limit = DirectoryRelayLimit
	}
	started := time.Now()
	// Per-user access (access.go) starts at the front a discovery race
	// already proved reachable: a recovery starts at the pinned front without
	// racing, while a first connect races the public list as before and then
	// starts at the winner. From there the exchange fails over to the other
	// fronts of the same broker, inside one time budget for the whole fetch.
	// The public answer stays the fallback either way.
	conn.lease = accessLease{}
	conn.publicFallback = nil
	conn.accessOutcome = ""
	conn.exchange = accessExchange{remaining: s.accessBudgetLimit()}
	wantAccess := s.accessWanted(target)
	if !wantAccess {
		if s.installationKey() == nil {
			conn.accessOutcome = accessOutcomeNoKey
		} else {
			conn.accessOutcome = accessOutcomeNotRequested
		}
	}
	pinned := accessFront{url: conn.accessFront, azureSNI: conn.accessAzureSNI}
	if wantAccess && pinned.url != "" && !conn.accessUnsupportedAt(pinned) {
		fetch, ok, err := s.fetchAccess(ctx, conn, pinned, target)
		if err != nil {
			return discovery.Fetch{}, 0, err
		}
		if ok {
			return fetch, time.Since(started).Milliseconds(), nil
		}
	}
	fetch, err := s.relayFetcher()(ctx, brokerURL, limit, managerClientID(conn.mgr), s.SessionID())
	if err != nil {
		s.noteDiagnostic("relay list fetch failed after %s: %v", time.Since(started).Round(time.Millisecond), err)
		if brokerapi.ClockSkewSuspected(err) {
			s.reportClockSkew()
		}
		return discovery.Fetch{}, 0, err
	}
	s.diagnostics.learnRelays(fetch.Response.Relays)
	s.noteDiagnostic("relay list (%d relays) from %s after %s", len(fetch.Response.Relays), fetch.BrokerURL, time.Since(started).Round(time.Millisecond))
	conn.rememberPublicEndpoints(fetch.Response)
	// All hosts follow the verified winner, including queued events and
	// recovery fetches. In-flight uploads retain their captured endpoint.
	s.setTelemetryFronts(conn.mgr, brokerURL, fetch)
	// After a recovery's pinned exchange failed, the winner is asked only if
	// that could change anything: its broker has not settled the answer (a
	// different broker than the pinned one always gets its own exchange), and
	// the winner has not been asked yet. A broker known to lack the access
	// endpoints is not asked at all.
	winner := accessFront{url: fetch.BrokerURL, azureSNI: fetch.AzureSNI}
	switch {
	case !wantAccess:
	case conn.accessUnsupportedAt(winner):
		if conn.accessOutcome == "" {
			conn.accessOutcome = accessOutcomeUnsupported
		}
	case !conn.exchange.settledFor(winner) && !conn.exchange.asked(winner):
		access, ok, err := s.fetchAccess(ctx, conn, winner, target)
		if err != nil {
			return discovery.Fetch{}, 0, err
		}
		if ok {
			conn.publicFallback = &fetch
			return access, time.Since(started).Milliseconds(), nil
		}
	}
	return fetch, time.Since(started).Milliseconds(), nil
}

// candidatesFor turns a broker response into the ordered candidate list for
// this connect's target, logging the same lines the mobile console shows.
func (s *Engine) candidatesFor(resp brokerapi.RelayListResponse, target RelayTarget) ([]brokerapi.RelayDescriptor, string, error) {
	// Distinguish "broker returned nothing" from the narrower no-match cases
	// below, so telemetry can tell them apart.
	if len(resp.Relays) == 0 {
		return nil, "relay_select", client.ErrNoRelaysAvailable
	}
	usable := usableRelays(resp)
	s.appendLog(fmt.Sprintf("broker returned %d relays; %d usable", len(resp.Relays), len(usable)))
	if len(usable) == 0 {
		return nil, "relay_select", client.ErrNoUsableRelay
	}

	cands, stage, err := FilterCandidates(usable, target)
	if err != nil {
		return nil, stage, err
	}
	switch {
	case target.identity():
		name := strings.TrimSpace(cands[0].Label)
		if name == "" {
			name = cands[0].ID
		}
		s.appendLog(fmt.Sprintf("connecting to relay %s", name))
	case strings.TrimSpace(target.Country) != "":
		s.appendLog(fmt.Sprintf("connecting to a relay in %s", strings.ToUpper(strings.TrimSpace(target.Country))))
	}
	return cands, "", nil
}

// runLadder walks the candidates in the order it is given — ladder order, which
// rankLadder decides (see ranker.go); broker order only survives where ranking
// does not apply. Each failed candidate is fully torn down before the next is
// tried: sequential by construction, since the shared loopback port cannot be
// rebound until the previous sing-box is reaped. Mirrors the mobile
// connectFirstAvailable.
func (s *Engine) runLadder(ctx context.Context, conn *connection, cands []brokerapi.RelayDescriptor, port int) (*candidateResult, error) {
	conn.wssTicketRetryUsed = false
	var lastErr error
	for i, cand := range cands {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := s.attemptCandidate(ctx, conn, cand, port, i+1)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			// A racing disconnect cancelled the attempt mid-rung; don't blame
			// the relay and don't keep trying.
			return nil, ctx.Err()
		}
		lastErr = err
		if stage, local := localCandidateErrorStage(err); local {
			s.appendLog(fmt.Sprintf("local VPN setup failed at %s: %v", stage, err))
			return nil, fmt.Errorf("local VPN setup failed: %w", err)
		}
		if !relayFailureAlreadyRecorded(err) {
			s.recordRelayAttemptFailed(conn.mgr, cand.ID, err, i+1)
		}
		s.appendLog(fmt.Sprintf("relay %s failed: %v", cand.ID, err))
	}
	// Wrap so lastError shows the mobile all-failed message while telemetry
	// still classifies on the real root cause.
	return nil, fmt.Errorf("All relay connection attempts failed. Last error: %w", lastErr)
}

// attemptCandidate always runs the legacy direct path first. Only a typed raw
// TCP or post-ready data-path failure can unlock this exact relay's signed WSS
// fronts. Local engine/configuration failures stop without requesting a ticket.
func (s *Engine) attemptCandidate(ctx context.Context, conn *connection, cand brokerapi.RelayDescriptor, port, attempt int) (*candidateResult, error) {
	directResult, directErr := s.attemptDirectCandidate(ctx, conn, cand, port, attempt)
	if directErr == nil {
		return directResult, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if _, eligible := directPathErrorStage(directErr); !eligible {
		return nil, directErr
	}
	fronts := supportedWSSFronts(cand)
	if len(fronts) == 0 {
		return nil, directErr
	}
	if s.tunMode() && s.Mobile == nil && !wssPinSupported {
		// The WSS bridge dials the CDN front from this process, and a full-device
		// TUN would capture that connection into the very tunnel the bridge
		// carries. Where the socket cannot be pinned to its interface (see
		// wsspin.go), stay on the direct failure instead of building that loop.
		s.appendLog(fmt.Sprintf("relay %s has WSS fronts, but TUN mode cannot use them on this system (the front connection would route back into the tunnel)", cand.ID))
		return nil, directErr
	}

	// The direct path is an independently meaningful relay-health signal. Record
	// it once before transport fallback; subsequent ticket/CDN/WSS failures must
	// not add another relay-health penalty.
	s.recordRelayAttemptFailed(conn.mgr, cand.ID, directErr, attempt)
	s.recordTransportFallback(conn.mgr, cand.ID, directErr)
	s.appendLog(fmt.Sprintf("direct path to relay %s failed; trying its WSS fronts", cand.ID))
	lastErr := directErr
	for _, front := range fronts {
		s.notify(Notice{
			Kind:    NoticeWSSFallback,
			RelayID: cand.ID,
			FrontID: front.ID,
			Reason:  directErr.Error(),
		})
		result, err := s.attemptWSSCandidate(ctx, conn, cand, front, port, attempt)
		if err == nil {
			return result, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if _, local := localCandidateErrorStage(err); local {
			if s.wssDialControl() != nil && isSocketProtectionFailure(err) {
				// Desktop has no protector, so the refusal is the TUN's
				// interface pin (wsspin.go): a limit of this system that every
				// front would meet, not a fault of the front. Keep the direct
				// failure and let the ladder go on, as where pinning is not
				// supported; only a refused protector stops it.
				s.appendLog(fmt.Sprintf("relay %s has WSS fronts, but the front connection could not be bound to its network interface: %v", cand.ID, err))
				return nil, markRelayFailureRecorded(directErr)
			}
			return nil, err
		}
		lastErr = err
		if _, transportFailure := wssTransportStage(err); transportFailure {
			s.recordWSSTransportFailed(conn.mgr, cand.ID, err)
		}
		s.appendLog(fmt.Sprintf("WSS front %s failed: %v", front.ID, err))
	}
	return nil, markRelayFailureRecorded(fmt.Errorf("direct path failed (%v); WSS fallback failed: %w", directErr, lastErr))
}

// attemptDirectCandidate is the existing direct/punched rung split from its
// path-independent sing-box lifecycle so WSS can reuse that lifecycle safely.
func (s *Engine) attemptDirectCandidate(ctx context.Context, conn *connection, cand brokerapi.RelayDescriptor, port, attempt int) (*candidateResult, error) {
	// Captured before the first dial: every socket this candidate will hold
	// belongs to epochs at or after this point (see candidateResult.netEpoch).
	attemptEpoch := s.networkEpoch()
	configInput := s.candidateConfigInput(cand, port)
	if s.Mobile != nil {
		var err error
		configInput, err = s.mobileConfig(ctx, configInput)
		if err != nil {
			return nil, markLocalCandidateError("config", err)
		}
	}
	s.appendLog(fmt.Sprintf("trying relay %s at %s:%d", cand.ID, cand.PublicHost, cand.PublicPort))
	s.appendLog("checking relay TCP reachability")
	tcpMS, err := s.relayDialer()(ctx, cand.PublicHost, cand.PublicPort)
	if err != nil && ctx.Err() == nil && !isSocketProtectionFailure(err) {
		// An IPv6 endpoint that does not answer is retried once on the same
		// relay's public endpoint, which accepts the same credential (see
		// family.go). The candidate then carries that endpoint everywhere —
		// config, route exclusions, telemetry — as if the answer had named it.
		// A socket the host would not protect is a local failure, not an
		// unanswered endpoint: it is reported as such, never retried.
		if endpoint, ok := conn.publicEndpointFor(cand); ok {
			s.appendLog(fmt.Sprintf("relay %s did not answer over IPv6 (%v); retrying at %s:%d", cand.ID, err, endpoint.host, endpoint.port))
			cand.PublicHost, cand.PublicPort = endpoint.host, endpoint.port
			tcpMS, err = s.relayDialer()(ctx, cand.PublicHost, cand.PublicPort)
			if err == nil {
				configInput = s.candidateConfigInput(cand, port)
				if s.Mobile != nil {
					configInput, err = s.mobileConfig(ctx, configInput)
					if err != nil {
						return nil, markLocalCandidateError("config", err)
					}
				}
			}
		}
	}
	if err != nil {
		// A socket-protection refusal is classified local inside the marker.
		return nil, markDirectPathError("tcp", err)
	}

	candCtx, cancel := context.WithCancel(ctx)
	res := &candidateResult{
		relay: cand, accessTransport: brokerapi.TransportDirect,
		ctx: candCtx, cancel: cancel, proxyPort: port,
		tcpMS: tcpMS, hasTCPMS: true, attempt: int64(attempt), brokerIndex: -1,
		netEpoch: attemptEpoch,
	}

	// Try a direct NAT-punched path first; on any failure fall back to the
	// relay hub endpoint so the outcome is never worse than not punching.
	if est := s.maybePunch(candCtx, conn, cand); est != nil {
		res.punch = est
		res.accessTransport = "punch"
		configInput.BridgeHost = est.BridgeHost
		configInput.BridgePort = est.BridgePort
		configInput.PunchPeerExcludeAddress = est.PeerIP
		s.diagnostics.allowAddress(est.PeerIP)
		go func() { _ = est.Bridge.Serve(candCtx) }()
		s.appendLog(fmt.Sprintf("punched direct path to %s (peer %s, nat %s)", cand.ID, est.PeerIP, est.NATClass))
	}
	if s.Mobile != nil {
		res.reporter = &RunTelemetry{manager: conn.mgr, relayID: cand.ID}
	}
	return s.startCandidate(res, configInput)
}

// candidateConfigInput is the mode-shaped base every candidate's config starts
// from: the loopback mixed inbound in proxy mode, or the full-device TUN
// inbound (whose shape — auto_route, strict_route, DNS hijack, and the relay
// route exclusions — BuildSingBoxConfig owns) in TUN mode.
func (s *Engine) candidateConfigInput(cand brokerapi.RelayDescriptor, port int) client.SingBoxConfigInput {
	mode := s.Mode()
	input := client.SingBoxConfigInput{Relay: cand, Mode: mode.inboundMode()}
	s.applySplitTunnel(&input)
	if mode == ModeTUN {
		input.MTU = s.TunnelMTU
		input.FakeIPCachePath = s.FakeIPCachePath
		return input
	}
	input.ProxyListenAddress = proxyconfig.Host
	input.ProxyListenPort = port
	return input
}

// startCandidate owns path-independent config, run launch, readiness, and
// end-to-end validation. Every path uses identical inner Reality settings.
func (s *Engine) startCandidate(res *candidateResult, configInput client.SingBoxConfigInput) (*candidateResult, error) {
	res.stopGrace = s.candidateStopGrace()
	startMS, err := s.launchTunnel(res, configInput)
	if err != nil && res.fakeIPCache != "" && res.ctx.Err() == nil {
		if _, transportFailure := wssTransportStage(err); !transportFailure {
			// The cache may be held by a run that has not let go of it, or
			// be unusable; sing-box then refuses to start rather than invent
			// a fresh table. Resolve through the tunnel for this run instead
			// of failing every candidate the same way.
			if stopErr := res.stopRun(); stopErr != nil {
				res.teardown()
				return nil, markLocalCandidateError("tunnel_start", stopErr)
			}
			s.appendLog(fmt.Sprintf("tunnel did not start with the fake-IP DNS cache (%v); retrying with DNS through the tunnel", err))
			res.run, res.runDone, res.mobileRun, res.fakeIPCache = nil, nil, nil, ""
			if res.reporter != nil {
				// Every mobile Run gets a fresh reporter.
				res.reporter.retire()
				res.reporter = &RunTelemetry{manager: res.reporter.manager, relayID: res.reporter.relayID}
			}
			configInput.FakeIPCachePath = ""
			startMS, err = s.launchTunnel(res, configInput)
		}
	}
	if err != nil {
		res.teardown()
		return nil, err
	}
	res.startMS = startMS

	s.appendLog("verifying internet access through the VPN")
	probeMS, err := s.probeCandidate(res)
	if err != nil {
		res.teardown()
		if _, local := localCandidateErrorStage(err); local {
			return nil, err
		}
		if _, transportFailure := wssTransportStage(err); transportFailure {
			return nil, err
		}
		if res.accessTransport == brokerapi.TransportDirect || res.accessTransport == "punch" {
			stage := "internet_probe"
			var remote *RemotePathError
			if errors.As(err, &remote) {
				stage = remote.Stage
			}
			return nil, markDirectPathError(stage, err)
		}
		if res.accessTransport == accessTransportWSS {
			stage := "wss_internet_probe"
			var remote *RemotePathError
			if errors.As(err, &remote) {
				stage = remote.Stage
			}
			return nil, markWSSTransportError(stage, res.frontID, err)
		}
		return nil, err
	}
	res.probeMS = probeMS
	s.appendLog(fmt.Sprintf("internet access verified in %d ms", probeMS))
	return res, nil
}

// launchTunnel builds the candidate's config, starts its tunnel run, and waits
// for it to come up. A configured cache path first requires exclusive ownership.
// A fake-IP run then records its block beside the cache (beginFakeIPRun); if
// that fails the run resolves through the tunnel while retaining ownership. On
// failure the error is staged, the run (if any) is left in res for the
// caller to stop, and the candidate is not torn down.
//
// A SpecRuntime takes the candidate as a TunnelSpec instead (launchSpecTunnel):
// no sing-box config is built for it.
func (s *Engine) launchTunnel(res *candidateResult, configInput client.SingBoxConfigInput) (int64, error) {
	if rt := s.specRuntime(); rt != nil {
		return s.launchSpecTunnel(res, rt, tunnelSpecFor(configInput))
	}
	if configInput.Mode == client.ModeTUN && configInput.FakeIPCachePath != "" && res.fakeIPLock == nil {
		lock, err := acquireFakeIPLock(configInput.FakeIPCachePath)
		if err != nil {
			return 0, markLocalCandidateError("tunnel_start", err)
		}
		res.fakeIPLock = lock
	}
	if configInput.UsesFakeIP() {
		block, err := beginFakeIPRun(configInput.FakeIPCachePath)
		if err != nil {
			s.appendLog(fmt.Sprintf("could not record the fake-IP DNS cache state (%v); resolving DNS through the tunnel for this run", err))
			configInput.FakeIPCachePath = ""
		} else {
			configInput.FakeIPBlock = block
		}
	}
	configJSON, err := client.BuildSingBoxConfig(configInput)
	if err != nil {
		return 0, markLocalCandidateError("config", err)
	}
	if configInput.UsesFakeIP() {
		res.fakeIPCache, res.fakeIPBlock = configInput.FakeIPCachePath, configInput.FakeIPBlock
	}

	var run TunnelRun
	if s.Mobile != nil {
		res.mobileRun, err = s.Mobile.Runtime.Run(res.ctx, configJSON, res.reporter)
		run = res.mobileRun
	} else {
		run, err = s.tunnelRuntime().Run(res.ctx, configJSON)
	}
	if err == nil && run == nil {
		err = errors.New("runtime returned no run")
	}
	if err != nil {
		res.mobileRun = nil
		s.diagnostics.learnTunnelError(err)
		// A launch failure defaults to the tunnel_start stage; a runtime that
		// already staged its error (the subprocess default marks a temp-file
		// failure config_file) keeps its own.
		if _, local := localCandidateErrorStage(err); local {
			return 0, err
		}
		return 0, markLocalCandidateError("tunnel_start", err)
	}
	res.run = run
	res.runDone = s.diagnostics.watchTunnelExit(run.Done())
	if err := res.ctx.Err(); err != nil {
		return 0, err
	}

	// Wait until sing-box binds the mixed inbound (a real start measurement, and
	// far faster than a fixed grace when the engine is ready in tens of ms), or
	// it dies first — either way the candidate is decided before the probe.
	startMS, err := s.awaitTunnelReady(res.ctx, res, res.proxyPort)
	if err != nil {
		if _, transportFailure := wssTransportStage(err); transportFailure {
			return 0, err
		}
		return 0, markLocalCandidateError("tunnel_start", err)
	}
	return startMS, nil
}

// probeCandidate watches both the tunnel run and WSS adapter while the
// internet probe is running. A sing-box exit is local; a WSS session exit is
// transport-scoped; only a completed failing probe is a relay data-path
// result.
func (s *Engine) probeCandidate(res *candidateResult) (int64, error) {
	type probeResult struct {
		ms  int64
		err error
	}
	probeCh := make(chan probeResult, 1)
	go func() {
		var ms int64
		var err error
		switch {
		case res.mobileRun != nil:
			ms, err = s.verifyMobilePath(res.ctx, res, VerificationStartup)
		case res.dialer != nil:
			ms, err = s.dialerProber()(res.ctx, res.dialer)
		default:
			ms, err = s.tunnelProber()(res.ctx, res.proxyPort)
		}
		probeCh <- probeResult{ms: ms, err: err}
	}()
	select {
	case result := <-probeCh:
		// A local stop already observed when verification finishes beats a
		// remote-looking result (shipping TunnelStartupGuard tie semantics).
		// The same holds for a core reached through its dialer: its dials
		// fail the moment it exits, so the probe's failure and the exit
		// report can arrive together, and the exit must not be recorded
		// against the relay or unlock its WSS fronts.
		if res.mobileRun != nil || res.dialer != nil {
			if err := res.ctx.Err(); err != nil {
				return 0, err
			}
			select {
			case err := <-res.runDone:
				if err == nil {
					err = errors.New("engine stopped during verification")
					if res.dialer != nil {
						err = errors.New("tunnel core exited during internet verification")
					}
				}
				return 0, markLocalCandidateError("tunnel_probe_process", err)
			default:
			}
		}
		return result.ms, result.err
	case runErr := <-res.runDone:
		if runErr == nil {
			runErr = errors.New("sing-box exited during internet verification")
			if res.dialer != nil {
				runErr = errors.New("tunnel core exited during internet verification")
			}
		}
		return 0, markLocalCandidateError("tunnel_probe_process", runErr)
	case transportErr := <-res.transportErr:
		if transportErr == nil {
			transportErr = markWSSTransportError("wss_session", res.frontID, errors.New("WSS access transport stopped"))
		}
		return 0, transportErr
	case <-res.ctx.Done():
		return 0, res.ctx.Err()
	}
}

// connectMeasurements is the winning candidate's timing, reported on the
// initial connection_succeeded or a recovery relay_failover so the broker's
// relay ranking credits the relay that actually carried the connection.
func connectMeasurements(res *candidateResult, brokerFetchMS int64) map[string]int64 {
	m := map[string]int64{
		"broker_fetch_ms":   brokerFetchMS,
		"tunnel_start_ms":   res.startMS,
		"internet_probe_ms": res.probeMS,
		"relay_attempts":    res.attempt,
		// Rank observability: where the winning relay sat in broker order before
		// ranking, and what the ranker measured for it — the pair that shows
		// whether client-side ranking actually beats broker order on
		// tunnel_start_ms. relay_probe_ms is absent, never zero, when the relay
		// was not probed: 0ms is a legitimate measurement.
		"relay_broker_index": res.brokerIndex,
	}
	if res.hasTCPMS {
		m["relay_tcp_ms"] = res.tcpMS
	}
	if res.accessTransport == accessTransportWSS {
		m["transport_connect_ms"] = res.transportMS
	}
	if res.rankProbeMS != nil {
		m["relay_probe_ms"] = *res.rankProbeMS
	}
	return m
}

// promote adopts a winning candidate as the live tunnel: it marks CONNECTED with
// the broker-served location label (never a raw IP), records recents, points the
// OS proxy at the tunnel, records the initial connection_succeeded when asked,
// and starts the heartbeat loop (once per session). Recovery telemetry is
// recorded by supervise with the transition attributes it owns.
//
// The disconnect guard and the CONNECTED publish happen under one lock, so a
// Disconnect that set disconnecting first is always seen (the connect bails —
// mirroring the mobile ensureActive guard — with no CONNECTED flash and no
// recorded success), and one that arrives after is fully ordered behind the
// publish. Returns false without publishing anything when it bailed.
func (s *Engine) promote(ctx context.Context, conn *connection, res *candidateResult, brokerFetchMS int64, initial bool) bool {
	label := geoLabel(res.relay)
	if s.Mobile != nil {
		label = mobileLocationLabel(res.relay)
	}
	recent := recentFrom(res.relay, s.Mobile != nil)
	if recent != nil && s.RelayDetails {
		recent.RelayID, recent.RelayName = res.relay.ID, relayName(res.relay)
	}
	s.logConnected(label)

	s.mu.Lock()
	if conn.disconnecting || ctx.Err() != nil {
		s.mu.Unlock()
		res.teardown()
		return false
	}
	conn.active = res
	conn.activeRelayID = res.relay.ID
	// The session's epoch baseline is the CANDIDATE's, captured before its
	// attempt dialed anything: an epoch that predates the attempt never
	// retires it (the mobile monitors' fresh per-session baseline), while one
	// that landed between the transport's dial and this promote is still
	// pending and retires or health-checks the fresh session — its sockets
	// may be bound to the network that just died.
	conn.handledNetEpoch = res.netEpoch
	// A suspicion is about the run that was promoted when the host raised
	// it. One the last run's health loop never took says nothing about this
	// run.
	select {
	case <-conn.suspect:
	default:
	}
	s.markConnectedLocked(label, recent)
	s.mu.Unlock()

	s.applyProxy(conn, res.proxyPort)
	if res.accessTransport == "punch" {
		// The breaker judges the path's stability at its NEXT loss from this
		// stamp (OpenRungVpnService.kt startPunchMonitor markDirectConnected /
		// PacketTunnelProvider.swift startPunchMonitor).
		conn.punchBreaker.markDirectConnected(res.relay.ID, time.Now())
	}
	if conn.mgr != nil {
		conn.mgr.MarkConnected(res.relay.ID)
		if initial {
			attrs := map[string]string{"transport": res.accessTransport}
			if res.frontID != "" {
				attrs["front_id"] = res.frontID
			}
			conn.accessAttributes(attrs, true)
			conn.mgr.Record("connection_succeeded", res.relay.ID, attrs, connectMeasurements(res, brokerFetchMS))
			_ = conn.mgr.Flush(ctx)
		}
		conn.heartbeatOnce.Do(func() {
			conn.heartbeatDone = make(chan struct{})
			go func() {
				defer close(conn.heartbeatDone)
				conn.mgr.RunHeartbeatLoopGated(ctx, s.heartbeatTick, s.awaitResumed)
			}()
		})
	}
	return true
}

// recordRelayAttemptFailed dents the failing relay's broker ranking. attempt is
// the 1-based ladder rung; pass 0 for a mid-session failover trigger (not a
// rung, so no attempt measurement).
func (s *Engine) recordRelayAttemptFailed(mgr *clienttelemetry.Manager, relayID string, err error, attempt int) {
	if mgr == nil {
		return
	}
	attrs := map[string]string{}
	if reason := clienttelemetry.ClassifyError(err); reason != "" {
		attrs["failure_reason"] = reason
	}
	if detail := clienttelemetry.ErrorDetail(err); detail != "" {
		attrs["failure_detail"] = detail
	}
	var meas map[string]int64
	if attempt > 0 {
		meas = map[string]int64{"attempt": int64(attempt)}
	}
	mgr.Record("relay_attempt_failed", relayID, attrs, meas)
}

// applyProxy points the OS proxy at the local mixed inbound, and is a no-op in
// TUN mode, which routes the device instead of configuring it. The pre-tunnel
// setting is snapshotted exactly once per connection (a recovery release keeps
// it, so a re-promote can re-point without capturing our own proxy as the
// user's), persisted for crash recovery, and restored on exit. Failure is
// non-fatal: sing-box still listens on loopback, so the app can fall back to a
// manual proxy address.
func (s *Engine) applyProxy(conn *connection, port int) {
	if s.tunMode() {
		// A TUN inbound already carries every route, and there is no loopback
		// listener to point an OS proxy at. Touching the setting here would
		// blackhole exactly the traffic the tunnel is meant to carry, and would
		// leave a snapshot to restore for a change never made.
		s.appendLog("routing all device traffic through the tunnel interface")
		s.applyTunnelDNS(conn)
		return
	}
	if s.specRuntime() != nil {
		// Nothing listens for this tunnel, so there is no endpoint to point
		// the OS proxy at or to advertise: the host dials through the engine.
		s.appendLog("tunnel ready; the host reaches it through the engine, with no local proxy port")
		return
	}
	if s.OSProxy == nil || !s.OSProxy.Supported() {
		s.appendLog(fmt.Sprintf("system proxy unavailable here; set manual proxy %s:%d", proxyconfig.Host, port))
		return
	}
	if !conn.snapshotTaken {
		// The persisted slot may hold an earlier session's unrestored proxy or
		// DNS snapshot; this session's snapshot would overwrite it, so retry
		// its restore first and change nothing until it succeeds (as
		// applyTunnelDNS does).
		if !s.restoreLeftoverSnapshot() {
			s.appendLog(fmt.Sprintf("system settings from an earlier session are not restored yet; leaving the system proxy unchanged, set manual proxy %s:%d", proxyconfig.Host, port))
			return
		}
		snap, err := s.OSProxy.Snapshot()
		if err != nil {
			s.appendLog("could not read current system proxy; leaving it unchanged")
			return
		}
		conn.snapshot = snap
		conn.snapshotTaken = true
		if s.Persistence != nil {
			_ = s.Persistence.SaveProxySnapshot(snap) // persist for crash recovery
		}
	}
	// Mark restoration pending before Set: platform controllers can mutate OS
	// state and only then fail while notifying applications of the change.
	conn.proxySet = true
	if err := s.OSProxy.Set(proxyconfig.Host, port); err != nil {
		s.appendLog(fmt.Sprintf("system proxy set failed; set manual proxy %s:%d", proxyconfig.Host, port))
		// A failed Set may have partially applied: put the captured setting back
		// so the user's proxy is never left pointing at us with nothing there.
		if restoreErr := s.OSProxy.Restore(conn.snapshot); restoreErr != nil {
			s.appendLog("system proxy restore after failed set failed; will retry on next launch")
			return
		}
		conn.proxySet = false
		if s.Persistence != nil {
			_ = s.Persistence.ClearProxySnapshot()
		}
		// Keep snapshotTaken so the true pre-tunnel snapshot is retained: a later
		// re-promote must NOT re-capture (the user may have set a manual proxy at
		// our own suggestion, which we must never treat as their prior state).
		// The successful-Set path below re-persists the retained snapshot.
		return
	}
	// Ensure proxySet=true always implies a persisted snapshot for crash
	// recovery, even if an earlier Set failure cleared it (idempotent for the
	// common first-Set-succeeds path).
	if s.Persistence != nil {
		_ = s.Persistence.SaveProxySnapshot(conn.snapshot)
	}
	s.appendLog(fmt.Sprintf("proxy listening on %s:%d", proxyconfig.Host, port))
}

// applyTunnelDNS points the OS resolver at the tunnel's DNS address on hosts
// whose TUN inbound does not do so itself (see OSDNS). sing-tun answers that
// address inside the tunnel, so the system resolver's queries ride the tunnel
// whichever interface it would otherwise have used. The snapshot policy is
// applyProxy's: captured once per connection, persisted before Set for crash
// recovery, restored on exit and during a recovery gap. Unlike the proxy, every
// promote re-snapshots: the hook extends the captured snapshot with anything
// new (a network service added mid-session) before Set may change it. Failure
// is non-fatal and leaves the resolver configuration as it was.
func (s *Engine) applyTunnelDNS(conn *connection) {
	if s.OSDNS == nil || !s.OSDNS.Supported() {
		return
	}
	// A snapshot an earlier session left unrestored holds the user's real
	// settings, while the current ones may still point at a dead tunnel.
	// Snapshotting now would overwrite it with those, so retry its restore
	// first and change nothing until it succeeds.
	if !conn.snapshotTaken && !s.restoreLeftoverSnapshot() {
		s.appendLog("system settings from an earlier session are not restored yet; leaving system DNS unchanged")
		return
	}
	var prev OSProxySnapshot
	if conn.snapshotTaken {
		prev = conn.snapshot
	}
	snap, err := s.OSDNS.Snapshot(prev)
	if err != nil {
		s.appendLog(fmt.Sprintf("could not read the system DNS settings (%v); leaving them unchanged", err))
		return
	}
	conn.snapshot = snap
	conn.snapshotTaken = true
	if s.Persistence != nil {
		_ = s.Persistence.SaveProxySnapshot(conn.snapshot) // persist for crash recovery
	}
	// Pending before Set, as in applyProxy: a failing Set may have changed
	// some services already.
	conn.proxySet = true
	if err := s.OSDNS.Set(client.DefaultTunnelDNSAddress, conn.snapshot); err != nil {
		s.appendLog(fmt.Sprintf("could not point system DNS at the tunnel (%v); keeping the current settings", err))
		if restoreErr := s.OSDNS.Restore(conn.snapshot); restoreErr != nil {
			s.appendLog("system DNS restore after failed set failed; will retry on next launch")
			return
		}
		conn.proxySet = false
		if s.Persistence != nil {
			_ = s.Persistence.ClearProxySnapshot()
		}
		return
	}
	s.appendLog("system DNS points at the tunnel")
}

// releaseProxy points the OS setting this session's mode changed (the OS
// proxy, or OS DNS in TUN mode) back at the user's captured setting while
// keeping the snapshot, so a mid-session recovery lets traffic fall back to the
// normal network during the reconnect gap and a re-promote can re-point.
func (s *Engine) releaseProxy(conn *connection) bool {
	if conn.proxySet {
		if err := s.restoreOSSetting(conn.snapshot); err != nil {
			s.appendLog("system proxy or DNS restore failed; keeping the recovery snapshot for the next retry")
			return false
		}
		conn.proxySet = false
	}
	return true
}

// restoreOSSetting restores snap through the hook this session's mode uses.
// The mode cannot change before the session's terminal status (see SetMode),
// and every restore of a session runs before that.
func (s *Engine) restoreOSSetting(snap OSProxySnapshot) error {
	if s.tunMode() {
		if s.OSDNS == nil {
			return errors.New("no OS DNS hook")
		}
		return s.OSDNS.Restore(snap)
	}
	if s.OSProxy == nil {
		return errors.New("no OS proxy hook")
	}
	return s.OSProxy.Restore(snap)
}

// cleanupConn tears down the live candidate (sing-box, punched path, temp
// config — in that pinned order), restores the OS proxy (or OS DNS), and
// clears the persisted snapshot this connection took. Safe to call once per
// connection on exit.
func (s *Engine) cleanupConn(conn *connection) {
	s.mu.Lock()
	active := conn.active
	conn.active = nil
	s.mu.Unlock()
	active.teardown()
	restored := s.releaseProxy(conn)
	// Only a connection that took a snapshot owns the persisted one. Any
	// other snapshot there was left by an earlier session whose restore has
	// not succeeded yet, and it stays until one does.
	if restored && conn.snapshotTaken && s.Persistence != nil {
		_ = s.Persistence.ClearProxySnapshot()
	}
}

// finalizeConn is the single exit path for a connect flow: it releases the live
// resources and lands the state machine on disconnected (user intent, whatever
// phase it raced — never reported as a failure) or failed (everything else).
func (s *Engine) finalizeConn(conn *connection, stage string, err error) {
	// Claim ownership of the terminal status before releasing resources, so a
	// Disconnect racing the teardown skips its own transient DISCONNECTING
	// write instead of leaving it stuck after our terminal status lands.
	s.mu.Lock()
	conn.finalized = true
	s.mu.Unlock()

	s.cleanupConn(conn)

	// Re-sample intent AFTER teardown: a Disconnect that arrived during the
	// ~kill-grace teardown must still land on disconnected, not failed.
	s.mu.Lock()
	disconnecting := conn.disconnecting
	activeRelayID := conn.activeRelayID
	s.mu.Unlock()

	// The terminal records and flush below never wait for the geo lookup —
	// best-effort metadata must not delay teardown. Cancel it (idempotent;
	// flows that failed before the ladder still have it running) so no
	// lookup outlives its session; a session that ends before the lookup
	// completes simply flushes without geo.
	conn.geo.abandon()

	switch {
	case disconnecting, err == nil:
		// err == nil without a disconnect only happens when the app is shutting
		// down mid-flow; report it as the clean stop it is.
		if conn.mgr != nil && activeRelayID != "" {
			conn.mgr.Record("tunnel_stopped", activeRelayID, nil, nil)
		}
		s.appendLog("disconnected")
		s.mu.Lock()
		conn.ended = true
		s.emitStatusLocked(StatusDisconnected, clearLabel, clearError)
		s.mu.Unlock()
		conn.mgr.EndSession("disconnect")
		s.terminalFlush(conn)
	default:
		msg := err.Error()
		s.appendLog("connect failed: " + msg)
		s.mu.Lock()
		conn.ended = true
		s.emitStatusLocked(StatusFailed, keepLabel, setError(msg))
		s.mu.Unlock()
		if conn.mgr != nil {
			attrs := map[string]string{"failure_stage": stage}
			if reason := clienttelemetry.ClassifyError(err); reason != "" {
				attrs["failure_reason"] = reason
			}
			if detail := clienttelemetry.ErrorDetail(err); detail != "" {
				attrs["failure_detail"] = detail
			}
			conn.accessAttributes(attrs, false)
			conn.mgr.Record("connection_failed", "", attrs, nil)
			conn.mgr.EndSession("connection_failed")
			s.terminalFlush(conn)
		}
	}
	s.clearConn(conn)
}

// teardownExisting cancels any active connection and waits for its supervisor to
// finish cleanup, so a switch or shutdown never races two connections.
func (s *Engine) teardownExisting() {
	s.mu.Lock()
	conn := s.conn
	if conn != nil {
		conn.disconnecting = true
	}
	s.mu.Unlock()
	if conn == nil {
		return
	}
	conn.cancel()
	<-conn.done
}

func (s *Engine) clearConn(conn *connection) {
	s.mu.Lock()
	if s.conn == conn {
		s.conn = nil
	}
	s.sessionID = ""
	s.mu.Unlock()
}

// ---- state mutation + emit ----

type labelOp int

const (
	keepLabel labelOp = iota
	clearLabel
)

type errorOp struct {
	clear bool
	set   bool
	value string
}

var (
	keepError  = errorOp{}
	clearError = errorOp{clear: true}
)

func setError(msg string) errorOp { return errorOp{set: true, value: msg} }

func (s *Engine) setStatus(status Status, label labelOp, errOp errorOp) {
	s.mu.Lock()
	s.emitStatusLocked(status, label, errOp)
	s.mu.Unlock()
}

// emitStatusLocked mutates the core status and emits the state while the
// caller holds s.mu. Terminal (finalizeConn) and transient (Disconnect) status
// writes race across goroutines; emitting under the lock makes the last writer
// also the last to emit, so the sink never ends on a status a later write
// already superseded. The sink only posts a UI event, so holding the lock
// across it is cheap and non-reentrant.
func (s *Engine) emitStatusLocked(status Status, label labelOp, errOp errorOp) {
	s.core.status = status
	if label == clearLabel {
		s.core.relayLabel = nil
	}
	switch {
	case errOp.clear:
		s.core.lastError = nil
	case errOp.set:
		v := errOp.value
		s.core.lastError = &v
	}
	s.emitLocked()
}

func (s *Engine) logConnected(label string) {
	if label == "" {
		s.appendLog("connected")
	} else {
		s.appendLog("connected via " + label)
	}
}

func (s *Engine) markConnected(label string, recent *RecentNode) {
	s.logConnected(label)
	s.mu.Lock()
	s.markConnectedLocked(label, recent)
	s.mu.Unlock()
}

// markConnectedLocked publishes CONNECTED while the caller holds s.mu, so
// promote can decide-and-publish atomically against a racing Disconnect.
func (s *Engine) markConnectedLocked(label string, recent *RecentNode) {
	s.core.status = StatusConnected
	l := label
	s.core.relayLabel = &l
	if s.Mobile != nil && label == "" {
		s.core.relayLabel = nil
	}
	s.core.lastError = nil
	if recent != nil {
		s.core.recents = s.persistPrepend(s.core.recents, *recent)
	}
	s.emitLocked()
}

func (s *Engine) appendLog(line string) {
	now := time.Now()
	s.diagnostics.noteAt(now, line)
	s.sinkLog(LogEntry{Time: now, Line: line})
}

// sinkLog sends a line to the host's sink only. Tunnel-core output takes this
// path so it stays out of the diagnostic log: it can name the destinations
// the user's traffic reached.
func (s *Engine) sinkLog(entry LogEntry) {
	if s.Sink != nil {
		s.Sink.Log(entry)
	}
}

func (s *Engine) stateLocked() State {
	return State{
		Details:    s.snapshotDetailsLocked(),
		Status:     s.core.status,
		RelayLabel: s.core.relayLabel,
		LastError:  s.core.lastError,
		Recents:    append([]RecentNode{}, s.core.recents...),
	}
}

func (s *Engine) emitLocked() {
	s.core.details = s.detailsLocked()
	if s.Sink != nil {
		s.Sink.StateChanged(s.stateLocked())
	}
}

// logWriter adapts the engine's log events to an io.Writer for SingBoxRunner.
type logWriter struct{ s *Engine }

func (s *Engine) logWriter() *logWriter { return &logWriter{s: s} }

func (w *logWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			w.s.sinkLog(LogEntry{Time: time.Now(), Line: line})
		}
	}
	return len(p), nil
}
