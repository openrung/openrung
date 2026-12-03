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
	if _, err := conn.Write(appendSocksAddr([]byte{socksVersion, cmd, 0}, dest)); err != nil {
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
	if got := (ClientLimits{MaxTCP: 128, MaxUDPFlows: 64}).String(); got != "128 TCP connections, 64 UDP flows" {
		t.Errorf("String() = %q", got)
	}
	if got := (ClientLimits{MaxTCP: 5}).String(); got != "5 TCP connections, off UDP flows" {
		t.Errorf("String() = %q", got)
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

// A client may talk to MaxUDPFlows destinations at once; a new one waits for
// an existing flow to go idle.
func TestEgressGateCapsUDPFlowsPerClient(t *testing.T) {
	var mu sync.Mutex
	clock := time.Unix(1_700_000_000, 0)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	advance := func(d time.Duration) {
		mu.Lock()
		clock = clock.Add(d)
		mu.Unlock()
	}
	gate, logs := startTestGate(t, ClientLimits{MaxUDPFlows: 2}, now)
	a, b, c := startUDPEcho(t), startUDPEcho(t), startUDPEcho(t)

	assoc := openAssociation(t, gate, "lease-a")
	if !assoc.roundTrip(t, a, "a") || !assoc.roundTrip(t, b, "b") {
		t.Fatal("flows under the cap did not pass")
	}
	if assoc.roundTrip(t, c, "c") {
		t.Fatal("a third flow passed a cap of two")
	}
	if !assoc.roundTrip(t, a, "a again") {
		t.Fatal("an existing flow was refused at the cap")
	}

	// Another client's flows are its own.
	other := openAssociation(t, gate, "lease-b")
	if !other.roundTrip(t, c, "c") {
		t.Fatal("another client's flow was refused")
	}

	advance(UDPFlowIdle)
	if !assoc.roundTrip(t, c, "c later") {
		t.Fatal("idle flows did not free the cap")
	}
	if !strings.Contains(logs.all(), "client lease-a reached its limit of 2 UDP flows") {
		t.Fatalf("refusal not logged: %q", logs.all())
	}
}

// Datagrams from a destination the association never sent to are dropped.
func TestEgressGateDropsUnsolicitedUDP(t *testing.T) {
	gate, _ := startTestGate(t, ClientLimits{MaxUDPFlows: 4}, nil)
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
echo ok
`, calls, fragments, fragments)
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
	want := []string{
		"api ado -s 127.0.0.1:10085 *.json",
		"api rmrules -s 127.0.0.1:10085 egress-lease-abc",
		"api adrules -s 127.0.0.1:10085 -append *.json",
		"api rmrules -s 127.0.0.1:10085 egress-lease-abc",
		"api rmo -s 127.0.0.1:10085 egress-lease-abc",
	}
	if len(got) != len(want) {
		t.Fatalf("calls = %q, want %q", got, want)
	}
	for i := range want {
		prefix, isFragment := strings.CutSuffix(want[i], "*.json")
		if isFragment && (!strings.HasPrefix(got[i], prefix) || !strings.HasSuffix(got[i], ".json")) || !isFragment && got[i] != want[i] {
			t.Errorf("call %d = %q, want %q", i, got[i], want[i])
		}
	}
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
	frags := readLines(t, fragments)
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
