package connectcore

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"
)

// deadBroker refuses every connection at once, so a session's events can
// only stay queued.
const deadBroker = "http://127.0.0.1:1"

// outboxEngine is an engine that keeps its telemetry in directory.
func outboxEngine(t *testing.T, directory string) *Engine {
	t.Helper()
	fixtures := []brokerapi.RelayDescriptor{relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")}
	s, _ := newLadderService(t, func() []brokerapi.RelayDescriptor { return fixtures })
	s.TelemetryOutboxDirectory = directory
	t.Cleanup(s.Stop)
	return s
}

// runOutboxSession connects s through brokerURL and ends the session with
// Shutdown, whose outcome it returns.
func runOutboxSession(t *testing.T, s *Engine, brokerURL string, flushBudget time.Duration) error {
	t.Helper()
	if err := s.Connect(brokerURL, "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, StatusConnected)
	err := s.Shutdown(flushBudget)
	waitIdle(t, s)
	return err
}

// queuedOnDisk counts the events in the outbox file of directory.
func queuedOnDisk(t *testing.T, directory string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(directory, telemetryOutboxFileName))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(data, []byte("\n"))
}

// The engine-level durability the outbox absorption exists for (ADR-003 A3):
// with TelemetryOutboxDirectory set, a session whose flush never reached the
// broker leaves its events on disk, and a LATER engine on the same directory
// delivers them. The directory does not exist beforehand, and the first
// engine is stopped, not abandoned: the next one is built in the same
// process, the way a host that builds an engine per start does it.
func TestEngineTelemetryOutboxCarriesStrandedEventsAcrossEngines(t *testing.T) {
	outboxDir := filepath.Join(t.TempDir(), "state", "telemetry")

	// Engine 1 connects and disconnects against a dead broker: every flush
	// fails, so the whole session — including connection_ended — stays on
	// disk. Shutdown's small budget returns promptly BECAUSE the events are
	// durable (the in-memory queue would have dropped them here).
	first := outboxEngine(t, outboxDir)
	if err := runOutboxSession(t, first, deadBroker, 200*time.Millisecond); err == nil {
		t.Fatal("the dead broker should have failed the terminal flush")
	}
	if first.outbox == nil {
		t.Fatal("the engine never opened its persistent outbox")
	}
	if first.outbox.PendingCount() == 0 || queuedOnDisk(t, outboxDir) == 0 {
		t.Fatal("the failed session left nothing on disk")
	}
	first.Stop()
	if first.outbox != nil {
		t.Fatal("Stop left the engine holding its outbox")
	}

	// Engine 2 on the same directory, against a working broker: its own
	// session drains the stranded one.
	sink := newTelemetrySink(t)
	second := outboxEngine(t, outboxDir)
	if err := runOutboxSession(t, second, sink.srv.URL, 5*time.Second); err != nil {
		t.Fatalf("the working broker should have flushed cleanly: %v", err)
	}

	ended := sink.named("connection_ended")
	if len(ended) != 2 {
		t.Fatalf("connection_ended events = %d; want the stranded session's plus this one's", len(ended))
	}
	sessions := map[string]bool{}
	for _, event := range ended {
		sessions[event.SessionID] = true
	}
	if len(sessions) != 2 {
		t.Fatalf("both sessions' terminal events should reach the broker, got %+v", sessions)
	}
	if second.outbox == nil || second.outbox.PendingCount() != 0 || queuedOnDisk(t, outboxDir) != 0 {
		t.Fatal("the shared outbox should be drained")
	}
}

// An engine owns the outbox it opened from its first session until Stop.
// Shutdown ends a session and keeps the outbox: a second engine on the same
// directory cannot take the queue meanwhile, and its events are not written
// into the owner's file. After Stop it can. The stopped engine opens the
// outbox again when it is connected again.
func TestEngineHoldsItsTelemetryOutboxUntilStop(t *testing.T) {
	outboxDir := filepath.Join(t.TempDir(), "telemetry")
	owner := outboxEngine(t, outboxDir)
	_ = runOutboxSession(t, owner, deadBroker, 200*time.Millisecond)
	owned := queuedOnDisk(t, outboxDir)
	if owned == 0 {
		t.Fatal("the owner's session left nothing on disk")
	}

	other := outboxEngine(t, outboxDir)
	_ = runOutboxSession(t, other, deadBroker, 200*time.Millisecond)
	if got := queuedOnDisk(t, outboxDir); got != owned {
		t.Fatalf("the file holds %d event(s) after a second engine's session, want the owner's %d", got, owned)
	}
	other.Stop()

	owner.Stop()
	_ = runOutboxSession(t, other, deadBroker, 200*time.Millisecond)
	shared := queuedOnDisk(t, outboxDir)
	if shared <= owned {
		t.Fatalf("the file holds %d event(s); the second engine's session was not added to the owner's %d", shared, owned)
	}
	other.Stop()

	_ = runOutboxSession(t, owner, deadBroker, 200*time.Millisecond)
	if got := queuedOnDisk(t, outboxDir); got <= shared {
		t.Fatalf("the file holds %d event(s); a session after Stop was not added to the %d before it", got, shared)
	}
}
