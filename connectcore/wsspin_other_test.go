// SPDX-License-Identifier: MPL-2.0

//go:build !windows && !darwin && !linux

package connectcore

import "errors"

func boundInterfaceIndex(uintptr, bool) (int, error) {
	return 0, errors.New("binding a socket to an interface is not supported on this system")
}
