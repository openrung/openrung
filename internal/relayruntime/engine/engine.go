// Package engine runs a relay as an embeddable, supervised service:
// Start/Stop lifecycle, status/identity callbacks, and live traffic counters
// instead of the one-shot, signal-driven flow in cmd/relay. GUI apps (the
// OpenRung Volunteer desktop app) bind it to their bridge layer; the orchestration
// mirrors cmd/relay/main.go run/runTunnelMode and also carries the operator
// features that historically lived only there: foundation node-class posture,
// per-relay WSS front registration, per-connection console logging, and
// config-only rendering (RenderXrayConfig).
package engine

import (
	"context"
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"openrung/internal/relay"
	"openrung/internal/relayruntime"
	"openrung/internal/tunnel"
)

// Phase is the engine's lifecycle state, shaped for direct display in a UI.
type Phase string

const (
	PhaseIdle        Phase = "idle"
	PhaseStarting    Phase = "starting"
	PhaseProbing     Phase = "probing"
	PhaseRegistering Phase = "registering"
	PhaseOnline      Phase = "online"
	PhaseRetrying    Phase = "retrying"
	PhaseStopping    Phase = "stopping"
)

const (
	ModeAuto   = "auto"
	ModeDirect = "direct"
	ModeTunnel = "tunnel"
)

// Identity is the relay's cryptographic identity. Any empty field is generated
// on first start and reported through Events.OnIdentity so the caller can
// persist it (a stable identity keeps the advertised keys consistent across
// restarts).
type Identity struct {
	ClientID          string `json:"clientId"`
	RealityPrivateKey string `json:"realityPrivateKey"`
	RealityPublicKey  string `json:"realityPublicKey"`
	ShortID           string `json:"shortId"`
	// IdentitySeed is the base64 Ed25519 seed behind the relay's stable
	// identity (spec openrung-relay-identity-v1): the broker derives the relay
	// ID from the proven public key, so persisting the seed keeps the same
	// relay ID across restarts. Identity files written before this field exist
	// gain a generated seed on next start.
	IdentitySeed string `json:"identitySeed,omitempty"`
}

// identityKey parses the Ed25519 signing key out of the persisted seed.
func (id Identity) identityKey() (ed25519.PrivateKey, error) {
	return relay.ParseIdentitySeed(id.IdentitySeed)
}

// Config describes one relay. Zero values take the same defaults as
// cmd/relay where one exists.
type Config struct {
	// BrokerURL is required for direct and auto modes (direct registration).
	BrokerURL string
	// Token optionally authenticates registration and hub attachment.
	Token string
	// FoundationToken is the foundation registration token. Presenting it runs
	// this as a foundation relay: it forces foundation class and direct mode,
	// becomes the broker bearer (over Token), and requires secure broker
	// transport (https + redirect refusal). It is never sent to a relay hub —
	// direct mode is the only mode that has no hub path. An explicit
	// non-foundation NodeClass conflicts with it and fails validation.
	FoundationToken string
	// NodeClass declares the relay operator class: relay.NodeClassVolunteer or
	// relay.NodeClassFoundation. Empty means unstated (the broker treats it as
	// volunteer). Foundation requires direct mode: auto and tunnel send the
	// registration token to the relay hub. Prefer FoundationToken, which sets
	// this automatically.
	NodeClass string
	// Label is the public relay name; generated (adjective-noun) when empty.
	Label string
	// OperatorContact is how the operator can be reached about this relay
	// (typically an email address). Optional; sent at direct-mode
	// registration and kept private by the broker.
	OperatorContact string
	// PublicHost is the public hostname or IP clients can reach (cmd/relay's
	// -public-host). Direct mode uses it verbatim; when empty, the host's
	// first global IPv6 address is auto-detected and periodically re-checked
	// for rotation (an explicit host is pinned, so no recheck runs). Auto
	// mode prefers the probe-observed address, and tunnel mode's endpoint
	// comes from the hub. A WSS relay binds xray to the IPv4 wildcard, so it
	// should set this to the IPv4 address the directory must advertise.
	PublicHost string
	// AccessHost is an optional IPv4 or IPv6 address, distinct from
	// PublicHost, that a direct relay serves on its one public listener and
	// advertises at registration as access_host (cmd/relay's -access-host,
	// ADR-006.1 Part A): the broker may hand it to enrolled clients in place
	// of PublicHost. The host must configure it so the relay's own traffic
	// stays on the primary address — an IPv6 one as a deprecated address, an
	// IPv4 one beside routes that all name another preferred source (src),
	// so the kernel never picks it as the outgoing source; every registration first verifies that with read-only host
	// queries and leaves the field out, with a log line, when the check
	// fails. Direct mode only, with xray owning a wildcard listener.
	AccessHost string
	// PublicPort is the port a direct registration advertises (cmd/relay's
	// -public-port). Zero means ListenPort, which is right whenever no port
	// mapping sits in front of the relay. Auto mode ignores it: the probe
	// confirms one specific port, and that port is the one to advertise.
	// Tunnel mode's endpoint comes from the hub.
	PublicPort int
	// XrayPath locates the xray binary. Defaults to "xray" via PATH.
	XrayPath string
	// ListenHost is the host the direct-mode public listener binds (cmd/relay's
	// -listen-host): "::" and the aliases "dual"/"both" bind both families, any
	// other value binds that address alone. Empty keeps the engine's own
	// default — "::" for a direct-only relay, the generic wildcard for a
	// probe-selected one (which must reproduce the probe's bind), and the IPv4
	// wildcard for a WSS relay, whose xray owns the public port itself.
	ListenHost string
	// ListenPort is the direct-only public/listen port and the sole automatic
	// candidate when AutomaticPortCandidates is empty. Defaults to 443.
	ListenPort int
	// AutomaticPortCandidates, when non-empty, is the ordered set of public
	// ports auto mode probes. Duplicates are ignored after their first
	// occurrence. It is ignored by direct and tunnel modes, so ListenPort
	// retains its direct-only meaning and generic callers remain compatible.
	AutomaticPortCandidates []int
	// Mode is auto, direct, or tunnel. Auto and tunnel require HubAddr; auto
	// without a hub degrades to direct. Defaults to auto.
	Mode string
	// HubAddr is the relay hub control address (host:port).
	HubAddr string
	// HubHTTPURL overrides the hub HTTP API base URL for reachability probing.
	HubHTTPURL string
	// HubCertFingerprint, when set, pins the hub's TLS leaf certificate to this
	// SHA-256 (hex, colons/case ignored). Relay hubs on bare IPs self-sign, so
	// standard CA verification cannot work; pinning the exact certificate is
	// MITM-proof without a CA. This is the production-safe way to trust a
	// self-signed hub — preferred over HubInsecure, which is test-only.
	HubCertFingerprint string
	// HubInsecure skips hub TLS verification entirely (tests against
	// self-signed hubs). Never set from the GUI; prefer HubCertFingerprint.
	HubInsecure bool
	// HubPlaintext dials the hub without TLS (in-process tests only).
	HubPlaintext bool
	// ServerName and RealityDest configure the Reality camouflage target.
	ServerName  string
	RealityDest string
	// MaxSessions and MaxMbps are advertised capacity hints (not enforced).
	MaxSessions int
	MaxMbps     int
	// HeartbeatInterval is the direct-mode broker heartbeat cadence (min 5s).
	HeartbeatInterval time.Duration
	// WSSFronts are per-relay CDN front descriptors advertised at registration
	// (see relay.WSSFrontDescriptor). Foundation direct mode on port 443 with
	// an explicit stable identity seed only; a non-foundation config with
	// fronts fails validation rather than registering. A WSS relay's xray owns
	// the public listener directly — no per-connection observer runs, so
	// relay-local WSS streams produce no address or byte-count records.
	WSSFronts []relay.WSSFrontDescriptor
	// ObserveConnections puts the engine's ConnectionObserver, a TCP proxy, in
	// front of xray in a direct session, so Status reports active connections,
	// totals and bytes. It adds a loopback hop and per-byte copies, so server
	// relays leave it off and xray owns the public port directly; Status then
	// counts only tunnel streams. A non-nil ConnectionLogOutput implies it. WSS
	// relays are never observed: validation rejects it together with
	// WSSFronts.
	ObserveConnections bool
	// ConnectionLogOutput, when non-nil, receives the observer's colored
	// per-connection connect/disconnect lines — which include client IPs — as
	// cmd/relay prints to stdout, and implies ObserveConnections. Nil (the
	// default, and the GUI posture) keeps them out of every log; an observed
	// session still keeps aggregate counters in Status. The engine serializes
	// writes (one line per Write call), so the writer itself does not need to
	// be goroutine-safe.
	ConnectionLogOutput io.Writer
	// XrayAccessLog has xray write its own access log to Events.Log: one line
	// per connection with the time, the client's address, the destination and
	// the credential label, or the full ID of a credential it does not know.
	// It is independent of the observer above and off by default.
	XrayAccessLog bool
	// Identity seeds the relay identity; missing parts are generated.
	Identity Identity
	// DisableCredentialRotation keeps one static VLESS credential
	// (Identity.ClientID) for the whole session, as relays did before rotation
	// existed. By default a direct-mode relay derives a fresh credential every
	// rotation period from its identity seed, accepts the current and previous
	// one, and announces the current one to the broker on its heartbeat, so a
	// copied directory entry stops admitting within two periods. Tunnel mode
	// always serves the static credential: its endpoint is published through
	// the hub, which has no rotation channel.
	DisableCredentialRotation bool
	// CredentialEpoch salts the credential derivation. Changing it changes
	// every derived credential at once without touching the relay identity —
	// the response to a suspected derivation-key leak.
	CredentialEpoch string
	// DisableAccessLeases keeps a direct-mode relay off the broker's per-client
	// credential (access lease) channel. By default a rotating direct-mode
	// relay declares the capability at registration and, when the broker
	// echoes it, long-polls the broker for changes to the set of
	// broker-issued per-client credentials to accept, installs them through
	// the same Xray management API rotation uses, and acknowledges each
	// applied revision with its next poll. Leases need rotation's managed
	// xray, so a static session (rotation off, or an xray this relay does not
	// run) never declares them. Tunnel mode is untouched.
	DisableAccessLeases bool
	// DisableUsageStats keeps xray's usage counters off. By default a relay
	// that manages its xray (see DisableCredentialRotation) counts the
	// per-client credentials seen connected and the traffic it carried, in
	// memory, and reports the totals on its heartbeat for the operator's
	// usage page on the broker.
	DisableUsageStats bool
	// ConfigDir is where the generated xray config (which contains the Reality
	// private key) is written, 0600. Defaults to os.TempDir().
	ConfigDir string
	// ConfigPath writes that config to this exact path instead (cmd/relay's
	// -config-out), overriding ConfigDir.
	ConfigPath string
	// Version is reported to the broker/hub as the relay runtime version.
	Version string
	// PunchCapable offers NAT hole punching in tunnel mode.
	PunchCapable bool
	// DisableXray skips launching xray (tests).
	DisableXray bool
	// HTTPClient overrides the broker/probe HTTP client (tests).
	HTTPClient *http.Client
}

func (c Config) withDefaults() Config {
	if c.AutomaticPortCandidates != nil {
		c.AutomaticPortCandidates = append([]int(nil), c.AutomaticPortCandidates...)
	}
	if c.WSSFronts != nil {
		c.WSSFronts = append([]relay.WSSFrontDescriptor(nil), c.WSSFronts...)
	}
	if c.Mode == "" {
		c.Mode = ModeAuto
	}
	if c.XrayPath == "" {
		c.XrayPath = "xray"
	}
	if c.ListenPort == 0 {
		c.ListenPort = 443
	}
	if c.ServerName == "" {
		c.ServerName = "www.cloudflare.com"
	}
	if c.RealityDest == "" {
		c.RealityDest = "www.cloudflare.com:443"
	}
	if c.MaxSessions == 0 {
		c.MaxSessions = relayruntime.DefaultMaxSessions
	}
	if c.MaxMbps == 0 {
		c.MaxMbps = relayruntime.DefaultMaxMbps
	}
	if c.HeartbeatInterval == 0 {
		c.HeartbeatInterval = 30 * time.Second
	}
	if c.ConfigDir == "" {
		c.ConfigDir = os.TempDir()
	}
	if c.Version == "" {
		c.Version = "dev"
	}
	return c
}

// applyFoundationTokenPosture makes a foundation token a self-contained relay
// posture, mirroring cmd/relay: presenting it forces foundation class and
// direct mode (the bearer choice and secure-transport requirement follow from
// the token in brokerClient). An explicit non-foundation node class is a
// contradiction and rejected; a non-direct mode is overridden to direct, the
// only mode that never routes anything through a hub.
func applyFoundationTokenPosture(c *Config) error {
	if c.FoundationToken == "" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(c.NodeClass)) {
	case "", relay.NodeClassFoundation:
	default:
		return fmt.Errorf("node class %q conflicts with a foundation token, which already forces foundation class", c.NodeClass)
	}
	c.NodeClass = relay.NodeClassFoundation
	c.Mode = ModeDirect
	return nil
}

// resolvesToDirect reports whether cfg can only ever serve directly. Auto mode
// without a hub never probes and always degrades to direct in runSession, so
// it counts; auto with a hub does not, because the probe path exists.
func (c Config) resolvesToDirect() bool {
	return c.Mode == ModeDirect || (c.Mode == ModeAuto && c.HubAddr == "")
}

// requireDirectModeForFoundation prevents a foundation-class relay from ever
// entering the hub-based auto/tunnel paths. Auto probing sends the
// registration token to the hub before it chooses a mode, so even an
// eventually-direct result is not safe for a foundation posture.
func requireDirectModeForFoundation(c Config) error {
	if c.NodeClass == relay.NodeClassFoundation && !c.resolvesToDirect() {
		return errors.New("node class foundation requires direct mode: auto and tunnel send the registration token to the relay hub; use direct mode against a TLS broker, or set FoundationToken, which forces direct mode")
	}
	return nil
}

// validateWSSFronts enforces the WSS registration posture on a config whose
// fronts and node class are already normalized (cmd/relay's
// validateWSSRelayConfig).
func (c Config) validateWSSFronts() error {
	if len(c.WSSFronts) == 0 {
		return nil
	}
	if c.NodeClass != relay.NodeClassFoundation {
		return errors.New("WSS fronts require node class foundation")
	}
	if !c.resolvesToDirect() {
		return errors.New("WSS fronts require direct mode")
	}
	if c.ListenPort != 443 || c.publicPort() != 443 {
		return errors.New("WSS fronts require both listen port and public port 443 so the sidecar can reach only its local Reality listener")
	}
	if !wssListenHostReachesIPv4Loopback(c.ListenHost) {
		return errors.New("WSS fronts require an IPv4-loopback-reachable listen host: 0.0.0.0 (production) or 127.0.0.1 (testing)")
	}
	if c.observeConnections() {
		return errors.New("WSS fronts require connection logging and connection observing disabled so relay-local WSS streams produce no per-connection address or byte-count records")
	}
	if strings.TrimSpace(c.Identity.IdentitySeed) == "" {
		return errors.New("WSS fronts require an explicit stable identity seed")
	}
	if _, err := relay.ParseIdentitySeed(c.Identity.IdentitySeed); err != nil {
		return errors.New("WSS fronts require a valid base64 32-byte stable identity seed")
	}
	return nil
}

// effectiveConfig applies the foundation-token posture and normalizes the node
// class and WSS fronts. validate and every session start from its result, so
// the posture and the foundation/WSS guards hold on the runtime path too, not
// just at Start. An empty node class normalizes to volunteer and is claimed
// explicitly, as cmd/relay has always done; the broker canonicalizes an absent
// field to the same value, and the signed identity statement binds the
// canonical form either way, so the two are indistinguishable to it.
func (c Config) effectiveConfig() (Config, error) {
	if err := applyFoundationTokenPosture(&c); err != nil {
		return Config{}, err
	}
	nodeClass, err := relay.NormalizeNodeClass(c.NodeClass)
	if err != nil {
		return Config{}, fmt.Errorf("invalid node class: %w", err)
	}
	c.NodeClass = nodeClass
	fronts, err := relay.NormalizeWSSFronts(c.WSSFronts)
	if err != nil {
		return Config{}, fmt.Errorf("invalid WSS fronts: %w", err)
	}
	c.WSSFronts = fronts
	if err := requireDirectModeForFoundation(c); err != nil {
		return Config{}, err
	}
	if err := c.validateWSSFronts(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// EffectiveMode reports the mode this config will actually run in, which is
// not always Mode: a foundation token forces direct, so that its credential
// can never reach a hub. A caller layering its own rules on the mode — the CLI
// rejects a hubless auto config that the engine would instead degrade to
// direct — must consult this, or it will judge a mode the posture is about to
// override. A config whose posture is self-contradictory has no effective mode
// and returns "", leaving that error for Start to report in full.
func (c Config) EffectiveMode() string {
	effective, err := c.withDefaults().effectiveConfig()
	if err != nil {
		return ""
	}
	return effective.Mode
}

// brokerClient builds the broker client for this config. A foundation token is
// the bearer and, on its own, requires secure transport (https + redirect
// refusal); the node-class check is case/space-insensitive so the guarantee
// also holds for a config that skipped posture normalization. All broker
// requests use only the canonical registration and heartbeat routes and
// refuse every redirect (see relayruntime.BrokerClient).
func (c Config) brokerClient() *relayruntime.BrokerClient {
	token := c.Token
	if c.FoundationToken != "" {
		token = c.FoundationToken
	}
	nodeClass := strings.ToLower(strings.TrimSpace(c.NodeClass))
	return &relayruntime.BrokerClient{
		BaseURL:                c.BrokerURL,
		Token:                  token,
		HTTPClient:             c.HTTPClient,
		RequireSecureTransport: c.FoundationToken != "" || nodeClass == relay.NodeClassFoundation,
	}
}

func (c Config) validate() error {
	effective, err := c.effectiveConfig()
	if err != nil {
		return err
	}
	c = effective
	switch c.Mode {
	case ModeAuto, ModeDirect, ModeTunnel:
	default:
		return fmt.Errorf("mode must be auto, direct, or tunnel")
	}
	if c.Mode == ModeTunnel && c.HubAddr == "" {
		return fmt.Errorf("hub address is required in tunnel mode")
	}
	if c.Mode != ModeTunnel && c.BrokerURL == "" {
		return fmt.Errorf("broker URL is required")
	}
	// A foundation posture refuses plaintext non-loopback brokers on every
	// request (BrokerClient.RequireSecureTransport), so a bad URL can never
	// succeed; rejecting it here surfaces the misconfiguration at Start
	// instead of as an endless register-retry loop.
	if c.Mode != ModeTunnel && (c.FoundationToken != "" || c.NodeClass == relay.NodeClassFoundation) {
		if err := relayruntime.ValidateSecureBrokerURL(c.BrokerURL); err != nil {
			return err
		}
	}
	if c.ListenPort < 1 || c.ListenPort > 65535 {
		return fmt.Errorf("listen port must be between 1 and 65535")
	}
	// Zero means "advertise ListenPort", so only a stated port is range-checked.
	if c.PublicPort < 0 || c.PublicPort > 65535 {
		return fmt.Errorf("public port must be between 1 and 65535")
	}
	// A label the broker would reject fails the session on every attempt, so
	// surface it at Start rather than as an endless retry loop.
	if _, err := relay.NormalizeLabel(c.Label); err != nil {
		return fmt.Errorf("invalid label: %w", err)
	}
	if _, err := relay.NormalizeOperatorContact(c.OperatorContact); err != nil {
		return fmt.Errorf("invalid operator contact: %w", err)
	}
	if err := c.validateAccessHost(); err != nil {
		return err
	}
	if c.Mode == ModeAuto {
		for _, port := range c.AutomaticPortCandidates {
			if port < 1 || port > 65535 {
				return fmt.Errorf("automatic port candidate must be between 1 and 65535")
			}
		}
	}
	if c.MaxSessions < 1 {
		return fmt.Errorf("max sessions must be at least 1")
	}
	if c.MaxMbps < 1 {
		return fmt.Errorf("max Mbps must be at least 1")
	}
	if c.HeartbeatInterval < 5*time.Second {
		return fmt.Errorf("heartbeat interval must be at least 5s")
	}
	return nil
}

// validateAccessHost enforces where an access address can be served: a
// direct relay whose xray owns one wildcard listener. xray binds a wildcard
// through Go's generic "tcp" network, which opens a single dual-stack socket,
// so the public endpoint and an access address of either family share it; a
// literal listen host would serve only one of them, and the connection
// observer's per-family listeners are not part of this posture.
func (c Config) validateAccessHost() error {
	if strings.TrimSpace(c.AccessHost) == "" {
		return nil
	}
	access, err := relay.NormalizeAccessHost(c.AccessHost)
	if err != nil {
		return fmt.Errorf("invalid access host: %w", err)
	}
	if !c.resolvesToDirect() {
		return errors.New("an access host requires direct mode")
	}
	if public, err := netip.ParseAddr(strings.TrimSpace(c.PublicHost)); err == nil && public.Unmap().String() == access {
		return errors.New("the access host must differ from the public host")
	}
	if !accessHostListenHost(c.ListenHost) {
		return errors.New("an access host requires a wildcard listen host (::, dual, both or 0.0.0.0) so one dual-stack listener serves both addresses")
	}
	if c.observeConnections() {
		return errors.New("an access host requires connection logging and observing disabled, so xray owns the public listener")
	}
	return nil
}

// accessHostListenHost reports whether a listen host renders as the wildcard
// xray binds dual-stack (see xrayPublicListenHost and wssListenHost).
func accessHostListenHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "", "::", "dual", "both", "0.0.0.0":
		return true
	default:
		return false
	}
}

// verifiedAccessHost returns the access host to advertise in a registration
// whose resolved public host is publicHost, or "" — with the reason logged —
// when none is configured, it names the public host itself, or the host check
// fails. It runs per registration, so an address configured after the relay
// started is picked up by the next re-registration.
func (e *Engine) verifiedAccessHost(cfg Config, publicHost string) string {
	access, err := e.checkAccessHost(cfg, publicHost)
	if err != nil {
		e.logf("not advertising access host %s: %v", access, err)
		return ""
	}
	return access
}

// checkAccessHost is verifiedAccessHost without the logging: it returns the
// configured access host and, when it must not be advertised, why. A relay
// without an access host returns "" and no error.
func (e *Engine) checkAccessHost(cfg Config, publicHost string) (string, error) {
	access, err := relay.NormalizeAccessHost(cfg.AccessHost)
	if err != nil || access == "" {
		return "", nil
	}
	if public, err := netip.ParseAddr(strings.TrimSpace(publicHost)); err == nil && public.Unmap().String() == access {
		return access, errors.New("it is the public host this relay registers with")
	}
	addr := netip.MustParseAddr(access)
	if addr.Is4() {
		return access, e.checkIPv4AccessAddress(addr)
	}
	list := e.hostAddresses
	if list == nil {
		list = relayruntime.HostIPv6Addresses
	}
	configured, err := list()
	if err == nil {
		err = relayruntime.VerifyAccessAddress(addr, configured)
	}
	return access, err
}

// checkIPv4AccessAddress is the IPv4 host check: the address must be on an
// interface, and every IPv4 unicast route must name another preferred source,
// so the kernel never picks it for outgoing IPv4 to any destination.
func (e *Engine) checkIPv4AccessAddress(addr netip.Addr) error {
	list, routes := e.hostIPv4Addresses, e.ipv4Routes
	if list == nil {
		list = relayruntime.HostIPv4Addresses
	}
	if routes == nil {
		routes = relayruntime.HostIPv4UnicastRoutes
	}
	configured, err := list()
	if err != nil {
		return err
	}
	table, err := routes()
	if err != nil {
		return err
	}
	return relayruntime.VerifyIPv4AccessAddress(addr, configured, table)
}

// Status is a UI-ready snapshot of the engine.
type Status struct {
	Phase     Phase  `json:"phase"`
	Transport string `json:"transport,omitempty"`
	RelayID   string `json:"relayId,omitempty"`
	Label     string `json:"label,omitempty"`
	// PublicHost/PublicPort are the endpoint clients see (the hub's in tunnel
	// mode, the relay host's in direct mode).
	PublicHost string `json:"publicHost,omitempty"`
	PublicPort int    `json:"publicPort,omitempty"`
	LastError  string `json:"lastError,omitempty"`
	// StartedAtMs is when the engine went online (unix ms), 0 when not online.
	StartedAtMs int64 `json:"startedAtMs"`
	// Registrations counts successful broker registrations and hub
	// publications across the engine's lifetime. It increments even when
	// RelayID does not change — the broker derives the ID from the relay's
	// identity key, so re-registering after an expired lease returns the same
	// one — which is why a caller that reports each registration must watch
	// this rather than diffing RelayID.
	Registrations uint64 `json:"registrations"`
	// The connection and byte counters cover tunnel streams and, only when
	// Config.ObserveConnections is in effect, direct connections; an
	// unobserved direct session's xray serves clients the engine never sees.
	ActiveConnections int64  `json:"activeConnections"`
	TotalConnections  uint64 `json:"totalConnections"`
	// BytesFromClients/BytesToClients count relayed traffic in both directions
	// across the engine's lifetime (survives supervised restarts).
	BytesFromClients uint64 `json:"bytesFromClients"`
	BytesToClients   uint64 `json:"bytesToClients"`
}

// Events are the engine's callbacks. All are optional and must not block; they
// are invoked from engine goroutines.
type Events struct {
	// OnStatus fires on every phase/registration transition (not on counter
	// changes — poll Status() for live traffic numbers).
	OnStatus func(Status)
	// OnIdentity fires when the relay identity materializes (first generation
	// or confirmation of the seeded one) so the caller can persist it.
	OnIdentity func(Identity)
	// Log receives engine and xray process output lines.
	Log io.Writer
}

// Engine supervises one relay. Use New, then Start/Stop. Safe for
// concurrent use.
type Engine struct {
	mu     sync.Mutex
	cfg    Config
	events Events

	// identityMu serializes prepareIdentity end-to-end, and UpdateConfig with
	// it. Generation cannot run under mu (Reality keys shell out to xray, and
	// OnIdentity is a caller callback), so without this lock two concurrent
	// callers — renders, or a render racing a starting session — could each
	// generate a different identity for the same missing fields, and a
	// preparation in flight across an UpdateConfig would write its stale
	// result over the just-installed configuration. Lock order: identityMu
	// before mu; Events callbacks run with identityMu held and so must not
	// call UpdateConfig.
	identityMu sync.Mutex

	cancel context.CancelFunc
	done   chan struct{}

	phase      Phase
	transport  string
	relayID    string
	label      string
	publicHost string
	publicPort int
	lastErr    string
	onlineAt   time.Time

	// Direct-mode counters (observer events). Tunnel-mode counters live in
	// tunnelStats; Status() sums both (only one transport is active at a time).
	active      atomic.Int64
	total       atomic.Uint64
	bytesFrom   atomic.Uint64
	bytesTo     atomic.Uint64
	tunnelStats tunnel.TrafficStats

	// registrations counts every successful broker registration and hub
	// publication, so callers can see a re-registration that kept the same ID.
	registrations atomic.Uint64

	probeDirect func(context.Context, string, string, string, int, *http.Client) relayruntime.DirectProbeResult
	// newXrayUsers builds the runtime user manager for a session's xray
	// management inbound; nil means the bundled binary's `xray api`. Tests
	// substitute a recorder, which is also what lets a session with xray
	// disabled rotate at all.
	newXrayUsers func(cfg Config, apiAddr string) relayruntime.XrayUserManager
	// hostAddresses lists the host's IPv6 addresses for the access-address
	// check; nil means relayruntime.HostIPv6Addresses. Tests substitute a fake.
	hostAddresses func() ([]relayruntime.HostAddress, error)
	// hostIPv4Addresses and ipv4Routes back the IPv4 access-address check;
	// nil means relayruntime.HostIPv4Addresses and
	// relayruntime.HostIPv4UnicastRoutes. Tests substitute fakes.
	hostIPv4Addresses func() ([]netip.Addr, error)
	ipv4Routes        func() ([]relayruntime.IPv4Route, error)

	// usage holds the usage totals since the engine was created; they
	// survive supervised session restarts. usagePollEvery is how often they
	// are read from xray (zero means usagePollInterval; tests shorten it).
	// dashboardURL is the last usage page link logged, so a re-registration
	// does not repeat it.
	usage          *usageTracker
	usagePollEvery time.Duration
	dashboardURL   string
}

func New(cfg Config, events Events) *Engine {
	if events.Log == nil {
		events.Log = io.Discard
	}
	return &Engine{
		cfg:         cfg.withDefaults(),
		events:      events,
		phase:       PhaseIdle,
		probeDirect: relayruntime.ProbeDirectReachability,
		usage:       newUsageTracker(time.Now()),
	}
}

// relayFlow is the VLESS flow every relay credential carries.
const relayFlow = relay.FlowVision

// Start launches the supervised relay loop. It returns a config validation
// error immediately; runtime failures surface through status (PhaseRetrying
// with LastError). Starting a running engine is a no-op.
func (e *Engine) Start() error {
	e.mu.Lock()
	if e.cancel != nil {
		e.mu.Unlock()
		return nil
	}
	if err := e.cfg.validate(); err != nil {
		e.mu.Unlock()
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.done = make(chan struct{})
	done := e.done
	e.mu.Unlock()

	go e.run(ctx, done)
	return nil
}

// Stop cancels the relay and blocks until the supervisor exits (xray reaped,
// listeners closed). Stopping an idle engine is a no-op.
func (e *Engine) Stop() {
	e.mu.Lock()
	cancel, done := e.cancel, e.done
	e.mu.Unlock()
	if cancel == nil {
		return
	}
	e.setStatus(func() { e.phase = PhaseStopping })
	cancel()
	<-done
}

// Running reports whether Start has been called and Stop has not completed.
func (e *Engine) Running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cancel != nil
}

// UpdateConfig replaces the engine configuration. It only applies while
// stopped; calling it on a running engine returns an error. It waits for any
// in-flight identity preparation (a concurrent RenderXrayConfig generating
// keys) to finish first, so the installed configuration always wins: without
// that, the preparation's writeback would overwrite the new identity with one
// generated from the replaced config.
func (e *Engine) UpdateConfig(cfg Config) error {
	e.identityMu.Lock()
	defer e.identityMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cancel != nil {
		return errors.New("cannot change configuration while the relay is running")
	}
	e.cfg = cfg.withDefaults()
	return nil
}

// Status returns a point-in-time snapshot including live traffic counters.
func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.statusLocked()
}

func (e *Engine) statusLocked() Status {
	ts := e.tunnelStats.Snapshot()
	var startedMs int64
	if !e.onlineAt.IsZero() {
		startedMs = e.onlineAt.UnixMilli()
	}
	return Status{
		Phase:             e.phase,
		Transport:         e.transport,
		RelayID:           e.relayID,
		Label:             e.label,
		PublicHost:        e.publicHost,
		PublicPort:        e.publicPort,
		LastError:         e.lastErr,
		StartedAtMs:       startedMs,
		Registrations:     e.registrations.Load(),
		ActiveConnections: e.active.Load() + ts.ActiveStreams,
		TotalConnections:  e.total.Load() + ts.TotalStreams,
		BytesFromClients:  e.bytesFrom.Load() + ts.BytesFromClients,
		BytesToClients:    e.bytesTo.Load() + ts.BytesToClients,
	}
}

// setStatus applies a mutation under the lock and emits the fresh snapshot.
func (e *Engine) setStatus(mutate func()) {
	e.mu.Lock()
	mutate()
	snap := e.statusLocked()
	onStatus := e.events.OnStatus
	e.mu.Unlock()
	if onStatus != nil {
		onStatus(snap)
	}
}

func (e *Engine) logf(format string, args ...any) {
	fmt.Fprintf(e.events.Log, format+"\n", args...)
}

// run is the supervisor: it re-runs sessions with capped exponential backoff
// until the context is cancelled, so transient failures (broker outage, xray
// crash, network change) self-heal without user action.
func (e *Engine) run(ctx context.Context, done chan struct{}) {
	defer func() {
		e.setStatus(func() {
			e.phase = PhaseIdle
			e.transport = ""
			e.relayID = ""
			e.publicHost = ""
			e.publicPort = 0
			e.onlineAt = time.Time{}
		})
		e.mu.Lock()
		e.cancel = nil
		e.done = nil
		e.mu.Unlock()
		close(done)
	}()

	const backoffMin, backoffMax = 2 * time.Second, time.Minute
	brokerConfig := e.currentConfig()
	if effective, err := brokerConfig.effectiveConfig(); err == nil {
		// Start already validated this exact config, so the error path is
		// unreachable; falling back to the raw config would still keep the
		// foundation bearer/transport guarantees (they key off FoundationToken).
		brokerConfig = effective
	}
	broker := brokerConfig.brokerClient()
	backoff := backoffMin
	for {
		sessionStart := time.Now()
		err := e.runSession(ctx, broker)
		if ctx.Err() != nil {
			return
		}
		// An intentional restart (auto mode picked a better transport, or the
		// public IP moved) is not a failure: restart promptly with fresh backoff
		// and no error surfaced to the UI.
		if errors.Is(err, errReresolve) || errors.Is(err, errPublicIPChanged) {
			backoff = backoffMin
			e.logf("restarting: %v", err)
			e.setStatus(func() {
				e.phase = PhaseStarting
				e.lastErr = ""
			})
			continue
		}
		if err == nil {
			err = errors.New("relay session ended unexpectedly")
		}
		// A session that survived a while earns a fresh backoff: this failure
		// is a new outage, not the same one continuing.
		if time.Since(sessionStart) > 2*time.Minute {
			backoff = backoffMin
		}
		e.logf("relay stopped: %v — retrying in %s", err, backoff)
		e.setStatus(func() {
			e.phase = PhaseRetrying
			e.lastErr = err.Error()
			e.onlineAt = time.Time{}
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > backoffMax {
			backoff = backoffMax
		}
	}
}

// errPublicIPChanged restarts the session so registration re-runs with the
// relay's new address.
var errPublicIPChanged = errors.New("public address changed")

// errReresolve restarts the session because auto mode re-evaluated reachability
// and now prefers a different transport — e.g. a relay host that fell back to the
// hub (or started while the hub was down) is now confirmed directly reachable,
// so it should stop tunnelling and serve directly.
var errReresolve = errors.New("auto mode re-resolved to a different transport")

// detectPublicIPv6 is a package var so tests can stub public-IPv6 detection. It
// is used for the direct-session public-address checks; auto mode never guesses
// direct from it (see autoResolve).
//
// Its argument is the configured access host (or ""), which detection skips:
// the access address sits on the same interface as the primary address but
// must never be advertised as the public host.
var detectPublicIPv6 = relayruntime.DefaultPublicIPv6Address

// autoReprobeInterval is how often auto mode re-evaluates reachability while a
// session runs, so it converges to the right transport after a change (hub
// outage/recovery, a port opening). A var so tests can shorten it.
var autoReprobeInterval = 3 * time.Minute

// accessRecheckInterval is how often a relay with an access host re-checks
// that the address is still configured (see runDirectSession). A var so
// tests can shorten it.
var accessRecheckInterval = 30 * time.Second

const (
	// Automatic probes use Go's generic TCP wildcard (":port"), which selects a
	// dual-stack socket where the OS supports one and safely falls back to the
	// available family on IPv4-only or IPv6-only hosts. A positively probed
	// direct session must use that exact same wildcard strategy: requiring
	// separate tcp6 and tcp4 listeners after a generic probe can otherwise
	// positive-probe on IPv4 and then fail forever on a disabled IPv6 stack.
	automaticDirectListenHost = ""
	// Direct-only mode did not run a nonce probe. Preserve its historical
	// explicit dual-family listener semantics.
	directOnlyListenHost = "::"
	// wssDirectListenHost pins a WSS relay's xray listener to the IPv4
	// wildcard: the colocated sidecar reaches only 127.0.0.1:443, and because
	// WSS bypasses the per-connection observer, xray must own the public
	// listener itself (mirrors cmd/relay's applyWSSFronts default).
	wssDirectListenHost = "0.0.0.0"
)

// directListenHost is the bind host for a direct session's public listener.
// automatic reports whether the transport came from a positive reachability
// probe: the listener must then reproduce the probe's own bind strategy, so
// both callers resolve it through this one function.
func (c Config) directListenHost(automatic bool) string {
	if host := strings.TrimSpace(c.ListenHost); host != "" {
		return host
	}
	if automatic {
		return automaticDirectListenHost
	}
	return directOnlyListenHost
}

// wssListenHost is where a WSS relay's xray binds. It owns the public port
// itself, so a configured listen host applies to it directly; validateWSSFronts
// restricts that to the values the colocated sidecar's 127.0.0.1 dial reaches.
func (c Config) wssListenHost() string {
	if host := strings.TrimSpace(c.ListenHost); host != "" {
		return host
	}
	return wssDirectListenHost
}

// publicPort is the port a direct registration advertises.
func (c Config) publicPort() int {
	if c.PublicPort > 0 {
		return c.PublicPort
	}
	return c.ListenPort
}

// observeConnections reports whether a direct session puts the connection
// observer in front of xray. A connection log needs the observer to exist, so
// it implies observing.
func (c Config) observeConnections() bool {
	return c.ObserveConnections || c.ConnectionLogOutput != nil
}

// xrayPublicListenHost is where an unobserved direct session's xray binds the
// public port. The connection observer expands "::", "dual" and "both" into
// separate IPv6 and IPv4 listeners, but xray binds exactly one address, so
// those aliases (and the empty automatic-probe wildcard) map to "0.0.0.0":
// xray listens through Go's generic "tcp" network, where an unspecified
// address opens one dual-stack socket and falls back to whichever family the
// host has — the same strategy as the automatic probe's ":port". "::" would
// behave the same except on a host with IPv6 disabled, where it fails to bind.
// Any other host is a literal address and binds as given.
func xrayPublicListenHost(host string) string {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "", "::", "dual", "both":
		return "0.0.0.0"
	default:
		return strings.TrimSpace(host)
	}
}

// wssListenHostReachesIPv4Loopback reports whether a WSS relay's xray bind
// accepts the colocated sidecar's 127.0.0.1:443 dial. Empty is the engine's own
// IPv4 wildcard default.
func wssListenHostReachesIPv4Loopback(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "", "0.0.0.0", "127.0.0.1":
		return true
	default:
		return false
	}
}

// automaticPortCandidates returns auto mode's effective ordered list. An empty
// explicit list deliberately preserves the historic generic behavior of probing
// ListenPort only.
func (c Config) automaticPortCandidates() []int {
	ports := c.AutomaticPortCandidates
	if len(ports) == 0 {
		ports = []int{c.ListenPort}
	}
	result := make([]int, 0, len(ports))
	seen := make(map[int]struct{}, len(ports))
	for _, port := range ports {
		if _, duplicate := seen[port]; duplicate {
			continue
		}
		seen[port] = struct{}{}
		result = append(result, port)
	}
	return result
}

// autoResolve decides the transport and selected public port for auto mode.
// Direct mode is chosen ONLY when a probe positively confirms a candidate is
// reachable from the internet — never speculatively. A probe API error means
// reachability cannot be verified, so guessing "direct" could advertise a
// firewalled address. Both an inconclusive API failure and exhausting all
// candidates therefore map to tunnel. Returns ("","",0) when ctx is cancelled.
func (e *Engine) autoResolve(ctx context.Context, cfg Config) (mode, publicHost string, selectedPort int) {
	hubHTTP := relayruntime.DeriveHubHTTPBase(cfg.HubHTTPURL, cfg.HubAddr, !cfg.HubPlaintext)
	probe := e.probeDirect
	if probe == nil {
		probe = relayruntime.ProbeDirectReachability
	}
	for _, port := range cfg.automaticPortCandidates() {
		result := probe(ctx, hubHTTP, cfg.Token, cfg.directListenHost(true), port, e.probeClient(cfg))
		if ctx.Err() != nil {
			return "", "", 0
		}
		switch result.Outcome {
		case relayruntime.DirectProbeReachable:
			e.logf("automatic direct probe on TCP %d: positively reachable at %s",
				port, net.JoinHostPort(result.ObservedHost, strconv.Itoa(port)))
			return ModeDirect, result.ObservedHost, port
		case relayruntime.DirectProbePermissionDenied:
			e.logf("automatic direct probe on TCP %d: local permission denied (%v)", port, result.Err)
		case relayruntime.DirectProbePortInUse:
			e.logf("automatic direct probe on TCP %d: port already in use (%v)", port, result.Err)
		case relayruntime.DirectProbeExternallyUnreachable:
			e.logf("automatic direct probe on TCP %d: externally unreachable or firewalled", port)
		case relayruntime.DirectProbeAPIUnavailable:
			e.logf("automatic direct probe on TCP %d: RelayHub probe API unavailable (%v)", port, result.Err)
			return ModeTunnel, "", 0
		case relayruntime.DirectProbeBindFailed:
			e.logf("automatic direct probe on TCP %d: local bind failed (%v)", port, result.Err)
		case relayruntime.DirectProbeInternalFailure:
			e.logf("automatic direct probe on TCP %d: internal probe failure (%v)", port, result.Err)
			return ModeTunnel, "", 0
		default:
			e.logf("automatic direct probe on TCP %d: unknown probe failure (%v)", port, result.Err)
		}
	}
	return ModeTunnel, "", 0
}

// watchForModeChange runs only in auto mode: it periodically re-resolves the
// reachability decision and signals on ch when the preferred transport differs
// from current, so the supervisor restarts in the better mode. This is what lets
// a directly reachable relay recover to direct after a hub outage instead of
// tunnelling forever, and switch back when reachability changes.
func (e *Engine) watchForModeChange(ctx context.Context, cfg Config, current string, ch chan<- struct{}) {
	ticker := time.NewTicker(autoReprobeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m, _, _ := e.autoResolve(ctx, cfg)
			if ctx.Err() != nil || m == "" || m == current {
				continue
			}
			select {
			case ch <- struct{}{}:
			case <-ctx.Done():
			}
			return
		}
	}
}

func (e *Engine) runSession(ctx context.Context, broker *relayruntime.BrokerClient) error {
	// Re-derive the effective config here as well as in Start's validation:
	// the guard that keeps a foundation posture out of the hub paths (and WSS
	// fronts away from non-foundation registrations) must hold on the runtime
	// path, before autoResolve can transmit anything to a hub.
	cfg, err := e.currentConfig().effectiveConfig()
	if err != nil {
		return err
	}

	e.setStatus(func() {
		e.phase = PhaseStarting
		e.lastErr = ""
	})

	label := cfg.Label
	if label == "" {
		label = relayruntime.GenerateLabel()
	} else {
		normalized, err := relay.NormalizeLabel(label)
		if err != nil {
			return fmt.Errorf("invalid label: %w", err)
		}
		label = normalized
	}
	e.setStatus(func() { e.label = label })

	identity, err := e.prepareIdentity(cfg)
	if err != nil {
		return err
	}

	mode := cfg.Mode
	publicHost := ""
	automatic := false
	if mode == ModeAuto {
		if cfg.HubAddr == "" {
			// No hub configured: direct is the only option.
			mode = ModeDirect
		} else {
			e.setStatus(func() { e.phase = PhaseProbing })
			var selectedPort int
			mode, publicHost, selectedPort = e.autoResolve(ctx, cfg)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if mode == ModeDirect {
				// The probed port is the one confirmed reachable, so it is also
				// the one to advertise; a configured PublicPort described a
				// different, unprobed endpoint.
				cfg.ListenPort, cfg.PublicPort = selectedPort, selectedPort
				automatic = true
				e.logf("directly reachable at %s — using direct mode", net.JoinHostPort(publicHost, strconv.Itoa(cfg.ListenPort)))
			} else {
				e.logf("no automatic direct candidate was positively reachable — using tunnel mode via RelayHub")
			}
		}
	}

	if mode == ModeTunnel {
		return e.runTunnelSession(ctx, cfg, label, identity)
	}
	return e.runDirectSession(ctx, broker, cfg, label, identity, publicHost, cfg.directListenHost(automatic))
}

func (e *Engine) currentConfig() Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg
}

// prepareIdentity fills any missing identity parts (generating Reality keys via
// `xray x25519`), reports the result once, and caches it back into the config
// so later sessions reuse it even if the caller does not persist it. The whole
// flow is serialized (identityMu) and always starts from the freshest stored
// identity rather than the caller's config snapshot, so concurrent callers
// converge on one identity: the first to arrive generates, everyone after
// reads what it cached. cfg contributes only XrayPath.
func (e *Engine) prepareIdentity(cfg Config) (Identity, error) {
	e.identityMu.Lock()
	defer e.identityMu.Unlock()

	e.mu.Lock()
	id := e.cfg.Identity
	e.mu.Unlock()
	generated := false

	if id.ClientID == "" {
		v, err := relayruntime.GenerateUUID()
		if err != nil {
			return Identity{}, fmt.Errorf("generate client ID: %w", err)
		}
		id.ClientID = v
		generated = true
	}
	if id.ShortID == "" {
		v, err := relayruntime.GenerateShortID()
		if err != nil {
			return Identity{}, fmt.Errorf("generate short ID: %w", err)
		}
		id.ShortID = v
		generated = true
	}
	if id.RealityPrivateKey == "" || id.RealityPublicKey == "" {
		keyPair, err := relayruntime.GenerateRealityKeyPair(cfg.XrayPath)
		if err != nil {
			return Identity{}, err
		}
		id.RealityPrivateKey = keyPair.PrivateKey
		id.RealityPublicKey = keyPair.PublicKey
		generated = true
	}
	if _, err := id.identityKey(); err != nil {
		// Missing OR corrupt: regenerate rather than fail. A GUI volunteer has
		// no way to hand-reset a mangled identity.json, and losing ID
		// continuity (a fresh relay ID) is a far better outcome than an app
		// that refuses to start. The regenerated seed is reported through
		// OnIdentity below and persisted, healing the file.
		if id.IdentitySeed != "" {
			e.logf("persisted identity seed was unreadable; generating a new relay identity")
		}
		_, priv, genErr := ed25519.GenerateKey(cryptorand.Reader)
		if genErr != nil {
			return Identity{}, fmt.Errorf("generate identity key: %w", genErr)
		}
		id.IdentitySeed = relay.EncodeIdentitySeed(priv)
		generated = true
	}

	if generated {
		e.mu.Lock()
		e.cfg.Identity = id
		e.mu.Unlock()
		if e.events.OnIdentity != nil {
			e.events.OnIdentity(id)
		}
	}
	return id, nil
}

func (e *Engine) probeClient(cfg Config) *http.Client {
	if cfg.HTTPClient != nil {
		return cfg.HTTPClient
	}
	// The reachability probe hits the hub's HTTPS API, which for a self-signed
	// hub presents the same leaf the tunnel pins. It must apply the SAME trust
	// policy as the tunnel dial (hubTLSClientConfig) — otherwise the probe fails
	// certificate validation, auto mode always falls back to tunnel, and a
	// publicly reachable relay never selects direct mode.
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: hubTLSClientConfig(cfg)},
	}
}

// startXray writes the generated config (0600) and launches xray bound to
// listenHost:listenPort, returning the process handle and its exit channel.
// apiPort > 0 renders the loopback management inbound; staticClient bakes the
// identity's ClientID into the config (a rotating session leaves it out and
// installs every credential at runtime instead).
func (e *Engine) startXray(ctx context.Context, cfg Config, identity Identity, listenHost string, listenPort int, apiPort int, staticClient, usageStats bool) (*exec.Cmd, <-chan error, error) {
	clientID := ""
	if staticClient {
		clientID = identity.ClientID
	}
	xrayConfig, err := relayruntime.BuildXrayConfig(relayruntime.XrayConfigInput{
		ListenHost:        listenHost,
		ListenPort:        listenPort,
		ClientID:          clientID,
		APIPort:           apiPort,
		UsageStats:        usageStats,
		AccessLog:         cfg.XrayAccessLog,
		Flow:              relayFlow,
		Dest:              cfg.RealityDest,
		ServerName:        cfg.ServerName,
		RealityPrivateKey: identity.RealityPrivateKey,
		ShortID:           identity.ShortID,
	})
	if err != nil {
		return nil, nil, err
	}

	configPath := cfg.ConfigPath
	if configPath == "" {
		configPath = filepath.Join(cfg.ConfigDir, "openrung-volunteer-xray.json")
	}
	if err := os.WriteFile(configPath, xrayConfig, 0o600); err != nil {
		return nil, nil, fmt.Errorf("write xray config: %w", err)
	}
	e.logf("wrote xray config to %s", configPath)

	if cfg.DisableXray {
		return nil, make(chan error), nil
	}

	if err := relayruntime.CheckXrayVersion(ctx, cfg.XrayPath); err != nil {
		return nil, nil, err
	}
	cmd := relayruntime.NewXrayCommand(ctx, cfg.XrayPath, "run", "-config", configPath)
	relayruntime.ConfigureBackgroundCommand(cmd)
	logw := e.events.Log
	cmd.Stdout = logw
	cmd.Stderr = logw
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start xray: %w", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	e.logf("started xray (pid %d)", cmd.Process.Pid)
	return cmd, waitCh, nil
}

// RenderXrayConfig builds and returns the xray config JSON without starting
// anything — the engine form of cmd/relay's -print-config-only. Missing
// identity parts are generated (and reported through OnIdentity) exactly as a
// real session would, so the rendered config matches a subsequent Start. Like
// cmd/relay, it renders the canonical direct-form binding: the public port on
// the host an unobserved session's xray binds (dual-family aliases map to one
// wildcard, see xrayPublicListenHost). An observed session instead rebinds
// xray to a reserved loopback port behind the observer, which is resolved at
// runtime and not knowable at render time.
// Tunnel mode renders a freshly reserved loopback binding for the same reason
// cmd/relay does. The render always carries the static client and no
// management inbound: a rotating session's credentials exist only at runtime.
func (e *Engine) RenderXrayConfig() ([]byte, error) {
	// Refuse while running. Identity forking is prevented structurally by
	// prepareIdentity's serialization, but a live observed session binds xray
	// to a runtime-reserved loopback port, so a mid-session render would describe
	// a binding the running relay does not use; refusing keeps the method's
	// "matches a subsequent Start" promise unambiguous.
	if e.Running() {
		return nil, errors.New("cannot render the xray config while the relay is running")
	}
	cfg, err := e.currentConfig().effectiveConfig()
	if err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	identity, err := e.prepareIdentity(cfg)
	if err != nil {
		return nil, err
	}
	listenHost, listenPort := cfg.directListenHost(false), cfg.ListenPort
	switch {
	case cfg.Mode == ModeTunnel:
		host, port, err := relayruntime.ReserveLoopbackTCPPort()
		if err != nil {
			return nil, err
		}
		listenHost, listenPort = host, port
	case len(cfg.WSSFronts) > 0:
		listenHost = cfg.wssListenHost()
	default:
		listenHost = xrayPublicListenHost(listenHost)
	}
	return relayruntime.BuildXrayConfig(relayruntime.XrayConfigInput{
		ListenHost:        listenHost,
		ListenPort:        listenPort,
		ClientID:          identity.ClientID,
		AccessLog:         cfg.XrayAccessLog,
		Flow:              relay.FlowVision,
		Dest:              cfg.RealityDest,
		ServerName:        cfg.ServerName,
		RealityPrivateKey: identity.RealityPrivateKey,
		ShortID:           identity.ShortID,
	})
}

func (e *Engine) runDirectSession(ctx context.Context, broker *relayruntime.BrokerClient, cfg Config, label string, identity Identity, publicHost, listenHost string) error {
	// A probe-observed address (auto mode) wins; otherwise an explicitly
	// configured public host is used verbatim, and only as a last resort is
	// the host's global IPv6 auto-detected.
	usedConfiguredHost := false
	if publicHost == "" && cfg.PublicHost != "" {
		publicHost = cfg.PublicHost
		usedConfiguredHost = true
	}
	if publicHost == "" {
		detected, err := detectPublicIPv6(cfg.AccessHost)
		if err != nil {
			return fmt.Errorf("this computer has no public address the internet can reach (no global IPv6): %w", err)
		}
		publicHost = detected
	}

	wss := len(cfg.WSSFronts) > 0
	observe := !wss && cfg.observeConnections()
	var xrayListenHost string
	var xrayListenPort int
	switch {
	case wss:
		// WSS relays bypass the per-connection observer entirely (mirroring
		// cmd/relay): opaque fallback streams must never create address or
		// byte-count records, so xray owns the public listener directly and the
		// engine's per-connection counters stay at zero.
		xrayListenHost, xrayListenPort = cfg.wssListenHost(), cfg.ListenPort
	case observe:
		// The observer owns the public port and forwards to xray on loopback; it
		// is also the traffic-counter source.
		targetHost, targetPort, err := relayruntime.ReserveLoopbackTCPPort()
		if err != nil {
			return err
		}
		xrayListenHost, xrayListenPort = targetHost, targetPort
	default:
		// Unobserved: xray owns the public port itself, with no proxy hop.
		xrayListenHost, xrayListenPort = xrayPublicListenHost(listenHost), cfg.ListenPort
	}

	// Rotating credentials need xray's management inbound; a static session
	// bakes the identity's client ID into the config exactly as before.
	var credentials *credentialRotation
	var err error
	apiPort := 0
	rotate := !cfg.DisableCredentialRotation
	if rotate && cfg.DisableXray && e.newXrayUsers == nil {
		// Nothing here manages the xray that will serve this relay, so a
		// derived credential would be advertised without anything accepting
		// it. Serve the static one, which -print-config-only renders.
		rotate = false
		e.logf("xray is not run by this relay: serving the static client ID (rotating credentials need the managed xray)")
	}
	if rotate {
		apiPort, err = reserveIPv4LoopbackPort()
		if err != nil {
			return err
		}
		apiAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(apiPort))
		newUsers := e.newXrayUsers
		if newUsers == nil {
			newUsers = defaultXrayUsers
		}
		credentials, err = newCredentialRotation(identity, cfg.CredentialEpoch, newUsers(cfg, apiAddr), e.logf)
		if err != nil {
			return fmt.Errorf("credential rotation: %w", err)
		}
		if cfg.Identity.ClientID != "" {
			e.logf("credential rotation is on: the configured static client ID is not served (set OPENRUNG_CREDENTIAL_ROTATION=off to keep it)")
		}
	}

	// Usage counters ride the same managed xray: without its management
	// inbound there is nothing to read them through.
	var usageReader relayruntime.XrayUsageReader
	if credentials != nil && !cfg.DisableUsageStats {
		usageReader, _ = credentials.users.(relayruntime.XrayUsageReader)
	}

	xrayCmd, xrayErr, err := e.startXray(ctx, cfg, identity, xrayListenHost, xrayListenPort, apiPort, credentials == nil, usageReader != nil)
	if err != nil {
		return err
	}
	defer stopProcess(xrayCmd, xrayErr)

	registerClientID := identity.ClientID
	if credentials != nil {
		if err := credentials.install(ctx, time.Now()); err != nil {
			return fmt.Errorf("%w: %w", errCredentialInstall, err)
		}
		registerClientID = credentials.announce(ctx, time.Now())
		e.logf("credential rotation is on (period %s)", credentials.schedule.Period())
	}

	var observerErr <-chan error
	if observe {
		// Per-connection lines include client IPs; unless the caller opted into
		// console connection logging (ConnectionLogOutput) they go nowhere, and
		// the engine surfaces aggregate counters instead. The observer writes
		// from one goroutine per connection, so the caller's writer is wrapped
		// in a lock to honour the field's no-concurrency-requirement contract.
		output := io.Writer(io.Discard)
		if cfg.ConnectionLogOutput != nil {
			output = &lockedWriter{w: cfg.ConnectionLogOutput}
		}
		observer := &relayruntime.ConnectionObserver{
			ListenHost: listenHost,
			ListenPort: cfg.ListenPort,
			TargetHost: xrayListenHost,
			TargetPort: xrayListenPort,
			Output:     output,
			Events: &relayruntime.ConnectionEvents{
				Opened: func(uint64, string) {
					e.active.Add(1)
					e.total.Add(1)
				},
				Closed: func(_ uint64, _ string, _ time.Duration, fromClient, toClient int64) {
					e.active.Add(-1)
					e.bytesFrom.Add(uint64(fromClient))
					e.bytesTo.Add(uint64(toClient))
				},
			},
		}
		observerCtx, cancelObserver := context.WithCancel(ctx)
		defer cancelObserver()
		observerErr, err = observer.Start(observerCtx)
		if err != nil {
			return fmt.Errorf("listen on port %d: %w", cfg.ListenPort, err)
		}
		e.logf("listening for direct connections on TCP %d", cfg.ListenPort)
	} else {
		e.logf("xray is listening for direct connections on TCP %d", cfg.ListenPort)
	}

	e.setStatus(func() { e.phase = PhaseRegistering })

	identityKey, err := identity.identityKey()
	if err != nil {
		return err
	}
	if wss {
		// The broker derives the relay ID the colocated sidecar is pinned to
		// from the identity seed, so a WSS registration must use exactly the
		// explicit stable seed — never a healed or regenerated identity.
		configured, seedErr := relay.ParseIdentitySeed(cfg.Identity.IdentitySeed)
		if seedErr != nil || !configured.Equal(identityKey) {
			return errors.New("prepared WSS relay identity does not match the explicit stable identity seed")
		}
	}
	req := relay.RegisterRequest{
		PublicHost:       publicHost,
		PublicPort:       cfg.publicPort(),
		Protocol:         relay.ProtocolVLESSRealityVision,
		ClientID:         registerClientID,
		RealityPublicKey: identity.RealityPublicKey,
		ShortID:          identity.ShortID,
		ServerName:       cfg.ServerName,
		Flow:             relay.FlowVision,
		ExitMode:         relay.ExitModeDirect,
		MaxSessions:      cfg.MaxSessions,
		MaxMbps:          cfg.MaxMbps,
		RelayVersion:     cfg.Version,
		Label:            label,
		OperatorContact:  strings.TrimSpace(cfg.OperatorContact),
		NodeClass:        cfg.NodeClass,
		Transport:        relay.TransportDirect,
		WSSFronts:        slices.Clone(cfg.WSSFronts),
	}
	// Per-client credentials ride the managed xray rotation already drives;
	// a static session has nothing to install them with.
	if credentials != nil && !cfg.DisableAccessLeases {
		req.LeaseSync = relay.LeaseSyncVersion
	}
	// Every register call — initial and after an expired lease — signs a fresh
	// proof over the final request fields, so the proof never ages out within
	// a session. A WSS registration additionally signs the capability proof
	// with the same expiry, binding the exact front list to this identity.
	signedReq := func() (relay.RegisterRequest, error) {
		signed := req
		signed.AccessHost = e.verifiedAccessHost(cfg, signed.PublicHost)
		expiresAt := time.Now().Add(relay.IdentityProofTTLDirect)
		signed.IdentityPublicKey, signed.IdentityProof, signed.IdentityExpiresAt =
			relay.SignIdentity(identityKey, signed, expiresAt)
		if len(signed.WSSFronts) > 0 {
			var signErr error
			signed.WSSCapabilityProof, signed.WSSCapabilityExpiresAt, signErr =
				relay.SignWSSCapability(identityKey, signed, expiresAt)
			if signErr != nil {
				return relay.RegisterRequest{}, fmt.Errorf("sign WSS capability: %w", signErr)
			}
		}
		return signed, nil
	}
	signed, err := signedReq()
	if err != nil {
		return err
	}
	desc, err := registerWithRetry(ctx, broker, signed)
	if err != nil {
		return err
	}
	if err := verifyRegisteredDescriptor(signed, desc, identityKey); err != nil {
		return err
	}
	// The access host the broker currently holds for this registration.
	registeredAccess := signed.AccessHost
	e.logf("registered with the broker as %q (%s) at %s", desc.Label, desc.ID,
		net.JoinHostPort(desc.PublicHost, strconv.Itoa(desc.PublicPort)))
	e.logDashboardURL(desc.DashboardURL)
	if usageReader != nil {
		e.usage.sessionStarted(!observe && !wss)
		usageCtx, stopUsage := context.WithCancel(ctx)
		usageDone := make(chan struct{})
		go func() {
			defer close(usageDone)
			interval := e.usagePollEvery
			if interval <= 0 {
				interval = usagePollInterval
			}
			e.usage.poll(usageCtx, usageReader, interval, e.logf)
		}()
		defer func() { stopUsage(); <-usageDone }()
	}
	if credentials != nil {
		credentials.confirm(time.Now(), desc.ClientID)
	}
	e.registrations.Add(1)
	// goOnline publishes the registration-time endpoint. It takes a copy of
	// the descriptor because the lease syncer may call it from its own
	// goroutine while the heartbeat below is already re-registering.
	registered := desc
	goOnline := func() {
		e.setStatus(func() {
			e.phase = PhaseOnline
			e.transport = relay.TransportDirect
			e.relayID = registered.ID
			e.publicHost = registered.PublicHost
			e.publicPort = registered.PublicPort
			e.lastErr = ""
			e.onlineAt = time.Now()
		})
	}
	// A lease-capable session is online once the relay has applied its first
	// lease set (possibly empty) — a status-only transition: the broker
	// hands clients a credential for this relay only after the poll that
	// follows the apply has acknowledged it, and that poll goes out at once.
	// The syncer is its own goroutine — its poll blocks for the broker's
	// hold — and shares the session's (ID, token) through leaseSess, which
	// the heartbeat refreshes on re-registration. A broker that did not echo
	// the capability (it does not speak this lease sync protocol) leaves the
	// session serving the shared credential only. The decision is
	// re-evaluated after every registration: a broker upgraded mid-session
	// starts echoing the capability on the next re-registration and the
	// syncer starts then; one that stops echoing it ends the syncer, which
	// removes the leases it installed.
	// One lease worker lives for the whole session (started lazily on the
	// first registration that confirms the capability) and is switched
	// between synchronising and draining, so a withdrawn capability keeps
	// retrying removals and expiring leases until nothing is installed
	// rather than abandoning credentials with their expiry worker gone.
	var onlineOnce sync.Once
	leaseSess := &leaseSession{}
	// leaseRenegotiate carries the syncer's request to register again after
	// the broker answered a lease poll in another protocol (it was rolled
	// back or replaced); the heartbeat loop below serves it.
	leaseRenegotiate := make(chan struct{}, 1)
	var syncer *leaseSync
	var stopLeases func()
	defer func() {
		if stopLeases != nil {
			stopLeases()
		}
	}()
	ensureLeaseSync := func(registered relay.Descriptor) {
		leaseSess.set(registered.ID, registered.LeaseToken)
		capable := credentials != nil && registered.LeaseCapable
		if capable && syncer == nil {
			syncer = newLeaseSync(broker, leaseSess, credentials.users, cfg.HeartbeatInterval, e.logf)
			syncer.onApplied = func() { onlineOnce.Do(goOnline) }
			syncer.onMismatch = func() {
				select {
				case leaseRenegotiate <- struct{}{}:
				default:
				}
			}
			leaseCtx, cancelLeases := context.WithCancel(ctx)
			leaseDone := make(chan struct{})
			go func() {
				defer close(leaseDone)
				syncer.run(leaseCtx)
			}()
			stopLeases = func() { cancelLeases(); <-leaseDone }
		}
		if syncer != nil {
			if capable != syncer.isActive() {
				if capable {
					e.logf("access leases are on: installing broker-issued per-client credentials")
				} else {
					e.logf("the broker no longer confirms access leases; removing installed per-client credentials")
				}
			}
			syncer.setActive(capable)
		}
		if !capable {
			if req.LeaseSync != 0 {
				e.logf("the broker did not confirm access leases; serving the shared credential only")
			}
			onlineOnce.Do(goOnline)
		}
	}
	ensureLeaseSync(desc)

	heartbeat := time.NewTicker(cfg.HeartbeatInterval)
	defer heartbeat.Stop()
	// reRegisterErr carries a fail-closed re-registration verdict out of the
	// heartbeat closure to end the session.
	var reRegisterErr error
	// Home IPv6 prefixes rotate; re-detect periodically and restart the session
	// (fresh registration) when the address moves, because heartbeats never
	// update public_host broker-side. The comparison must be like-against-like:
	// publicHost may be a hub-observed source address (in auto mode it can even
	// be IPv4, or an OS temporary/privacy IPv6), which would never equal the
	// locally-enumerated address and would restart the session every tick. So
	// we baseline against the same source the recheck uses, and only when it
	// yields an address at all (no global IPv6 ⇒ nothing to watch here).
	const ipRecheckInterval = 5 * time.Minute
	// An explicitly configured public host is pinned — rotation of the host's
	// auto-detected IPv6 addresses is irrelevant to it — so the recheck only
	// arms when the registered address actually came from detection.
	ipBaseline := ""
	if !usedConfiguredHost {
		ipBaseline, _ = detectPublicIPv6(cfg.AccessHost)
	}
	ipRecheck := time.NewTicker(ipRecheckInterval)
	defer ipRecheck.Stop()

	// reRegister replaces this session's registration in place — xray, the
	// lease syncer and the heartbeat carry on — signing a fresh request, so
	// the access host is re-verified too. what names the cause in the logs.
	reRegister := func(now time.Time, what string) bool {
		reSigned, signErr := signedReq()
		if signErr != nil {
			e.logf("%s failed: %v", what, signErr)
			return false
		}
		updated, regErr := broker.Register(ctx, reSigned)
		if regErr != nil {
			e.logf("%s failed: %v", what, regErr)
			return false
		}
		if verifyErr := verifyRegisteredDescriptor(reSigned, updated, identityKey); verifyErr != nil {
			// Fail closed like the initial registration: the broker-side
			// lease now exists in a state this relay refuses to serve in
			// (unattested class, tampered fronts), so end the session and
			// surface the error instead of staying online mislabeled and
			// re-registering at heartbeat cadence forever.
			reRegisterErr = fmt.Errorf("%s: %w", what, verifyErr)
			return false
		}
		desc = updated
		registeredAccess = reSigned.AccessHost
		ensureLeaseSync(desc)
		e.logf("re-registered with the broker as %q (%s)", desc.Label, desc.ID)
		e.logDashboardURL(desc.DashboardURL)
		if credentials != nil {
			credentials.confirm(now, desc.ClientID)
		}
		// The ID is derived from the identity key and so is unchanged
		// here; the counter is what tells a caller this happened.
		e.registrations.Add(1)
		e.setStatus(func() { e.relayID = desc.ID })
		return true
	}

	// The access address can disappear after registration (a network
	// manager reconfiguring the interface drops addresses it does not own),
	// and the broker would keep handing it out. Re-check it on a short
	// cadence and re-register whenever the advertisable value changes, so a
	// missing address is withdrawn within one interval and a restored one is
	// advertised again. Only a relay configured with an access host checks.
	var accessRecheckC <-chan time.Time
	if strings.TrimSpace(cfg.AccessHost) != "" {
		accessRecheck := time.NewTicker(accessRecheckInterval)
		defer accessRecheck.Stop()
		accessRecheckC = accessRecheck.C
	}
	recheckAccessHost := func() {
		access, checkErr := e.checkAccessHost(cfg, req.PublicHost)
		usable := ""
		if checkErr == nil {
			usable = access
		}
		if usable == registeredAccess {
			return
		}
		if usable == "" {
			e.logf("access host %s is no longer usable (%v); re-registering without it", access, checkErr)
		} else {
			e.logf("access host %s is usable again; re-registering with it", access)
		}
		at := time.Now()
		if credentials != nil {
			req.ClientID = credentials.announce(ctx, at)
			defer credentials.retire(ctx, at)
		}
		reRegister(at, "re-register for the access host")
	}

	// renegotiateLeases registers again so the broker's echo of lease_sync
	// decides, afresh, whether this session synchronises leases. The first
	// renegotiation runs at once; later ones wait until a heartbeat interval
	// has passed since the last, because each mints a new lease token and
	// removes the installed leases, and a broker that keeps confirming the
	// capability while answering polls in another protocol (two versions
	// behind one address) would otherwise drive a loop as fast as round
	// trips allow. The syncer stays drained meanwhile, so nothing polls. A
	// renegotiation that is due or that failed runs on the next heartbeat
	// tick in place of the heartbeat (a registration renews like one), so a
	// broker outage at the wrong moment cannot leave leases off for good.
	renegotiatePending := false
	var lastRenegotiation time.Time
	renegotiationDue := func(now time.Time) bool {
		return lastRenegotiation.IsZero() || now.Sub(lastRenegotiation) >= cfg.HeartbeatInterval
	}
	renegotiateLeases := func() {
		at := time.Now()
		lastRenegotiation = at
		if credentials != nil {
			req.ClientID = credentials.announce(ctx, at)
			defer credentials.retire(ctx, at)
		}
		renegotiatePending = !reRegister(at, "re-register to renegotiate lease sync")
	}

	// One heartbeat, shared by the ticker and the rotation boundary. A rotating
	// session announces the newest accepted credential, learns which one the
	// broker now serves, and only then retires the rest — so a credential the
	// directory may still hand out is never dropped first.
	sendHeartbeat := func() {
		now := time.Now()
		clientID := ""
		if credentials != nil {
			clientID = credentials.announce(ctx, now)
			// Retirement runs on every exit — success, failed heartbeat, or a
			// re-registration that did not go through — so stale buckets never
			// accumulate and the last confirmed credential cannot outlive
			// brokerSilenceGrace through any failure path.
			defer func() { credentials.retire(ctx, now) }()
		}
		var usage *relay.UsageReport
		if usageReader != nil {
			usage = e.usage.report(now)
		}
		resp, err := broker.Heartbeat(ctx, desc.ID, desc.LeaseToken, clientID, usage)
		if err == nil {
			if credentials != nil {
				credentials.confirm(now, resp.ClientID)
			}
			return
		}
		if !relayruntime.IsRelayNotFound(err) {
			e.logf("heartbeat failed: %v", err)
			return
		}
		if clientID != "" {
			req.ClientID = clientID
		}
		reRegister(now, "re-register after expired lease")
	}

	// The rotation timer fires at each bucket boundary and heartbeats at once,
	// so the broker serves the new credential within seconds rather than at
	// the next tick. A static session never arms it (nil channel).
	var rotation *time.Timer
	var rotationC <-chan time.Time
	if credentials != nil {
		rotation = time.NewTimer(time.Until(credentials.nextRotation(time.Now())))
		defer rotation.Stop()
		rotationC = rotation.C
	}

	for {
		if reRegisterErr != nil {
			return reRegisterErr
		}
		select {
		case <-ctx.Done():
			return nil
		case <-rotationC:
			sendHeartbeat()
			rotation.Reset(time.Until(credentials.nextRotation(time.Now())))
		case err := <-xrayErr:
			if err == nil {
				return errors.New("xray exited")
			}
			return fmt.Errorf("xray exited: %w", err)
		case err, ok := <-observerErr:
			if !ok {
				observerErr = nil
				continue
			}
			if err != nil {
				return fmt.Errorf("connection listener stopped: %w", err)
			}
		case <-ipRecheck.C:
			detected, err := detectPublicIPv6(cfg.AccessHost)
			if err == nil && ipBaseline != "" && detected != ipBaseline {
				e.logf("public IPv6 changed %s → %s; re-registering", ipBaseline, detected)
				return errPublicIPChanged
			}
		case <-accessRecheckC:
			recheckAccessHost()
		case <-leaseRenegotiate:
			if renegotiationDue(time.Now()) {
				renegotiateLeases()
			} else {
				renegotiatePending = true
			}
		case <-heartbeat.C:
			if renegotiatePending && renegotiationDue(time.Now()) {
				renegotiateLeases()
			} else {
				sendHeartbeat()
			}
		}
	}
}

// logDashboardURL logs the operator's usage page link the broker returned at
// registration, once per distinct link. The link carries the page's access
// token, so it goes only to the relay's own log.
func (e *Engine) logDashboardURL(link string) {
	if link == "" {
		return
	}
	e.mu.Lock()
	seen := e.dashboardURL == link
	e.dashboardURL = link
	e.mu.Unlock()
	if !seen {
		e.logf("usage page: %s", link)
	}
}

// registerWithRetry gives startup registration a few tries with short backoff
// (honouring 429 Retry-After) before failing the session to the supervisor.
func registerWithRetry(ctx context.Context, broker *relayruntime.BrokerClient, req relay.RegisterRequest) (relay.Descriptor, error) {
	const attempts = 3
	backoff := 2 * time.Second
	var lastErr error
	for i := 0; i < attempts; i++ {
		desc, err := broker.Register(ctx, req)
		if err == nil {
			return desc, nil
		}
		if ctx.Err() != nil {
			return relay.Descriptor{}, ctx.Err()
		}
		lastErr = err
		wait := backoff
		var apiErr *relayruntime.APIError
		if errors.As(err, &apiErr) && apiErr.RetryAfter != "" {
			if secs, parseErr := strconv.Atoi(apiErr.RetryAfter); parseErr == nil && secs > 0 {
				wait = time.Duration(secs) * time.Second
			}
		}
		select {
		case <-ctx.Done():
			return relay.Descriptor{}, ctx.Err()
		case <-time.After(wait):
		}
		backoff *= 2
	}
	return relay.Descriptor{}, fmt.Errorf("register with broker: %w", lastErr)
}

// verifyRegisteredDescriptor applies cmd/relay's fail-closed checks to a
// successful registration response, for the initial registration and every
// re-registration after an expired lease alike.
func verifyRegisteredDescriptor(req relay.RegisterRequest, desc relay.Descriptor, identityKey ed25519.PrivateKey) error {
	// A broker that predates node_class drops the field and answers 201 with
	// no class attested; without this check the relay would silently serve
	// mislabeled as a volunteer-class relay.
	if req.NodeClass == relay.NodeClassFoundation && desc.NodeClass != relay.NodeClassFoundation {
		return fmt.Errorf("broker attested node_class %q instead of %q: the broker likely predates node_class support; upgrade it, or drop the foundation class to serve as a volunteer-class relay", desc.NodeClass, relay.NodeClassFoundation)
	}
	if !slices.Equal(desc.WSSFronts, req.WSSFronts) {
		return errors.New("broker did not echo the exact signed per-relay WSS fronts; refusing to start WSS advertisement")
	}
	if len(req.WSSFronts) > 0 {
		expectedRelayID := relay.DeriveRelayID(identityKey.Public().(ed25519.PublicKey))
		if desc.ID != expectedRelayID {
			return errors.New("broker returned a relay ID that does not match the stable WSS relay identity")
		}
	}
	return nil
}

func (e *Engine) runTunnelSession(ctx context.Context, cfg Config, label string, identity Identity) error {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	loopHost, loopPort, err := relayruntime.ReserveLoopbackTCPPort()
	if err != nil {
		return err
	}

	xrayCmd, xrayErr, err := e.startXray(sessionCtx, cfg, identity, loopHost, loopPort, 0, true, false)
	if err != nil {
		return err
	}
	defer stopProcess(xrayCmd, xrayErr)

	e.setStatus(func() { e.phase = PhaseRegistering })

	identityKey, err := identity.identityKey()
	if err != nil {
		return err
	}
	hello := tunnel.HelloFrame{
		Token:            cfg.Token,
		RealityPublicKey: identity.RealityPublicKey,
		ShortID:          identity.ShortID,
		ServerName:       cfg.ServerName,
		ClientID:         identity.ClientID,
		Flow:             relay.FlowVision,
		ExitMode:         relay.ExitModeDirect,
		MaxSessions:      cfg.MaxSessions,
		MaxMbps:          cfg.MaxMbps,
		Label:            label,
		RelayVersion:     cfg.Version,
		StreamTyping:     true,
		PunchCapable:     cfg.PunchCapable,
	}
	client := &tunnel.Client{
		HubAddr:   cfg.HubAddr,
		TLSConfig: hubTLSConfig(cfg),
		Hello:     hello,
		// Each reconnect signs a fresh identity proof, so the hub always holds
		// one with the full tunnel TTL ahead of it.
		RefreshHello: func() tunnel.HelloFrame {
			signed := hello
			tunnel.SignHello(identityKey, &signed, time.Now().Add(relay.IdentityProofTTLTunnel))
			return signed
		},
		TargetHost: loopHost,
		TargetPort: loopPort,
		Stats:      &e.tunnelStats,
		OnRegistered: func(ack tunnel.HelloAckFrame) {
			e.logf("relay published via hub at %s", net.JoinHostPort(ack.PublicHost, strconv.Itoa(ack.PublicPort)))
			e.registrations.Add(1)
			e.setStatus(func() {
				e.phase = PhaseOnline
				e.transport = relay.TransportTunnel
				e.relayID = ack.RelayID
				e.publicHost = ack.PublicHost
				e.publicPort = ack.PublicPort
				e.lastErr = ""
				if e.onlineAt.IsZero() {
					e.onlineAt = time.Now()
				}
			})
		},
		OnDisconnected: func(err error, retryIn time.Duration) {
			if err != nil {
				e.logf("hub connection lost (%v); reconnecting in %s", err, retryIn)
			}
			e.setStatus(func() {
				e.phase = PhaseRegistering
				if err != nil {
					e.lastErr = err.Error()
				}
			})
		},
	}

	clientDone := make(chan error, 1)
	go func() { clientDone <- client.Run(sessionCtx) }()
	e.logf("connecting to relay hub %s", cfg.HubAddr)

	// In auto mode, keep re-checking whether this relay host could serve directly
	// and switch off the hub when it can — so a hub outage or a newly-opened
	// port doesn't leave a directly reachable relay tunnelling forever.
	becameDirect := make(chan struct{}, 1)
	if cfg.Mode == ModeAuto {
		watcherDone := make(chan struct{})
		go func() {
			defer close(watcherDone)
			e.watchForModeChange(sessionCtx, cfg, ModeTunnel, becameDirect)
		}()
		// A session restart must not leave its reprobe goroutine observing
		// stale configuration (or racing test/runtime interval changes).
		defer func() {
			cancel()
			<-watcherDone
		}()
	}

	select {
	case <-ctx.Done():
		cancel()
		<-clientDone
		return nil
	case <-becameDirect:
		e.logf("switching from tunnel to direct mode")
		cancel()
		<-clientDone
		return errReresolve
	case err := <-xrayErr:
		cancel()
		<-clientDone
		if err != nil {
			return fmt.Errorf("xray exited: %w", err)
		}
		return errors.New("xray exited")
	case err := <-clientDone:
		if err != nil {
			return fmt.Errorf("hub connection stopped: %w", err)
		}
		return errors.New("hub connection stopped")
	}
}

// hubTLSConfig is the TLS config for the tunnel control dial: the shared hub
// trust policy plus the ServerName the raw TLS dialer needs. nil means plaintext
// (test/dev only).
func hubTLSConfig(cfg Config) *tls.Config {
	if cfg.HubPlaintext {
		return nil
	}
	host, _, err := net.SplitHostPort(cfg.HubAddr)
	if err != nil {
		host = cfg.HubAddr
	}
	tc := hubTLSClientConfig(cfg)
	// Explicit for the raw tls.Dialer (the probe's HTTP transport sets this
	// per-request from the URL instead). Ignored on the pinned path, which
	// verifies the leaf by fingerprint rather than hostname.
	tc.ServerName = host
	return tc
}

// hubTLSClientConfig is the single source of truth for how the relay trusts
// the hub's TLS certificate, shared by the tunnel control dial (hubTLSConfig)
// and the reachability probe's HTTP client (probeClient). When a fingerprint is
// pinned it verifies the exact leaf (the hub self-signs on a bare IP, so
// CA/hostname verification cannot succeed); otherwise it honours HubInsecure
// (test-only), else standard verification. It sets no ServerName, so each caller
// can supply its own. Returns a fresh config per call — callers may mutate it.
func hubTLSClientConfig(cfg Config) *tls.Config {
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if pin := normalizeFingerprint(cfg.HubCertFingerprint); pin != "" {
		// Skip the chain/hostname check and require the presented leaf to match
		// the expected SHA-256. MITM-proof without a CA — a forged cert has a
		// different key and therefore a different fingerprint.
		tc.InsecureSkipVerify = true //nolint:gosec // not insecure: VerifyPeerCertificate pins the exact leaf below
		tc.VerifyPeerCertificate = pinnedLeafVerifier(pin)
		return tc
	}
	tc.InsecureSkipVerify = cfg.HubInsecure //nolint:gosec // test-only, mirrors cmd/relay -hub-insecure
	return tc
}

// normalizeFingerprint lowercases a SHA-256 hex fingerprint and strips the
// colon/space separators that openssl-style output uses, so "AB:CD:.." and
// "abcd.." compare equal.
func normalizeFingerprint(fp string) string {
	fp = strings.ToLower(strings.TrimSpace(fp))
	fp = strings.ReplaceAll(fp, ":", "")
	fp = strings.ReplaceAll(fp, " ", "")
	return fp
}

// pinnedLeafVerifier returns a tls VerifyPeerCertificate that accepts the
// connection only when the leaf certificate's SHA-256 equals want.
func pinnedLeafVerifier(want string) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return errors.New("hub presented no TLS certificate")
		}
		sum := sha256.Sum256(rawCerts[0])
		got := hex.EncodeToString(sum[:])
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			return fmt.Errorf("hub certificate fingerprint mismatch (expected %s, got %s)", want, got)
		}
		return nil
	}
}

// lockedWriter serializes writes from the observer's per-connection
// goroutines onto the caller-supplied ConnectionLogOutput, so the caller's
// writer does not need to be goroutine-safe. Each observer line arrives as a
// single Write call, so lines never interleave.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// stopProcess interrupts the xray child and escalates to Kill; nil cmd (xray
// disabled) is a no-op.
func stopProcess(cmd *exec.Cmd, errCh <-chan error) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		// Windows has no Interrupt for child processes; go straight to Kill.
		_ = cmd.Process.Kill()
	}
	select {
	case <-errCh:
		return
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
	}
	select {
	case <-errCh:
	case <-time.After(time.Second):
	}
}
