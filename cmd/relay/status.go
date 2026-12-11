// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"openrung/internal/relay"
	"openrung/internal/relayruntime/engine"
)

const (
	// statusWriteInterval is how often the running relay rewrites its status
	// file; a phase change rewrites it at once.
	statusWriteInterval = 5 * time.Second
	// statusStaleAfter is how old the file may be before the dashboard says
	// the relay is not running.
	statusStaleAfter = 6 * statusWriteInterval
	// rateSampleMinGap is the shortest stretch one speed sample covers. xray's
	// counters are read once a minute, so each reading yields one sample; the
	// observer's live counters are sampled at this gap.
	rateSampleMinGap = 30 * time.Second
	// rateHistory is how many speed samples the file keeps (about an hour of
	// one-minute readings).
	rateHistory = 60
)

// relayStatus is the status file: what the running relay knows about itself,
// for `relay -dashboard` to show the operator. It stays on the relay host and
// holds nothing the relay's own log does not already print, and nothing about
// individual clients.
type relayStatus struct {
	Version   string    `json:"version"`
	WrittenAt time.Time `json:"written_at"`
	StartedAt time.Time `json:"started_at"`

	Phase      engine.Phase `json:"phase"`
	Transport  string       `json:"transport,omitempty"`
	RelayID    string       `json:"relay_id,omitempty"`
	Label      string       `json:"label,omitempty"`
	PublicHost string       `json:"public_host,omitempty"`
	PublicPort int          `json:"public_port,omitempty"`
	AccessHost string       `json:"access_host,omitempty"`
	LastError  string       `json:"last_error,omitempty"`

	// Usage is xray's own count (see relay.UsageReport); nil when this relay
	// has none. The connection and byte counters below are the engine's and
	// cover only tunnel streams and observed direct connections.
	Usage             *relay.UsageReport `json:"usage,omitempty"`
	ActiveConnections int64              `json:"active_connections"`
	TotalConnections  uint64             `json:"total_connections"`
	BytesFromClients  uint64             `json:"bytes_from_clients"`
	BytesToClients    uint64             `json:"bytes_to_clients"`

	// Rates are recent average speeds, oldest first.
	Rates []rateSample `json:"rates,omitempty"`
}

// rateSample is the average speed between two counter readings, in bytes per
// second: Up from clients, Down to them.
type rateSample struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

// traffic returns the totals to show: xray's when it counts (it sees every
// client), the engine's otherwise.
func (s relayStatus) traffic() (up, down int64) {
	if s.Usage != nil {
		return s.Usage.BytesUp, s.Usage.BytesDown
	}
	return int64(s.BytesFromClients), int64(s.BytesToClients)
}

// statusWriter keeps the status file current while the relay runs.
type statusWriter struct {
	path       string
	version    string
	accessHost string
	// publicHost and publicPort are the configured direct endpoint, shown
	// until a registration confirms one: the engine reports none before
	// that, which is exactly when a closed port keeps the relay waiting.
	publicHost string
	publicPort int
	startedAt  time.Time
	status     func() engine.Status
	usage      func() *relay.UsageReport
	kick       chan struct{}

	// The reading the next speed sample is measured from, and whether it
	// came from xray's counters or the engine's.
	haveReading      bool
	lastFromUsage    bool
	lastReadAt       time.Time
	lastUp, lastDown int64
	rates            []rateSample
	failing          bool
}

func newStatusWriter(path, version string, cfg engine.Config, eng *engine.Engine) *statusWriter {
	var publicHost string
	var publicPort int
	if cfg.EffectiveMode() == engine.ModeDirect {
		publicHost, publicPort = cfg.PublicHost, cfg.PublicPort
		if publicPort <= 0 {
			publicPort = cfg.ListenPort
		}
	}
	return &statusWriter{
		path:       path,
		version:    version,
		accessHost: cfg.AccessHost,
		publicHost: publicHost,
		publicPort: publicPort,
		startedAt:  time.Now(),
		status:     eng.Status,
		usage:      eng.Usage,
		kick:       make(chan struct{}, 1),
	}
}

// refresh asks for a rewrite soon; it never blocks, so the engine's status
// callback can call it.
func (w *statusWriter) refresh() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// run rewrites the file until done closes, then removes it so a stopped relay
// leaves no stale status behind.
func (w *statusWriter) run(done <-chan struct{}) {
	ticker := time.NewTicker(statusWriteInterval)
	defer ticker.Stop()
	defer os.Remove(w.path)
	for {
		err := writeStatusFile(w.path, w.snapshot(time.Now()))
		switch {
		case err != nil && !w.failing:
			slog.Warn("write relay status file", "error", err)
		case err == nil && w.failing:
			slog.Info("relay status file is being written again")
		}
		w.failing = err != nil
		select {
		case <-done:
			return
		case <-ticker.C:
		case <-w.kick:
		}
	}
}

func (w *statusWriter) snapshot(now time.Time) relayStatus {
	st := w.status()
	s := relayStatus{
		Version:           w.version,
		WrittenAt:         now,
		StartedAt:         w.startedAt,
		Phase:             st.Phase,
		Transport:         st.Transport,
		RelayID:           st.RelayID,
		Label:             st.Label,
		PublicHost:        st.PublicHost,
		PublicPort:        st.PublicPort,
		AccessHost:        w.accessHost,
		LastError:         st.LastError,
		Usage:             w.usage(),
		ActiveConnections: st.ActiveConnections,
		TotalConnections:  st.TotalConnections,
		BytesFromClients:  st.BytesFromClients,
		BytesToClients:    st.BytesToClients,
	}
	if s.PublicHost == "" && s.PublicPort == 0 {
		s.PublicHost, s.PublicPort = w.publicHost, w.publicPort
	}
	// xray's counters are as old as their last read; the engine's are live.
	readAt := now
	if s.Usage != nil {
		readAt = now.Add(-time.Duration(s.Usage.ReadAgeSeconds) * time.Second)
	}
	up, down := s.traffic()
	w.sample(readAt, up, down, s.Usage != nil)
	s.Rates = append([]rateSample(nil), w.rates...)
	return s
}

// sample turns a counter reading into a speed sample once it is at least
// rateSampleMinGap newer than the last one used. Three readings only move
// the baseline, because a speed measured across them would be invented: one
// from the other set of counters than the last (xray's first reading arrives
// about a minute after the engine's zeros), the engine's own zeros (it
// counts nothing when xray does, so they say nothing about traffic), and a
// total that went backwards. A zero from xray is a real reading: an idle
// relay carries nothing, and its speed is zero.
func (w *statusWriter) sample(readAt time.Time, up, down int64, fromUsage bool) {
	if !w.haveReading || fromUsage != w.lastFromUsage || (!fromUsage && up+down == 0) {
		w.haveReading, w.lastFromUsage = true, fromUsage
		w.lastReadAt, w.lastUp, w.lastDown = readAt, up, down
		return
	}
	elapsed := readAt.Sub(w.lastReadAt)
	if elapsed < rateSampleMinGap {
		return
	}
	if up >= w.lastUp && down >= w.lastDown {
		seconds := elapsed.Seconds()
		w.rates = append(w.rates, rateSample{
			Up:   int64(float64(up-w.lastUp) / seconds),
			Down: int64(float64(down-w.lastDown) / seconds),
		})
		if len(w.rates) > rateHistory {
			w.rates = w.rates[len(w.rates)-rateHistory:]
		}
	}
	w.lastReadAt, w.lastUp, w.lastDown = readAt, up, down
}

// writeStatusFile replaces path atomically, so a reader never sees half a
// file.
func writeStatusFile(path string, s relayStatus) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

func readStatusFile(path string) (relayStatus, error) {
	var s relayStatus
	data, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("read %s: %w", path, err)
	}
	// Every text field goes to a terminal, and some of it was written by
	// someone else: the last error quotes the broker's answer.
	for _, field := range []*string{&s.Version, &s.Transport, &s.RelayID, &s.Label, &s.PublicHost, &s.AccessHost, &s.LastError} {
		*field = printable(*field)
	}
	s.Phase = engine.Phase(printable(string(s.Phase)))
	return s, nil
}

// printable drops what a terminal would act on rather than show: control
// characters (escape sequences start with one) and the format characters
// that reorder or hide text. What is left of an escape sequence is its
// harmless printable tail.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, text)
}
