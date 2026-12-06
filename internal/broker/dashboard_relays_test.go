package broker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"openrung/internal/relay"
)

func relayStatRecord(at time.Time, nodeClass, eventID, event, clientID, sessionID, relayID string, attributes map[string]string, measurements map[string]int64) TelemetryRecord {
	record := dashboardRecord(at, eventID, event, clientID, sessionID, relayID, attributes, measurements)
	record.RelayNodeClass = nodeClass
	return record
}

func TestBuildRelayTelemetryStats(t *testing.T) {
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	records := []TelemetryRecord{
		// Outside the 1h window: must not count toward relay-a's successes.
		relayStatRecord(now.Add(-2*time.Hour), relay.NodeClassFoundation, "old", "connection_succeeded", "c0", "s0", "relay-a", nil, nil),
		// relay-a: one success, an active heartbeating session, and a
		// speed-test session (attributed to relay-a by its latest event).
		relayStatRecord(now.Add(-10*time.Minute), relay.NodeClassFoundation, "e1", "connection_succeeded", "c1", "s1", "relay-a", nil, nil),
		relayStatRecord(now.Add(-time.Minute), relay.NodeClassFoundation, "e2", "session_heartbeat", "c1", "s1", "relay-a", nil, nil),
		relayStatRecord(now.Add(-4*time.Minute), relay.NodeClassFoundation, "e3", "speed_test_completed", "c4", "s4", "relay-a", nil, map[string]int64{"download_mbps_milli": 45000, "time_to_first_byte_ms": 120}),
		relayStatRecord(now.Add(-3*time.Minute), relay.NodeClassFoundation, "e4", "speed_test_completed", "c4", "s4", "relay-a", nil, map[string]int64{"download_mbps_milli": 55000, "time_to_first_byte_ms": 80}),
		// s2 attempts relay-a but fails over to relay-b: the session counts for
		// relay-b (latest relay-bearing event) and the failover is relay-b's
		// success. Only this one relay-b record carries the attested class —
		// the later failures land during a registration gap, and their events
		// must still count toward the attested row.
		relayStatRecord(now.Add(-9*time.Minute), relay.NodeClassFoundation, "e5", "connection_attempted", "c2", "s2", "relay-a", nil, nil),
		relayStatRecord(now.Add(-8*time.Minute), relay.NodeClassVolunteer, "e6", "relay_failover", "c2", "s2", "relay-b", nil, nil),
		// relay-b failures with a modal reason: alpha twice (once via
		// failure_reason, once via error_type), beta once.
		relayStatRecord(now.Add(-7*time.Minute), "", "e7", "relay_attempt_failed", "c3", "s3", "relay-b", map[string]string{"failure_reason": "alpha", "error_type": "zzz"}, nil),
		relayStatRecord(now.Add(-6*time.Minute), "", "e8", "relay_attempt_failed", "c3", "s3", "relay-b", map[string]string{"error_type": "beta"}, nil),
		relayStatRecord(now.Add(-5*time.Minute), "", "e9", "relay_attempt_failed", "c3", "s3", "relay-b", map[string]string{"error_type": "alpha"}, nil),
		// relay-c: nothing but an active heartbeat, class retained from the
		// record.
		relayStatRecord(now.Add(-2*time.Minute), relay.NodeClassVolunteer, "e10", "session_heartbeat", "c5", "s5", "relay-c", nil, nil),
		// relay-fake was never registered, so no record carries an attested
		// class: the anonymous telemetry API accepts any relay_id string, and
		// fabricated ones must neither mint a row nor count their heartbeating
		// client as connected.
		relayStatRecord(now.Add(-3*time.Minute), "", "f1", "connection_succeeded", "c6", "s6", "relay-fake", nil, nil),
		relayStatRecord(now.Add(-time.Minute), "", "f2", "session_heartbeat", "c6", "s6", "relay-fake", nil, nil),
		// relay-newreg is currently registered but none of its window records
		// carry a stamp — they all landed during a lease gap. The registered-ID
		// set passed below must keep its row and count its active client.
		relayStatRecord(now.Add(-4*time.Minute), "", "g1", "connection_succeeded", "c7", "s7", "relay-newreg", nil, nil),
		relayStatRecord(now.Add(-time.Minute), "", "g2", "session_heartbeat", "c7", "s7", "relay-newreg", nil, nil),
		// application_connection is never aggregated, even when it names a relay.
		relayStatRecord(now.Add(-time.Minute), relay.NodeClassFoundation, "e11", telemetryAppConnectionEvent, "c9", "s9", "relay-a", nil, nil),
	}

	stats := buildRelayTelemetryStats(records, now, time.Hour, []string{"relay-newreg"})

	if len(stats.Relays) != 4 {
		t.Fatalf("expected 4 relays (relay-fake filtered, relay-newreg kept), got %d: %+v", len(stats.Relays), stats.Relays)
	}
	for _, row := range stats.Relays {
		if row.RelayID == "relay-fake" {
			t.Fatalf("unattested relay-fake minted a row: %+v", row)
		}
	}
	// Busiest first: relay-a (1 active, 2 sessions), relay-newreg (1 active,
	// 1 session, 1 attempt), relay-c (1 active, 1 session), relay-b (0 active).
	if stats.Relays[0].RelayID != "relay-a" || stats.Relays[1].RelayID != "relay-newreg" || stats.Relays[2].RelayID != "relay-c" || stats.Relays[3].RelayID != "relay-b" {
		t.Fatalf("unexpected order: %q, %q, %q, %q", stats.Relays[0].RelayID, stats.Relays[1].RelayID, stats.Relays[2].RelayID, stats.Relays[3].RelayID)
	}

	newreg := stats.Relays[1]
	if newreg.NodeClass != "" {
		t.Errorf("relay-newreg node class = %q, want empty (trusted via registration, not a stamp)", newreg.NodeClass)
	}
	if newreg.Successes != 1 || newreg.ActiveSessions != 1 || newreg.ActiveClients != 1 {
		t.Errorf("relay-newreg telemetry = %+v, want its gap-received events counted", newreg)
	}

	relayA := stats.Relays[0]
	if relayA.Successes != 1 || relayA.Failures != 0 {
		t.Errorf("relay-a successes/failures = %d/%d, want 1/0 (the 2h-old success is outside the window)", relayA.Successes, relayA.Failures)
	}
	if relayA.Sessions != 2 || relayA.Clients != 2 {
		t.Errorf("relay-a sessions/clients = %d/%d, want 2/2", relayA.Sessions, relayA.Clients)
	}
	if relayA.ActiveSessions != 1 || relayA.ActiveClients != 1 {
		t.Errorf("relay-a active sessions/clients = %d/%d, want 1/1", relayA.ActiveSessions, relayA.ActiveClients)
	}
	if relayA.SpeedTests != 2 || relayA.AverageMbps != 50 || relayA.AverageTTFBMS != 100 {
		t.Errorf("relay-a speed = %d tests %.1f Mbps %.0f ms, want 2/50.0/100", relayA.SpeedTests, relayA.AverageMbps, relayA.AverageTTFBMS)
	}
	if relayA.NodeClass != relay.NodeClassFoundation {
		t.Errorf("relay-a node class = %q, want foundation", relayA.NodeClass)
	}
	if !relayA.LastSeenAt.Equal(now.Add(-time.Minute)) {
		t.Errorf("relay-a last seen = %s, want the heartbeat a minute ago", relayA.LastSeenAt)
	}

	relayB := stats.Relays[3]
	if relayB.NodeClass != relay.NodeClassVolunteer {
		t.Errorf("relay-b node class = %q, want volunteer from its single stamped record", relayB.NodeClass)
	}
	if relayB.Successes != 1 {
		t.Errorf("relay-b successes = %d, want 1 (the failover)", relayB.Successes)
	}
	if relayB.Failures != 3 || relayB.TopFailureReason != "alpha" {
		t.Errorf("relay-b failures/top reason = %d/%q, want 3/alpha (registration-gap events still count)", relayB.Failures, relayB.TopFailureReason)
	}
	if relayB.Sessions != 2 {
		t.Errorf("relay-b sessions = %d, want 2 (s2 followed its failover here, s3 failed here)", relayB.Sessions)
	}

	relayC := stats.Relays[2]
	if relayC.NodeClass != relay.NodeClassVolunteer {
		t.Errorf("relay-c node class = %q, want retained volunteer", relayC.NodeClass)
	}
	if relayC.ActiveSessions != 1 || relayC.Successes != 0 {
		t.Errorf("relay-c active/successes = %d/%d, want 1/0", relayC.ActiveSessions, relayC.Successes)
	}

	// c1 (relay-a), c5 (relay-c), and c7 (the registered relay-newreg),
	// deduplicated; c6 is active only on the unattested relay-fake and must
	// not count.
	if stats.ActiveClients != 3 {
		t.Errorf("overall active clients = %d, want 3", stats.ActiveClients)
	}
}

func TestBuildRelaysPanelMergesRegistryAndTelemetry(t *testing.T) {
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	descriptors := []relay.Descriptor{
		{
			ID: "relay-online", Label: "tokyo-1", NodeClass: relay.NodeClassFoundation,
			PublicHost: "203.0.113.5", PublicPort: 443,
			GeoLocation:  relay.GeoLocation{City: "Tokyo", Country: "Japan", CountryCode: "JP"},
			ExitNetwork:  "AS64500 Example Hosting",
			Transport:    relay.TransportDirect,
			RelayVersion: "0.1.4", MaxSessions: 100, MaxMbps: 500, PunchCapable: true,
			WSSFronts:    []relay.WSSFrontDescriptor{{ID: "front-1", URL: "https://front.example"}},
			RegisteredAt: now.Add(-time.Hour), LastHeartbeatAt: now.Add(-time.Minute),
		},
		{
			ID: "relay-quiet", NodeClass: relay.NodeClassVolunteer,
			PublicHost: "2001:db8::7", PublicPort: 8443,
			Transport: relay.TransportTunnel, MaxSessions: 40,
		},
	}
	stats := relayTelemetryStats{
		ActiveClients: 4,
		Relays: []relayStatRow{
			// The retained volunteer class must not override the online row's
			// broker-attested foundation class.
			{RelayID: "relay-online", NodeClass: relay.NodeClassVolunteer, Successes: 9, Failures: 1, Sessions: 5, Clients: 4, ActiveSessions: 3, ActiveClients: 3, LastSeenAt: now.Add(-2 * time.Minute)},
			{RelayID: "relay-gone", NodeClass: relay.NodeClassVolunteer, Failures: 7, TopFailureReason: "timeout", Sessions: 2, Clients: 2, ActiveSessions: 1, ActiveClients: 1, LastSeenAt: now.Add(-30 * time.Minute)},
		},
	}

	panel := buildRelaysPanel(descriptors, stats, RankingInputs{}, false, now, 24*time.Hour)

	totals := panel.Totals
	if totals.OnlineRelays != 2 || totals.FoundationRelays != 1 || totals.VolunteerRelays != 1 || totals.OfflineRelays != 1 {
		t.Fatalf("relay counts = %+v, want 2 online (1 foundation, 1 volunteer), 1 offline", totals)
	}
	if totals.SessionCapacity != 140 || totals.DirectRelays != 1 || totals.TunnelRelays != 1 || totals.PunchCapableRelays != 1 || totals.WSSCapableRelays != 1 {
		t.Errorf("capacity/transport totals = %+v", totals)
	}
	// 3 active on the online relay + 1 still active on the vanished relay.
	if totals.ActiveSessions != 4 {
		t.Errorf("active sessions = %d, want 4", totals.ActiveSessions)
	}
	if totals.ConnectedClients != 4 {
		t.Errorf("connected clients = %d, want the querier's distinct count", totals.ConnectedClients)
	}

	if len(panel.Relays) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(panel.Relays))
	}
	// Online rows first (busiest leading), the offline row last.
	if panel.Relays[0].RelayID != "relay-online" || panel.Relays[1].RelayID != "relay-quiet" || panel.Relays[2].RelayID != "relay-gone" {
		t.Fatalf("unexpected order: %q, %q, %q", panel.Relays[0].RelayID, panel.Relays[1].RelayID, panel.Relays[2].RelayID)
	}

	online := panel.Relays[0]
	if !online.Online || online.Label != "tokyo-1" || online.NodeClass != relay.NodeClassFoundation {
		t.Errorf("online row basics wrong: %+v", online)
	}
	if online.Endpoint != "203.0.113.5:443" || online.City != "Tokyo" || online.CountryCode != "JP" || online.Network != "AS64500 Example Hosting" || online.RelayVersion != "0.1.4" {
		t.Errorf("online row registry fields wrong: %+v", online)
	}
	if online.Successes != 9 || online.ActiveSessions != 3 || online.Clients != 4 {
		t.Errorf("online row telemetry fields wrong: %+v", online)
	}
	if online.RegisteredAt == nil || online.LastHeartbeatAt == nil {
		t.Errorf("online row should carry registry timestamps: %+v", online)
	}

	quiet := panel.Relays[1]
	if quiet.Endpoint != "[2001:db8::7]:8443" {
		t.Errorf("IPv6 endpoint = %q, want bracketed host:port", quiet.Endpoint)
	}
	if quiet.Sessions != 0 || quiet.Successes != 0 {
		t.Errorf("relay without telemetry should have zero counters: %+v", quiet)
	}

	gone := panel.Relays[2]
	if gone.Online {
		t.Errorf("relay-gone should be offline")
	}
	if gone.NodeClass != relay.NodeClassVolunteer {
		t.Errorf("offline row should keep the retained class, got %q", gone.NodeClass)
	}
	if gone.Failures != 7 || gone.TopFailureReason != "timeout" || gone.LastSeenAt == nil {
		t.Errorf("offline row telemetry fields wrong: %+v", gone)
	}
	if gone.Endpoint != "" || gone.RegisteredAt != nil || gone.LastHeartbeatAt != nil {
		t.Errorf("offline row must not invent registry fields: %+v", gone)
	}
}

// The response must stay bounded no matter how wide the attested history is:
// offline rows cap at maxOfflineRelayRows (busiest kept) while the totals keep
// counting every offline relay, including active sessions past the cap.
func TestBuildRelaysPanelCapsOfflineRows(t *testing.T) {
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	descriptors := []relay.Descriptor{{
		ID: "relay-online", NodeClass: relay.NodeClassFoundation,
		PublicHost: "203.0.113.5", PublicPort: 443, MaxSessions: 100,
	}}
	overflow := maxOfflineRelayRows + 5
	stats := relayTelemetryStats{ActiveClients: 1}
	for index := range overflow {
		stats.Relays = append(stats.Relays, relayStatRow{
			RelayID:        fmt.Sprintf("relay-offline-%04d", index),
			NodeClass:      relay.NodeClassVolunteer,
			ActiveSessions: index,
			LastSeenAt:     now.Add(-time.Minute),
		})
	}

	panel := buildRelaysPanel(descriptors, stats, RankingInputs{}, false, now, 24*time.Hour)

	if panel.Totals.OfflineRelays != overflow {
		t.Fatalf("offline total = %d, want %d (totals must not be capped)", panel.Totals.OfflineRelays, overflow)
	}
	// 0+1+…+(overflow-1), including the rows the cap hides.
	if want := overflow * (overflow - 1) / 2; panel.Totals.ActiveSessions != want {
		t.Fatalf("active sessions total = %d, want %d", panel.Totals.ActiveSessions, want)
	}
	if len(panel.Relays) != 1+maxOfflineRelayRows {
		t.Fatalf("rows = %d, want 1 online + %d offline", len(panel.Relays), maxOfflineRelayRows)
	}
	kept := make(map[string]bool, len(panel.Relays))
	for _, row := range panel.Relays {
		kept[row.RelayID] = true
	}
	if !kept[fmt.Sprintf("relay-offline-%04d", overflow-1)] {
		t.Errorf("busiest offline relay was dropped by the cap")
	}
	if kept["relay-offline-0000"] {
		t.Errorf("quietest offline relay should be the one the cap hides")
	}
}

// rankSpeedTests must truncate like every other relay-keyed panel — anonymous
// telemetry can name a fresh relay ID per speed test — and break Mbps ties by
// relay ID so both backends keep the same rows.
func TestRankSpeedTestsCapsAndBreaksTies(t *testing.T) {
	var speedTests []speedTestSummary
	for index := range 12 {
		speedTests = append(speedTests, speedTestSummary{
			RelayID:     fmt.Sprintf("relay-%02d", index),
			Tests:       1,
			AverageMbps: float64(10 * index),
		})
	}
	speedTests = append(speedTests, speedTestSummary{RelayID: "relay-tie-b", Tests: 1, AverageMbps: 110})
	speedTests = append(speedTests, speedTestSummary{RelayID: "relay-tie-a", Tests: 1, AverageMbps: 110})

	ranked := rankSpeedTests(speedTests)

	if len(ranked) != 10 {
		t.Fatalf("ranked length = %d, want 10", len(ranked))
	}
	if ranked[0].RelayID != "relay-11" {
		t.Errorf("fastest relay = %q, want relay-11", ranked[0].RelayID)
	}
	// The 110 Mbps tie resolves lexicographically: relay-tie-a then relay-tie-b.
	if ranked[1].RelayID != "relay-tie-a" || ranked[2].RelayID != "relay-tie-b" {
		t.Errorf("tie order = %q, %q, want relay-tie-a then relay-tie-b", ranked[1].RelayID, ranked[2].RelayID)
	}
}

func TestDashboardRelaysEndpointAndPage(t *testing.T) {
	now := time.Now().UTC()
	store := NewStore()
	registered, err := store.Register(relay.RegisterRequest{
		Label: "tokyo-1", NodeClass: relay.NodeClassFoundation,
		PublicHost: "203.0.113.5", PublicPort: 443,
		MaxSessions: 100, MaxMbps: 500, RelayVersion: "0.1.4", PunchCapable: true,
	}, now, time.Hour)
	if err != nil {
		t.Fatalf("register relay: %v", err)
	}
	if err := store.UpdateGeo(registered.ID, registered.LeaseToken, RelayGeo{GeoLocation: relay.GeoLocation{City: "Tokyo", Country: "Japan", CountryCode: "JP"}, Network: "AS64500 Example Hosting"}); err != nil {
		t.Fatalf("update geo: %v", err)
	}
	// A second registered relay whose only window telemetry is unstamped, as
	// if received during a lease gap: its live registration must keep the row.
	gapRelay, err := store.Register(relay.RegisterRequest{
		Label: "nagoya-gap", NodeClass: relay.NodeClassVolunteer,
		PublicHost: "198.51.100.9", PublicPort: 443, MaxSessions: 50, MaxMbps: 100,
	}, now, time.Hour)
	if err != nil {
		t.Fatalf("register gap relay: %v", err)
	}

	telemetry := &dashboardTelemetryStore{}
	if err := telemetry.WriteTelemetry(t.Context(), []TelemetryRecord{
		relayStatRecord(now.Add(-10*time.Minute), relay.NodeClassFoundation, "e1", "connection_succeeded", "c1", "s1", registered.ID, nil, nil),
		relayStatRecord(now.Add(-30*time.Second), relay.NodeClassFoundation, "e2", "session_heartbeat", "c1", "s1", registered.ID, nil, nil),
		relayStatRecord(now.Add(-15*time.Minute), relay.NodeClassVolunteer, "e3", "relay_attempt_failed", "c2", "s2", "relay_offline", map[string]string{"error_type": "timeout"}, nil),
		relayStatRecord(now.Add(-5*time.Minute), "", "e4", "connection_succeeded", "c3", "s3", gapRelay.ID, nil, nil),
		relayStatRecord(now.Add(-4*time.Minute), "", "e5", "connection_succeeded", "c4", "s4", "relay_bogus", nil, nil),
	}); err != nil {
		t.Fatalf("write telemetry: %v", err)
	}

	server := NewServer(store, Config{SigningSeed: testSigningSeed(), TelemetrySink: telemetry, TelemetryReader: telemetry, DashboardToken: "secret-token"})

	// Unauthenticated: the API answers 401, the page redirects to login.
	apiRequest := httptest.NewRequest(http.MethodGet, "/admin/api/dashboard/relays", nil)
	apiResponse := httptest.NewRecorder()
	server.ServeHTTP(apiResponse, apiRequest)
	if apiResponse.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated API = %d, want 401", apiResponse.Code)
	}
	pageRequest := httptest.NewRequest(http.MethodGet, "/admin/dashboard/relays", nil)
	pageResponse := httptest.NewRecorder()
	server.ServeHTTP(pageResponse, pageRequest)
	if pageResponse.Code != http.StatusSeeOther || pageResponse.Header().Get("Location") != "/admin/dashboard/login" {
		t.Fatalf("unauthenticated page = %d → %q, want redirect to login", pageResponse.Code, pageResponse.Header().Get("Location"))
	}

	login := postLogin(server, "secret-token")
	if login.Code != http.StatusSeeOther {
		t.Fatalf("login failed: %d", login.Code)
	}
	cookie := login.Result().Cookies()[0]

	get := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		return response
	}

	badWindow := get("/admin/api/dashboard/relays?window=2h")
	if badWindow.Code != http.StatusBadRequest {
		t.Fatalf("invalid window = %d, want 400", badWindow.Code)
	}

	response := get("/admin/api/dashboard/relays?window=24h")
	if response.Code != http.StatusOK {
		t.Fatalf("relays API failed: %d: %s", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var panel relaysPanelResponse
	if err := json.Unmarshal(response.Body.Bytes(), &panel); err != nil {
		t.Fatalf("decode relays response: %v", err)
	}
	if panel.Totals.OnlineRelays != 2 || panel.Totals.FoundationRelays != 1 || panel.Totals.VolunteerRelays != 1 || panel.Totals.OfflineRelays != 1 {
		t.Fatalf("totals = %+v, want 2 online (1 foundation, 1 volunteer) and 1 offline", panel.Totals)
	}
	if panel.Totals.ActiveSessions != 1 || panel.Totals.ConnectedClients != 1 {
		t.Errorf("active sessions/connected clients = %d/%d, want 1/1", panel.Totals.ActiveSessions, panel.Totals.ConnectedClients)
	}
	if len(panel.Relays) != 3 {
		t.Fatalf("expected 3 rows (relay_bogus filtered), got %d: %+v", len(panel.Relays), panel.Relays)
	}
	online := panel.Relays[0]
	if online.RelayID != registered.ID || !online.Online || online.Label != "tokyo-1" || online.City != "Tokyo" || online.Network != "AS64500 Example Hosting" || online.RelayVersion != "0.1.4" {
		t.Errorf("online row wrong: %+v", online)
	}
	if online.Successes != 1 || online.ActiveSessions != 1 || online.ActiveClients != 1 {
		t.Errorf("online row telemetry wrong: %+v", online)
	}
	// The gap relay's unstamped telemetry survives because it is registered;
	// its class comes from the live descriptor.
	gap := panel.Relays[1]
	if gap.RelayID != gapRelay.ID || !gap.Online || gap.NodeClass != relay.NodeClassVolunteer || gap.Successes != 1 || gap.Sessions != 1 {
		t.Errorf("gap relay row wrong: %+v", gap)
	}
	offline := panel.Relays[2]
	if offline.RelayID != "relay_offline" || offline.Online || offline.NodeClass != relay.NodeClassVolunteer || offline.Failures != 1 || offline.TopFailureReason != "timeout" {
		t.Errorf("offline row wrong: %+v", offline)
	}

	// The page itself renders behind the same session, with the shared CSP.
	page := get("/admin/dashboard/relays")
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "<h1>Relays</h1>") {
		t.Fatalf("relays page failed: %d", page.Code)
	}
	if page.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("relays page missing CSP header")
	}
}

// Every dashboard page carries the sidebar: links to every page, the current
// one marked, and the footer's build-identity placeholders.
func TestDashboardPagesCrossLink(t *testing.T) {
	for name, page := range map[string][]byte{"overview": dashboardHTML, "relays": relaysHTML, "users": usersHTML} {
		for _, needle := range []string{`href="/admin/dashboard"`, `href="/admin/dashboard/relays"`, `href="/admin/dashboard/users"`, `aria-current="page"`, `action="/admin/dashboard/logout"`, versionPlaceholder, revisionPlaceholder} {
			if !strings.Contains(string(page), needle) {
				t.Errorf("%s page lacks %q", name, needle)
			}
		}
	}
}
