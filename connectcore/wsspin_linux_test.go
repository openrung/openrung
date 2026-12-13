// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"net"

	"golang.org/x/sys/unix"
)

func boundInterfaceIndex(fd uintptr, _ bool) (int, error) {
	name, err := unix.GetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE)
	if err != nil {
		return 0, err
	}
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return 0, err
	}
	return iface.Index, nil
}
