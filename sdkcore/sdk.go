// SPDX-License-Identifier: MPL-2.0

// Package sdkcore is the Go core of the OpenRung SDK: what an application
// embeds to keep reaching its own backends when the direct path to them is
// refused.
//
// It is in-app and proxy-only. The SDK owns a loopback proxy, and the
// application points its HTTP client at it. A connection to a host the
// application did not declare always goes direct. A connection to a declared
// host goes direct first and through an OpenRung relay only once the direct
// path has failed. TLS stays end to end between the application and its
// backend: a relay sees the destination host and ciphertext.
//
// The relay path is the shared connection engine (connectcore) with Xray-core
// running inside the process (the xrayrt subpackage). Nothing listens for the
// tunnel itself; the SDK's proxy is the only way in, and it requires the
// credentials generated for this process.
package sdkcore

import (
	_ "embed"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"

	"github.com/openrung/openrung/brokerapi"
	"github.com/openrung/openrung/connectcore"
)

//go:embed VERSION
var versionFile string

// Version is this module's version, which the SDK reports as its application
// version on broker requests.
func Version() string { return strings.TrimSpace(versionFile) }

// Mode selects how declared hosts are routed. Undeclared hosts go direct in
// every mode, and so does every connection to port 80.
type Mode string

const (
	// ModeAuto tries a declared host direct first and uses a relay once the
	// direct path has failed. It is the default.
	ModeAuto Mode = "auto"
	// ModeAlways sends every connection to a declared host through a relay.
	// Such a connection waits for a relay and fails when none is available;
	// it never falls back to the direct path.
	ModeAlways Mode = "always"
	// ModeOff sends everything direct and never contacts a broker or a relay.
	ModeOff Mode = "off"
)

// State is the SDK's condition as an application shows it.
type State string

const (
	// StateIdle: not started. The proxy carries everything direct.
	StateIdle State = "idle"
	// StateDirect: started, and no relay connection is open or wanted.
	StateDirect State = "direct"
	// StateConnecting: a relay connection is being established.
	StateConnecting State = "connecting"
	// StateRelayed: a relay connection is up, and the declared hosts that
	// need it are carried through it.
	StateRelayed State = "relayed"
	// StateFailed: no relay could be reached. Direct traffic is unaffected;
	// declared hosts that need a relay fail until a later attempt succeeds.
	StateFailed State = "failed"
)

// NetworkState is one observation of the device's network, as the platform
// reports it. See connectcore.NetworkState.
type NetworkState = connectcore.NetworkState

// Config is what Start needs.
type Config struct {
	// Hosts are the application's own backends: exact hostnames, or
	// "*.suffix" for every name below a suffix. Only these are ever carried
	// through a relay.
	Hosts []string
	// Mode defaults to ModeAuto.
	Mode Mode
	// BrokerURL overrides the broker used for relay discovery. Empty uses the
	// built-in endpoints.
	BrokerURL string
	// Key is the installation's identity key, kept by the host in private
	// storage (the Android Keystore, the iOS Keychain, a file for the
	// headless host). With it the broker issues this installation its own
	// relay credential; nil uses the public relay list.
	Key connectcore.InstallationKey
	// StateDir is a private directory for what the SDK keeps between runs:
	// the telemetry client ID, telemetry not yet uploaded and the
	// broker-assigned user ID. Empty keeps nothing, and the client ID is then
	// the one under the user configuration directory, or a new one in every
	// process where there is no such directory.
	StateDir string
	// DisableTelemetry turns off the connection-outcome telemetry the engine
	// reports to the broker. Nothing is recorded, queued or sent, no client
	// ID is created, and broker requests carry no client or session
	// identifier. Telemetry is on by default.
	DisableTelemetry bool
	// OnState receives every state change, in order, on a goroutine of its
	// own. It may call back into the SDK.
	OnState func(State)
	// Log receives the connection engine's log lines, and one line for each
	// connection that a relay carries. They name relays and broker
	// endpoints, never the destinations of the application's traffic.
	Log func(line string)
}

// Endpoint is the SDK's loopback proxy. The same port speaks HTTP CONNECT and
// SOCKS5, and both require the credentials. Hand the proxy hostnames, not
// resolved addresses: a declared host is recognised by its name.
type Endpoint struct {
	Host     string
	Port     int
	Username string
	Password string
}

// HTTPURL is the endpoint as an HTTP proxy URL with its credentials.
func (e Endpoint) HTTPURL() string {
	return fmt.Sprintf("http://%s:%s@%s:%d", e.Username, e.Password, e.Host, e.Port)
}

// SOCKS5URL is the endpoint as a SOCKS5 proxy URL that leaves name resolution
// to the proxy.
func (e Endpoint) SOCKS5URL() string {
	return fmt.Sprintf("socks5h://%s:%s@%s:%d", e.Username, e.Password, e.Host, e.Port)
}

// SDK is one process's SDK instance. Create it once, with New.
type SDK struct {
	proxy    *proxy
	notifier *notifier

	// lifecycle serializes Start and Stop.
	lifecycle sync.Mutex

	mu      sync.Mutex
	session *session

	// newEngine builds the connection engine for a session, and tunnelTiming
	// paces it. Tests replace both.
	newEngine    func(Config, connectcore.EventSink) relayEngine
	tunnelTiming tunnelTiming
}

// New binds the loopback proxy and returns the SDK. From this moment the
// proxy carries direct traffic, and it keeps doing so for the life of the
// process whatever happens to the rest of the SDK: before Start, after Stop,
// and while no relay can be reached.
func New() (*SDK, error) {
	return newSDK(nil)
}

// newSDK lets a test adjust the SDK before the proxy accepts anything.
func newSDK(adjust func(*SDK)) (*SDK, error) {
	p, err := newProxy()
	if err != nil {
		return nil, err
	}
	s := &SDK{
		proxy:        p,
		notifier:     newNotifier(),
		newEngine:    newConnectEngine,
		tunnelTiming: defaultTunnelTiming,
	}
	if adjust != nil {
		adjust(s)
	}
	go p.serve()
	return s, nil
}

// Proxy returns the loopback endpoint and its credentials. They do not change
// while the process lives.
func (s *SDK) Proxy() Endpoint { return s.proxy.endpoint() }

// Start applies a configuration: the declared hosts, the mode and the engine
// wiring. In ModeAlways it starts connecting to a relay at once; in ModeAuto
// it connects when a declared host first needs one. Start on a started SDK
// replaces the configuration, as Stop followed by Start would.
func (s *SDK) Start(cfg Config) error {
	hosts, err := parseHosts(cfg.Hosts)
	if err != nil {
		return err
	}
	mode := cfg.Mode
	if mode == "" {
		mode = ModeAuto
	}
	switch mode {
	case ModeAuto, ModeAlways:
		if hosts.empty() {
			return errors.New("no hosts are declared: nothing could ever use a relay")
		}
	case ModeOff:
	default:
		return fmt.Errorf("unknown mode %q", cfg.Mode)
	}

	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	s.stopLocked()

	sess := &session{
		mode:     mode,
		hosts:    hosts,
		blocked:  make(map[string]struct{}),
		notifier: s.notifier,
		onState:  cfg.OnState,
	}
	if mode != ModeOff {
		sess.tunnel = newTunnel(cfg.BrokerURL, s.tunnelTiming, sess.publish, cfg.Log)
		sess.tunnel.engine = s.newEngine(cfg, sess.tunnel)
		sess.tunnel.engine.Start()
	}
	s.mu.Lock()
	s.session = sess
	s.mu.Unlock()
	s.proxy.session.Store(sess)
	sess.publish(StateDirect)
	if mode == ModeAlways {
		sess.tunnel.need()
	}
	return nil
}

// Stop ends the relay connection and forgets the configuration. The proxy
// stays up and carries everything direct. Connections that were going through
// a relay are closed.
func (s *SDK) Stop() {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	s.stopLocked()
}

func (s *SDK) stopLocked() {
	s.mu.Lock()
	sess := s.session
	s.session = nil
	s.mu.Unlock()
	if sess == nil {
		return
	}
	s.proxy.session.Store(nil)
	if sess.tunnel != nil {
		sess.tunnel.stop()
	}
	sess.publish(StateIdle)
}

// State returns the current state.
func (s *SDK) State() State {
	s.mu.Lock()
	sess := s.session
	s.mu.Unlock()
	if sess == nil {
		return StateIdle
	}
	return sess.state()
}

// ReportFailure tells the SDK that a connection to host failed in a way the
// proxy cannot see, because TLS is end to end: a certificate that does not
// belong to the host, or a handshake that never completed. In ModeAuto a
// declared host is then treated like one whose direct connection failed:
// later connections to it use a relay until the network changes. It never
// retries anything itself.
func (s *SDK) ReportFailure(host string) {
	s.mu.Lock()
	sess := s.session
	s.mu.Unlock()
	if sess != nil {
		sess.reportFailure(host)
	}
}

// UpdateNetworkState feeds one platform observation of the device's network
// to the SDK. A change (another network, or connectivity lost or restored)
// clears the memory of which declared hosts needed a relay, so the direct
// path is tried again on the new network. The observation is passed on to the
// connection engine as well.
func (s *SDK) UpdateNetworkState(state NetworkState) {
	s.mu.Lock()
	sess := s.session
	s.mu.Unlock()
	if sess != nil {
		sess.updateNetwork(state)
	}
}

// platform is the value the SDK's engine reports: connectcore's
// PlatformSDKAndroid and PlatformSDKIOS on the mobile systems, and the same
// shape elsewhere (the headless host). None of them sends a platform header,
// so an SDK session is never counted as an OpenRung app.
func platform() brokerapi.Platform {
	return brokerapi.Platform("sdk-" + runtime.GOOS)
}

// notifier delivers state changes to the host in order, on its own goroutine,
// so a callback can call back into the SDK and a slow one delays nothing.
type notifier struct {
	mu      sync.Mutex
	pending []func()
	wake    chan struct{}
}

func newNotifier() *notifier {
	n := &notifier{wake: make(chan struct{}, 1)}
	go n.run()
	return n
}

func (n *notifier) post(deliver func()) {
	n.mu.Lock()
	n.pending = append(n.pending, deliver)
	n.mu.Unlock()
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

func (n *notifier) run() {
	for range n.wake {
		for {
			n.mu.Lock()
			if len(n.pending) == 0 {
				n.mu.Unlock()
				break
			}
			deliver := n.pending[0]
			n.pending = n.pending[1:]
			n.mu.Unlock()
			deliver()
		}
	}
}
