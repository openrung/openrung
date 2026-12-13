// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"
	"github.com/openrung/openrung/connectcore/discovery"
)

// Intercepts for fakeAccessBroker: ways one request can go wrong.

// hangRoute never answers a request to route; it returns when the client
// gives up. The server only notices that once the request body is read.
func hangRoute(route string) func(string, http.ResponseWriter, *http.Request) bool {
	return func(got string, _ http.ResponseWriter, r *http.Request) bool {
		if got != route {
			return false
		}
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return true
	}
}

// resetRoute closes the connection of a request to route without answering.
func resetRoute(route string) func(string, http.ResponseWriter, *http.Request) bool {
	return func(got string, w http.ResponseWriter, _ *http.Request) bool {
		if got != route {
			return false
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return true
	}
}

// statusRoute answers the first `times` requests to route with status (and
// Retry-After when retryAfter is not empty); times < 0 means every request.
func statusRoute(route string, status int, retryAfter string, times int) func(string, http.ResponseWriter, *http.Request) bool {
	var answered atomic.Int64
	return func(got string, w http.ResponseWriter, _ *http.Request) bool {
		if got != route || (times >= 0 && answered.Add(1) > int64(times)) {
			return false
		}
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		return true
	}
}

// useFronts makes the engine's access exchange fail over across these fake
// brokers, in order, in place of the production front policy.
func (e *accessEngine) useFronts(brokers ...*fakeAccessBroker) {
	e.accessFrontsFor = func(accessFront) []accessFront {
		fronts := make([]accessFront, len(brokers))
		for i, broker := range brokers {
			fronts[i] = accessFront{url: broker.srv.URL}
		}
		return fronts
	}
}

// wantAccessDetail checks the failover attributes of a terminal connect
// event; "" means the attribute must be absent.
func wantAccessDetail(t *testing.T, event brokerapi.TelemetryEvent, fronts, stage, kind string) {
	t.Helper()
	for key, want := range map[string]string{
		"access_fronts_tried":  fronts,
		"access_failure_stage": stage,
		"access_failure_kind":  kind,
	} {
		if got := event.Attributes[key]; got != want {
			t.Errorf("%s = %q, want %q (attributes %v)", key, got, want, event.Attributes)
		}
	}
}

func renewalsSeen(broker *fakeAccessBroker) int {
	renewals := 0
	for _, request := range broker.accessRequests() {
		if request.RelayID != "" && request.Limit == 1 {
			renewals++
		}
	}
	return renewals
}

// One failed request on the front that won discovery does not cost the
// connect its per-user access: the exchange moves to the next front, and
// that front is the one renewals go to afterwards.
func TestAccessFailsOverToAnotherFront(t *testing.T) {
	for name, tc := range map[string]struct {
		intercept   func(string, http.ResponseWriter, *http.Request) bool
		stage, kind string
	}{
		"challenge times out": {hangRoute("challenge"), accessStageChallenge, accessKindTimeout},
		"auth times out":      {hangRoute("auth"), accessStageAuth, accessKindTimeout},
		"access is reset":     {resetRoute("access"), accessStageAccess, accessKindTransport},
		"access answers 502":  {statusRoute("access", http.StatusBadGateway, "", -1), accessStageAccess, accessKindStatus5xx},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
			first := newFakeAccessBroker(t, clock.Now, relays...)
			second := newFakeAccessBroker(t, clock.Now, relays...)
			first.intercept = tc.intercept
			e := newAccessEngine(t, first, relays...)
			e.useClock(clock)
			e.useFronts(first, second)
			e.accessTryTimeout = 150 * time.Millisecond

			if err := e.Connect("https://configured.example", "", ""); err != nil {
				t.Fatal(err)
			}
			waitForStatus(t, e.Engine, StatusConnected)
			if runs := e.tunnelRuns(); len(runs) != 1 || runs[0] != second.lease("relay-a").credential {
				t.Fatalf("tunnel credentials = %v, want the second front's lease", runs)
			}
			if got := len(second.accessRequests()); got != 1 {
				t.Fatalf("second front saw %d access requests, want 1", got)
			}
			if e.public.Load() != 1 {
				t.Fatalf("public list fetched %d times, want the one front race", e.public.Load())
			}
			event := awaitEvent(t, first, "connection_succeeded", accessOutcomeGranted, relaySourceAccess)
			wantAccessDetail(t, event, "2", tc.stage, tc.kind)

			// The front that answered is pinned: the renewal goes there.
			for i := 0; i < 400 && renewalsSeen(second) == 0; i++ {
				waitUntil(t, "the lease renewer to wait", func() bool { return clock.pending() > 0 || renewalsSeen(second) > 0 })
				clock.Advance(30 * time.Second)
			}
			if renewalsSeen(second) == 0 || renewalsSeen(first) != 0 {
				t.Fatalf("renewals: first front %d, second front %d, want them on the second", renewalsSeen(first), renewalsSeen(second))
			}
			_ = e.Disconnect()
			waitIdle(t, e.Engine)
		})
	}
}

// A recovery starts at the pinned front; when that front has stopped
// answering it moves to another one without racing the public list first.
func TestAccessRecoveryFailsOverFromThePinnedFront(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	first := newFakeAccessBroker(t, time.Now, relays...)
	second := newFakeAccessBroker(t, time.Now, relays...)
	e := newAccessEngine(t, first, relays...)
	e.useFronts(first, second)
	var failing atomic.Bool
	e.healthTick = 5 * time.Millisecond
	e.healthProbe = func(ctx context.Context, proxyPort int) error {
		if failing.Load() && len(e.tunnelRuns()) == 1 {
			return errors.New("probe timeout")
		}
		return nil
	}

	if err := e.Connect("https://configured.example", "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, e.Engine, StatusConnected)
	if len(first.accessRequests()) != 1 || second.hits.Load() != 0 {
		t.Fatalf("first connect: first front %d access requests, second front %d requests", len(first.accessRequests()), second.hits.Load())
	}
	first.set(func() { first.intercept = resetRoute("access") })
	failing.Store(true)
	waitUntil(t, "the recovered tunnel", func() bool { return len(e.tunnelRuns()) == 2 })
	waitForStatus(t, e.Engine, StatusConnected)
	if got := len(second.accessRequests()); got != 1 {
		t.Fatalf("second front saw %d access requests, want the recovery's", got)
	}
	if runs := e.tunnelRuns(); runs[1] != second.lease("relay-a").credential {
		t.Fatalf("tunnel credentials = %v, want the second front's lease after recovery", runs)
	}
	if e.public.Load() != 1 {
		t.Fatalf("public list fetched %d times, want no race during the recovery", e.public.Load())
	}
	_ = e.Disconnect()
	waitIdle(t, e.Engine)
}

// An answer every front would repeat ends the exchange on the front that
// gave it: no other front is asked.
func TestAccessDoesNotFailOverAfterATerminalAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		setup       func(*fakeAccessBroker)
		status      Status
		outcome     string
		stage, kind string
	}{
		"disabled": {
			func(b *fakeAccessBroker) { b.disabled = true },
			StatusFailed, accessOutcomeDenied, accessStageAuth, accessKindStatus4xx,
		},
		"disabled on the access request": {
			func(b *fakeAccessBroker) { b.intercept = statusRoute("access", http.StatusForbidden, "", -1) },
			StatusFailed, accessOutcomeDenied, accessStageAccess, accessKindStatus4xx,
		},
		"enrollment refused": {
			func(b *fakeAccessBroker) { b.datacenter = true },
			StatusConnected, accessOutcomeEnrollmentRefused, accessStageAuth, accessKindStatus4xx,
		},
		"no endpoints": {
			func(b *fakeAccessBroker) { b.noEndpoints = true },
			StatusConnected, accessOutcomeUnsupported, accessStageChallenge, accessKindStatus4xx,
		},
		"rate limited": {
			func(b *fakeAccessBroker) { b.intercept = statusRoute("access", http.StatusTooManyRequests, "30", -1) },
			StatusConnected, accessOutcomeRateLimited, accessStageAccess, accessKindRateLimited,
		},
	} {
		t.Run(name, func(t *testing.T) {
			relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
			first := newFakeAccessBroker(t, time.Now, relays...)
			second := newFakeAccessBroker(t, time.Now, relays...)
			tc.setup(first)
			e := newAccessEngine(t, first, relays...)
			e.useFronts(first, second)

			if err := e.Connect("https://configured.example", "", ""); err != nil {
				t.Fatal(err)
			}
			waitForStatus(t, e.Engine, tc.status)
			name, source := "connection_failed", ""
			if tc.status == StatusConnected {
				name, source = "connection_succeeded", relaySourcePublic
			}
			event := awaitEvent(t, first, name, tc.outcome, source)
			wantAccessDetail(t, event, "1", tc.stage, tc.kind)
			if got := second.hits.Load(); got != 0 {
				t.Fatalf("the second front was asked %d times after a terminal answer", got)
			}
			if tc.status == StatusConnected {
				_ = e.Disconnect()
			}
			waitIdle(t, e.Engine)
		})
	}
}

// A front in the mode that does not authenticate the exact endpoint is
// skipped wherever the front list came from: the exchange goes on with the
// next one and does not count it as tried.
func TestAccessSkipsAnUnboundFrontDuringFailover(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	first := newFakeAccessBroker(t, time.Now, relays...)
	second := newFakeAccessBroker(t, time.Now, relays...)
	first.intercept = resetRoute("challenge")
	e := newAccessEngine(t, first, relays...)
	e.accessFrontsFor = func(accessFront) []accessFront {
		return []accessFront{{url: first.srv.URL}, {url: brokerapi.AzureBrokerURL}, {url: second.srv.URL}}
	}

	if err := e.Connect("https://configured.example", "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, e.Engine, StatusConnected)
	event := awaitEvent(t, first, "connection_succeeded", accessOutcomeGranted, relaySourceAccess)
	wantAccessDetail(t, event, "2", accessStageChallenge, accessKindTransport)
	if strings.Contains(e.sink.logLines(), "requires TLS authentication of the exact broker endpoint") {
		t.Fatalf("the unbound front was asked and refused instead of skipped:\n%s", e.sink.logLines())
	}
	_ = e.Disconnect()
	waitIdle(t, e.Engine)
}

// The production front policy, checked on its own: the first front leads,
// the other built-in fronts follow in discovery order in the mode that
// authenticates the exact endpoint, and a custom broker stays alone.
func TestAccessFailoverFrontsFollowTheDiscoveryPolicy(t *testing.T) {
	defaults := brokerapi.DefaultBrokerURLs()
	for _, start := range defaults {
		first := accessFront{url: start, azureSNI: brokerapi.EndpointUnboundBrokerFront(start)}
		fronts := accessFailoverFronts(first)
		if len(fronts) != len(defaults) || fronts[0] != first {
			t.Fatalf("fronts from %s = %+v, want it first and every built-in front once", start, fronts)
		}
		var rest []string
		for _, front := range fronts {
			if front.unbound() {
				t.Fatalf("fronts from %s include %s in the unbound mode", start, front.url)
			}
			if accessTokenScopeFor(front.url) != accessTokenScopeFor(start) {
				t.Fatalf("fronts from %s include %s, another broker's front", start, front.url)
			}
			if front != first {
				rest = append(rest, front.url)
			}
		}
		want := slices.DeleteFunc(slices.Clone(defaults), func(u string) bool { return u == start })
		if !slices.Equal(rest, want) {
			t.Fatalf("fronts after %s = %v, want discovery order %v", start, rest, want)
		}
	}

	custom := accessFront{url: "https://broker.example"}
	if got := accessFailoverFronts(custom); !slices.Equal(got, []accessFront{custom, custom}) {
		t.Fatalf("fronts for a custom broker = %+v, want it alone, tried twice", got)
	}
}

// stubBrokerHTTP sends every broker request of the engine (access, telemetry)
// through fn instead of the network.
func stubBrokerHTTP(t *testing.T, s *Engine, fn func(*http.Request) (*http.Response, error)) {
	t.Helper()
	s.SocketProtector = &recordingProtector{}
	s.brokerHTTPClient().Transport = discoveryOrderTransport(fn)
	t.Cleanup(func() {
		s.protectedHTTP.mu.Lock()
		defer s.protectedHTTP.mu.Unlock()
		s.protectedHTTP.releaseLocked()
	})
}

// brokerHTTPRecorder is a stubBrokerHTTP handler: it stores uploaded
// telemetry, records every other request as "path host" (with " (SNI)" when
// Azure's hostname-verified mode was selected), and answers those through
// answer.
type brokerHTTPRecorder struct {
	mu     sync.Mutex
	calls  []string
	events []brokerapi.TelemetryEvent
	answer func(*http.Request) (*http.Response, error)
}

func (rec *brokerHTTPRecorder) roundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/api/v1/telemetry/events" {
		var batch struct {
			Events []brokerapi.TelemetryEvent `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&batch)
		rec.mu.Lock()
		rec.events = append(rec.events, batch.Events...)
		rec.mu.Unlock()
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	}
	mode := ""
	if brokerapi.AzureSNIRequested(r.Context()) && brokerapi.EndpointUnboundBrokerFront(r.URL.String()) {
		mode = " (SNI)"
	}
	rec.mu.Lock()
	rec.calls = append(rec.calls, r.URL.Path+" "+r.URL.Host+mode)
	rec.mu.Unlock()
	return rec.answer(r)
}

func (rec *brokerHTTPRecorder) event(name string) (brokerapi.TelemetryEvent, bool) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, event := range rec.events {
		if event.Event == name {
			return event, true
		}
	}
	return brokerapi.TelemetryEvent{}, false
}

func (rec *brokerHTTPRecorder) requests() []string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return slices.Clone(rec.calls)
}

func hostOf(t *testing.T, raw string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Host
}

// With the production policy and the built-in fronts, an exchange that fails
// everywhere asks each front once, in discovery order starting with the
// winner, and never asks a front in the unbound mode.
func TestAccessFailoverAsksTheBuiltInFrontsInOrder(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	s, _ := newLadderService(t, func() []brokerapi.RelayDescriptor { return relays })
	s.Key = newMemoryKey(t)
	winner := brokerapi.DefaultBrokerURL
	s.fetchRelays = func(ctx context.Context, brokerURL string, limit int, clientID, sessionID string) (discovery.Fetch, error) {
		return discovery.Fetch{BrokerURL: winner, Response: listOf(relays...)}, nil
	}
	rec := &brokerHTTPRecorder{answer: func(r *http.Request) (*http.Response, error) {
		return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
	}}
	stubBrokerHTTP(t, s, rec.roundTrip)

	if err := s.Connect(winner, "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, StatusConnected)
	var event brokerapi.TelemetryEvent
	waitUntil(t, "the connection_succeeded event", func() bool {
		var ok bool
		event, ok = rec.event("connection_succeeded")
		return ok
	})
	if got := event.Attributes["access_outcome"]; got != accessOutcomeError {
		t.Fatalf("access_outcome = %q, want %q", got, accessOutcomeError)
	}
	wantAccessDetail(t, event, "3", accessStageChallenge, accessKindTransport)

	want := []string{
		"/api/v1/users/challenge " + hostOf(t, brokerapi.DefaultBrokerURL),
		"/api/v1/users/challenge " + hostOf(t, brokerapi.CloudFrontBrokerURL),
		"/api/v1/users/challenge " + hostOf(t, brokerapi.AzureBrokerURL) + " (SNI)",
	}
	if got := rec.requests(); !slices.Equal(got, want) {
		t.Fatalf("access requests = %v, want %v", got, want)
	}
	_ = s.Disconnect()
	waitIdle(t, s)
}

// When discovery only succeeded on a front in the unbound mode, the access
// exchange is not sent anywhere.
func TestAccessIsNotSentWhenTheWinnerIsUnbound(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	s, _ := newLadderService(t, func() []brokerapi.RelayDescriptor { return relays })
	s.Key = newMemoryKey(t)
	s.fetchRelays = func(ctx context.Context, brokerURL string, limit int, clientID, sessionID string) (discovery.Fetch, error) {
		return discovery.Fetch{BrokerURL: brokerapi.AzureBrokerURL, AzureSNI: false, Response: listOf(relays...)}, nil
	}
	rec := &brokerHTTPRecorder{answer: func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("no request is expected")
	}}
	stubBrokerHTTP(t, s, rec.roundTrip)

	if err := s.Connect(brokerapi.DefaultBrokerURL, "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, StatusConnected)
	var event brokerapi.TelemetryEvent
	waitUntil(t, "the connection_succeeded event", func() bool {
		var ok bool
		event, ok = rec.event("connection_succeeded")
		return ok
	})
	if got := event.Attributes["access_outcome"]; got != accessOutcomeFrontUnbound {
		t.Fatalf("access_outcome = %q, want %q", got, accessOutcomeFrontUnbound)
	}
	wantAccessDetail(t, event, "", "", "")
	if got := rec.requests(); len(got) != 0 {
		t.Fatalf("requests on the access path = %v, want none", got)
	}
	_ = s.Disconnect()
	waitIdle(t, s)
}

// A custom broker is the user's choice: the exchange is retried there and
// never moves to a built-in front, whether the retry succeeds or not.
func TestAccessStaysOnACustomBroker(t *testing.T) {
	for name, tc := range map[string]struct {
		intercept  func(string, http.ResponseWriter, *http.Request) bool
		outcome    string
		credential string
		kind       string
	}{
		"the retry succeeds": {statusRoute("access", http.StatusBadGateway, "", 1), accessOutcomeGranted, "lease-relay-a-1", accessKindStatus5xx},
		"the retry fails":    {resetRoute("access"), accessOutcomeError, "shared-relay-a", accessKindTransport},
	} {
		t.Run(name, func(t *testing.T) {
			relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
			broker := newFakeAccessBroker(t, time.Now, relays...)
			broker.intercept = tc.intercept
			e := newAccessEngine(t, broker, relays...)
			// Requests to the custom broker go out for real (it is on
			// loopback); anything else would be a built-in front.
			var elsewhere atomic.Int64
			loopback := &http.Transport{}
			t.Cleanup(loopback.CloseIdleConnections)
			stubBrokerHTTP(t, e.Engine, func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == hostOf(t, broker.srv.URL) {
					return loopback.RoundTrip(r)
				}
				elsewhere.Add(1)
				return nil, fmt.Errorf("unexpected request to %s", r.URL.Host)
			})

			if err := e.Connect(broker.srv.URL, "", ""); err != nil {
				t.Fatal(err)
			}
			waitForStatus(t, e.Engine, StatusConnected)
			if runs := e.tunnelRuns(); len(runs) != 1 || runs[0] != tc.credential {
				t.Fatalf("tunnel credentials = %v, want %s", runs, tc.credential)
			}
			source := relaySourcePublic
			if tc.outcome == accessOutcomeGranted {
				source = relaySourceAccess
			}
			event := awaitEvent(t, broker, "connection_succeeded", tc.outcome, source)
			wantAccessDetail(t, event, "1", accessStageAccess, tc.kind)
			// Challenge and auth once (the token is kept), the access
			// request twice.
			if got := broker.hits.Load(); got != 4 {
				t.Fatalf("the custom broker saw %d requests, want 4", got)
			}
			if got := elsewhere.Load(); got != 0 {
				t.Fatalf("%d requests left the custom broker", got)
			}
			_ = e.Disconnect()
			waitIdle(t, e.Engine)
		})
	}
}

// The whole access path of a fetch fits in its budget: fronts that never
// answer are given up on in time and the connect goes on without per-user
// access; a front the budget leaves no time for is not asked.
func TestAccessExchangeStaysInsideItsBudget(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	first := newFakeAccessBroker(t, time.Now, relays...)
	second := newFakeAccessBroker(t, time.Now, relays...)
	third := newFakeAccessBroker(t, time.Now, relays...)
	for _, broker := range []*fakeAccessBroker{first, second, third} {
		broker.intercept = hangRoute("challenge")
	}
	e := newAccessEngine(t, first, relays...)
	e.useFronts(first, second, third)
	e.accessBudget = 300 * time.Millisecond
	e.accessTryTimeout = 200 * time.Millisecond

	started := time.Now()
	if err := e.Connect("https://configured.example", "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, e.Engine, StatusConnected)
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("the connect took %s with a %s access budget", elapsed, e.accessBudget)
	}
	if runs := e.tunnelRuns(); len(runs) != 1 || runs[0] != "shared-relay-a" {
		t.Fatalf("tunnel credentials = %v, want the public credential", runs)
	}
	event := awaitEvent(t, first, "connection_succeeded", accessOutcomeError, relaySourcePublic)
	wantAccessDetail(t, event, "2", accessStageChallenge, accessKindTimeout)
	if first.hits.Load() != 1 || second.hits.Load() != 1 || third.hits.Load() != 0 {
		t.Fatalf("requests per front = %d, %d, %d; want 1, 1, 0", first.hits.Load(), second.hits.Load(), third.hits.Load())
	}
	_ = e.Disconnect()
	waitIdle(t, e.Engine)
}

// The production limits fit together: a try is shorter than the budget, and
// the budget leaves room for a try on each built-in front when each fails at
// brokerapi's first request timeout.
func TestAccessBudgetFitsTheFronts(t *testing.T) {
	fronts := len(accessFailoverFronts(accessFront{url: brokerapi.DefaultBrokerURL}))
	if accessTryTimeout >= accessBudget {
		t.Fatalf("a try (%s) does not fit in the budget (%s)", accessTryTimeout, accessBudget)
	}
	if need := time.Duration(fronts) * brokerapi.DefaultUserAuthTimeout; need > accessBudget {
		t.Fatalf("%d fronts timing out at the first request need %s, more than the %s budget", fronts, need, accessBudget)
	}
	if brokerapi.DefaultUserAuthTimeout > accessTryTimeout {
		t.Fatalf("a try (%s) is shorter than one authentication request (%s)", accessTryTimeout, brokerapi.DefaultUserAuthTimeout)
	}
}

// A 503 comes from the broker, not the front. With Retry-After it means the
// leases are not installed yet (unapplied, the bounded waits); without, the
// broker could not serve the request: one retry on the same front after a
// short wait, then an ordinary error. Neither asks another front.
func TestAccess503IsToldApartByRetryAfter(t *testing.T) {
	for name, tc := range map[string]struct {
		intercept  func(string, http.ResponseWriter, *http.Request) bool
		waits      int
		requests   int
		outcome    string
		credential string
	}{
		"with Retry-After, every time": {
			statusRoute("access", http.StatusServiceUnavailable, "1", -1),
			accessUnappliedRetries, accessUnappliedRetries + 1, accessOutcomeUnapplied, "shared-relay-a",
		},
		"without Retry-After, once": {
			statusRoute("access", http.StatusServiceUnavailable, "", 1),
			1, 2, accessOutcomeGranted, "lease-relay-a-1",
		},
		"without Retry-After, every time": {
			statusRoute("access", http.StatusServiceUnavailable, "", -1),
			1, 2, accessOutcomeError, "shared-relay-a",
		},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
			first := newFakeAccessBroker(t, clock.Now, relays...)
			second := newFakeAccessBroker(t, clock.Now, relays...)
			first.intercept = tc.intercept
			e := newAccessEngine(t, first, relays...)
			e.useClock(clock)
			e.useFronts(first, second)

			if err := e.Connect("https://configured.example", "", ""); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < tc.waits; i++ {
				waitUntil(t, "the wait before the retry", func() bool { return clock.pending() > 0 })
				clock.Advance(accessUnappliedMaxWait)
			}
			waitForStatus(t, e.Engine, StatusConnected)
			if runs := e.tunnelRuns(); len(runs) != 1 || runs[0] != tc.credential {
				t.Fatalf("tunnel credentials = %v, want %s", runs, tc.credential)
			}
			// Challenge and auth once, then the access requests.
			if got := int(first.hits.Load()) - 2; got != tc.requests {
				t.Fatalf("access requests = %d, want %d", got, tc.requests)
			}
			if got := second.hits.Load(); got != 0 {
				t.Fatalf("the second front was asked %d times after a 503", got)
			}
			source := relaySourcePublic
			if tc.outcome == accessOutcomeGranted {
				source = relaySourceAccess
			}
			event := awaitEvent(t, first, "connection_succeeded", tc.outcome, source)
			wantAccessDetail(t, event, "1", accessStageAccess, accessKindStatus5xx)
			_ = e.Disconnect()
			waitIdle(t, e.Engine)
		})
	}
}

// A connect whose access exchange worked first time reports one front and
// no failure.
func TestAccessReportsNoFailureWhenNothingFailed(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	broker := newFakeAccessBroker(t, time.Now, relays...)
	e := newAccessEngine(t, broker, relays...)

	if err := e.Connect("https://configured.example", "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, e.Engine, StatusConnected)
	event := awaitEvent(t, broker, "connection_succeeded", accessOutcomeGranted, relaySourceAccess)
	wantAccessDetail(t, event, "1", "", "")
	_ = e.Disconnect()
	waitIdle(t, e.Engine)
}

// The classification of an access exchange error into its two telemetry
// tokens, and into "another front could answer differently".
func TestAccessFailureClassification(t *testing.T) {
	timeout := &url.Error{Op: "Post", URL: "https://broker.example/api/v1/users/challenge", Err: context.DeadlineExceeded}
	reset := &url.Error{Op: "Post", URL: "https://broker.example/api/v1/access", Err: &net.OpError{Op: "read", Err: errors.New("connection reset by peer")}}
	for name, tc := range map[string]struct {
		err         error
		stage, kind string
		failsOver   bool
	}{
		"key unreadable":         {accessStep(accessStageKey, errors.New("installation key: locked")), accessStageKey, accessKindLocal, false},
		"challenge timeout":      {accessStep(accessStageChallenge, fmt.Errorf("request user authentication: %w", timeout)), accessStageChallenge, accessKindTimeout, true},
		"challenge malformed":    {accessStep(accessStageChallenge, errors.New("decode user challenge response")), accessStageChallenge, accessKindInvalid, true},
		"auth 401":               {accessStep(accessStageAuth, &brokerapi.UserAuthStatusError{StatusCode: 401}), accessStageAuth, accessKindStatus4xx, true},
		"auth 429":               {accessStep(accessStageAuth, &brokerapi.UserAuthStatusError{StatusCode: 429}), accessStageAuth, accessKindRateLimited, false},
		"access 401":             {accessStep(accessStageAccess, &brokerapi.AccessStatusError{StatusCode: 401}), accessStageAccess, accessKindStatus4xx, false},
		"auth 503":               {accessStep(accessStageAuth, &brokerapi.UserAuthStatusError{StatusCode: 503}), accessStageAuth, accessKindStatus5xx, false},
		"auth disabled":          {accessStep(accessStageAuth, ErrAccessDisabled), accessStageAuth, accessKindStatus4xx, false},
		"auth refused":           {accessStep(accessStageAuth, ErrEnrollmentRefused), accessStageAuth, accessKindStatus4xx, false},
		"no endpoints":           {accessStep(accessStageChallenge, errAccessUnsupported), accessStageChallenge, accessKindStatus4xx, false},
		"access reset":           {accessStep(accessStageAccess, fmt.Errorf("request access: %w", reset)), accessStageAccess, accessKindTransport, true},
		"access truncated":       {accessStep(accessStageAccess, fmt.Errorf("read access response: %w", io.ErrUnexpectedEOF)), accessStageAccess, accessKindTransport, true},
		"access 500":             {accessStep(accessStageAccess, &brokerapi.AccessStatusError{StatusCode: 500}), accessStageAccess, accessKindStatus5xx, true},
		"access 503":             {accessStep(accessStageAccess, &brokerapi.AccessStatusError{StatusCode: 503}), accessStageAccess, accessKindStatus5xx, false},
		"access redirect":        {accessStep(accessStageAccess, &brokerapi.AccessStatusError{StatusCode: 302}), accessStageAccess, accessKindStatusOther, true},
		"answer not verified":    {accessStep(accessStageVerify, &brokerapi.RelayListVerificationError{Reason: "signature"}), accessStageVerify, accessKindSignature, true},
		"answer expired":         {accessStep(accessStageVerify, &brokerapi.RelayListVerificationError{Reason: "expired", Expired: true}), accessStageVerify, accessKindClock, true},
		"answer undecodable":     {accessStep(accessStageVerify, errors.New("decode access response")), accessStageVerify, accessKindInvalid, true},
		"unwrapped is on access": {&brokerapi.AccessStatusError{StatusCode: 500}, accessStageAccess, accessKindStatus5xx, true},
	} {
		t.Run(name, func(t *testing.T) {
			stage, kind := accessFailureStage(tc.err), accessFailureKind(tc.err)
			if stage != tc.stage || kind != tc.kind {
				t.Errorf("stage, kind = %q, %q; want %q, %q", stage, kind, tc.stage, tc.kind)
			}
			if !slices.Contains(accessFailureStages, stage) || !slices.Contains(accessFailureKinds, kind) {
				t.Errorf("%q, %q are not in the closed token sets", stage, kind)
			}
			if got := accessFailsOver(tc.err); got != tc.failsOver {
				t.Errorf("fails over = %v, want %v", got, tc.failsOver)
			}
		})
	}

	// The stage of a failed access request is read from the error itself.
	for name, tc := range map[string]struct {
		err   error
		stage string
	}{
		"status":       {&brokerapi.AccessStatusError{StatusCode: 500}, accessStageAccess},
		"transport":    {fmt.Errorf("request access: %w", reset), accessStageAccess},
		"verification": {&brokerapi.RelayListVerificationError{Reason: "signature"}, accessStageVerify},
		"undecodable":  {errors.New("decode access response"), accessStageVerify},
	} {
		if got := accessAnswerStage(tc.err); got != tc.stage {
			t.Errorf("%s: stage of a failed access request = %q, want %q", name, got, tc.stage)
		}
	}

	for count, want := range map[int]string{1: "1", 3: "3", 4: "4", 7: "4"} {
		if got := accessFrontsTriedToken(count); got != want || !slices.Contains(accessFrontsTriedTokens, got) {
			t.Errorf("fronts tried token for %d = %q, want %q", count, got, want)
		}
	}
}

// A broker that refuses the token it has just issued is not asked again: the
// exchange ends on that front, no other front is asked, and the refused
// token is not kept for the next fetch.
func TestAccessRefusedTokenEndsTheExchange(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	first := newFakeAccessBroker(t, time.Now, relays...)
	second := newFakeAccessBroker(t, time.Now, relays...)
	first.rejectTokens = 100
	e := newAccessEngine(t, first, relays...)
	e.useFronts(first, second)

	if err := e.Connect("https://configured.example", "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, e.Engine, StatusConnected)
	event := awaitEvent(t, first, "connection_succeeded", accessOutcomeError, relaySourcePublic)
	wantAccessDetail(t, event, "1", accessStageAccess, accessKindStatus4xx)
	first.mu.Lock()
	bearers := slices.Clone(first.bearers)
	first.mu.Unlock()
	if first.auths.Load() != 2 || len(bearers) != 2 || bearers[0] == bearers[1] {
		t.Fatalf("auths=%d, tokens presented=%v; want one re-authentication and each token presented once", first.auths.Load(), bearers)
	}
	if got := second.hits.Load(); got != 0 {
		t.Fatalf("the second front was asked %d times after the broker refused a new token", got)
	}
	e.accessMu.Lock()
	kept := e.accessToken
	e.accessMu.Unlock()
	if kept != "" {
		t.Fatalf("the refused token %q is still cached", kept)
	}
	_ = e.Disconnect()
	waitIdle(t, e.Engine)
}

// recoveryFetch runs the relay fetch of a recovery whose connection has
// pinned the given front, and returns the connection for inspection.
func recoveryFetch(t *testing.T, s *Engine, pinned string) *connection {
	t.Helper()
	conn := &connection{accessFront: pinned}
	if _, _, err := s.fetchCandidates(t.Context(), conn, "https://configured.example", RelayTarget{}); err != nil {
		t.Fatal(err)
	}
	return conn
}

// When a recovery's exchange failed on the pinned front and rediscovery then
// only succeeds in the unbound mode, the outcome of the exchange that ran
// stands: front_unbound is reserved for a fetch that asked no front.
func TestAccessOutcomeSurvivesAnUnboundWinner(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	broker := newFakeAccessBroker(t, time.Now, relays...)
	broker.intercept = resetRoute("access")
	e := newAccessEngine(t, broker, relays...)
	e.fetchRelays = func(ctx context.Context, brokerURL string, limit int, clientID, sessionID string) (discovery.Fetch, error) {
		return discovery.Fetch{BrokerURL: brokerapi.AzureBrokerURL, AzureSNI: false, Response: listOf(relays...)}, nil
	}

	conn := recoveryFetch(t, e.Engine, broker.srv.URL)
	attrs := map[string]string{}
	conn.accessAttributes(attrs, false)
	for key, want := range map[string]string{
		"access_outcome":       accessOutcomeError,
		"access_fronts_tried":  "1",
		"access_failure_stage": accessStageAccess,
		"access_failure_kind":  accessKindTransport,
	} {
		if attrs[key] != want {
			t.Errorf("%s = %q, want %q (attributes %v)", key, attrs[key], want, attrs)
		}
	}
}

// A custom broker's exchange does not move to a built-in front, but discovery
// can: when a recovery's rediscovery falls back from the custom broker to a
// built-in front, the relays come from that broker and a new exchange starts
// there, on its fronts, as it would on a first connect. That holds whatever
// the custom broker said, including an answer that settled its own exchange.
func TestAccessFollowsDiscoveryFromACustomBrokerToTheBuiltInFronts(t *testing.T) {
	for name, tc := range map[string]struct {
		setup       func(*fakeAccessBroker)
		outcome     string
		customTries int64 // requests to the custom broker's access route per fetch
	}{
		"the custom broker failed":         {func(b *fakeAccessBroker) { b.intercept = resetRoute("access") }, accessOutcomeError, 2},
		"the custom broker answered empty": {func(b *fakeAccessBroker) { b.emptyAccess = true }, accessOutcomeEmpty, 1},
	} {
		t.Run(name, func(t *testing.T) {
			relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
			custom := newFakeAccessBroker(t, time.Now, relays...)
			tc.setup(custom)
			e := newAccessEngine(t, custom, relays...)
			winner := brokerapi.DefaultBrokerURL
			e.fetchRelays = func(ctx context.Context, brokerURL string, limit int, clientID, sessionID string) (discovery.Fetch, error) {
				return discovery.Fetch{BrokerURL: winner, Response: listOf(relays...)}, nil
			}
			loopback := &http.Transport{}
			t.Cleanup(loopback.CloseIdleConnections)
			rec := &brokerHTTPRecorder{answer: func(r *http.Request) (*http.Response, error) {
				return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
			}}
			var customAccess atomic.Int64
			stubBrokerHTTP(t, e.Engine, func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == hostOf(t, custom.srv.URL) {
					if r.URL.Path == "/api/v1/access" {
						customAccess.Add(1)
					}
					return loopback.RoundTrip(r)
				}
				return rec.roundTrip(r)
			})

			// Discovery falls back to a built-in front: the exchange follows
			// it, and the custom broker is no longer the pinned front.
			conn := recoveryFetch(t, e.Engine, custom.srv.URL)
			want := []string{
				"/api/v1/users/challenge " + hostOf(t, brokerapi.DefaultBrokerURL),
				"/api/v1/users/challenge " + hostOf(t, brokerapi.CloudFrontBrokerURL),
				"/api/v1/users/challenge " + hostOf(t, brokerapi.AzureBrokerURL) + " (SNI)",
			}
			if got := rec.requests(); !slices.Equal(got, want) {
				t.Fatalf("requests to built-in fronts = %v, want %v", got, want)
			}
			if conn.accessOutcome != accessOutcomeError || len(conn.exchange.fronts) != 4 {
				t.Fatalf("outcome %q after %d fronts, want an error after the custom broker and three built-in fronts", conn.accessOutcome, len(conn.exchange.fronts))
			}
			if conn.accessFront != "" {
				t.Fatalf("pinned front = %q, want none after the built-in fronts failed", conn.accessFront)
			}
			if got := customAccess.Load(); got != tc.customTries {
				t.Fatalf("access requests to the custom broker = %d, want %d", got, tc.customTries)
			}

			// Discovery stays on the custom broker: no built-in front is
			// asked, and the custom broker is not asked a second time.
			winner = custom.srv.URL
			rec.mu.Lock()
			rec.calls = nil
			rec.mu.Unlock()
			customAccess.Store(0)
			conn = recoveryFetch(t, e.Engine, custom.srv.URL)
			if got := rec.requests(); len(got) != 0 {
				t.Fatalf("requests to built-in fronts = %v, want none while discovery stays on the custom broker", got)
			}
			if conn.accessOutcome != tc.outcome || len(conn.exchange.fronts) != 1 {
				t.Fatalf("outcome %q after %d fronts, want %q on the custom broker alone", conn.accessOutcome, len(conn.exchange.fronts), tc.outcome)
			}
			if got := customAccess.Load(); got != tc.customTries {
				t.Fatalf("access requests to the custom broker = %d, want %d", got, tc.customTries)
			}
		})
	}
}

// A token the broker refused is dropped at once: when the re-authentication
// that should replace it fails, the next try does not present it again.
func TestAccessRefusedTokenIsNotPresentedAgain(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	broker := newFakeAccessBroker(t, time.Now, relays...)
	e := newAccessEngine(t, broker, relays...)

	if err := e.Connect(broker.srv.URL, "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, e.Engine, StatusConnected)
	_ = e.Disconnect()
	waitIdle(t, e.Engine)

	// The broker now refuses the cached token and cannot be reached for a
	// new one. The custom broker is tried twice.
	broker.set(func() {
		broker.rejectTokens = 100
		broker.intercept = resetRoute("challenge")
	})
	if err := e.Connect(broker.srv.URL, "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, e.Engine, StatusConnected)
	if runs := e.tunnelRuns(); len(runs) != 2 || runs[1] != "shared-relay-a" {
		t.Fatalf("tunnel credentials = %v, want the public credential on the second connect", runs)
	}
	broker.mu.Lock()
	bearers := slices.Clone(broker.bearers)
	broker.mu.Unlock()
	if len(bearers) != 2 || bearers[0] != bearers[1] {
		t.Fatalf("tokens presented = %v, want the cached token once per connect", bearers)
	}
	_ = e.Disconnect()
	waitIdle(t, e.Engine)
}

// One exchange authenticates again at most once, across its tries: a token
// issued by that re-authentication and then refused ends the exchange, even
// when the refusal comes on a later try.
func TestAccessReauthenticatesOncePerExchange(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	broker := newFakeAccessBroker(t, time.Now, relays...)
	// The access route refuses the first token, breaks off the request that
	// carries the second, then refuses the second, and would accept a third.
	var calls atomic.Int64
	refuse, reset := statusRoute("access", http.StatusUnauthorized, "", -1), resetRoute("access")
	broker.intercept = func(route string, w http.ResponseWriter, r *http.Request) bool {
		if route != "access" {
			return false
		}
		switch calls.Add(1) {
		case 1, 3:
			return refuse(route, w, r)
		case 2:
			return reset(route, w, r)
		}
		return false
	}
	e := newAccessEngine(t, broker, relays...)

	if err := e.Connect(broker.srv.URL, "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, e.Engine, StatusConnected)
	event := awaitEvent(t, broker, "connection_succeeded", accessOutcomeError, relaySourcePublic)
	wantAccessDetail(t, event, "1", accessStageAccess, accessKindStatus4xx)
	if broker.auths.Load() != 2 || calls.Load() != 3 {
		t.Fatalf("auths=%d access requests=%d, want one re-authentication and three access requests", broker.auths.Load(), calls.Load())
	}
	e.accessMu.Lock()
	kept := e.accessToken
	e.accessMu.Unlock()
	if kept != "" {
		t.Fatalf("the refused token %q is still cached", kept)
	}
	_ = e.Disconnect()
	waitIdle(t, e.Engine)
}

// A broker without the access endpoints is remembered as such for the
// session and not asked again, but that is a fact about that broker alone:
// when discovery moves to another broker, the exchange runs there.
func TestAccessUnsupportedIsRememberedPerBroker(t *testing.T) {
	relays := []brokerapi.RelayDescriptor{publicRelay("relay-a", "JP")}
	custom := newFakeAccessBroker(t, time.Now, relays...)
	custom.noEndpoints = true
	e := newAccessEngine(t, custom, relays...)
	winner := custom.srv.URL
	e.fetchRelays = func(ctx context.Context, brokerURL string, limit int, clientID, sessionID string) (discovery.Fetch, error) {
		return discovery.Fetch{BrokerURL: winner, Response: listOf(relays...)}, nil
	}
	loopback := &http.Transport{}
	t.Cleanup(loopback.CloseIdleConnections)
	rec := &brokerHTTPRecorder{answer: func(r *http.Request) (*http.Response, error) {
		return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
	}}
	stubBrokerHTTP(t, e.Engine, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == hostOf(t, custom.srv.URL) {
			return loopback.RoundTrip(r)
		}
		return rec.roundTrip(r)
	})
	fetch := func(conn *connection) {
		t.Helper()
		if _, _, err := e.fetchCandidates(t.Context(), conn, "https://configured.example", RelayTarget{}); err != nil {
			t.Fatal(err)
		}
	}

	// The custom broker answers 404 once and is not asked again.
	conn := &connection{}
	for range 2 {
		fetch(conn)
		if conn.accessOutcome != accessOutcomeUnsupported || custom.hits.Load() != 1 {
			t.Fatalf("outcome %q after %d requests to the custom broker, want unsupported after one", conn.accessOutcome, custom.hits.Load())
		}
	}
	if got := rec.requests(); len(got) != 0 {
		t.Fatalf("requests to built-in fronts = %v, want none while discovery stays on the custom broker", got)
	}

	// Discovery moves to a built-in front: that broker is asked.
	winner = brokerapi.DefaultBrokerURL
	fetch(conn)
	if got := rec.requests(); len(got) != 3 {
		t.Fatalf("requests to built-in fronts = %v, want one per front", got)
	}
	if conn.accessOutcome != accessOutcomeError || custom.hits.Load() != 1 {
		t.Fatalf("outcome %q after %d requests to the custom broker, want an error from the built-in fronts and no new request to the custom broker", conn.accessOutcome, custom.hits.Load())
	}
}
