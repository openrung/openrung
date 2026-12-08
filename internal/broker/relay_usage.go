// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"openrung/internal/relay"
)

// The relay usage page shows one relay's operator what their relay is doing:
// whether the broker can reach it, and the usage the relay itself counted
// since it last started (see relay.UsageReport).
//
// The relay is the source of every usage number. The broker keeps only each
// relay's latest report, in memory: nothing is written to the store, a broker
// restart forgets every report until the next heartbeat brings one, and the
// numbers never reach ranking, the directory or any other decision — they are
// self-reported, and a relay could report anything about itself.
//
// The page has no accounts. A registration that proved a stable identity is
// handed a link that carries an HMAC of its relay ID; anyone holding the link
// sees that one relay's page and nothing else.

const (
	relayUsageTokenLabel = "openrung-relay-usage-page-v1"
	relayUsageTokenBytes = 16

	// relayUsageTTL is how long a report outlives the heartbeat that brought
	// it, so the page of a relay that went offline still says what it had
	// carried.
	relayUsageTTL = 7 * 24 * time.Hour
	// relayUsageStaleAfter is how old a report's reading may be before the
	// page says so. The relay reads its counters every minute and keeps
	// sending the last reading while reads fail, so the reading's own time
	// decides this, whether or not the relay is still heartbeating.
	relayUsageStaleAfter = 5 * time.Minute
	// relayUsageMaxEntries bounds the reports held, like relayLedgerMaxEntries.
	relayUsageMaxEntries = 16384

	relayUsagePagePath        = "/relay/"
	relayUsageRatePerSecond   = 1
	relayUsageBurst           = 30
	relayUsageRefreshSeconds  = 60
	relayUsageRetryAfterFloor = 10
)

//go:embed relay_usage.html
var relayUsageHTML string

var relayUsageTemplate = template.Must(template.New("relay_usage").Parse(relayUsageHTML))

// relayUsageEntry is a relay's latest report with its ages placed on the
// broker's clock: since and readAt are the arrival time less the ages the
// relay sent, so neither depends on the relay's clock.
type relayUsageEntry struct {
	report     relay.UsageReport
	label      string
	receivedAt time.Time
	since      time.Time
	readAt     time.Time
}

// relayUsagePages issues the page links, holds the latest reports and serves
// the page. Nil when the broker has no public URL configured for it.
type relayUsagePages struct {
	baseURL string
	key     []byte
	store   RelayStore
	now     func() time.Time

	mu      sync.Mutex
	entries map[string]relayUsageEntry
	// dropLogged is when a dropped report was last logged per relay, so a
	// relay that keeps sending one is logged hourly, not on every heartbeat.
	dropLogged map[string]time.Time
}

// newRelayUsagePages returns nil unless publicURL is set. The token key is
// derived from the relay-list signing seed, so the feature needs no secret
// of its own; rotating that seed changes every link.
func newRelayUsagePages(publicURL string, signingSeed []byte, store RelayStore) *relayUsagePages {
	publicURL = strings.TrimRight(strings.TrimSpace(publicURL), "/")
	if publicURL == "" || len(signingSeed) == 0 {
		return nil
	}
	mac := hmac.New(sha256.New, signingSeed)
	mac.Write([]byte(relayUsageTokenLabel))
	return &relayUsagePages{
		baseURL:    publicURL,
		key:        mac.Sum(nil),
		store:      store,
		now:        time.Now,
		entries:    make(map[string]relayUsageEntry),
		dropLogged: make(map[string]time.Time),
	}
}

// ValidateRelayUsagePageURL checks the configured public base URL of the
// usage page: an absolute https URL with no query, fragment or credentials.
// The link built on it carries the page's permanent access token, so plain
// http is accepted only for a loopback host (local testing).
func ValidateRelayUsagePageURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse relay usage page URL: %w", err)
	}
	if u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("relay usage page URL %q must be a bare origin or path prefix", raw)
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && isLoopbackHost(u.Hostname()):
	default:
		return fmt.Errorf("relay usage page URL %q must be https (plain http is allowed only on loopback)", raw)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (p *relayUsagePages) token(relayID string) string {
	mac := hmac.New(sha256.New, p.key)
	mac.Write([]byte(relayID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:relayUsageTokenBytes])
}

// link is the page URL handed to the relay with this ID at registration.
func (p *relayUsagePages) link(relayID string) string {
	return p.baseURL + relayUsagePagePath + relayID + "." + p.token(relayID)
}

// record keeps a relay's latest usage report. The caller has already
// authenticated the heartbeat that carried it. A report with a negative
// counter or age, or a reading older than the relay's own uptime, is not one
// a relay sends; it is dropped, and logged at most hourly per relay so the
// operator of the broker can see why a page has no numbers.
func (p *relayUsagePages) record(desc relay.Descriptor, report relay.UsageReport, now time.Time) {
	negative := func(v *int64) bool { return v != nil && *v < 0 }
	reason := ""
	switch {
	case negative(report.People) || negative(report.OnlineNow) || report.BytesUp < 0 || report.BytesDown < 0:
		reason = "negative counter"
	case report.UptimeSeconds < 0 || report.ReadAgeSeconds < 0:
		reason = "negative age"
	case report.ReadAgeSeconds > report.UptimeSeconds:
		reason = "reading older than uptime"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if reason != "" {
		if last, logged := p.dropLogged[desc.ID]; !logged || now.Sub(last) >= time.Hour {
			if len(p.dropLogged) >= relayUsageMaxEntries {
				clear(p.dropLogged)
			}
			p.dropLogged[desc.ID] = now
			slog.Warn("dropped a relay usage report", "relay_id", desc.ID, "reason", reason)
		}
		return
	}
	if _, known := p.entries[desc.ID]; !known && len(p.entries) >= relayUsageMaxEntries {
		for id, entry := range p.entries {
			if now.Sub(entry.receivedAt) > relayUsageTTL {
				delete(p.entries, id)
			}
		}
		if len(p.entries) >= relayUsageMaxEntries {
			return
		}
	}
	p.entries[desc.ID] = relayUsageEntry{
		report:     report,
		label:      desc.Label,
		receivedAt: now,
		since:      now.Add(-time.Duration(report.UptimeSeconds) * time.Second),
		readAt:     now.Add(-time.Duration(report.ReadAgeSeconds) * time.Second),
	}
}

func (p *relayUsagePages) latest(relayID string, now time.Time) (relayUsageEntry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.entries[relayID]
	if ok && now.Sub(entry.receivedAt) > relayUsageTTL {
		delete(p.entries, relayID)
		return relayUsageEntry{}, false
	}
	return entry, ok
}

// relayUsageView is what the page template renders.
type relayUsageView struct {
	Name    string
	Refresh int
	Online  bool
	// Reachable and AccessReachable are "yes", "no" or "" (not checked, or
	// the relay has no access address).
	Reachable       string
	AccessReachable string
	// Port is the relay's public port and AccessFamily "IPv4" or "IPv6" for
	// its access address; both come from the registration, so the advice
	// on the page names what this relay actually serves on.
	Port         int
	AccessFamily string
	Version      string
	HasUsage     bool
	// Stale is set when the numbers were read too long ago to call current:
	// the relay is offline, or its counter reads have been failing.
	Stale bool
	Since string
	// Counted is when the relay read the numbers.
	Counted string
	// HasPeople is false for a relay that cannot count connected
	// credentials; People and OnlineNow are then not shown.
	HasPeople bool
	People    int64
	OnlineNow int64
	Data      string
	DataUp    string
	DataDown  string
}

func (p *relayUsagePages) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")

		// The reference is "<relay id>.<token>"; neither part contains a dot.
		id, token, ok := strings.Cut(r.PathValue("ref"), ".")
		if !ok || !relay.WellFormedRelayID(id) ||
			subtle.ConstantTimeCompare([]byte(token), []byte(p.token(id))) != 1 {
			http.NotFound(w, r)
			return
		}

		now := p.now().UTC()
		view := relayUsageView{Name: id, Refresh: relayUsageRefreshSeconds}
		desc, err := p.store.RelayByID(id, now)
		switch {
		case err == nil:
			view.Online = true
			// Relays report "relay/<version>"; the page says "relay <version>".
			view.Version = strings.TrimPrefix(desc.RelayVersion, "relay/")
			if desc.Label != "" {
				view.Name = desc.Label
			}
			view.Port = desc.PublicPort
			view.Reachable = reachabilityWord(desc.ReachabilityCheckedAt, desc.Reachable)
			if access, err := netip.ParseAddr(desc.AccessHost); err == nil {
				view.AccessFamily = "IPv6"
				if access.Unmap().Is4() {
					view.AccessFamily = "IPv4"
				}
				view.AccessReachable = reachabilityWord(desc.AccessReachabilityCheckedAt, desc.AccessReachable)
			}
		case !errors.Is(err, ErrRelayNotFound):
			slog.Error("relay usage page could not read the relay", "relay_id", id, "error", err)
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		if entry, ok := p.latest(id, now); ok {
			view.HasUsage = true
			view.Stale = !view.Online || now.Sub(entry.readAt) > relayUsageStaleAfter
			if !view.Online && entry.label != "" {
				view.Name = entry.label
			}
			view.Since = entry.since.UTC().Format("2 Jan 2006, 15:04 UTC")
			view.Counted = entry.readAt.UTC().Format("2 Jan 2006, 15:04 UTC")
			if entry.report.People != nil && entry.report.OnlineNow != nil {
				view.HasPeople = true
				view.People = *entry.report.People
				view.OnlineNow = *entry.report.OnlineNow
			}
			view.DataUp = formatDataSize(entry.report.BytesUp)
			view.DataDown = formatDataSize(entry.report.BytesDown)
			view.Data = formatDataSize(entry.report.BytesUp + entry.report.BytesDown)
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := relayUsageTemplate.Execute(w, view); err != nil {
			slog.Error("relay usage page could not render", "relay_id", id, "error", err)
		}
	}
}

func reachabilityWord(checkedAt time.Time, reachable bool) string {
	switch {
	case checkedAt.IsZero():
		return ""
	case reachable:
		return "yes"
	default:
		return "no"
	}
}

// formatDataSize renders a byte count in decimal units: one decimal below
// 100 of a unit, none from there or for plain bytes ("1.2 GB", "34.0 GB",
// "512 MB", "999 B").
func formatDataSize(bytes int64) string {
	units := []string{"B", "kB", "MB", "GB", "TB", "PB"}
	value := float64(max(bytes, 0))
	unit := 0
	for value >= 1000 && unit < len(units)-1 {
		value /= 1000
		unit++
	}
	if unit == 0 || value >= 100 {
		return fmt.Sprintf("%.0f %s", value, units[unit])
	}
	return fmt.Sprintf("%.1f %s", value, units[unit])
}
