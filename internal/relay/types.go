// Package relay is the broker's server-side relay model: registration and
// heartbeat requests, identity and WSS-capability proofs, and the directory
// types the broker serializes. The client-facing half of the schema — the
// decoded descriptor and list-response models plus the shared wire constants
// and their rationale — was promoted to brokerapi/relay_schema.go (ADR-001
// D3) so fetchable clients can consume it; this package aliases those
// constants so both sides keep the same literals, and the cross-repo
// relay_decode contract vectors pin that both models decode the same
// directory bytes the same way.
package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode"

	"github.com/openrung/openrung/brokerapi"
	"github.com/openrung/openrung/wsscore"
)

const (
	ProtocolVLESSRealityVision = brokerapi.ProtocolVLESSRealityVision
	FlowVision                 = brokerapi.FlowVision
	ExitModeDirect             = brokerapi.ExitModeDirect
	ExitModeDedicated          = brokerapi.ExitModeDedicated
	TransportDirect            = brokerapi.TransportDirect
	TransportTunnel            = brokerapi.TransportTunnel

	// WSSProtocolVersion is the opaque Reality-over-WebSocket protocol spoken
	// between a desktop client's loopback adapter and a relay-local sidecar.
	// Unknown versions are ignored so direct Reality remains backward-compatible.
	WSSProtocolVersion = wsscore.ProtocolVersion

	ChannelAPI       = brokerapi.ChannelAPI
	ChannelInventory = brokerapi.ChannelInventory

	NodeClassFoundation = brokerapi.NodeClassFoundation
	NodeClassVolunteer  = brokerapi.NodeClassVolunteer
)

type RegisterRequest struct {
	PublicHost       string `json:"public_host"`
	PublicPort       int    `json:"public_port"`
	Protocol         string `json:"protocol"`
	ClientID         string `json:"client_id"`
	RealityPublicKey string `json:"reality_public_key"`
	ShortID          string `json:"short_id"`
	ServerName       string `json:"server_name"`
	Flow             string `json:"flow"`
	ExitMode         string `json:"exit_mode"`
	MaxSessions      int    `json:"max_sessions"`
	MaxMbps          int    `json:"max_mbps"`
	RelayVersion     string `json:"relay_version"`
	Label            string `json:"label,omitempty"`
	// OperatorContact is the email address the operator asked to be reached
	// at about this relay. Optional, private registration material: the broker stores it for the operator views and
	// never serves it in the public directory. Not bound by the identity
	// statement, so relays that predate it register unchanged.
	OperatorContact string `json:"operator_contact,omitempty"`
	// NodeClass declares who operates this relay: NodeClassVolunteer (the
	// default when empty) or NodeClassFoundation. A foundation claim is only
	// honored when the request presents the broker's foundation token;
	// otherwise registration is rejected, so the class can never be
	// self-granted.
	NodeClass string `json:"node_class,omitempty"`
	Transport string `json:"transport,omitempty"`
	// HubAuthorized is set only by the broker after matching the hub's
	// credential, transport, public host and assigned port range.
	HubAuthorized bool `json:"-"`
	// PunchCapable reports that this relay can attempt a direct NAT-hole-punched
	// path (client<->relay) via the hub's punch coordinator, bypassing the
	// hub data path. Only tunnel-transport relays set it. Clients that do not
	// understand it ignore it and use the advertised public endpoint as today.
	PunchCapable bool `json:"punch_capable,omitempty"`
	// PunchEndpoint is the hub's punch coordinator HTTP(S) base URL (e.g.
	// "https://203.0.113.1:9444"). The client uses it verbatim instead of
	// deriving one from PublicHost, so the scheme/host/port match the hub's
	// actual listener. Empty means "derive http://PublicHost:9444".
	PunchEndpoint string `json:"punch_endpoint,omitempty"`
	// WSSFronts are CDN URLs that terminate at this exact relay's local WSS
	// sidecar. The broker accepts them only from a direct-mode Foundation relay
	// on public port 443 with a stable identity, then includes them in the
	// signed directory. They never describe a shared router or another relay.
	WSSFronts []WSSFrontDescriptor `json:"wss_fronts,omitempty"`
	// WSSCapabilityProof is a separate identity-key signature over this
	// registration plus the ordered WSSFronts list. It deliberately does not
	// alter the deployed relay-identity-v1 statement. All capability fields must
	// travel together and are private registration material, not directory data.
	WSSCapabilityProof     string `json:"wss_capability_proof,omitempty"`
	WSSCapabilityExpiresAt string `json:"wss_capability_expires_at,omitempty"`
	// ExitHost is set by the relay hub for tunnel-transport registrations: the
	// relay's source IP as observed on its control connection, i.e. where
	// tunneled traffic actually exits. The broker uses it only to geolocate the
	// relay (instead of PublicHost, which is the hub for tunnel transport) and
	// never serves it to clients. Rejected for direct transport, where
	// PublicHost already is the exit.
	ExitHost string `json:"exit_host,omitempty"`
	// IdentityPublicKey/IdentityProof/IdentityExpiresAt carry the optional
	// stable-identity proof (spec openrung-relay-identity-v1, see identity.go).
	// All three travel together; a registration without them keeps the legacy
	// random relay ID. Old brokers ignore these unknown fields, so a new relay
	// registers fine (with a random ID) during a rolling deploy.
	IdentityPublicKey string `json:"identity_public_key,omitempty"`
	IdentityProof     string `json:"identity_proof,omitempty"`
	IdentityExpiresAt string `json:"identity_expires_at,omitempty"`
	// LeaseSync declares that this relay installs broker-issued per-client
	// credentials (access leases) and names the lease sync protocol it
	// speaks: LeaseSyncVersion, or 0 for none. It is a registration-time
	// capability only: heartbeats do not carry it, the identity statement
	// does not bind it, and the broker echoes the version it accepted in the
	// registration response (lease_sync) so the relay starts its syncer only
	// against a broker that speaks the same protocol. A broker accepts only
	// its own version, so a relay declaring another one (or the retired
	// access_leases flag, which brokers now ignore) registers without the
	// capability. Only identity-bearing registrations can be lease-capable,
	// because the sync endpoint authenticates with the registration's lease
	// token.
	LeaseSync int `json:"lease_sync,omitempty"`
	// AccessHost is an optional IPv4 or IPv6 literal, distinct from
	// PublicHost, that the relay serves on the same listener and that the
	// broker may hand out in place of PublicHost in its access answer
	// (ADR-006.1 Part A). The relay sends it only after confirming the
	// address is configured on a host interface. Private registration
	// material like OperatorContact: never part of the public directory, and
	// not bound by the identity statement, so relays without it register
	// unchanged.
	AccessHost string `json:"access_host,omitempty"`
}

// MarshalJSON emits the canonical key plus the deprecated v1 alias so upgraded
// relays and hubs can still register their version with an older broker during
// a rolling deployment.
func (r RegisterRequest) MarshalJSON() ([]byte, error) {
	type registerRequestAlias RegisterRequest
	return json.Marshal(struct {
		registerRequestAlias
		VolunteerVersion string `json:"volunteer_version"`
	}{
		registerRequestAlias: registerRequestAlias(r),
		VolunteerVersion:     r.RelayVersion,
	})
}

// UnmarshalJSON accepts the pre-relay-terminology volunteer_version key so
// deployed relays can continue registering during the v1 migration. When both
// keys are present, the canonical relay_version value wins.
func (r *RegisterRequest) UnmarshalJSON(data []byte) error {
	type registerRequestAlias RegisterRequest
	var decoded registerRequestAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var versions struct {
		RelayVersion     *string `json:"relay_version"`
		VolunteerVersion *string `json:"volunteer_version"`
	}
	if err := json.Unmarshal(data, &versions); err != nil {
		return err
	}
	switch {
	case versions.RelayVersion != nil:
		decoded.RelayVersion = *versions.RelayVersion
	case versions.VolunteerVersion != nil:
		decoded.RelayVersion = *versions.VolunteerVersion
	}
	*r = RegisterRequest(decoded)
	return nil
}

// GeoLocation aliases the client-facing schema's relay geolocation so the
// server model embeds the exact struct clients decode.
type GeoLocation = brokerapi.RelayGeoLocation

// WSSFrontDescriptor advertises one CDN path to the sidecar colocated with a
// relay. ID is bound into tickets and to that front's origin-token set; URL is
// public and contains no credential. Multiple entries let one relay use
// independent CDN distributions without creating a shared data-plane service.
type WSSFrontDescriptor = wsscore.Front

// Descriptor is the broker's server-side relay model: the client-facing
// fields of brokerapi.RelayDescriptor (identical JSON tags in identical
// order, so the serialized shapes cannot drift) plus the never-serialized
// operational fields below that must not live in the fetchable module.
type Descriptor struct {
	ID         string `json:"id"`
	Label      string `json:"label,omitempty"`
	PublicHost string `json:"public_host"`
	PublicPort int    `json:"public_port"`
	GeoLocation
	// ExitHost is stored so heartbeat-time geo backfills keep resolving the
	// true exit location of tunnel relays, but it is never serialized: exposing
	// a CGNAT relay's observed exit IP through the public API would defeat the
	// privacy the hub provides.
	ExitHost string `json:"-"`
	// ExitNetwork names the network that announces the relay's exit address
	// ("AS64500 Example Hosting"), resolved together with its location. It is
	// shown to operators on the admin relays page and never serialized.
	ExitNetwork string `json:"-"`
	// IdentityPublicKey is the base64 Ed25519 key a stable-identity relay
	// proved possession of at registration (empty for legacy registrations).
	// Stored for operations and future per-relay auth; not serialized — the
	// relay ID it derives is the public handle, and the list stays lean.
	IdentityPublicKey string `json:"-"`
	// LeaseToken identifies one concrete registration of this relay ID. Stable
	// identities deliberately reuse their public ID across reconnects, so the
	// ID alone cannot authorize a heartbeat: an older session would otherwise
	// keep a newer session's endpoint alive. The token is returned only by the
	// registration endpoint and is never included in public relay lists.
	LeaseToken string `json:"-"`
	// LeaseCapable records that the registration declared LeaseSyncVersion
	// and the broker accepted it (identity-bearing registration). It is
	// private registration state: echoed to the registering relay as
	// lease_sync, used by the broker to pick relays that can install
	// per-client credentials and to authorize the lease sync endpoint, never
	// serialized into the public directory.
	LeaseCapable bool `json:"-"`
	// DashboardURL is the relay operator's private usage page on the broker
	// (empty when the broker serves none, or for a registration without a
	// stable identity). Like LeaseToken it is returned only by the
	// registration endpoint: the URL carries the page's access token.
	DashboardURL string `json:"-"`
	// OperatorContact is the registration's optional operator contact. It is
	// shown only in the operator inventory and relays page; serializing it
	// into the public directory would publish every operator's address.
	OperatorContact string `json:"-"`
	// AccessHost is the access address an identity-bearing registration
	// advertised (empty otherwise). The broker substitutes it for PublicHost
	// in the per-user access answer only; the public directory, the signed
	// relay lists and the reachability probe keep PublicHost, and only the
	// operator views show it.
	AccessHost string `json:"-"`
	// Reachable and ReachabilityCheckedAt record the broker's latest inbound
	// probe of the advertised endpoint (direct transport only). A zero
	// ReachabilityCheckedAt means no probe has run; Reachable is meaningful
	// only beside a non-zero timestamp. Operational state for the broker's
	// own listing decision and the operator views; never part of the signed
	// public directory.
	Reachable             bool      `json:"-"`
	ReachabilityCheckedAt time.Time `json:"-"`
	// AccessReachable and AccessReachabilityCheckedAt record the same probe
	// of AccessHost on the public port, under the same rules. A failed access
	// probe withholds only the access address: the access answer then names
	// PublicHost, and the relay stays listed on its own probe result.
	AccessReachable             bool      `json:"-"`
	AccessReachabilityCheckedAt time.Time `json:"-"`
	// NodeClass is the broker-attested operator class (NodeClassFoundation or
	// NodeClassVolunteer). Always serialized, and covered by the relay-list
	// signature like every other descriptor field; clients that predate it
	// ignore it, clients that read it treat a missing value as the volunteer class.
	NodeClass        string               `json:"node_class"`
	Protocol         string               `json:"protocol"`
	ClientID         string               `json:"client_id"`
	RealityPublicKey string               `json:"reality_public_key"`
	ShortID          string               `json:"short_id"`
	ServerName       string               `json:"server_name"`
	Flow             string               `json:"flow"`
	ExitMode         string               `json:"exit_mode"`
	MaxSessions      int                  `json:"max_sessions"`
	MaxMbps          int                  `json:"max_mbps"`
	RelayVersion     string               `json:"relay_version"`
	Transport        string               `json:"transport,omitempty"`
	PunchCapable     bool                 `json:"punch_capable,omitempty"`
	PunchEndpoint    string               `json:"punch_endpoint,omitempty"`
	WSSFronts        []WSSFrontDescriptor `json:"wss_fronts,omitempty"`
	RegisteredAt     time.Time            `json:"registered_at"`
	LastHeartbeatAt  time.Time            `json:"last_heartbeat_at"`
	ExpiresAt        time.Time            `json:"expires_at"`
}

// RegisterResponse is the private response to a successful registration. It
// has the same wire shape as Descriptor plus lease_token; keeping the token out
// of Descriptor's JSON representation prevents it from leaking through signed
// public relay-list responses. It also reports the broker's registration-time
// reachability probe as reachable (absent when the broker did not probe), so a
// relay operator can see from the registration itself whether clients will be
// handed the relay, and the probe of its access address as access_reachable
// (absent when the broker did not probe one).
type RegisterResponse struct {
	Descriptor Descriptor
}

func (r RegisterResponse) MarshalJSON() ([]byte, error) {
	type descriptorAlias Descriptor
	var reachable *bool
	if !r.Descriptor.ReachabilityCheckedAt.IsZero() {
		value := r.Descriptor.Reachable
		reachable = &value
	}
	var accessReachable *bool
	if !r.Descriptor.AccessReachabilityCheckedAt.IsZero() {
		value := r.Descriptor.AccessReachable
		accessReachable = &value
	}
	leaseSync := 0
	if r.Descriptor.LeaseCapable {
		leaseSync = LeaseSyncVersion
	}
	return json.Marshal(struct {
		descriptorAlias
		VolunteerVersion string `json:"volunteer_version"`
		LeaseToken       string `json:"lease_token,omitempty"`
		LeaseSync        int    `json:"lease_sync,omitempty"`
		DashboardURL     string `json:"dashboard_url,omitempty"`
		Reachable        *bool  `json:"reachable,omitempty"`
		AccessReachable  *bool  `json:"access_reachable,omitempty"`
	}{
		descriptorAlias:  descriptorAlias(r.Descriptor),
		VolunteerVersion: r.Descriptor.RelayVersion,
		LeaseToken:       r.Descriptor.LeaseToken,
		LeaseSync:        leaseSync,
		DashboardURL:     r.Descriptor.DashboardURL,
		Reachable:        reachable,
		AccessReachable:  accessReachable,
	})
}

func (r *RegisterResponse) UnmarshalJSON(data []byte) error {
	var desc Descriptor
	if err := json.Unmarshal(data, &desc); err != nil {
		return err
	}
	var private struct {
		LeaseToken   string `json:"lease_token"`
		LeaseSync    int    `json:"lease_sync"`
		DashboardURL string `json:"dashboard_url"`
	}
	if err := json.Unmarshal(data, &private); err != nil {
		return err
	}
	desc.LeaseToken = private.LeaseToken
	// Only the protocol this code speaks counts: a broker echoing another
	// version leaves the relay without the capability.
	desc.LeaseCapable = private.LeaseSync == LeaseSyncVersion
	desc.DashboardURL = private.DashboardURL
	r.Descriptor = desc
	return nil
}

// HeartbeatRequest renews exactly the registration that received LeaseToken.
// Old identityless relays may omit it during a rolling upgrade; stable-
// identity registrations require it because their relay ID is reusable.
type HeartbeatRequest struct {
	OK         bool   `json:"ok,omitempty"`
	LeaseToken string `json:"lease_token,omitempty"`
	// ClientID, when present, replaces the VLESS credential the directory
	// serves for this relay. A relay that rotates its credential announces
	// each new value here; the broker stores it and echoes the value it now
	// serves in HeartbeatResponse. Empty leaves the stored credential as is,
	// so relays and hubs that predate rotation are unaffected.
	ClientID string `json:"client_id,omitempty"`
	// Usage, when present, is the relay's own count of what it has carried
	// since it started. The broker keeps only the latest report, in memory,
	// to show on the operator's usage page; it never ranks or lists by it.
	// Relays that predate the field omit it and brokers that predate it
	// ignore it.
	Usage *UsageReport `json:"usage,omitempty"`
}

// UsageReport is a relay's self-reported usage since its process started
// counting. All counters restart from zero with the process. Times are sent
// as ages, measured by the relay at the moment it sends the report, never as
// clock readings: the broker places them on its own clock from the report's
// arrival, so a relay whose clock is wrong reports just as well.
type UsageReport struct {
	// UptimeSeconds is how long ago the relay started counting.
	UptimeSeconds int64 `json:"uptime_s"`
	// ReadAgeSeconds is how long ago the relay last read its counters
	// successfully. The relay keeps sending its latest reading while a read
	// fails, so this, not the heartbeat's arrival, is how old the numbers
	// are.
	ReadAgeSeconds int64 `json:"read_age_s"`
	// People is the number of distinct per-client credentials seen connected.
	// A client can hold more than one credential over time, and clients on
	// the shared credential are not counted, so it is an estimate. Absent
	// when the relay cannot count connected credentials: xray tells them
	// apart only when clients connect to it directly, not through the
	// relay's connection observer or a WSS sidecar on loopback.
	People *int64 `json:"people,omitempty"`
	// OnlineNow is the number of credentials connected at that last read;
	// absent whenever People is.
	OnlineNow *int64 `json:"online_now,omitempty"`
	// BytesUp is traffic received from clients, BytesDown traffic sent to
	// them.
	BytesUp   int64 `json:"bytes_up"`
	BytesDown int64 `json:"bytes_down"`
}

// MarshalJSON keeps volunteer_version as a deprecated v1 response alias while
// released native clients still require it. New clients should read
// relay_version; both keys carry the same value and are covered by the relay-list
// signature.
func (d Descriptor) MarshalJSON() ([]byte, error) {
	type descriptorAlias Descriptor
	return json.Marshal(struct {
		descriptorAlias
		VolunteerVersion string `json:"volunteer_version"`
	}{
		descriptorAlias:  descriptorAlias(d),
		VolunteerVersion: d.RelayVersion,
	})
}

// UnmarshalJSON lets current clients read both canonical broker responses and
// older v1 responses. When both keys are present, relay_version wins.
func (d *Descriptor) UnmarshalJSON(data []byte) error {
	type descriptorAlias Descriptor
	var decoded descriptorAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var versions struct {
		RelayVersion     *string `json:"relay_version"`
		VolunteerVersion *string `json:"volunteer_version"`
	}
	if err := json.Unmarshal(data, &versions); err != nil {
		return err
	}
	switch {
	case versions.RelayVersion != nil:
		decoded.RelayVersion = *versions.RelayVersion
	case versions.VolunteerVersion != nil:
		decoded.RelayVersion = *versions.VolunteerVersion
	}
	*d = Descriptor(decoded)
	return nil
}

// ListResponse is the signed relay directory. The whole marshaled body is
// covered by the detached Ed25519 signature in the X-OpenRung-Relays-Signature
// response header, so NotAfter/KeyID/Channel/Limit must live here — carried in
// plain headers an attacker could rewrite them.
type ListResponse struct {
	Count      int       `json:"count"`
	ServerTime time.Time `json:"server_time"`
	// NotAfter bounds replay of a validly signed body: ServerTime + 30 min on
	// the API channel, + 5 min on the inventory channel. Clients reject
	// responses past it (with a small clock-skew allowance).
	NotAfter time.Time `json:"not_after"`
	// KeyID is lowercase hex of the first 8 bytes of SHA-256 over the raw
	// 32-byte Ed25519 signing public key. Advisory routing only: clients fall
	// back to trying every pinned key when it matches none of them.
	KeyID string `json:"key_id"`
	// Channel is ChannelAPI or ChannelInventory (see the constants above).
	Channel string `json:"channel"`
	// Limit echoes the effective request limit on the API channel so clients
	// can reject a signed body replayed from a differently-shaped request.
	// Absent on the inventory channel, which is not request-shaped.
	Limit  int          `json:"limit,omitempty"`
	Relays []Descriptor `json:"relays"`
}

type HeartbeatResponse struct {
	OK        bool      `json:"ok"`
	ExpiresAt time.Time `json:"expires_at"`
	// ClientID is the VLESS credential the directory serves for this relay
	// after the heartbeat. A rotating relay keeps a credential registered
	// with xray until the broker has acknowledged its successor here, so a
	// broker that predates the field (and so never echoes it) leaves the
	// relay serving the credential it registered with.
	ClientID string `json:"client_id,omitempty"`
}

// LeaseSyncVersion is the lease sync protocol this code speaks, declared
// and echoed as lease_sync at registration. Version 2 is a single long poll,
// GET /api/v1/relays/{id}/leases[?after=N], whose cursor N doubles as the
// acknowledgement of the revision the relay applied and whose answers are
// changes since that cursor (LeaseSyncResponse). Version 1, the
// access_leases flag (the whole set on every answer plus a separate
// acknowledgement), is retired.
const LeaseSyncVersion = 2

// LeaseSyncResponse is one answer of GET /api/v1/relays/{id}/leases.
// Revision is the relay's per-relay change counter: every change to its set
// (issue, renewal, revocation, eviction) advances it and stamps the leases it
// touched, and the answer is read in one snapshot with it, so a relay that
// applied an answer has applied every change up to Revision and polls next
// with after=Revision.
//
// LeaseSync names the protocol of the answer and is always
// LeaseSyncVersion: a broker that speaks another version (or none, such as
// one rolled back to the retired protocol, which answers with its whole set
// and no marker) is detected rather than misread, because a relay applies
// only answers that carry its own version.
//
// With Snapshot set, Leases is the relay's whole live set: install them and
// remove every lease not listed. Otherwise the answer holds only the changes
// after the poll's cursor: install Leases (new or extended) and remove
// Removed (revoked, evicted or expired since the cursor), leaving every other
// installed lease as it is. A relay keys its local expiry off ServerTime
// (local expiry = now + (expires_at − server_time)) so a clock offset between
// relay and broker never shortens or extends a lease. Leases carry no user
// identity: relays only ever see the lease label.
type LeaseSyncResponse struct {
	LeaseSync int `json:"lease_sync"`
	// Instance identifies the broker process that answered. A relay sends it
	// back with its cursor (after=N&instance=…), and a broker treats a
	// cursor another process handed out as no cursor: it answers with a
	// snapshot and records nothing, because after a restart — which a
	// restored backup always involves — the revisions up to N may name other
	// changes.
	Instance   string       `json:"instance"`
	ServerTime time.Time    `json:"server_time"`
	Revision   int64        `json:"revision"`
	Snapshot   bool         `json:"snapshot,omitempty"`
	Leases     []LeaseEntry `json:"leases"`
	// Removed lists lease IDs; always absent from a snapshot.
	Removed []string `json:"removed,omitempty"`
}

// LeaseEntry is one per-client VLESS credential a relay installs. The Xray
// user is labelled LeaseEmailPrefix+ID, which is the label relay logs show
// and the operational API resolves back to a user.
type LeaseEntry struct {
	ID         string    `json:"id"`
	Credential string    `json:"credential"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// LeaseEmailPrefix prefixes lease IDs in the Xray user label. It is disjoint
// from the rotating shared credentials' "cred-" labels, so lease reconciliation
// and credential retirement never touch each other's users.
const LeaseEmailPrefix = "lease-"

// WSSSessionTicketRequest asks for one short-lived, single-use ticket bound to
// an exact relay and one of that relay's currently advertised CDN fronts. It
// aliases the client-facing schema so the request the broker decodes and the
// request clients send are one definition (the client-only Identity field is
// json:"-" and never appears in a body).
type WSSSessionTicketRequest = brokerapi.WSSTicketRequest

// WSSSessionTicketResponse returns the opaque ticket with the exact URL chosen
// from the same live descriptor. Clients reject a response URL that differs
// from the signed directory entry and send Ticket only as an Authorization
// bearer during the WebSocket upgrade. Aliasing the client-facing schema also
// gives the broker side its bearer-redacting String/GoString for free.
type WSSSessionTicketResponse = brokerapi.WSSTicketResponse

type ErrorResponse = brokerapi.ErrorResponse

// NormalizeNodeClass trims, lowercases, and validates an operator-supplied
// node class. Empty means "unstated" and normalizes to NodeClassVolunteer, so
// every descriptor downstream carries a concrete class. It is the ingest-side
// gate; clients reading a descriptor want brokerapi.EffectiveNodeClass instead.
func NormalizeNodeClass(class string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(class)) {
	case "", NodeClassVolunteer:
		return NodeClassVolunteer, nil
	case NodeClassFoundation:
		return NodeClassFoundation, nil
	default:
		return "", fmt.Errorf("node_class must be %q or %q", NodeClassVolunteer, NodeClassFoundation)
	}
}

// MaxOperatorContactLength bounds the operator-supplied contact.
const MaxOperatorContactLength = 128

// NormalizeOperatorContact trims and validates an operator-supplied contact.
// An empty contact is allowed and returns "". Otherwise it must be an email
// address in a lenient shape: printable ASCII without spaces, exactly one
// "@" with a non-empty local part, and a domain containing a dot that neither
// starts nor ends it. The installers apply the same rule
// (deploy/relay/volunteer-up.sh validate_contact).
func NormalizeOperatorContact(contact string) (string, error) {
	contact = strings.TrimSpace(contact)
	if contact == "" {
		return "", nil
	}
	if len(contact) > MaxOperatorContactLength {
		return "", fmt.Errorf("operator_contact must be at most %d characters", MaxOperatorContactLength)
	}
	for i := 0; i < len(contact); i++ {
		if contact[i] < '!' || contact[i] > '~' {
			return "", errors.New("operator_contact must be an email address (printable ASCII, no spaces)")
		}
	}
	local, domain, ok := strings.Cut(contact, "@")
	if !ok || local == "" || strings.Contains(domain, "@") ||
		!strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", errors.New("operator_contact must be an email address")
	}
	return contact, nil
}

// NormalizeAccessHost validates an access host and returns its canonical
// spelling. Empty is allowed and returns "". Otherwise it must be a bare IP
// literal (no brackets, zone, or IPv4-mapped form) that is a global unicast,
// non-private address — for IPv4 also outside carrier-grade NAT space: the
// access address is something clients on the internet dial, so nothing else
// is meaningful.
func NormalizeAccessHost(host string) (string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", nil
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Is4In6() || addr.Zone() != "" {
		return "", errors.New("access_host must be an IPv4 or IPv6 address literal")
	}
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || sharedAddressSpace.Contains(addr) {
		return "", errors.New("access_host must be a global unicast address")
	}
	return addr.String(), nil
}

// sharedAddressSpace is carrier-grade NAT space (RFC 6598), which netip's
// IsPrivate does not cover.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// MaxLabelWidth bounds the operator-supplied relay label in display columns, so
// that no accepted name is wider than another in a terminal: a Chinese
// character takes two columns, every other allowed character one.
const MaxLabelWidth = 63

// NormalizeLabel trims and validates an operator-supplied relay label. An empty
// label is allowed and returns "". Labels are restricted to ASCII letters,
// digits, hyphen, underscore, period and Chinese characters: nothing that
// markup, a shell or a terminal acts on, and no letters of other scripts that
// look like ASCII ones, which would let one relay copy another's name. For the
// same reason Chinese characters means the unified ideographs only, without the
// compatibility forms and radicals that look identical to them.
func NormalizeLabel(label string) (string, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return "", nil
	}
	width := 0
	for _, r := range label {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			width++
		case unicode.Is(unicode.Unified_Ideograph, r):
			width += 2
		default:
			return "", errors.New("label may only contain English letters, digits, Chinese characters, hyphen (-), underscore (_), and period (.)")
		}
	}
	if width > MaxLabelWidth {
		return "", fmt.Errorf("label must be at most %d characters, with each Chinese character counting as two", MaxLabelWidth)
	}
	return label, nil
}
