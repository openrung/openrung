// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// This file carries one accepted proxy connection to its destination. It is
// where the routing and replay rules live.
//
// A host the application did not declare is connected direct and copied, and
// nothing else in this file applies to it.
//
// A declared host in ModeAuto starts on the direct path, and the connection
// is watched until the destination has answered. If the direct path fails
// first (the dial fails, the connection is reset or closed, or the
// destination sends nothing within a deadline of the application's first
// byte), the host is remembered as needing a relay until the network changes.
// Whether this connection itself moves to the relay is a separate and
// stricter question, because "no answer came back" does not prove that
// nothing was received:
//
//   - Nothing was sent on the direct path: the connection continues through
//     the relay.
//   - Exactly one complete TLS ClientHello without early data was sent,
//     nothing after it, and no byte from the destination has reached the
//     application: the ClientHello is sent again through the relay, and the
//     application sees one slow connection. A ClientHello commits a server
//     to nothing.
//   - Anything else: the connection is closed with an error, and only later
//     connections use the relay. Application data is never sent twice, and
//     no request is ever retried here; that decision is the application's.
//
// To keep the second case available for as long as possible, the proxy
// forwards nothing beyond a complete ClientHello on the direct path until the
// destination has answered.

// The proxy's own log lines, one for each connection a relay carries. They
// say which way a connection went and never where it was going.
const (
	noteRelayed = "a connection to a declared host is carried through the relay"
	noteMoved   = "a connection to a declared host moved to the relay after its direct path failed"
)

// maxHeld bounds the application bytes kept back while a verdict or a relay
// is awaited. Beyond it the proxy stops reading from the application.
const maxHeld = 64 << 10

const copyBufferSize = 32 << 10

// carry connects an authenticated request to its destination and copies
// until the connection ends. It owns app from here on.
func (p *proxy) carry(app net.Conn, req request) {
	sess := p.session.Load()
	// Whatever this connection learns about the direct path, it learns about
	// the network it started on.
	epoch := sess.networkEpoch()
	switch sess.route(req.host, req.port) {
	case routeDirect:
		upstream, err := p.dialDirect("tcp", req.address(), p.timing.plainDial)
		if err != nil {
			req.refuse(err)
			_ = app.Close()
			return
		}
		if err := req.accept(); err != nil {
			_ = upstream.Close()
			_ = app.Close()
			return
		}
		splice(app, upstream)

	case routeRelay:
		p.carryThroughRelay(sess, app, req)

	case routeDirectFirst:
		direct, err := p.dialDirect("tcp", req.address(), p.timing.directDial)
		if err != nil {
			// The direct connection never opened, so nothing was sent.
			if !sess.directFailed(req.host, epoch) {
				req.refuse(err)
				_ = app.Close()
				return
			}
			p.carryThroughRelay(sess, app, req)
			return
		}
		if err := req.accept(); err != nil {
			_ = direct.Close()
			_ = app.Close()
			return
		}
		c := p.newCarried(sess, app, req)
		c.epoch = epoch
		c.direct = direct
		c.phase = phaseWatching
		go c.pumpFromApp()
		c.readDirect()
	}
}

// carryThroughRelay opens the connection through the relay from the start.
func (p *proxy) carryThroughRelay(sess *session, app net.Conn, req request) {
	relay, err := sess.tunnel.dial(context.Background(), req.address())
	if err != nil {
		req.refuse(err)
		_ = app.Close()
		return
	}
	if err := req.accept(); err != nil {
		_ = relay.Close()
		_ = app.Close()
		return
	}
	sess.tunnel.note(noteRelayed)
	c := p.newCarried(sess, app, req)
	c.relay = relay
	c.phase = phaseRelay
	go c.pumpFromApp()
	c.readRelay()
}

// splice copies both ways between the application and a direct connection to
// an undeclared host. The application finishing its side half-closes the
// destination; the destination finishing ends the connection.
func splice(app, upstream net.Conn) {
	go func() {
		if _, err := io.Copy(upstream, app); err != nil {
			abort(upstream)
			abort(app)
			return
		}
		closeWrite(upstream)
	}()
	if _, err := io.Copy(app, upstream); err != nil {
		abort(app)
		abort(upstream)
		return
	}
	_ = app.Close()
	_ = upstream.Close()
}

type carryPhase int

const (
	// phaseWatching: on the direct path, and the destination has not sent a
	// byte yet. The only phase in which the connection can move to a relay.
	phaseWatching carryPhase = iota
	// phaseDirect: the destination answered on the direct path.
	phaseDirect
	// phaseSwitching: the direct path failed and a relay is being dialed.
	phaseSwitching
	// phaseRelay: carried through the relay.
	phaseRelay
	phaseEnded
)

// carried is one connection to a declared host.
type carried struct {
	p      *proxy
	sess   *session
	app    net.Conn
	req    request
	opened time.Time
	// epoch is the network epoch the direct connection was dialed in. A
	// failure is recorded against the host only while it is still current.
	epoch uint64
	// ctx ends with the connection, so a wait for the relay does not outlive
	// a connection the application has already closed.
	ctx    context.Context
	cancel context.CancelFunc

	// mu guards the fields below. upstream is the write lock for whichever
	// connection carries the application's bytes; it is taken while mu is
	// still held and mu is then released, so writes happen in the order they
	// were decided and mu is never held across a write.
	mu       sync.Mutex
	upstream sync.Mutex
	moved    *sync.Cond // phase changed

	phase  carryPhase
	direct net.Conn
	relay  *relayedConn

	// What the application has sent on the direct path while watching, and
	// when it first sent anything.
	sentAny bool
	sentAt  time.Time
	verdict helloVerdict
	// sent is a copy of those bytes, kept only while they are, or may still
	// become, a lone ClientHello.
	sent []byte
	// held is what the application sent that has not been forwarded
	// anywhere: bytes behind a complete ClientHello, and bytes that arrived
	// while a relay was being dialed.
	held   []byte
	appEOF bool

	firstByte     *time.Timer // direct path: the destination's first byte
	relayWatch    *time.Timer // relay path: the first byte through the tunnel
	relayAnswered bool
	linger        *time.Timer
}

func (p *proxy) newCarried(sess *session, app net.Conn, req request) *carried {
	c := &carried{p: p, sess: sess, app: app, req: req, opened: time.Now()}
	c.moved = sync.NewCond(&c.mu)
	c.ctx, c.cancel = context.WithCancel(context.Background())
	return c
}

// pumpFromApp reads the application's bytes and sends them wherever the
// connection currently goes.
func (c *carried) pumpFromApp() {
	buffer := make([]byte, copyBufferSize)
	for {
		n, err := c.app.Read(buffer)
		if n > 0 && !c.fromApp(buffer[:n]) {
			return
		}
		if err != nil {
			c.appDone(err)
			return
		}
	}
}

// fromApp handles one chunk from the application. It reports false once the
// connection has ended.
func (c *carried) fromApp(chunk []byte) bool {
	c.mu.Lock()
	// Stop reading from the application while too much is kept back.
	for len(c.held) >= maxHeld && (c.phase == phaseWatching || c.phase == phaseSwitching) {
		c.moved.Wait()
	}
	switch c.phase {
	case phaseWatching:
		forward := c.watchLocked(chunk)
		if len(forward) == 0 {
			c.mu.Unlock()
			return true
		}
		if !c.sentAny {
			c.sentAny = true
			c.sentAt = time.Now()
			c.firstByte = time.AfterFunc(c.p.timing.firstByte, func() { c.directFailed(true) })
		}
		direct := c.direct
		c.upstream.Lock()
		c.mu.Unlock()
		_, err := direct.Write(forward)
		c.upstream.Unlock()
		if err != nil {
			c.directFailed(false)
		}
		return true

	case phaseSwitching:
		c.held = append(c.held, chunk...)
		c.mu.Unlock()
		return true

	case phaseDirect:
		direct := c.direct
		c.upstream.Lock()
		c.mu.Unlock()
		_, err := direct.Write(chunk)
		c.upstream.Unlock()
		if err != nil {
			c.end(true)
			return false
		}
		return true

	case phaseRelay:
		relay := c.relay
		c.watchRelayLocked()
		c.upstream.Lock()
		c.mu.Unlock()
		_, err := relay.Write(chunk)
		c.upstream.Unlock()
		if err != nil {
			c.relayFailed()
			c.end(true)
			return false
		}
		return true
	}
	c.mu.Unlock()
	return false
}

// watchLocked decides what part of a chunk goes to the direct path while the
// destination has not answered, and returns it.
func (c *carried) watchLocked(chunk []byte) []byte {
	switch {
	case c.verdict == helloRefused:
		// Not a lone ClientHello: nothing here can be replayed, so there is
		// nothing to keep and no reason to hold anything back.
		return chunk
	case c.verdict == helloComplete:
		// A complete ClientHello is already out. Nothing follows it on the
		// direct path until the destination answers.
		c.held = append(c.held, chunk...)
		return nil
	}
	seen := len(c.sent)
	candidate := append(c.sent, chunk...)
	verdict, n := parseClientHello(candidate)
	c.verdict = verdict
	switch verdict {
	case helloIncomplete:
		c.sent = candidate
		return chunk
	case helloComplete:
		c.sent = candidate[:n:n]
		c.held = append(c.held, candidate[n:]...)
		return candidate[seen:n]
	default:
		c.sent = nil
		return chunk
	}
}

// appDone handles the end of the application's side.
func (c *carried) appDone(err error) {
	if !errors.Is(err, io.EOF) {
		c.end(true)
		return
	}
	c.mu.Lock()
	switch c.phase {
	case phaseWatching:
		// The application finished sending before the destination answered.
		// Whatever it sent is final now, so it is not a handshake to replay.
		c.appEOF = true
		c.verdict = helloRefused
		c.sent = nil
		if len(c.held) > 0 {
			// Still held back; the half-close follows it once it is sent.
			c.mu.Unlock()
			return
		}
		direct := c.direct
		c.upstream.Lock()
		c.mu.Unlock()
		closeWrite(direct)
		c.upstream.Unlock()
	case phaseDirect:
		c.appEOF = true
		direct := c.direct
		c.upstream.Lock()
		c.mu.Unlock()
		closeWrite(direct)
		c.upstream.Unlock()
	case phaseRelay:
		// A tunnel connection cannot be half-closed. Leave it open for the
		// rest of the response, for a bounded time.
		if c.linger == nil {
			c.linger = time.AfterFunc(c.p.timing.halfClose, func() { c.end(false) })
		}
		c.mu.Unlock()
	case phaseSwitching:
		c.mu.Unlock()
		c.end(false)
	default:
		c.mu.Unlock()
	}
}

// readDirect reads from the direct connection: the first read decides the
// watch, and the rest is the response.
func (c *carried) readDirect() {
	buffer := make([]byte, copyBufferSize)
	n, err := c.direct.Read(buffer)
	if n == 0 {
		// Reset, closed, or cut off by the first-byte deadline, before the
		// destination sent anything.
		c.directFailed(false)
		return
	}
	if !c.directAnswered() {
		return
	}
	if _, werr := c.app.Write(buffer[:n]); werr != nil {
		c.end(true)
		return
	}
	if err == nil {
		err = c.copyOpening(buffer)
	} else {
		c.openingEnded(err)
	}
	switch {
	case err == nil:
		// Past the opening stretch: plain copy for the rest of the response.
		_ = c.direct.SetReadDeadline(time.Time{})
		_, err = io.Copy(c.app, c.direct)
		c.end(err != nil)
	case errors.Is(err, io.EOF):
		c.end(false)
	default:
		c.end(true)
	}
}

// copyOpening copies the response for the rest of the opening stretch of a
// direct connection, which is counted from the application's first byte (or
// from the connection opening, if the destination spoke first). A reset in
// that stretch counts as the path being refused: the connection fails, since
// the application is already inside an exchange that no other connection can
// continue, and the next one uses the relay. It returns nil when the stretch
// is over.
func (c *carried) copyOpening(buffer []byte) error {
	c.mu.Lock()
	from := c.sentAt
	c.mu.Unlock()
	if from.IsZero() {
		from = c.opened
	}
	deadline := from.Add(c.p.timing.earlyReset)
	for {
		if err := c.direct.SetReadDeadline(deadline); err != nil {
			return nil
		}
		n, err := c.direct.Read(buffer)
		if n > 0 {
			if _, werr := c.app.Write(buffer[:n]); werr != nil {
				return werr
			}
		}
		switch {
		case err == nil:
		case errors.Is(err, os.ErrDeadlineExceeded):
			return nil
		default:
			c.openingEnded(err)
			return err
		}
	}
}

// openingEnded records a direct connection that failed in its opening
// stretch after the destination had answered. Only a failure the destination
// or the network caused counts: an orderly end does not, and neither does
// anything that follows the application ending its own side.
func (c *carried) openingEnded(err error) {
	if errors.Is(err, io.EOF) {
		return
	}
	c.mu.Lock()
	ours := c.phase == phaseEnded || c.appEOF
	c.mu.Unlock()
	if !ours {
		c.sess.directFailed(c.req.host, c.epoch)
	}
}

// directAnswered ends the watch: the destination sent a byte on the direct
// path. What was held back is released to it, in order.
func (c *carried) directAnswered() bool {
	c.mu.Lock()
	if c.phase != phaseWatching {
		c.mu.Unlock()
		return false
	}
	c.phase = phaseDirect
	c.stopTimerLocked(&c.firstByte)
	c.sent = nil
	held, halfClose := c.held, c.appEOF
	c.held = nil
	direct := c.direct
	c.moved.Broadcast()
	if len(held) == 0 {
		// Nothing to release, so nothing to wait for. The pump may be in the
		// middle of a write the destination is not reading, and it holds the
		// write lock for as long as that takes: an answer that arrives
		// meanwhile must not queue behind it. (With nothing held, a
		// half-close has already been passed on by the pump itself.)
		c.mu.Unlock()
		return true
	}
	// Bytes are held only behind a complete ClientHello, and from then on
	// the pump forwards nothing, so this lock is free or about to be.
	c.upstream.Lock()
	c.mu.Unlock()
	_, err := direct.Write(held)
	if err == nil && halfClose {
		closeWrite(direct)
	}
	c.upstream.Unlock()
	if err != nil {
		c.end(true)
		return false
	}
	return true
}

// directFailed ends the watch the other way: the direct path failed before
// the destination sent anything. The host is recorded as needing a relay, and
// this connection moves to the relay only if doing so sends no application
// data twice.
//
// silence says the first-byte deadline ran out, as opposed to the connection
// being reset or closed. Once the application has ended its own side, a
// destination that closes in turn is behaving normally and nothing is
// recorded; one that stays silent until the deadline still is.
func (c *carried) directFailed(silence bool) {
	c.mu.Lock()
	if c.phase != phaseWatching {
		c.mu.Unlock()
		return
	}
	c.stopTimerLocked(&c.firstByte)
	nothingSent := !c.sentAny
	loneHello := c.verdict == helloComplete && len(c.held) == 0
	carryOver := (nothingSent || loneHello) && !c.appEOF
	record := silence || !c.appEOF
	if carryOver {
		c.phase = phaseSwitching
	}
	direct := c.direct
	c.moved.Broadcast()
	c.mu.Unlock()

	_ = direct.Close()
	relayAllowed := record && c.sess.directFailed(c.req.host, c.epoch)
	if !carryOver || !relayAllowed {
		c.end(true)
		return
	}
	go c.switchToRelay()
}

// switchToRelay dials the relay and continues the connection through it. If
// a ClientHello went out on the direct path it is sent again first; anything
// the application sent since was never forwarded and follows it.
func (c *carried) switchToRelay() {
	relay, err := c.sess.tunnel.dial(c.ctx, c.req.address())
	if err != nil {
		c.end(true)
		return
	}
	c.mu.Lock()
	if c.phase != phaseSwitching {
		c.mu.Unlock()
		_ = relay.Close()
		return
	}
	c.phase = phaseRelay
	c.relay = relay
	c.sess.tunnel.note(noteMoved)
	first := append(c.sent, c.held...)
	c.sent, c.held = nil, nil
	if len(first) > 0 {
		c.watchRelayLocked()
	}
	c.moved.Broadcast()
	c.upstream.Lock()
	c.mu.Unlock()
	if len(first) > 0 {
		_, err = relay.Write(first)
	}
	c.upstream.Unlock()
	if err != nil {
		c.relayFailed()
		c.end(true)
		return
	}
	c.readRelay()
}

// watchRelayLocked starts the wait for the first byte through the relay. A
// tunnel connection exists before the relay has been contacted and does not
// honour deadlines, so an unreachable relay or destination is noticed here.
func (c *carried) watchRelayLocked() {
	if c.relayWatch != nil || c.relayAnswered {
		return
	}
	c.relayWatch = time.AfterFunc(c.p.timing.relayFirstByte, func() {
		c.mu.Lock()
		answered := c.relayAnswered
		c.mu.Unlock()
		if !answered {
			c.relayFailed()
			c.end(true)
		}
	})
}

// relayFailed tells the tunnel that the relay path failed this connection
// before a byte came back through it. A connection that has already ended
// tells it nothing: whatever its relay side then reports follows from the
// close, not from the relay.
func (c *carried) relayFailed() {
	c.mu.Lock()
	relay := c.relay
	report := c.phase == phaseRelay && !c.relayAnswered
	c.mu.Unlock()
	if report {
		relay.failed(c.req.host)
	}
}

// readRelay copies the response from the relay to the application.
func (c *carried) readRelay() {
	buffer := make([]byte, copyBufferSize)
	answered := false
	for {
		n, err := c.relay.Read(buffer)
		if n > 0 {
			if !answered {
				answered = true
				c.mu.Lock()
				c.relayAnswered = true
				c.stopTimerLocked(&c.relayWatch)
				c.mu.Unlock()
				c.relay.answered()
			}
			if _, werr := c.app.Write(buffer[:n]); werr != nil {
				c.end(true)
				return
			}
		}
		if err != nil {
			// A clean end of the response closes the application's side
			// cleanly. Anything else must not look like one.
			failed := !errors.Is(err, io.EOF)
			if failed {
				c.relayFailed()
			}
			c.end(failed)
			return
		}
	}
}

func (c *carried) stopTimerLocked(timer **time.Timer) {
	if *timer != nil {
		(*timer).Stop()
		*timer = nil
	}
}

// end closes the connection on every side. failed closes the application's
// side with a reset, so the application sees an error rather than what could
// pass for the orderly end of a response.
func (c *carried) end(failed bool) {
	c.mu.Lock()
	if c.phase == phaseEnded {
		c.mu.Unlock()
		return
	}
	c.phase = phaseEnded
	c.stopTimerLocked(&c.firstByte)
	c.stopTimerLocked(&c.relayWatch)
	c.stopTimerLocked(&c.linger)
	direct, relay := c.direct, c.relay
	c.held, c.sent = nil, nil
	c.moved.Broadcast()
	c.mu.Unlock()
	c.cancel()

	if direct != nil {
		_ = direct.Close()
	}
	if relay != nil {
		_ = relay.Close()
	}
	if failed {
		abort(c.app)
	} else {
		_ = c.app.Close()
	}
}

// abort closes a TCP connection with a reset instead of an orderly shutdown.
func abort(conn net.Conn) {
	if prefixed, ok := conn.(*prefixedConn); ok {
		conn = prefixed.Conn
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
}

// closeWrite half-closes a connection that supports it.
func closeWrite(conn net.Conn) {
	if prefixed, ok := conn.(*prefixedConn); ok {
		conn = prefixed.Conn
	}
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
	}
}
