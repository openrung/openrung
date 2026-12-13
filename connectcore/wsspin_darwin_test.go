// SPDX-License-Identifier: MPL-2.0

package connectcore

import "golang.org/x/sys/unix"

func boundInterfaceIndex(fd uintptr, ipv6 bool) (int, error) {
	if ipv6 {
		return unix.GetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF)
	}
	return unix.GetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF)
}
