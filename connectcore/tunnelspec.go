// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/openrung/openrung/brokerapi"

	"github.com/openrung/openrung/connectcore/client"
)

// This file is the core-neutral tunnel seam: the way a host runs a tunnel
// core other than sing-box. The default seam (TunnelRuntime.Run) hands the
// runtime a generated sing-box config and checks the tunnel through the
// loopback proxy port that config binds. A runtime that also implements
// SpecRuntime is handed a TunnelSpec instead, builds its own configuration
// from it, and is checked through the dialer its runs expose, so nothing has
// to listen for the tunnel at all.

// TunnelSpec describes one connect-ladder candidate without reference to any
// tunnel core. It carries what a core needs to reach the relay in proxy mode
// and nothing else: no inbound, no DNS shape, no routing rules.
type TunnelSpec struct {
	// Relay is the candidate as the broker served it: the endpoint, the
	// credential the relay accepts (ClientID, Flow) and the REALITY
	// parameters (ServerName, RealityPublicKey, ShortID). When the engine
	// retried the relay on another address family, the endpoint here is the
	// one that answered.
	Relay brokerapi.RelayDescriptor
	// BridgeHost and BridgePort name a loopback bridge the core connects to
	// in place of Relay.PublicHost and Relay.PublicPort: the relay's WSS
	// front adapter, or a punched path. Both are zero when the core dials the
	// relay itself. The credential and the REALITY parameters are the relay's
	// either way; only the address the outbound connects to changes.
	BridgeHost string
	BridgePort int
}

// OutboundAddress returns the address the core's outbound connects to: the
// bridge when one is in use, the relay's own endpoint otherwise.
func (spec TunnelSpec) OutboundAddress() (host string, port int) {
	// The same condition the sing-box config builder applies to its input.
	if spec.BridgeHost != "" && spec.BridgePort > 0 {
		return spec.BridgeHost, spec.BridgePort
	}
	return spec.Relay.PublicHost, spec.Relay.PublicPort
}

// tunnelSpecFor reduces a candidate's config input to the spec. The input is
// built the same way for every runtime, so the direct, punched and WSS paths
// reach a SpecRuntime with exactly the relay and bridge they give sing-box.
func tunnelSpecFor(input client.SingBoxConfigInput) TunnelSpec {
	return TunnelSpec{Relay: input.Relay, BridgeHost: input.BridgeHost, BridgePort: input.BridgePort}
}

// SpecRuntime is an optional extension of TunnelRuntime for a runtime that
// executes a tunnel core other than sing-box. When the runtime assigned to
// Engine.TunnelRuntime implements it, the engine calls RunSpec for every
// candidate and never builds a sing-box config or calls Run.
//
// RunSpec carries the TunnelRuntime contract: it returns at launched, context
// cancellation aborts a launch, and a launch failure or an exit delivered
// through Done carries enough for the shared failure classifier. In addition:
//
//   - Every run it returns must implement TunnelDialer. The engine has no
//     other way to reach the tunnel, and a run without one fails its
//     candidate as a local error.
//   - It is proxy mode only. A connect in TUN mode fails at the
//     "tunnel_runtime" stage, before anything is dialed.
//   - The engine resolves and reserves no local proxy port, and changes no OS
//     proxy setting. The host carries traffic with Engine.DialTunnel.
//   - A spec carries no routing, so rules given to SetSplitTunnel do not
//     reach the runtime.
type SpecRuntime interface {
	RunSpec(ctx context.Context, spec TunnelSpec) (TunnelRun, error)
}

// TunnelDialer is implemented by the runs of a SpecRuntime: it opens a
// connection to address through the tunnel. network is "tcp" unless the core
// supports more. The address is passed as the caller gave it, so a hostname
// reaches the core unresolved and is resolved at the relay.
//
// A returned connection proves nothing about the relay: a core may hand one
// back before it has contacted the relay at all. The engine therefore treats a
// run as ready once it has started, and decides the candidate with its own
// start-up probe through this dialer, under the probe's own deadlines.
//
// DialContext must be safe for concurrent use, must return promptly once its
// context is done, and must fail once the run has stopped. The engine's probes
// abandon a dial by cancelling its context when a request times out, so a
// dialer that ignored the context would keep one goroutine per probe request
// blocked until the run stopped. Stopping the run closes the connections it
// handed out.
type TunnelDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

var (
	// ErrTunnelNotConnected is returned by DialTunnel while no candidate is
	// promoted: before a connect, during the ladder, in a recovery gap, and
	// from the moment a disconnect (or a switch to another connect) is
	// requested.
	ErrTunnelNotConnected = errors.New("no tunnel is connected")
	// ErrTunnelHasNoDialer is returned by DialTunnel when the connected
	// tunnel is reached through a local proxy port or a TUN device rather
	// than a dialer.
	ErrTunnelHasNoDialer = errors.New("the connected tunnel has no dialer")

	errSpecRuntimeTUN  = errors.New("TUN mode is not available with this tunnel runtime: it supports proxy mode only")
	errSpecRunNoDialer = errors.New("tunnel runtime returned a run without a dialer")
)

// DialTunnel opens a connection to address through the promoted candidate's
// tunnel. It is how a host whose runtime is a SpecRuntime carries traffic;
// with any other runtime it returns ErrTunnelHasNoDialer.
//
// The connection belongs to the run that was live when it was dialed: a
// failover or a disconnect closes it, and the caller dials again once the
// engine reports connected.
func (s *Engine) DialTunnel(ctx context.Context, network, address string) (net.Conn, error) {
	s.mu.Lock()
	var active *candidateResult
	// A connection being torn down still holds its run until the teardown
	// reaches it; that run is about to stop and must not be handed out.
	if s.conn != nil && !s.conn.disconnecting {
		active = s.conn.active
	}
	s.mu.Unlock()
	if active == nil {
		return nil, ErrTunnelNotConnected
	}
	if active.dialer == nil {
		return nil, ErrTunnelHasNoDialer
	}
	return active.dialer.DialContext(ctx, network, address)
}

// SuspectTunnel tells the engine that connections the host carries through
// the promoted tunnel are failing. A host that dials through DialTunnel sees
// a relay stop answering on its own connections well before the periodic
// health sweeps add up to a verdict; this brings that verdict forward without
// changing who gives it.
//
// The engine runs a health sweep now and, while sweeps keep failing, the
// next ones SuspectProbeInterval apart instead of HealthProbeInterval. The
// rest is the health monitor as it always is: HealthFailureThreshold
// consecutive failures and a local network that is alive start a failover,
// a local network that looks down does not, and the first sweep that passes
// ends the suspicion. The host's report alone never retires a relay.
//
// It returns at once and is safe to call from any goroutine. A call made
// while a suspicion is being checked, or while a sweep is running that then
// passes, is absorbed, and a call with no tunnel promoted does nothing.
// Sweeps a suspicion starts begin at least SuspectProbeInterval apart, but
// each call that follows a passed sweep starts another: a host limits how
// often it reports.
func (s *Engine) SuspectTunnel() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil || s.conn.disconnecting || s.conn.active == nil {
		return
	}
	select {
	case s.conn.suspect <- struct{}{}:
	default:
	}
}

// specRuntime returns the host's runtime when it takes a TunnelSpec, else nil.
// A mobile host owns the sole runtime through MobileHost (validateMobile).
func (s *Engine) specRuntime() SpecRuntime {
	if s.Mobile != nil {
		return nil
	}
	rt, _ := s.TunnelRuntime.(SpecRuntime)
	return rt
}

// validateTunnelRuntime refuses the combination a SpecRuntime cannot serve.
// A spec describes proxy mode only: there is no core-neutral shape for a TUN
// inbound, its routes or its DNS. Like a refused elevation, this is a local
// precondition checked before a telemetry session exists or anything is dialed.
func (s *Engine) validateTunnelRuntime() error {
	if s.specRuntime() != nil && s.tunMode() {
		return errSpecRuntimeTUN
	}
	return nil
}

// reservesProxyPort reports whether this session binds the stable loopback
// proxy port. TUN mode binds none, and neither does a SpecRuntime, whose runs
// are reached through their dialer.
func (s *Engine) reservesProxyPort() bool {
	return !s.tunMode() && s.specRuntime() == nil
}

// launchSpecTunnel is launchTunnel for a SpecRuntime: no config is built, and
// the run is ready once it has started. The returned duration is the launch
// itself. Errors are staged like launchTunnel's, and a started run is left in
// res for the caller to stop.
func (s *Engine) launchSpecTunnel(res *candidateResult, rt SpecRuntime, spec TunnelSpec) (int64, error) {
	started := time.Now()
	run, err := rt.RunSpec(res.ctx, spec)
	if err == nil && run == nil {
		err = errors.New("runtime returned no run")
	}
	if err != nil {
		s.diagnostics.learnTunnelError(err)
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
	dialer, ok := run.(TunnelDialer)
	if !ok {
		return 0, markLocalCandidateError("tunnel_start", errSpecRunNoDialer)
	}
	res.dialer = dialer
	if _, err := s.awaitTunnelReady(res.ctx, res, 0); err != nil {
		if _, transportFailure := wssTransportStage(err); transportFailure {
			return 0, err
		}
		return 0, markLocalCandidateError("tunnel_start", err)
	}
	return time.Since(started).Milliseconds(), nil
}
