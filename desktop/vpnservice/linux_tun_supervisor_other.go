// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !linux

package vpnservice

import "errors"

// RunLinuxTUNSupervisor is only supported on Linux.
func RunLinuxTUNSupervisor() error {
	return errors.New("tun-supervisor is only supported on Linux")
}
