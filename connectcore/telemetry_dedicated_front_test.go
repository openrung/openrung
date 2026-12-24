// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"
	"github.com/openrung/openrung/connectcore/clienttelemetry"
	"github.com/openrung/openrung/connectcore/discovery"
)

// dedicatedFront is a loopback stand-in for the dedicated telemetry front.
// mode is the status it answers, zero to accept and pass the batch to accepted,
// or hangFront.
type dedicatedFront struct {
	srv      *httptest.Server
	accepted *telemetrySink
	mode     atomic.Int32
	requests atomic.Int32
}

const hangFront = -1

func newDedicatedFront(t *testing.T) *dedicatedFront {
	t.Helper()
	f := &dedicatedFront{accepted: newTelemetrySink(t)}
	accepted, err := url.Parse(f.accepted.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		switch mode := f.mode.Load(); mode {
		case 0:
			forwarded := r.Clone(r.Context())
			forwarded.RequestURI, forwarded.URL.Scheme, forwarded.URL.Host = "", accepted.Scheme, accepted.Host
			resp, err := http.DefaultTransport.RoundTrip(forwarded)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_ = resp.Body.Close()
			w.WriteHeader(resp.StatusCode)
		case hangFront:
			// The server notices a client that gave up only once the body is
			// read.
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		default:
			w.WriteHeader(int(mode))
		}
	}))
	t.Cleanup(func() {
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

func waitForEvent(t *testing.T, sink *telemetrySink, event string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(sink.named(event)) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not arrive", event)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// frontEngine connects to one relay through discovery's winner, which is the
// given broker front whatever the primary is.
func frontEngine(t *testing.T, dedicated *dedicatedFront, winner func() discovery.Fetch) *Engine {
	t.Helper()
	relay := relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")
	s, _ := newLadderService(t, func() []brokerapi.RelayDescriptor { return []brokerapi.RelayDescriptor{relay} })
	s.telemetryFront = clienttelemetry.NewDedicatedFront(dedicated.srv.URL)
	s.fetchRelays = func(context.Context, string, int, string, string) (discovery.Fetch, error) {
		fetch := winner()
		fetch.Response = listOf(relay)
		return fetch, nil
	}
	t.Cleanup(func() {
		_ = s.Shutdown(100 * time.Millisecond)
		s.Stop()
	})
	return s
}

// connectFront connects and completes one upload, which must arrive at sink.
// An event seen there does not show that the engine has read the answer yet,
// which decides how the last upload goes; a heartbeat that returned does.
func connectFront(t *testing.T, s *Engine, primary string, sink *telemetrySink) {
	t.Helper()
	if err := s.Connect(primary, "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, StatusConnected)
	s.mu.Lock()
	mgr := s.conn.mgr
	s.mu.Unlock()
	before := len(sink.named("session_heartbeat"))
	deadline := time.Now().Add(5 * time.Second)
	// The status is published just before the manager learns of the connection,
	// and until then it sends no heartbeat.
	for len(sink.named("session_heartbeat")) == before {
		if time.Now().After(deadline) {
			t.Fatal("no heartbeat arrived")
		}
		if err := mgr.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestEngineUsesTheTelemetryFrontWithBuiltInBrokers(t *testing.T) {
	for _, primary := range []string{"", brokerapi.DefaultBrokerURL} {
		dedicated, winner := newDedicatedFront(t), newTelemetrySink(t)
		s := frontEngine(t, dedicated, func() discovery.Fetch { return discovery.Fetch{BrokerURL: winner.srv.URL} })
		connectFront(t, s, primary, dedicated.accepted)
		if err := s.Shutdown(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		waitIdle(t, s)
		waitForEvent(t, dedicated.accepted, "connection_ended")
		if got := winner.snapshot(); len(got) != 0 {
			t.Fatalf("primary %q: %d events went to the discovery front", primary, len(got))
		}
	}
	if New().telemetryFront == nil {
		t.Fatal("a production engine has no telemetry front")
	}
}

// Nothing reaches the dedicated front with a custom broker, or when discovery
// got through only on Azure without SNI.
func TestEngineLeavesTheTelemetryFrontOut(t *testing.T) {
	t.Run("custom broker", func(t *testing.T) {
		dedicated, winner := newDedicatedFront(t), newTelemetrySink(t)
		s := frontEngine(t, dedicated, func() discovery.Fetch { return discovery.Fetch{BrokerURL: winner.srv.URL} })
		connectFront(t, s, winner.srv.URL, winner)
		if err := s.Shutdown(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		waitForEvent(t, winner, "connection_ended")
		if got := dedicated.requests.Load(); got != 0 {
			t.Fatalf("%d uploads to the dedicated front", got)
		}
	})
	for _, sni := range []bool{false, true} {
		name := "Azure without SNI"
		if sni {
			name = "Azure with SNI"
		}
		t.Run(name, func(t *testing.T) {
			dedicated, winner := newDedicatedFront(t), newTelemetrySink(t)
			s := frontEngine(t, dedicated, func() discovery.Fetch {
				return discovery.Fetch{BrokerURL: brokerapi.AzureBrokerURL, AzureSNI: sni}
			})
			// The winner's real name never leaves the process: its requests go
			// to the sink.
			s.SocketProtector = &recordingProtector{}
			azure, err := url.Parse(brokerapi.AzureBrokerURL)
			if err != nil {
				t.Fatal(err)
			}
			sink, err := url.Parse(winner.srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			s.brokerHTTPClient().Transport = discoveryOrderTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == azure.Host {
					r = r.Clone(r.Context())
					r.URL.Scheme, r.URL.Host = sink.Scheme, sink.Host
				}
				return http.DefaultTransport.RoundTrip(r)
			})
			used := winner
			if sni {
				used = dedicated.accepted
			}
			connectFront(t, s, "", used)
			if err := s.Shutdown(5 * time.Second); err != nil {
				t.Fatal(err)
			}
			waitForEvent(t, used, "connection_ended")
			if got := dedicated.requests.Load(); (got != 0) != sni {
				t.Fatalf("%d uploads to the dedicated front", got)
			}
		})
	}
}

// A failure is remembered while the engine lives: the next connect does not
// ask the dedicated front again.
func TestEngineRemembersAFailingTelemetryFrontAcrossReconnects(t *testing.T) {
	dedicated, winner := newDedicatedFront(t), newTelemetrySink(t)
	dedicated.mode.Store(http.StatusNotFound)
	s := frontEngine(t, dedicated, func() discovery.Fetch { return discovery.Fetch{BrokerURL: winner.srv.URL} })
	var afterFirst int32
	for session := 1; session <= 2; session++ {
		connectFront(t, s, "", winner)
		if err := s.Shutdown(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		waitIdle(t, s)
		if got := len(winner.named("connection_ended")); got != session {
			t.Fatalf("%d sessions ended on the discovery front, want %d", got, session)
		}
		if session == 1 {
			afterFirst = dedicated.requests.Load()
		}
	}
	if got := dedicated.requests.Load(); afterFirst == 0 || got != afterFirst {
		t.Fatalf("the dedicated front was asked %d times in the first session and %d in the second, want none in the second", afterFirst, got-afterFirst)
	}
}

// A recovery that finds another front changes the fallback, and nothing else.
func TestEngineRecoveryChangesTheTelemetryFallback(t *testing.T) {
	dedicated, first, second := newDedicatedFront(t), newTelemetrySink(t), newTelemetrySink(t)
	var fetches atomic.Int32
	s := frontEngine(t, dedicated, func() discovery.Fetch {
		if fetches.Add(1) > 1 {
			return discovery.Fetch{BrokerURL: second.srv.URL}
		}
		return discovery.Fetch{BrokerURL: first.srv.URL}
	})
	var recovering atomic.Bool
	s.healthTick = 5 * time.Millisecond
	s.healthProbe = func(context.Context, int) error {
		if recovering.Load() && fetches.Load() < 2 {
			return errors.New("probe timeout")
		}
		return nil
	}
	s.checkNetworkAlive = func(context.Context, []string) bool { return true }
	connectFront(t, s, "", dedicated.accepted)
	recovering.Store(true)
	waitForEvent(t, dedicated.accepted, "relay_failover")

	dedicated.mode.Store(http.StatusForbidden)
	if err := s.Shutdown(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	waitForEvent(t, second, "connection_ended")
	if got := first.snapshot(); len(got) != 0 {
		t.Fatalf("%d events went to the front discovery left", len(got))
	}
}

// The session's last events arrive within the host's budget although the
// dedicated front, which had worked, now hangs.
func TestEngineShutdownArrivesWhenTheTelemetryFrontHangs(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		dedicated, winner := newDedicatedFront(t), newTelemetrySink(t)
		s := frontEngine(t, dedicated, func() discovery.Fetch { return discovery.Fetch{BrokerURL: winner.srv.URL} })
		if persistent {
			s.TelemetryOutboxDirectory = t.TempDir()
		}
		connectFront(t, s, "", dedicated.accepted)
		dedicated.mode.Store(hangFront)
		start := time.Now()
		if err := s.Shutdown(time.Second); err != nil {
			t.Fatalf("persistent=%t: %v", persistent, err)
		}
		if took := time.Since(start); took < 400*time.Millisecond || took > time.Second {
			t.Fatalf("persistent=%t: shutdown took %s; want the dedicated front's 400ms, within the 1s budget", persistent, took)
		}
		if len(winner.named("connection_ended")) != 1 {
			t.Fatal("the last events did not arrive")
		}
	}
}

// A Shutdown that shortens a last upload already under way shortens the
// dedicated front's share with it, so the discovery front still gets a turn.
func TestEngineShutdownShortensTheTelemetryFrontsShare(t *testing.T) {
	dedicated, winner := newDedicatedFront(t), newTelemetrySink(t)
	s := frontEngine(t, dedicated, func() discovery.Fetch { return discovery.Fetch{BrokerURL: winner.srv.URL} })
	connectFront(t, s, "", dedicated.accepted)
	dedicated.mode.Store(hangFront)
	before := dedicated.requests.Load()
	s.Disconnect()
	deadline := time.Now().Add(5 * time.Second)
	for dedicated.requests.Load() == before {
		if time.Now().After(deadline) {
			t.Fatal("the last upload did not start")
		}
		time.Sleep(time.Millisecond)
	}
	start := time.Now()
	if err := s.Shutdown(time.Second); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("shutdown took %s, want at most 1s", took)
	}
	if len(winner.named("connection_ended")) != 1 {
		t.Fatal("the last events did not arrive")
	}
}
