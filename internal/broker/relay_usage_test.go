// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"openrung/internal/relay"
)

const relayUsageTestURL = "https://broker.example.org"

func usageCount(v int64) *int64 { return &v }

func relayUsageTestServer(t *testing.T, pageURL string) (http.Handler, func(identity bool) relay.RegisterResponse) {
	t.Helper()
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), RelayUsagePageURL: pageURL})
	priv, err := relay.ParseIdentitySeed(identityStoreSeedA)
	if err != nil {
		t.Fatalf("parse seed: %v", err)
	}
	register := func(identity bool) relay.RegisterResponse {
		t.Helper()
		req := validRegisterRequest()
		if identity {
			req.IdentityPublicKey, req.IdentityProof, req.IdentityExpiresAt =
				relay.SignIdentity(priv, req, time.Now().Add(relay.IdentityProofTTLDirect))
		}
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body)))
		if recorder.Code != http.StatusCreated {
			t.Fatalf("register: expected 201, got %d: %s", recorder.Code, recorder.Body.String())
		}
		var resp relay.RegisterResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode registration: %v", err)
		}
		return resp
	}
	return server, register
}

func relayUsageHeartbeat(t *testing.T, server http.Handler, desc relay.Descriptor, leaseToken string, usage *relay.UsageReport) {
	t.Helper()
	body, err := json.Marshal(relay.HeartbeatRequest{OK: true, LeaseToken: leaseToken, Usage: usage})
	if err != nil {
		t.Fatalf("marshal heartbeat: %v", err)
	}
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/"+desc.ID+"/heartbeat", bytes.NewReader(body)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("heartbeat: expected 200, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func relayUsageGet(server http.Handler, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder
}

// The whole path: an identity-bearing registration is handed a link, the
// page behind it shows the usage the relay's heartbeat reported, and neither
// a wrong token nor another relay's token opens it.
func TestRelayUsagePageShowsHeartbeatUsage(t *testing.T) {
	server, register := relayUsageTestServer(t, relayUsageTestURL+"/")
	resp := register(true)
	desc := resp.Descriptor
	if !strings.HasPrefix(desc.DashboardURL, relayUsageTestURL+"/relay/"+desc.ID+".") {
		t.Fatalf("dashboard URL = %q", desc.DashboardURL)
	}
	link, err := url.Parse(desc.DashboardURL)
	if err != nil {
		t.Fatalf("parse dashboard URL: %v", err)
	}

	before := relayUsageGet(server, link.Path)
	if before.Code != http.StatusOK || !strings.Contains(before.Body.String(), "has not sent usage numbers yet") {
		t.Fatalf("page before any report: %d: %s", before.Code, before.Body.String())
	}

	relayUsageHeartbeat(t, server, desc, desc.LeaseToken, &relay.UsageReport{
		UptimeSeconds:  3600,
		ReadAgeSeconds: 30,
		People:         usageCount(41),
		OnlineNow:      usageCount(3),
		BytesUp:        2_000_000_000,
		BytesDown:      16_500_000_000,
	})
	page := relayUsageGet(server, link.Path)
	if page.Code != http.StatusOK {
		t.Fatalf("page: expected 200, got %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{"about 41", "18.5 GB", "16.5 GB to people", "2.0 GB from them", "● online", ">3<", "Connected now"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q:\n%s", want, body)
		}
	}
	if got := page.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	if got := page.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q", got)
	}
	// The page names no address: not the relay's, not anybody else's.
	if strings.Contains(body, desc.PublicHost) {
		t.Errorf("page shows the relay's address %q", desc.PublicHost)
	}

	for name, path := range map[string]string{
		"wrong token":     "/relay/" + desc.ID + ".AAAAAAAAAAAAAAAAAAAAAA",
		"no token":        "/relay/" + desc.ID,
		"malformed id":    "/relay/not-a-relay." + strings.SplitN(link.Path, ".", 2)[1],
		"another relay's": "/relay/relay_00000000000000000000000000000000." + strings.SplitN(link.Path, ".", 2)[1],
	} {
		if got := relayUsageGet(server, path); got.Code != http.StatusNotFound {
			t.Errorf("%s: expected 404, got %d", name, got.Code)
		}
	}
}

// A report is kept only from a heartbeat whose lease token the store
// checked, and only when its numbers are ones a relay can send.
func TestRelayUsagePageIgnoresUnusableReports(t *testing.T) {
	server, register := relayUsageTestServer(t, relayUsageTestURL)
	desc := register(true).Descriptor
	link, _ := url.Parse(desc.DashboardURL)

	for name, report := range map[string]relay.UsageReport{
		"negative people":           {UptimeSeconds: 3600, People: usageCount(-1), OnlineNow: usageCount(0)},
		"negative online":           {UptimeSeconds: 3600, People: usageCount(1), OnlineNow: usageCount(-1)},
		"negative traffic":          {UptimeSeconds: 3600, BytesDown: -5},
		"negative uptime":           {UptimeSeconds: -1, People: usageCount(4)},
		"negative reading age":      {UptimeSeconds: 3600, ReadAgeSeconds: -1, People: usageCount(4)},
		"reading older than uptime": {UptimeSeconds: 60, ReadAgeSeconds: 61, People: usageCount(4)},
	} {
		relayUsageHeartbeat(t, server, desc, desc.LeaseToken, &report)
		if body := relayUsageGet(server, link.Path).Body.String(); !strings.Contains(body, "has not sent usage numbers yet") {
			t.Errorf("%s: the report was kept:\n%s", name, body)
		}
	}
}

// A registration without a stable identity gets no link, and its heartbeats
// (which carry no checked lease token) leave no report.
func TestRelayUsagePageNeedsStableIdentity(t *testing.T) {
	server, register := relayUsageTestServer(t, relayUsageTestURL)
	desc := register(false).Descriptor
	if desc.DashboardURL != "" {
		t.Fatalf("an identityless registration was handed %q", desc.DashboardURL)
	}
	relayUsageHeartbeat(t, server, desc, "", &relay.UsageReport{UptimeSeconds: 3600, People: usageCount(9), OnlineNow: usageCount(1)})
	pages := newRelayUsagePages(relayUsageTestURL, testSigningSeed(), NewStore())
	if body := relayUsageGet(server, "/relay/"+desc.ID+"."+pages.token(desc.ID)).Body.String(); strings.Contains(body, "about 9") {
		t.Fatalf("an identityless heartbeat's report was kept:\n%s", body)
	}
}

// Without a configured URL the broker hands out no link and serves no page.
func TestRelayUsagePageOffByDefault(t *testing.T) {
	server, register := relayUsageTestServer(t, "")
	desc := register(true).Descriptor
	if desc.DashboardURL != "" {
		t.Fatalf("dashboard URL without configuration = %q", desc.DashboardURL)
	}
	relayUsageHeartbeat(t, server, desc, desc.LeaseToken, &relay.UsageReport{UptimeSeconds: 3600, People: usageCount(1), OnlineNow: usageCount(1)})
	pages := newRelayUsagePages(relayUsageTestURL, testSigningSeed(), NewStore())
	if got := relayUsageGet(server, "/relay/"+desc.ID+"."+pages.token(desc.ID)); got.Code != http.StatusNotFound {
		t.Fatalf("page without configuration: expected 404, got %d", got.Code)
	}
}

// An offline relay's page still shows its last report, marked as such.
func TestRelayUsagePageKeepsLastReportOffline(t *testing.T) {
	store := NewStore()
	pages := newRelayUsagePages(relayUsageTestURL, testSigningSeed(), store)
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	pages.now = func() time.Time { return now }
	desc := relay.Descriptor{ID: "relay_0123456789abcdef0123456789abcdef", Label: "quiet-heron"}
	pages.record(desc, relay.UsageReport{UptimeSeconds: 110 * 60, People: usageCount(12), OnlineNow: usageCount(2), BytesDown: 5_000_000}, now.Add(-10*time.Minute))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /relay/{ref}", pages.handler())
	body := relayUsageGet(mux, "/relay/"+desc.ID+"."+pages.token(desc.ID)).Body.String()
	for _, want := range []string{"quiet-heron", "● offline", "about 12", "Connected at last count", "5.0 MB", "counted 8 Dec 2026, 14:50 UTC"} {
		if !strings.Contains(body, want) {
			t.Errorf("offline page is missing %q:\n%s", want, body)
		}
	}

	// Past the retention the report is gone.
	now = now.Add(relayUsageTTL)
	if body := relayUsageGet(mux, "/relay/"+desc.ID+"."+pages.token(desc.ID)).Body.String(); strings.Contains(body, "about 12") {
		t.Errorf("an expired report is still shown:\n%s", body)
	}
}

// usagePageFor serves the page of a relay registered in a fresh store, after
// mutate has adjusted the stored registration's request.
func usagePageFor(t *testing.T, now time.Time, mutate func(*relay.RegisterRequest), report *relay.UsageReport, after func(*Store, relay.Descriptor)) string {
	t.Helper()
	store := NewStore()
	pages := newRelayUsagePages(relayUsageTestURL, testSigningSeed(), store)
	pages.now = func() time.Time { return now }
	req := validRegisterRequest()
	if mutate != nil {
		mutate(&req)
	}
	desc, err := store.Register(req, now, time.Hour)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if after != nil {
		after(store, desc)
	}
	if report != nil {
		pages.record(desc, *report, now)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /relay/{ref}", pages.handler())
	return relayUsageGet(mux, "/relay/"+desc.ID+"."+pages.token(desc.ID)).Body.String()
}

// A relay that keeps heartbeating while its counter reads fail keeps sending
// its last reading. The page dates the numbers by when they were read, and
// says they may be out of date, although the relay is online.
func TestRelayUsagePageMarksOldReadingStaleWhileOnline(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	report := relay.UsageReport{UptimeSeconds: 3 * 3600, People: usageCount(7), OnlineNow: usageCount(2), BytesDown: 1_000_000}

	report.ReadAgeSeconds = 40 * 60
	stale := usagePageFor(t, now, func(req *relay.RegisterRequest) { req.RelayVersion = "relay/0.8.0" }, &report, nil)
	for _, want := range []string{"● online", "has not refreshed them since", "Connected at last count", "counted 8 Dec 2026, 14:20 UTC", "relay <b>0.8.0</b>"} {
		if !strings.Contains(stale, want) {
			t.Errorf("stale page is missing %q:\n%s", want, stale)
		}
	}
	if strings.Contains(stale, "Connected now") {
		t.Errorf("a 40-minute-old reading is shown as current:\n%s", stale)
	}

	report.ReadAgeSeconds = 60
	fresh := usagePageFor(t, now, nil, &report, nil)
	if strings.Contains(fresh, "has not refreshed them since") || !strings.Contains(fresh, "Connected now") {
		t.Errorf("a one-minute-old reading is shown as stale:\n%s", fresh)
	}
}

// The report carries ages, not clock readings, so nothing on the page depends
// on the relay's clock: the broker dates the numbers from when the report
// arrived. A relay whose clock is hours off shows the same page.
func TestRelayUsagePageDatesNumbersOnTheBrokerClock(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	body := usagePageFor(t, now, nil, &relay.UsageReport{UptimeSeconds: 2 * 3600, ReadAgeSeconds: 45, People: usageCount(5), OnlineNow: usageCount(1)}, nil)
	for _, want := range []string{"since 8 Dec 2026, 13:00 UTC", "counted 8 Dec 2026, 14:59 UTC", "Connected now"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "has not refreshed them since") {
		t.Errorf("a 45-second-old reading is shown as stale:\n%s", body)
	}
}

// A dropped report is logged, but a relay that keeps sending one is logged
// once an hour, not on every heartbeat.
func TestRelayUsageDroppedReportsAreLoggedSparingly(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	pages := newRelayUsagePages(relayUsageTestURL, testSigningSeed(), NewStore())
	desc := relay.Descriptor{ID: "relay_0123456789abcdef0123456789abcdef"}
	bad := relay.UsageReport{UptimeSeconds: 60, ReadAgeSeconds: 600}
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	for i := range 10 {
		pages.record(desc, bad, now.Add(time.Duration(i)*30*time.Second))
	}
	if got := strings.Count(logged.String(), "dropped a relay usage report"); got != 1 {
		t.Fatalf("ten dropped reports in five minutes logged %d times:\n%s", got, logged.String())
	}
	if !strings.Contains(logged.String(), "reading older than uptime") || !strings.Contains(logged.String(), desc.ID) {
		t.Fatalf("the log line does not say which relay and why:\n%s", logged.String())
	}
	pages.record(desc, bad, now.Add(61*time.Minute))
	if got := strings.Count(logged.String(), "dropped a relay usage report"); got != 2 {
		t.Fatalf("a report dropped an hour later was not logged again (%d lines)", got)
	}
	if _, kept := pages.latest(desc.ID, now); kept {
		t.Fatal("a dropped report was kept")
	}
}

// A report without a people count (a relay behind its connection observer)
// shows the data it carried and no people or connected figures, not zeros.
func TestRelayUsagePageWithoutPeopleCount(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	body := usagePageFor(t, now, nil, &relay.UsageReport{UptimeSeconds: 3600, BytesUp: 1_000_000, BytesDown: 9_000_000}, nil)
	for _, want := range []string{"10.0 MB", "cannot count people"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q:\n%s", want, body)
		}
	}
	for _, unwanted := range []string{"People helped", "Connected now", "Connected at last count", "about 0"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("page shows %q without a people count:\n%s", unwanted, body)
		}
	}
}

// The firewall advice names the port the relay registered and the family of
// its access address, not a fixed 443 and IPv6.
func TestRelayUsagePageAdviceFollowsTheRegistration(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	priv, err := relay.ParseIdentitySeed(identityStoreSeedA)
	if err != nil {
		t.Fatalf("parse seed: %v", err)
	}
	withAccess := func(access string) func(*relay.RegisterRequest) {
		return func(req *relay.RegisterRequest) {
			req.PublicPort = 8443
			req.AccessHost = access
			req.IdentityPublicKey, req.IdentityProof, req.IdentityExpiresAt =
				relay.SignIdentity(priv, *req, now.Add(relay.IdentityProofTTLDirect))
		}
	}
	unreachable := func(store *Store, desc relay.Descriptor) {
		if err := store.UpdateReachability(desc.ID, desc.LeaseToken, false, now); err != nil {
			t.Fatalf("record reachability: %v", err)
		}
		if err := store.UpdateAccessReachability(desc.ID, desc.LeaseToken, false, now); err != nil {
			t.Fatalf("record access reachability: %v", err)
		}
	}

	v4 := usagePageFor(t, now, withAccess("203.0.113.9"), nil, unreachable)
	for _, want := range []string{"port 8443:", "cannot connect to this relay on TCP 8443", "IPv4 access address", "allows inbound TCP 8443 to it"} {
		if !strings.Contains(v4, want) {
			t.Errorf("IPv4 page is missing %q:\n%s", want, v4)
		}
	}
	for _, unwanted := range []string{"443 ", "443.", "IPv6", "::/0"} {
		if strings.Contains(strings.ReplaceAll(v4, "8443", "PORT"), unwanted) {
			t.Errorf("IPv4 page on port 8443 mentions %q:\n%s", unwanted, v4)
		}
	}

	v6 := usagePageFor(t, now, withAccess("2001:db8::9"), nil, unreachable)
	for _, want := range []string{"IPv6 access address", "Open inbound TCP 8443 for IPv6 (::/0)"} {
		if !strings.Contains(v6, want) {
			t.Errorf("IPv6 page is missing %q:\n%s", want, v6)
		}
	}
}

func TestValidateRelayUsagePageURL(t *testing.T) {
	for _, ok := range []string{"", "https://broker.example.org", "https://example.org/prefix/", "http://127.0.0.1:8080", "http://localhost:8080", "http://[::1]:8080"} {
		if err := ValidateRelayUsagePageURL(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"broker.example.org", "ftp://example.org", "https://example.org/?a=1", "https://example.org/#x", "https://user@example.org",
		// The link carries the page's permanent token: never over plain
		// http to a host that is not this machine.
		"http://broker.example.org", "http://192.0.2.10:8080", "http://localhost.example.org"} {
		if err := ValidateRelayUsagePageURL(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestFormatDataSize(t *testing.T) {
	for bytes, want := range map[int64]string{
		0:                 "0 B",
		999:               "999 B",
		1_500:             "1.5 kB",
		34_000_000_000:    "34.0 GB",
		410_000_000_000:   "410 GB",
		2_000_000_000_000: "2.0 TB",
		-5:                "0 B",
	} {
		if got := formatDataSize(bytes); got != want {
			t.Errorf("formatDataSize(%d) = %q, want %q", bytes, got, want)
		}
	}
}
