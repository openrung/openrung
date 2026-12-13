// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"errors"
	"net"

	"golang.org/x/sys/unix"
)

const wssPinSupported = true

func bindToInterface(fd uintptr, _ bool, iface *net.Interface) error {
	err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_BINDTOIFINDEX, iface.Index)
	if errors.Is(err, unix.ENOPROTOOPT) {
		// Kernels before 5.0 bind by name only.
		return unix.BindToDevice(int(fd), iface.Name)
	}
	return err
}
