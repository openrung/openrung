// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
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
// the system routes address through now.
func pinToRouteInterface(network, address string, raw syscall.RawConn) error {
	iface, ipv6, err := routeInterface(network, address)
	if err != nil {
		return fmt.Errorf("find the interface that reaches the WSS front: %w", err)
	}
	var bindErr error
	if err := raw.Control(func(fd uintptr) {
		bindErr = bindToInterface(fd, ipv6, iface)
	}); err != nil {
		return err
	}
	if bindErr != nil {
		return fmt.Errorf("bind the WSS front connection to its interface: %w", bindErr)
	}
	return nil
}

// routeInterface returns the interface the system routes address through, and
// whether the address is IPv6. A connected UDP socket makes the system choose
// the route and the source address without sending anything; the interface is
// the one that holds that source address.
func routeInterface(network, address string) (*net.Interface, bool, error) {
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
	source := probe.LocalAddr().(*net.UDPAddr).IP
	_ = probe.Close()

	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, ipv6, err
	}
	for i := range interfaces {
		addrs, err := interfaces[i].Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if prefix, ok := addr.(*net.IPNet); ok && prefix.IP.Equal(source) {
				return &interfaces[i], ipv6, nil
			}
		}
	}
	return nil, ipv6, fmt.Errorf("no interface holds the source address %s", source)
}
