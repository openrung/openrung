// SPDX-License-Identifier: MPL-2.0

//go:build !windows && !darwin && !linux

package connectcore

import (
	"errors"
	"net"
)

const wssPinSupported = false

func bindToInterface(uintptr, bool, *net.Interface) error {
	return errors.New("binding a socket to an interface is not supported on this system")
}
