// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/charmbracelet/lipgloss"

	"openrung/internal/relay"
	"openrung/internal/relayruntime/engine"
)

func TestStatusWriterSamplesSpeedPerReading(t *testing.T) {
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	usage := &relay.UsageReport{}
	w := &statusWriter{
		startedAt: start,
		status:    func() engine.Status { return engine.Status{Phase: engine.PhaseOnline} },
		usage:     func() *relay.UsageReport { return usage },
	}
	// The same one-minute reading seen by several five-second writes is one
	// sample, not several.
	for i, step := range []struct {
		at       time.Duration
		age      int64
		up, down int64
	}{
		{at: 5 * time.Second, age: 2, up: 0, down: 0},
		{at: 10 * time.Second, age: 7, up: 0, down: 0},
		{at: 65 * time.Second, age: 2, up: 600, down: 6000},
		{at: 70 * time.Second, age: 7, up: 600, down: 6000},
		{at: 125 * time.Second, age: 2, up: 1200, down: 6000},
		// A total that fell (xray restarted under a new engine source) moves
		// the baseline without a sample.
		{at: 185 * time.Second, age: 2, up: 10, down: 10},
	} {
		usage = &relay.UsageReport{ReadAgeSeconds: step.age, BytesUp: step.up, BytesDown: step.down}
		got := w.snapshot(start.Add(step.at))
		if i == 3 && len(got.Rates) != 1 {
			t.Fatalf("after one new reading: %d samples, want 1", len(got.Rates))
		}
	}
	want := []rateSample{{Up: 10, Down: 100}, {Up: 10, Down: 0}}
	if len(w.rates) != len(want) || w.rates[0] != want[0] || w.rates[1] != want[1] {
		t.Fatalf("rates = %+v, want %+v", w.rates, want)
	}
}

// A default relay has no xray reading for its first minute, only the engine's
// zeros. Neither those zeros nor the jump to xray's first total is a speed.
func TestStatusWriterWaitsForRealReadings(t *testing.T) {
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var usage *relay.UsageReport
	w := &statusWriter{
		startedAt: start,
		status:    func() engine.Status { return engine.Status{Phase: engine.PhaseRegistering} },
		usage:     func() *relay.UsageReport { return usage },
	}
	for at := time.Duration(0); at <= 60*time.Second; at += 5 * time.Second {
		if got := w.snapshot(start.Add(at)); len(got.Rates) != 0 {
			t.Fatalf("at %v, before any reading: rates = %+v", at, got.Rates)
		}
	}
	// xray's first reading: a minute of traffic, seen two seconds later.
	usage = &relay.UsageReport{ReadAgeSeconds: 2, BytesDown: 6000}
	if got := w.snapshot(start.Add(62 * time.Second)); len(got.Rates) != 0 {
		t.Fatalf("first xray reading: rates = %+v, want none", got.Rates)
	}
	usage = &relay.UsageReport{ReadAgeSeconds: 2, BytesDown: 12000}
	got := w.snapshot(start.Add(122 * time.Second))
	if len(got.Rates) != 1 || got.Rates[0] != (rateSample{Down: 100}) {
		t.Fatalf("second xray reading: rates = %+v, want one sample of 100 B/s down", got.Rates)
	}
}

// A relay nobody has used yet has a speed, and it is zero.
func TestStatusWriterMeasuresAnIdleRelay(t *testing.T) {
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	w := &statusWriter{
		startedAt: start,
		status:    func() engine.Status { return engine.Status{Phase: engine.PhaseOnline} },
		usage:     func() *relay.UsageReport { return &relay.UsageReport{} },
	}
	if got := w.snapshot(start.Add(60 * time.Second)); len(got.Rates) != 0 {
		t.Fatalf("first xray reading: rates = %+v, want none", got.Rates)
	}
	got := w.snapshot(start.Add(120 * time.Second))
	if len(got.Rates) != 1 || got.Rates[0] != (rateSample{}) {
		t.Fatalf("second xray reading of an idle relay: rates = %+v, want one sample of zero", got.Rates)
	}
}

// Before the first registration the engine reports no endpoint; the screen
// shows the configured one, and a direct relay's alone.
func TestStatusWriterShowsConfiguredEndpointUntilRegistered(t *testing.T) {
	direct := engine.Config{Mode: engine.ModeDirect, PublicHost: "203.0.113.7", PublicPort: 443}
	got := newStatusWriter("", "relay/test", direct, engine.New(direct, engine.Events{})).snapshot(time.Now())
	if got.PublicHost != "203.0.113.7" || got.PublicPort != 443 {
		t.Fatalf("unregistered direct relay shows %s:%d", got.PublicHost, got.PublicPort)
	}
	tunnel := engine.Config{Mode: engine.ModeTunnel, HubAddr: "hub.example:9443", PublicPort: 443}
	if got := newStatusWriter("", "relay/test", tunnel, engine.New(tunnel, engine.Events{})).snapshot(time.Now()); got.PublicPort != 0 {
		t.Fatalf("tunnel relay shows its own port %d before the hub gives one", got.PublicPort)
	}
}

func TestStatusFileRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	if _, err := readStatusFile(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file: err = %v, want not-exist", err)
	}
	people := int64(3)
	in := relayStatus{Version: "relay/1.2.3", Phase: engine.PhaseOnline, Label: "calm-otter", Usage: &relay.UsageReport{People: &people, BytesDown: 9}}
	if err := writeStatusFile(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := readStatusFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if out.Label != in.Label || out.Usage == nil || *out.Usage.People != 3 || out.Usage.BytesDown != 9 {
		t.Fatalf("round trip = %+v", out)
	}
	if leftovers, _ := filepath.Glob(path + ".*"); len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

// The status file's text reaches a terminal in raw mode, and the last error
// quotes the broker: nothing in it may act on the terminal.
func TestStatusTextCannotDriveTheTerminal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	payload := "\x1b]0;owned\x07\x1b[2J\x1b[H\u009b31m\r\n\u202egnp.exe\x00"
	now := time.Now()
	in := relayStatus{
		Version: "relay/1" + payload, WrittenAt: now, StartedAt: now,
		Phase: engine.Phase("retrying" + payload), Transport: payload, RelayID: "relay_1" + payload,
		Label: "calm-otter" + payload, PublicHost: "203.0.113.7" + payload, PublicPort: 443,
		AccessHost: "2001:db8::5" + payload, LastError: "broker said: " + payload,
	}
	if err := writeStatusFile(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := readStatusFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []palette{{}, {color: true}} {
		frame := renderDashboard(out, nil, now, 80, p)
		// The frame's own color sequences are the only escapes allowed.
		frame = regexp.MustCompile(`\x1b\[[0-9]*m`).ReplaceAllString(frame, "")
		for _, r := range frame {
			if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
				t.Fatalf("frame carries %U:\n%q", r, frame)
			}
		}
		if !strings.Contains(frame, "calm-otter") || !strings.Contains(frame, "Last error: broker said: ") {
			t.Fatalf("the readable text was lost:\n%s", frame)
		}
	}
}

func TestRenderDashboard(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	people, online := int64(1234), int64(17)
	online_ := relayStatus{
		Version:    "relay/0.9.0",
		WrittenAt:  now.Add(-3 * time.Second),
		StartedAt:  now.Add(-(51*time.Hour + 20*time.Minute)),
		Phase:      engine.PhaseOnline,
		Transport:  relay.TransportDirect,
		RelayID:    "relay_0123abcd",
		Label:      "calm-otter",
		PublicHost: "203.0.113.7",
		PublicPort: 443,
		AccessHost: "2001:db8::5",
		Usage:      &relay.UsageReport{People: &people, OnlineNow: &online, BytesUp: 1_500_000_000, BytesDown: 16_100_000_000},
		Rates:      []rateSample{{Up: 1000, Down: 9000}, {Up: 50_000, Down: 450_000}},
	}
	got := renderDashboard(online_, nil, now, 80, palette{})
	for _, want := range []string{
		"calm-otter  ● online",
		"People helped     about 1,234",
		"Connected now     17",
		"Data carried      17.6 GB  (16.1 GB to people, 1.50 GB from them)",
		"Speed             4.00 Mbit/s  ▁█",
		"Running for       2 d 3 h",
		"Address           203.0.113.7:443",
		"Access address    2001:db8::5",
		"Relay ID          relay_0123abcd",
		"Version           0.9.0",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("dashboard lacks %q:\n%s", want, got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if n := len([]rune(line)); n > dashboardMaxWidth {
			t.Errorf("line is %d columns wide: %q", n, line)
		}
	}

	// Behind the connection observer xray cannot tell people apart; the
	// engine's connection counters stand in.
	observed := online_
	observed.Usage = &relay.UsageReport{BytesUp: 10, BytesDown: 20}
	observed.TotalConnections, observed.ActiveConnections = 40, 2
	got = renderDashboard(observed, nil, now, 80, palette{})
	if strings.Contains(got, "People helped") || !strings.Contains(got, "Connections       40 served, 2 open now") {
		t.Errorf("observed relay:\n%s", got)
	}

	closed := online_
	closed.Phase = engine.PhaseRetrying
	closed.LastError = "register relay: broker returned 422: public endpoint unreachable"
	got = renderDashboard(closed, nil, now, 80, palette{})
	if !strings.Contains(got, "○ port closed") || !strings.Contains(got, "TCP 443") {
		t.Errorf("closed port:\n%s", got)
	}

	closed.PublicHost, closed.PublicPort = "", 0
	if got = renderDashboard(closed, nil, now, 80, palette{}); strings.Contains(got, "TCP 0") || strings.Contains(got, "Address") {
		t.Errorf("closed port without a known endpoint:\n%s", got)
	}

	stale := online_
	stale.WrittenAt = now.Add(-10 * time.Minute)
	for name, frame := range map[string]string{
		"stale":   renderDashboard(stale, nil, now, 80, palette{}),
		"missing": renderDashboard(relayStatus{}, fs.ErrNotExist, now, 80, palette{}),
	} {
		if !strings.Contains(frame, "no running relay found") || strings.Contains(frame, "People helped") {
			t.Errorf("%s status:\n%s", name, frame)
		}
	}

	// Color only wraps the text: stripped of its escape sequences a colored
	// frame is the plain one.
	colored := renderDashboard(online_, nil, now, 80, palette{color: true})
	if !strings.Contains(colored, "\x1b[32m") || regexp.MustCompile(`\x1b\[[0-9]*m`).ReplaceAllString(colored, "") != renderDashboard(online_, nil, now, 80, palette{}) {
		t.Errorf("colored frame differs from the plain one beyond its escape sequences:\n%q", colored)
	}

	// A pane shrunk to almost nothing still draws.
	for width := 1; width <= 4; width++ {
		if got := renderDashboard(online_, nil, now, width, palette{}); !strings.Contains(got, "Data carried") {
			t.Errorf("width %d: dashboard lost its rows:\n%s", width, got)
		}
	}

	// A terminal too narrow for the mark drops it rather than wrapping it.
	if narrow := renderDashboard(online_, nil, now, 40, palette{}); strings.Contains(narrow, "___") {
		t.Errorf("narrow dashboard kept the mark:\n%s", narrow)
	}
}

// The name's width limit is what keeps its line, with the longest state behind
// it, inside an 80-column terminal, whichever characters the name uses.
func TestWidestRelayNameFitsTheTerminal(t *testing.T) {
	for _, name := range []string{strings.Repeat("a", relay.MaxLabelWidth), strings.Repeat("中", relay.MaxLabelWidth/2) + "a"} {
		if _, err := relay.NormalizeLabel(name); err != nil {
			t.Fatalf("NormalizeLabel(%q): %v", name, err)
		}
		now := time.Now()
		status := relayStatus{WrittenAt: now, StartedAt: now, Phase: engine.PhaseRetrying, Label: name, LastError: "public endpoint unreachable"}
		got := renderDashboard(status, nil, now, 80, palette{})
		if !strings.Contains(got, name+"  ○ port closed") {
			t.Errorf("dashboard lacks the name %q and its state:\n%s", name, got)
		}
		for _, line := range strings.Split(got, "\n") {
			if width := lipgloss.Width(line); width > 80 {
				t.Errorf("line is %d columns wide: %q", width, line)
			}
		}
	}
}

func TestDashboardFormatting(t *testing.T) {
	for in, want := range map[int64]string{0: "0 B", 999: "999 B", 1500: "1.50 KB", 28_000_000: "28.0 MB", 123_400_000_000: "123 GB"} {
		if got := formatBytes(in); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[time.Duration]string{20 * time.Second: "under a minute", 5 * time.Minute: "5 min", 90 * time.Minute: "1 h 30 min", 49 * time.Hour: "2 d 1 h"} {
		if got := formatDuration(in); got != want {
			t.Errorf("formatDuration(%v) = %q, want %q", in, got, want)
		}
	}
	if got := sparkline([]rateSample{{}, {Up: 1}, {Down: 2}, {Up: 4}}, 3); got != "▂▄█" {
		t.Errorf("sparkline = %q", got)
	}
}
