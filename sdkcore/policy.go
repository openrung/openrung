// SPDX-License-Identifier: MPL-2.0

package sdkcore

import "sync"

// route is where a new connection to a host starts.
type route int

const (
	// routeDirect: direct, with no fallback. Every undeclared host,
	// everything while the SDK is stopped or off, and every connection to
	// the plain-HTTP port.
	routeDirect route = iota
	// routeDirectFirst: a declared host whose direct path has not failed on
	// this network. Direct, watched, with the relay as the fallback.
	routeDirectFirst
	// routeRelay: a declared host in ModeAlways, or one whose direct path
	// failed on this network. Relay only.
	routeRelay
)

// session is one Start: the routing policy and the relay connection that go
// with a configuration. The proxy outlives it.
type session struct {
	mode     Mode
	hosts    *hostSet
	tunnel   *tunnel // nil in ModeOff
	notifier *notifier
	onState  func(State)

	mu      sync.Mutex
	current State
	ended   bool
	// blocked holds the declared hosts whose direct path failed since the
	// last network change. It is never persisted: what one network refuses
	// says nothing about the next.
	blocked map[string]struct{}
	netSeen bool
	netLast NetworkState
	// epoch counts network changes. A direct connection belongs to the epoch
	// it was dialed in.
	epoch uint64
}

// publish records a state and, when it changed, queues it for the host.
// StateIdle ends the session: nothing is published after it.
func (s *session) publish(state State) {
	s.mu.Lock()
	if s.ended || s.current == state {
		s.mu.Unlock()
		return
	}
	s.current = state
	if state == StateIdle {
		s.ended = true
	}
	onState := s.onState
	// Queued under the lock, so the host sees changes in the order they
	// happened.
	if onState != nil {
		s.notifier.post(func() { onState(state) })
	}
	s.mu.Unlock()
}

func (s *session) state() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// plainHTTPPort is the port whose traffic a relay could read and alter. A
// relay is meant to see a destination and ciphertext, so a connection to it
// is never carried through one.
const plainHTTPPort = 80

// route decides how a new connection to host and port starts. An undeclared
// host is direct whatever else is true, and so is the plain-HTTP port of a
// declared one: in every mode, and whatever is known about the host's direct
// path.
func (s *session) route(host string, port int) route {
	if s == nil || s.mode == ModeOff || port == plainHTTPPort || !s.hosts.match(host) {
		return routeDirect
	}
	if s.mode == ModeAlways {
		return routeRelay
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, blocked := s.blocked[normalizeHost(host)]; blocked {
		return routeRelay
	}
	return routeDirectFirst
}

// networkEpoch returns the current network epoch.
func (s *session) networkEpoch() uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}

// directFailed records that the direct path to a declared host failed, and
// starts the relay connection the next connection to it will need. It reports
// whether a relay may be used for this host now.
//
// epoch is the network epoch the failed connection was dialed in. A
// connection from before a network change fails because its network is
// gone, which says nothing about the host on the new one, so nothing is
// recorded for it. Nothing is recorded either while the platform says the
// device has no network at all.
func (s *session) directFailed(host string, epoch uint64) bool {
	if s == nil || s.mode != ModeAuto || !s.hosts.match(host) {
		return false
	}
	s.mu.Lock()
	if s.ended || epoch != s.epoch || (s.netSeen && !s.netLast.Up) {
		s.mu.Unlock()
		return false
	}
	s.blocked[normalizeHost(host)] = struct{}{}
	s.mu.Unlock()
	s.tunnel.need()
	return true
}

// reportFailure is the application's own report. It has no connection to
// date it by, so it counts for the network in force when it arrives.
func (s *session) reportFailure(host string) {
	s.directFailed(host, s.networkEpoch())
}

// updateNetwork starts a new network epoch when the observation differs from
// the last one. The first observation is the baseline. Every observation is
// passed to the engine, which keeps its own baseline.
func (s *session) updateNetwork(state NetworkState) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	changed := s.netSeen && state != s.netLast
	s.netSeen = true
	s.netLast = state
	if changed {
		s.epoch++
		s.blocked = make(map[string]struct{})
	}
	s.mu.Unlock()
	if s.tunnel == nil {
		return
	}
	s.tunnel.engine.UpdateNetworkState(state)
	if changed {
		s.tunnel.networkChanged()
	}
}
