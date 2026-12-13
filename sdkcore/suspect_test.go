// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"net"
	"testing"
	"time"

	"github.com/openrung/openrung/connectcore"
)

// These tests cover what the proxy tells the engine about the relay path. A
// connection through the relay that fails before a byte comes back is
// evidence that the relay has stopped answering; enough of it, with nothing
// answered in between, is reported once so the engine checks the relay now.

const (
	hostOne   = "one.example"
	hostTwo   = "two.example"
	hostThree = "three.example"
)

// closing ends the connection in an orderly way after the first bytes it
// receives, without answering.
func closing(conn net.Conn, received func([]byte)) {
	buffer := make([]byte, 4096)
	if n, _ := conn.Read(buffer); n > 0 {
		received(buffer[:n])
	}
}

// relayedHarness is a harness in ModeAlways with the relay connected, where
// each host given is reached through the relay as serve says.
func relayedHarness(t *testing.T, adjust func(*SDK), serve map[string]func(net.Conn, func([]byte))) *harness {
	t.Helper()
	h := newHarnessWith(t, adjust)
	hosts := make([]string, 0, len(serve))
	for host, how := range serve {
		h.engine.relayed[host] = newBackend(t, how)
		hosts = append(hosts, host)
	}
	h.start(ModeAlways, hosts...)
	eventually(t, "the relay connection", func() bool { return h.sdk.State() == StateRelayed })
	return h
}

// failThroughRelay opens a connection to host, sends on it and waits for the
// proxy to fail it.
func (h *harness) failThroughRelay(host string) {
	h.t.Helper()
	conn := h.mustConnect(host)
	send(h.t, conn, []byte("hello"))
	expectFailure(h.t, conn)
}

func (h *harness) wantSuspicions(want int) {
	h.t.Helper()
	eventually(h.t, "the relay path to be reported", func() bool { return h.engine.suspected() >= want })
	never(h.t, "another report of the relay path", func() bool { return h.engine.suspected() > want })
}

// Connections to two destinations fail through the relay before either
// answers: the engine is told, once, however many more fail after that.
func TestRelayFailuresAcrossDestinationsAreReported(t *testing.T) {
	h := relayedHarness(t, nil, map[string]func(net.Conn, func([]byte)){
		hostOne: resetting(""),
		hostTwo: resetting(""),
	})

	h.failThroughRelay(hostOne)
	h.wantSuspicions(0)
	h.failThroughRelay(hostTwo)
	h.wantSuspicions(1)

	for range 4 {
		h.failThroughRelay(hostOne)
		h.failThroughRelay(hostTwo)
	}
	h.wantSuspicions(1)
}

// One destination that fails may be the destination's own trouble, so it
// takes more of those before the relay is reported.
func TestOneFailingDestinationTakesMoreToReport(t *testing.T) {
	h := relayedHarness(t, nil, map[string]func(net.Conn, func([]byte)){
		hostOne: resetting(""),
	})

	for range suspectOneDestination - 1 {
		h.failThroughRelay(hostOne)
	}
	h.wantSuspicions(0)
	h.failThroughRelay(hostOne)
	h.wantSuspicions(1)
}

// A relay that accepts a connection and never sends anything back is the same
// evidence, once the wait for the first byte runs out.
func TestSilentRelayPathIsReported(t *testing.T) {
	h := relayedHarness(t, nil, map[string]func(net.Conn, func([]byte)){
		hostOne: silent,
		hostTwo: silent,
	})

	h.failThroughRelay(hostOne)
	h.wantSuspicions(0)
	h.failThroughRelay(hostTwo)
	h.wantSuspicions(1)
}

// A byte back through the relay proves the relay path, whatever failed before
// it: the count starts again.
func TestAnAnswerThroughTheRelayClearsItsFailures(t *testing.T) {
	h := relayedHarness(t, nil, map[string]func(net.Conn, func([]byte)){
		hostOne:   resetting(""),
		hostTwo:   answering("relayed"),
		hostThree: resetting(""),
	})

	h.failThroughRelay(hostOne)
	conn := h.mustConnect(hostTwo)
	send(t, conn, []byte("hello"))
	expect(t, conn, "relayed")
	h.failThroughRelay(hostThree)
	h.wantSuspicions(0)

	h.failThroughRelay(hostOne)
	h.wantSuspicions(1)
}

// Only the relay path failing counts. A connection the application gives up
// on says nothing about the relay, and neither does a destination that ends
// the connection in an orderly way without answering.
func TestOtherEndingsAreNotRelayFailures(t *testing.T) {
	h := relayedHarness(t, nil, map[string]func(net.Conn, func([]byte)){
		hostOne:   silent,
		hostTwo:   silent,
		hostThree: closing,
	})

	for _, host := range []string{hostOne, hostTwo, hostOne, hostTwo} {
		conn := h.mustConnect(host)
		send(t, conn, []byte("hello"))
		eventually(t, "the bytes to reach the relay", func() bool {
			return len(h.engine.relayed[host].totalReceived()) > 0
		})
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
	}
	for range suspectOneDestination + 1 {
		conn := h.mustConnect(hostThree)
		send(t, conn, []byte("hello"))
		_ = conn.SetReadDeadline(time.Now().Add(testWait))
		if n, err := conn.Read(make([]byte, 1)); n != 0 || err == nil {
			t.Fatalf("read %d bytes, error %v; want the connection to end with nothing", n, err)
		}
	}
	// Long enough for a first-byte wait to have run out, had one been left.
	time.Sleep(2 * testTiming.relayFirstByte)
	h.wantSuspicions(0)
}

// A relay that keeps failing is reported again, but only after a while: a
// burst of failing connections is one report.
func TestRelayFailuresAreReportedAgainOnlyAfterAWhile(t *testing.T) {
	const again = 400 * time.Millisecond
	h := relayedHarness(t, func(s *SDK) { s.tunnelTiming.suspectAgain = again }, map[string]func(net.Conn, func([]byte)){
		hostOne: resetting(""),
		hostTwo: resetting(""),
	})

	h.failThroughRelay(hostOne)
	h.failThroughRelay(hostTwo)
	reported := time.Now()
	h.wantSuspicions(1)
	h.failThroughRelay(hostOne)
	h.failThroughRelay(hostTwo)
	if time.Since(reported) < again/2 {
		h.wantSuspicions(1)
	}

	time.Sleep(time.Until(reported.Add(again)))
	h.failThroughRelay(hostOne)
	h.wantSuspicions(2)
}

// What failed through one relay says nothing about the next. A connection
// handed out before the engine changed relays is not counted when it fails
// afterwards, and neither are the failures counted before the change.
func TestAChangeOfRelayForgetsRelayFailures(t *testing.T) {
	h := relayedHarness(t, nil, map[string]func(net.Conn, func([]byte)){
		hostOne:   silent,
		hostTwo:   silent,
		hostThree: resetting(""),
	})

	h.failThroughRelay(hostThree)
	// Handed out by the relay that is about to go; they fail after it has.
	early := []net.Conn{h.mustConnect(hostOne), h.mustConnect(hostTwo)}

	h.engine.set(connectcore.StatusConnecting)
	h.engine.set(connectcore.StatusConnected)
	eventually(t, "the relay connection", func() bool { return h.sdk.State() == StateRelayed })

	for _, conn := range early {
		send(t, conn, []byte("hello"))
		expectFailure(t, conn)
	}
	h.wantSuspicions(0)

	// The new relay is judged on its own connections.
	h.failThroughRelay(hostThree)
	h.wantSuspicions(0)
	h.failThroughRelay(hostOne)
	h.wantSuspicions(1)
}

// A change of network is a new start as well: the connections that failed
// were on the network that is gone, and so are the ones that were opened on
// it and fail afterwards.
func TestANetworkChangeForgetsRelayFailures(t *testing.T) {
	h := relayedHarness(t, nil, map[string]func(net.Conn, func([]byte)){
		hostOne:   silent,
		hostTwo:   silent,
		hostThree: resetting(""),
	})
	h.sdk.UpdateNetworkState(NetworkState{Up: true, Fingerprint: "wifi"})

	h.failThroughRelay(hostThree)
	// Opened on the network that is about to go; they fail on the next.
	early := []net.Conn{h.mustConnect(hostOne), h.mustConnect(hostTwo)}

	h.sdk.UpdateNetworkState(NetworkState{Up: true, Fingerprint: "cellular"})

	for _, conn := range early {
		send(t, conn, []byte("hello"))
		expectFailure(t, conn)
	}
	h.wantSuspicions(0)

	// The relay is judged on the connections of the new network.
	h.failThroughRelay(hostThree)
	h.wantSuspicions(0)
	h.failThroughRelay(hostOne)
	h.wantSuspicions(1)
}
