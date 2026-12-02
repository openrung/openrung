// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package vpnservice

import (
	"os"
	"os/exec"
)

// On Linux, the GUI runs unprivileged as the desktop user (so Wayland/X11 and
// GSettings work normally) and elevates only the sing-box tunnel subprocess
// through a persistent root supervisor launched via pkexec.
var (
	tunSupported = isLinuxTUNAvailable()
	// Start new Linux installs in zero-prompt proxy mode; once the user flips
	// TUN mode on in Settings, it persists across launches.
	tunDefaultOnFirstLaunch = false
	processElevated         = func() bool {
		return isLinuxTUNAvailable()
	}
	relaunchElevated = func() error {
		return os.ErrInvalid
	}
	prepareTUN = func(s *Service) error {
		return s.ensureLinuxTUNReady()
	}
	attachTUNRuntime = func(s *Service) {
		s.attachLinuxTUNRuntime()
	}
	cleanupTUN = func(s *Service) {
		s.stopLinuxTUNSupervisor()
	}
)

func isLinuxTUNAvailable() bool {
	if os.Geteuid() == 0 {
		return true
	}
	return hasPkexec() && (os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "")
}

func hasPkexec() bool {
	_, err := exec.LookPath("pkexec")
	return err == nil
}

func waitForProcessExit(uint32) {}
