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
	"time"
)

// Per-client limits.
//
// xray dials every destination from the relay host's own address, so the host
// firewall cannot tell one client's connections from another's. A client that
// holds its own credential (an access lease) is identifiable inside xray,
// though: the engine routes each lease's traffic to a SOCKS5 outbound that
// presents the lease label to the EgressGate below, a loopback SOCKS5 server
// in the relay process that counts what each label holds open and dials on
// its behalf.

// ClientLimits caps what one client may hold open through the relay at once.
// A zero field means no cap.
type ClientLimits struct {
	// MaxTCP is the most TCP connections one client may have open at once.
	MaxTCP int
	// MaxUDPFlows is the most UDP flows one client may have at once. A flow
	// is a destination address and port with traffic in either direction
	// within the last UDPFlowIdle.
	MaxUDPFlows int
}

const (
	DefaultClientMaxTCP      = 128
	DefaultClientMaxUDPFlows = 64
	// UDPFlowIdle is how long a UDP flow counts after its last packet.
	UDPFlowIdle = 60 * time.Second
)

// Enabled reports whether any cap is set.
func (l ClientLimits) Enabled() bool { return l.MaxTCP > 0 || l.MaxUDPFlows > 0 }

func (l ClientLimits) String() string {
	format := func(n int) string {
		if n <= 0 {
			return "off"
		}
		return strconv.Itoa(n)
	}
	return fmt.Sprintf("%s TCP connections, %s UDP flows", format(l.MaxTCP), format(l.MaxUDPFlows))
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
// egress guard refuses, after its own name resolution, because xray's
// per-client routing rule matches before xray resolves a domain.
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
	flows  map[netip.AddrPort]time.Time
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
		ticker := time.NewTicker(UDPFlowIdle)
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

// resolve returns the destination's permitted addresses, guarded ones
// removed.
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
		addr = addr.Unmap()
		if g.allowGuarded || !egressGuarded(addr) {
			permitted = append(permitted, addr)
		}
	}
	return permitted
}

func (g *EgressGate) connect(conn net.Conn, client string, dest socksDest) {
	if !g.acquireTCP(client) {
		_ = writeSocksReply(conn, socksReplyNotAllowed, netip.AddrPort{})
		return
	}
	defer g.releaseTCP(client)

	addrs := g.resolve(g.ctx, dest)
	if len(addrs) == 0 {
		_ = writeSocksReply(conn, socksReplyNotAllowed, netip.AddrPort{})
		return
	}
	var target net.Conn
	var err error
	for _, addr := range addrs {
		dialer := net.Dialer{Timeout: gateDialTimeout}
		target, err = dialer.DialContext(g.ctx, "tcp", netip.AddrPortFrom(addr, dest.port).String())
		if err == nil {
			break
		}
	}
	if err != nil {
		_ = writeSocksReply(conn, socksReplyHostUnreachable, netip.AddrPort{})
		return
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
		g.pruneLocked(client, g.now())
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
	// sent holds when this association last sent to each destination; only
	// those destinations' replies come back, and only within UDPFlowIdle.
	sent := map[netip.AddrPort]time.Time{}
	resolved := map[string][]netip.Addr{}

	go func() {
		buf := make([]byte, gateUDPBufferSize)
		for {
			n, from, err := egress.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
			mu.Lock()
			to, last := peer, sent[from]
			mu.Unlock()
			if !to.IsValid() || g.now().Sub(last) >= UDPFlowIdle {
				continue
			}
			g.touchFlow(client, from)
			packet := appendSocksAddr([]byte{0, 0, 0}, from)
			packet = append(packet, buf[:n]...)
			_, _ = local.WriteToUDPAddrPort(packet, to)
		}
	}()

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
		addr := dest.addr
		if dest.domain != "" {
			addrs, cached := resolved[dest.domain]
			if !cached {
				addrs = g.resolve(g.ctx, dest)
				resolved[dest.domain] = addrs
			}
			if len(addrs) == 0 {
				continue
			}
			addr = addrs[0]
		} else if !g.allowGuarded && egressGuarded(addr) {
			continue
		}
		target := netip.AddrPortFrom(addr, dest.port)
		if !g.admitFlow(client, target) {
			continue
		}
		now := g.now()
		mu.Lock()
		if len(sent) >= 1024 {
			for dest, last := range sent {
				if now.Sub(last) >= UDPFlowIdle {
					delete(sent, dest)
				}
			}
		}
		sent[target] = now
		mu.Unlock()
		_, _ = egress.WriteToUDPAddrPort(payload, target)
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

// usage returns client's entry, creating it. Callers hold g.mu.
func (g *EgressGate) usage(client string) *clientUsage {
	u := g.clients[client]
	if u == nil {
		u = &clientUsage{flows: map[netip.AddrPort]time.Time{}, logged: map[string]time.Time{}}
		g.clients[client] = u
	}
	return u
}

// refusedLocked logs a refusal at most once per client and cap per
// gateRefusalLogEvery. Callers hold g.mu.
func (g *EgressGate) refusedLocked(client, what string, limit int) {
	u := g.usage(client)
	now := g.now()
	if last, ok := u.logged[what]; ok && now.Sub(last) < gateRefusalLogEvery {
		return
	}
	u.logged[what] = now
	g.logf("client %s reached its limit of %d %s", client, limit, what)
}

func (g *EgressGate) acquireTCP(client string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	u := g.usage(client)
	if g.Limits.MaxTCP > 0 && u.tcp >= g.Limits.MaxTCP {
		g.refusedLocked(client, "TCP connections", g.Limits.MaxTCP)
		return false
	}
	u.tcp++
	return true
}

func (g *EgressGate) releaseTCP(client string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.usage(client).tcp--
	g.pruneLocked(client, g.now())
}

// admitFlow records traffic to dest and reports whether it may pass: an
// existing flow always may, a new one only while the client is under its cap.
func (g *EgressGate) admitFlow(client string, dest netip.AddrPort) bool {
	if g.Limits.MaxUDPFlows <= 0 {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	u := g.usage(client)
	if _, ok := u.flows[dest]; !ok && len(u.flows) >= g.Limits.MaxUDPFlows {
		expireFlows(u, now)
		if len(u.flows) >= g.Limits.MaxUDPFlows {
			g.refusedLocked(client, "UDP flows", g.Limits.MaxUDPFlows)
			return false
		}
	}
	u.flows[dest] = now
	return true
}

// touchFlow keeps a flow alive on reply traffic.
func (g *EgressGate) touchFlow(client string, dest netip.AddrPort) {
	if g.Limits.MaxUDPFlows <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if u := g.clients[client]; u != nil {
		if _, ok := u.flows[dest]; ok {
			u.flows[dest] = g.now()
		}
	}
}

func expireFlows(u *clientUsage, now time.Time) {
	for dest, last := range u.flows {
		if now.Sub(last) >= UDPFlowIdle {
			delete(u.flows, dest)
		}
	}
}

// pruneLocked expires client's idle flows and forgets the client once it
// holds nothing. Callers hold g.mu.
func (g *EgressGate) pruneLocked(client string, now time.Time) {
	u := g.clients[client]
	if u == nil {
		return
	}
	expireFlows(u, now)
	if u.tcp == 0 && u.assocs == 0 && len(u.flows) == 0 {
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
