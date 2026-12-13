// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"encoding/binary"

	"golang.org/x/sys/windows"
)

func boundInterfaceIndex(fd uintptr, ipv6 bool) (int, error) {
	handle := windows.Handle(fd)
	if ipv6 {
		return windows.GetsockoptInt(handle, windows.IPPROTO_IPV6, ipv6UnicastIF)
	}
	value, err := windows.GetsockoptInt(handle, windows.IPPROTO_IP, ipUnicastIF)
	if err != nil {
		return 0, err
	}
	var index [4]byte
	binary.NativeEndian.PutUint32(index[:], uint32(value))
	return int(binary.BigEndian.Uint32(index[:])), nil
}
