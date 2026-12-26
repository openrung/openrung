package broker

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"maps"
	"math"
	"sync"
	"time"

	"openrung/internal/relay"
)

var ErrRelayNotFound = errors.New("relay not found")

// ErrNodeClassForbidden means a volunteer-class request would replace a
// live endpoint reserved by another identity or a foundation relay,
// or renew a foundation lease.
var ErrNodeClassForbidden = errors.New("registration or heartbeat is not authorized for this relay's node class")

// ErrInvalidRankingWeight is returned by the ranking-weight setters for a
// value outside [0, 1] (or NaN). The stores validate rather than clamp so an
// operator's typo surfaces as an error instead of silently draining a relay.
var ErrInvalidRankingWeight = errors.New("ranking weight must be a number between 0 and 1")

// validateRankingWeight is the single range check both stores apply before
// persisting an operator ranking weight.
func validateRankingWeight(weight float64) error {
	if math.IsNaN(weight) || weight < 0 || weight > 1 {
		return ErrInvalidRankingWeight
	}
	return nil
}

type RelayStore interface {
	Register(relay.RegisterRequest, time.Time, time.Duration) (relay.Descriptor, error)
	// Heartbeat checks the stored endpoint against auth and extends the lease
	// in one operation. auth.maxClass is the highest node class
	// the caller's credential vouches for: extending a foundation relay's
	// lease requires a foundation credential (ErrNodeClassForbidden
	// otherwise), so a foundation label that lost its authorized registrant —
	// e.g. an endpoint takeover through a rolled-back broker binary whose
	// upsert predates node_class — expires within one TTL instead of being
	// kept alive indefinitely by whoever now heartbeats the ID. A non-empty
	// clientID replaces the served VLESS credential in the same write, so a
	// rotating relay's directory entry and its lease renewal are one
	// authorized update; empty keeps the stored credential. Only a
	// registration whose lease token was validated (an identity-bearing row)
	// may change it: legacy identityless rows renew without a token for
	// rolling compatibility, and relay IDs are public, so honouring a
	// credential from such a heartbeat would let any caller authorized to
	// renew leases replace a legacy relay's UUID with one nobody accepts.
	Heartbeat(id, leaseToken string, auth registrationAuth, clientID string, now time.Time, ttl time.Duration) (relay.Descriptor, error)
	UpdateGeo(id, leaseToken string, geo RelayGeo) error
	// UpdateReachability records the outcome of an inbound probe of the
	// relay's advertised endpoint, scoped like UpdateGeo to the registration
	// holding leaseToken so a late result never describes a replacement
	// descriptor. See reachability.go.
	UpdateReachability(id, leaseToken string, reachable bool, checkedAt time.Time) error
	// UpdateAccessReachability is UpdateReachability for the probe of the
	// relay's access address.
	UpdateAccessReachability(id, leaseToken string, reachable bool, checkedAt time.Time) error
	List(time.Time, int) ([]relay.Descriptor, error)
	// ListRanked is List plus the ranking inputs the sort applied (telemetry
	// snapshots and operator weights), so page-shaping steps after the sort
	// (the WSS reservation) and the operator views agree with the order
	// without a second read.
	ListRanked(time.Time, int) ([]relay.Descriptor, RankingInputs, error)
	// RelayByID resolves one currently active descriptor for relay-bound ticket
	// issuance. It must never return an expired row.
	RelayByID(string, time.Time) (relay.Descriptor, error)
	// RelayNodeClasses resolves active relay IDs to the broker-attested class
	// stored on their descriptors. Telemetry ingestion uses this bounded lookup
	// so the class can be retained with historical events after the short relay
	// lease expires, without trusting a client-supplied class.
	RelayNodeClasses(context.Context, []string, time.Time) (map[string]string, error)
	Stats(time.Time) (StoreStats, error)
	Prune(time.Time) ([]relay.Descriptor, error)
	RecordRelayTelemetry(context.Context, []TelemetryRecord, time.Time) error
	// RelayRankingWeights returns every stored operator ranking-weight
	// override, keyed by relay ID. Relays absent from the map rank at
	// defaultRankingWeight. Overrides are keyed by the identity-derived relay
	// ID and are never pruned with descriptors, so a weight set on a relay
	// survives its lease expiring and its next re-registration.
	RelayRankingWeights(context.Context) (map[string]float64, error)
	// SetRelayRankingWeight stores weight for id — ErrInvalidRankingWeight
	// unless it lies in [0, 1] — and returns the effective weight it replaced
	// (defaultRankingWeight when the relay had no override). The relay need
	// not be registered: an operator may pre-drain a relay that is currently
	// between leases.
	SetRelayRankingWeight(context.Context, string, float64) (float64, error)
	// DeleteRelayRankingWeight removes id's override, restoring the default,
	// and returns the effective weight it replaced. Deleting an absent
	// override is a successful no-op that returns defaultRankingWeight.
	DeleteRelayRankingWeight(context.Context, string) (float64, error)
	Ping(context.Context) error
	Close() error
}

type Store struct {
	mu           sync.RWMutex
	relays       map[string]relay.Descriptor
	sessions     map[string]relaySessionState
	observations map[relayReport]relayMetricObservation
	// rankingWeights holds operator overrides only; see RelayRankingWeights.
	rankingWeights map[string]float64
	// users and userIDsByKey hold client identities (AccessStore); enrollment
	// holds per-source new-identity counters keyed by source then window.
	users        map[string]User
	userIDsByKey map[string]string
	enrollment   map[string]map[string]enrollmentCounter
	// leases holds every retained access lease by ID; leaseStates is the
	// per-relay revision/applied pair, keyed by the stable relay ID and
	// never dropped with a descriptor (see leases.go).
	leases      map[string]Lease
	leaseStates map[string]*leaseStateRow
}

type StoreStats struct {
	// ActiveRelays counts every unexpired foundation- and volunteer-class relay.
	ActiveRelays              int
	AdvertisedSessionCapacity int
}

func NewStore() *Store {
	return &Store{
		relays:         make(map[string]relay.Descriptor),
		sessions:       make(map[string]relaySessionState),
		observations:   make(map[relayReport]relayMetricObservation),
		rankingWeights: make(map[string]float64),
		users:          make(map[string]User),
		userIDsByKey:   make(map[string]string),
		enrollment:     make(map[string]map[string]enrollmentCounter),
		leases:         make(map[string]Lease),
		leaseStates:    make(map[string]*leaseStateRow),
	}
}

func (s *Store) Register(req relay.RegisterRequest, now time.Time, ttl time.Duration) (relay.Descriptor, error) {
	// Verification lives in the store, not the handler, so no future caller
	// can register an identity-bearing request without the possession proof —
	// the derived ID is only ever handed to a registrant holding the private
	// key. Legacy requests (no identity fields) return a nil key and keep the
	// random mint below.
	identityKey, err := relay.VerifyIdentity(req, now)
	if err != nil {
		return relay.Descriptor{}, err
	}
	if err := relay.VerifyWSSCapability(req, now); err != nil {
		return relay.Descriptor{}, err
	}
	var id string
	if identityKey != nil {
		id = relay.DeriveRelayID(identityKey)
	} else if id, err = newRelayID(); err != nil {
		return relay.Descriptor{}, err
	}
	var leaseToken string
	if identityKey != nil {
		leaseToken, err = newRelayLeaseToken()
		if err != nil {
			return relay.Descriptor{}, err
		}
	}

	desc := relay.Descriptor{
		ID:                id,
		IdentityPublicKey: req.IdentityPublicKey,
		LeaseToken:        leaseToken,
		LeaseCapable:      req.LeaseSync == relay.LeaseSyncVersion && identityKey != nil,
		Label:             req.Label,
		OperatorContact:   req.OperatorContact,
		NodeClass:         normalizeNodeClass(req.NodeClass),
		PublicHost:        req.PublicHost,
		PublicPort:        req.PublicPort,
		ExitHost:          req.ExitHost,
		Protocol:          req.Protocol,
		ClientID:          req.ClientID,
		RealityPublicKey:  req.RealityPublicKey,
		ShortID:           req.ShortID,
		ServerName:        req.ServerName,
		Flow:              req.Flow,
		ExitMode:          req.ExitMode,
		MaxSessions:       req.MaxSessions,
		MaxMbps:           req.MaxMbps,
		RelayVersion:      req.RelayVersion,
		Transport:         normalizeTransport(req.Transport),
		PunchCapable:      req.PunchCapable,
		PunchEndpoint:     req.PunchEndpoint,
		WSSFronts:         append([]relay.WSSFrontDescriptor(nil), req.WSSFronts...),
		RegisteredAt:      now,
		LastHeartbeatAt:   now,
		ExpiresAt:         now.Add(ttl),
	}
	// Like the lease capability, an access host is honoured only on an
	// identity-bearing registration; a legacy one's is dropped.
	if identityKey != nil {
		desc.AccessHost = req.AccessHost
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Mirror the postgres endpoint upsert: each public host:port identifies one
	// current descriptor, and a successful re-registration replaces the old ID.
	// Validate every matching row before deleting any of them so a legacy store
	// containing duplicate rows cannot be partially modified when one of those
	// rows is reserved.
	replacedIDs := make([]string, 0, 1)
	var preservedGeo RelayGeo
	var preservedGeoRegisteredAt time.Time
	hasPreservedGeo := false
	for existingID, existing := range s.relays {
		if existing.PublicHost != desc.PublicHost || existing.PublicPort != desc.PublicPort {
			continue
		}
		if desc.NodeClass != relay.NodeClassFoundation && existing.ExpiresAt.After(now) {
			canReplace := existing.IdentityPublicKey == "" || existing.ID == desc.ID
			if req.HubAuthorized {
				canReplace = desc.Transport == relay.TransportTunnel && existing.Transport == relay.TransportTunnel
			}
			if existing.NodeClass == relay.NodeClassFoundation || !canReplace {
				return relay.Descriptor{}, ErrNodeClassForbidden
			}
		}
		replacedIDs = append(replacedIDs, existingID)
		// Match postgres registration semantics: retain a resolved location
		// while the exit is unchanged, but clear it when an endpoint is reused
		// by a relay with a different exit host.
		if existing.ExitHost == desc.ExitHost &&
			(!hasPreservedGeo || existing.RegisteredAt.After(preservedGeoRegisteredAt)) {
			preservedGeo = relayGeoOf(existing)
			preservedGeoRegisteredAt = existing.RegisteredAt
			hasPreservedGeo = true
		}
	}
	if hasPreservedGeo {
		desc.GeoLocation, desc.ExitNetwork = preservedGeo.GeoLocation, preservedGeo.Network
	}
	for _, replacedID := range replacedIDs {
		delete(s.relays, replacedID)
	}
	// A stable identity re-registering from a new endpoint abandons its old
	// row; the map insert replaces it by key. (Tunnel relays legitimately hit
	// this on most reconnects, because the hub round-robins their public port,
	// so it is normal traffic and not logged.)
	s.relays[id] = desc
	// A new lease token means a new relay session that has applied nothing
	// yet: reset the applied revision (keeping the revision itself) so the
	// relay's first poll re-installs every live lease before any is relied
	// upon. The row is keyed by the stable ID and survives the descriptor.
	if leaseToken != "" {
		s.leaseStateLocked(id).applied = 0
	}

	return cloneRelayDescriptor(desc), nil
}

func (s *Store) Heartbeat(id, leaseToken string, auth registrationAuth, clientID string, now time.Time, ttl time.Duration) (relay.Descriptor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	desc, ok := s.relays[id]
	if !ok {
		return relay.Descriptor{}, ErrRelayNotFound
	}
	if desc.NodeClass == relay.NodeClassFoundation && auth.maxClass != relay.NodeClassFoundation {
		return relay.Descriptor{}, ErrNodeClassForbidden
	}
	if !auth.allows(desc.Transport, desc.PublicHost, desc.PublicPort) {
		return relay.Descriptor{}, ErrRelayNotFound
	}
	// A stable relay ID names an identity, not one registration. Require the
	// unlisted token minted for this exact incarnation so a stale session (or a
	// one-time replay that moved the endpoint) cannot renew whichever endpoint
	// currently occupies the ID. Empty stored tokens are migrated/pre-token
	// stable rows and deliberately fail closed, forcing a fresh registration.
	if desc.IdentityPublicKey != "" && (desc.LeaseToken == "" || subtle.ConstantTimeCompare([]byte(desc.LeaseToken), []byte(leaseToken)) != 1) {
		return relay.Descriptor{}, ErrRelayNotFound
	}

	desc.LastHeartbeatAt = now
	desc.ExpiresAt = now.Add(ttl)
	if clientID != "" && desc.IdentityPublicKey != "" {
		desc.ClientID = clientID
	}
	s.relays[id] = desc

	return cloneRelayDescriptor(desc), nil
}

func (s *Store) UpdateGeo(id, leaseToken string, geo RelayGeo) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	desc, ok := s.relays[id]
	if !ok {
		return ErrRelayNotFound
	}
	// GeoIP resolution happens after registration/heartbeat and may finish
	// after another registration has reused this stable ID. Scope the delayed
	// write to the registration that requested it so stale endpoint geography
	// cannot contaminate the replacement descriptor.
	if desc.IdentityPublicKey != "" && (desc.LeaseToken == "" || subtle.ConstantTimeCompare([]byte(desc.LeaseToken), []byte(leaseToken)) != 1) {
		return ErrRelayNotFound
	}
	desc.GeoLocation, desc.ExitNetwork = geo.GeoLocation, geo.Network
	s.relays[id] = desc
	return nil
}

func (s *Store) UpdateReachability(id, leaseToken string, reachable bool, checkedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	desc, ok := s.relays[id]
	if !ok {
		return ErrRelayNotFound
	}
	if desc.IdentityPublicKey != "" && (desc.LeaseToken == "" || subtle.ConstantTimeCompare([]byte(desc.LeaseToken), []byte(leaseToken)) != 1) {
		return ErrRelayNotFound
	}
	desc.Reachable = reachable
	desc.ReachabilityCheckedAt = checkedAt
	s.relays[id] = desc
	return nil
}

func (s *Store) UpdateAccessReachability(id, leaseToken string, reachable bool, checkedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	desc, ok := s.relays[id]
	if !ok {
		return ErrRelayNotFound
	}
	if desc.IdentityPublicKey != "" && (desc.LeaseToken == "" || subtle.ConstantTimeCompare([]byte(desc.LeaseToken), []byte(leaseToken)) != 1) {
		return ErrRelayNotFound
	}
	desc.AccessReachable = reachable
	desc.AccessReachabilityCheckedAt = checkedAt
	s.relays[id] = desc
	return nil
}

func (s *Store) List(now time.Time, limit int) ([]relay.Descriptor, error) {
	relays, _, err := s.ListRanked(now, limit)
	return relays, err
}

func (s *Store) ListRanked(now time.Time, limit int) ([]relay.Descriptor, RankingInputs, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	relays := make([]relay.Descriptor, 0, len(s.relays))
	for _, desc := range s.relays {
		if desc.ExpiresAt.After(now) {
			relays = append(relays, cloneRelayDescriptor(desc))
		}
	}

	snapshots, weights := s.metricSnapshotsLocked(now)
	sortRelayCandidates(relays, snapshots, weights, rankingUniform)
	inputs := RankingInputs{Weights: weights, Snapshots: snapshots}

	if limit > 0 && len(relays) > limit {
		return relays[:limit], inputs, nil
	}

	return relays, inputs, nil
}

func (s *Store) RelayByID(id string, now time.Time) (relay.Descriptor, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	desc, ok := s.relays[id]
	if !ok || !desc.ExpiresAt.After(now) {
		return relay.Descriptor{}, ErrRelayNotFound
	}
	return cloneRelayDescriptor(desc), nil
}

func cloneRelayDescriptor(desc relay.Descriptor) relay.Descriptor {
	desc.WSSFronts = append([]relay.WSSFrontDescriptor(nil), desc.WSSFronts...)
	return desc
}

func (s *Store) RelayNodeClasses(_ context.Context, ids []string, now time.Time) (map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	classes := make(map[string]string, len(ids))
	for _, id := range ids {
		desc, ok := s.relays[id]
		if ok && desc.ExpiresAt.After(now) {
			classes[id] = desc.NodeClass
		}
	}
	return classes, nil
}

func (s *Store) Stats(now time.Time) (StoreStats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var stats StoreStats
	for _, desc := range s.relays {
		if !desc.ExpiresAt.After(now) {
			continue
		}
		stats.ActiveRelays++
		stats.AdvertisedSessionCapacity += desc.MaxSessions
	}
	return stats, nil
}

// Prune drops expired descriptors and out-of-window metrics. Ranking weights
// are deliberately left alone: they are operator intent about a relay
// identity, not lease state, and must still apply when the relay returns.
func (s *Store) Prune(now time.Time) ([]relay.Descriptor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var expired []relay.Descriptor
	for id, desc := range s.relays {
		if !desc.ExpiresAt.After(now) {
			expired = append(expired, desc)
			delete(s.relays, id)
		}
	}
	s.pruneMetricsLocked(now.Add(-rankingWindow))
	s.pruneEnrollmentLocked(now)
	s.pruneLeasesLocked(now)
	return expired, nil
}

func (s *Store) RecordRelayTelemetry(_ context.Context, records []TelemetryRecord, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, record := range records {
		s.recordRelayTelemetryLocked(record, now)
	}
	s.pruneMetricsLocked(now.Add(-rankingWindow))
	return nil
}

func (s *Store) RelayRankingWeights(context.Context) (map[string]float64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rankingWeightsLocked(), nil
}

func (s *Store) SetRelayRankingWeight(_ context.Context, id string, weight float64) (float64, error) {
	if err := validateRankingWeight(weight); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := rankingWeightFor(s.rankingWeights, id)
	s.rankingWeights[id] = weight
	return previous, nil
}

func (s *Store) DeleteRelayRankingWeight(_ context.Context, id string) (float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := rankingWeightFor(s.rankingWeights, id)
	delete(s.rankingWeights, id)
	return previous, nil
}

// rankingWeightsLocked copies the override map so callers (and the sort that
// runs after List releases nothing) never alias store state.
func (s *Store) rankingWeightsLocked() map[string]float64 {
	weights := make(map[string]float64, len(s.rankingWeights))
	for id, weight := range s.rankingWeights {
		weights[id] = weight
	}
	return weights
}

func (s *Store) Ping(context.Context) error {
	return nil
}

func (s *Store) Close() error {
	return nil
}

func (s *Store) recordRelayTelemetryLocked(record TelemetryRecord, now time.Time) {
	event := record.Event
	source := cmp.Or(s.sessions[event.SessionID].Source, rankingSource(record))
	observedAt := record.ReceivedAt
	if observedAt.IsZero() {
		observedAt = event.OccurredAt
	}
	if observedAt.IsZero() {
		observedAt = now
	}

	switch event.Event {
	case "session_heartbeat":
		if event.SessionID == "" || event.RelayID == "" {
			return
		}
		existing := s.sessions[event.SessionID]
		terminalAt := time.Time{}
		if !existing.TerminalAt.IsZero() && !existing.TerminalAt.Before(observedAt) {
			terminalAt = existing.TerminalAt
		}
		s.sessions[event.SessionID] = relaySessionState{
			Source:            source,
			ClientID:          event.ClientID,
			RelayID:           event.RelayID,
			LastHeartbeatAt:   observedAt,
			TerminalAt:        terminalAt,
			LastMetricEventAt: observedAt,
		}
	case "connection_succeeded", "relay_failover":
		if event.RelayID == "" {
			return
		}
		s.observeRelayLocked(relayReport{source: source, relayID: event.RelayID}, relayMetricObservation{
			ObservedAt:      observedAt,
			TCPMs:           event.Measurements["relay_tcp_ms"],
			InternetProbeMs: event.Measurements["internet_probe_ms"],
		})
	case "relay_attempt_failed":
		if event.RelayID == "" {
			return
		}
		s.observeRelayLocked(relayReport{source: source, relayID: event.RelayID, failed: true}, relayMetricObservation{
			ObservedAt: observedAt,
		})
	case "connection_ended", "tunnel_stopped", "connection_failed":
		if event.SessionID == "" {
			return
		}
		session := s.sessions[event.SessionID]
		if session.RelayID == "" && event.RelayID != "" {
			session.RelayID = event.RelayID
		}
		session.ClientID = firstNonEmpty(session.ClientID, event.ClientID)
		session.TerminalAt = observedAt
		session.LastMetricEventAt = observedAt
		s.sessions[event.SessionID] = session
	}
}

// observeRelayLocked replaces the report's observation unless the one it
// already has is later.
func (s *Store) observeRelayLocked(report relayReport, observation relayMetricObservation) {
	if !observation.ObservedAt.Before(s.observations[report].ObservedAt) {
		s.observations[report] = observation
	}
}

// metricSnapshotsLocked builds the ranking inputs: the 30-minute telemetry
// snapshot per relay and, alongside it, the operator ranking-weight overrides.
// The weights travel as a parallel map rather than a snapshot field because a
// relay with no telemetry has no snapshot entry at all, and its zero value
// must not read as weight 0.
func (s *Store) metricSnapshotsLocked(now time.Time) (map[string]RelayMetricsSnapshot, map[string]float64) {
	snapshots := make(map[string]RelayMetricsSnapshot)
	activeAfter := now.Add(-activeSessionTimeout)
	type sourceAtRelay struct{ source, relayID string }
	counted := make(map[sourceAtRelay]int)
	for _, session := range s.sessions {
		if session.RelayID == "" || !session.TerminalAt.IsZero() || !session.LastHeartbeatAt.After(activeAfter) {
			continue
		}
		key := sourceAtRelay{session.Source, session.RelayID}
		if counted[key] == rankingMaxSourceSessions {
			continue
		}
		counted[key]++
		snapshot := snapshots[session.RelayID]
		snapshot.ActiveSessions++
		snapshots[session.RelayID] = snapshot
	}

	// Positive latency samples per relay, reduced to medians below.
	type latencySamples struct{ tcp, internetProbe []float64 }
	samples := make(map[string]*latencySamples)
	addSample := func(values *[]float64, measured int64) {
		if measured > 0 {
			*values = append(*values, float64(measured))
		}
	}

	windowStart := now.Add(-rankingWindow)
	for report, observation := range s.observations {
		if observation.ObservedAt.Before(windowStart) || observation.ObservedAt.After(now) {
			continue
		}
		snapshot := snapshots[report.relayID]
		if report.failed {
			snapshot.Failures++
		} else {
			snapshot.Successes++
		}
		relaySamples := samples[report.relayID]
		if relaySamples == nil {
			relaySamples = &latencySamples{}
			samples[report.relayID] = relaySamples
		}
		addSample(&relaySamples.tcp, observation.TCPMs)
		addSample(&relaySamples.internetProbe, observation.InternetProbeMs)
		if observation.TCPMs > 0 {
			snapshot.TCPHandshakes++
			if observation.TCPMs >= rankingHandshakeResentMS {
				snapshot.TCPHandshakesResent++
			}
		}
		snapshots[report.relayID] = snapshot
	}
	for relayID, relaySamples := range samples {
		snapshot := snapshots[relayID]
		snapshot.TCPMS = median(relaySamples.tcp)
		snapshot.InternetProbeMS = median(relaySamples.internetProbe)
		snapshots[relayID] = snapshot
	}
	return snapshots, s.rankingWeightsLocked()
}

func (s *Store) pruneMetricsLocked(cutoff time.Time) {
	maps.DeleteFunc(s.observations, func(_ relayReport, observation relayMetricObservation) bool {
		return observation.ObservedAt.Before(cutoff)
	})

	// A session ages out by its terminal event, or by its last heartbeat when
	// it ended without one (the client went away).
	for sessionID, session := range s.sessions {
		last := session.TerminalAt
		if last.IsZero() {
			last = session.LastHeartbeatAt
		}
		if last.Before(cutoff) {
			delete(s.sessions, sessionID)
		}
	}
}

// normalizeTransport defaults an empty transport to direct so every stored
// descriptor carries a concrete value.
func normalizeTransport(transport string) string {
	if transport == "" {
		return relay.TransportDirect
	}
	return transport
}

// normalizeNodeClass defaults an empty node class to the volunteer class so every
// stored descriptor carries a concrete value. Authorization of a foundation
// claim happens in the handler; the store trusts its caller.
func normalizeNodeClass(class string) string {
	if class == "" {
		return relay.NodeClassVolunteer
	}
	return class
}

func newRelayID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "relay_" + hex.EncodeToString(b[:]), nil
}

func newRelayLeaseToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "lease_" + hex.EncodeToString(b[:]), nil
}
