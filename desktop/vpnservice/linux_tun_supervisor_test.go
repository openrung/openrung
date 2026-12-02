// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package vpnservice

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openrung/openrung/connectcore"
)

func TestSetTunnelModeRefusesWhenPrepareTUNFails(t *testing.T) {
	platform := stubTUNPlatform(t, true, true, nil)
	denied := errors.New("authentication cancelled")
	prepareTUN = func(*Service) error { return denied }
	s := tunService(t, platform)

	if err := s.SetTunnelMode("tun"); !errors.Is(err, denied) {
		t.Fatalf("err = %v, want %v", err, denied)
	}
	if s.engine.Mode() != connectcore.ModeProxy {
		t.Fatal("engine switched to TUN mode after prepareTUN failed")
	}
	if storedMode(s) == "tun" {
		t.Fatal("TUN mode was persisted after prepareTUN failed")
	}
}

func TestLinuxTUNSupervisorLifecycle(t *testing.T) {
	// Mock sing-box binary that verifies its arguments, emits a log line,
	// and exits cleanly when stdin closes.
	tmpDir := t.TempDir()
	mockExe := filepath.Join(tmpDir, "mock-openrung")
	configRecord := filepath.Join(tmpDir, "seen-config")
	script := `#!/bin/sh
trap 'exit 0' INT TERM
if [ "$1" != "run" ] || [ "$2" != "-c" ] || [ "$4" != "-stop-on-stdin-close" ]; then
  echo "bad args: $*" >&2
  exit 2
fi
cp "$3" "` + configRecord + `"
echo "mock sing-box started"
cat >/dev/null
echo "mock sing-box stopping"
exit 0
`
	if err := os.WriteFile(mockExe, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock exe: %v", err)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	supDone := make(chan error, 1)
	go func() {
		supDone <- serveLinuxTUNSupervisor(inR, outW, mockExe)
		_ = outW.Close()
	}()

	var logMu sync.Mutex
	var logs []string
	sp := &supervisorProc{
		stdin:        inW,
		done:         make(chan error, 1),
		startWaiters: make(map[uint64]chan error),
		stopWaiters:  make(map[uint64]chan error),
		runs:         make(map[uint64]*linuxTUNRun),
	}
	readyCh := make(chan error, 1)
	// Fake cmdWait by letting readLoop observe supDone when outR closes.
	go func() {
		sp.readLoopWithWait(outR, func() error { return <-supDone }, nil, readyCh, func(line string) {
			logMu.Lock()
			logs = append(logs, line)
			logMu.Unlock()
		})
	}()

	if err := <-readyCh; err != nil {
		t.Fatalf("ready error: %v", err)
	}

	client := &linuxTUNClient{sup: sp}
	run, err := client.Run(context.Background(), []byte(`{"test":"tun"}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		logMu.Lock()
		joined := strings.Join(logs, "\n")
		logMu.Unlock()
		if strings.Contains(joined, "mock sing-box started") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := run.Stop(2 * time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if exitErr := <-run.Done(); exitErr != nil {
		t.Fatalf("Done error: %v", exitErr)
	}
	if rep, ok := run.(connectcore.CleanExitReporter); !ok || !rep.ExitedCleanly() {
		t.Fatal("expected ExitedCleanly() == true after graceful Stop")
	}

	gotCfg, err := os.ReadFile(configRecord)
	if err != nil || string(gotCfg) != `{"test":"tun"}` {
		t.Fatalf("config written = %q, err = %v", string(gotCfg), err)
	}

	client.Close()
}

func TestRewritePrivilegedFakeIPCacheRelocatesAndResetsOnUncleanOrBlockChange(t *testing.T) {
	home := filepath.Join(t.TempDir(), "root-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Geteuid())
	userCfgDir := filepath.Join(t.TempDir(), "openrung")
	if err := os.MkdirAll(userCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	userCachePath := filepath.Join(userCfgDir, "fakeip.db")

	makeCfg := func(inet4 string) []byte {
		raw, err := json.Marshal(map[string]any{
			"dns": map[string]any{
				"servers": []any{
					map[string]any{"type": "fakeip", "inet4_range": inet4},
				},
			},
			"experimental": map[string]any{
				"cache_file": map[string]any{
					"enabled":      true,
					"path":         userCachePath,
					"store_fakeip": true,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	// First run relocates cache_file out of the user directory into .openrung-dns.
	rewritten, statePath, inet4, err := rewritePrivilegedFakeIPCacheInHome(makeCfg("198.18.0.0/19"), home, uid)
	if err != nil {
		t.Fatalf("first rewrite: %v", err)
	}
	if inet4 != "198.18.0.0/19" || statePath == "" {
		t.Fatalf("unexpected statePath=%q inet4=%q", statePath, inet4)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rewritten, &parsed); err != nil {
		t.Fatal(err)
	}
	relocatedPath := parsed["experimental"].(map[string]any)["cache_file"].(map[string]any)["path"].(string)
	if !strings.HasPrefix(relocatedPath, filepath.Join(home, ".openrung-dns")+string(filepath.Separator)) {
		t.Fatalf("cache_file path was not relocated: %q", relocatedPath)
	}

	// Simulate sing-box writing the DB, then a clean exit.
	if err := os.WriteFile(relocatedPath, []byte("db-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeRootFakeIPState(statePath, rootFakeIPState{Inet4Range: inet4, Clean: true}); err != nil {
		t.Fatal(err)
	}

	// Next run with the same block after a clean close preserves the DB.
	if _, _, _, err := rewritePrivilegedFakeIPCacheInHome(makeCfg("198.18.0.0/19"), home, uid); err != nil {
		t.Fatalf("clean rerun: %v", err)
	}
	if data, err := os.ReadFile(relocatedPath); err != nil || string(data) != "db-v1" {
		t.Fatalf("expected clean DB to be preserved, got %q err=%v", string(data), err)
	}

	// Next run without a clean mark (previous crash) removes the stale DB.
	if _, _, _, err := rewritePrivilegedFakeIPCacheInHome(makeCfg("198.18.0.0/19"), home, uid); err != nil {
		t.Fatalf("dirty rerun: %v", err)
	}
	if _, err := os.Stat(relocatedPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale DB to be removed after unclean run, err=%v", err)
	}

	// Even if marked clean, a changed FakeIP block deletes the old DB.
	if err := os.WriteFile(relocatedPath, []byte("db-v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeRootFakeIPState(statePath, rootFakeIPState{Inet4Range: "198.18.0.0/19", Clean: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := rewritePrivilegedFakeIPCacheInHome(makeCfg("198.18.32.0/19"), home, uid); err != nil {
		t.Fatalf("block-change rerun: %v", err)
	}
	if _, err := os.Stat(relocatedPath); !os.IsNotExist(err) {
		t.Fatalf("expected DB to be removed when FakeIP block changed, err=%v", err)
	}

	// World/group-writable home directory must be rejected.
	if err := os.Chmod(home, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
	if _, _, _, err := rewritePrivilegedFakeIPCacheInHome(makeCfg("198.18.32.0/19"), home, uid); err == nil {
		t.Fatal("expected group/world-writable home directory to be rejected")
	}
}
