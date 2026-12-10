// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openrung/openrung/connectcore"
)

const undeclaredHost = "elsewhere.example"

func TestHostPatterns(t *testing.T) {
	set, err := parseHosts([]string{"API.Example.org.", "*.cdn.example.org", "  plain.example  "})
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]bool{
		"api.example.org":         true,
		"API.EXAMPLE.ORG":         true,
		"api.example.org.":        true,
		"plain.example":           true,
		"a.cdn.example.org":       true,
		"a.b.cdn.example.org":     true,
		"cdn.example.org":         false, // the suffix itself is not included
		"xcdn.example.org":        false,
		"example.org":             false,
		"api.example.org.evil.io": false,
		"evil-api.example.org":    false,
		"192.0.2.1":               false,
		"":                        false,
	} {
		if got := set.match(host); got != want {
			t.Errorf("match(%q) = %v, want %v", host, got, want)
		}
	}
	for _, bad := range []string{"", "*", "*.org", "*.*.example.org", "api.*.example.org", "https://api.example.org", "api.example.org:443", "192.0.2.1", "2001:db8::1", "api..example.org", "-api.example.org", "bücher.example"} {
		if _, err := parseHosts([]string{bad}); err == nil {
			t.Errorf("pattern %q was accepted", bad)
		}
	}
}

func TestStartValidatesItsConfiguration(t *testing.T) {
	h := newHarness(t)
	if err := h.sdk.Start(Config{Mode: ModeAuto}); err == nil {
		t.Error("auto mode with no declared host was accepted")
	}
	if err := h.sdk.Start(Config{Mode: "sometimes", Hosts: []string{declaredHost}}); err == nil {
		t.Error("an unknown mode was accepted")
	}
	if err := h.sdk.Start(Config{Hosts: []string{"*.org"}}); err == nil {
		t.Error("a pattern for a whole top-level domain was accepted")
	}
	if got := h.sdk.State(); got != StateIdle {
		t.Errorf("state %q after refused starts, want idle", got)
	}
	if err := h.sdk.Start(Config{Mode: ModeOff}); err != nil {
		t.Errorf("off mode with no declared host: %v", err)
	}
}

// Whoever does not present this process's credentials gets nothing: no
// connection, no dial, no relay.
func TestProxyRequiresItsCredentials(t *testing.T) {
	h := newHarness(t)
	h.direct[undeclaredHost] = newBackend(t, answering("ok"))
	h.direct[declaredHost] = newBackend(t, answering("ok"))
	h.start(ModeAlways, declaredHost)
	endpoint := h.sdk.Proxy()

	for name, credentials := range map[string][2]string{
		"none":           {"", ""},
		"wrong password": {endpoint.Username, "guess"},
		"wrong username": {"guess", endpoint.Password},
		"swapped":        {endpoint.Password, endpoint.Username},
	} {
		for _, host := range []string{undeclaredHost, declaredHost} {
			if _, status := h.connectAs(host, credentials[0], credentials[1]); status != http.StatusProxyAuthRequired {
				t.Errorf("%s credentials, %s: status %d, want 407", name, host, status)
			}
		}
	}
	if h.directDialCount(undeclaredHost) != 0 || h.directDialCount(declaredHost) != 0 {
		t.Error("an unauthenticated request caused a direct dial")
	}
	if _, _, dialed := h.engine.count(); len(dialed) != 0 {
		t.Error("an unauthenticated request caused a relay dial")
	}

	conn, status := h.connect(undeclaredHost)
	if status != http.StatusOK {
		t.Fatalf("with the credentials: status %d", status)
	}
	send(t, conn, []byte("hello"))
	expect(t, conn, "ok")
}

func TestProxyOnlyOpensConnections(t *testing.T) {
	h := newHarness(t)
	endpoint := h.sdk.Proxy()
	conn, err := net.Dial("tcp", net.JoinHostPort(endpoint.Host, itoa(endpoint.Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	request, _ := http.NewRequest(http.MethodGet, "http://elsewhere.example/", nil)
	request.SetBasicAuth(endpoint.Username, endpoint.Password)
	request.Header.Set("Proxy-Authorization", request.Header.Get("Authorization"))
	if err := request.WriteProxy(conn); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(testWait))
	raw, _ := io.ReadAll(conn)
	if !strings.HasPrefix(string(raw), "HTTP/1.1 405 ") {
		t.Fatalf("a GET through the proxy answered %q, want 405", raw)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// socksDial performs a SOCKS5 CONNECT to host:443 by name and returns the
// connection and the reply code. offerPassword false offers only "no
// authentication".
func socksDial(t *testing.T, h *harness, host, username, password string, offerPassword bool) (net.Conn, byte) {
	t.Helper()
	endpoint := h.sdk.Proxy()
	conn, err := net.Dial("tcp", net.JoinHostPort(endpoint.Host, itoa(endpoint.Port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(testWait))
	defer conn.SetDeadline(time.Time{})

	read := func(n int) []byte {
		buffer := make([]byte, n)
		if _, err := io.ReadFull(conn, buffer); err != nil {
			return nil
		}
		return buffer
	}
	if !offerPassword {
		_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
		if answer := read(2); answer == nil || answer[1] != 0xff {
			t.Fatalf("offering no authentication: answer %v, want method 0xff", answer)
		}
		return conn, 0xff
	}
	_, _ = conn.Write([]byte{0x05, 0x02, 0x00, 0x02})
	if answer := read(2); answer == nil || answer[1] != 0x02 {
		t.Fatalf("method selection: %v, want username/password", answer)
	}
	auth := append([]byte{0x01, byte(len(username))}, username...)
	auth = append(append(auth, byte(len(password))), password...)
	_, _ = conn.Write(auth)
	if answer := read(2); answer == nil || answer[1] != 0x00 {
		return conn, 0xfe // authentication refused
	}
	request := append([]byte{0x05, 0x01, 0x00, 0x03, byte(len(host))}, host...)
	request = binary.BigEndian.AppendUint16(request, 443)
	_, _ = conn.Write(request)
	reply := read(10)
	if reply == nil {
		t.Fatal("no SOCKS reply")
	}
	return conn, reply[1]
}

func TestSOCKS5CarriesAndRequiresCredentials(t *testing.T) {
	h := newHarness(t)
	h.direct[undeclaredHost] = newBackend(t, answering("ok"))
	endpoint := h.sdk.Proxy()

	conn, code := socksDial(t, h, undeclaredHost, endpoint.Username, endpoint.Password, true)
	if code != 0x00 {
		t.Fatalf("SOCKS reply %#x, want success", code)
	}
	send(t, conn, []byte("hello"))
	expect(t, conn, "ok")

	if _, code := socksDial(t, h, undeclaredHost, endpoint.Username, "guess", true); code != 0xfe {
		t.Errorf("wrong password: code %#x, want authentication refused", code)
	}
	socksDial(t, h, undeclaredHost, "", "", false)
	if got := h.directDialCount(undeclaredHost); got != 1 {
		t.Errorf("%d direct dials, want only the authenticated one", got)
	}
	if _, code := socksDial(t, h, "refused.example", endpoint.Username, endpoint.Password, true); code != 0x05 {
		t.Errorf("refused destination: code %#x, want connection refused", code)
	}
}

// The declared-host rules are the same whichever protocol the application
// speaks to the proxy.
func TestSOCKS5FollowsTheSamePolicy(t *testing.T) {
	h, directSide, relaySide := replayHarness(t, silentBackend)
	endpoint := h.sdk.Proxy()
	hello := testClientHello()

	conn, code := socksDial(t, h, declaredHost, endpoint.Username, endpoint.Password, true)
	if code != 0x00 {
		t.Fatalf("SOCKS reply %#x", code)
	}
	send(t, conn, hello)
	expect(t, conn, serverHello)
	if !equalBytes(directSide.totalReceived(), hello) || !equalBytes(relaySide.totalReceived(), hello) {
		t.Fatal("each backend must have received the ClientHello exactly once")
	}
}

// The proxy is there before Start, after Stop and while the relay cannot be
// reached, and it carries direct traffic the whole time.
func TestProxyCarriesDirectTrafficWhateverTheSDKState(t *testing.T) {
	h := newHarness(t)
	h.direct[undeclaredHost] = newBackend(t, answering("ok"))
	h.direct[declaredHost] = newBackend(t, answering("ok"))
	h.engine.outcome = connectcore.StatusFailed
	roundTrip := func(when, host string) {
		t.Helper()
		conn, status := h.connect(host)
		if status != http.StatusOK {
			t.Fatalf("%s: CONNECT %s status %d", when, host, status)
		}
		send(t, conn, []byte("hello"))
		expect(t, conn, "ok")
	}

	roundTrip("before Start", undeclaredHost)
	roundTrip("before Start", declaredHost)

	h.start(ModeAlways, declaredHost)
	eventually(t, "the relay connection to fail", func() bool { return h.sdk.State() == StateFailed })
	roundTrip("relay failed", undeclaredHost)
	if _, status := h.connect(declaredHost); status == http.StatusOK {
		t.Fatal("always mode carried a declared host with no relay")
	}
	if got := h.directDialCount(declaredHost); got != 1 {
		t.Fatalf("always mode dialed a declared host direct (%d dials, 1 was before Start)", got)
	}

	h.sdk.Stop()
	if got := h.sdk.State(); got != StateIdle {
		t.Fatalf("state %q after Stop, want idle", got)
	}
	roundTrip("after Stop", undeclaredHost)
	roundTrip("after Stop", declaredHost)
}

// An undeclared host is never relayed: not when its direct path is refused,
// not when it is reported, not in always mode with a relay standing by.
func TestUndeclaredHostsAreNeverRelayed(t *testing.T) {
	for _, mode := range []Mode{ModeAuto, ModeAlways} {
		t.Run(string(mode), func(t *testing.T) {
			h := newHarness(t)
			h.engine.relayed[undeclaredHost] = newBackend(t, answering("relayed"))
			h.engine.relayed[declaredHost] = newBackend(t, answering("relayed"))
			h.start(mode, declaredHost)
			if mode == ModeAlways {
				eventually(t, "the relay connection", func() bool { return h.sdk.State() == StateRelayed })
			}

			for attempt := 0; attempt < 3; attempt++ {
				if _, status := h.connect(undeclaredHost); status != http.StatusBadGateway {
					t.Fatalf("refused undeclared host: status %d, want 502", status)
				}
				h.sdk.ReportFailure(undeclaredHost)
			}
			if got := h.directDialCount(undeclaredHost); got != 3 {
				t.Fatalf("%d direct dials, want 3", got)
			}
			_, _, dialed := h.engine.count()
			for _, host := range dialed {
				if host == undeclaredHost {
					t.Fatal("an undeclared host was dialed through the relay")
				}
			}
			if connects, _, _ := h.engine.count(); mode == ModeAuto && connects != 0 {
				t.Fatalf("an undeclared host started the relay connection (%d connects)", connects)
			}
		})
	}
}

func TestOffModeNeverUsesARelay(t *testing.T) {
	h := newHarness(t)
	h.engine.relayed[declaredHost] = newBackend(t, answering("relayed"))
	h.start(ModeOff, declaredHost)

	if _, status := h.connect(declaredHost); status != http.StatusBadGateway {
		t.Fatalf("refused declared host in off mode: status %d, want 502", status)
	}
	h.sdk.ReportFailure(declaredHost)
	h.sdk.UpdateNetworkState(NetworkState{Up: true, Fingerprint: "a"})
	if _, status := h.connect(declaredHost); status != http.StatusBadGateway {
		t.Fatalf("second attempt: status %d, want 502", status)
	}
	if got := h.engineCount(); got != 0 {
		t.Fatalf("off mode built %d engines", got)
	}
	if got := h.sdk.State(); got != StateDirect {
		t.Fatalf("state %q, want direct", got)
	}
}

func TestAlwaysModeRelaysDeclaredHostsOnly(t *testing.T) {
	h := newHarness(t)
	h.direct[declaredHost] = newBackend(t, answering("direct"))
	h.direct[undeclaredHost] = newBackend(t, answering("direct"))
	h.engine.relayed[declaredHost] = newBackend(t, answering("relayed"))
	h.start(ModeAlways, declaredHost)
	// The engine connects at start, before any connection asks for it.
	eventually(t, "the relay connection", func() bool { return h.sdk.State() == StateRelayed })

	conn := h.mustConnect(declaredHost)
	send(t, conn, []byte("hello"))
	expect(t, conn, "relayed")
	if got := h.directDialCount(declaredHost); got != 0 {
		t.Fatalf("always mode dialed a declared host direct %d times", got)
	}

	other := h.mustConnect(undeclaredHost)
	send(t, other, []byte("hello"))
	expect(t, other, "direct")
	if _, _, dialed := h.engine.count(); len(dialed) != 1 {
		t.Fatalf("relay dials %v, want only the declared host", dialed)
	}
}

// Plain HTTP is something a relay could read and alter, so a connection to
// port 80 always goes direct: in always mode, and in auto mode for a host
// whose direct path is known to have failed. Its failure says nothing about
// the host either, and starts no relay connection.
func TestThePlainHTTPPortIsNeverRelayed(t *testing.T) {
	for _, mode := range []Mode{ModeAuto, ModeAlways} {
		t.Run(string(mode), func(t *testing.T) {
			h := newHarness(t)
			h.direct[declaredHost] = newBackend(t, answering("direct"))
			h.engine.relayed[declaredHost] = newBackend(t, answering("relayed"))
			h.start(mode, declaredHost)
			h.sdk.ReportFailure(declaredHost)
			eventually(t, "the relay connection", func() bool { return h.sdk.State() == StateRelayed })

			conn := h.mustConnectPort(declaredHost, 80)
			send(t, conn, []byte("GET / HTTP/1.1\r\n\r\n"))
			expect(t, conn, "direct")
			if _, _, dialed := h.engine.count(); len(dialed) != 0 {
				t.Fatalf("port 80 was dialed through the relay: %v", dialed)
			}

			// The same host on another port still takes the relay.
			conn = h.mustConnect(declaredHost)
			send(t, conn, []byte("hello"))
			expect(t, conn, "relayed")
			if got := h.directDialCount(declaredHost); got != 1 {
				t.Fatalf("%d direct dials, want only the one to port 80", got)
			}
		})
	}

	t.Run("a refused port 80 marks nothing", func(t *testing.T) {
		h := newHarness(t)
		h.engine.relayed[declaredHost] = newBackend(t, answering("relayed"))
		h.start(ModeAuto, declaredHost)
		for attempt := 0; attempt < 2; attempt++ {
			if _, status := h.connectPort(declaredHost, 80); status != http.StatusBadGateway {
				t.Fatalf("refused port 80: status %d, want 502", status)
			}
		}
		h.mustNotBeBlocked()
		if connects, _, dialed := h.engine.count(); connects != 0 || len(dialed) != 0 {
			t.Fatalf("a refused port 80 reached the relay path (%d connects, dials %v)", connects, dialed)
		}
	})
}

func TestReportedFailureSendsLaterConnectionsThroughTheRelay(t *testing.T) {
	h := newHarness(t)
	h.direct[declaredHost] = newBackend(t, answering("direct"))
	h.engine.relayed[declaredHost] = newBackend(t, answering("relayed"))
	h.start(ModeAuto, declaredHost)

	conn := h.mustConnect(declaredHost)
	send(t, conn, []byte("hello"))
	expect(t, conn, "direct")
	if connects, _, _ := h.engine.count(); connects != 0 {
		t.Fatal("the relay connection was started before any host needed it")
	}

	// TLS is end to end, so only the application can see a wrong
	// certificate. It says so, and nothing is retried for it.
	h.sdk.ReportFailure("API.example.")
	eventually(t, "the relay connection to start on the report", func() bool {
		connects, _, _ := h.engine.count()
		return connects == 1
	})
	conn = h.mustConnect(declaredHost)
	send(t, conn, []byte("hello"))
	expect(t, conn, "relayed")
	if got := h.directDialCount(declaredHost); got != 1 {
		t.Fatalf("%d direct dials, want 1", got)
	}
}

// What one network refuses says nothing about the next: a network change
// clears the memory, and the direct path is tried again.
func TestNetworkChangeClearsTheBlockedHosts(t *testing.T) {
	h := newHarness(t)
	h.engine.relayed[declaredHost] = newBackend(t, answering("relayed"))
	h.start(ModeAuto, declaredHost)
	wifi := NetworkState{Up: true, Fingerprint: "wifi"}
	h.sdk.UpdateNetworkState(wifi) // the baseline

	for attempt := 1; attempt <= 2; attempt++ {
		conn := h.mustConnect(declaredHost)
		send(t, conn, []byte("hello"))
		expect(t, conn, "relayed")
	}
	if got := h.directDialCount(declaredHost); got != 1 {
		t.Fatalf("%d direct dials while blocked, want 1", got)
	}

	// The same observation again is not a change.
	h.sdk.UpdateNetworkState(wifi)
	h.mustConnect(declaredHost)
	if got := h.directDialCount(declaredHost); got != 1 {
		t.Fatalf("a repeated observation cleared the blocked hosts (%d direct dials)", got)
	}

	h.direct[declaredHost] = newBackend(t, answering("direct"))
	h.sdk.UpdateNetworkState(NetworkState{Up: true, Fingerprint: "cellular"})
	conn := h.mustConnect(declaredHost)
	send(t, conn, []byte("hello"))
	expect(t, conn, "direct")
	if got := h.directDialCount(declaredHost); got != 2 {
		t.Fatalf("%d direct dials after the network change, want 2", got)
	}

	h.engine.mu.Lock()
	observations := len(h.engine.network)
	h.engine.mu.Unlock()
	if observations != 3 {
		t.Fatalf("the engine received %d network observations, want all 3", observations)
	}
}

// With no network at all a failed dial says nothing about the host.
func TestFailuresWhileTheNetworkIsDownAreNotRecorded(t *testing.T) {
	h := newHarness(t)
	h.start(ModeAuto, declaredHost)
	h.sdk.UpdateNetworkState(NetworkState{Up: true, Fingerprint: "wifi"})
	h.sdk.UpdateNetworkState(NetworkState{Up: false})

	if _, status := h.connect(declaredHost); status != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", status)
	}
	h.sdk.ReportFailure(declaredHost)
	if connects, _, _ := h.engine.count(); connects != 0 {
		t.Fatal("a failure with the network down started the relay connection")
	}
	h.mustNotBeBlocked()
}

func (h *harness) mustNotBeBlocked() {
	h.t.Helper()
	h.sdk.mu.Lock()
	sess := h.sdk.session
	h.sdk.mu.Unlock()
	if got := sess.route(declaredHost, 443); got != routeDirectFirst {
		h.t.Fatalf("route %d, want direct first", got)
	}
}

// A relay connection that never answers is ended by the proxy's own
// deadline: the tunnel gives no dial error to wait for.
func TestRelayPathHasItsOwnFirstByteDeadline(t *testing.T) {
	h := newHarness(t)
	h.start(ModeAlways, declaredHost) // nothing is reachable through the relay
	eventually(t, "the relay connection", func() bool { return h.sdk.State() == StateRelayed })

	conn := h.mustConnect(declaredHost)
	started := time.Now()
	send(t, conn, testClientHello())
	expectFailure(t, conn)
	if waited := time.Since(started); waited < testTiming.relayFirstByte/2 || waited > 10*testTiming.relayFirstByte {
		t.Fatalf("the connection ended after %s, want about %s", waited, testTiming.relayFirstByte)
	}
}

// The destination of a CONNECT is its request target. A Host header that
// leaves out the port, or names something else, changes nothing.
func TestConnectTargetComesFromTheRequestLine(t *testing.T) {
	h := newHarness(t)
	h.direct[undeclaredHost] = newBackend(t, answering("ok"))
	endpoint := h.sdk.Proxy()
	token := base64.StdEncoding.EncodeToString([]byte(endpoint.Username + ":" + endpoint.Password))

	for _, hostHeader := range []string{"Host: " + undeclaredHost + "\r\n", "Host: other.example:8443\r\n", ""} {
		conn, err := net.Dial("tcp", net.JoinHostPort(endpoint.Host, itoa(endpoint.Port)))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		request := "CONNECT " + undeclaredHost + ":443 HTTP/1.1\r\n" + hostHeader + "Proxy-Authorization: Basic " + token + "\r\n\r\n"
		if _, err := io.WriteString(conn, request); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(testWait))
		response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("with %q: status %d, want 200", hostHeader, response.StatusCode)
		}
	}
	if got := h.directDialCount(undeclaredHost); got != 3 {
		t.Fatalf("%d dials to the request target, want 3", got)
	}
}
