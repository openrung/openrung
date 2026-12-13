// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"encoding/binary"
	"net"

	"golang.org/x/sys/windows"
)

const wssPinSupported = true

// Winsock option numbers (ws2ipdef.h). IP_UNICAST_IF takes the interface
// index in network byte order; IPV6_UNICAST_IF takes it in host order.
const (
	ipUnicastIF   = 31
	ipv6UnicastIF = 31
)

func bindToInterface(fd uintptr, ipv6 bool, iface *net.Interface) error {
	handle := windows.Handle(fd)
	if ipv6 {
		return windows.SetsockoptInt(handle, windows.IPPROTO_IPV6, ipv6UnicastIF, iface.Index)
	}
	var index [4]byte
	binary.BigEndian.PutUint32(index[:], uint32(iface.Index))
	return windows.SetsockoptInt(handle, windows.IPPROTO_IP, ipUnicastIF, int(binary.NativeEndian.Uint32(index[:])))
}
