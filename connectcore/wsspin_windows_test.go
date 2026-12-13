// SPDX-License-Identifier: MPL-2.0

package connectcore

import "golang.org/x/sys/windows"

// boundInterfaceIndex reads the binding back. Winsock takes IP_UNICAST_IF in
// network byte order but reports it in host order, so neither option needs
// converting here.
func boundInterfaceIndex(fd uintptr, ipv6 bool) (int, error) {
	handle := windows.Handle(fd)
	if ipv6 {
		return windows.GetsockoptInt(handle, windows.IPPROTO_IPV6, ipv6UnicastIF)
	}
	return windows.GetsockoptInt(handle, windows.IPPROTO_IP, ipUnicastIF)
}
