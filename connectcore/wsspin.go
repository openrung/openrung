// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"

	"github.com/openrung/openrung/wsscore"
)

// The WSS bridge in a desktop TUN.
//
// A relay's WSS front is dialled from this process. The ladder tears every
// earlier candidate down before it tries the next, so the CDN connection is
// made while no TUN is up, over the physical network. sing-box brings the TUN
// up afterwards, and its routes would then send that open connection into the
// tunnel it carries. Mobile hosts keep the socket out with a protector
// (VpnService.protect); the desktop TUN has none, so the socket is bound,
// before it connects, to the interface that reaches the CDN address at that
// moment. Later route changes do not move a bound socket. This is how sing-box
// keeps its own connections out of its TUN (auto_detect_interface).
//
// The address is not excluded from the TUN routes instead: a CDN address
// serves many other sites, and their traffic would leave the tunnel with it.

// pinToRouteInterface is a dial control: it binds the socket to the interface
// the system routes address through now. Finding no route is the dial's own
// failure and is classified like one. Anything that stops the binding after
// that is a refusal of this system, not of the front, and is reported as
// wsscore.ErrSocketProtectionFailed (see attemptCandidate).
func pinToRouteInterface(network, address string, raw syscall.RawConn) error {
	source, ipv6, err := routeSource(network, address)
	if err != nil {
		return fmt.Errorf("find the route to the WSS front: %w", err)
	}
	iface, err := interfaceHolding(source)
	if err == nil {
		var bindErr error
		if err = raw.Control(func(fd uintptr) {
			bindErr = bindToInterface(fd, ipv6, iface)
		}); err == nil {
			err = bindErr
		}
	}
	if err != nil {
		return fmt.Errorf("%w: bind the WSS front connection to its interface: %w", wsscore.ErrSocketProtectionFailed, err)
	}
	return nil
}

// routeSource returns the source address the system picks for address, and
// whether the address is IPv6. A connected UDP socket makes the system choose
// the route and the source address without sending anything.
func routeSource(network, address string) (net.IP, bool, error) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, false, err
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return nil, false, fmt.Errorf("%q is not an IP address", host)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return nil, false, err
	}
	ipv6 := strings.HasSuffix(network, "6") || ip.To4() == nil
	udpNetwork := "udp4"
	if ipv6 {
		udpNetwork = "udp6"
	}
	probe, err := net.DialUDP(udpNetwork, nil, &net.UDPAddr{IP: ip, Port: port})
	if err != nil {
		return nil, ipv6, err
	}
	defer probe.Close()
	return probe.LocalAddr().(*net.UDPAddr).IP, ipv6, nil
}

// interfaceHolding returns the interface that holds the address.
func interfaceHolding(source net.IP) (*net.Interface, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for i := range interfaces {
		addrs, err := interfaces[i].Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if prefix, ok := addr.(*net.IPNet); ok && prefix.IP.Equal(source) {
				return &interfaces[i], nil
			}
		}
	}
	return nil, fmt.Errorf("no interface holds the source address %s", source)
}
