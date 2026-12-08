// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"openrung/internal/relay"
)

const relayUsageTestURL = "https://broker.example.org"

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
		Since:     time.Now().Add(-time.Hour),
		People:    41,
		OnlineNow: 3,
		BytesUp:   2_000_000_000,
		BytesDown: 16_500_000_000,
	})
	page := relayUsageGet(server, link.Path)
	if page.Code != http.StatusOK {
		t.Fatalf("page: expected 200, got %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{"about 41", "18.5 GB", "16.5 GB to people", "2.0 GB from them", "● online", ">3<"} {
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
		"negative people":  {Since: time.Now().Add(-time.Hour), People: -1},
		"negative traffic": {Since: time.Now().Add(-time.Hour), BytesDown: -5},
		"no start":         {People: 4},
		"future start":     {Since: time.Now().Add(time.Hour), People: 4},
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
	relayUsageHeartbeat(t, server, desc, "", &relay.UsageReport{Since: time.Now().Add(-time.Hour), People: 9})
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
	relayUsageHeartbeat(t, server, desc, desc.LeaseToken, &relay.UsageReport{Since: time.Now().Add(-time.Hour), People: 1})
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
	pages.record(desc, relay.UsageReport{Since: now.Add(-2 * time.Hour), People: 12, OnlineNow: 2, BytesDown: 5_000_000}, now.Add(-10*time.Minute))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /relay/{ref}", pages.handler())
	body := relayUsageGet(mux, "/relay/"+desc.ID+"."+pages.token(desc.ID)).Body.String()
	for _, want := range []string{"quiet-heron", "● offline", "about 12", "Connected at last report", "5.0 MB"} {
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

func TestValidateRelayUsagePageURL(t *testing.T) {
	for _, ok := range []string{"", "https://broker.example.org", "https://example.org/prefix/", "http://127.0.0.1:8080"} {
		if err := ValidateRelayUsagePageURL(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"broker.example.org", "ftp://example.org", "https://example.org/?a=1", "https://example.org/#x", "https://user@example.org"} {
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
