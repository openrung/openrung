// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"errors"
	"net"
	"syscall"
	"testing"

	"github.com/openrung/openrung/wsscore"
)

// The pin finds the interface that routes to the address, binds the socket to
// it before connect, and the connection still works. A loopback listener
// stands in for the CDN edge: its route is the loopback interface.
func TestWSSInterfacePinBindsTheSocketBeforeConnect(t *testing.T) {
	if !wssPinSupported {
		t.Skip("this system cannot pin a socket to its interface")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	source, ipv6, err := routeSource("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatalf("routeSource: %v", err)
	}
	want, err := interfaceHolding(source)
	if err != nil {
		t.Fatalf("interfaceHolding: %v", err)
	}
	if ipv6 || want.Flags&net.FlagLoopback == 0 {
		t.Fatalf("route to %s = %+v (ipv6 %v), want the IPv4 loopback interface", listener.Addr(), want, ipv6)
	}

	var bound int
	var readErr error
	dialer := net.Dialer{Control: func(network, address string, raw syscall.RawConn) error {
		if err := pinToRouteInterface(network, address, raw); err != nil {
			return err
		}
		return raw.Control(func(fd uintptr) { bound, readErr = boundInterfaceIndex(fd, false) })
	}}
	conn, err := dialer.Dial("tcp4", listener.Addr().String())
	if err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Skipf("binding a socket to an interface needs a privilege this test lacks: %v", err)
		}
		t.Fatalf("pinned dial: %v", err)
	}
	_ = conn.Close()
	if readErr != nil {
		t.Fatalf("read the bound interface: %v", readErr)
	}
	if bound != want.Index {
		t.Fatalf("socket bound to interface %d, want %d (%s)", bound, want.Index, want.Name)
	}
}

func TestWSSInterfacePinRefusesAHostName(t *testing.T) {
	if _, _, err := routeSource("tcp", "edge.example:443"); err == nil {
		t.Fatal("routeSource accepted a host name; the dial control only ever sees resolved addresses")
	}
}

// A socket the system refuses to bind is this system's limit, reported as a
// protection refusal so it is never counted against the front. Finding no
// route stays the dial's own failure.
func TestWSSInterfacePinRefusalIsAProtectionFailure(t *testing.T) {
	err := pinToRouteInterface("tcp4", "127.0.0.1:443", invalidRawConn{})
	if !errors.Is(err, wsscore.ErrSocketProtectionFailed) {
		t.Fatalf("a refused binding returned %v, want ErrSocketProtectionFailed", err)
	}
	err = pinToRouteInterface("tcp4", "edge.example:443", invalidRawConn{})
	if err == nil || errors.Is(err, wsscore.ErrSocketProtectionFailed) {
		t.Fatalf("a failed route lookup returned %v, want a dial failure", err)
	}
}

// invalidRawConn hands the control a descriptor no system accepts.
type invalidRawConn struct{}

func (invalidRawConn) Control(fn func(uintptr)) error { fn(^uintptr(0)); return nil }
func (invalidRawConn) Read(func(uintptr) bool) error  { return syscall.EINVAL }
func (invalidRawConn) Write(func(uintptr) bool) error { return syscall.EINVAL }
