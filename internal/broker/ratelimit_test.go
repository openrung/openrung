package broker

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIPRateLimiterEnforcesBurstThenRefills(t *testing.T) {
	current := time.Date(2026, 7, 6, 12, 0, 0, 0, time.UTC)
	limiter := newIPRateLimiter(1, 2, 10)
	limiter.now = func() time.Time { return current }

	if !limiter.allow("203.0.113.1") || !limiter.allow("203.0.113.1") {
		t.Fatal("expected burst of 2 to be allowed")
	}
	if limiter.allow("203.0.113.1") {
		t.Fatal("expected third immediate request to be denied")
	}

	current = current.Add(1500 * time.Millisecond)
	if !limiter.allow("203.0.113.1") {
		t.Fatal("expected refill to allow a request after 1.5s at 1/s")
	}
	if limiter.allow("203.0.113.1") {
		t.Fatal("expected partial refill to deny a second request")
	}
}

func TestIPRateLimiterIsolatesSources(t *testing.T) {
	current := time.Date(2026, 7, 6, 12, 0, 0, 0, time.UTC)
	limiter := newIPRateLimiter(1, 1, 10)
	limiter.now = func() time.Time { return current }

	if !limiter.allow("203.0.113.1") {
		t.Fatal("first source should be allowed")
	}
	if limiter.allow("203.0.113.1") {
		t.Fatal("first source should be exhausted")
	}
	if !limiter.allow("203.0.113.2") {
		t.Fatal("second source must have its own bucket")
	}
}

func TestIPRateLimiterFailsOpenWhenTableFull(t *testing.T) {
	current := time.Date(2026, 7, 6, 12, 0, 0, 0, time.UTC)
	limiter := newIPRateLimiter(1, 1, 2)
	limiter.now = func() time.Time { return current }

	limiter.allow("203.0.113.1")
	limiter.allow("203.0.113.2")

	if !limiter.allow("203.0.113.3") || !limiter.allow("203.0.113.3") {
		t.Fatal("untracked sources must fail open when the table is full")
	}
	if limiter.allow("203.0.113.1") {
		t.Fatal("tracked sources must stay limited while the table is full")
	}
}

func TestIPRateLimiterSweepsIdleBuckets(t *testing.T) {
	current := time.Date(2026, 7, 6, 12, 0, 0, 0, time.UTC)
	limiter := newIPRateLimiter(1, 1, 1)
	limiter.now = func() time.Time { return current }

	if !limiter.allow("203.0.113.1") {
		t.Fatal("first source should be allowed")
	}

	// After the idle source has fully refilled it is safe to forget, freeing
	// its slot for a new source, which then gets tracked (not fail-open).
	current = current.Add(2 * time.Second)
	if !limiter.allow("203.0.113.2") {
		t.Fatal("new source should claim the swept slot")
	}
	if limiter.allow("203.0.113.2") {
		t.Fatal("new source must be tracked and limited, not failed open")
	}
}

func TestWSSTicketRateKeySeparatesClientsBehindSharedSource(t *testing.T) {
	resolver := newClientIPResolver(nil)
	key := wssTicketRateKey(resolver)
	request := func(clientID string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/wss/tickets", nil)
		r.RemoteAddr = "203.0.113.9:44321"
		if clientID != "" {
			r.Header.Set("X-OpenRung-Client-ID", clientID)
		}
		return r
	}
	first := key(request("client-1"))
	second := key(request("client-2"))
	if first == second || first == "203.0.113.9" || second == "203.0.113.9" {
		t.Fatalf("valid client keys were not separated and pseudonymized: %q / %q", first, second)
	}
	if got := key(request("")); got != "203.0.113.9" {
		t.Fatalf("missing client ID key = %q, want source fallback", got)
	}
	for _, invalid := range []string{" client", "client\nother", string(make([]byte, 129))} {
		if got := key(request(invalid)); got != "203.0.113.9" {
			t.Fatalf("invalid client ID key = %q, want source fallback", got)
		}
	}

	fromIPv6 := func(remote string) string {
		r := request("client-1")
		r.RemoteAddr = remote
		return key(r)
	}
	if fromIPv6("[2001:db8:1:2::1]:1000") != fromIPv6("[2001:db8:1:2:ffff::9]:1000") {
		t.Fatal("one client has a budget per address of its IPv6 /64")
	}
}

func TestWSSTicketRateLimiterDoesNotCollapseSharedSourceClients(t *testing.T) {
	limiter := newIPRateLimiter(1, 1, 10)
	resolver := newClientIPResolver(nil)
	hits := 0
	handler := rateLimitedBy(limiter, wssTicketRateKey(resolver), 10, func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusNoContent)
	})
	request := func(clientID string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/wss/tickets", nil)
		r.RemoteAddr = "203.0.113.9:44321"
		r.Header.Set("X-OpenRung-Client-ID", clientID)
		return r
	}
	for _, test := range []struct {
		clientID string
		want     int
	}{
		{clientID: "client-1", want: http.StatusNoContent},
		{clientID: "client-1", want: http.StatusTooManyRequests},
		{clientID: "client-2", want: http.StatusNoContent},
	} {
		recorder := httptest.NewRecorder()
		handler(recorder, request(test.clientID))
		if recorder.Code != test.want {
			t.Fatalf("client %q status = %d, want %d", test.clientID, recorder.Code, test.want)
		}
	}
	if hits != 2 {
		t.Fatalf("handler hits = %d, want one request for each client", hits)
	}
}

// Every public budget counts one IPv6 /64, like one IPv4 address, as a source.
// Only a relay's heartbeats and lease polls count by the full address.
func TestServerRateLimitsGroupIPv6Sources(t *testing.T) {
	once := RateLimit{PerSecond: 0.001, Burst: 1}
	for endpoint, grouped := range map[string]bool{
		"GET /api/v1/relays":               true,
		"POST /api/v1/telemetry/events":    true,
		"POST /api/v1/users/challenge":     true,
		"POST /api/v1/users/auth":          true,
		"POST /api/v1/access":              true,
		"POST /api/v1/relays/register":     true,
		"POST /api/v1/relays/id/heartbeat": false,
		"GET /api/v1/relays/id/leases":     false,
	} {
		t.Run(endpoint, func(t *testing.T) {
			server := NewServer(NewStore(), Config{
				SigningSeed:   testSigningSeed(),
				UserTokenKey:  testUserTokenKey(),
				TelemetrySink: &memoryTelemetrySink{},
				RateLimits:    RateLimits{RelayList: once, Telemetry: once, UserAuth: once, Access: once, RelayRegistration: once},
			})
			method, path, _ := strings.Cut(endpoint, " ")
			for _, test := range []struct {
				remote  string
				limited bool
			}{
				{remote: "[2001:db8:1:2::1]:1000"},
				{remote: "[2001:db8:1:2::1]:1001", limited: true},
				{remote: "[2001:db8:1:2:ffff::9]:1000", limited: grouped},
				{remote: "[2001:db8:1:3::1]:1000"},
				{remote: "203.0.113.1:1000"},
				{remote: "[::ffff:203.0.113.1]:1000", limited: true},
				{remote: "203.0.113.2:1000"},
			} {
				request := httptest.NewRequest(method, path, nil)
				request.RemoteAddr = test.remote
				recorder := httptest.NewRecorder()
				server.ServeHTTP(recorder, request)
				if limited := recorder.Code == http.StatusTooManyRequests; limited != test.limited {
					t.Fatalf("%s: status %d, want limited = %v", test.remote, recorder.Code, test.limited)
				}
			}
		})
	}
}

// The speed-test download is gone: the route must not be served.
func TestServerDoesNotServeSpeedTest(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/speed-test?bytes=10", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for the removed speed test, got %d", recorder.Code)
	}
}

func TestServerRateLimitsTelemetry(t *testing.T) {
	const burst = 3
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), TelemetrySink: &memoryTelemetrySink{}, RateLimits: RateLimits{Telemetry: RateLimit{PerSecond: 0.001, Burst: burst}}})

	status := 0
	for index := 0; index < burst+1; index++ {
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/telemetry/events", nil))
		status = recorder.Code
		if index < burst && status == http.StatusTooManyRequests {
			t.Fatalf("request %d inside burst unexpectedly limited", index+1)
		}
	}
	if status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 past the burst, got %d", status)
	}
}

func TestParseRateLimit(t *testing.T) {
	for _, test := range []struct {
		value string
		want  RateLimit
		ok    bool
	}{
		{value: "", want: RateLimit{}, ok: true},
		{value: "2:30", want: RateLimit{PerSecond: 2, Burst: 30}, ok: true},
		{value: " 0.25 : 4 ", want: RateLimit{PerSecond: 0.25, Burst: 4}, ok: true},
		{value: "2"},
		{value: "0:30"},
		{value: "-1:30"},
		{value: "NaN:30"},
		{value: "Inf:30"},
		{value: "2:0"},
		{value: "2:x"},
	} {
		got, err := ParseRateLimit(test.value)
		if (err == nil) != test.ok || got != test.want {
			t.Errorf("ParseRateLimit(%q) = %+v, %v; want %+v, ok=%v", test.value, got, err, test.want, test.ok)
		}
	}
}

func TestRateLimitsWithDefaultsKeepsOverrides(t *testing.T) {
	override := RateLimit{PerSecond: 0.5, Burst: 7}
	got := RateLimits{RelayList: override}.withDefaults()
	if got.RelayList != override {
		t.Fatalf("relay list limit = %+v, want override %+v", got.RelayList, override)
	}
	if want := (RateLimit{PerSecond: defaultTelemetryRatePerSecond, Burst: defaultTelemetryBurst}); got.Telemetry != want {
		t.Fatalf("telemetry limit = %+v, want default %+v", got.Telemetry, want)
	}
}

func TestRateLimitedRetryAfterCoversConfiguredRefill(t *testing.T) {
	for _, test := range []struct {
		name  string
		limit RateLimit
		want  string
	}{
		{name: "slow refill", limit: RateLimit{PerSecond: 0.05, Burst: 1}, want: "20"},
		{name: "fast refill keeps floor", limit: RateLimit{PerSecond: 2, Burst: 1}, want: "10"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), RateLimits: RateLimits{RelayList: test.limit}})
			var recorder *httptest.ResponseRecorder
			for range 2 {
				recorder = httptest.NewRecorder()
				server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
			}
			if recorder.Code != http.StatusTooManyRequests {
				t.Fatalf("second request status = %d, want 429", recorder.Code)
			}
			if got := recorder.Header().Get("Retry-After"); got != test.want {
				t.Fatalf("Retry-After = %q, want %q", got, test.want)
			}
		})
	}
}
