// SPDX-License-Identifier: GPL-3.0-or-later

package relayruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func startTestGate(t *testing.T, limits ClientLimits, now func() time.Time) (*EgressGate, *logRecorder) {
	t.Helper()
	logs := &logRecorder{}
	gate := &EgressGate{Limits: limits, Logf: logs.logf, allowGuarded: true, now: now}
	if err := gate.Start(context.Background()); err != nil {
		t.Fatalf("start gate: %v", err)
	}
	t.Cleanup(gate.Close)
	return gate, logs
}

type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (l *logRecorder) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logRecorder) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// socksDial authenticates to the gate and sends one request, returning the
// control connection and the reply code.
func socksDial(t *testing.T, gate EgressGateEndpoint, user, pass string, cmd byte, dest netip.AddrPort) (net.Conn, byte, netip.AddrPort) {
	t.Helper()
	return socksRequest(t, gate, user, pass, appendSocksAddr([]byte{socksVersion, cmd, 0}, dest))
}

// appendSocksName is appendSocksAddr for a domain destination.
func appendSocksName(b []byte, name string, port uint16) []byte {
	b = append(append(b, socksAtypDomain, byte(len(name))), name...)
	return append(b, byte(port>>8), byte(port))
}

// socksConnectName asks the gate for a TCP connection to a named destination.
func socksConnectName(t *testing.T, gate EgressGateEndpoint, user, name string, port uint16) (net.Conn, byte) {
	t.Helper()
	conn, code, _ := socksRequest(t, gate, user, gate.Secret, appendSocksName([]byte{socksVersion, socksCmdConnect, 0}, name, port))
	return conn, code
}

func socksRequest(t *testing.T, gate EgressGateEndpoint, user, pass string, request []byte) (net.Conn, byte, netip.AddrPort) {
	t.Helper()
	conn, err := net.Dial("tcp", gate.Addr)
	if err != nil {
		t.Fatalf("dial gate: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte{socksVersion, 1, socksAuthPassword}); err != nil {
		t.Fatalf("write methods: %v", err)
	}
	var method [2]byte
	if _, err := io.ReadFull(conn, method[:]); err != nil || method[1] != socksAuthPassword {
		t.Fatalf("method reply %v, %v", method, err)
	}
	auth := []byte{1, byte(len(user))}
	auth = append(auth, user...)
	auth = append(auth, byte(len(pass)))
	auth = append(auth, pass...)
	if _, err := conn.Write(auth); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	var status [2]byte
	if _, err := io.ReadFull(conn, status[:]); err != nil {
		return conn, 0xff, netip.AddrPort{}
	}
	if status[1] != 0 {
		return conn, 0xff, netip.AddrPort{}
	}
	if _, err := conn.Write(request); err != nil {
		t.Fatalf("write request: %v", err)
	}
	var head [3]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		t.Fatalf("read reply: %v", err)
	}
	bound, err := readSocksAddr(conn)
	if err != nil {
		t.Fatalf("read bound address: %v", err)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, head[1], netip.AddrPortFrom(bound.addr, bound.port)
}

func startGateEchoServer(t *testing.T) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).AddrPort()
}

func startUDPEcho(t *testing.T) netip.AddrPort {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			_, _ = conn.WriteToUDPAddrPort(buf[:n], from)
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

func echoOnce(t *testing.T, conn net.Conn, msg string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := conn.Write([]byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != msg {
		t.Fatalf("echo = %q, %v; want %q", got, err, msg)
	}
}

func TestClientLimitsString(t *testing.T) {
	if got := (ClientLimits{MaxTCP: 128, NewDestRate: 2, NewDestBurst: 200}).String(); got != "128 TCP connections, 2/s (burst 200) new destinations" {
		t.Errorf("String() = %q", got)
	}
	if got := (ClientLimits{MaxTCP: 5}).String(); got != "5 TCP connections, off new destinations" {
		t.Errorf("String() = %q", got)
	}
	if got := (ClientLimits{NewDestRate: 3}).String(); got != "off TCP connections, 3/s (burst 3) new destinations" {
		t.Errorf("String() = %q", got)
	}
	if !(ClientLimits{NewDestRate: 1}).Enabled() {
		t.Error("a new-destination limit alone reports disabled")
	}
	if (ClientLimits{}).Enabled() {
		t.Error("zero limits report enabled")
	}
}

func TestEgressGateRefusesWrongSecret(t *testing.T) {
	gate, _ := startTestGate(t, ClientLimits{MaxTCP: 4}, nil)
	echo := startGateEchoServer(t)
	if _, code, _ := socksDial(t, gate.Endpoint(), "lease-a", "wrong", socksCmdConnect, echo); code != 0xff {
		t.Fatalf("wrong secret got reply %d, want an auth failure", code)
	}
	if _, code, _ := socksDial(t, gate.Endpoint(), "", gate.Endpoint().Secret, socksCmdConnect, echo); code != 0xff {
		t.Fatalf("empty client label got reply %d, want an auth failure", code)
	}
}

// Each client gets its own TCP budget, and closing a connection returns it.
func TestEgressGateCapsConcurrentTCPPerClient(t *testing.T) {
	gate, logs := startTestGate(t, ClientLimits{MaxTCP: 2}, nil)
	ep := gate.Endpoint()
	echo := startGateEchoServer(t)

	first, code, _ := socksDial(t, ep, "lease-a", ep.Secret, socksCmdConnect, echo)
	if code != socksReplySucceeded {
		t.Fatalf("first connect reply %d", code)
	}
	echoOnce(t, first, "one")
	second, code, _ := socksDial(t, ep, "lease-a", ep.Secret, socksCmdConnect, echo)
	if code != socksReplySucceeded {
		t.Fatalf("second connect reply %d", code)
	}
	echoOnce(t, second, "two")
	if _, code, _ := socksDial(t, ep, "lease-a", ep.Secret, socksCmdConnect, echo); code != socksReplyNotAllowed {
		t.Fatalf("third connect reply %d, want not allowed", code)
	}
	other, code, _ := socksDial(t, ep, "lease-b", ep.Secret, socksCmdConnect, echo)
	if code != socksReplySucceeded {
		t.Fatalf("another client's connect reply %d", code)
	}
	echoOnce(t, other, "other")

	first.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, code, _ := socksDial(t, ep, "lease-a", ep.Secret, socksCmdConnect, echo)
		if code == socksReplySucceeded {
			echoOnce(t, conn, "again")
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("closing a connection never freed its slot")
		}
		time.Sleep(20 * time.Millisecond)
	}

	got := logs.all()
	if !strings.Contains(got, "client lease-a reached its limit of 2 TCP connections") {
		t.Fatalf("refusal not logged: %q", got)
	}
	if strings.Contains(got, echo.String()) || strings.Contains(got, fmt.Sprint(echo.Port())) {
		t.Fatalf("refusal log names the destination: %q", got)
	}
}

func TestEgressGateRefusesGuardedDestinations(t *testing.T) {
	logs := &logRecorder{}
	gate := &EgressGate{Limits: ClientLimits{MaxTCP: 4}, Logf: logs.logf}
	if err := gate.Start(context.Background()); err != nil {
		t.Fatalf("start gate: %v", err)
	}
	defer gate.Close()
	ep := gate.Endpoint()
	echo := startGateEchoServer(t)
	if _, code, _ := socksDial(t, ep, "lease-a", ep.Secret, socksCmdConnect, echo); code != socksReplyNotAllowed {
		t.Fatalf("loopback destination reply %d, want not allowed", code)
	}
	// A name is guarded by the addresses it resolves to.
	if _, code := socksConnectName(t, ep, "lease-a", "localhost", echo.Port()); code != socksReplyNotAllowed {
		t.Fatalf("localhost reply %d, want not allowed", code)
	}
}

// testClock is a settable clock for the gate.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock { return &testClock{now: time.Unix(1_700_000_000, 0)} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// A new destination takes a token from the client's own bucket; one the
// client already uses is free, the bucket refills over time, and a
// destination left unused for DestMemory is new again.
func TestEgressGateBudgetsNewDestinationsPerClient(t *testing.T) {
	clock := newTestClock()
	gate, logs := startTestGate(t, ClientLimits{NewDestRate: 1, NewDestBurst: 2}, clock.Now)
	ep := gate.Endpoint()
	a, b, c := startGateEchoServer(t), startGateEchoServer(t), startGateEchoServer(t)
	connect := func(client string, dest netip.AddrPort) byte {
		t.Helper()
		conn, code, _ := socksDial(t, ep, client, ep.Secret, socksCmdConnect, dest)
		if code == socksReplySucceeded {
			echoOnce(t, conn, "ping")
		}
		conn.Close()
		return code
	}

	if connect("lease-a", a) != socksReplySucceeded || connect("lease-a", b) != socksReplySucceeded {
		t.Fatal("new destinations within the burst were refused")
	}
	if code := connect("lease-a", c); code != socksReplyNotAllowed {
		t.Fatalf("a third new destination got reply %d from a bucket of two, want not allowed", code)
	}
	for range 5 {
		if connect("lease-a", a) != socksReplySucceeded {
			t.Fatal("a destination the client already uses was refused")
		}
	}
	if connect("lease-b", c) != socksReplySucceeded {
		t.Fatal("another client's new destination was refused")
	}

	clock.Advance(time.Second)
	if connect("lease-a", c) != socksReplySucceeded {
		t.Fatal("the bucket did not refill")
	}
	if code := connect("lease-a", startGateEchoServer(t)); code != socksReplyNotAllowed {
		t.Fatalf("one second refilled more than one token: reply %d", code)
	}

	// After DestMemory the bucket is full again but a, b and c are new.
	clock.Advance(DestMemory)
	if connect("lease-a", a) != socksReplySucceeded || connect("lease-a", b) != socksReplySucceeded {
		t.Fatal("destinations were refused from a full bucket")
	}
	if code := connect("lease-a", c); code != socksReplyNotAllowed {
		t.Fatalf("a destination unused for DestMemory was still free: reply %d", code)
	}

	got := logs.all()
	if !strings.Contains(got, "client lease-a reached its limit of 1/s (burst 2) new destinations") {
		t.Fatalf("refusal not logged: %q", got)
	}
	if strings.Count(got, "lease-a reached") != 2 {
		t.Fatalf("want one refusal line per client and minute, got %q", got)
	}
	for _, dest := range []netip.AddrPort{a, b, c} {
		if strings.Contains(got, fmt.Sprint(dest.Port())) {
			t.Fatalf("refusal log names a destination: %q", got)
		}
	}
}

// An open connection keeps its destination in use, however long it lasts and
// whatever the sweep does meanwhile; the destination's memory runs from when
// its last connection closes.
func TestEgressGateKeepsAnOpenDestinationInUse(t *testing.T) {
	clock := newTestClock()
	gate, _ := startTestGate(t, ClientLimits{NewDestRate: 1, NewDestBurst: 1}, clock.Now)
	ep := gate.Endpoint()
	a := startGateEchoServer(t)
	connect := func(dest netip.AddrPort) (net.Conn, byte) {
		t.Helper()
		conn, code, _ := socksDial(t, ep, "lease-a", ep.Secret, socksCmdConnect, dest)
		if code == socksReplySucceeded {
			echoOnce(t, conn, "ping")
		}
		return conn, code
	}
	open := func() int {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.clients["lease-a"].open[a]
	}
	waitOpen := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); open() != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("open connections to the destination = %d, want %d", open(), want)
			}
		}
	}

	held, code := connect(a)
	if code != socksReplySucceeded {
		t.Fatalf("connect reply %d", code)
	}
	waitOpen(1)
	clock.Advance(2 * DestMemory)
	gate.sweep()
	// The bucket refilled meanwhile; spend it, so only a free destination
	// can connect.
	if conn, code := connect(startGateEchoServer(t)); code != socksReplySucceeded {
		t.Fatalf("new destination reply %d", code)
	} else {
		conn.Close()
	}
	second, code := connect(a)
	if code != socksReplySucceeded {
		t.Fatalf("a second connection to a destination in use got reply %d", code)
	}
	waitOpen(2)

	held.Close()
	second.Close()
	waitOpen(0)
	// Closed just now: still in use for DestMemory, then new again.
	clock.Advance(DestMemory - time.Second)
	gate.sweep()
	if conn, code := connect(startGateEchoServer(t)); code != socksReplySucceeded {
		t.Fatalf("new destination reply %d", code)
	} else {
		conn.Close()
	}
	if conn, code := connect(a); code != socksReplySucceeded {
		t.Fatalf("reconnect within DestMemory of the close got reply %d", code)
	} else {
		conn.Close()
	}
	waitOpen(0)
	clock.Advance(DestMemory)
	gate.sweep()
	if conn, code := connect(startGateEchoServer(t)); code != socksReplySucceeded {
		t.Fatalf("new destination reply %d", code)
	} else {
		conn.Close()
	}
	if _, code := connect(a); code != socksReplyNotAllowed {
		t.Fatalf("a destination closed for DestMemory got reply %d from an empty bucket, want not allowed", code)
	}
}

// The sweep forgets a client once it holds nothing and its bucket is full.
func TestEgressGateForgetsIdleClients(t *testing.T) {
	clock := newTestClock()
	gate, _ := startTestGate(t, ClientLimits{MaxTCP: 4, NewDestRate: 1, NewDestBurst: 2}, clock.Now)
	ep := gate.Endpoint()
	conn, code, _ := socksDial(t, ep, "lease-a", ep.Secret, socksCmdConnect, startGateEchoServer(t))
	if code != socksReplySucceeded {
		t.Fatalf("connect reply %d", code)
	}
	known := func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.clients["lease-a"] != nil
	}
	clock.Advance(2 * DestMemory)
	gate.sweep()
	if !known() {
		t.Fatal("a client with an open connection was forgotten")
	}
	conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for known() {
		if time.Now().After(deadline) {
			t.Fatal("an idle client was never forgotten")
		}
		time.Sleep(10 * time.Millisecond)
		clock.Advance(2 * DestMemory)
		gate.sweep()
	}
}

// A name is dialled across its addresses, so one that does not answer on the
// first family still connects.
func TestEgressGateDialsNamesAcrossFamilies(t *testing.T) {
	gate, _ := startTestGate(t, ClientLimits{MaxTCP: 4}, nil)
	echo := startGateEchoServer(t) // IPv4 loopback only
	conn, code := socksConnectName(t, gate.Endpoint(), "lease-a", "localhost", echo.Port())
	if code != socksReplySucceeded {
		t.Fatalf("connect to localhost reply %d", code)
	}
	echoOnce(t, conn, "named")
}

func TestEgressGateReportsUnreachableDestinations(t *testing.T) {
	gate, _ := startTestGate(t, ClientLimits{MaxTCP: 4}, nil)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closed := ln.Addr().(*net.TCPAddr).AddrPort()
	ln.Close()
	ep := gate.Endpoint()
	if _, code, _ := socksDial(t, ep, "lease-a", ep.Secret, socksCmdConnect, closed); code != socksReplyHostUnreachable {
		t.Fatalf("closed port reply %d, want host unreachable", code)
	}
}

type udpAssociation struct {
	ctrl  net.Conn
	conn  *net.UDPConn
	relay netip.AddrPort
}

func openAssociation(t *testing.T, gate *EgressGate, client string) *udpAssociation {
	t.Helper()
	ep := gate.Endpoint()
	ctrl, code, relay := socksDial(t, ep, client, ep.Secret, socksCmdUDPAssociate, netip.AddrPortFrom(netip.IPv4Unspecified(), 0))
	if code != socksReplySucceeded {
		t.Fatalf("associate reply %d", code)
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return &udpAssociation{ctrl: ctrl, conn: conn, relay: relay}
}

// roundTrip sends payload to dest through the association and reports whether
// the echo came back, checking its source header.
func (a *udpAssociation) roundTrip(t *testing.T, dest netip.AddrPort, payload string) bool {
	t.Helper()
	packet := appendSocksAddr([]byte{0, 0, 0}, dest)
	packet = append(packet, payload...)
	if _, err := a.conn.WriteToUDPAddrPort(packet, a.relay); err != nil {
		t.Fatalf("send: %v", err)
	}
	_ = a.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	buf := make([]byte, 2048)
	for {
		n, _, err := a.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			return false
		}
		from, got, err := parseSocksUDP(buf[:n])
		if err != nil {
			t.Fatalf("reply header: %v", err)
		}
		if netip.AddrPortFrom(from.addr, from.port) == dest && bytes.Equal(got, []byte(payload)) {
			return true
		}
	}
}

// UDP destinations draw on the same bucket as TCP ones.
func TestEgressGateBudgetsUDPDestinations(t *testing.T) {
	clock := newTestClock()
	gate, logs := startTestGate(t, ClientLimits{NewDestRate: 1, NewDestBurst: 2}, clock.Now)
	a, b, c := startUDPEcho(t), startUDPEcho(t), startUDPEcho(t)

	assoc := openAssociation(t, gate, "lease-a")
	if !assoc.roundTrip(t, a, "a") || !assoc.roundTrip(t, b, "b") {
		t.Fatal("destinations within the burst did not pass")
	}
	if assoc.roundTrip(t, c, "c") {
		t.Fatal("a third new destination passed a bucket of two")
	}
	if !assoc.roundTrip(t, a, "a again") {
		t.Fatal("a destination already in use was refused")
	}
	ep := gate.Endpoint()
	if _, code, _ := socksDial(t, ep, "lease-a", ep.Secret, socksCmdConnect, startGateEchoServer(t)); code != socksReplyNotAllowed {
		t.Fatalf("a TCP destination got reply %d with the bucket spent on UDP", code)
	}

	// Another client's bucket is its own.
	other := openAssociation(t, gate, "lease-b")
	if !other.roundTrip(t, c, "c") {
		t.Fatal("another client's destination was refused")
	}

	clock.Advance(time.Second)
	if !assoc.roundTrip(t, c, "c later") {
		t.Fatal("the bucket did not refill")
	}
	// A second association of the same client shares its destinations.
	second := openAssociation(t, gate, "lease-a")
	if !second.roundTrip(t, a, "a from another association") {
		t.Fatal("a destination the client uses was refused on a new association")
	}
	if !strings.Contains(logs.all(), "client lease-a reached its limit of 1/s (burst 2) new destinations") {
		t.Fatalf("refusal not logged: %q", logs.all())
	}
}

// With the budget off UDP passes unbounded.
func TestEgressGateUDPWithoutBudget(t *testing.T) {
	gate, _ := startTestGate(t, ClientLimits{MaxTCP: 1}, nil)
	assoc := openAssociation(t, gate, "lease-a")
	for i := range 5 {
		if !assoc.roundTrip(t, startUDPEcho(t), fmt.Sprint(i)) {
			t.Fatalf("destination %d did not pass with the budget off", i)
		}
	}
}

// A named UDP destination is resolved by the gate and keeps one address.
func TestEgressGateResolvesUDPNames(t *testing.T) {
	gate, _ := startTestGate(t, ClientLimits{NewDestRate: 1, NewDestBurst: 4}, nil)
	echo := startUDPEcho(t)
	// localhost may resolve to ::1 first; answer there too.
	if six, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback, Port: int(echo.Port())}); err == nil {
		defer six.Close()
		go func() {
			buf := make([]byte, 2048)
			for {
				n, from, err := six.ReadFromUDPAddrPort(buf)
				if err != nil {
					return
				}
				_, _ = six.WriteToUDPAddrPort(buf[:n], from)
			}
		}()
	}
	assoc := openAssociation(t, gate, "lease-a")
	var first netip.AddrPort
	for i := range 3 {
		payload := fmt.Sprint("named ", i)
		packet := append(appendSocksName([]byte{0, 0, 0}, "localhost", echo.Port()), payload...)
		if _, err := assoc.conn.WriteToUDPAddrPort(packet, assoc.relay); err != nil {
			t.Fatalf("send: %v", err)
		}
		_ = assoc.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 2048)
		n, _, err := assoc.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			t.Fatalf("no reply through a named destination: %v", err)
		}
		from, got, err := parseSocksUDP(buf[:n])
		if err != nil || string(got) != payload || from.port != echo.Port() || !from.addr.IsLoopback() {
			t.Fatalf("reply %q from %v (%v)", got, from, err)
		}
		if at := netip.AddrPortFrom(from.addr, from.port); i == 0 {
			first = at
		} else if at != first {
			t.Fatalf("the flow moved from %v to %v", first, at)
		}
	}
}

// A flow stays open to replies while datagrams move in either direction, so
// one that only receives is not cut off; once idle it closes.
func TestEgressGateKeepsAReceivingUDPFlowOpen(t *testing.T) {
	clock := newTestClock()
	gate, _ := startTestGate(t, ClientLimits{NewDestRate: 1, NewDestBurst: 1}, clock.Now)
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	defer server.Close()
	dest := server.LocalAddr().(*net.UDPAddr).AddrPort()

	assoc := openAssociation(t, gate, "lease-a")
	packet := append(appendSocksAddr([]byte{0, 0, 0}, dest), "hello"...)
	if _, err := assoc.conn.WriteToUDPAddrPort(packet, assoc.relay); err != nil {
		t.Fatalf("send: %v", err)
	}
	buf := make([]byte, 2048)
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, client, err := server.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("server never heard from the client: %v", err)
	}
	// reply sends one datagram from the server and reports whether the
	// client receives it.
	reply := func(payload string) bool {
		t.Helper()
		if _, err := server.WriteToUDPAddrPort([]byte(payload), client); err != nil {
			t.Fatalf("server send: %v", err)
		}
		_ = assoc.conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		for {
			n, _, err := assoc.conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				return false
			}
			if _, got, err := parseSocksUDP(buf[:n]); err == nil && string(got) == payload {
				return true
			}
		}
	}

	if !reply("at 0s") {
		t.Fatal("the first reply was dropped")
	}
	// Receive-only for ten minutes, a reply every half minute.
	for i := 1; i <= 20; i++ {
		clock.Advance(UDPFlowIdle / 2)
		if !reply(fmt.Sprint("reply ", i)) {
			t.Fatalf("reply %d was dropped %v after the client last sent", i, time.Duration(i)*UDPFlowIdle/2)
		}
	}
	// The destination stayed in use all along: sending again is free even
	// though the bucket of one is spent and DestMemory has passed.
	gate.mu.Lock()
	gate.clients["lease-a"].tokens = 0
	gate.clients["lease-a"].filled = clock.Now()
	gate.mu.Unlock()
	if _, err := assoc.conn.WriteToUDPAddrPort(packet, assoc.relay); err != nil {
		t.Fatalf("send: %v", err)
	}
	_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := server.ReadFromUDPAddrPort(buf); err != nil {
		t.Fatalf("a datagram to a destination in use was refused: %v", err)
	}

	clock.Advance(UDPFlowIdle)
	if reply("late") {
		t.Fatal("a reply passed after the flow went idle")
	}
}

// Datagrams from a destination the association never sent to are dropped.
func TestEgressGateDropsUnsolicitedUDP(t *testing.T) {
	gate, _ := startTestGate(t, ClientLimits{NewDestRate: 1, NewDestBurst: 4}, nil)
	// The server answers from a second socket the client never addressed.
	in, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	defer in.Close()
	out, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	defer out.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := in.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			_, _ = out.WriteToUDPAddrPort(buf[:n], from)
		}
	}()

	assoc := openAssociation(t, gate, "lease-a")
	dest := in.LocalAddr().(*net.UDPAddr).AddrPort()
	packet := append(appendSocksAddr([]byte{0, 0, 0}, dest), "hello"...)
	if _, err := assoc.conn.WriteToUDPAddrPort(packet, assoc.relay); err != nil {
		t.Fatalf("send: %v", err)
	}
	_ = assoc.conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if n, _, err := assoc.conn.ReadFromUDPAddrPort(make([]byte, 2048)); err == nil {
		t.Fatalf("forwarded %d bytes from a destination the client never sent to", n)
	}
}

func TestEgressGateRejectsUnsupportedCommands(t *testing.T) {
	gate, _ := startTestGate(t, ClientLimits{MaxTCP: 1}, nil)
	ep := gate.Endpoint()
	if _, code, _ := socksDial(t, ep, "lease-a", ep.Secret, 2 /* BIND */, startGateEchoServer(t)); code != socksReplyCmdUnsupported {
		t.Fatalf("BIND reply %d, want command unsupported", code)
	}
}

// writeRecordingXrayAPI fakes the xray CLI, logging every call's argv as a
// line and every JSON fragment it is handed.
func writeRecordingXrayAPI(t *testing.T, dir string) (path, calls, fragments string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake xray requires a POSIX shell")
	}
	path = filepath.Join(dir, "xray")
	calls = filepath.Join(dir, "calls")
	fragments = filepath.Join(dir, "fragments")
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
for arg in "$@"; do
  case "$arg" in
    *.json) cat "$arg" >> %q; echo >> %q ;;
  esac
done
if [ "$2" = ado ] && [ -e %q ]; then
  echo "existing tag found: x"
  exit 1
fi
echo ok
`, calls, fragments, fragments, filepath.Join(dir, "duplicate"))
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake xray: %v", err)
	}
	return path, calls, fragments
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestXrayAPIClientEgressCalls(t *testing.T) {
	dir := t.TempDir()
	path, calls, fragments := writeRecordingXrayAPI(t, dir)
	api := &XrayAPI{Path: path, Addr: "127.0.0.1:10085", Dir: dir}
	gate := EgressGateEndpoint{Addr: "127.0.0.1:41000", Secret: "s3cret"}
	if err := api.AddClientEgress(context.Background(), "lease-abc", gate); err != nil {
		t.Fatalf("AddClientEgress: %v", err)
	}
	if err := api.RemoveClientEgress(context.Background(), "lease-abc"); err != nil {
		t.Fatalf("RemoveClientEgress: %v", err)
	}

	got := readLines(t, calls)
	checkCalls := func(got, want []string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("calls = %q, want %q", got, want)
		}
		for i := range want {
			prefix, isFragment := strings.CutSuffix(want[i], "*.json")
			if isFragment && (!strings.HasPrefix(got[i], prefix) || !strings.HasSuffix(got[i], ".json")) || !isFragment && got[i] != want[i] {
				t.Errorf("call %d = %q, want %q", i, got[i], want[i])
			}
		}
	}
	checkCalls(got, []string{
		"api ado -s 127.0.0.1:10085 *.json",
		"api adrules -s 127.0.0.1:10085 -append *.json",
		"api rmrules -s 127.0.0.1:10085 egress-lease-abc",
		"api rmo -s 127.0.0.1:10085 egress-lease-abc",
	})

	// An outbound left by an earlier attempt may have its rule too, so a
	// retry drops that rule before appending it again.
	if err := os.WriteFile(filepath.Join(dir, "duplicate"), nil, 0o600); err != nil {
		t.Fatalf("mark duplicate: %v", err)
	}
	if err := api.AddClientEgress(context.Background(), "lease-abc", gate); err != nil {
		t.Fatalf("AddClientEgress retry: %v", err)
	}
	checkCalls(readLines(t, calls)[len(got):], []string{
		"api ado -s 127.0.0.1:10085 *.json",
		"api rmrules -s 127.0.0.1:10085 egress-lease-abc",
		"api adrules -s 127.0.0.1:10085 -append *.json",
	})
	if matches, _ := filepath.Glob(filepath.Join(dir, "openrung-xray-*.json")); len(matches) != 0 {
		t.Errorf("fragments left behind: %v", matches)
	}

	var outbound struct {
		Outbounds []struct {
			Tag      string `json:"tag"`
			Protocol string `json:"protocol"`
			Settings struct {
				Address string `json:"address"`
				Port    int    `json:"port"`
				User    string `json:"user"`
				Pass    string `json:"pass"`
			} `json:"settings"`
		} `json:"outbounds"`
	}
	var rule struct {
		Routing struct {
			Rules []struct {
				RuleTag     string   `json:"ruleTag"`
				InboundTag  []string `json:"inboundTag"`
				User        []string `json:"user"`
				OutboundTag string   `json:"outboundTag"`
			} `json:"rules"`
		} `json:"routing"`
	}
	frags := readLines(t, fragments)[:2]
	if len(frags) != 2 {
		t.Fatalf("fragments = %q", frags)
	}
	if err := json.Unmarshal([]byte(frags[0]), &outbound); err != nil {
		t.Fatalf("outbound fragment: %v", err)
	}
	if err := json.Unmarshal([]byte(frags[1]), &rule); err != nil {
		t.Fatalf("rule fragment: %v", err)
	}
	o := outbound.Outbounds
	if len(o) != 1 || o[0].Tag != "egress-lease-abc" || o[0].Protocol != "socks" || o[0].Settings.Address != "127.0.0.1" || o[0].Settings.Port != 41000 || o[0].Settings.User != "lease-abc" || o[0].Settings.Pass != "s3cret" {
		t.Errorf("outbound = %+v", o)
	}
	r := rule.Routing.Rules
	if len(r) != 1 || r[0].RuleTag != "egress-lease-abc" || r[0].OutboundTag != "egress-lease-abc" || len(r[0].User) != 1 || r[0].User[0] != "lease-abc" || len(r[0].InboundTag) != 1 || r[0].InboundTag[0] != XrayInboundTag {
		t.Errorf("rule = %+v", r)
	}
}
