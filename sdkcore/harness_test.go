// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/openrung/openrung/connectcore"
)

// The tests run the real proxy on a loopback port and replace both ways out
// of it. The direct path is a dialer that maps a hostname to an in-process
// backend, or refuses. The relay path is a fake engine whose tunnel dials map
// a hostname to another in-process backend. Nothing leaves the process, and
// every backend records what it received, which is how the tests prove that
// nothing was sent twice.

const testWait = 5 * time.Second

var testTiming = timing{
	directDial:     time.Second,
	plainDial:      time.Second,
	firstByte:      150 * time.Millisecond,
	earlyReset:     400 * time.Millisecond,
	relayFirstByte: 300 * time.Millisecond,
	halfClose:      200 * time.Millisecond,
}

var testTunnelTiming = tunnelTiming{
	idleAfter:    time.Hour,
	waitLimit:    2 * time.Second,
	retryAfter:   time.Hour,
	suspectAgain: time.Hour,
}

// backend is a destination as one path reaches it.
type backend struct {
	listener net.Listener
	serve    func(conn net.Conn, received func([]byte))

	mu    sync.Mutex
	conns [][]byte // bytes received, per accepted connection
}

func newBackend(t *testing.T, serve func(conn net.Conn, received func([]byte))) *backend {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &backend{listener: listener, serve: serve}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			b.mu.Lock()
			index := len(b.conns)
			b.conns = append(b.conns, nil)
			b.mu.Unlock()
			go func() {
				defer conn.Close()
				b.serve(conn, func(data []byte) {
					b.mu.Lock()
					b.conns[index] = append(b.conns[index], data...)
					b.mu.Unlock()
				})
			}()
		}
	}()
	return b
}

// received returns what each accepted connection received so far.
func (b *backend) received() [][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([][]byte, len(b.conns))
	for i, data := range b.conns {
		out[i] = append([]byte(nil), data...)
	}
	return out
}

func (b *backend) connections() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.conns)
}

func (b *backend) totalReceived() []byte {
	var all []byte
	for _, data := range b.received() {
		all = append(all, data...)
	}
	return all
}

// readAll records everything a connection sends until it ends.
func readAll(conn net.Conn, received func([]byte)) {
	buffer := make([]byte, 4096)
	for {
		n, err := conn.Read(buffer)
		if n > 0 {
			received(buffer[:n])
		}
		if err != nil {
			return
		}
	}
}

// answering replies with reply to the first bytes it receives, then records
// the rest.
func answering(reply string) func(net.Conn, func([]byte)) {
	return func(conn net.Conn, received func([]byte)) {
		buffer := make([]byte, 4096)
		n, err := conn.Read(buffer)
		if n > 0 {
			received(buffer[:n])
			_, _ = io.WriteString(conn, reply)
		}
		if err == nil {
			readAll(conn, received)
		}
	}
}

// silent records what it receives and never answers.
func silent(conn net.Conn, received func([]byte)) { readAll(conn, received) }

// resetting replies with partial to the first bytes it receives and then
// resets the connection.
func resetting(partial string) func(net.Conn, func([]byte)) {
	return func(conn net.Conn, received func([]byte)) {
		buffer := make([]byte, 4096)
		n, _ := conn.Read(buffer)
		if n > 0 {
			received(buffer[:n])
		}
		if partial != "" {
			_, _ = io.WriteString(conn, partial)
			// Let the bytes reach the proxy before the reset discards them.
			time.Sleep(50 * time.Millisecond)
		}
		_ = conn.(*net.TCPConn).SetLinger(0)
	}
}

// fakeEngine stands in for the connection engine. Its tunnel "reaches" the
// backends in relayed.
type fakeEngine struct {
	sink    connectcore.EventSink
	relayed map[string]*backend

	mu          sync.Mutex
	status      connectcore.Status
	connects    int
	disconnects int
	stops       int
	dialed      []string
	network     []connectcore.NetworkState
	suspicions  int
	// outcome is what a connect attempt ends in.
	outcome connectcore.Status
	// hold, when set, keeps a connect attempt at "connecting" until closed.
	hold chan struct{}
	// entered and gate, when set, announce a ConnectTarget call and keep it
	// from proceeding until gate is closed.
	entered chan struct{}
	gate    chan struct{}
	// connectedAfterStop records a connect that began a session on an engine
	// that had already been stopped.
	connectedAfterStop bool
	// disconnectEntered and disconnectGate do for Disconnect what entered
	// and gate do for ConnectTarget.
	disconnectEntered chan struct{}
	disconnectGate    chan struct{}
}

func (e *fakeEngine) set(status connectcore.Status) {
	e.mu.Lock()
	e.status = status
	e.mu.Unlock()
	e.sink.StateChanged(connectcore.State{Status: status})
}

func (e *fakeEngine) Start() {}

func (e *fakeEngine) Stop() {
	e.mu.Lock()
	e.stops++
	e.mu.Unlock()
	e.set(connectcore.StatusDisconnected)
}

func (e *fakeEngine) ConnectTarget(string, connectcore.RelayTarget) error {
	if e.entered != nil {
		e.entered <- struct{}{}
	}
	if e.gate != nil {
		<-e.gate
	}
	e.mu.Lock()
	e.connects++
	if e.stops > 0 {
		e.connectedAfterStop = true
	}
	outcome, hold := e.outcome, e.hold
	e.mu.Unlock()
	e.set(connectcore.StatusPreparing)
	go func() {
		e.set(connectcore.StatusConnecting)
		if hold != nil {
			<-hold
		}
		e.set(outcome)
	}()
	return nil
}

func (e *fakeEngine) Disconnect() error {
	if e.disconnectEntered != nil {
		e.disconnectEntered <- struct{}{}
	}
	if e.disconnectGate != nil {
		<-e.disconnectGate
	}
	e.mu.Lock()
	e.disconnects++
	e.mu.Unlock()
	e.set(connectcore.StatusDisconnected)
	return nil
}

func (e *fakeEngine) DialTunnel(_ context.Context, _, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	connected := e.status == connectcore.StatusConnected
	if connected {
		e.dialed = append(e.dialed, host)
	}
	target := e.relayed[host]
	e.mu.Unlock()
	if !connected {
		return nil, connectcore.ErrTunnelNotConnected
	}
	if target == nil {
		// Like the real tunnel, a dial succeeds before anything is reached;
		// an unreachable destination is a connection that never answers.
		near, far := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, far) }()
		return near, nil
	}
	return net.Dial("tcp", target.listener.Addr().String())
}

func (e *fakeEngine) UpdateNetworkState(state connectcore.NetworkState) {
	e.mu.Lock()
	e.network = append(e.network, state)
	e.mu.Unlock()
}

func (e *fakeEngine) SuspectTunnel() {
	e.mu.Lock()
	e.suspicions++
	e.mu.Unlock()
}

func (e *fakeEngine) suspected() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.suspicions
}

func (e *fakeEngine) count() (connects, disconnects int, dialed []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.connects, e.disconnects, append([]string(nil), e.dialed...)
}

// harness is one SDK with both ways out replaced.
type harness struct {
	t      *testing.T
	sdk    *SDK
	engine *fakeEngine

	mu          sync.Mutex
	direct      map[string]*backend
	directDials map[string]int
	engines     int
	states      []State
	logged      []string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWith(t, nil)
}

// newHarnessWith lets a test adjust the SDK before the proxy accepts anything.
func newHarnessWith(t *testing.T, adjust func(*SDK)) *harness {
	t.Helper()
	h := &harness{
		t:           t,
		direct:      make(map[string]*backend),
		directDials: make(map[string]int),
		engine:      &fakeEngine{relayed: make(map[string]*backend), outcome: connectcore.StatusConnected},
	}
	sdk, err := newSDK(func(s *SDK) {
		s.proxy.timing = testTiming
		s.tunnelTiming = testTunnelTiming
		s.proxy.dialDirect = h.dialDirect
		s.newEngine = func(_ Config, sink connectcore.EventSink) relayEngine {
			h.mu.Lock()
			h.engines++
			h.mu.Unlock()
			h.engine.sink = sink
			return h.engine
		}
		if adjust != nil {
			adjust(s)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	h.sdk = sdk
	t.Cleanup(func() {
		sdk.Stop()
		sdk.proxy.shutdown()
	})
	return h
}

func (h *harness) dialDirect(_, address string, timeout time.Duration) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.directDials[host]++
	target := h.direct[host]
	h.mu.Unlock()
	if target == nil {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	}
	return net.DialTimeout("tcp", target.listener.Addr().String(), timeout)
}

func (h *harness) directDialCount(host string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.directDials[host]
}

func (h *harness) engineCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.engines
}

func (h *harness) start(mode Mode, hosts ...string) {
	h.t.Helper()
	err := h.sdk.Start(Config{Hosts: hosts, Mode: mode, OnState: func(state State) {
		h.mu.Lock()
		h.states = append(h.states, state)
		h.mu.Unlock()
	}, Log: func(line string) {
		h.mu.Lock()
		h.logged = append(h.logged, line)
		h.mu.Unlock()
	}})
	if err != nil {
		h.t.Fatal(err)
	}
}

// logLines returns how often each line was logged.
func (h *harness) logLines() map[string]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	lines := make(map[string]int)
	for _, line := range h.logged {
		lines[line]++
	}
	return lines
}

func (h *harness) seenStates() []State {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]State(nil), h.states...)
}

// connect opens a connection to host through the proxy with HTTP CONNECT and
// returns it with the proxy's status.
func (h *harness) connect(host string) (net.Conn, int) {
	h.t.Helper()
	endpoint := h.sdk.Proxy()
	return h.connectAs(host, endpoint.Username, endpoint.Password)
}

func (h *harness) connectAs(host, username, password string) (net.Conn, int) {
	h.t.Helper()
	return h.connectTo(host, 443, username, password)
}

// connectPort is connect for a port other than 443.
func (h *harness) connectPort(host string, port int) (net.Conn, int) {
	h.t.Helper()
	endpoint := h.sdk.Proxy()
	return h.connectTo(host, port, endpoint.Username, endpoint.Password)
}

func (h *harness) mustConnectPort(host string, port int) net.Conn {
	h.t.Helper()
	conn, status := h.connectPort(host, port)
	if status != http.StatusOK {
		h.t.Fatalf("CONNECT %s:%d: status %d", host, port, status)
	}
	return conn
}

func (h *harness) connectTo(host string, port int, username, password string) (net.Conn, int) {
	h.t.Helper()
	endpoint := h.sdk.Proxy()
	conn, err := net.Dial("tcp", net.JoinHostPort(endpoint.Host, fmt.Sprint(endpoint.Port)))
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = conn.Close() })
	request := fmt.Sprintf("CONNECT %s:%d HTTP/1.1\r\nHost: %s:%d\r\n", host, port, host, port)
	if username != "" || password != "" {
		token := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
		request += "Proxy-Authorization: Basic " + token + "\r\n"
	}
	if _, err := io.WriteString(conn, request+"\r\n"); err != nil {
		h.t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(testWait))
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		h.t.Fatalf("no answer from the proxy: %v", err)
	}
	_ = conn.SetReadDeadline(time.Time{})
	if reader.Buffered() != 0 {
		h.t.Fatalf("the proxy sent %d bytes behind its answer", reader.Buffered())
	}
	return conn, response.StatusCode
}

// mustConnect is connect for a connection the proxy has to accept.
func (h *harness) mustConnect(host string) net.Conn {
	h.t.Helper()
	conn, status := h.connect(host)
	if status != http.StatusOK {
		h.t.Fatalf("CONNECT %s: status %d", host, status)
	}
	return conn
}

func send(t *testing.T, conn net.Conn, data []byte) {
	t.Helper()
	if _, err := conn.Write(data); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// expect reads exactly want from conn.
func expect(t *testing.T, conn net.Conn, want string) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(testWait))
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read: %v (got %q, want %q)", err, got, want)
	}
	if string(got) != want {
		t.Fatalf("read %q, want %q", got, want)
	}
	_ = conn.SetReadDeadline(time.Time{})
}

// expectFailure waits for conn to end with an error, not an orderly close,
// and returns whatever arrived before it.
func expectFailure(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(testWait))
	data, err := io.ReadAll(conn)
	if err == nil {
		t.Fatalf("the connection ended in an orderly close after %q, want an error", data)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the connection was still open after %s (read %q)", testWait, data)
	}
	return data
}

// eventually polls until check passes.
func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// never checks that a condition stays false for a little while.
func never(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		if check() {
			t.Fatalf("happened, but must not: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func equalBytes(a, b []byte) bool { return bytes.Equal(a, b) }

// shutdown ends a test's proxy, which otherwise binds its port again when
// its listener is closed.
func (p *proxy) shutdown() {
	p.closed.Store(true)
	_ = p.currentListener().Close()
}
