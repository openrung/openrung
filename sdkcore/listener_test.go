// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// takenListener stands in for a listening socket the system has taken from
// the process. The real socket is closed underneath it, so the port refuses
// connections, while the proxy still holds this value and accepts on it.
type takenListener struct {
	net.Listener
	// accept is what an Accept on the dead socket does. A nil accept waits
	// until the proxy closes the listener, like a socket that reports
	// nothing.
	accept func() (net.Conn, error)

	once   sync.Once
	closed chan struct{}
	// accepts counts the calls to Accept: one for each time the proxy
	// comes back to the dead socket.
	accepts atomic.Int64
}

func (l *takenListener) Accept() (net.Conn, error) {
	l.accepts.Add(1)
	if l.accept != nil {
		select {
		case <-l.closed:
			return nil, net.ErrClosed
		default:
			return l.accept()
		}
	}
	<-l.closed
	return nil, net.ErrClosed
}

func (l *takenListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// take replaces the proxy's listener with one the system has taken away.
// It must run before the proxy serves.
func take(t *testing.T, p *proxy, accept func() (net.Conn, error)) *takenListener {
	t.Helper()
	taken := &takenListener{Listener: p.listener, accept: accept, closed: make(chan struct{})}
	if err := p.listener.Close(); err != nil {
		t.Fatal(err)
	}
	p.listener = taken
	return taken
}

func acceptError(errno syscall.Errno) error {
	return &net.OpError{Op: "accept", Net: "tcp4", Err: os.NewSyscallError("accept", errno)}
}

// carriesAConnection checks that the proxy on its original port carries a
// connection to a backend.
func carriesAConnection(t *testing.T, h *harness, port int) {
	t.Helper()
	if got := h.sdk.Proxy().Port; got != port {
		t.Fatalf("the proxy's port changed from %d to %d", port, got)
	}
	conn, status := h.connect(undeclaredHost)
	if status != http.StatusOK {
		t.Fatalf("status %d through the proxy", status)
	}
	send(t, conn, []byte("hello"))
	expect(t, conn, "ok")
}

// A socket that stops listening without failing an accept leaves the accept
// loop waiting for ever. The proxy notices that its port refuses connections
// and binds it again.
func TestProxyBindsItsPortAgainWhenTheSocketSilentlyStopsListening(t *testing.T) {
	var taken *takenListener
	h := newHarnessWith(t, func(s *SDK) {
		s.proxy.checkInterval = 10 * time.Millisecond
		taken = take(t, s.proxy, nil)
	})
	h.direct[undeclaredHost] = newBackend(t, answering("ok"))
	port := h.sdk.Proxy().Port

	eventually(t, "the proxy binds its port again", func() bool {
		return h.sdk.proxy.currentListener() != net.Listener(taken)
	})
	carriesAConnection(t, h, port)
}

// A socket on which accepting fails for good is replaced by the accept loop
// itself, without waiting for the check.
func TestProxyBindsItsPortAgainWhenAcceptingFailsForGood(t *testing.T) {
	var taken *takenListener
	h := newHarnessWith(t, func(s *SDK) {
		s.proxy.checkInterval = time.Hour
		taken = take(t, s.proxy, func() (net.Conn, error) { return nil, acceptError(syscall.EBADF) })
	})
	h.direct[undeclaredHost] = newBackend(t, answering("ok"))
	port := h.sdk.Proxy().Port

	eventually(t, "the proxy binds its port again", func() bool {
		return h.sdk.proxy.currentListener() != net.Listener(taken)
	})
	carriesAConnection(t, h, port)
}

// A shortage fails an accept and passes, and so does an error that belongs
// to one incoming connection; the socket is as good as before, so the proxy
// keeps it.
func TestProxyKeepsItsSocketThroughAPassingError(t *testing.T) {
	for name, errno := range map[string]syscall.Errno{
		"no descriptors":         syscall.EMFILE,
		"a reset connection":     syscall.ECONNRESET,
		"a protocol error":       syscall.EPROTO,
		"an unreachable network": syscall.ENETUNREACH,
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			failures := 0
			h := newHarnessWith(t, func(s *SDK) {
				s.proxy.checkInterval = 10 * time.Millisecond
				s.proxy.listener = &shortListener{Listener: s.proxy.listener, errno: errno, fail: func() bool {
					mu.Lock()
					defer mu.Unlock()
					failures++
					return failures <= 3
				}}
			})
			h.direct[undeclaredHost] = newBackend(t, answering("ok"))
			held := h.sdk.proxy.currentListener()

			carriesAConnection(t, h, h.sdk.Proxy().Port)
			mu.Lock()
			seen := failures
			mu.Unlock()
			if seen <= 3 {
				t.Fatalf("the error was not met: %d accepts", seen)
			}
			if h.sdk.proxy.currentListener() != held {
				t.Error("the proxy replaced a socket that was still listening")
			}
		})
	}
}

// shortListener fails accepts with errno while fail says so.
type shortListener struct {
	net.Listener
	errno syscall.Errno
	fail  func() bool
}

func (l *shortListener) Accept() (net.Conn, error) {
	if l.fail() {
		return nil, acceptError(l.errno)
	}
	return l.Listener.Accept()
}

// While something else holds the port the bind fails. The proxy keeps
// trying, less and less often up to the interval of its check, and has its
// port back once it is free.
func TestProxyKeepsTryingWhileItsPortIsHeld(t *testing.T) {
	var taken *takenListener
	var holder net.Listener
	h := newHarnessWith(t, func(s *SDK) {
		// The check finds the port answering (the holder accepts), so it
		// does nothing here; its interval is the slowest the retries get.
		s.proxy.checkInterval = 400 * time.Millisecond
		taken = take(t, s.proxy, func() (net.Conn, error) { return nil, acceptError(syscall.EBADF) })
		var err error
		if holder, err = net.Listen("tcp4", s.proxy.address()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = holder.Close() })
	})
	h.direct[undeclaredHost] = newBackend(t, answering("ok"))
	port := h.sdk.Proxy().Port

	select {
	case <-taken.closed:
	case <-time.After(testWait):
		t.Fatal("the proxy never gave up the dead socket")
	}
	never(t, "the proxy has a listener while its port is held", func() bool {
		return h.sdk.proxy.currentListener() != net.Listener(taken)
	})
	// Pauses of 50, 100, 200, 400, 400... ms: about five tries in the first
	// second and a half, where a constant 50 ms would make thirty.
	before := taken.accepts.Load()
	time.Sleep(1500 * time.Millisecond)
	if tries := taken.accepts.Load() - before; tries < 2 || tries > 10 {
		t.Errorf("%d tries in 1.5 s while the port was held, want a few", tries)
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the proxy binds its port again", func() bool {
		return h.sdk.proxy.currentListener() != net.Listener(taken)
	})
	carriesAConnection(t, h, port)
}
