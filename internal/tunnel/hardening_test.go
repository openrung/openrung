package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"openrung/internal/connlimit"
	"openrung/internal/relay"
)

func TestMaxConcurrentConns(t *testing.T) {
	cases := []struct {
		maxSessions int
		want        int
	}{
		{1, perTunnelConnFloor},   // 256 < floor → floor
		{4, 4 * connsPerSession},  // within range
		{1000, perTunnelConnCeil}, // far above ceil → ceil
	}
	for _, c := range cases {
		tn := &tunnel{registerReq: relay.RegisterRequest{MaxSessions: c.maxSessions}}
		if got := tn.maxConcurrentConns(); got != c.want {
			t.Errorf("maxConcurrentConns(MaxSessions=%d) = %d, want %d", c.maxSessions, got, c.want)
		}
	}
}

// TestHubReapsSilentClientConnection is the regression test for the unbounded
// client-connection DoS: a connection that opens the public port and never sends
// the handshake must be reaped, not held forever pinning a goroutine + stream.
func TestHubReapsSilentClientConnection(t *testing.T) {
	orig := clientHandshakeTimeout
	clientHandshakeTimeout = 200 * time.Millisecond
	defer func() { clientHandshakeTimeout = orig }()

	echoHost, echoPort := startEchoServer(t)
	registrar := &fakeRegistrar{relayID: "relay_reap"}
	_, controlAddr, _ := startTestHub(t, registrar, "secret")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ackCh := make(chan HelloAckFrame, 1)
	client := &Client{
		HubAddr: controlAddr,
		Hello: HelloFrame{
			Token: "secret", RealityPublicKey: "pk", ShortID: "sid", ServerName: "www.example.com",
			ClientID: "cid", Flow: relay.FlowVision, ExitMode: relay.ExitModeDirect,
			MaxSessions: 4, MaxMbps: 10, RelayVersion: "test",
		},
		TargetHost:   echoHost,
		TargetPort:   echoPort,
		ReconnectMin: 10 * time.Millisecond,
		Logger:       discardLogger(),
		OnRegistered: func(a HelloAckFrame) {
			select {
			case ackCh <- a:
			default:
			}
		},
	}
	go func() { _ = client.Run(ctx) }()

	var ack HelloAckFrame
	select {
	case ack = <-ackCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tunnel")
	}

	// Open the public port and stay silent. The hub must close us after the
	// handshake window; a clean EOF (not our own read-deadline firing)
	// distinguishes "hub reaped us" from "reaping is broken".
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(ack.PublicPort)), time.Second)
	if err != nil {
		t.Fatalf("dial public port: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	start := time.Now()
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF from hub reaping the silent connection, got %v after %s", err, time.Since(start))
	}

	// A connection that DOES send the handshake is still spliced and echoes fine
	// even with the short handshake window.
	if err := dialEchoThroughTunnel(ack.PublicPort); err != nil {
		t.Fatalf("active connection should still echo: %v", err)
	}
}

// A client at its cap is refused further connections through the tunnel while
// its open ones keep working, and a closed connection frees its slot.
func TestHubCapsConnectionsPerClient(t *testing.T) {
	echoHost, echoPort := startEchoServer(t)
	controlLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("control listen: %v", err)
	}
	port := freePort(t)
	alloc, err := NewPortAllocator(port, port)
	if err != nil {
		t.Fatalf("allocator: %v", err)
	}
	hub := &Hub{
		ControlListener:   controlLn,
		PublicHost:        "127.0.0.1",
		PublicBindHost:    "127.0.0.1",
		Allocator:         alloc,
		Registrar:         &fakeRegistrar{relayID: "relay_cap"},
		HeartbeatInterval: time.Second,
		HandshakeTimeout:  2 * time.Second,
		MaxConnsPerClient: 2,
		countLocalClients: true,
		Logger:            discardLogger(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = hub.Serve(ctx) }()

	ackCh := make(chan HelloAckFrame, 1)
	client := &Client{
		HubAddr: controlLn.Addr().String(),
		Hello: HelloFrame{
			RealityPublicKey: "pk", ShortID: "sid", ServerName: "www.example.com",
			ClientID: "cid", Flow: relay.FlowVision, ExitMode: relay.ExitModeDirect,
			MaxSessions: 4, MaxMbps: 10, RelayVersion: "test",
		},
		TargetHost:   echoHost,
		TargetPort:   echoPort,
		ReconnectMin: 10 * time.Millisecond,
		Logger:       discardLogger(),
		OnRegistered: func(a HelloAckFrame) {
			select {
			case ackCh <- a:
			default:
			}
		},
	}
	go func() { _ = client.Run(ctx) }()

	var ack HelloAckFrame
	select {
	case ack = <-ackCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tunnel")
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(ack.PublicPort))
	echo := func(conn net.Conn) error {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Write([]byte("ping")); err != nil {
			return err
		}
		_, err := io.ReadFull(conn, make([]byte, 4))
		return err
	}
	open := func() net.Conn {
		t.Helper()
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial public port: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}

	first, second := open(), open()
	for i, conn := range []net.Conn{first, second} {
		if err := echo(conn); err != nil {
			t.Fatalf("connection %d under the cap failed: %v", i+1, err)
		}
	}
	if err := echo(open()); err == nil {
		t.Fatal("third connection was served over a cap of 2")
	}
	if err := echo(first); err != nil {
		t.Fatalf("held connection broke after a refusal: %v", err)
	}

	_ = second.Close()
	if !eventually(3*time.Second, func() bool { return echo(open()) == nil }) {
		t.Fatal("slot was not freed after a connection closed")
	}
}

func TestHubClientLimiterDefaults(t *testing.T) {
	for _, c := range []struct{ configured, want int }{
		{0, connlimit.DefaultMaxPerClient},
		{7, 7},
		{-1, -1}, // disabled
	} {
		if got := (&Hub{MaxConnsPerClient: c.configured}).clientLimiter().Max; got != c.want {
			t.Errorf("MaxConnsPerClient=%d: limiter max = %d, want %d", c.configured, got, c.want)
		}
	}
}
