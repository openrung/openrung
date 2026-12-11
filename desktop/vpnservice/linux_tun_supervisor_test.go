// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package vpnservice

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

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

func writeMockSingBox(t *testing.T, extraBody string) (string, string) {
	t.Helper()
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
` + extraBody + `
cat >/dev/null
echo "mock sing-box stopping"
exit 0
`
	if err := os.WriteFile(mockExe, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock exe: %v", err)
	}
	return mockExe, configRecord
}

func startSupervisorWithPipes(t *testing.T, mockExe string, onLog func(string)) *linuxTUNClient {
	t.Helper()
	supInR, supInW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	supOutR, supOutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	supDone := make(chan error, 1)
	go func() {
		supDone <- serveLinuxTUNSupervisor(supInR, supOutW, mockExe)
		_ = supInR.Close()
		_ = supOutW.Close()
	}()

	sp := &supervisorProc{
		stdin:        supInW,
		done:         make(chan error, 1),
		startWaiters: make(map[uint64]chan error),
		stopWaiters:  make(map[uint64]chan error),
		runs:         make(map[uint64]*linuxTUNRun),
	}
	readyCh := make(chan error, 1)
	go func() {
		sp.readLoopWithWait(supOutR, func() error {
			err := <-supDone
			_ = supOutR.Close()
			return err
		}, nil, readyCh, onLog)
	}()

	if err := <-readyCh; err != nil {
		t.Fatalf("ready error: %v", err)
	}
	return &linuxTUNClient{sup: sp}
}

func TestLinuxTUNSupervisorLifecycleAndConcurrentStop(t *testing.T) {
	mockExe, configRecord := writeMockSingBox(t, "")

	var logMu sync.Mutex
	var logs []string
	client := startSupervisorWithPipes(t, mockExe, func(line string) {
		logMu.Lock()
		logs = append(logs, line)
		logMu.Unlock()
	})

	run, err := client.Run(context.Background(), []byte(`{"test":"tun"}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	sawLog := false
	for time.Now().Before(deadline) {
		logMu.Lock()
		joined := strings.Join(logs, "\n")
		logMu.Unlock()
		if strings.Contains(joined, "mock sing-box started") {
			sawLog = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawLog {
		t.Fatal("timed out waiting for mock sing-box log line")
	}

	// Concurrent Stop callers must both complete without stranding either caller.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- run.Stop(2 * time.Second)
		}()
	}
	wg.Wait()
	close(errs)
	for stopErr := range errs {
		if stopErr != nil {
			t.Fatalf("concurrent Stop error: %v", stopErr)
		}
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

func TestLinuxTUNClientCancelledRunDuringPasswordPromptDoesNotBlockClose(t *testing.T) {
	// Spawn a helper that blocks before emitting {"type":"ready"}, simulating
	// an open pkexec authentication dialog.
	blockerDir := t.TempDir()
	blockerScript := filepath.Join(blockerDir, "slow-pkexec.sh")
	if err := os.WriteFile(blockerScript, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	client := &linuxTUNClient{
		exePath: blockerScript,
		spawnFn: func(exe string) (*exec.Cmd, error) {
			return exec.Command(exe), nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		_, err := client.Run(ctx, []byte(`{}`))
		runDone <- err
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-runDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run blocked after ctx cancellation while prompt was open")
	}

	// Close must return immediately instead of deadlocking behind readyCh.
	closeDone := make(chan struct{})
	go func() {
		client.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("Close blocked while prompt attempt was still pending")
	}
}

func TestLinuxTUNSupervisorDiesMidRun(t *testing.T) {
	supInR, supInW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	supOutR, supOutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	procDone := make(chan error, 1)
	sp := &supervisorProc{
		stdin:        supInW,
		done:         make(chan error, 1),
		startWaiters: make(map[uint64]chan error),
		stopWaiters:  make(map[uint64]chan error),
		runs:         make(map[uint64]*linuxTUNRun),
	}
	readyCh := make(chan error, 1)

	// Fake supervisor process that emits ready + started, then crashes (EOF).
	go func() {
		_, _ = supOutW.Write([]byte(`{"type":"ready"}` + "\n"))
		buf := make([]byte, 4096)
		_, _ = supInR.Read(buf) // read start command
		_, _ = supOutW.Write([]byte(`{"type":"started","id":1}` + "\n"))
		time.Sleep(20 * time.Millisecond)
		_ = supOutW.Close()
		_ = supInR.Close()
		procDone <- errors.New("exit status 1")
	}()
	go func() {
		sp.readLoopWithWait(supOutR, func() error {
			err := <-procDone
			_ = supOutR.Close()
			return err
		}, nil, readyCh, nil)
	}()

	if err := <-readyCh; err != nil {
		t.Fatalf("ready error: %v", err)
	}
	client := &linuxTUNClient{sup: sp}
	client.nextID.Store(0)

	run, err := client.Run(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	select {
	case exitErr := <-run.Done():
		if exitErr == nil {
			t.Fatal("expected non-nil Done error when supervisor died mid-run")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Done did not report supervisor mid-run death")
	}
	if rep, ok := run.(connectcore.CleanExitReporter); !ok || rep.ExitedCleanly() {
		t.Fatal("expected ExitedCleanly() == false after mid-run supervisor crash")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- run.Stop(time.Second) }()
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("Stop blocked after supervisor died mid-run")
	}
}

func TestFormatSupervisorExitErrorSeparates126And127(t *testing.T) {
	cmd126 := exec.Command("sh", "-c", "exit 126")
	err126 := formatSupervisorExitError(cmd126.Run(), "", nil)
	if !strings.Contains(err126.Error(), "cancelled or denied") {
		t.Fatalf("126 error = %q", err126.Error())
	}

	cmd127 := exec.Command("sh", "-c", "exit 127")
	err127 := formatSupervisorExitError(cmd127.Run(), "no polkit agent", nil)
	if strings.Contains(err127.Error(), "cancelled or denied") || !strings.Contains(err127.Error(), "no polkit agent") {
		t.Fatalf("127 error = %q", err127.Error())
	}
}

func TestRewritePrivilegedFakeIPCacheRelocatesLocksAndFailsClosed(t *testing.T) {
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

	// Invalid JSON must fail closed rather than passing through unrewritten.
	if _, _, _, _, err := rewritePrivilegedFakeIPCacheInHome([]byte("{not-json"), home, uid); err == nil {
		t.Fatal("expected invalid JSON config to be refused")
	}

	makeCfg := func(block int) []byte {
		raw, err := json.Marshal(map[string]any{
			"dns": map[string]any{
				"servers": []any{
					map[string]any{
						"type":        "fakeip",
						"inet4_range": fakeIPBlockRange(fakeIPv4Parent, block),
						"inet6_range": fakeIPBlockRange(fakeIPv6Parent, block),
					},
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

	// First run relocates cache_file out of the user directory into .openrung-dns
	// and acquires the shared .lock + writes the shared .run record.
	rewritten, lockFile, runPath, block, err := rewritePrivilegedFakeIPCacheInHome(makeCfg(5), home, uid)
	if err != nil {
		t.Fatalf("first rewrite: %v", err)
	}
	if block != 5 || runPath == "" || lockFile == nil {
		t.Fatalf("unexpected block=%d runPath=%q lock=%v", block, runPath, lockFile)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rewritten, &parsed); err != nil {
		t.Fatal(err)
	}
	relocatedPath := parsed["experimental"].(map[string]any)["cache_file"].(map[string]any)["path"].(string)
	if !strings.HasPrefix(relocatedPath, filepath.Join(home, ".openrung-dns")+string(filepath.Separator)) {
		t.Fatalf("cache_file path was not relocated: %q", relocatedPath)
	}

	// While lockFile is held, a second concurrent rewrite (e.g. from another
	// client or supervisor) must fail with lock contention.
	if _, _, _, _, err := rewritePrivilegedFakeIPCacheInHome(makeCfg(5), home, uid); err == nil || !strings.Contains(err.Error(), "already using") {
		t.Fatalf("expected lock contention error, got %v", err)
	}

	// Simulate sing-box writing the DB, then a clean exit updating .run and releasing lock.
	if err := os.WriteFile(relocatedPath, []byte("db-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFakeIPRunStateFile(runPath, fakeIPRunState{Block: block, Clean: true}); err != nil {
		t.Fatal(err)
	}
	_ = lockFile.Close()

	// Next run after a clean close preserves the DB and keeps the same block.
	_, lock2, _, block2, err := rewritePrivilegedFakeIPCacheInHome(makeCfg(5), home, uid)
	if err != nil {
		t.Fatalf("clean rerun: %v", err)
	}
	if block2 != 5 {
		t.Fatalf("expected clean rerun to keep block 5, got %d", block2)
	}
	if data, err := os.ReadFile(relocatedPath); err != nil || string(data) != "db-v1" {
		t.Fatalf("expected clean DB to be preserved, got %q err=%v", string(data), err)
	}
	_ = lock2.Close()

	// Next run without a clean mark (previous crash) removes the stale DB and
	// advances to block 6 (even if the unprivileged caller passed block 5).
	rewritten3, lock3, _, block3, err := rewritePrivilegedFakeIPCacheInHome(makeCfg(5), home, uid)
	if err != nil {
		t.Fatalf("dirty rerun: %v", err)
	}
	if block3 != 6 {
		t.Fatalf("expected dirty rerun to advance to block 6, got %d", block3)
	}
	if _, err := os.Stat(relocatedPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale DB to be removed after unclean run, err=%v", err)
	}
	var parsed3 map[string]any
	if err := json.Unmarshal(rewritten3, &parsed3); err != nil {
		t.Fatal(err)
	}
	gotInet4 := parsed3["dns"].(map[string]any)["servers"].([]any)[0].(map[string]any)["inet4_range"].(string)
	if gotInet4 != fakeIPBlockRange(fakeIPv4Parent, 6) {
		t.Fatalf("config inet4_range = %q, want block 6 (%q)", gotInet4, fakeIPBlockRange(fakeIPv4Parent, 6))
	}
	_ = lock3.Close()

	// Direct flock contention check using unix.Flock on .lock path.
	lockPath := relocatedPath + ".lock"
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		t.Fatalf("expected lock to be free after close, got %v", err)
	}
	_ = f.Close()

	// World/group-writable home directory must be rejected.
	if err := os.Chmod(home, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
	if _, _, _, _, err := rewritePrivilegedFakeIPCacheInHome(makeCfg(6), home, uid); err == nil {
		t.Fatal("expected group/world-writable home directory to be rejected")
	}
}

func TestValidateSupervisorExecutable(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "OpenRung")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := validateSupervisorExecutable(exe); err != nil {
		t.Fatalf("0755 executable rejected: %v", err)
	}

	if err := os.Chmod(exe, 0o775); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	if isUserPrivateGroupFile(info) {
		if _, err := validateSupervisorExecutable(exe); err != nil {
			t.Fatalf("0775 user-private-group executable rejected: %v", err)
		}
	}

	if err := os.Chmod(exe, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := validateSupervisorExecutable(exe); err == nil {
		t.Fatal("expected 0777 world-writable executable to be rejected")
	}
}
