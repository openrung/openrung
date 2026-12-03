// SPDX-License-Identifier: GPL-3.0-or-later

package relayruntime

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

	relay := startE2ERelay(t, xrayPath, false, shared)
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

	// Removing the lease's egress leaves it on the default outbound.
	if err := relay.api.RemoveClientEgress(ctx, lease.Email); err != nil {
		t.Fatalf("RemoveClientEgress: %v", err)
	}
	if _, ok := holdThrough(t, proxy, echo); !ok {
		t.Fatal("lease connection failed after its egress was removed")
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

	relay := startE2ERelay(t, xrayPath, true, shared)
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

	relay := startE2ERelay(t, xrayPath, false, shared)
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
