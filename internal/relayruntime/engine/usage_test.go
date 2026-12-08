// SPDX-License-Identifier: GPL-3.0-or-later

package engine

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"openrung/internal/relay"
	"openrung/internal/relayruntime"
)

// The tracker counts each per-client credential once however often it is
// seen, ignores the shared credential, and adds traffic as deltas so a
// restarted xray (whose counters start over) never loses or double counts.
func TestUsageTrackerAccumulates(t *testing.T) {
	start := time.Date(2026, 12, 8, 14, 40, 12, 0, time.UTC)
	u := newUsageTracker(start)
	u.sessionStarted(true)
	if u.report(start) != nil {
		t.Fatal("a tracker with no reading reported usage")
	}

	first, second := start.Add(time.Minute), start.Add(2*time.Minute)
	u.record(relayruntime.XrayUsage{Online: []string{"lease-a", "lease-b", "cred-20261208T140000Z"}, BytesUp: 100, BytesDown: 1000}, first)
	u.record(relayruntime.XrayUsage{Online: []string{"lease-b", "lease-c"}, BytesUp: 150, BytesDown: 1800}, second)
	got := u.report(second.Add(10 * time.Second))
	if *got.People != 3 || *got.OnlineNow != 2 || got.BytesUp != 150 || got.BytesDown != 1800 {
		t.Fatalf("report = %+v", *got)
	}
	if got.UptimeSeconds != 130 || got.ReadAgeSeconds != 10 {
		t.Fatalf("uptime = %ds, read age = %ds; want 130s, 10s", got.UptimeSeconds, got.ReadAgeSeconds)
	}
	// With no newer reading the report is the same one, only older: a
	// heartbeat sent later must not make it look fresher.
	if again := u.report(second.Add(40 * time.Minute)); again.ReadAgeSeconds != 2400 || again.UptimeSeconds != 2520 {
		t.Fatalf("40 minutes later: uptime = %ds, read age = %ds", again.UptimeSeconds, again.ReadAgeSeconds)
	}

	// A new xray: its counters restart, the totals carry on.
	u.sessionStarted(true)
	if got := u.report(second); *got.OnlineNow != 0 || *got.People != 3 {
		t.Fatalf("report after an xray restart = %+v", *got)
	}
	u.record(relayruntime.XrayUsage{Online: []string{"lease-a"}, BytesUp: 20, BytesDown: 300}, second)
	got = u.report(second)
	if *got.People != 3 || *got.OnlineNow != 1 || got.BytesUp != 170 || got.BytesDown != 2100 {
		t.Fatalf("report after an xray restart and a reading = %+v", *got)
	}

	// A counter that went backwards without sessionStarted is a restart too.
	u.record(relayruntime.XrayUsage{BytesUp: 5, BytesDown: 7}, second)
	got = u.report(second)
	if got.BytesUp != 175 || got.BytesDown != 2107 || *got.OnlineNow != 0 {
		t.Fatalf("report after a counter reset = %+v", *got)
	}
}

// Behind the connection observer or a WSS sidecar every client reaches xray
// from loopback, which xray's connected-credential map leaves out. The
// tracker then reports traffic only: no people count, never a zero.
func TestUsageTrackerOmitsPeopleWhenXrayCannotSeeClients(t *testing.T) {
	now := time.Date(2026, 12, 8, 14, 40, 12, 0, time.UTC)
	u := newUsageTracker(now)
	u.sessionStarted(false)
	u.record(relayruntime.XrayUsage{BytesUp: 100, BytesDown: 1000}, now)
	got := u.report(now)
	if got.People != nil || got.OnlineNow != nil {
		t.Fatalf("a relay that cannot count people reported people=%v online=%v", got.People, got.OnlineNow)
	}
	if got.BytesUp != 100 || got.BytesDown != 1000 {
		t.Fatalf("traffic = %d/%d", got.BytesUp, got.BytesDown)
	}
}

type scriptedUsageReader struct {
	mu       sync.Mutex
	readings []func() (relayruntime.XrayUsage, error)
	calls    int
	done     chan struct{}
}

func (r *scriptedUsageReader) Usage(context.Context) (relayruntime.XrayUsage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.calls >= len(r.readings) {
		return relayruntime.XrayUsage{}, errors.New("no more readings")
	}
	next := r.readings[r.calls]
	r.calls++
	if r.calls == len(r.readings) {
		close(r.done)
	}
	return next()
}

// poll keeps reading through failures, records the readings that succeed and
// logs a failure once when it starts and once when it clears.
func TestUsageTrackerPollLogsFailureTransitions(t *testing.T) {
	failed := func() (relayruntime.XrayUsage, error) { return relayruntime.XrayUsage{}, errors.New("boom") }
	reader := &scriptedUsageReader{done: make(chan struct{}), readings: []func() (relayruntime.XrayUsage, error){
		failed,
		failed,
		func() (relayruntime.XrayUsage, error) {
			return relayruntime.XrayUsage{Online: []string{"lease-a"}, BytesUp: 1, BytesDown: 2}, nil
		},
	}}
	var mu sync.Mutex
	var lines []string
	logf := func(format string, _ ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, format)
	}
	u := newUsageTracker(time.Now())
	u.sessionStarted(true)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		u.poll(ctx, reader, time.Millisecond, logf)
	}()
	select {
	case <-reader.done:
	case <-time.After(5 * time.Second):
		t.Fatal("poll never read every scripted reading")
	}
	// The last reading is recorded right after Usage returns.
	deadline := time.Now().Add(5 * time.Second)
	for u.report(time.Now()) == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-stopped

	got := u.report(time.Now())
	if got == nil || *got.People != 1 || got.BytesDown != 2 {
		t.Fatalf("report = %+v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) < 2 || !strings.Contains(lines[0], "unavailable") || !strings.Contains(lines[1], "available again") {
		t.Fatalf("log lines = %q", lines)
	}
	for _, line := range lines[:2] {
		if strings.Count(strings.Join(lines[:2], "\n"), line) != 1 {
			t.Fatalf("log line repeated: %q", lines)
		}
	}
}

// usageUsers is a management API stand-in that also has usage counters.
type usageUsers struct {
	*recordingUsers
	reading relayruntime.XrayUsage
}

func (u *usageUsers) Usage(context.Context) (relayruntime.XrayUsage, error) {
	return u.reading, nil
}

func startUsageSession(t *testing.T, broker *fakeBroker, users relayruntime.XrayUserManager, disable, observe bool) *Engine {
	t.Helper()
	ts := httptest.NewServer(broker.handler())
	t.Cleanup(ts.Close)
	eng := New(Config{
		BrokerURL:         ts.URL,
		Mode:              ModeDirect,
		Label:             "counting-relay",
		ListenPort:        freePort(t),
		Identity:          testIdentity,
		DisableXray:       true,
		DisableUsageStats: disable,
		// The observer owns the public port and forwards to xray on
		// loopback, as the volunteer desktop app runs it.
		ObserveConnections: observe,
		ConfigDir:          t.TempDir(),
	}, Events{})
	eng.cfg.HeartbeatInterval = 20 * time.Millisecond
	eng.usagePollEvery = 5 * time.Millisecond
	eng.newXrayUsers = func(Config, string) relayruntime.XrayUserManager { return users }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = eng.runDirectSession(ctx, &relayruntime.BrokerClient{BaseURL: ts.URL}, eng.cfg, "counting-relay", testIdentity, "127.0.0.1", directOnlyListenHost)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return eng
}

func (f *fakeBroker) heartbeatUsage() (int, *relay.UsageReport) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heartbeats, f.lastHeartbeat.Usage
}

// A session whose management API has usage counters reports them on its
// heartbeat; one with the counting turned off, or whose management API has
// none, sends no usage at all.
func TestDirectSessionReportsUsageOnHeartbeat(t *testing.T) {
	reading := relayruntime.XrayUsage{Online: []string{"lease-a", "lease-b", "cred-20261208T140000Z"}, BytesUp: 10, BytesDown: 90}

	broker := &fakeBroker{}
	startUsageSession(t, broker, &usageUsers{recordingUsers: newRecordingUsers(), reading: reading}, false, false)
	eventually(t, 5*time.Second, "a heartbeat carrying usage", func() bool {
		_, usage := broker.heartbeatUsage()
		return usage != nil
	})
	_, usage := broker.heartbeatUsage()
	if usage.People == nil || *usage.People != 2 || *usage.OnlineNow != 2 || usage.BytesUp != 10 || usage.BytesDown != 90 ||
		usage.UptimeSeconds < 0 || usage.ReadAgeSeconds < 0 || usage.ReadAgeSeconds > usage.UptimeSeconds {
		t.Fatalf("reported usage = %+v", *usage)
	}

	// Behind the connection observer the same xray reading (whatever its
	// connected list says) is reported as traffic only.
	observed := &fakeBroker{}
	startUsageSession(t, observed, &usageUsers{recordingUsers: newRecordingUsers(), reading: reading}, false, true)
	eventually(t, 5*time.Second, "an observed session's heartbeat carrying usage", func() bool {
		_, usage := observed.heartbeatUsage()
		return usage != nil
	})
	if _, usage := observed.heartbeatUsage(); usage.People != nil || usage.OnlineNow != nil || usage.BytesDown != 90 {
		t.Fatalf("an observed session reported people=%v online=%v down=%d", usage.People, usage.OnlineNow, usage.BytesDown)
	}

	for name, start := range map[string]func(*fakeBroker){
		"counting off": func(b *fakeBroker) {
			startUsageSession(t, b, &usageUsers{recordingUsers: newRecordingUsers(), reading: reading}, true, false)
		},
		"no counters": func(b *fakeBroker) { startUsageSession(t, b, newRecordingUsers(), false, false) },
	} {
		quiet := &fakeBroker{}
		start(quiet)
		eventually(t, 5*time.Second, name+": heartbeats", func() bool {
			beats, _ := quiet.heartbeatUsage()
			return beats >= 3
		})
		if _, usage := quiet.heartbeatUsage(); usage != nil {
			t.Fatalf("%s: a heartbeat carried usage %+v", name, *usage)
		}
	}
}
