// SPDX-License-Identifier: GPL-3.0-or-later

package engine

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"openrung/internal/relay"
	"openrung/internal/relayruntime"
)

func TestClientLimitsDefaultsAndOff(t *testing.T) {
	defaults := relayruntime.ClientLimits{
		MaxTCP:       relayruntime.DefaultClientMaxTCP,
		NewDestRate:  relayruntime.DefaultClientNewDestRate,
		NewDestBurst: relayruntime.DefaultClientNewDestBurst,
	}
	for _, tc := range []struct {
		tcp, rate, burst int
		want             relayruntime.ClientLimits
	}{
		{0, 0, 0, defaults},
		{20, 5, 50, relayruntime.ClientLimits{MaxTCP: 20, NewDestRate: 5, NewDestBurst: 50}},
		{20, 5, 0, relayruntime.ClientLimits{MaxTCP: 20, NewDestRate: 5, NewDestBurst: defaults.NewDestBurst}},
		{-1, -1, 0, relayruntime.ClientLimits{}},
		{-1, -1, 50, relayruntime.ClientLimits{}},
		{-1, 0, 0, relayruntime.ClientLimits{NewDestRate: defaults.NewDestRate, NewDestBurst: defaults.NewDestBurst}},
	} {
		got := Config{ClientMaxTCP: tc.tcp, ClientNewDestRate: tc.rate, ClientNewDestBurst: tc.burst}.clientLimits()
		if got != tc.want {
			t.Errorf("Config{%d, %d, %d}.clientLimits() = %+v, want %+v", tc.tcp, tc.rate, tc.burst, got, tc.want)
		}
	}
}

// egressUsers is recordingUsers plus the per-client egress calls, all in one
// ordered log.
type egressUsers struct {
	*recordingUsers
	mu    sync.Mutex
	calls []string
	gate  relayruntime.EgressGateEndpoint
}

func (e *egressUsers) log(call string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, call)
}

func (e *egressUsers) AddUser(ctx context.Context, credential relayruntime.Credential) error {
	e.log("add " + credential.Email)
	return e.recordingUsers.AddUser(ctx, credential)
}

func (e *egressUsers) RemoveUser(ctx context.Context, email string) error {
	e.log("remove " + email)
	return e.recordingUsers.RemoveUser(ctx, email)
}

func (e *egressUsers) AddClientEgress(_ context.Context, email string, gate relayruntime.EgressGateEndpoint) error {
	e.mu.Lock()
	e.gate = gate
	e.mu.Unlock()
	e.log("egress " + email)
	return nil
}

func (e *egressUsers) RemoveClientEgress(_ context.Context, email string) error {
	e.log("unegress " + email)
	return nil
}

func (e *egressUsers) snapshot() ([]string, relayruntime.EgressGateEndpoint) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...), e.gate
}

func startSessionWithUsers(t *testing.T, broker *fakeBroker, cfg Config, users relayruntime.XrayUserManager) (*Engine, context.CancelFunc) {
	t.Helper()
	ts := httptest.NewServer(broker.handler())
	t.Cleanup(ts.Close)
	cfg.BrokerURL, cfg.Mode, cfg.Label = ts.URL, ModeDirect, "limited-relay"
	cfg.ListenPort, cfg.Identity, cfg.DisableXray, cfg.ConfigDir = freePort(t), testIdentity, true, t.TempDir()
	eng := New(cfg, Events{})
	eng.cfg.HeartbeatInterval = 50 * time.Millisecond
	eng.newXrayUsers = func(Config, string) relayruntime.XrayUserManager { return users }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = eng.runDirectSession(ctx, &relayruntime.BrokerClient{BaseURL: ts.URL}, eng.cfg, "limited-relay", testIdentity, "127.0.0.1", directOnlyListenHost)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return eng, cancel
}

// A lease's egress goes in before its user and comes out after it; rotation's
// own credentials never get one.
func TestDirectSessionGatesLeaseEgress(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := &egressUsers{recordingUsers: newRecordingUsers()}
	eng, cancel := startSessionWithUsers(t, broker, Config{}, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	revision := broker.setLeases(leaseEntry("ffff", "11111111-2222-4333-8444-555555555556", time.Hour))
	eventually(t, 3*time.Second, "installed", func() bool {
		acked, ok := broker.lastAcked()
		return ok && acked == revision
	})
	cancel()
	eventually(t, 3*time.Second, "lease removed at stop", func() bool { return len(users.leaseEmails()) == 0 })

	calls, gate := users.snapshot()
	lease := relay.LeaseEmailPrefix + "ffff"
	index := func(call string) int {
		for i, c := range calls {
			if c == call {
				return i
			}
		}
		return -1
	}
	egress, add, remove, unegress := index("egress "+lease), index("add "+lease), index("remove "+lease), index("unegress "+lease)
	if egress < 0 || add < 0 || remove < 0 || unegress < 0 || !(egress < add && add < remove && remove < unegress) {
		t.Fatalf("lease calls out of order: %q", calls)
	}
	for _, call := range calls {
		if strings.HasPrefix(call, "egress ") && call != "egress "+lease {
			t.Fatalf("a non-lease credential got a gated egress: %q", calls)
		}
	}
	if gate.Addr == "" || gate.Secret == "" {
		t.Fatalf("lease egress got no gate endpoint: %+v", gate)
	}
	// The session's xray drops what no rule routes, so a lease without its
	// egress cannot leave directly.
	if first := firstOutbound(t, eng); first != "blackhole" {
		t.Fatalf("default outbound of a gated session = %q, want blackhole", first)
	}
}

// firstOutbound returns the protocol of the default outbound in the xray
// config the session wrote.
func firstOutbound(t *testing.T, eng *Engine) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(eng.cfg.ConfigDir, "openrung-volunteer-xray.json"))
	if err != nil {
		t.Fatalf("read xray config: %v", err)
	}
	var cfg struct {
		Outbounds []struct {
			Protocol string `json:"protocol"`
		} `json:"outbounds"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil || len(cfg.Outbounds) == 0 {
		t.Fatalf("xray config outbounds: %v", err)
	}
	return cfg.Outbounds[0].Protocol
}

// With both limits off there is no gate and no per-client egress.
func TestDirectSessionWithoutLimitsLeavesEgressAlone(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := &egressUsers{recordingUsers: newRecordingUsers()}
	eng, _ := startSessionWithUsers(t, broker, Config{ClientMaxTCP: -1, ClientNewDestRate: -1}, users)
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	revision := broker.setLeases(leaseEntry("ffff", "11111111-2222-4333-8444-555555555556", time.Hour))
	eventually(t, 3*time.Second, "installed", func() bool {
		acked, ok := broker.lastAcked()
		return ok && acked == revision
	})
	calls, _ := users.snapshot()
	for _, call := range calls {
		if strings.HasPrefix(call, "egress ") {
			t.Fatalf("limits off but a lease got a gated egress: %q", calls)
		}
	}
	if first := firstOutbound(t, eng); first != "freedom" {
		t.Fatalf("default outbound of an ungated session = %q, want freedom", first)
	}
}
