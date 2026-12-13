// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"net"

	"golang.org/x/sys/unix"
)

const wssPinSupported = true

func bindToInterface(fd uintptr, ipv6 bool, iface *net.Interface) error {
	if ipv6 {
		return unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, iface.Index)
	}
	return unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, iface.Index)
}
