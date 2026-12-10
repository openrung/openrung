// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"net"
	"strings"
	"testing"
	"time"
)

// The replay rules, checked by counting what each fake backend received. In
// every case the declared host api.example is reachable two ways: "direct"
// is the backend the device's own network reaches, "relayed" the one the
// tunnel reaches. A case passes only if no byte the application sent arrived
// at a backend more than once across both.

const (
	declaredHost = "api.example"
	serverHello  = "server-hello"
)

// replayHarness declares api.example, with the direct path behaving as
// given and the relayed path answering.
func replayHarness(t *testing.T, direct func(*testing.T) *backend) (h *harness, directSide, relaySide *backend) {
	t.Helper()
	h = newHarness(t)
	relaySide = newBackend(t, answering(serverHello))
	h.engine.relayed[declaredHost] = relaySide
	if direct != nil {
		directSide = direct(t)
		h.direct[declaredHost] = directSide
	}
	h.start(ModeAuto, declaredHost)
	return h, directSide, relaySide
}

func silentBackend(t *testing.T) *backend { return newBackend(t, silent) }

// assertNextConnectionIsRelayed opens another connection to the declared
// host and checks that it goes through the relay without touching the direct
// path again.
func assertNextConnectionIsRelayed(t *testing.T, h *harness, relaySide *backend) {
	t.Helper()
	directDials := h.directDialCount(declaredHost)
	relayConns := relaySide.connections()
	conn := h.mustConnect(declaredHost)
	send(t, conn, []byte("second"))
	expect(t, conn, serverHello)
	if got := h.directDialCount(declaredHost); got != directDials {
		t.Fatalf("the next connection dialed the direct path again (%d dials, was %d)", got, directDials)
	}
	if got := relaySide.connections(); got != relayConns+1 {
		t.Fatalf("the relayed backend saw %d connections, want %d", got, relayConns+1)
	}
}

// A lone ClientHello is the one thing that is sent again: the application
// sees a single connection that was slow to answer.
func TestLoneClientHelloIsReplayedThroughTheRelay(t *testing.T) {
	h, directSide, relaySide := replayHarness(t, silentBackend)
	hello := testClientHello()

	conn := h.mustConnect(declaredHost)
	send(t, conn, hello)
	expect(t, conn, serverHello)

	if got := directSide.totalReceived(); !equalBytes(got, hello) {
		t.Fatalf("the direct backend received %d bytes, want the ClientHello once (%d)", len(got), len(hello))
	}
	if got := relaySide.totalReceived(); !equalBytes(got, hello) {
		t.Fatalf("the relayed backend received %d bytes, want the ClientHello once (%d)", len(got), len(hello))
	}
	// The same connection keeps working through the relay.
	send(t, conn, []byte("finished"))
	eventually(t, "the rest of the handshake reaches the relayed backend", func() bool {
		return equalBytes(relaySide.totalReceived(), append(append([]byte(nil), hello...), "finished"...))
	})
	if got := directSide.totalReceived(); !equalBytes(got, hello) {
		t.Fatalf("the direct backend received more after the switch: %d bytes", len(got))
	}
	assertNextConnectionIsRelayed(t, h, relaySide)
}

// A real crypto/tls ClientHello takes the same path as the crafted one.
func TestRealClientHelloIsReplayed(t *testing.T) {
	h, directSide, relaySide := replayHarness(t, silentBackend)
	hello := realClientHello(t)

	conn := h.mustConnect(declaredHost)
	send(t, conn, hello)
	expect(t, conn, serverHello)
	if !equalBytes(directSide.totalReceived(), hello) || !equalBytes(relaySide.totalReceived(), hello) {
		t.Fatal("each backend must have received the ClientHello exactly once")
	}
}

// Everything that is not a lone ClientHello fails the connection instead.
// The direct backend holds exactly what was sent, once, and the relayed one
// nothing; only the next connection uses the relay.
func TestOnlyALoneClientHelloIsEverReplayed(t *testing.T) {
	hello := testClientHello()
	cases := []struct {
		name string
		// sent is written by the application, one write per element.
		sent [][]byte
		// reachesDirect is what the direct backend may have received. It
		// differs from sent only where the proxy holds bytes back.
		reachesDirect []byte
	}{
		{
			name:          "plain HTTP request",
			sent:          [][]byte{[]byte("POST /orders HTTP/1.1\r\nHost: api.example\r\nContent-Length: 2\r\n\r\nok")},
			reachesDirect: []byte("POST /orders HTTP/1.1\r\nHost: api.example\r\nContent-Length: 2\r\n\r\nok"),
		},
		{
			name:          "ClientHello with early data",
			sent:          [][]byte{helloRecord(helloBody(true, extServerName, extEarlyData, extVersions))},
			reachesDirect: helloRecord(helloBody(true, extServerName, extEarlyData, extVersions)),
		},
		{
			// The bytes behind the ClientHello never leave the proxy.
			name:          "ClientHello followed by more bytes in the same write",
			sent:          [][]byte{append(append([]byte(nil), hello...), "application data"...)},
			reachesDirect: hello,
		},
		{
			name:          "ClientHello followed by more bytes in a later write",
			sent:          [][]byte{hello, []byte("application data")},
			reachesDirect: hello,
		},
		{
			name:          "truncated ClientHello",
			sent:          [][]byte{hello[:len(hello)-7]},
			reachesDirect: hello[:len(hello)-7],
		},
		{
			name:          "malformed ClientHello",
			sent:          [][]byte{helloRecord(helloBody(true, extServerName, extServerName))},
			reachesDirect: helloRecord(helloBody(true, extServerName, extServerName)),
		},
		{
			name:          "first packet that is not TLS",
			sent:          [][]byte{{0x00, 0x01, 0x02, 0x03, 0xff}},
			reachesDirect: []byte{0x00, 0x01, 0x02, 0x03, 0xff},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, directSide, relaySide := replayHarness(t, silentBackend)
			conn := h.mustConnect(declaredHost)
			for i, chunk := range tc.sent {
				send(t, conn, chunk)
				if i < len(tc.sent)-1 {
					// Let the first write be read by itself.
					eventually(t, "the first write reaches the direct backend", func() bool {
						return len(directSide.totalReceived()) > 0
					})
				}
			}
			if got := expectFailure(t, conn); len(got) != 0 {
				t.Fatalf("the application received %q before the error", got)
			}
			if got := directSide.totalReceived(); !equalBytes(got, tc.reachesDirect) {
				t.Fatalf("the direct backend received %q, want %q", got, tc.reachesDirect)
			}
			if got := directSide.connections(); got != 1 {
				t.Fatalf("the direct backend saw %d connections, want 1", got)
			}
			if got := relaySide.totalReceived(); len(got) != 0 {
				t.Fatalf("the relayed backend received %q: application bytes were sent twice", got)
			}
			assertNextConnectionIsRelayed(t, h, relaySide)
			if got := directSide.totalReceived(); !equalBytes(got, tc.reachesDirect) {
				t.Fatalf("the direct backend received more afterwards: %q", got)
			}
		})
	}
}

// Once any byte from the destination has reached the application, it is
// inside a handshake that no other connection can continue. A reset there
// is an error for this connection, and the relay is for the next one.
func TestPartialHandshakeThenResetIsNotReplayed(t *testing.T) {
	h, directSide, relaySide := replayHarness(t, func(t *testing.T) *backend {
		return newBackend(t, resetting("partial-server-hel"))
	})
	hello := testClientHello()

	conn := h.mustConnect(declaredHost)
	send(t, conn, hello)
	expect(t, conn, "partial-server-hel")
	if got := expectFailure(t, conn); len(got) != 0 {
		t.Fatalf("the application received %q after the partial handshake", got)
	}
	if got := directSide.totalReceived(); !equalBytes(got, hello) {
		t.Fatalf("the direct backend received %d bytes, want the ClientHello once", len(got))
	}
	if got := relaySide.totalReceived(); len(got) != 0 {
		t.Fatalf("the relayed backend received %d bytes: the ClientHello was replayed", len(got))
	}
	assertNextConnectionIsRelayed(t, h, relaySide)
}

// A reset before the destination sent anything, after a lone ClientHello, is
// the replayable case arriving as a reset instead of as silence.
func TestResetAfterLoneClientHelloIsReplayed(t *testing.T) {
	h, directSide, relaySide := replayHarness(t, func(t *testing.T) *backend {
		return newBackend(t, resetting(""))
	})
	hello := testClientHello()

	conn := h.mustConnect(declaredHost)
	send(t, conn, hello)
	expect(t, conn, serverHello)
	if !equalBytes(directSide.totalReceived(), hello) || !equalBytes(relaySide.totalReceived(), hello) {
		t.Fatal("each backend must have received the ClientHello exactly once")
	}
}

// The direct connection never opened: nothing was sent, so the connection
// simply goes through the relay.
func TestRefusedDirectDialContinuesThroughTheRelay(t *testing.T) {
	h, _, relaySide := replayHarness(t, nil)
	hello := testClientHello()

	conn := h.mustConnect(declaredHost)
	send(t, conn, hello)
	expect(t, conn, serverHello)
	if got := relaySide.totalReceived(); !equalBytes(got, hello) {
		t.Fatalf("the relayed backend received %d bytes, want the ClientHello once", len(got))
	}
	if got := h.directDialCount(declaredHost); got != 1 {
		t.Fatalf("%d direct dials, want 1", got)
	}
	assertNextConnectionIsRelayed(t, h, relaySide)
}

// The direct connection opened and was closed before the application sent
// anything: still nothing sent, so the connection moves to the relay and the
// application's first bytes go there only.
func TestDirectPathClosedBeforeAnythingWasSentContinuesThroughTheRelay(t *testing.T) {
	h, directSide, relaySide := replayHarness(t, func(t *testing.T) *backend {
		return newBackend(t, func(conn net.Conn, _ func([]byte)) {
			_ = conn.(*net.TCPConn).SetLinger(0)
		})
	})
	conn := h.mustConnect(declaredHost)
	eventually(t, "the relay to be dialed for the connection", func() bool {
		_, _, dialed := h.engine.count()
		return len(dialed) == 1
	})
	request := []byte("GET / HTTP/1.1\r\nHost: api.example\r\n\r\n")
	send(t, conn, request)
	expect(t, conn, serverHello)
	if got := directSide.totalReceived(); len(got) != 0 {
		t.Fatalf("the direct backend received %q", got)
	}
	if got := relaySide.totalReceived(); !equalBytes(got, request) {
		t.Fatalf("the relayed backend received %q, want the request once", got)
	}
}

// A direct path that answers is left alone: nothing is relayed, and what the
// proxy held back behind the ClientHello follows once the answer arrived.
func TestAnsweringDirectPathStaysDirect(t *testing.T) {
	h, directSide, relaySide := replayHarness(t, func(t *testing.T) *backend {
		return newBackend(t, answering(serverHello))
	})
	hello := testClientHello()

	conn := h.mustConnect(declaredHost)
	send(t, conn, append(append([]byte(nil), hello...), "extra"...))
	expect(t, conn, serverHello)
	eventually(t, "the held bytes to follow the answer", func() bool {
		return equalBytes(directSide.totalReceived(), append(append([]byte(nil), hello...), "extra"...))
	})
	send(t, conn, []byte("more"))
	eventually(t, "later bytes to reach the direct backend", func() bool {
		return equalBytes(directSide.totalReceived(), append(append([]byte(nil), hello...), "extramore"...))
	})
	if connects, _, _ := h.engine.count(); connects != 0 || relaySide.connections() != 0 {
		t.Fatal("a working direct path must not involve the relay")
	}
	if got := h.sdk.State(); got != StateDirect {
		t.Fatalf("state %q, want direct", got)
	}
}

// A reset late in a direct connection is ordinary: it ends the connection
// and says nothing about the host.
func TestLateResetDoesNotMarkTheHost(t *testing.T) {
	release := make(chan struct{})
	h, _, relaySide := replayHarness(t, func(t *testing.T) *backend {
		return newBackend(t, func(conn net.Conn, received func([]byte)) {
			buffer := make([]byte, 4096)
			if n, _ := conn.Read(buffer); n > 0 {
				received(buffer[:n])
				_, _ = conn.Write([]byte(serverHello))
			}
			<-release
			_ = conn.(*net.TCPConn).SetLinger(0)
		})
	})
	conn := h.mustConnect(declaredHost)
	send(t, conn, testClientHello())
	expect(t, conn, serverHello)
	time.Sleep(testTiming.earlyReset + 100*time.Millisecond)
	close(release)
	expectFailure(t, conn)

	if connects, _, _ := h.engine.count(); connects != 0 || relaySide.connections() != 0 {
		t.Fatal("a late reset must not involve the relay")
	}
	h.mustConnect(declaredHost)
	if got := h.directDialCount(declaredHost); got != 2 {
		t.Fatalf("%d direct dials, want 2: the host was marked after a late reset", got)
	}
}

// An application that gives up on its own connection says nothing about the
// path. What the destination does in answer to that (close in turn, or the
// proxy tearing the connection down) must not mark the host.
func TestApplicationGivingUpDoesNotMarkTheHost(t *testing.T) {
	t.Run("half-close before the destination answered", func(t *testing.T) {
		// This backend closes as soon as the client has finished sending.
		h, directSide, relaySide := replayHarness(t, silentBackend)
		conn := h.mustConnect(declaredHost)
		send(t, conn, testClientHello())
		eventually(t, "the ClientHello to reach the direct backend", func() bool {
			return len(directSide.totalReceived()) > 0
		})
		if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		// The backend's close arrives well before the first-byte deadline.
		_ = conn.SetReadDeadline(time.Now().Add(testTiming.firstByte / 2))
		_, _ = conn.Read(make([]byte, 1))
		h.mustNotBeBlocked()
		if connects, _, _ := h.engine.count(); connects != 0 || relaySide.connections() != 0 {
			t.Fatal("the relay was involved")
		}
	})

	t.Run("abort after the destination answered", func(t *testing.T) {
		h, _, relaySide := replayHarness(t, func(t *testing.T) *backend {
			return newBackend(t, answering(serverHello))
		})
		conn := h.mustConnect(declaredHost)
		send(t, conn, testClientHello())
		expect(t, conn, serverHello)
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
		never(t, "the host being marked", func() bool {
			connects, _, _ := h.engine.count()
			return connects != 0
		})
		h.mustNotBeBlocked()
		if relaySide.connections() != 0 {
			t.Fatal("the relay was involved")
		}
	})
}

// A path that stays silent is still recorded when the application gives up
// before the proxy's own deadline does: its timeout being the shorter one
// must not hide the failure.
func TestSilentPathIsRecordedEvenIfTheApplicationGivesUpFirst(t *testing.T) {
	// This backend keeps the connection open and silent whatever the client
	// does.
	hold := make(chan struct{})
	defer close(hold)
	h, directSide, relaySide := replayHarness(t, func(t *testing.T) *backend {
		return newBackend(t, func(conn net.Conn, received func([]byte)) {
			go readAll(conn, received)
			<-hold
		})
	})
	hello := testClientHello()
	conn := h.mustConnect(declaredHost)
	send(t, conn, hello)
	eventually(t, "the ClientHello to reach the direct backend", func() bool {
		return equalBytes(directSide.totalReceived(), hello)
	})
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	expectFailure(t, conn)
	if got := relaySide.totalReceived(); len(got) != 0 {
		t.Fatalf("the relayed backend received %d bytes for a connection the application had given up", len(got))
	}
	assertNextConnectionIsRelayed(t, h, relaySide)
}

// A destination may answer before it has read everything the application is
// sending: an early error to a large upload, for one. The answer has to
// reach the application even while the upload is backed up behind it.
func TestEarlyAnswerIsDeliveredWhileAnUploadIsBackedUp(t *testing.T) {
	hold := make(chan struct{})
	defer close(hold)
	h := newHarnessWith(t, func(s *SDK) { s.proxy.timing.firstByte = testWait })
	h.direct[declaredHost] = newBackend(t, func(conn net.Conn, received func([]byte)) {
		buffer := make([]byte, 16)
		n, _ := conn.Read(buffer)
		received(buffer[:n])
		// Read nothing more, so the upload backs up, then answer.
		time.Sleep(300 * time.Millisecond)
		_, _ = conn.Write([]byte("early-answer"))
		<-hold
	})
	h.start(ModeAuto, declaredHost)

	conn := h.mustConnect(declaredHost)
	go func() {
		chunk := []byte("PUT /upload HTTP/1.1\r\n" + strings.Repeat("x", 1<<20))
		for {
			if _, err := conn.Write(chunk); err != nil {
				return
			}
		}
	}()
	expect(t, conn, "early-answer")
}

// A connection opened on one network says nothing about the next. When it
// fails after the network changed, the host is not recorded again and the
// connection is not moved to a relay.
func TestFailureOfAConnectionFromThePreviousNetworkIsIgnored(t *testing.T) {
	h, directSide, relaySide := replayHarness(t, silentBackend)
	h.sdk.UpdateNetworkState(NetworkState{Up: true, Fingerprint: "wifi"})

	conn := h.mustConnect(declaredHost)
	hello := testClientHello()
	send(t, conn, hello)
	eventually(t, "the ClientHello to reach the direct backend", func() bool {
		return equalBytes(directSide.totalReceived(), hello)
	})
	// The network changes before the first-byte deadline of that connection.
	h.sdk.UpdateNetworkState(NetworkState{Up: true, Fingerprint: "cellular"})

	expectFailure(t, conn)
	h.mustNotBeBlocked()
	if connects, _, _ := h.engine.count(); connects != 0 || relaySide.connections() != 0 {
		t.Fatal("a failure from the previous network involved the relay")
	}
}

// The log says which way each relayed connection went, so a host application
// can see the SDK working, and never where a connection was going.
func TestRelayedConnectionsAreLoggedWithoutTheirDestination(t *testing.T) {
	h, _, relaySide := replayHarness(t, silentBackend)
	h.direct[undeclaredHost] = newBackend(t, answering("direct"))

	other := h.mustConnect(undeclaredHost)
	send(t, other, []byte("hello"))
	expect(t, other, "direct")
	if lines := h.logLines(); lines[noteRelayed]+lines[noteMoved] != 0 {
		t.Fatalf("a direct connection was logged as relayed: %v", lines)
	}

	conn := h.mustConnect(declaredHost)
	send(t, conn, testClientHello())
	expect(t, conn, serverHello)
	if lines := h.logLines(); lines[noteMoved] != 1 || lines[noteRelayed] != 0 {
		t.Fatalf("after one connection moved to the relay: %v", lines)
	}

	assertNextConnectionIsRelayed(t, h, relaySide)
	lines := h.logLines()
	if lines[noteMoved] != 1 || lines[noteRelayed] != 1 {
		t.Fatalf("after one more connection opened through the relay: %v", lines)
	}
	for line := range lines {
		if strings.Contains(line, declaredHost) || strings.Contains(line, undeclaredHost) {
			t.Fatalf("a log line names a destination: %q", line)
		}
	}
}
