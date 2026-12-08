package broker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"openrung/internal/relay"
)

type dashboardTelemetryStore struct {
	records   []TelemetryRecord
	appRollup telemetryAppRollup
}

// WriteTelemetry mirrors the real sinks: application_connection events fold
// into the hourly rollup instead of being stored, so parity tests that feed
// both backends the same batch exercise identical top-apps semantics.
func (s *dashboardTelemetryStore) WriteTelemetry(_ context.Context, records []TelemetryRecord) error {
	appCounts := make(telemetryAppConnectionBatchCounter)
	for _, record := range records {
		if record.Event.Event == telemetryAppConnectionEvent {
			s.appRollup.add(
				telemetryAppRollupHour(record, time.Now().UTC()),
				record.Event.Application,
				appCounts.take(record.Event),
			)
			continue
		}
		s.records = append(s.records, record)
	}
	return nil
}

func (s *dashboardTelemetryStore) AppConnectionCounts(now time.Time, window time.Duration) map[string]int {
	return s.appRollup.countsIn(now, window)
}

func (s *dashboardTelemetryStore) TelemetryRecords(since time.Time) []TelemetryRecord {
	var records []TelemetryRecord
	for _, record := range s.records {
		if !record.Event.OccurredAt.Before(since) {
			records = append(records, record)
		}
	}
	return records
}

func TestApplyRelayLabelsCoversAllRelayViews(t *testing.T) {
	ov := telemetryOverview{
		TopRelays:    []relaySummary{{RelayID: "relay_a"}, {RelayID: "relay_x"}},
		ActiveRelays: []countSummary{{Name: "relay_a", Count: 3}, {Name: "relay_x", Count: 1}},
		SpeedTests:   []speedTestSummary{{RelayID: "relay_a"}},
	}
	applyRelayDisplays(&ov, map[string]relayDisplay{"relay_a": {Label: "proud-falcon", NodeClass: relay.NodeClassFoundation}})

	if ov.TopRelays[0].Label != "proud-falcon" {
		t.Errorf("top_relays label = %q, want proud-falcon", ov.TopRelays[0].Label)
	}
	if ov.ActiveRelays[0].Label != "proud-falcon" {
		t.Errorf("active_by_relay label = %q, want proud-falcon", ov.ActiveRelays[0].Label)
	}
	if ov.ActiveRelays[0].Name != "relay_a" {
		t.Errorf("active_by_relay should keep the id in Name, got %q", ov.ActiveRelays[0].Name)
	}
	if ov.SpeedTests[0].Label != "proud-falcon" {
		t.Errorf("speed_tests label = %q, want proud-falcon", ov.SpeedTests[0].Label)
	}
	if ov.ActiveRelays[1].Label != "" {
		t.Errorf("unmatched relay should stay unlabeled, got %q", ov.ActiveRelays[1].Label)
	}
}

func TestDashboardRoutesDisabledWithoutToken(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), TelemetrySink: &dashboardTelemetryStore{}})
	request := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", response.Code)
	}
}

func TestDashboardLoginOverviewAndLogout(t *testing.T) {
	store := &dashboardTelemetryStore{}
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), TelemetrySink: store, TelemetryReader: store, DashboardToken: "secret-token"})

	bad := postLogin(server, "wrong")
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("expected invalid login to return 401, got %d", bad.Code)
	}
	login := postLogin(server, "secret-token")
	if login.Code != http.StatusSeeOther {
		t.Fatalf("expected login redirect, got %d: %s", login.Code, login.Body.String())
	}
	cookies := login.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected login cookie: %+v", cookies)
	}

	dashboardRequest := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	dashboardRequest.AddCookie(cookies[0])
	dashboardResponse := httptest.NewRecorder()
	server.ServeHTTP(dashboardResponse, dashboardRequest)
	if dashboardResponse.Code != http.StatusOK || !strings.Contains(dashboardResponse.Body.String(), "<h1>Overview</h1>") {
		t.Fatalf("dashboard failed: %d", dashboardResponse.Code)
	}

	scriptRequest := httptest.NewRequest(http.MethodGet, "/admin/dashboard/dashboard.js", nil)
	scriptRequest.AddCookie(cookies[0])
	scriptResponse := httptest.NewRecorder()
	server.ServeHTTP(scriptResponse, scriptRequest)
	if scriptResponse.Code != http.StatusOK || !strings.HasPrefix(scriptResponse.Header().Get("Content-Type"), "text/javascript") || !strings.Contains(scriptResponse.Body.String(), "function donut(") {
		t.Fatalf("dashboard script failed: %d %q", scriptResponse.Code, scriptResponse.Header().Get("Content-Type"))
	}
	anonymousScript := httptest.NewRecorder()
	server.ServeHTTP(anonymousScript, httptest.NewRequest(http.MethodGet, "/admin/dashboard/dashboard.js", nil))
	if anonymousScript.Code == http.StatusOK {
		t.Fatal("dashboard script must require a dashboard session")
	}

	overviewRequest := httptest.NewRequest(http.MethodGet, "/admin/api/dashboard/overview?window=24h", nil)
	overviewRequest.AddCookie(cookies[0])
	overviewResponse := httptest.NewRecorder()
	server.ServeHTTP(overviewResponse, overviewRequest)
	if overviewResponse.Code != http.StatusOK {
		t.Fatalf("overview failed: %d: %s", overviewResponse.Code, overviewResponse.Body.String())
	}

	logoutRequest := httptest.NewRequest(http.MethodPost, "/admin/dashboard/logout", nil)
	logoutRequest.AddCookie(cookies[0])
	logoutResponse := httptest.NewRecorder()
	server.ServeHTTP(logoutResponse, logoutRequest)
	if logoutResponse.Code != http.StatusSeeOther || logoutResponse.Result().Cookies()[0].MaxAge != -1 {
		t.Fatalf("unexpected logout response: %d", logoutResponse.Code)
	}
}

// Every page footer names the running build: the configured version and an
// abbreviated revision, HTML-escaped, with "dev" standing in when unset.
func TestDashboardPagesShowBrokerVersion(t *testing.T) {
	store := &dashboardTelemetryStore{}
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), TelemetrySink: store, TelemetryReader: store, DashboardToken: "secret-token", Version: "1.2.3", Revision: "0123456789abcdef-dirty"})
	cookie := postLogin(server, "secret-token").Result().Cookies()[0]
	for _, path := range []string{"/admin/dashboard", "/admin/dashboard/relays"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		body := response.Body.String()
		if !strings.Contains(body, "<b>1.2.3</b>") || !strings.Contains(body, "0123456-dirty") || strings.Contains(body, versionPlaceholder) {
			t.Errorf("%s footer lacks the build identity", path)
		}
	}
	login := httptest.NewRecorder()
	server.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/admin/dashboard/login", nil))
	if !strings.Contains(login.Body.String(), "broker 1.2.3 0123456-dirty") {
		t.Errorf("login page lacks the build identity")
	}
	// The sign-in page links the favicon, so it loads without a session.
	if !strings.Contains(login.Body.String(), `href="/admin/dashboard/favicon.svg"`) {
		t.Errorf("login page does not link the favicon")
	}
	icon := httptest.NewRecorder()
	server.ServeHTTP(icon, httptest.NewRequest(http.MethodGet, "/admin/dashboard/favicon.svg", nil))
	if icon.Code != http.StatusOK || icon.Header().Get("Content-Type") != "image/svg+xml" || !strings.HasPrefix(icon.Body.String(), "<svg") {
		t.Errorf("favicon not served: %d %q", icon.Code, icon.Header().Get("Content-Type"))
	}

	unset := newDashboardServer("secret", newTelemetryReaderQuerier(store))
	if got := string(unset.renderPage([]byte("v=" + versionPlaceholder + " r=" + revisionPlaceholder))); got != "v=dev r=" {
		t.Errorf("unset build identity rendered %q", got)
	}
	escaped := newDashboardServer("secret", newTelemetryReaderQuerier(store))
	escaped.version = "<x>"
	if got := string(escaped.renderPage([]byte(versionPlaceholder))); got != "&lt;x&gt;" {
		t.Errorf("version not escaped: %q", got)
	}
}

func TestShortRevision(t *testing.T) {
	for in, want := range map[string]string{"": "", "unknown": "", "abc": "abc", "0123456789abcdef": "0123456", "0123456789abcdef-dirty": "0123456-dirty", "release-tag": "release-tag"} {
		if got := shortRevision(in); got != want {
			t.Errorf("shortRevision(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDashboardAPIResponsesSetNoStore(t *testing.T) {
	store := &dashboardTelemetryStore{}
	dashboard := newDashboardServer("secret", newTelemetryReaderQuerier(store))
	now := time.Date(2026, 6, 21, 12, 0, 0, 0, time.UTC)
	dashboard.now = func() time.Time { return now }
	dashboard.sessions["valid"] = now.Add(time.Hour)

	// The dashboard's data changes every few seconds; a cached API response is
	// what forced users to hard-reload to see fresh numbers.
	cases := []struct {
		name    string
		path    string
		handler http.HandlerFunc
	}{
		{"overview", "/admin/api/dashboard/overview?window=24h", dashboard.overview},
		{"sessions", "/admin/api/dashboard/sessions?window=24h", dashboard.listSessions},
	}
	for _, tc := range cases {
		request := httptest.NewRequest(http.MethodGet, tc.path, nil)
		request.AddCookie(&http.Cookie{Name: dashboardCookieName, Value: "valid"})
		response := httptest.NewRecorder()
		dashboard.requireAuth(tc.handler).ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d", tc.name, response.Code)
		}
		if got := response.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", tc.name, got)
		}
	}
}

func TestDashboardRejectsExpiredSessionAndInvalidWindow(t *testing.T) {
	store := &dashboardTelemetryStore{}
	dashboard := newDashboardServer("secret", newTelemetryReaderQuerier(store))
	now := time.Date(2026, 6, 21, 12, 0, 0, 0, time.UTC)
	dashboard.now = func() time.Time { return now }
	dashboard.sessions["expired"] = now.Add(-time.Second)

	expiredRequest := httptest.NewRequest(http.MethodGet, "/admin/api/dashboard/overview", nil)
	expiredRequest.AddCookie(&http.Cookie{Name: dashboardCookieName, Value: "expired"})
	expiredResponse := httptest.NewRecorder()
	dashboard.requireAuth(dashboard.overview).ServeHTTP(expiredResponse, expiredRequest)
	if expiredResponse.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired session, got %d", expiredResponse.Code)
	}

	dashboard.sessions["valid"] = now.Add(time.Hour)
	invalidRequest := httptest.NewRequest(http.MethodGet, "/admin/api/dashboard/overview?window=30d", nil)
	invalidRequest.AddCookie(&http.Cookie{Name: dashboardCookieName, Value: "valid"})
	invalidResponse := httptest.NewRecorder()
	dashboard.requireAuth(dashboard.overview).ServeHTTP(invalidResponse, invalidRequest)
	if invalidResponse.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid window, got %d", invalidResponse.Code)
	}
}

func TestDashboardWindow(t *testing.T) {
	day := 24 * time.Hour
	for raw, want := range map[string]time.Duration{"": day, "1h": time.Hour, "24h": day, "7d": 7 * day, "14d": 14 * day, "31d": 31 * day} {
		if got, ok := dashboardWindow(raw); !ok || got != want {
			t.Fatalf("dashboardWindow(%q) = %s, %t; want %s", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"30d", "2h", "1d", "32d"} {
		if _, ok := dashboardWindow(raw); ok {
			t.Fatalf("dashboardWindow(%q) accepted", raw)
		}
	}
}

// The windows past a week bucket the trend by UTC day; the in-memory store
// answers them with the days it retains.
func TestBuildTelemetryOverviewLongWindowTrendIsDaily(t *testing.T) {
	now := time.Date(2026, 6, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	records := []TelemetryRecord{
		dashboardRecord(now.Add(-3*day), "a", "connection_attempted", "client-1", "session-1", "relay-1", nil, nil),
		dashboardRecord(now.Add(-3*day+5*time.Hour), "b", "connection_attempted", "client-2", "session-2", "relay-1", nil, nil),
	}
	overview := buildTelemetryOverview(records, nil, now, 14*day)
	if len(overview.Trend) != 15 || !overview.Trend[0].Time.Equal(now.Add(-14*day).Truncate(day)) {
		t.Fatalf("14d trend = %d buckets from %v, want 15 daily buckets", len(overview.Trend), overview.Trend[0].Time)
	}
	if got := overview.Trend[11]; !got.Time.Equal(now.Add(-3*day).Truncate(day)) || got.Attempts != 2 {
		t.Fatalf("bucket 11 = %+v, want both attempts on their UTC day", got)
	}
	if hourly := buildTelemetryOverview(records, nil, now, 7*day); len(hourly.Trend) != 7*24+1 {
		t.Fatalf("7d trend = %d buckets, want hourly", len(hourly.Trend))
	}
}

func TestBuildTelemetryOverview(t *testing.T) {
	now := time.Date(2026, 6, 21, 12, 30, 0, 0, time.UTC)
	clientOneAttributes := map[string]string{
		"android_api": "37", "country": "US", "city": "Austin",
		"isp": "Google Fiber Inc.", "organization": "Google Fiber Inc", "asn": "AS16591",
		"device_manufacturer": "Google", "device_model": "Pixel 7", "app_version": "1.4.0",
	}
	records := []TelemetryRecord{
		dashboardRecord(now.Add(-30*time.Minute), "attempt-1", "connection_attempted", "client-1", "session-1", "", clientOneAttributes, nil),
		dashboardRecord(now.Add(-29*time.Minute), "success-1", "connection_succeeded", "client-1", "session-1", "relay-1", withAccess(clientOneAttributes, "granted", "access"), nil),
		dashboardRecord(now.Add(-15*time.Minute), "failover-1", "relay_failover", "client-1", "session-1", "relay-2", clientOneAttributes, map[string]int64{"relay_tcp_ms": 25}),
		// A legacy stored application_connection record under its own client and
		// session: it must be skipped entirely (not stored anymore, and skipped
		// when read back from old files), so neither total below counts it.
		dashboardRecord(now.Add(-20*time.Minute), "app-1", "application_connection", "client-legacy", "session-legacy", "relay-1", clientOneAttributes, nil),
		dashboardRecord(now.Add(-time.Minute), "heartbeat-1", "session_heartbeat", "client-1", "session-1", "relay-1", clientOneAttributes, map[string]int64{"connected_duration_ms": 60_000, "session_duration_ms": 1_740_000}),
		dashboardRecord(now.Add(-10*time.Minute), "attempt-2", "connection_attempted", "client-2", "session-2", "", map[string]string{"android_api": "35", "country": "CA", "city": "Toronto", "organization": "Fallback Network", "asn": "AS64500"}, nil),
		dashboardRecord(now.Add(-9*time.Minute), "failure-2", "connection_failed", "client-2", "session-2", "", map[string]string{"failure_stage": "broker_fetch", "country": "CA", "city": "Toronto", "organization": "Fallback Network", "asn": "AS64500", "access_outcome": "unsupported"}, nil),
		// A third session from a client that predates the access attributes:
		// it counts in neither access panel.
		dashboardRecord(now.Add(-8*time.Minute), "attempt-3", "connection_attempted", "client-3", "session-3", "", nil, nil),
		dashboardRecord(now.Add(-7*time.Minute), "success-3", "connection_succeeded", "client-3", "session-3", "relay-1", nil, nil),
		dashboardRecord(now.Add(-5*time.Minute), "speed-1", "speed_test_completed", "client-1", "session-1", "relay-1", nil, map[string]int64{"download_mbps_milli": 42500, "time_to_first_byte_ms": 100}),
	}
	overview := buildTelemetryOverview(records, map[string]int{"com.example.app": 1}, now, time.Hour)
	if overview.Totals.Clients != 3 || overview.Totals.Sessions != 3 || overview.Totals.Attempts != 3 || overview.Totals.Successes != 2 || overview.Totals.Failures != 1 {
		t.Fatalf("unexpected totals: %+v", overview.Totals)
	}
	if overview.Totals.SuccessRate != 2.0/3.0 {
		t.Fatalf("expected a two-thirds success rate, got %f", overview.Totals.SuccessRate)
	}
	var trendSuccesses int
	for _, point := range overview.Trend {
		trendSuccesses += point.Successes
	}
	if trendSuccesses != 2 {
		t.Fatalf("failover must not inflate connection trend successes: %+v", overview.Trend)
	}
	// Access panels: one granted success, one unsupported failure, and the
	// attribute-less session counts in neither; sources cover successes only.
	if countByName(overview.AccessOutcomes, "granted") != 1 || countByName(overview.AccessOutcomes, "unsupported") != 1 || len(overview.AccessOutcomes) != 2 {
		t.Fatalf("unexpected access outcomes: %+v", overview.AccessOutcomes)
	}
	if countByName(overview.RelaySources, "access") != 1 || len(overview.RelaySources) != 1 {
		t.Fatalf("unexpected relay sources: %+v", overview.RelaySources)
	}
	if overview.Totals.ActiveClients != 1 || overview.Totals.ActiveSessions != 1 {
		t.Fatalf("unexpected active totals: %+v", overview.Totals)
	}
	if len(overview.ActiveCities) != 1 || overview.ActiveCities[0].Name != "Austin" || len(overview.ActiveISPs) != 1 || overview.ActiveISPs[0].Name != "Google Fiber Inc." {
		t.Fatalf("unexpected active breakdowns: cities=%+v isps=%+v", overview.ActiveCities, overview.ActiveISPs)
	}
	if len(overview.TopCountries) != 2 || overview.TopCountries[0].Count != 1 {
		t.Fatalf("countries should count unique sessions: %+v", overview.TopCountries)
	}
	if len(overview.TopCities) != 2 || overview.TopCities[0].Count != 1 {
		t.Fatalf("cities should count unique sessions: %+v", overview.TopCities)
	}
	if len(overview.TopISPs) != 2 || overview.TopISPs[0].Count != 1 {
		t.Fatalf("ISPs should count unique sessions: %+v", overview.TopISPs)
	}
	if len(overview.TopApps) != 1 || overview.TopApps[0].Name != "com.example.app" {
		t.Fatalf("unexpected app ranking: %+v", overview.TopApps)
	}
	if len(overview.SpeedTests) != 1 || overview.SpeedTests[0].AverageMbps != 42.5 {
		t.Fatalf("unexpected speed summary: %+v", overview.SpeedTests)
	}
	var firstSession, secondSession sessionSummary
	for _, session := range overview.Recent {
		switch session.SessionID {
		case "session-1":
			firstSession = session
		case "session-2":
			secondSession = session
		}
	}
	if firstSession.OperatingSystem != "Android (API 37)" || firstSession.City != "Austin" || firstSession.ISP != "Google Fiber Inc." || firstSession.Organization != "Google Fiber Inc" || firstSession.ASN != "AS16591" {
		t.Fatalf("unexpected enriched session: %+v", firstSession)
	}
	if firstSession.DeviceInfo != "Google Pixel 7 · Android (API 37)" || firstSession.AppVersion != "1.4.0" {
		t.Fatalf("unexpected device info: info=%q version=%q", firstSession.DeviceInfo, firstSession.AppVersion)
	}
	if !firstSession.Active || firstSession.LastHeartbeatAt == nil {
		t.Fatalf("expected first session to be active: %+v", firstSession)
	}
	// Active session has no connection_ended yet; duration comes from the heartbeat.
	if firstSession.DurationMS != 1_740_000 {
		t.Fatalf("expected running duration from heartbeat, got %d", firstSession.DurationMS)
	}
	if secondSession.ISP != "Fallback Network" {
		t.Fatalf("expected organization ISP fallback, got %+v", secondSession)
	}
	// The overview no longer serializes its session list; the dashboard reads
	// sessions from the dedicated endpoint. Recent stays populated in memory so
	// the in-memory querier can page from it, but it must not appear in the JSON.
	if len(overview.Recent) == 0 {
		t.Fatal("expected the in-memory session list to stay populated for pagination")
	}
	encoded, err := json.Marshal(overview)
	if err != nil || strings.Contains(string(encoded), "recent_sessions") {
		t.Fatalf("recent_sessions must be omitted from overview JSON: %v %s", err, encoded)
	}
}

// withAccess copies attrs with the access-path attributes added.
func withAccess(attrs map[string]string, outcome, source string) map[string]string {
	out := make(map[string]string, len(attrs)+2)
	for k, v := range attrs {
		out[k] = v
	}
	out["access_outcome"] = outcome
	if source != "" {
		out["relay_source"] = source
	}
	return out
}

func TestOSFamilyCountsMergesVersions(t *testing.T) {
	got := osFamilyCounts(map[string]int{
		"Android (API 34)": 3,
		"Android (API 31)": 2,
		"iOS 17.5":         4,
		"iOS 18.0":         1,
		"macOS (arm64)":    2,
		"macOS (amd64)":    1,
		"Windows (amd64)":  5,
		"Linux (arm64)":    1,
		"freebsd (amd64)":  1,
		"   ":              7,
	})
	want := map[string]int{"Android": 5, "iOS": 5, "macOS": 3, "Windows": 5, "Linux": 1, "freebsd": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("osFamilyCounts = %v, want %v", got, want)
	}
}

func TestDeviceInfoLabel(t *testing.T) {
	cases := []struct {
		name                        string
		manufacturer, model, osName string
		want                        string
	}{
		{"android", "Google", "Pixel 7", "Android (API 34)", "Google Pixel 7 · Android (API 34)"},
		{"ios", "Apple", "iPhone15,2", "iOS 17.5", "Apple iPhone15,2 · iOS 17.5"},
		{"brand in model deduped", "OnePlus", "OnePlus 9 Pro", "Android (API 33)", "OnePlus 9 Pro · Android (API 33)"},
		{"desktop has no hardware", "", "", "macOS (arm64)", "macOS (arm64)"},
		{"manufacturer only", "Samsung", "", "Android (API 31)", "Samsung · Android (API 31)"},
		{"model only", "", "SM-G991B", "Android (API 31)", "SM-G991B · Android (API 31)"},
		{"hardware without os", "Google", "Pixel 7", "", "Google Pixel 7"},
		{"nothing reported", "", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deviceInfoLabel(tc.manufacturer, tc.model, tc.osName); got != tc.want {
				t.Fatalf("deviceInfoLabel(%q, %q, %q) = %q, want %q", tc.manufacturer, tc.model, tc.osName, got, tc.want)
			}
		})
	}
}

func TestBuildTelemetryOverviewDerivesiOSDeviceInfo(t *testing.T) {
	now := time.Date(2026, 7, 7, 12, 30, 0, 0, time.UTC)
	attrs := map[string]string{
		"ios_version": "17.5", "device_manufacturer": "Apple", "device_model": "iPhone15,2", "app_version": "1.4.0",
	}
	records := []TelemetryRecord{
		dashboardRecord(now.Add(-time.Minute), "attempt", "connection_attempted", "client-ios", "session-ios", "", attrs, nil),
	}
	overview := buildTelemetryOverview(records, nil, now, time.Hour)
	if len(overview.Recent) != 1 {
		t.Fatalf("expected one session, got %d", len(overview.Recent))
	}
	session := overview.Recent[0]
	if session.OperatingSystem != "iOS 17.5" {
		t.Fatalf("expected iOS OS label, got %q", session.OperatingSystem)
	}
	if session.DeviceInfo != "Apple iPhone15,2 · iOS 17.5" {
		t.Fatalf("expected composed device info, got %q", session.DeviceInfo)
	}
}

func TestBuildTelemetryOverviewExpiresAndTerminatesHeartbeatSessions(t *testing.T) {
	now := time.Date(2026, 6, 22, 12, 30, 0, 0, time.UTC)
	expired := dashboardRecord(now.Add(-activeSessionTimeout-time.Second), "expired", "session_heartbeat", "client-1", "session-expired", "relay-1", nil, nil)
	active := dashboardRecord(now.Add(-time.Minute), "active", "session_heartbeat", "client-2", "session-active", "relay-1", nil, nil)
	terminalHeartbeat := dashboardRecord(now.Add(-time.Minute), "terminal-heartbeat", "session_heartbeat", "client-3", "session-terminal", "relay-1", nil, nil)
	terminal := dashboardRecord(now.Add(-30*time.Second), "terminal", "connection_ended", "client-3", "session-terminal", "relay-1", nil, nil)

	overview := buildTelemetryOverview([]TelemetryRecord{expired, active, terminalHeartbeat, terminal}, nil, now, time.Hour)
	if overview.Totals.ActiveSessions != 1 || overview.Totals.ActiveClients != 1 {
		t.Fatalf("expected only one active session: %+v", overview.Totals)
	}
	for _, session := range overview.Recent {
		if session.SessionID != "session-active" && session.Active {
			t.Fatalf("expired or terminal session marked active: %+v", session)
		}
	}
}

func TestBuildTelemetryOverviewHandlesMissingMetadataAndASNFallback(t *testing.T) {
	now := time.Date(2026, 6, 21, 12, 30, 0, 0, time.UTC)
	records := []TelemetryRecord{
		dashboardRecord(now.Add(-time.Minute), "missing", "connection_attempted", "client-1", "session-missing", "", nil, nil),
		dashboardRecord(now.Add(-time.Minute), "asn", "connection_attempted", "client-2", "session-asn", "", map[string]string{"asn": "AS64501"}, nil),
	}
	overview := buildTelemetryOverview(records, nil, now, time.Hour)
	if len(overview.TopCities) != 0 || len(overview.TopISPs) != 1 || overview.TopISPs[0].Name != "AS64501" {
		t.Fatalf("unexpected missing metadata aggregation: cities=%+v isps=%+v", overview.TopCities, overview.TopISPs)
	}
	for _, session := range overview.Recent {
		if session.SessionID == "session-missing" && (session.OperatingSystem != "" || session.City != "" || session.ISP != "") {
			t.Fatalf("missing metadata should stay optional: %+v", session)
		}
	}
}

func TestBuildTelemetryOverviewTracksSessionBytes(t *testing.T) {
	now := time.Date(2026, 7, 7, 12, 30, 0, 0, time.UTC)
	records := []TelemetryRecord{
		// Cumulative counters can arrive out of order; the largest value wins.
		dashboardRecord(now.Add(-2*time.Minute), "hb-2", "session_heartbeat", "client-1", "session-1", "relay-1", nil, map[string]int64{"bytes_sent": 2_000, "bytes_received": 9_000}),
		dashboardRecord(now.Add(-3*time.Minute), "hb-1", "session_heartbeat", "client-1", "session-1", "relay-1", nil, map[string]int64{"bytes_sent": 1_000, "bytes_received": 5_000}),
		dashboardRecord(now.Add(-time.Minute), "ended", "connection_ended", "client-1", "session-1", "relay-1", nil, map[string]int64{"bytes_sent": 2_500, "bytes_received": 9_500}),
		dashboardRecord(now.Add(-time.Minute), "no-bytes", "session_heartbeat", "client-2", "session-2", "relay-1", nil, nil),
	}
	overview := buildTelemetryOverview(records, nil, now, time.Hour)
	byID := make(map[string]sessionSummary)
	for _, session := range overview.Recent {
		byID[session.SessionID] = session
	}
	if got := byID["session-1"]; got.BytesSent != 2_500 || got.BytesReceived != 9_500 {
		t.Fatalf("session bytes = %d/%d, want 2500/9500", got.BytesSent, got.BytesReceived)
	}
	if got := byID["session-2"]; got.BytesSent != 0 || got.BytesReceived != 0 {
		t.Fatalf("session without traffic reporting should stay at zero: %+v", got)
	}
	encoded, err := json.Marshal(byID["session-2"])
	if err != nil || strings.Contains(string(encoded), "bytes_sent") {
		t.Fatalf("zero byte counts must be omitted from JSON: %v %s", err, encoded)
	}
}

func TestDashboardSessionsPagination(t *testing.T) {
	now := time.Date(2026, 7, 7, 12, 30, 0, 0, time.UTC)
	store := &dashboardTelemetryStore{}
	for i, id := range []string{"session-old", "session-mid", "session-new"} {
		at := now.Add(time.Duration(i-3) * time.Minute)
		record := dashboardRecord(at, id+"-event", "connection_succeeded", "client-"+id, id, "relay-1", nil, nil)
		if err := store.WriteTelemetry(context.Background(), []TelemetryRecord{record}); err != nil {
			t.Fatalf("write telemetry: %v", err)
		}
	}
	dashboard := newDashboardServer("secret", newTelemetryReaderQuerier(store))
	dashboard.now = func() time.Time { return now }
	dashboard.relayDisplays = func() map[string]relayDisplay {
		return map[string]relayDisplay{"relay-1": {Label: "proud-falcon", NodeClass: relay.NodeClassFoundation}}
	}
	dashboard.sessions["valid"] = now.Add(time.Hour)

	fetch := func(query string) (*httptest.ResponseRecorder, sessionsPage) {
		request := httptest.NewRequest(http.MethodGet, "/admin/api/dashboard/sessions?"+query, nil)
		request.AddCookie(&http.Cookie{Name: dashboardCookieName, Value: "valid"})
		response := httptest.NewRecorder()
		dashboard.requireAuth(dashboard.listSessions).ServeHTTP(response, request)
		var page sessionsPage
		if response.Code == http.StatusOK {
			if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
				t.Fatalf("decode sessions page: %v", err)
			}
		}
		return response, page
	}

	response, first := fetch("window=24h&offset=0&limit=2")
	if response.Code != http.StatusOK {
		t.Fatalf("sessions page failed: %d: %s", response.Code, response.Body.String())
	}
	if first.Total != 3 || len(first.Sessions) != 2 {
		t.Fatalf("unexpected first page: total=%d sessions=%d", first.Total, len(first.Sessions))
	}
	if first.Sessions[0].SessionID != "session-new" || first.Sessions[1].SessionID != "session-mid" {
		t.Fatalf("expected newest-first ordering, got %+v", first.Sessions)
	}
	if first.Sessions[0].RelayLabel != "proud-falcon" {
		t.Fatalf("expected relay label on paged sessions, got %+v", first.Sessions[0])
	}

	_, second := fetch("window=24h&offset=2&limit=2")
	if second.Total != 3 || len(second.Sessions) != 1 || second.Sessions[0].SessionID != "session-old" {
		t.Fatalf("unexpected second page: %+v", second)
	}

	_, beyond := fetch("window=24h&offset=50&limit=2")
	if beyond.Total != 3 || len(beyond.Sessions) != 0 || beyond.Offset != 3 {
		t.Fatalf("offset past the end should clamp and return no sessions: %+v", beyond)
	}

	_, sorted := fetch("window=24h&sort=session&order=asc&limit=2")
	if sorted.Sort != "session" || sorted.Order != "asc" || len(sorted.Sessions) != 2 || sorted.Sessions[0].SessionID != "session-mid" || sorted.Sessions[1].SessionID != "session-new" {
		t.Fatalf("unexpected sorted page: %+v", sorted)
	}
	if _, descending := fetch("window=24h&sort=session"); descending.Order != "desc" || descending.Sessions[0].SessionID != "session-old" {
		t.Fatalf("a sort without an order should descend: %+v", descending)
	}
	if first.Sort != "" || first.Order != "" {
		t.Fatalf("the default order should echo no sort: %+v", first)
	}

	for _, query := range []string{"window=30d", "offset=-1", "limit=0", "limit=101", "offset=abc", "sort=nope", "sort=session&order=up", "order=asc"} {
		if response, _ := fetch(query); response.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %q, got %d", query, response.Code)
		}
	}
}

func TestBuildTelemetryOverviewPrefersClientIPOverRelayTransportIP(t *testing.T) {
	now := time.Date(2026, 6, 22, 12, 30, 0, 0, time.UTC)
	clientSeen := dashboardRecord(now.Add(-time.Minute), "client-seen", "client_seen", "client-1", "session-1", "", nil, nil)
	clientSeen.SourceIP = "198.51.100.20"
	upload := dashboardRecord(now, "connected", "connection_succeeded", "client-1", "session-1", "relay-1", map[string]string{"client_ip": "198.51.100.20"}, nil)
	upload.SourceIP = "203.0.113.50"

	overview := buildTelemetryOverview([]TelemetryRecord{clientSeen, upload}, nil, now, time.Hour)
	if got := overview.Recent[0].SourceIP; got != "198.51.100.20" {
		t.Fatalf("expected pre-tunnel client IP, got %q", got)
	}
}

func TestBuildTelemetryOverviewSourceIPFallbacks(t *testing.T) {
	now := time.Date(2026, 6, 22, 12, 30, 0, 0, time.UTC)
	reported := dashboardRecord(now, "reported", "connection_succeeded", "client-1", "session-reported", "relay-1", map[string]string{"client_ip": "198.51.100.21"}, nil)
	reported.SourceIP = "203.0.113.50"
	transport := dashboardRecord(now, "transport", "connection_succeeded", "client-2", "session-transport", "relay-1", nil, nil)
	transport.SourceIP = "198.51.100.22"

	overview := buildTelemetryOverview([]TelemetryRecord{reported, transport}, nil, now, time.Hour)
	got := make(map[string]string)
	for _, session := range overview.Recent {
		got[session.SessionID] = session.SourceIP
	}
	if got["session-reported"] != "198.51.100.21" || got["session-transport"] != "198.51.100.22" {
		t.Fatalf("unexpected source IP fallbacks: %+v", got)
	}
}

func TestBuildTelemetryOverviewSurfacesFailureDiagnostics(t *testing.T) {
	now := time.Date(2026, 7, 9, 12, 30, 0, 0, time.UTC)
	records := []TelemetryRecord{
		dashboardRecord(now.Add(-3*time.Minute), "attempt", "connection_attempted", "client-1", "session-1", "", nil, nil),
		dashboardRecord(now.Add(-2*time.Minute), "failed", "connection_failed", "client-1", "session-1", "", map[string]string{
			"failure_stage": "handshake", "failure_reason": "timeout", "failure_detail": "dial tcp 10.0.0.1:443: i/o timeout",
		}, nil),
	}
	overview := buildTelemetryOverview(records, nil, now, time.Hour)
	session := recentByID(overview.Recent)["session-1"]
	if session.FailureStage != "handshake" || session.FailureReason != "timeout" || session.FailureDetail != "dial tcp 10.0.0.1:443: i/o timeout" {
		t.Fatalf("unexpected failure fields: %+v", session)
	}
	// The classified failure_reason is preferred over any error_type.
	if got := countByName(overview.FailureReasons, "handshake · timeout"); got != 1 {
		t.Fatalf("failure_reasons should key on 'handshake · timeout', got %+v", overview.FailureReasons)
	}
}

func TestBuildTelemetryOverviewFailureReasonFallsBackToErrorType(t *testing.T) {
	now := time.Date(2026, 7, 9, 12, 30, 0, 0, time.UTC)
	// The shape mobile/CLI send today: failure_stage plus error_type, no
	// classified failure_reason yet.
	records := []TelemetryRecord{
		dashboardRecord(now.Add(-time.Minute), "failed", "connection_failed", "client-1", "session-1", "", map[string]string{
			"failure_stage": "broker_fetch", "error_type": "connection_refused",
		}, nil),
	}
	overview := buildTelemetryOverview(records, nil, now, time.Hour)
	session := recentByID(overview.Recent)["session-1"]
	if session.FailureStage != "broker_fetch" || session.FailureReason != "connection_refused" {
		t.Fatalf("expected error_type fallback, got %+v", session)
	}
	if session.FailureDetail != "" {
		t.Fatalf("failure detail should stay empty, got %q", session.FailureDetail)
	}
	if got := countByName(overview.FailureReasons, "broker_fetch · connection_refused"); got != 1 {
		t.Fatalf("panel key should use error_type fallback, got %+v", overview.FailureReasons)
	}
}

func TestBuildTelemetryOverviewFailureWithoutAttributes(t *testing.T) {
	now := time.Date(2026, 7, 9, 12, 30, 0, 0, time.UTC)
	records := []TelemetryRecord{
		dashboardRecord(now.Add(-time.Minute), "failed", "connection_failed", "client-1", "session-1", "", nil, nil),
	}
	overview := buildTelemetryOverview(records, nil, now, time.Hour)
	session := recentByID(overview.Recent)["session-1"]
	if session.FailureStage != "" || session.FailureReason != "" || session.FailureDetail != "" {
		t.Fatalf("failure fields should stay empty, got %+v", session)
	}
	encoded, err := json.Marshal(session)
	if err != nil || strings.Contains(string(encoded), "failure_stage") || strings.Contains(string(encoded), "failure_reason") || strings.Contains(string(encoded), "failure_detail") {
		t.Fatalf("empty failure fields must be omitted from JSON: %v %s", err, encoded)
	}
	// Both the stage and reason fall back to "unknown".
	if got := countByName(overview.FailureReasons, "unknown · unknown"); got != 1 {
		t.Fatalf("panel should count 'unknown · unknown', got %+v", overview.FailureReasons)
	}
}

func TestBuildTelemetryOverviewRelayTopFailureReason(t *testing.T) {
	now := time.Date(2026, 7, 9, 12, 30, 0, 0, time.UTC)
	records := []TelemetryRecord{
		// relay-modal: timeout twice, connection_refused once → modal is timeout,
		// even though connection_refused sorts first. Count beats the tiebreak.
		dashboardRecord(now.Add(-6*time.Minute), "m1", "relay_attempt_failed", "client-1", "session-1", "relay-modal", map[string]string{"error_type": "timeout"}, nil),
		dashboardRecord(now.Add(-5*time.Minute), "m2", "relay_attempt_failed", "client-2", "session-2", "relay-modal", map[string]string{"error_type": "timeout"}, nil),
		dashboardRecord(now.Add(-4*time.Minute), "m3", "relay_attempt_failed", "client-3", "session-3", "relay-modal", map[string]string{"failure_reason": "connection_refused"}, nil),
		// relay-tie: one of each → lexicographically smallest reason wins.
		dashboardRecord(now.Add(-3*time.Minute), "t1", "relay_attempt_failed", "client-4", "session-4", "relay-tie", map[string]string{"error_type": "timeout"}, nil),
		dashboardRecord(now.Add(-2*time.Minute), "t2", "relay_attempt_failed", "client-5", "session-5", "relay-tie", map[string]string{"error_type": "connection_refused"}, nil),
		// relay-clean only succeeded, so it has no failure reason to report.
		dashboardRecord(now.Add(-time.Minute), "ok", "connection_succeeded", "client-6", "session-6", "relay-clean", nil, nil),
	}
	overview := buildTelemetryOverview(records, nil, now, time.Hour)
	byRelay := make(map[string]relaySummary)
	for _, relay := range overview.TopRelays {
		byRelay[relay.RelayID] = relay
	}
	if got := byRelay["relay-modal"].TopFailureReason; got != "timeout" {
		t.Fatalf("modal relay reason = %q, want timeout", got)
	}
	if got := byRelay["relay-tie"].TopFailureReason; got != "connection_refused" {
		t.Fatalf("tie should resolve to the lexicographically smallest reason, got %q", got)
	}
	if got := byRelay["relay-clean"].TopFailureReason; got != "" {
		t.Fatalf("relay without failed attempts should have no top failure reason, got %q", got)
	}
}

func recentByID(sessions []sessionSummary) map[string]sessionSummary {
	byID := make(map[string]sessionSummary, len(sessions))
	for _, session := range sessions {
		byID[session.SessionID] = session
	}
	return byID
}

func countByName(counts []countSummary, name string) int {
	for _, count := range counts {
		if count.Name == name {
			return count.Count
		}
	}
	return 0
}

func postLogin(server http.Handler, token string) *httptest.ResponseRecorder {
	form := url.Values{"token": {token}}
	request := httptest.NewRequest(http.MethodPost, "/admin/dashboard/login", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func dashboardRecord(at time.Time, eventID, event, clientID, sessionID, relayID string, attributes map[string]string, measurements map[string]int64) TelemetryRecord {
	return TelemetryRecord{ReceivedAt: at, SourceIP: "203.0.113.20", Event: TelemetryEvent{
		SchemaVersion: 1, EventID: eventID, Event: event, OccurredAt: at,
		ClientID: clientID, SessionID: sessionID, RelayID: relayID,
		Attributes: attributes, Measurements: measurements,
	}}
}

// Every relay-keyed view must carry the node class so the UI can render
// "name (class)" beside each relay, including relays with no operator label
// (whose views fall back to the relay ID for the name).
func TestApplyRelayDisplaysCoversNodeClassEverywhere(t *testing.T) {
	ov := telemetryOverview{
		TopRelays:    []relaySummary{{RelayID: "relay_f"}, {RelayID: "relay_v"}, {RelayID: "relay_none"}},
		ActiveRelays: []countSummary{{Name: "relay_f", Count: 3}, {Name: "relay_v", Count: 1}},
		SpeedTests:   []speedTestSummary{{RelayID: "relay_f"}, {RelayID: "relay_v"}},
		// Non-relay rankings share countSummary and must stay class-free.
		TopCities: []countSummary{{Name: "Tokyo", Count: 5}},
		TopISPs:   []countSummary{{Name: "ExampleNet", Count: 2}},
	}
	applyRelayDisplays(&ov, map[string]relayDisplay{
		"relay_f": {Label: "sleepy-falcon", NodeClass: relay.NodeClassFoundation},
		"relay_v": {Label: "fast-lizard", NodeClass: relay.NodeClassVolunteer},
		// Unlabeled but attested: the class must still surface.
		"relay_none": {NodeClass: relay.NodeClassFoundation},
	})

	if ov.TopRelays[0].NodeClass != relay.NodeClassFoundation || ov.TopRelays[1].NodeClass != relay.NodeClassVolunteer {
		t.Errorf("top_relays node_class = %q/%q, want foundation/volunteer", ov.TopRelays[0].NodeClass, ov.TopRelays[1].NodeClass)
	}
	if ov.ActiveRelays[0].NodeClass != relay.NodeClassFoundation || ov.ActiveRelays[1].NodeClass != relay.NodeClassVolunteer {
		t.Errorf("active_by_relay node_class = %q/%q, want foundation/volunteer", ov.ActiveRelays[0].NodeClass, ov.ActiveRelays[1].NodeClass)
	}
	if ov.SpeedTests[0].NodeClass != relay.NodeClassFoundation || ov.SpeedTests[1].NodeClass != relay.NodeClassVolunteer {
		t.Errorf("speed_tests node_class = %q/%q, want foundation/volunteer", ov.SpeedTests[0].NodeClass, ov.SpeedTests[1].NodeClass)
	}
	// An unlabeled relay keeps the ID as its name but still shows the class.
	if ov.TopRelays[2].Label != "" || ov.TopRelays[2].NodeClass != relay.NodeClassFoundation {
		t.Errorf("unlabeled relay: label=%q node_class=%q, want empty/foundation", ov.TopRelays[2].Label, ov.TopRelays[2].NodeClass)
	}
	// City/ISP rankings reuse countSummary; they must never gain a class.
	if ov.TopCities[0].NodeClass != "" || ov.TopISPs[0].NodeClass != "" {
		t.Errorf("non-relay rankings gained a node_class: cities=%q isps=%q", ov.TopCities[0].NodeClass, ov.TopISPs[0].NodeClass)
	}
}

func TestApplySessionRelayDisplaysSetsNodeClass(t *testing.T) {
	sessions := []sessionSummary{{RelayID: "relay_f"}, {RelayID: "relay_v"}, {RelayID: ""}}
	applySessionRelayDisplays(sessions, map[string]relayDisplay{
		"relay_f": {Label: "sleepy-falcon", NodeClass: relay.NodeClassFoundation},
		"relay_v": {Label: "fast-lizard", NodeClass: relay.NodeClassVolunteer},
	})

	if sessions[0].RelayLabel != "sleepy-falcon" || sessions[0].RelayNodeClass != relay.NodeClassFoundation {
		t.Errorf("session 0 = %q/%q, want sleepy-falcon/foundation", sessions[0].RelayLabel, sessions[0].RelayNodeClass)
	}
	if sessions[1].RelayNodeClass != relay.NodeClassVolunteer {
		t.Errorf("session 1 node_class = %q, want volunteer", sessions[1].RelayNodeClass)
	}
	// A session with no relay must not render a stray "( )" suffix.
	if sessions[2].RelayNodeClass != "" {
		t.Errorf("relayless session gained node_class %q", sessions[2].RelayNodeClass)
	}
}

func TestRecordedRelayClassSurvivesMissingActiveDescriptor(t *testing.T) {
	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	record := func(eventID, event string, at time.Time, measurements map[string]int64) TelemetryRecord {
		return TelemetryRecord{
			ReceivedAt:     at,
			RelayNodeClass: relay.NodeClassFoundation,
			Event: TelemetryEvent{
				SchemaVersion: 1,
				EventID:       eventID,
				Event:         event,
				OccurredAt:    at,
				ClientID:      "client-1",
				SessionID:     "session-1",
				RelayID:       "relay-expired",
				Measurements:  measurements,
			},
		}
	}
	ov := buildTelemetryOverview([]TelemetryRecord{
		record("success", "connection_succeeded", now.Add(-2*time.Minute), nil),
		record("heartbeat", "session_heartbeat", now.Add(-time.Minute), nil),
		record("speed", "speed_test_completed", now.Add(-30*time.Second), map[string]int64{"download_mbps_milli": 50_000}),
	}, nil, now, 24*time.Hour)

	// The active descriptor map no longer contains relay-expired. Including a
	// different relay makes applyRelayDisplays traverse every row; it must not
	// clear the class retained with telemetry.
	applyRelayDisplays(&ov, map[string]relayDisplay{
		"relay-other": {Label: "other", NodeClass: relay.NodeClassVolunteer},
	})
	applySessionRelayDisplays(ov.Recent, map[string]relayDisplay{
		"relay-other": {Label: "other", NodeClass: relay.NodeClassVolunteer},
	})

	if len(ov.TopRelays) != 1 || ov.TopRelays[0].NodeClass != relay.NodeClassFoundation {
		t.Fatalf("top relay lost recorded class: %+v", ov.TopRelays)
	}
	if len(ov.ActiveRelays) != 1 || ov.ActiveRelays[0].NodeClass != relay.NodeClassFoundation {
		t.Fatalf("active relay lost recorded class: %+v", ov.ActiveRelays)
	}
	if len(ov.SpeedTests) != 1 || ov.SpeedTests[0].NodeClass != relay.NodeClassFoundation {
		t.Fatalf("speed test lost recorded class: %+v", ov.SpeedTests)
	}
	if len(ov.Recent) != 1 || ov.Recent[0].RelayNodeClass != relay.NodeClassFoundation {
		t.Fatalf("session lost recorded class: %+v", ov.Recent)
	}
}

func TestDashboardRelayClassHasVisibleAccessibleMarker(t *testing.T) {
	// The shared stylesheet styles the marker on every page that loads it;
	// the shared script renders it.
	if !strings.Contains(string(dashboardCSS), ".relay-class-marker{") {
		t.Fatal("shared stylesheet is missing the relay class marker style")
	}
	for name, html := range map[string]string{"overview": string(dashboardHTML), "relays": string(relaysHTML)} {
		if !strings.Contains(html, `href="/admin/dashboard/dashboard.css"`) {
			t.Fatalf("%s page does not load the shared stylesheet", name)
		}
	}
	script := string(dashboardJS)
	for _, required := range []string{"relay-class-marker", "'FND':'VOL'", `aria-label="${esc(cls)} relay"`} {
		if !strings.Contains(script, required) {
			t.Fatalf("dashboard script is missing relay class marker fragment %q", required)
		}
	}
}

// The resolver must carry both the label and the class straight off the
// descriptor, including for unlabeled relays.
func TestRelayDisplayResolverCarriesLabelAndClass(t *testing.T) {
	store := NewStore()
	now := time.Now().UTC()

	fnd := validRegisterRequest()
	fnd.Label = "sleepy-falcon"
	fnd.NodeClass = relay.NodeClassFoundation
	fndDesc, err := store.Register(fnd, now, time.Minute)
	if err != nil {
		t.Fatalf("register foundation relay: %v", err)
	}
	vol := validRegisterRequest()
	vol.PublicHost = "2001:db8::77"
	vol.Label = ""
	volDesc, err := store.Register(vol, now, time.Minute)
	if err != nil {
		t.Fatalf("register volunteer relay: %v", err)
	}

	displays := relayDisplayResolver(store)()
	if got := displays[fndDesc.ID]; got.Label != "sleepy-falcon" || got.NodeClass != relay.NodeClassFoundation {
		t.Errorf("foundation display = %+v, want sleepy-falcon/foundation", got)
	}
	if got := displays[volDesc.ID]; got.Label != "" || got.NodeClass != relay.NodeClassVolunteer {
		t.Errorf("unlabeled volunteer display = %+v, want empty label/volunteer class", got)
	}
}

// A column sort puts sessions without a value last in either direction and
// keeps the default order among ties; every key has a Postgres definition.
func TestSortSessions(t *testing.T) {
	at := func(minutes int) time.Time { return time.Date(2026, 6, 24, 12, minutes, 0, 0, time.UTC) }
	sessions := []sessionSummary{ // default order: newest last-seen first
		{SessionID: "a", LastSeenAt: at(4), DurationMS: 50, City: "Lyon", Country: "France", Status: "succeeded"},
		{SessionID: "b", LastSeenAt: at(3), Status: "failed"},
		{SessionID: "c", LastSeenAt: at(2), DurationMS: 900, Country: "Chile", Status: "succeeded", Active: true},
		{SessionID: "d", LastSeenAt: at(1), DurationMS: 50, City: "Lyon", Country: "France", Status: "succeeded"},
	}
	for name, want := range map[string]string{
		"duration asc":  "adcb",
		"duration desc": "cadb",
		"location asc":  "cadb",
		"location desc": "adcb",
		"session desc":  "dcba",
		// The status column sorts by its badge: active, ended, failed.
		"status asc":  "cadb",
		"status desc": "badc",
		" asc":        "abcd",
	} {
		key, direction, _ := strings.Cut(name, " ")
		sorted := append([]sessionSummary{}, sessions...)
		sortSessions(sorted, sessionSort{Key: key, Desc: direction == "desc"})
		var got string
		for _, session := range sorted {
			got += session.SessionID
		}
		if got != want {
			t.Errorf("%s: order %s, want %s", name, got, want)
		}
	}
	for key := range sessionSortKeys {
		if _, ok := sessionSortSQL[key]; !ok || !strings.Contains(sessionSortNames, key) {
			t.Errorf("sort key %q lacks a Postgres definition or its name in the error message", key)
		}
	}
	if len(sessionSortSQL) != len(sessionSortKeys) {
		t.Errorf("sessionSortSQL has %d keys, sessionSortKeys %d", len(sessionSortSQL), len(sessionSortKeys))
	}
}
