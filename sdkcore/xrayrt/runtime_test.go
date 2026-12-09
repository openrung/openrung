// SPDX-License-Identifier: MPL-2.0

package xrayrt

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"
	"github.com/openrung/openrung/connectcore"
	"github.com/openrung/openrung/connectcore/clienttelemetry"

	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/common/serial"
	vlessout "github.com/xtls/xray-core/proxy/vless/outbound"
	"github.com/xtls/xray-core/transport/internet/reality"
)

const (
	testCredential = "6f1c0c4e-6a0b-4d5e-9d57-0b6c1f3a2e11"
	testShortID    = "0a1b2c"
)

func testPublicKey() string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
}

func testSpec(host string, port int) connectcore.TunnelSpec {
	return connectcore.TunnelSpec{Relay: brokerapi.RelayDescriptor{
		ID:               "relay_test",
		PublicHost:       host,
		PublicPort:       port,
		Protocol:         brokerapi.ProtocolVLESSRealityVision,
		Flow:             brokerapi.FlowVision,
		ClientID:         testCredential,
		RealityPublicKey: testPublicKey(),
		ShortID:          testShortID,
		ServerName:       "cover.example",
	}}
}

func TestBuildConfigDescribesOneOutboundAndNoInbound(t *testing.T) {
	config, err := buildConfig(testSpec("198.51.100.7", 443))
	if err != nil {
		t.Fatal(err)
	}
	if len(config.Inbound) != 0 {
		t.Fatalf("config has %d inbound handlers, want none", len(config.Inbound))
	}
	if len(config.Outbound) != 1 {
		t.Fatalf("config has %d outbounds, want one", len(config.Outbound))
	}
	proxy, err := config.Outbound[0].ProxySettings.GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	endpoint := proxy.(*vlessout.Config).Vnext
	if got := endpoint.Address.AsAddress().String(); got != "198.51.100.7" || endpoint.Port != 443 {
		t.Fatalf("outbound connects to %s:%d", got, endpoint.Port)
	}
	security := realityOf(t, config.Outbound[0].SenderSettings)
	if security.ServerName != "cover.example" || security.Fingerprint != "chrome" {
		t.Fatalf("REALITY settings: server name %q, fingerprint %q", security.ServerName, security.Fingerprint)
	}
	if want := []byte{0x0a, 0x1b, 0x2c, 0, 0, 0, 0, 0}; !bytes.Equal(security.ShortId, want) {
		t.Fatalf("short ID %x, want %x", security.ShortId, want)
	}
	// The client indexes ten values here without a length check.
	if len(security.SpiderY) != 10 {
		t.Fatalf("SpiderY has %d values, want 10", len(security.SpiderY))
	}
}

func TestBuildConfigConnectsToTheBridgeWhenOneIsInUse(t *testing.T) {
	spec := testSpec("198.51.100.7", 443)
	spec.BridgeHost, spec.BridgePort = "127.0.0.1", 39001
	config, err := buildConfig(spec)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := config.Outbound[0].ProxySettings.GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	endpoint := proxy.(*vlessout.Config).Vnext
	if got := endpoint.Address.AsAddress().String(); got != "127.0.0.1" || endpoint.Port != 39001 {
		t.Fatalf("outbound connects to %s:%d, want the bridge", got, endpoint.Port)
	}
	// Only the address changes: the REALITY parameters are still the relay's.
	if got := realityOf(t, config.Outbound[0].SenderSettings).ServerName; got != "cover.example" {
		t.Fatalf("server name %q", got)
	}
}

func realityOf(t *testing.T, sender *serial.TypedMessage) *reality.Config {
	t.Helper()
	instance, err := sender.GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	stream := instance.(*proxyman.SenderConfig).StreamSettings
	if stream.ProtocolName != "tcp" || len(stream.SecuritySettings) != 1 {
		t.Fatalf("stream settings: protocol %q, %d security settings", stream.ProtocolName, len(stream.SecuritySettings))
	}
	security, err := stream.SecuritySettings[0].GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	return security.(*reality.Config)
}

func TestBuildConfigRefusesWhatItCannotRunWithoutQuotingSecrets(t *testing.T) {
	cases := map[string]func(*connectcore.TunnelSpec){
		"protocol":   func(s *connectcore.TunnelSpec) { s.Relay.Protocol = "other" },
		"flow":       func(s *connectcore.TunnelSpec) { s.Relay.Flow = "" },
		"address":    func(s *connectcore.TunnelSpec) { s.Relay.PublicHost = "" },
		"port":       func(s *connectcore.TunnelSpec) { s.Relay.PublicPort = 70000 },
		"credential": func(s *connectcore.TunnelSpec) { s.Relay.ClientID = "not-a-uuid-" + testCredential },
		"servername": func(s *connectcore.TunnelSpec) { s.Relay.ServerName = "" },
		"key":        func(s *connectcore.TunnelSpec) { s.Relay.RealityPublicKey = testPublicKey() + "AA" },
		"shortid":    func(s *connectcore.TunnelSpec) { s.Relay.ShortID = "zz" },
		"longid":     func(s *connectcore.TunnelSpec) { s.Relay.ShortID = "00112233445566778899" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			spec := testSpec("198.51.100.7", 443)
			mutate(&spec)
			_, err := buildConfig(spec)
			if err == nil {
				t.Fatal("accepted")
			}
			for _, secret := range []string{testCredential, testPublicKey()} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error quotes a secret: %v", err)
				}
			}
		})
	}
}

func TestRunRefusesASingBoxConfig(t *testing.T) {
	if _, err := New().Run(context.Background(), []byte(`{}`)); err == nil {
		t.Fatal("Run accepted a sing-box config")
	}
}

func TestRunSpecHonoursACancelledLaunch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New().RunSpec(ctx, testSpec("127.0.0.1", 9)); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSpec = %v, want context.Canceled", err)
	}
}

// closedLoopbackPort returns a loopback port nothing listens on.
func closedLoopbackPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func startRun(t *testing.T, spec connectcore.TunnelSpec) connectcore.TunnelRun {
	t.Helper()
	started, err := New().RunSpec(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = started.Stop(0) })
	return started
}

// A dial returns before the relay is contacted, so an unreachable relay shows
// up on the connection's first read, with an error the shared classifier
// understands.
func TestUnreachableRelaySurfacesAsAClassifiedReadError(t *testing.T) {
	started := startRun(t, testSpec("127.0.0.1", closedLoopbackPort(t)))
	dialer := started.(connectcore.TunnelDialer)

	conn, err := dialer.DialContext(context.Background(), "tcp", "destination.example:443")
	if err != nil {
		t.Fatalf("dial failed before the relay was contacted: %v", err)
	}
	defer conn.Close()

	readErr := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		readErr <- err
	}()
	select {
	case err := <-readErr:
		if got := clienttelemetry.ClassifyError(err); got != "connection_refused" {
			t.Fatalf("read error %q classifies as %q, want connection_refused", err, got)
		}
		detail := clienttelemetry.ErrorDetail(err)
		if strings.Contains(detail, "destination.example") {
			t.Fatalf("telemetry detail names the destination: %q", detail)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the read never failed")
	}
}

func TestStopEndsTheRunItsConnectionsAndItsDialer(t *testing.T) {
	// A listener that accepts and then says nothing keeps the outbound's
	// handshake, and with it the connection, open until Stop.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var held sync.WaitGroup
	go func() {
		for {
			accepted, err := listener.Accept()
			if err != nil {
				return
			}
			held.Add(1)
			go func() {
				defer held.Done()
				_, _ = accepted.Read(make([]byte, 4096))
				buffer := make([]byte, 1)
				for {
					if _, err := accepted.Read(buffer); err != nil {
						_ = accepted.Close()
						return
					}
				}
			}()
		}
	}()

	started := startRun(t, testSpec("127.0.0.1", listener.Addr().(*net.TCPAddr).Port))
	dialer := started.(connectcore.TunnelDialer)
	conn, err := dialer.DialContext(context.Background(), "tcp", "destination.example:443")
	if err != nil {
		t.Fatal(err)
	}
	readErr := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		readErr <- err
	}()

	select {
	case <-started.Done():
		t.Fatal("the run reported an exit before Stop")
	case err := <-readErr:
		t.Fatalf("the connection ended before Stop: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	if err := started.Stop(0); err != nil {
		t.Fatal(err)
	}
	select {
	case report, ok := <-started.Done():
		if !ok || report != nil {
			t.Fatalf("Done delivered (%v, %v), want one nil report", report, ok)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Done delivered nothing after Stop")
	}
	if _, ok := <-started.Done(); ok {
		t.Fatal("Done was not closed after its report")
	}
	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("a read on a stopped run's connection succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop left a handed-out connection open")
	}
	if _, err := dialer.DialContext(context.Background(), "tcp", "destination.example:443"); !errors.Is(err, ErrRunStopped) {
		t.Fatalf("dial after Stop = %v, want ErrRunStopped", err)
	}
	if err := started.Stop(0); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

func TestDialContextRefusesWhatTheTunnelCannotCarry(t *testing.T) {
	started := startRun(t, testSpec("127.0.0.1", closedLoopbackPort(t)))
	dialer := started.(connectcore.TunnelDialer)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := dialer.DialContext(cancelled, "tcp", "destination.example:443"); !errors.Is(err, context.Canceled) {
		t.Fatalf("dial with a done context = %v", err)
	}
	for _, target := range []struct{ network, address string }{
		{"udp", "destination.example:443"},
		{"tcp", "destination.example"},
		{"tcp", ":443"},
		{"tcp", "destination.example:0"},
		{"tcp", "destination.example:https"},
	} {
		if conn, err := dialer.DialContext(context.Background(), target.network, target.address); err == nil {
			_ = conn.Close()
			t.Errorf("dial %s %q was accepted", target.network, target.address)
		}
	}
}

// Xray's default handler prints every line, destinations included, to
// standard output. This package's handler must be the one in force once an
// instance has started, and it discards unless a debug sink is set.
func TestCoreLogGoesOnlyToTheDebugSink(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	SetDebugLog(func(line string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
	})
	defer SetDebugLog(nil)

	started := startRun(t, testSpec("127.0.0.1", closedLoopbackPort(t)))
	conn, err := started.(connectcore.TunnelDialer).DialContext(context.Background(), "tcp", "destination.example:443")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Read(make([]byte, 1))
	_ = conn.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(lines) == 0 {
		t.Fatal("the debug sink received nothing: another log handler is installed")
	}
}
