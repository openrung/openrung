// SPDX-License-Identifier: MPL-2.0

package main

import (
	"net"
	"strings"

	"github.com/openrung/openrung/sdkcore"
)

// routeProbes are addresses whose route is the machine's default route, one
// per address family. They are documentation addresses (RFC 5737, RFC 3849):
// nothing is ever sent to them.
var routeProbes = []struct{ network, address string }{
	{"udp4", "192.0.2.1:9"},
	{"udp6", "[2001:db8::1]:9"},
}

// observeNetwork is the headless host's stand-in for a platform connectivity
// callback: one observation of the network the machine is on. The network is
// up when there is a default route, and it is identified by the local address
// that route sends from, which changes when the machine moves to another
// network. Connecting a UDP socket asks the kernel for that address and sends
// no packet.
func observeNetwork() sdkcore.NetworkState {
	var sources []string
	for _, probe := range routeProbes {
		conn, err := net.Dial(probe.network, probe.address)
		if err != nil {
			continue
		}
		if local, ok := conn.LocalAddr().(*net.UDPAddr); ok {
			sources = append(sources, local.IP.String())
		}
		_ = conn.Close()
	}
	return sdkcore.NetworkState{Up: len(sources) > 0, Fingerprint: strings.Join(sources, ",")}
}
