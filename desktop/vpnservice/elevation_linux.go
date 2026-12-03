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
//
// processElevated reports whether this process can either create a TUN device
// directly (uid 0) or elevate the tunnel subprocess via pkexec in a graphical
// session.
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
	initTUNRuntime = func(s *Service) {
		s.engine.TunnelRuntime = &linuxRoutingTunnelRuntime{s: s}
	}
	prepareTUN = func(s *Service) error {
		return s.ensureLinuxTUNReady()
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
