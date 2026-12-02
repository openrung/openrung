// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package vpnservice

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/openrung/openrung/connectcore"
	"github.com/openrung/openrung/connectcore/client"
	"openrung/internal/singboxruntime"
)

const supervisorMaxLineBytes = 4 * 1024 * 1024

type supervisorCmd struct {
	Cmd     string `json:"cmd"`
	ID      uint64 `json:"id"`
	Config  string `json:"config,omitempty"`
	GraceMS int64  `json:"grace_ms,omitempty"`
}

type supervisorEvent struct {
	Type  string `json:"type"`
	ID    uint64 `json:"id,omitempty"`
	Clean bool   `json:"clean,omitempty"`
	Error string `json:"error,omitempty"`
	Line  string `json:"line,omitempty"`
}

func (s *Service) ensureLinuxTUNReady() error {
	if os.Geteuid() == 0 {
		s.attachLinuxTUNRuntime()
		return nil
	}
	rt := s.getOrCreateLinuxTUNRuntime()
	if err := rt.ensureSupervisor(); err != nil {
		return err
	}
	s.engine.TunnelRuntime = rt
	return nil
}

func (s *Service) attachLinuxTUNRuntime() {
	if os.Geteuid() == 0 {
		s.engine.TunnelRuntime = nil
		return
	}
	s.engine.TunnelRuntime = s.getOrCreateLinuxTUNRuntime()
}

func (s *Service) stopLinuxTUNSupervisor() {
	s.engine.TunnelRuntime = nil
	s.tunMu.Lock()
	rt := s.tunState
	s.tunState = nil
	s.tunMu.Unlock()
	if rt != nil {
		rt.Close()
	}
}

func (s *Service) getOrCreateLinuxTUNRuntime() *linuxTUNClient {
	s.tunMu.Lock()
	defer s.tunMu.Unlock()
	if rt, ok := s.tunState.(*linuxTUNClient); ok && rt != nil {
		return rt
	}
	rt := &linuxTUNClient{
		exePath: s.SingBoxPath,
		onLog:   s.appendLog,
	}
	s.tunState = rt
	return rt
}

// linuxTUNClient implements connectcore.TunnelRuntime by keeping one elevated
// tun-supervisor child alive (launched once via pkexec) and multiplexing TUN
// sing-box runs over its stdin/stdout JSON-lines pipe.
type linuxTUNClient struct {
	exePath string
	onLog   func(string)

	nextID atomic.Uint64

	supMu sync.Mutex
	sup   *supervisorProc
}

type supervisorProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	done   chan error
	closed atomic.Bool

	writeMu sync.Mutex

	mu           sync.Mutex
	dead         bool
	deadErr      error
	startWaiters map[uint64]chan error
	stopWaiters  map[uint64]chan error
	runs         map[uint64]*linuxTUNRun
}

func (c *linuxTUNClient) ensureSupervisor() error {
	_, err := c.getOrStartSupervisor()
	return err
}

func (c *linuxTUNClient) getOrStartSupervisor() (*supervisorProc, error) {
	c.supMu.Lock()
	defer c.supMu.Unlock()

	if c.sup != nil && !c.sup.isDead() {
		return c.sup, nil
	}
	if c.sup != nil {
		c.sup.close()
		c.sup = nil
	}

	exe := c.exePath
	if exe == "" {
		resolved, err := singboxruntime.SelfPath()
		if err != nil {
			return nil, err
		}
		exe = resolved
	}

	var cmd *exec.Cmd
	if os.Geteuid() == 0 {
		cmd = exec.Command(exe, "tun-supervisor")
	} else {
		cmd = exec.Command("pkexec", "--disable-internal-agent", exe, "tun-supervisor")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create tun-supervisor stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("create tun-supervisor stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start elevated TUN supervisor: %w", err)
	}

	sp := &supervisorProc{
		cmd:          cmd,
		stdin:        stdin,
		done:         make(chan error, 1),
		startWaiters: make(map[uint64]chan error),
		stopWaiters:  make(map[uint64]chan error),
		runs:         make(map[uint64]*linuxTUNRun),
	}
	readyCh := make(chan error, 1)
	go sp.readLoop(stdout, &stderrBuf, readyCh, c.onLog)

	if err := <-readyCh; err != nil {
		sp.close()
		return nil, err
	}
	c.sup = sp
	return sp, nil
}

func (c *linuxTUNClient) Close() {
	c.supMu.Lock()
	sp := c.sup
	c.sup = nil
	c.supMu.Unlock()
	if sp != nil {
		sp.close()
	}
}

func (c *linuxTUNClient) Run(ctx context.Context, configJSON []byte) (connectcore.TunnelRun, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sp, err := c.getOrStartSupervisor()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id := c.nextID.Add(1)
	run := &linuxTUNRun{
		id:     id,
		sp:     sp,
		done:   make(chan error, 1),
		exited: make(chan struct{}),
	}
	startCh := make(chan error, 1)

	sp.mu.Lock()
	if sp.dead {
		deadErr := sp.deadErr
		sp.mu.Unlock()
		return nil, deadErr
	}
	sp.startWaiters[id] = startCh
	sp.runs[id] = run
	sp.mu.Unlock()

	if err := sp.send(supervisorCmd{
		Cmd:    "start",
		ID:     id,
		Config: string(configJSON),
	}); err != nil {
		sp.removePendingStart(id)
		return nil, err
	}

	select {
	case startErr := <-startCh:
		if startErr != nil {
			sp.removeRun(id)
			return nil, startErr
		}
		if ctx.Err() != nil {
			_ = run.Stop(5 * time.Second)
			return nil, ctx.Err()
		}
		return run, nil
	case <-ctx.Done():
		// Ensure any concurrently started child is stopped cleanly.
		go func() {
			if startErr := <-startCh; startErr == nil {
				_ = run.Stop(5 * time.Second)
			} else {
				sp.removeRun(id)
			}
		}()
		return nil, ctx.Err()
	}
}

func (sp *supervisorProc) isDead() bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.dead
}

func (sp *supervisorProc) send(cmd supervisorCmd) error {
	data, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	sp.writeMu.Lock()
	defer sp.writeMu.Unlock()
	_, err = sp.stdin.Write(data)
	return err
}

func (sp *supervisorProc) removePendingStart(id uint64) {
	sp.mu.Lock()
	delete(sp.startWaiters, id)
	delete(sp.runs, id)
	sp.mu.Unlock()
}

func (sp *supervisorProc) removeRun(id uint64) {
	sp.mu.Lock()
	delete(sp.runs, id)
	sp.mu.Unlock()
}

func (sp *supervisorProc) close() {
	if sp.closed.Swap(true) {
		return
	}
	_ = sp.stdin.Close()
	<-sp.done
}

func (sp *supervisorProc) readLoop(stdout io.Reader, stderrBuf *bytes.Buffer, readyCh chan<- error, onLog func(string)) {
	sp.readLoopWithWait(stdout, sp.cmd.Wait, stderrBuf, readyCh, onLog)
}

func (sp *supervisorProc) readLoopWithWait(stdout io.Reader, waitFn func() error, stderrBuf *bytes.Buffer, readyCh chan<- error, onLog func(string)) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), supervisorMaxLineBytes)

	readySent := false
	for scanner.Scan() {
		var ev supervisorEvent
		if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "ready":
			if !readySent {
				readySent = true
				readyCh <- nil
			}
		case "log":
			if onLog != nil && strings.TrimSpace(ev.Line) != "" {
				onLog(ev.Line)
			}
		case "started":
			sp.mu.Lock()
			ch := sp.startWaiters[ev.ID]
			delete(sp.startWaiters, ev.ID)
			sp.mu.Unlock()
			if ch != nil {
				ch <- nil
			}
		case "start_error":
			sp.mu.Lock()
			ch := sp.startWaiters[ev.ID]
			delete(sp.startWaiters, ev.ID)
			delete(sp.runs, ev.ID)
			sp.mu.Unlock()
			if ch != nil {
				ch <- errors.New(ev.Error)
			}
		case "exited":
			sp.mu.Lock()
			run := sp.runs[ev.ID]
			delete(sp.runs, ev.ID)
			sp.mu.Unlock()
			if run != nil {
				var exitErr error
				if ev.Error != "" {
					exitErr = errors.New(ev.Error)
				}
				run.finish(ev.Clean, exitErr)
			}
		case "stopped":
			sp.mu.Lock()
			ch := sp.stopWaiters[ev.ID]
			delete(sp.stopWaiters, ev.ID)
			sp.mu.Unlock()
			if ch != nil {
				if ev.Error != "" {
					ch <- errors.New(ev.Error)
				} else {
					ch <- nil
				}
			}
		}
	}

	waitErr := waitFn()
	sp.done <- waitErr
	close(sp.done)

	stderrText := ""
	if stderrBuf != nil {
		stderrText = stderrBuf.String()
	}
	errMsg := formatSupervisorExitError(waitErr, stderrText, scanner.Err())
	if !readySent {
		readySent = true
		readyCh <- errMsg
	}

	sp.mu.Lock()
	sp.dead = true
	sp.deadErr = errMsg
	for id, ch := range sp.startWaiters {
		ch <- errMsg
		delete(sp.startWaiters, id)
	}
	for id, ch := range sp.stopWaiters {
		ch <- errMsg
		delete(sp.stopWaiters, id)
	}
	runs := make([]*linuxTUNRun, 0, len(sp.runs))
	for id, run := range sp.runs {
		runs = append(runs, run)
		delete(sp.runs, id)
	}
	sp.mu.Unlock()

	for _, run := range runs {
		run.finish(false, errMsg)
	}
}

func formatSupervisorExitError(waitErr error, stderr string, scanErr error) error {
	if exitErr, ok := waitErr.(*exec.ExitError); ok {
		// pkexec exits 126 when the authentication dialog is dismissed, and 127
		// when authorization fails or pkexec cannot execute.
		if exitErr.ExitCode() == 126 || exitErr.ExitCode() == 127 {
			return errors.New("TUN mode requires administrator authentication (cancelled or denied)")
		}
	}
	if msg := strings.TrimSpace(stderr); msg != "" {
		return fmt.Errorf("elevated TUN supervisor exited: %s", msg)
	}
	if waitErr != nil {
		return fmt.Errorf("elevated TUN supervisor exited: %w", waitErr)
	}
	if scanErr != nil {
		return fmt.Errorf("elevated TUN supervisor read error: %w", scanErr)
	}
	return errors.New("elevated TUN supervisor exited unexpectedly")
}

type linuxTUNRun struct {
	id uint64
	sp *supervisorProc

	once   sync.Once
	clean  atomic.Bool
	done   chan error
	exited chan struct{}
}

func (r *linuxTUNRun) finish(clean bool, err error) {
	r.once.Do(func() {
		r.clean.Store(clean)
		r.done <- err
		close(r.done)
		close(r.exited)
	})
}

func (r *linuxTUNRun) Done() <-chan error { return r.done }

func (r *linuxTUNRun) ExitedCleanly() bool { return r.clean.Load() }

func (r *linuxTUNRun) Stop(grace time.Duration) error {
	if grace <= 0 {
		grace = 5 * time.Second
	}
	select {
	case <-r.exited:
		return nil
	default:
	}

	stopCh := make(chan error, 1)
	r.sp.mu.Lock()
	if r.sp.dead {
		deadErr := r.sp.deadErr
		r.sp.mu.Unlock()
		<-r.exited
		return deadErr
	}
	r.sp.stopWaiters[r.id] = stopCh
	r.sp.mu.Unlock()

	if err := r.sp.send(supervisorCmd{
		Cmd:     "stop",
		ID:      r.id,
		GraceMS: grace.Milliseconds(),
	}); err != nil {
		r.sp.mu.Lock()
		delete(r.sp.stopWaiters, r.id)
		r.sp.mu.Unlock()
		return err
	}

	err := <-stopCh
	<-r.exited
	return err
}

// RunLinuxTUNSupervisor runs as root (typically launched via pkexec) and
// manages sing-box TUN child processes on behalf of the unprivileged GUI.
// When stdin closes (GUI exit or crash), any running tunnel is stopped cleanly
// so routes and DNS are never left behind.
func RunLinuxTUNSupervisor() error {
	if os.Geteuid() != 0 {
		return errors.New("tun-supervisor must run with root privileges")
	}
	exe, err := singboxruntime.SelfPath()
	if err != nil {
		return err
	}
	return serveLinuxTUNSupervisor(os.Stdin, os.Stdout, exe)
}

type supervisorManagedRun struct {
	proc       *client.SingBoxProcess
	configPath string
}

type jsonLineLogWriter struct {
	emit func(supervisorEvent)
}

func (w jsonLineLogWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			w.emit(supervisorEvent{Type: "log", Line: line})
		}
	}
	return len(p), nil
}

func serveLinuxTUNSupervisor(in io.Reader, out io.Writer, exe string) error {
	var writeMu sync.Mutex
	emit := func(ev supervisorEvent) {
		data, err := json.Marshal(ev)
		if err != nil {
			return
		}
		data = append(data, '\n')
		writeMu.Lock()
		_, _ = out.Write(data)
		writeMu.Unlock()
	}

	logWriter := jsonLineLogWriter{emit: emit}

	var runsMu sync.Mutex
	runs := make(map[uint64]*supervisorManagedRun)
	var wg sync.WaitGroup

	emit(supervisorEvent{Type: "ready"})

	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), supervisorMaxLineBytes)
	for scanner.Scan() {
		var cmd supervisorCmd
		if err := json.Unmarshal(scanner.Bytes(), &cmd); err != nil {
			continue
		}
		switch cmd.Cmd {
		case "start":
			effectiveConfig, cacheStatePath, cacheRange, err := rewritePrivilegedFakeIPCache([]byte(cmd.Config))
			if err != nil {
				emit(supervisorEvent{Type: "start_error", ID: cmd.ID, Error: err.Error()})
				continue
			}

			tmp, err := os.CreateTemp("", "openrung-tun-*.json")
			if err != nil {
				emit(supervisorEvent{Type: "start_error", ID: cmd.ID, Error: fmt.Sprintf("create tun config: %v", err)})
				continue
			}
			tmpPath := tmp.Name()
			if _, err := tmp.Write(effectiveConfig); err != nil {
				_ = tmp.Close()
				_ = os.Remove(tmpPath)
				emit(supervisorEvent{Type: "start_error", ID: cmd.ID, Error: fmt.Sprintf("write tun config: %v", err)})
				continue
			}
			if err := tmp.Close(); err != nil {
				_ = os.Remove(tmpPath)
				emit(supervisorEvent{Type: "start_error", ID: cmd.ID, Error: fmt.Sprintf("close tun config: %v", err)})
				continue
			}

			runner := client.SingBoxRunner{
				Path:             exe,
				Stdout:           logWriter,
				Stderr:           logWriter,
				StopOnStdinClose: true,
			}
			proc, err := runner.Start(tmpPath)
			if err != nil {
				_ = os.Remove(tmpPath)
				emit(supervisorEvent{Type: "start_error", ID: cmd.ID, Error: err.Error()})
				continue
			}

			managed := &supervisorManagedRun{proc: proc, configPath: tmpPath}
			runsMu.Lock()
			runs[cmd.ID] = managed
			runsMu.Unlock()

			emit(supervisorEvent{Type: "started", ID: cmd.ID})

			wg.Add(1)
			go func(id uint64, managed *supervisorManagedRun, statePath, inet4Range string) {
				defer wg.Done()
				exitErr := <-managed.proc.Done()
				_ = os.Remove(managed.configPath)
				clean := managed.proc.ExitedCleanly()
				if clean && statePath != "" {
					_ = writeRootFakeIPState(statePath, rootFakeIPState{Inet4Range: inet4Range, Clean: true})
				}
				runsMu.Lock()
				delete(runs, id)
				runsMu.Unlock()
				errStr := ""
				if exitErr != nil {
					errStr = exitErr.Error()
				}
				emit(supervisorEvent{
					Type:  "exited",
					ID:    id,
					Clean: clean,
					Error: errStr,
				})
			}(cmd.ID, managed, cacheStatePath, cacheRange)

		case "stop":
			runsMu.Lock()
			managed := runs[cmd.ID]
			runsMu.Unlock()
			if managed == nil {
				emit(supervisorEvent{Type: "stopped", ID: cmd.ID})
				continue
			}
			grace := time.Duration(cmd.GraceMS) * time.Millisecond
			wg.Add(1)
			go func(id uint64, proc *client.SingBoxProcess, g time.Duration) {
				defer wg.Done()
				stopErr := proc.Stop(g)
				errStr := ""
				if stopErr != nil {
					errStr = stopErr.Error()
				}
				emit(supervisorEvent{Type: "stopped", ID: id, Error: errStr})
			}(cmd.ID, managed.proc, grace)
		}
	}

	// Stdin closed (GUI exited or crashed): gracefully stop any live tunnels.
	runsMu.Lock()
	remaining := make([]*supervisorManagedRun, 0, len(runs))
	for _, managed := range runs {
		remaining = append(remaining, managed)
	}
	runsMu.Unlock()
	for _, managed := range remaining {
		_ = managed.proc.Stop(5 * time.Second)
	}
	wg.Wait()
	return nil
}

type rootFakeIPState struct {
	Inet4Range string `json:"inet4_range"`
	Clean      bool   `json:"clean"`
}

// rewritePrivilegedFakeIPCache keeps root's sing-box from opening a cache_file
// path inside an unprivileged user's writable directory (matching
// internal/clientstate/fakeip_cache_unix.go). It relocates enabled cache_file
// paths into a private directory under root's home and tracks clean exits.
func rewritePrivilegedFakeIPCache(configJSON []byte) ([]byte, string, string, error) {
	root, err := user.LookupId("0")
	if err != nil {
		return nil, "", "", fmt.Errorf("lookup root home for DNS cache: %w", err)
	}
	return rewritePrivilegedFakeIPCacheInHome(configJSON, root.HomeDir, uint32(os.Geteuid()))
}

func rewritePrivilegedFakeIPCacheInHome(configJSON []byte, homeDir string, ownerUID uint32) ([]byte, string, string, error) {
	var cfg map[string]any
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return configJSON, "", "", nil
	}
	exp, ok := cfg["experimental"].(map[string]any)
	if !ok {
		return configJSON, "", "", nil
	}
	cacheFile, ok := exp["cache_file"].(map[string]any)
	if !ok {
		return configJSON, "", "", nil
	}
	enabled, _ := cacheFile["enabled"].(bool)
	rawPath, _ := cacheFile["path"].(string)
	if !enabled || rawPath == "" {
		return configJSON, "", "", nil
	}

	homeInfo, err := os.Stat(homeDir)
	if err != nil {
		return nil, "", "", fmt.Errorf("stat protected home for DNS cache: %w", err)
	}
	if !homeInfo.IsDir() || homeInfo.Mode().Perm()&0o022 != 0 || !statOwnedByUID(homeInfo, ownerUID) {
		return nil, "", "", errors.New("DNS cache requires a protected root home")
	}

	cacheDir := filepath.Join(homeDir, ".openrung-dns")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, "", "", fmt.Errorf("prepare DNS cache directory: %w", err)
	}
	dirInfo, err := os.Stat(cacheDir)
	if err != nil {
		return nil, "", "", fmt.Errorf("stat DNS cache directory: %w", err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode().Perm()&0o077 != 0 || !statOwnedByUID(dirInfo, ownerUID) {
		return nil, "", "", errors.New("DNS cache directory is not private")
	}

	stateDir := filepath.Dir(rawPath)
	if resolved, err := filepath.EvalSymlinks(stateDir); err == nil {
		stateDir = resolved
	} else {
		stateDir = filepath.Clean(stateDir)
	}
	key := sha256.Sum256([]byte(stateDir))
	rootDBPath := filepath.Join(cacheDir, fmt.Sprintf("%x.db", key[:16]))
	statePath := rootDBPath + ".state"
	inet4Range := extractFakeIPInet4Range(cfg)

	if prev, err := readRootFakeIPState(statePath); err != nil || !prev.Clean || prev.Inet4Range != inet4Range {
		if rmErr := os.Remove(rootDBPath); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return nil, "", "", fmt.Errorf("reset stale DNS cache: %w", rmErr)
		}
	}
	if err := writeRootFakeIPState(statePath, rootFakeIPState{Inet4Range: inet4Range, Clean: false}); err != nil {
		return nil, "", "", fmt.Errorf("record DNS cache state: %w", err)
	}

	cacheFile["path"] = rootDBPath
	rewritten, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, "", "", err
	}
	return rewritten, statePath, inet4Range, nil
}

func extractFakeIPInet4Range(cfg map[string]any) string {
	dnsCfg, ok := cfg["dns"].(map[string]any)
	if !ok {
		return ""
	}
	servers, ok := dnsCfg["servers"].([]any)
	if !ok {
		return ""
	}
	for _, raw := range servers {
		srv, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := srv["type"].(string); typ == "fakeip" {
			r, _ := srv["inet4_range"].(string)
			return r
		}
	}
	return ""
}

func readRootFakeIPState(path string) (rootFakeIPState, error) {
	var state rootFakeIPState
	data, err := os.ReadFile(path)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, err
	}
	return state, nil
}

func writeRootFakeIPState(path string, state rootFakeIPState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func statOwnedByUID(info os.FileInfo, uid uint32) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uid
}
