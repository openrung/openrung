// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"openrung/internal/relay"
	"openrung/internal/relayruntime/engine"
)

// The dashboard is the operator's view of a running relay: `relay -dashboard`
// in the same container (or on the same host) reads the status file the relay
// keeps and redraws it every second. It only reads that file, so closing it
// never touches the relay.
//
// The screen is drawn with plain escape sequences rather than a terminal UI
// library: those query the terminal as soon as they are linked in, which the
// relay itself, the same binary, must never do on start.

const (
	dashboardRefresh  = time.Second
	dashboardMaxWidth = 76
	dashboardLabelCol = 18
)

// figlet "small", the same mark the client's terminal UI carries.
var dashboardArt = []string{
	`  ___  ___ ___ _  _ ___ _   _ _  _  ___ `,
	` / _ \| _ \ __| \| | _ \ | | | \| |/ __|`,
	`| (_) |  _/ _|| .` + "`" + ` |   / |_| | .` + "`" + ` | (_ |`,
	` \___/|_| |___|_|\_|_|_\\___/|_|\_|\___|`,
}

// palette styles the dashboard's text; the zero value leaves it plain.
type palette struct{ color bool }

func (p palette) sgr(code, text string) string {
	if !p.color || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (p palette) green(text string) string { return p.sgr("32", text) }
func (p palette) dim(text string) string   { return p.sgr("2", text) }
func (p palette) bold(text string) string  { return p.sgr("1", text) }
func (p palette) warn(text string) string  { return p.sgr("33", text) }
func (p palette) plain(text string) string { return text }

// runDashboard shows the dashboard until the operator quits. Without a
// terminal it prints the same screen once, so scripts and `docker exec`
// without -t still get the numbers.
func runDashboard(path string) int {
	in, out := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	if !term.IsTerminal(in) || !term.IsTerminal(out) {
		status, err := readStatusFile(path)
		fmt.Println(renderDashboard(status, err, time.Now(), dashboardMaxWidth, palette{}))
		if err != nil {
			return 1
		}
		return 0
	}
	// Raw mode delivers each key as it is pressed, Ctrl-C included.
	saved, err := term.MakeRaw(in)
	if err != nil {
		fmt.Fprintln(os.Stderr, "relay dashboard:", err)
		return 1
	}
	fmt.Print("\x1b[?1049h\x1b[?25l") // alternate screen, cursor hidden
	defer func() {
		fmt.Print("\x1b[?25h\x1b[?1049l")
		_ = term.Restore(in, saved)
	}()

	keys := make(chan byte)
	go func() {
		defer close(keys)
		buf := make([]byte, 1)
		for {
			if n, err := os.Stdin.Read(buf); err != nil || n == 0 {
				return
			}
			keys <- buf[0]
		}
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	ticker := time.NewTicker(dashboardRefresh)
	defer ticker.Stop()
	colors := palette{color: os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"}
	for {
		width, _, _ := term.GetSize(out)
		status, err := readStatusFile(path)
		frame := renderDashboard(status, err, time.Now(), width, colors) +
			"\n\n" + colors.dim("  q quit · the relay keeps running")
		// Home, then each line cleared to its end, then the rest of the
		// screen: a redraw never leaves part of the previous frame behind.
		fmt.Print("\x1b[H" + strings.ReplaceAll(frame, "\n", "\x1b[K\r\n") + "\x1b[K\x1b[J")
		select {
		case key, ok := <-keys:
			if !ok || key == 'q' || key == 'Q' || key == 0x03 {
				return 0
			}
		case <-signals:
			return 0
		case <-ticker.C:
		}
	}
}

// renderDashboard draws one frame. err is the status file's read error; a
// missing or stale file means there is no running relay to describe.
func renderDashboard(s relayStatus, err error, now time.Time, width int, p palette) string {
	if width <= 0 || width > dashboardMaxWidth {
		width = dashboardMaxWidth
	}
	var b strings.Builder
	if width >= len(dashboardArt[0])+2 {
		for _, line := range dashboardArt {
			b.WriteString("  " + p.green(line) + "\n")
		}
		b.WriteString("\n")
	}
	if err != nil || now.Sub(s.WrittenAt) > statusStaleAfter {
		b.WriteString("  " + p.warn("○ no running relay found") + "\n\n")
		reason := "its status has not been updated since " + s.WrittenAt.UTC().Format("2 Jan 15:04 UTC")
		switch {
		case errors.Is(err, fs.ErrNotExist):
			reason = "it has not written its status yet"
		case err != nil:
			reason = err.Error()
		}
		b.WriteString(wrapIndented("The relay is stopped or still starting: "+reason+".", width, p.plain))
		return b.String()
	}

	name := s.Label
	if name == "" {
		name = "relay"
	}
	b.WriteString("  " + p.bold(name) + "  " + dashboardState(s, p) + "\n")
	if note := dashboardStateNote(s); note != "" {
		b.WriteString(wrapIndented(note, width, p.plain))
		b.WriteString("\n")
	}
	b.WriteString("  " + p.dim(strings.Repeat("─", max(width-4, 0))) + "\n")

	row := func(label, value string) {
		b.WriteString("  " + p.green(fmt.Sprintf("%-*s", dashboardLabelCol, label)) + value + "\n")
	}
	up, down := s.traffic()
	if s.Usage != nil && s.Usage.People != nil {
		row("People helped", p.bold("about "+groupDigits(*s.Usage.People)))
		row("Connected now", groupDigits(derefInt(s.Usage.OnlineNow)))
	} else if s.TotalConnections > 0 || s.ActiveConnections > 0 {
		row("Connections", p.bold(groupDigits(int64(s.TotalConnections)))+" served, "+groupDigits(s.ActiveConnections)+" open now")
	}
	row("Data carried", p.bold(formatBytes(up+down))+p.dim("  ("+formatBytes(down)+" to people, "+formatBytes(up)+" from them)"))
	if len(s.Rates) > 0 {
		last := s.Rates[len(s.Rates)-1]
		row("Speed", formatRate(last.Up+last.Down)+"  "+p.green(sparkline(s.Rates, width-4-dashboardLabelCol-14)))
	} else {
		row("Speed", p.dim("measuring…"))
	}
	row("Running for", formatDuration(now.Sub(s.StartedAt)))
	b.WriteString("\n")
	if s.PublicHost != "" && s.PublicPort > 0 {
		row("Address", net.JoinHostPort(s.PublicHost, strconv.Itoa(s.PublicPort)))
	}
	if s.AccessHost != "" {
		row("Access address", s.AccessHost)
	}
	if s.Transport == relay.TransportTunnel {
		row("Connection", "through the relay hub (this host is behind NAT)")
	}
	if s.RelayID != "" {
		row("Relay ID", s.RelayID)
	}
	row("Version", strings.TrimPrefix(s.Version, "relay/"))
	b.WriteString("\n")
	b.WriteString(wrapIndented("Counted since the relay last started; the numbers start over when it restarts or updates.", width, p.dim))
	return strings.TrimRight(b.String(), "\n")
}

func dashboardState(s relayStatus, p palette) string {
	switch {
	case s.Phase == engine.PhaseOnline:
		return p.green("● online")
	case portClosed(s):
		return p.warn("○ port closed")
	case s.Phase == engine.PhaseRetrying:
		return p.warn("○ retrying")
	default:
		return p.dim("○ " + string(s.Phase))
	}
}

func dashboardStateNote(s relayStatus) string {
	switch {
	case s.Phase == engine.PhaseOnline:
		return ""
	case portClosed(s):
		port := "its relay port"
		if s.PublicPort > 0 {
			port = "TCP " + strconv.Itoa(s.PublicPort)
		}
		return "The broker cannot connect to this server on " + port + ", so nobody is sent here yet. Open that port in your provider's firewall; the relay retries by itself."
	case s.LastError != "":
		return "Last error: " + s.LastError
	}
	return ""
}

// portClosed reports the broker's refusal of an unreachable endpoint, which
// the relay carries verbatim in its last error.
func portClosed(s relayStatus) bool {
	return s.Phase != engine.PhaseOnline && strings.Contains(s.LastError, "public endpoint unreachable")
}

func derefInt(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

// wrapIndented word-wraps text to width with the dashboard's two-space margin,
// styling each line on its own so no line is padded.
func wrapIndented(text string, width int, style func(string) string) string {
	var b strings.Builder
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && utf8.RuneCountInString(line)+1+utf8.RuneCountInString(word) > width-4 {
			b.WriteString("  " + style(line) + "\n")
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	b.WriteString("  " + style(line) + "\n")
	return b.String()
}

func groupDigits(n int64) string {
	digits := strconv.FormatInt(n, 10)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return digits
}

func formatBytes(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	value, unit := float64(n), 0
	for value >= 1000 && unit < len(units)-1 {
		value /= 1000
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return trimFloat(value) + " " + units[unit]
}

// formatRate prints a speed given in bytes per second as bits per second.
func formatRate(bytesPerSecond int64) string {
	units := []string{"bit/s", "kbit/s", "Mbit/s", "Gbit/s"}
	value, unit := float64(bytesPerSecond)*8, 0
	for value >= 1000 && unit < len(units)-1 {
		value /= 1000
		unit++
	}
	return trimFloat(value) + " " + units[unit]
}

// trimFloat keeps three significant digits or so: 1.23, 12.3, 123.
func trimFloat(v float64) string {
	switch {
	case v >= 100:
		return strconv.FormatFloat(v, 'f', 0, 64)
	case v >= 10:
		return strconv.FormatFloat(v, 'f', 1, 64)
	default:
		return strconv.FormatFloat(v, 'f', 2, 64)
	}
}

func formatDuration(d time.Duration) string {
	minutes := int64(max(d, 0) / time.Minute)
	days, hours, mins := minutes/(24*60), minutes/60%24, minutes%60
	switch {
	case days > 0:
		return fmt.Sprintf("%d d %d h", days, hours)
	case hours > 0:
		return fmt.Sprintf("%d h %d min", hours, mins)
	case mins > 0:
		return fmt.Sprintf("%d min", mins)
	default:
		return "under a minute"
	}
}

// sparkline draws the newest samples that fit in width cells, scaled to the
// largest of them.
func sparkline(rates []rateSample, width int) string {
	blocks := []rune("▁▂▃▄▅▆▇█")
	if width < 1 {
		return ""
	}
	if len(rates) > width {
		rates = rates[len(rates)-width:]
	}
	var peak int64
	for _, r := range rates {
		peak = max(peak, r.Up+r.Down)
	}
	out := make([]rune, len(rates))
	for i, r := range rates {
		level := 0
		if peak > 0 {
			level = int((r.Up + r.Down) * int64(len(blocks)-1) / peak)
		}
		out[i] = blocks[level]
	}
	return string(out)
}
