// SPDX-License-Identifier: GPL-3.0-or-later

package engine

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"openrung/internal/relay"
	"openrung/internal/relayruntime"
)

func TestClientLimitsDefaultsAndOff(t *testing.T) {
	for _, tc := range []struct {
		tcp, udp         int
		wantTCP, wantUDP int
	}{
		{0, 0, relayruntime.DefaultClientMaxTCP, relayruntime.DefaultClientMaxUDPFlows},
		{20, 10, 20, 10},
		{-1, -1, 0, 0},
		{-1, 0, 0, relayruntime.DefaultClientMaxUDPFlows},
	} {
		got := Config{ClientMaxTCP: tc.tcp, ClientMaxUDPFlows: tc.udp}.clientLimits()
		if got.MaxTCP != tc.wantTCP || got.MaxUDPFlows != tc.wantUDP {
			t.Errorf("Config{%d, %d}.clientLimits() = %+v, want %d, %d", tc.tcp, tc.udp, got, tc.wantTCP, tc.wantUDP)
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
}

// With both caps off there is no gate and no per-client egress.
func TestDirectSessionWithoutLimitsLeavesEgressAlone(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	broker := &fakeBroker{leaseCapable: true}
	users := &egressUsers{recordingUsers: newRecordingUsers()}
	eng, _ := startSessionWithUsers(t, broker, Config{ClientMaxTCP: -1, ClientMaxUDPFlows: -1}, users)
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
}
