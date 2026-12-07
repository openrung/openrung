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
	"net/netip"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/openrung/openrung/connectcore"
	"github.com/openrung/openrung/connectcore/client"
	"openrung/internal/singboxruntime"
)

const (
	supervisorMaxLineBytes = 4 * 1024 * 1024
	fakeIPv4Parent         = "198.18.0.0/15"
	fakeIPv6Parent         = "fc00::/18"
	fakeIPBlockBits        = 4
	fakeIPBlockCount       = 1 << fakeIPBlockBits
)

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

// linuxRoutingTunnelRuntime is assigned once to Engine.TunnelRuntime before
// Engine.Start and dispatches proxy runs directly while routing TUN runs
// through the persistent elevated supervisor.
type linuxRoutingTunnelRuntime struct {
	s *Service
}

func (rt *linuxRoutingTunnelRuntime) Run(ctx context.Context, configJSON []byte) (connectcore.TunnelRun, error) {
	if rt.s.engine.Mode() == connectcore.ModeTUN && os.Geteuid() != 0 {
		return rt.s.getOrCreateLinuxTUNRuntime().Run(ctx, configJSON)
	}
	return runDirectSubprocess(ctx, rt.s.SingBoxPath, rt.s.SingBoxStopsOnStdinClose, rt.s.appendLog, configJSON)
}

func (s *Service) ensureLinuxTUNReady() error {
	if os.Geteuid() == 0 {
		return nil
	}
	return s.getOrCreateLinuxTUNRuntime().ensureSupervisor(context.Background())
}

func (s *Service) stopLinuxTUNSupervisor() {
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

type directLogWriter struct {
	onLog func(string)
}

func (w directLogWriter) Write(p []byte) (int, error) {
	if w.onLog != nil {
		for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				w.onLog(line)
			}
		}
	}
	return len(p), nil
}

type directSubprocessRun struct {
	process    *client.SingBoxProcess
	configPath string
	done       chan error
	cleaned    chan struct{}
}

func (r *directSubprocessRun) forward() {
	exitErr := <-r.process.Done()
	_ = os.Remove(r.configPath)
	close(r.cleaned)
	r.done <- exitErr
	close(r.done)
}

func (r *directSubprocessRun) Done() <-chan error { return r.done }

func (r *directSubprocessRun) ExitedCleanly() bool {
	select {
	case <-r.cleaned:
	default:
		return false
	}
	return r.process.ExitedCleanly()
}

func (r *directSubprocessRun) Stop(grace time.Duration) error {
	if err := r.process.Stop(grace); err != nil {
		return err
	}
	<-r.cleaned
	return nil
}

func runDirectSubprocess(ctx context.Context, singBoxPath string, stopOnStdinClose bool, onLog func(string), configJSON []byte) (connectcore.TunnelRun, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp("", "openrung-sing-box-*.json")
	if err != nil {
		return nil, err
	}
	configPath := tmp.Name()
	if _, err := tmp.Write(configJSON); err != nil {
		_ = tmp.Close()
		_ = os.Remove(configPath)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(configPath)
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(configPath)
		return nil, err
	}

	lw := directLogWriter{onLog: onLog}
	runner := client.SingBoxRunner{
		Path:             singBoxPath,
		Stdout:           lw,
		Stderr:           lw,
		StopOnStdinClose: stopOnStdinClose,
	}
	proc, err := runner.Start(configPath)
	if err != nil {
		_ = os.Remove(configPath)
		return nil, err
	}
	run := &directSubprocessRun{
		process:    proc,
		configPath: configPath,
		done:       make(chan error, 1),
		cleaned:    make(chan struct{}),
	}
	go run.forward()
	if err := ctx.Err(); err != nil {
		_ = run.Stop(2 * time.Second)
		return nil, err
	}
	return run, nil
}

// linuxTUNClient implements connectcore.TunnelRuntime by keeping one elevated
// tun-supervisor child alive (launched once via pkexec) and multiplexing TUN
// sing-box runs over its stdin/stdout JSON-lines pipe.
type linuxTUNClient struct {
	exePath string
	onLog   func(string)
	spawnFn func(exe string) (*exec.Cmd, error)

	nextID atomic.Uint64

	supMu    sync.Mutex
	closed   bool
	sup      *supervisorProc
	starting *supervisorAttempt
}

type supervisorAttempt struct {
	done chan struct{}
	sp   *supervisorProc
	err  error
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

func (c *linuxTUNClient) ensureSupervisor(ctx context.Context) error {
	_, err := c.getOrStartSupervisor(ctx)
	return err
}

func validateSupervisorExecutable(exe string) (string, error) {
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", fmt.Errorf("resolve executable for TUN supervisor: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat executable for TUN supervisor: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("TUN supervisor executable must be a regular file")
	}
	perm := info.Mode().Perm()
	if perm&0o002 != 0 {
		return "", errors.New("refusing to elevate world-writable executable")
	}
	if perm&0o020 != 0 && !isUserPrivateGroupFile(info) {
		return "", errors.New("refusing to elevate group-writable executable")
	}
	return resolved, nil
}

// isUserPrivateGroupFile reports whether info is owned by the current user and
// their matching private primary group (standard Ubuntu/Fedora umask 0002).
func isUserPrivateGroupFile(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) || st.Gid != uint32(os.Getegid()) {
		return false
	}
	u, err := user.Current()
	if err != nil {
		return false
	}
	g, err := user.LookupGroupId(strconv.FormatUint(uint64(st.Gid), 10))
	if err != nil {
		return false
	}
	return u.Username != "" && g.Name == u.Username
}

func defaultSpawnSupervisorCmd(exe string) (*exec.Cmd, error) {
	resolved, err := validateSupervisorExecutable(exe)
	if err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 {
		return exec.Command(resolved, "tun-supervisor"), nil
	}
	return exec.Command("pkexec", "--disable-internal-agent", resolved, "tun-supervisor"), nil
}

func (c *linuxTUNClient) getOrStartSupervisor(ctx context.Context) (*supervisorProc, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		c.supMu.Lock()
		if c.closed {
			c.supMu.Unlock()
			return nil, errors.New("TUN supervisor is closed")
		}
		if c.sup != nil && !c.sup.isDead() {
			sp := c.sup
			c.supMu.Unlock()
			return sp, nil
		}
		if c.sup != nil {
			stale := c.sup
			c.sup = nil
			c.supMu.Unlock()
			stale.close()
			continue
		}
		if c.starting != nil {
			attempt := c.starting
			c.supMu.Unlock()
			select {
			case <-attempt.done:
				if attempt.err != nil {
					return nil, attempt.err
				}
				if attempt.sp != nil && !attempt.sp.isDead() {
					return attempt.sp, nil
				}
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		attempt := &supervisorAttempt{done: make(chan struct{})}
		c.starting = attempt
		c.supMu.Unlock()

		go c.runSupervisorAttempt(attempt)

		select {
		case <-attempt.done:
			if attempt.err != nil {
				return nil, attempt.err
			}
			return attempt.sp, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *linuxTUNClient) runSupervisorAttempt(attempt *supervisorAttempt) {
	sp, err := c.startSupervisorProcess()

	c.supMu.Lock()
	c.starting = nil
	if err == nil && c.closed {
		err = errors.New("TUN supervisor is closed")
	}
	if err == nil {
		c.sup = sp
		attempt.sp = sp
	} else {
		attempt.err = err
	}
	c.supMu.Unlock()

	if err != nil && sp != nil {
		sp.close()
	}
	close(attempt.done)
}

func (c *linuxTUNClient) startSupervisorProcess() (*supervisorProc, error) {
	exe := c.exePath
	if exe == "" {
		resolved, err := singboxruntime.SelfPath()
		if err != nil {
			return nil, err
		}
		exe = resolved
	}

	spawn := c.spawnFn
	if spawn == nil {
		spawn = defaultSpawnSupervisorCmd
	}
	cmd, err := spawn(exe)
	if err != nil {
		return nil, err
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
	return sp, nil
}

func (c *linuxTUNClient) Close() {
	c.supMu.Lock()
	c.closed = true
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
	sp, err := c.getOrStartSupervisor(ctx)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id := c.nextID.Add(1)
	run := &linuxTUNRun{
		id:      id,
		sp:      sp,
		done:    make(chan error, 1),
		exited:  make(chan struct{}),
		stopped: make(chan struct{}),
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
	msg := strings.TrimSpace(stderr)
	if exitErr, ok := waitErr.(*exec.ExitError); ok {
		switch exitErr.ExitCode() {
		case 126:
			// pkexec exits 126 when the authentication dialog is dismissed or denied.
			return errors.New("TUN mode requires administrator authentication (cancelled or denied)")
		case 127:
			// pkexec exits 127 when pkexec cannot execute or no Polkit agent is available.
			if msg != "" {
				return fmt.Errorf("failed to start elevated TUN supervisor via pkexec (exit 127): %s", msg)
			}
			return errors.New("failed to start elevated TUN supervisor via pkexec: no authentication agent or executable unavailable (exit 127)")
		}
	}
	if msg != "" {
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

	once     sync.Once
	clean    atomic.Bool
	done     chan error
	exited   chan struct{}
	stopOnce sync.Once
	stopped  chan struct{}
	stopErr  error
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
	r.stopOnce.Do(func() {
		defer close(r.stopped)

		select {
		case <-r.exited:
			return
		default:
		}

		stopCh := make(chan error, 1)
		r.sp.mu.Lock()
		if r.sp.dead {
			deadErr := r.sp.deadErr
			r.sp.mu.Unlock()
			r.stopErr = deadErr
			return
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
			r.stopErr = err
			return
		}

		r.stopErr = <-stopCh
	})
	<-r.stopped
	<-r.exited
	return r.stopErr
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
	proc        *client.SingBoxProcess
	configPath  string
	fakeIPLock  *os.File
	fakeIPRun   string
	fakeIPBlock int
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
			effectiveConfig, lockFile, runStatePath, block, err := rewritePrivilegedFakeIPCache([]byte(cmd.Config))
			if err != nil {
				emit(supervisorEvent{Type: "start_error", ID: cmd.ID, Error: err.Error()})
				continue
			}

			tmp, err := os.CreateTemp("", "openrung-tun-*.json")
			if err != nil {
				if lockFile != nil {
					_ = lockFile.Close()
				}
				emit(supervisorEvent{Type: "start_error", ID: cmd.ID, Error: fmt.Sprintf("create tun config: %v", err)})
				continue
			}
			tmpPath := tmp.Name()
			if _, err := tmp.Write(effectiveConfig); err != nil {
				_ = tmp.Close()
				_ = os.Remove(tmpPath)
				if lockFile != nil {
					_ = lockFile.Close()
				}
				emit(supervisorEvent{Type: "start_error", ID: cmd.ID, Error: fmt.Sprintf("write tun config: %v", err)})
				continue
			}
			if err := tmp.Close(); err != nil {
				_ = os.Remove(tmpPath)
				if lockFile != nil {
					_ = lockFile.Close()
				}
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
				if lockFile != nil {
					_ = lockFile.Close()
				}
				emit(supervisorEvent{Type: "start_error", ID: cmd.ID, Error: err.Error()})
				continue
			}

			managed := &supervisorManagedRun{
				proc:        proc,
				configPath:  tmpPath,
				fakeIPLock:  lockFile,
				fakeIPRun:   runStatePath,
				fakeIPBlock: block,
			}
			runsMu.Lock()
			runs[cmd.ID] = managed
			runsMu.Unlock()

			emit(supervisorEvent{Type: "started", ID: cmd.ID})

			wg.Add(1)
			go func(id uint64, managed *supervisorManagedRun) {
				defer wg.Done()
				exitErr := <-managed.proc.Done()
				_ = os.Remove(managed.configPath)
				clean := managed.proc.ExitedCleanly()
				if clean && managed.fakeIPRun != "" {
					_ = writeFakeIPRunStateFile(managed.fakeIPRun, fakeIPRunState{Block: managed.fakeIPBlock, Clean: true})
				}
				if managed.fakeIPLock != nil {
					_ = managed.fakeIPLock.Close()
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
			}(cmd.ID, managed)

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

// fakeIPRunState mirrors connectcore's fakeip_state.go .run record so root
// desktop TUN runs and `sudo openrung-client --tun` share the same database,
// lock file, and clean-close block tracking inside /root/.openrung-dns.
type fakeIPRunState struct {
	Block int  `json:"block"`
	Clean bool `json:"clean"`
}

func rewritePrivilegedFakeIPCache(configJSON []byte) ([]byte, *os.File, string, int, error) {
	root, err := user.LookupId("0")
	if err != nil {
		return nil, nil, "", 0, fmt.Errorf("lookup root home for DNS cache: %w", err)
	}
	return rewritePrivilegedFakeIPCacheInHome(configJSON, root.HomeDir, uint32(os.Geteuid()))
}

func rewritePrivilegedFakeIPCacheInHome(configJSON []byte, homeDir string, ownerUID uint32) ([]byte, *os.File, string, int, error) {
	var cfg map[string]any
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, nil, "", 0, fmt.Errorf("parse sing-box config: %w", err)
	}
	exp, ok := cfg["experimental"].(map[string]any)
	if !ok {
		return configJSON, nil, "", 0, nil
	}
	cacheFile, ok := exp["cache_file"].(map[string]any)
	if !ok {
		return configJSON, nil, "", 0, nil
	}
	enabled, _ := cacheFile["enabled"].(bool)
	rawPath, _ := cacheFile["path"].(string)
	if !enabled || rawPath == "" {
		return configJSON, nil, "", 0, nil
	}

	homeInfo, err := os.Stat(homeDir)
	if err != nil {
		return nil, nil, "", 0, fmt.Errorf("stat protected home for DNS cache: %w", err)
	}
	if !homeInfo.IsDir() || homeInfo.Mode().Perm()&0o022 != 0 || !statOwnedByUID(homeInfo, ownerUID) {
		return nil, nil, "", 0, errors.New("DNS cache requires a protected root home")
	}

	cacheDir := filepath.Join(homeDir, ".openrung-dns")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, nil, "", 0, fmt.Errorf("prepare DNS cache directory: %w", err)
	}
	dirInfo, err := os.Stat(cacheDir)
	if err != nil {
		return nil, nil, "", 0, fmt.Errorf("stat DNS cache directory: %w", err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode().Perm()&0o077 != 0 || !statOwnedByUID(dirInfo, ownerUID) {
		return nil, nil, "", 0, errors.New("DNS cache directory is not private")
	}

	stateDir := filepath.Dir(rawPath)
	if resolved, err := filepath.EvalSymlinks(stateDir); err == nil {
		stateDir = resolved
	} else {
		stateDir = filepath.Clean(stateDir)
	}
	key := sha256.Sum256([]byte(stateDir))
	rootDBPath := filepath.Join(cacheDir, fmt.Sprintf("%x.db", key[:16]))
	lockPath := rootDBPath + ".lock"
	runPath := rootDBPath + ".run"

	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, nil, "", 0, fmt.Errorf("open VPN ownership lock: %w", err)
	}
	lockInfo, err := lockFile.Stat()
	if err != nil || !lockInfo.Mode().IsRegular() || !statOwnedByUID(lockInfo, ownerUID) {
		_ = lockFile.Close()
		return nil, nil, "", 0, errors.New("VPN ownership lock has unexpected file type or owner")
	}
	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lockFile.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, nil, "", 0, errors.New("another VPN connection is already using this installation; disconnect it first")
		}
		return nil, nil, "", 0, fmt.Errorf("acquire VPN ownership lock: %w", err)
	}

	block := parseFakeIPBlockFromConfig(cfg)
	prev, err := readFakeIPRunStateFile(runPath)
	if err == nil && prev.Clean {
		block = prev.Block
	} else {
		if err == nil {
			block = (prev.Block + 1) % fakeIPBlockCount
		}
		if rmErr := os.Remove(rootDBPath); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			_ = lockFile.Close()
			return nil, nil, "", 0, fmt.Errorf("reset stale DNS cache: %w", rmErr)
		}
	}
	if err := writeFakeIPRunStateFile(runPath, fakeIPRunState{Block: block, Clean: false}); err != nil {
		_ = lockFile.Close()
		return nil, nil, "", 0, fmt.Errorf("record DNS cache state: %w", err)
	}

	cacheFile["path"] = rootDBPath
	setFakeIPBlockInConfig(cfg, block)
	rewritten, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		_ = lockFile.Close()
		return nil, nil, "", 0, err
	}
	return rewritten, lockFile, runPath, block, nil
}

func fakeIPBlockRange(parent string, n int) string {
	prefix := netip.MustParsePrefix(parent)
	raw := prefix.Addr().As16()
	first := prefix.Bits()
	if prefix.Addr().Is4() {
		first += 96
	}
	for i := range fakeIPBlockBits {
		if n&(1<<(fakeIPBlockBits-1-i)) != 0 {
			bit := first + i
			raw[bit/8] |= 1 << (7 - bit%8)
		}
	}
	addr := netip.AddrFrom16(raw)
	if prefix.Addr().Is4() {
		addr = addr.Unmap()
	}
	return netip.PrefixFrom(addr, prefix.Bits()+fakeIPBlockBits).String()
}

func parseFakeIPBlockFromConfig(cfg map[string]any) int {
	dnsCfg, ok := cfg["dns"].(map[string]any)
	if !ok {
		return 0
	}
	servers, ok := dnsCfg["servers"].([]any)
	if !ok {
		return 0
	}
	for _, raw := range servers {
		srv, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := srv["type"].(string); typ == "fakeip" {
			inet4, _ := srv["inet4_range"].(string)
			for b := range fakeIPBlockCount {
				if fakeIPBlockRange(fakeIPv4Parent, b) == inet4 {
					return b
				}
			}
		}
	}
	return 0
}

func setFakeIPBlockInConfig(cfg map[string]any, block int) {
	dnsCfg, ok := cfg["dns"].(map[string]any)
	if !ok {
		return
	}
	servers, ok := dnsCfg["servers"].([]any)
	if !ok {
		return
	}
	for _, raw := range servers {
		srv, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := srv["type"].(string); typ == "fakeip" {
			srv["inet4_range"] = fakeIPBlockRange(fakeIPv4Parent, block)
			srv["inet6_range"] = fakeIPBlockRange(fakeIPv6Parent, block)
		}
	}
}

func readFakeIPRunStateFile(path string) (fakeIPRunState, error) {
	var state fakeIPRunState
	data, err := os.ReadFile(path)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, err
	}
	if state.Block < 0 || state.Block >= fakeIPBlockCount {
		return state, errors.New("fake-IP run state names no valid block")
	}
	return state, nil
}

func writeFakeIPRunStateFile(path string, state fakeIPRunState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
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
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func statOwnedByUID(info os.FileInfo, uid uint32) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uid
}
