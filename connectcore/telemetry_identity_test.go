// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"
	"github.com/openrung/openrung/connectcore/clienttelemetry"
	"github.com/openrung/openrung/connectcore/discovery"
)

// noUserConfigDir gives the test the environment of an application process
// that has no HOME: os.UserConfigDir does not resolve. Call it after
// newLadderService, which points those variables at a temp directory.
func noUserConfigDir(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData", "home"} {
		t.Setenv(name, "")
	}
	if dir, err := os.UserConfigDir(); err == nil {
		t.Skipf("the user configuration directory resolves without the environment: %s", dir)
	}
}

// session is what one engine's connect and disconnect showed the broker.
type observedSession struct {
	discoveryClientID  string
	discoverySessionID string
	events             []clienttelemetry.Event
}

// runSession connects s through the fake ladder against a broker that records
// telemetry, disconnects it, and returns the identity it used.
func runSession(t *testing.T, s *Engine) observedSession {
	t.Helper()
	sink := newTelemetrySink(t)
	relay := relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")
	var mu sync.Mutex
	var seen observedSession
	s.fetchRelays = func(_ context.Context, brokerURL string, _ int, clientID, sessionID string) (discovery.Fetch, error) {
		mu.Lock()
		seen.discoveryClientID, seen.discoverySessionID = clientID, sessionID
		mu.Unlock()
		return discovery.Fetch{BrokerURL: brokerURL, Response: listOf(relay)}, nil
	}
	if err := s.Connect(sink.srv.URL, "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, StatusConnected)
	if err := s.Shutdown(5 * time.Second); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	waitIdle(t, s)
	if s.outbox != nil {
		s.outbox.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	seen.events = sink.snapshot()
	return seen
}

func newIdentityEngine(t *testing.T) *Engine {
	t.Helper()
	s, _ := newLadderService(t, func() []brokerapi.RelayDescriptor { return nil })
	noUserConfigDir(t)
	return s
}

// A host whose process has no user configuration directory names a directory
// of its own, and every engine it builds on that directory is the same client
// to the broker: on discovery, in every event, and to the host that asks.
// Without the directory each engine is a new client.
func TestClientIDDirectoryKeepsOneIdentityAcrossEngines(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	var ids []string
	for range 2 {
		s := newIdentityEngine(t)
		s.ClientIDDirectory = dir
		seen := runSession(t, s)
		if !clienttelemetry.ValidInstallID(seen.discoveryClientID) {
			t.Fatalf("discovery carried client ID %q", seen.discoveryClientID)
		}
		if len(seen.events) == 0 {
			t.Fatal("the session reported nothing")
		}
		for _, event := range seen.events {
			if event.ClientID != seen.discoveryClientID {
				t.Fatalf("event %s carries client ID %q, discovery carried %q", event.Event, event.ClientID, seen.discoveryClientID)
			}
		}
		installID, err := s.InstallID()
		if err != nil || installID != seen.discoveryClientID {
			t.Fatalf("InstallID = %q, %v; the session used %q", installID, err, seen.discoveryClientID)
		}
		ids = append(ids, seen.discoveryClientID)
	}
	if ids[0] != ids[1] {
		t.Fatalf("two engines on one directory were two clients: %q and %q", ids[0], ids[1])
	}
	if data, err := os.ReadFile(filepath.Join(dir, "client-id")); err != nil || string(data) != ids[0]+"\n" {
		t.Fatalf("client-id file = %q, %v", data, err)
	}

	// The control: the same two sessions with no directory to keep the ID in.
	first := runSession(t, newIdentityEngine(t))
	second := runSession(t, newIdentityEngine(t))
	if first.discoveryClientID == "" || first.discoveryClientID == second.discoveryClientID {
		t.Fatalf("without a directory the engines reported %q and %q, want two different IDs", first.discoveryClientID, second.discoveryClientID)
	}
}

// With telemetry off a whole session, from connect to shutdown, sends the
// broker no event and no identifier, makes no location lookup and leaves
// nothing on disk. The same session with telemetry on does all of those,
// which is what shows the harness would have seen them.
func TestTelemetryDisabledSendsAndKeepsNothing(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		name := "on"
		if disabled {
			name = "off"
		}
		t.Run(name, func(t *testing.T) {
			relay := relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")
			s, _ := newLadderService(t, func() []brokerapi.RelayDescriptor { return nil })
			// Neither directory exists yet: the engine creates what it uses.
			idDir, outboxDir := filepath.Join(t.TempDir(), "id"), filepath.Join(t.TempDir(), "outbox")
			s.ClientIDDirectory = idDir
			s.TelemetryOutboxDirectory = outboxDir
			s.TelemetryDisabled = disabled

			var requests, lookups atomic.Int32
			broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(broker.Close)
			s.lookupGeo = func(context.Context, *http.Client) map[string]string {
				lookups.Add(1)
				return nil
			}
			var mu sync.Mutex
			var clientID, sessionID string
			s.fetchRelays = func(_ context.Context, brokerURL string, _ int, client, session string) (discovery.Fetch, error) {
				mu.Lock()
				clientID, sessionID = client, session
				mu.Unlock()
				return discovery.Fetch{BrokerURL: brokerURL, Response: listOf(relay)}, nil
			}

			if err := s.Connect(broker.URL, "", ""); err != nil {
				t.Fatal(err)
			}
			waitForStatus(t, s, StatusConnected)
			engineSession := s.SessionID()
			if err := s.Shutdown(5 * time.Second); err != nil {
				t.Fatalf("shutdown: %v", err)
			}
			waitIdle(t, s)
			outboxOpened := s.outbox != nil
			if outboxOpened {
				s.outbox.Close()
			}

			mu.Lock()
			defer mu.Unlock()
			_, idErr := os.Stat(filepath.Join(idDir, "client-id"))
			outboxFiles, outboxErr := os.ReadDir(outboxDir)
			if !disabled {
				if requests.Load() == 0 || lookups.Load() == 0 || clientID == "" || sessionID == "" || engineSession == "" || idErr != nil || !outboxOpened || len(outboxFiles) == 0 {
					t.Fatalf("telemetry on: requests=%d lookups=%d client=%q session=%q engine session=%q id file=%v outbox opened=%v files=%d",
						requests.Load(), lookups.Load(), clientID, sessionID, engineSession, idErr, outboxOpened, len(outboxFiles))
				}
				return
			}
			if n := requests.Load(); n != 0 {
				t.Errorf("the broker received %d telemetry request(s)", n)
			}
			if n := lookups.Load(); n != 0 {
				t.Errorf("%d location lookup(s) were made", n)
			}
			if clientID != "" || sessionID != "" || engineSession != "" {
				t.Errorf("discovery carried client %q and session %q; the engine reports session %q", clientID, sessionID, engineSession)
			}
			if !os.IsNotExist(idErr) {
				t.Errorf("a client ID was created: %v", idErr)
			}
			if outboxOpened || !os.IsNotExist(outboxErr) {
				t.Errorf("the outbox was opened (%v) or its directory created (%d file(s), %v)", outboxOpened, len(outboxFiles), outboxErr)
			}
		})
	}
}
