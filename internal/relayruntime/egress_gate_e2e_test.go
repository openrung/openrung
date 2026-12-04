// SPDX-License-Identifier: GPL-3.0-or-later

package relayruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// holdThrough opens a CONNECT tunnel through proxy and checks it echoes. The
// caller keeps the returned connection open to hold the relay's slot.
func holdThrough(t *testing.T, proxy, hostPort string) (net.Conn, bool) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxy, 2*time.Second)
	if err != nil {
		return nil, false
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", hostPort, hostPort); err != nil {
		return conn, false
	}
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return conn, false
		}
		if line == "\r\n" {
			break
		}
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		return conn, false
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(reader, reply); err != nil || string(reply) != "ping" {
		return conn, false
	}
	return conn, true
}

// A lease client's egress goes through the gate and stops at its cap.
func TestClientEgressCapsALeaseOnRealXray(t *testing.T) {
	xrayPath := requireXray(t)
	shared := Credential{ID: "11111111-2222-4333-8444-555555555555", Email: "cred-20260917T140000Z"}
	lease := Credential{ID: "44444444-2222-4333-8444-555555555555", Email: "lease-0123456789abcdef0123456789abcdef"}
	echo, err := listenEchoAt(t, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo: %v", err)
	}

	relay := startE2ERelay(t, xrayPath, false, shared, gatedLeases)
	gate := &EgressGate{Limits: ClientLimits{MaxTCP: 2}, allowGuarded: true}
	if err := gate.Start(context.Background()); err != nil {
		t.Fatalf("start gate: %v", err)
	}
	defer gate.Close()
	ctx := context.Background()
	if err := relay.api.AddClientEgress(ctx, lease.Email, gate.Endpoint()); err != nil {
		t.Fatalf("AddClientEgress: %v", err)
	}
	// A retry must not stack a second rule or fail on the existing outbound.
	if err := relay.api.AddClientEgress(ctx, lease.Email, gate.Endpoint()); err != nil {
		t.Fatalf("AddClientEgress retry: %v", err)
	}
	if err := relay.api.AddUser(ctx, lease); err != nil {
		t.Fatalf("install lease: %v", err)
	}

	proxy := startE2EClient(t, xrayPath, relay, lease.ID)
	for i := range 2 {
		if _, ok := holdThrough(t, proxy, echo); !ok {
			t.Fatalf("lease connection %d under the cap failed", i+1)
		}
	}
	if !waitForRoute(relay, echo, ClientEgressTag(lease.Email), 2) {
		t.Fatalf("lease traffic did not route through the gate:\n%s", relay.log.String())
	}
	if _, ok := holdThrough(t, proxy, echo); ok {
		t.Fatal("a third lease connection passed a cap of two")
	}

	// The shared credential leaves directly, uncounted.
	sharedProxy := startE2EClient(t, xrayPath, relay, shared.ID)
	for i := range 3 {
		if _, ok := holdThrough(t, sharedProxy, echo); !ok {
			t.Fatalf("shared-credential connection %d failed:\n%s", i+1, relay.log.String())
		}
	}
	if !waitForRoute(relay, echo, xrayDirectOutboundTag, 3) {
		t.Fatalf("shared-credential traffic did not leave directly:\n%s", relay.log.String())
	}

	// A lease without its egress reaches nothing: it does not fall back to
	// the direct outbound.
	if err := relay.api.RemoveClientEgress(ctx, lease.Email); err != nil {
		t.Fatalf("RemoveClientEgress: %v", err)
	}
	if _, ok := holdThrough(t, proxy, echo); ok {
		t.Fatal("a lease connected after its egress was removed")
	}
}

// The per-client rule is appended after the egress guard, and the gate guards
// what it resolves itself, so a lease client still cannot reach the relay
// host's loopback or management API.
func TestClientEgressKeepsTheGuardOnRealXray(t *testing.T) {
	xrayPath := requireXray(t)
	victim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "victim") }))
	defer victim.Close()
	shared := Credential{ID: "11111111-2222-4333-8444-555555555555", Email: "cred-20260917T140000Z"}
	lease := Credential{ID: "44444444-2222-4333-8444-555555555555", Email: "lease-0123456789abcdef0123456789abcdef"}

	relay := startE2ERelay(t, xrayPath, true, shared, gatedLeases)
	gate := &EgressGate{Limits: ClientLimits{MaxTCP: 8}}
	if err := gate.Start(context.Background()); err != nil {
		t.Fatalf("start gate: %v", err)
	}
	defer gate.Close()
	ctx := context.Background()
	if err := relay.api.AddClientEgress(ctx, lease.Email, gate.Endpoint()); err != nil {
		t.Fatalf("AddClientEgress: %v", err)
	}
	if err := relay.api.AddUser(ctx, lease); err != nil {
		t.Fatalf("install lease: %v", err)
	}
	proxy := startE2EClient(t, xrayPath, relay, lease.ID)
	if body, err := fetchThrough(proxy, victim.URL); err == nil {
		t.Fatalf("lease client reached the relay's loopback: %q", body)
	}
	if grpcReachableThrough(proxy, relay.api.Addr) {
		t.Fatal("lease client reached the management API")
	}
	port := relay.api.Addr[strings.LastIndex(relay.api.Addr, ":")+1:]
	if grpcReachableThrough(proxy, net.JoinHostPort("localhost", port)) {
		t.Fatal("lease client reached the management API by name")
	}
}

// A lease client's new destinations draw on its bucket through real xray:
// past the burst a new destination is refused while one already in use
// still connects.
func TestClientEgressBudgetsNewDestinationsOnRealXray(t *testing.T) {
	xrayPath := requireXray(t)
	shared := Credential{ID: "11111111-2222-4333-8444-555555555555", Email: "cred-20260917T140000Z"}
	lease := Credential{ID: "44444444-2222-4333-8444-555555555555", Email: "lease-0123456789abcdef0123456789abcdef"}
	var echoes [3]string
	for i := range echoes {
		echo, err := listenEchoAt(t, "127.0.0.1:0")
		if err != nil {
			t.Fatalf("echo: %v", err)
		}
		echoes[i] = echo
	}

	relay := startE2ERelay(t, xrayPath, false, shared, gatedLeases)
	// The rate is as low as it goes, so no token returns during the test.
	gate := &EgressGate{Limits: ClientLimits{NewDestRate: 1, NewDestBurst: 2}, allowGuarded: true, now: func() time.Time { return time.Unix(1_700_000_000, 0) }}
	if err := gate.Start(context.Background()); err != nil {
		t.Fatalf("start gate: %v", err)
	}
	defer gate.Close()
	ctx := context.Background()
	if err := relay.api.AddClientEgress(ctx, lease.Email, gate.Endpoint()); err != nil {
		t.Fatalf("AddClientEgress: %v", err)
	}
	if err := relay.api.AddUser(ctx, lease); err != nil {
		t.Fatalf("install lease: %v", err)
	}

	proxy := startE2EClient(t, xrayPath, relay, lease.ID)
	for i, echo := range echoes[:2] {
		if _, ok := holdThrough(t, proxy, echo); !ok {
			t.Fatalf("new destination %d within the burst failed", i+1)
		}
	}
	if _, ok := holdThrough(t, proxy, echoes[2]); ok {
		t.Fatal("a third new destination passed a bucket of two")
	}
	if _, ok := holdThrough(t, proxy, echoes[0]); !ok {
		t.Fatal("a destination already in use was refused")
	}

	// The shared credential is not gated.
	sharedProxy := startE2EClient(t, xrayPath, relay, shared.ID)
	if _, ok := holdThrough(t, sharedProxy, echoes[2]); !ok {
		t.Fatal("the shared credential's connection failed")
	}
}

// startE2EMuxUDPClient runs a client xray that carries UDP to each of dests
// over one multiplexed connection to the relay, and returns the local UDP
// address that forwards to each.
func startE2EMuxUDPClient(t *testing.T, xrayPath string, relay *e2eRelay, clientID string, dests ...netip.AddrPort) []*net.UDPAddr {
	t.Helper()
	var inbounds []any
	var locals []*net.UDPAddr
	for i, dest := range dests {
		probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatalf("reserve udp port: %v", err)
		}
		local := probe.LocalAddr().(*net.UDPAddr)
		probe.Close()
		locals = append(locals, local)
		inbounds = append(inbounds, map[string]any{
			"tag": fmt.Sprint("udp-in-", i), "listen": "127.0.0.1", "port": local.Port, "protocol": "dokodemo-door",
			"settings": map[string]any{"address": dest.Addr().String(), "port": dest.Port(), "network": "udp"},
		})
	}
	config, err := json.Marshal(map[string]any{
		"log":      map[string]any{"loglevel": "warning"},
		"inbounds": inbounds,
		"outbounds": []any{map[string]any{
			"protocol": "vless",
			"settings": map[string]any{"vnext": []any{map[string]any{
				"address": relay.dialHost, "port": relay.listenPort,
				"users": []any{map[string]any{"id": clientID, "encryption": "none", "flow": "xtls-rprx-vision"}},
			}}},
			"streamSettings": map[string]any{
				"network": "tcp", "security": "reality",
				"realitySettings": map[string]any{
					"serverName": "www.cloudflare.com", "fingerprint": "chrome",
					"publicKey": relay.publicKey, "shortId": "0123456789abcdef",
				},
			},
			"mux": map[string]any{"enabled": true, "concurrency": -1, "xudpConcurrency": 16, "xudpProxyUDP443": "allow"},
		}},
	})
	if err != nil {
		t.Fatalf("marshal client config: %v", err)
	}
	configPath := filepath.Join(t.TempDir(), "client.json")
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		t.Fatalf("write client config: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := NewXrayCommand(ctx, xrayPath, "run", "-config", configPath)
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start client xray: %v", err)
	}
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })
	return locals
}

// udpEchoes reports whether a datagram sent to addr comes back, trying for
// up to wait.
func udpEchoes(t *testing.T, addr *net.UDPAddr, payload string, wait time.Duration) bool {
	t.Helper()
	conn, err := net.DialUDP("udp4", nil, addr)
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	defer conn.Close()
	buf := make([]byte, 2048)
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); {
		if _, err := conn.Write([]byte(payload)); err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if n, err := conn.Read(buf); err == nil && string(buf[:n]) == payload {
			return true
		}
	}
	return false
}

// Removing a lease does not close the connections it already holds, and a
// multiplexed one can open new streams. Those must not leave ungated.
func TestClientEgressFailsClosedAfterLeaseRemovalOnRealXray(t *testing.T) {
	xrayPath := requireXray(t)
	shared := Credential{ID: "11111111-2222-4333-8444-555555555555", Email: "cred-20260917T140000Z"}
	lease := Credential{ID: "44444444-2222-4333-8444-555555555555", Email: "lease-0123456789abcdef0123456789abcdef"}
	a, b, c := startUDPEcho(t), startUDPEcho(t), startUDPEcho(t)

	relay := startE2ERelay(t, xrayPath, false, shared, gatedLeases)
	gate := &EgressGate{Limits: ClientLimits{NewDestRate: 1, NewDestBurst: 1}, allowGuarded: true, now: func() time.Time { return time.Unix(1_700_000_000, 0) }}
	if err := gate.Start(context.Background()); err != nil {
		t.Fatalf("start gate: %v", err)
	}
	defer gate.Close()
	ctx := context.Background()
	if err := relay.api.AddClientEgress(ctx, lease.Email, gate.Endpoint()); err != nil {
		t.Fatalf("AddClientEgress: %v", err)
	}
	if err := relay.api.AddUser(ctx, lease); err != nil {
		t.Fatalf("install lease: %v", err)
	}

	locals := startE2EMuxUDPClient(t, xrayPath, relay, lease.ID, a, b, c)
	if !udpEchoes(t, locals[0], "first", 10*time.Second) {
		t.Fatalf("lease UDP within its budget failed:\n%s", relay.log.String())
	}
	if udpEchoes(t, locals[1], "second", 2*time.Second) {
		t.Fatal("a second new destination passed a bucket of one")
	}

	if err := relay.api.RemoveUser(ctx, lease.Email); err != nil {
		t.Fatalf("remove lease: %v", err)
	}
	if err := relay.api.RemoveClientEgress(ctx, lease.Email); err != nil {
		t.Fatalf("RemoveClientEgress: %v", err)
	}
	if udpEchoes(t, locals[2], "after removal", 3*time.Second) {
		t.Fatalf("a removed lease's open connection reached a new destination:\n%s", relay.log.String())
	}
}
