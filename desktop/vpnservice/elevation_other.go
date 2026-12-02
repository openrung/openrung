// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows && !linux

package vpnservice

import "errors"

// The desktop app offers TUN mode on Windows and Linux (see tunnelmode.go):
// macOS has no elevation path here, where the terminal client run as root
// covers the mode.
var (
	tunSupported            = false
	tunDefaultOnFirstLaunch = false
	processElevated         = func() bool { return false }
	relaunchElevated        = func() error {
		return errors.New("TUN mode is not available in the desktop app on this system")
	}
	prepareTUN       = func(*Service) error { return nil }
	attachTUNRuntime = func(*Service) {}
	cleanupTUN       = func(*Service) {}
)

func waitForProcessExit(uint32) {}
