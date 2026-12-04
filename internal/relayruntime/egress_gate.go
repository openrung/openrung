// SPDX-License-Identifier: GPL-3.0-or-later

package relayruntime

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Per-client limits.
//
// xray dials every destination from the relay host's own address, so the host
// firewall cannot tell one client's connections from another's. A client that
// holds its own credential (an access lease) is identifiable inside xray,
// though: the engine routes each lease's traffic to a SOCKS5 outbound that
// presents the lease label to the EgressGate below, a loopback SOCKS5 server
// in the relay process that counts what each label holds open and how fast it
// reaches new destinations, and dials on its behalf.

// ClientLimits bounds what one client may do through the relay.
type ClientLimits struct {
	// MaxTCP is the most TCP connections one client may have open at once.
	// Zero means no cap.
	MaxTCP int
	// NewDestRate and NewDestBurst bound how fast one client may reach new
	// destinations, TCP and UDP alike: a destination (address and port) the
	// client has not used within DestMemory takes one token from a bucket
	// that holds NewDestBurst and refills at NewDestRate a second. A
	// destination the client already uses costs nothing. A zero rate means
	// no bound; a zero burst holds one second's refill.
	NewDestRate  int
	NewDestBurst int
}

const (
	DefaultClientMaxTCP       = 128
	DefaultClientNewDestRate  = 2
	DefaultClientNewDestBurst = 200
	// DestMemory is how long after its last use a destination still counts
	// as one the client already uses.
	DestMemory = 10 * time.Minute
	// UDPFlowIdle is how long after a UDP flow's last datagram, in either
	// direction, its association still accepts the destination's replies.
	UDPFlowIdle = 60 * time.Second
)

// Enabled reports whether any limit is set.
func (l ClientLimits) Enabled() bool { return l.MaxTCP > 0 || l.NewDestRate > 0 }

// burst is the bucket size: NewDestBurst, or one second's refill.
func (l ClientLimits) burst() int {
	if l.NewDestBurst > 0 {
		return l.NewDestBurst
	}
	return l.NewDestRate
}

func (l ClientLimits) newDests() string {
	if l.NewDestRate <= 0 {
		return "off"
	}
	return fmt.Sprintf("%d/s (burst %d)", l.NewDestRate, l.burst())
}

func (l ClientLimits) String() string {
	tcp := "off"
	if l.MaxTCP > 0 {
		tcp = strconv.Itoa(l.MaxTCP)
	}
	return fmt.Sprintf("%s TCP connections, %s new destinations", tcp, l.newDests())
}

// EgressGateEndpoint is how xray reaches the gate: its loopback address and
// the password every client label authenticates with.
type EgressGateEndpoint struct {
	Addr   string
	Secret string
}

const (
	gateHandshakeTimeout = 10 * time.Second
	gateDialTimeout      = 10 * time.Second
	gateUDPBufferSize    = 64 * 1024
	gateRefusalLogEvery  = time.Minute
	gateSweepEvery       = time.Minute
	// One association tracks at most this many destinations and names.
	gateAssociationFlows = 4096
	gateAssociationNames = 256
)

// SOCKS5 (RFC 1928, RFC 1929) constants the gate speaks.
const (
	socksVersion         = 5
	socksAuthPassword    = 2
	socksAuthNone        = 0xff
	socksCmdConnect      = 1
	socksCmdUDPAssociate = 3
	socksAtypIPv4        = 1
	socksAtypDomain      = 3
	socksAtypIPv6        = 4

	socksReplySucceeded       = 0
	socksReplyFailure         = 1
	socksReplyNotAllowed      = 2
	socksReplyHostUnreachable = 4
	socksReplyCmdUnsupported  = 7
)

// EgressGate is the loopback SOCKS5 server that enforces ClientLimits. The
// SOCKS username is the client label; the password is the gate's secret, so
// nothing else on the host can borrow it. It refuses the destinations xray's
// egress guard refuses, checking each address as it is dialled, because
// xray's per-client routing rule matches before xray resolves a domain.
type EgressGate struct {
	Limits ClientLimits
	// Logf receives limit refusals (client label and which cap, never a
	// destination or payload). Nil discards them.
	Logf func(string, ...any)

	// allowGuarded drops the egress guard. Test-only, like
	// XrayConfigInput.disableEgressGuard: tests reach loopback servers.
	allowGuarded bool
	now          func() time.Time

	listener net.Listener
	secret   string
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup

	mu      sync.Mutex
	clients map[string]*clientUsage
}

type clientUsage struct {
	tcp    int
	assocs int
	// tokens is the new-destination bucket as of filled; dests holds when
	// the client last used each destination it has paid for; open counts its
	// TCP connections to a destination, which stays in use while any is open.
	tokens float64
	filled time.Time
	dests  map[netip.AddrPort]time.Time
	open   map[netip.AddrPort]int
	logged map[string]time.Time
}

// Start listens on an ephemeral IPv4 loopback port, where the management
// inbound also lives, and serves until ctx ends or Close is called.
func (g *EgressGate) Start(ctx context.Context) error {
	var secret [16]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return fmt.Errorf("egress gate secret: %w", err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("egress gate listen: %w", err)
	}
	if g.now == nil {
		g.now = time.Now
	}
	g.secret = hex.EncodeToString(secret[:])
	g.listener = listener
	g.clients = map[string]*clientUsage{}
	g.ctx, g.cancel = context.WithCancel(ctx)

	g.wg.Add(2)
	go func() {
		defer g.wg.Done()
		<-g.ctx.Done()
		_ = listener.Close()
	}()
	go func() {
		defer g.wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			g.wg.Add(1)
			go func() {
				defer g.wg.Done()
				g.handle(conn)
			}()
		}
	}()
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		ticker := time.NewTicker(gateSweepEvery)
		defer ticker.Stop()
		for {
			select {
			case <-g.ctx.Done():
				return
			case <-ticker.C:
				g.sweep()
			}
		}
	}()
	return nil
}

// Endpoint returns the address and secret xray's per-client outbounds use.
func (g *EgressGate) Endpoint() EgressGateEndpoint {
	return EgressGateEndpoint{Addr: g.listener.Addr().String(), Secret: g.secret}
}

// Close stops the gate and every connection through it.
func (g *EgressGate) Close() {
	if g.cancel == nil {
		return
	}
	g.cancel()
	g.wg.Wait()
}

func (g *EgressGate) logf(format string, args ...any) {
	if g.Logf != nil {
		g.Logf(format, args...)
	}
}

func (g *EgressGate) handle(conn net.Conn) {
	defer conn.Close()
	// Close the connection when the gate stops, so a blocked read returns.
	stop := context.AfterFunc(g.ctx, func() { _ = conn.Close() })
	defer stop()

	_ = conn.SetDeadline(time.Now().Add(gateHandshakeTimeout))
	client, err := g.authenticate(conn)
	if err != nil {
		return
	}
	cmd, dest, err := readSocksRequest(conn)
	if err != nil {
		return
	}
	switch cmd {
	case socksCmdConnect:
		g.connect(conn, client, dest)
	case socksCmdUDPAssociate:
		g.associate(conn, client)
	default:
		_ = writeSocksReply(conn, socksReplyCmdUnsupported, netip.AddrPort{})
	}
}

// authenticate runs the method negotiation and username/password
// subnegotiation and returns the client label.
func (g *EgressGate) authenticate(conn net.Conn) (string, error) {
	var head [2]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return "", err
	}
	if head[0] != socksVersion {
		return "", errors.New("not socks5")
	}
	methods := make([]byte, head[1])
	if _, err := io.ReadFull(conn, methods); err != nil {
		return "", err
	}
	offered := false
	for _, m := range methods {
		offered = offered || m == socksAuthPassword
	}
	if !offered {
		_, _ = conn.Write([]byte{socksVersion, socksAuthNone})
		return "", errors.New("password auth not offered")
	}
	if _, err := conn.Write([]byte{socksVersion, socksAuthPassword}); err != nil {
		return "", err
	}

	user, err := readAuthField(conn, true)
	if err != nil {
		return "", err
	}
	pass, err := readAuthField(conn, false)
	if err != nil {
		return "", err
	}
	if user == "" || subtle.ConstantTimeCompare([]byte(pass), []byte(g.secret)) != 1 {
		_, _ = conn.Write([]byte{1, 1})
		return "", errors.New("bad credentials")
	}
	if _, err := conn.Write([]byte{1, 0}); err != nil {
		return "", err
	}
	return user, nil
}

// readAuthField reads one RFC 1929 length-prefixed field; the first one is
// preceded by the subnegotiation version.
func readAuthField(r io.Reader, first bool) (string, error) {
	if first {
		var ver [1]byte
		if _, err := io.ReadFull(r, ver[:]); err != nil {
			return "", err
		}
		if ver[0] != 1 {
			return "", errors.New("bad auth version")
		}
	}
	var n [1]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return "", err
	}
	field := make([]byte, n[0])
	if _, err := io.ReadFull(r, field); err != nil {
		return "", err
	}
	return string(field), nil
}

// socksDest is a request's destination: an address or a domain, and a port.
type socksDest struct {
	addr   netip.Addr
	domain string
	port   uint16
}

func readSocksRequest(r io.Reader) (byte, socksDest, error) {
	var head [3]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, socksDest{}, err
	}
	if head[0] != socksVersion {
		return 0, socksDest{}, errors.New("not socks5")
	}
	dest, err := readSocksAddr(r)
	return head[1], dest, err
}

func readSocksAddr(r io.Reader) (socksDest, error) {
	var atyp [1]byte
	if _, err := io.ReadFull(r, atyp[:]); err != nil {
		return socksDest{}, err
	}
	var dest socksDest
	switch atyp[0] {
	case socksAtypIPv4:
		var b [4]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return socksDest{}, err
		}
		dest.addr = netip.AddrFrom4(b)
	case socksAtypIPv6:
		var b [16]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return socksDest{}, err
		}
		dest.addr = netip.AddrFrom16(b).Unmap()
	case socksAtypDomain:
		var n [1]byte
		if _, err := io.ReadFull(r, n[:]); err != nil {
			return socksDest{}, err
		}
		b := make([]byte, n[0])
		if _, err := io.ReadFull(r, b); err != nil {
			return socksDest{}, err
		}
		dest.domain = string(b)
	default:
		return socksDest{}, errors.New("bad address type")
	}
	var port [2]byte
	if _, err := io.ReadFull(r, port[:]); err != nil {
		return socksDest{}, err
	}
	dest.port = binary.BigEndian.Uint16(port[:])
	return dest, nil
}

func appendSocksAddr(b []byte, addr netip.AddrPort) []byte {
	ip := addr.Addr().Unmap()
	if ip.Is4() {
		a := ip.As4()
		b = append(append(b, socksAtypIPv4), a[:]...)
	} else {
		a := ip.As16()
		b = append(append(b, socksAtypIPv6), a[:]...)
	}
	return binary.BigEndian.AppendUint16(b, addr.Port())
}

func writeSocksReply(w io.Writer, code byte, bound netip.AddrPort) error {
	if !bound.IsValid() {
		bound = netip.AddrPortFrom(netip.IPv4Unspecified(), 0)
	}
	_, err := w.Write(appendSocksAddr([]byte{socksVersion, code, 0}, bound))
	return err
}

// resolve returns a UDP destination's permitted addresses, guarded ones
// removed, in the resolver's order of preference.
func (g *EgressGate) resolve(ctx context.Context, dest socksDest) []netip.Addr {
	addrs := []netip.Addr{dest.addr}
	if dest.domain != "" {
		ctx, cancel := context.WithTimeout(ctx, gateDialTimeout)
		defer cancel()
		resolved, err := net.DefaultResolver.LookupNetIP(ctx, "ip", dest.domain)
		if err != nil {
			return nil
		}
		addrs = resolved
	}
	permitted := addrs[:0]
	for _, addr := range addrs {
		addr = addr.Unmap().WithZone("")
		if g.allowGuarded || !egressGuarded(addr) {
			permitted = append(permitted, addr)
		}
	}
	return permitted
}

var errGateRefused = errors.New("destination refused")

// plainAddrPort returns addr as the gate keys destinations: an IPv4-mapped
// address as IPv4, and no zone.
func plainAddrPort(addr netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(addr.Addr().Unmap().WithZone(""), addr.Port())
}

func (g *EgressGate) connect(conn net.Conn, client string, dest socksDest) {
	if !g.acquireTCP(client) {
		_ = writeSocksReply(conn, socksReplyNotAllowed, netip.AddrPort{})
		return
	}
	defer g.releaseTCP(client)

	host := dest.domain
	if host == "" {
		if !dest.addr.IsValid() {
			_ = writeSocksReply(conn, socksReplyNotAllowed, netip.AddrPort{})
			return
		}
		host = dest.addr.String()
	}
	// The dialer resolves a name and races its addresses across families
	// within one timeout. Control runs for every address it is about to
	// connect to, so the guard and the new-destination budget apply to
	// exactly what is dialled.
	var refused atomic.Bool
	dialer := net.Dialer{
		Timeout: gateDialTimeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			target, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			target = plainAddrPort(target)
			if (!g.allowGuarded && egressGuarded(target.Addr())) || !g.admitDest(client, target) {
				refused.Store(true)
				return errGateRefused
			}
			return nil
		},
	}
	target, err := dialer.DialContext(g.ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(dest.port))))
	if err != nil {
		code := byte(socksReplyHostUnreachable)
		if refused.Load() {
			code = socksReplyNotAllowed
		}
		_ = writeSocksReply(conn, code, netip.AddrPort{})
		return
	}
	// A destination stays in use for as long as a connection to it is open.
	if remote, ok := target.RemoteAddr().(*net.TCPAddr); ok {
		dest := plainAddrPort(remote.AddrPort())
		g.holdDest(client, dest, 1)
		defer g.holdDest(client, dest, -1)
	}
	defer target.Close()
	if err := writeSocksReply(conn, socksReplySucceeded, netip.AddrPort{}); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	stop := context.AfterFunc(g.ctx, func() { _ = target.Close() })
	defer stop()

	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		// A clean EOF half-closes so the other direction can finish; an error
		// ends both.
		if tcp, ok := dst.(*net.TCPConn); ok && err == nil {
			_ = tcp.CloseWrite()
		} else {
			_ = dst.Close()
			_ = src.Close()
		}
		done <- struct{}{}
	}
	go pipe(target, conn)
	go pipe(conn, target)
	<-done
	<-done
}

// associate serves one UDP association: datagrams from xray on a loopback
// socket, relayed through one egress socket, until the control connection
// closes.
func (g *EgressGate) associate(ctrl net.Conn, client string) {
	local, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		_ = writeSocksReply(ctrl, socksReplyFailure, netip.AddrPort{})
		return
	}
	defer local.Close()
	egress, err := net.ListenUDP("udp", nil)
	if err != nil {
		_ = writeSocksReply(ctrl, socksReplyFailure, netip.AddrPort{})
		return
	}
	defer egress.Close()

	g.mu.Lock()
	g.usage(client).assocs++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.usage(client).assocs--
		g.mu.Unlock()
	}()

	if err := writeSocksReply(ctrl, socksReplySucceeded, local.LocalAddr().(*net.UDPAddr).AddrPort()); err != nil {
		return
	}
	_ = ctrl.SetDeadline(time.Time{})

	// The association ends with its control connection (or the gate).
	go func() {
		_, _ = io.Copy(io.Discard, ctrl)
		_ = local.Close()
		_ = egress.Close()
	}()

	var mu sync.Mutex
	var peer netip.AddrPort // xray's end, learned from the first datagram
	// flows holds when this association last exchanged a datagram with each
	// destination it sent to, and when the gate last admitted it. Only those
	// destinations' replies come back, and only while the flow is active:
	// within UDPFlowIdle of its last datagram in either direction.
	type flow struct{ active, admitted time.Time }
	flows := map[netip.AddrPort]flow{}

	go func() {
		buf := make([]byte, gateUDPBufferSize)
		for {
			n, from, err := egress.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			from = plainAddrPort(from)
			now := g.now()
			mu.Lock()
			to := peer
			f, known := flows[from]
			live := known && now.Sub(f.active) < UDPFlowIdle
			keep := live && now.Sub(f.admitted) >= UDPFlowIdle
			if live {
				f.active = now
				if keep {
					f.admitted = now
				}
				flows[from] = f
			}
			mu.Unlock()
			if !to.IsValid() || !live {
				continue
			}
			if keep {
				// A flow that only receives is still using its destination.
				g.keepDest(client, from)
			}
			packet := appendSocksAddr([]byte{0, 0, 0}, from)
			packet = append(packet, buf[:n]...)
			_, _ = local.WriteToUDPAddrPort(packet, to)
		}
	}()

	// send relays payload to target if the client may reach it; the error is
	// the egress socket's. An active flow asks the gate again only once per
	// UDPFlowIdle, which keeps the destination in use without taking the
	// gate's lock for every datagram.
	send := func(target netip.AddrPort, payload []byte) error {
		now := g.now()
		mu.Lock()
		f, known := flows[target]
		if !known && len(flows) >= gateAssociationFlows {
			for dest, old := range flows {
				if now.Sub(old.active) >= UDPFlowIdle {
					delete(flows, dest)
				}
			}
			if len(flows) >= gateAssociationFlows {
				mu.Unlock()
				return nil
			}
		}
		mu.Unlock()
		if !known || now.Sub(f.admitted) >= UDPFlowIdle {
			if !g.admitDest(client, target) {
				return nil
			}
			f.admitted = now
		}
		mu.Lock()
		f.active = now
		flows[target] = f
		mu.Unlock()
		_, err := egress.WriteToUDPAddrPort(payload, target)
		return err
	}

	// names holds each domain's addresses while its flow is active, so a
	// flow keeps its address and an idle name is resolved afresh.
	type resolution struct {
		addrs []netip.Addr
		used  time.Time
	}
	names := map[string]*resolution{}

	buf := make([]byte, gateUDPBufferSize)
	for {
		n, from, err := local.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		mu.Lock()
		if !peer.IsValid() && from.Addr().Unmap().IsLoopback() {
			peer = from
		}
		ok := from == peer
		mu.Unlock()
		if !ok {
			continue
		}
		dest, payload, err := parseSocksUDP(buf[:n])
		if err != nil {
			continue
		}
		if dest.domain == "" {
			target := plainAddrPort(netip.AddrPortFrom(dest.addr, dest.port))
			if g.allowGuarded || !egressGuarded(target.Addr()) {
				_ = send(target, payload)
			}
			continue
		}
		now := g.now()
		name := names[dest.domain]
		if name == nil || now.Sub(name.used) >= UDPFlowIdle {
			if name == nil && len(names) >= gateAssociationNames {
				clear(names)
			}
			name = &resolution{addrs: g.resolve(g.ctx, dest)}
			names[dest.domain] = name
		}
		name.used = now
		// The resolver lists the address it prefers first, and that one
		// carries the flow. One the host has no route to gives way to the
		// next.
		for len(name.addrs) > 0 {
			err := send(netip.AddrPortFrom(name.addrs[0], dest.port), payload)
			if !errors.Is(err, syscall.ENETUNREACH) && !errors.Is(err, syscall.EHOSTUNREACH) {
				break
			}
			name.addrs = name.addrs[1:]
		}
	}
}

// parseSocksUDP splits an RFC 1928 UDP request header from its payload.
// Fragmented datagrams are not supported.
func parseSocksUDP(packet []byte) (socksDest, []byte, error) {
	if len(packet) < 4 || packet[0] != 0 || packet[1] != 0 || packet[2] != 0 {
		return socksDest{}, nil, errors.New("bad udp header")
	}
	r := &sliceReader{b: packet[3:]}
	dest, err := readSocksAddr(r)
	if err != nil {
		return socksDest{}, nil, err
	}
	return dest, r.b, nil
}

type sliceReader struct{ b []byte }

func (r *sliceReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

// usage returns client's entry, creating it with a full bucket. Callers hold
// g.mu.
func (g *EgressGate) usage(client string) *clientUsage {
	u := g.clients[client]
	if u == nil {
		u = &clientUsage{
			tokens: float64(g.Limits.burst()),
			filled: g.now(),
			dests:  map[netip.AddrPort]time.Time{},
			open:   map[netip.AddrPort]int{},
			logged: map[string]time.Time{},
		}
		g.clients[client] = u
	}
	return u
}

// refusedLocked logs a refusal at most once per client and limit per
// gateRefusalLogEvery. Callers hold g.mu.
func (g *EgressGate) refusedLocked(client, what, limit string) {
	u := g.usage(client)
	now := g.now()
	if last, ok := u.logged[what]; ok && now.Sub(last) < gateRefusalLogEvery {
		return
	}
	u.logged[what] = now
	g.logf("client %s reached its limit of %s %s", client, limit, what)
}

func (g *EgressGate) acquireTCP(client string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	u := g.usage(client)
	if g.Limits.MaxTCP > 0 && u.tcp >= g.Limits.MaxTCP {
		g.refusedLocked(client, "TCP connections", strconv.Itoa(g.Limits.MaxTCP))
		return false
	}
	u.tcp++
	return true
}

func (g *EgressGate) releaseTCP(client string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.usage(client).tcp--
}

// refillLocked brings client's bucket up to now. Callers hold g.mu.
func (g *EgressGate) refillLocked(u *clientUsage, now time.Time) {
	if elapsed := now.Sub(u.filled); elapsed > 0 {
		u.tokens = min(float64(g.Limits.burst()), u.tokens+elapsed.Seconds()*float64(g.Limits.NewDestRate))
	}
	u.filled = now
}

// admitDest reports whether client may reach dest now and records the use: a
// destination it used within DestMemory always may, a new one takes a token
// from its bucket.
func (g *EgressGate) admitDest(client string, dest netip.AddrPort) bool {
	if g.Limits.NewDestRate <= 0 {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	u := g.usage(client)
	if last, ok := u.dests[dest]; u.open[dest] == 0 && (!ok || now.Sub(last) >= DestMemory) {
		g.refillLocked(u, now)
		if u.tokens < 1 {
			g.refusedLocked(client, "new destinations", g.Limits.newDests())
			return false
		}
		u.tokens--
	}
	u.dests[dest] = now
	return true
}

// keepDest marks a destination client already uses as used now.
func (g *EgressGate) keepDest(client string, dest netip.AddrPort) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if u := g.clients[client]; u != nil {
		if _, ok := u.dests[dest]; ok {
			u.dests[dest] = g.now()
		}
	}
}

// holdDest counts a TCP connection of client's to dest opening (+1) or
// closing (-1). The destination was admitted when the connection was dialled;
// it is not forgotten while a connection is open, and its DestMemory runs
// from when the last one closes.
func (g *EgressGate) holdDest(client string, dest netip.AddrPort, delta int) {
	if g.Limits.NewDestRate <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	u := g.usage(client)
	u.dests[dest] = g.now()
	if u.open[dest] += delta; u.open[dest] <= 0 {
		delete(u.open, dest)
	}
}

// pruneLocked forgets client's destinations past DestMemory, and the client
// itself once it holds nothing and its bucket is full again. The sweep calls
// it for every client. Callers hold g.mu.
func (g *EgressGate) pruneLocked(client string, now time.Time) {
	u := g.clients[client]
	if u == nil {
		return
	}
	for dest, last := range u.dests {
		if now.Sub(last) >= DestMemory && u.open[dest] == 0 {
			delete(u.dests, dest)
		}
	}
	if u.tcp > 0 || u.assocs > 0 || len(u.dests) > 0 {
		return
	}
	g.refillLocked(u, now)
	if u.tokens >= float64(g.Limits.burst()) {
		delete(g.clients, client)
	}
}

func (g *EgressGate) sweep() {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	for client := range g.clients {
		g.pruneLocked(client, now)
	}
}

// egressGuardPrefixes parses egressGuardCIDRs once.
var egressGuardPrefixes = func() []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(egressGuardCIDRs))
	for _, cidr := range egressGuardCIDRs {
		prefixes = append(prefixes, netip.MustParsePrefix(cidr))
	}
	return prefixes
}()

// egressGuarded reports whether xray's egress guard refuses addr.
func egressGuarded(addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, prefix := range egressGuardPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}
