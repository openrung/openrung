// SPDX-License-Identifier: MPL-2.0

// Package xrayrt runs Xray-core inside the process as a connectcore tunnel
// runtime. It is a connectcore.SpecRuntime: the engine hands it a core-neutral
// TunnelSpec for each candidate, and it starts one Xray instance per run with
// a single outbound (VLESS over TCP with REALITY and the Vision flow) and no
// inbound. Nothing listens for the tunnel. A run is reached only through its
// DialContext, which the engine uses for its own checks and exposes to the
// host as Engine.DialTunnel.
package xrayrt

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/openrung/openrung/connectcore"

	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
)

// Runtime is the connectcore.SpecRuntime. The zero value is ready to use and
// holds no state: every run owns its instance.
type Runtime struct{}

// New returns the runtime to assign to connectcore.Engine.TunnelRuntime.
func New() *Runtime { return &Runtime{} }

var (
	_ connectcore.TunnelRuntime = (*Runtime)(nil)
	_ connectcore.SpecRuntime   = (*Runtime)(nil)
	_ connectcore.TunnelDialer  = (*run)(nil)
)

var errConfigRun = errors.New("xrayrt runs a tunnel from a TunnelSpec, not from a sing-box config")

// Run exists because SpecRuntime extends TunnelRuntime. The engine never
// calls it for a runtime that implements RunSpec.
func (*Runtime) Run(context.Context, []byte) (connectcore.TunnelRun, error) {
	return nil, errConfigRun
}

// RunSpec builds the configuration for one candidate and starts an instance
// for it. It returns once the instance has started, which says nothing about
// the relay: the outbound contacts the relay only when a connection is
// dialed, so the engine's probe through the run's dialer decides the
// candidate.
func (*Runtime) RunSpec(ctx context.Context, spec connectcore.TunnelSpec) (connectcore.TunnelRun, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	config, err := buildConfig(spec)
	if err != nil {
		return nil, fmt.Errorf("xrayrt: %w", err)
	}
	instance, err := core.New(config)
	if err != nil {
		return nil, fmt.Errorf("xrayrt: create instance: %w", err)
	}
	if err := instance.Start(); err != nil {
		_ = instance.Close()
		return nil, fmt.Errorf("xrayrt: start instance: %w", err)
	}
	if err := ctx.Err(); err != nil {
		// The launch was cancelled while the instance came up: never hand
		// back a live run.
		_ = instance.Close()
		return nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	return &run{
		instance: instance,
		ctx:      runCtx,
		cancel:   cancel,
		done:     make(chan error, 1),
		conns:    make(map[*conn]struct{}),
	}, nil
}

// run is one started instance. It implements connectcore.TunnelRun and
// connectcore.TunnelDialer.
type run struct {
	instance *core.Instance
	// ctx is the parent of every connection's context; Stop cancels it, which
	// ends the outbound side of each connection.
	ctx    context.Context
	cancel context.CancelFunc
	done   chan error

	mu      sync.Mutex
	stopped bool
	conns   map[*conn]struct{}

	stopOnce sync.Once
}

// Done delivers nil once Stop has ended the run, then is closed. An instance
// in the same process does not exit by itself, so there is no other report.
func (r *run) Done() <-chan error { return r.done }

// Stop closes every connection the run handed out and then the instance. It
// blocks until both are done. The grace period is unused: nothing here is
// asked to stop and then waited for.
func (r *run) Stop(time.Duration) error {
	r.stopOnce.Do(func() {
		r.mu.Lock()
		r.stopped = true
		open := make([]*conn, 0, len(r.conns))
		for c := range r.conns {
			open = append(open, c)
		}
		r.conns = nil
		r.mu.Unlock()

		r.cancel()
		for _, c := range open {
			_ = c.Close()
		}
		_ = r.instance.Close()
		r.done <- nil
		close(r.done)
	})
	return nil
}

// DialContext opens a TCP connection to address through the relay. A hostname
// is passed to the relay unresolved. The connection is returned before the
// relay has been contacted; a relay that cannot be reached shows up as an
// error from the connection's first Read. The connection does not honour
// deadlines: a caller bounds a read by closing the connection.
//
// ctx bounds the dial only. The connection outlives it and ends when it is
// closed or the run stops.
func (r *run) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	dest, err := destination(network, address)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tracker := &errorTracker{}
	// A value-only child of the run's context: it is cancelled with the run
	// and registers nothing that would have to be released per connection.
	connCtx := session.TrackedConnectionError(r.ctx, tracker)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return nil, ErrRunStopped
	}
	inner, err := core.Dial(connCtx, r.instance, dest)
	if err != nil {
		return nil, newOutboundError(err)
	}
	c := &conn{Conn: inner, run: r, tracker: tracker}
	r.conns[c] = struct{}{}
	return c, nil
}

func (r *run) forget(c *conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.conns, c)
}

// conn is a connection through the tunnel. It reports the outbound's failure
// where the core's pipe would only say it was closed.
type conn struct {
	net.Conn
	run     *run
	tracker *errorTracker

	closeOnce sync.Once
	closeErr  error
}

func (c *conn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		if reported := c.tracker.reported(); reported != nil {
			err = reported
		}
	}
	return n, err
}

func (c *conn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		if reported := c.tracker.reported(); reported != nil {
			err = reported
		}
	}
	return n, err
}

func (c *conn) Close() error {
	c.closeOnce.Do(func() {
		c.run.forget(c)
		c.closeErr = c.Conn.Close()
	})
	return c.closeErr
}
