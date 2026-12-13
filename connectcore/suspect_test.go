package connectcore

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"
)

// suspectFixture is a connected engine whose regular health interval never
// elapses in test time: every sweep a test sees was started by SuspectTunnel.
type suspectFixture struct {
	*Engine
	events *testSink

	tunnelDead   atomic.Bool
	networkAlive atomic.Bool

	mu     sync.Mutex
	sweeps []time.Time
	// entered and release, when set, announce a sweep and hold it until
	// release is closed.
	entered chan struct{}
	release chan struct{}
}

func newSuspectFixture(t *testing.T, suspectTick time.Duration) *suspectFixture {
	t.Helper()
	sink := newTelemetrySink(t)
	fixtures := []brokerapi.RelayDescriptor{
		relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10"),
		relayAt("b", "SG", "", "Singapore", "127.0.0.11"),
	}
	s, events := newLadderService(t, func() []brokerapi.RelayDescriptor { return fixtures })
	f := &suspectFixture{Engine: s, events: events}
	f.networkAlive.Store(true)
	s.healthTick = time.Hour
	s.suspectTick = suspectTick
	s.healthProbe = func(context.Context, int) error {
		f.mu.Lock()
		f.sweeps = append(f.sweeps, time.Now())
		entered, release := f.entered, f.release
		f.mu.Unlock()
		if entered != nil {
			entered <- struct{}{}
			<-release
		}
		if f.tunnelDead.Load() {
			return errors.New("probe timeout")
		}
		return nil
	}
	s.checkNetworkAlive = func(context.Context, []string) bool { return f.networkAlive.Load() }

	if err := s.Connect(sink.srv.URL, "", ""); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, StatusConnected)
	t.Cleanup(func() {
		_ = s.Disconnect()
		waitForStatus(t, s, StatusDisconnected)
		waitIdle(t, s)
	})
	return f
}

func (f *suspectFixture) sweepTimes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.sweeps...)
}

func (f *suspectFixture) waitForSweeps(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.sweepTimes()) < want {
		if time.Now().After(deadline) {
			t.Fatalf("%d health sweep(s), want %d\nlogs:\n%s", len(f.sweepTimes()), want, logLines(f.Engine))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// settle gives the health loop many short intervals in which to do something
// it must not.
func (f *suspectFixture) settle() { time.Sleep(150 * time.Millisecond) }

func (f *suspectFixture) waitForFailover(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.events.noticesOf(NoticeFailoverCompleted)) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no failover\nlogs:\n%s", logLines(f.Engine))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// A host that reports the tunnel failing gets the health monitor's verdict
// without waiting out the regular interval: the sweeps run a short interval
// apart, and the usual threshold with a live network starts the failover.
func TestSuspectTunnelBringsTheVerdictForward(t *testing.T) {
	const suspectTick = 40 * time.Millisecond
	f := newSuspectFixture(t, suspectTick)
	f.tunnelDead.Store(true)

	f.SuspectTunnel()
	f.waitForFailover(t)

	sweeps := f.sweepTimes()
	if len(sweeps) != HealthFailureThreshold {
		t.Fatalf("%d health sweeps before the failover, want the threshold of %d", len(sweeps), HealthFailureThreshold)
	}
	// The short interval is a floor: the spread on it only ever adds.
	for i := 1; i < len(sweeps); i++ {
		if gap := sweeps[i].Sub(sweeps[i-1]); gap < suspectTick {
			t.Fatalf("sweeps %d and %d began %s apart, want at least %s", i, i+1, gap, suspectTick)
		}
	}
	started := f.events.noticesOf(NoticeFailoverStarted)
	if len(started) != 1 || started[0].FromRelayID != "a" || !strings.Contains(started[0].Reason, "health check failed") {
		t.Fatalf("failover notices = %+v; want one health failover from relay a", started)
	}
	waitForRelayLabel(t, f.Engine, "Singapore")
	// The relay that took over starts on the regular interval.
	f.settle()
	if got := len(f.sweepTimes()); got != HealthFailureThreshold {
		t.Fatalf("%d health sweeps after the failover, want no more than the %d before it", got, HealthFailureThreshold)
	}
}

// The health sweep stays the authority. A suspicion about a tunnel that
// answers costs one sweep and ends there.
func TestSuspectTunnelEndsWithAPassingSweep(t *testing.T) {
	f := newSuspectFixture(t, 5*time.Millisecond)

	f.SuspectTunnel()
	f.waitForSweeps(t, 1)
	f.settle()
	if got := len(f.sweepTimes()); got != 1 {
		t.Fatalf("%d health sweeps for a suspicion the first sweep answered, want 1", got)
	}
	if got := f.events.noticesOf(NoticeFailoverStarted); len(got) != 0 {
		t.Fatalf("a healthy tunnel was retired on the host's word: %+v", got)
	}

	// A sweep that fails keeps them coming; the first that passes ends that.
	f.tunnelDead.Store(true)
	f.SuspectTunnel()
	f.waitForSweeps(t, 2)
	f.tunnelDead.Store(false)
	f.waitForSweeps(t, 3)
	f.settle()
	if got := len(f.sweepTimes()); got > HealthFailureThreshold {
		t.Fatalf("%d health sweeps, want them to stop at the one that passed", got)
	}
	if got := f.events.noticesOf(NoticeFailoverStarted); len(got) != 0 {
		t.Fatalf("a tunnel that recovered was retired: %+v", got)
	}
	if state := f.State(); state.Status != StatusConnected {
		t.Fatalf("status = %s, want connected", state.Status)
	}
}

// The network-alive gate applies to a suspicion as it does to the regular
// interval: with the local network down nothing fails over, and the sweeps go
// back to the regular interval instead of continuing a short one apart.
func TestSuspectTunnelDoesNotFailOverDuringALocalOutage(t *testing.T) {
	f := newSuspectFixture(t, 5*time.Millisecond)
	f.tunnelDead.Store(true)
	f.networkAlive.Store(false)

	f.SuspectTunnel()
	f.waitForSweeps(t, HealthFailureThreshold)
	f.settle()
	if got := len(f.sweepTimes()); got != HealthFailureThreshold {
		t.Fatalf("%d health sweeps during a local outage, want them to stop at the threshold of %d", got, HealthFailureThreshold)
	}
	if got := f.events.noticesOf(NoticeFailoverStarted); len(got) != 0 {
		t.Fatalf("a local outage retired the relay: %+v", got)
	}
	if state := f.State(); state.Status != StatusConnected {
		t.Fatalf("status = %s during a local outage, want connected", state.Status)
	}
	if logs := logLines(f.Engine); !strings.Contains(logs, "assuming a local outage") {
		t.Fatalf("the gate did not explain itself\nlogs:\n%s", logs)
	}

	// The network returns and the tunnel is still dead. The failures already
	// counted stand, so the next report is one sweep from the verdict.
	f.networkAlive.Store(true)
	f.SuspectTunnel()
	f.waitForFailover(t)
	if got := len(f.sweepTimes()); got != HealthFailureThreshold+1 {
		t.Fatalf("%d health sweeps, want one more than the %d of the outage", got, HealthFailureThreshold)
	}
}

// However often a host reports, the sweeps it starts are a short interval
// apart: a burst of reports is not a burst of sweeps.
func TestSuspectTunnelBurstIsNotABurstOfSweeps(t *testing.T) {
	const tick = 80 * time.Millisecond
	f := newSuspectFixture(t, tick)

	for report := 0; report < 200; report++ {
		f.SuspectTunnel()
		if report%20 == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	f.waitForSweeps(t, 1)
	time.Sleep(3 * tick)
	sweeps := f.sweepTimes()
	// The first report is checked at once. Whatever arrived after that sweep
	// passed is one more suspicion, checked an interval later.
	if len(sweeps) > 2 {
		t.Fatalf("%d health sweeps for one burst of reports, want at most 2", len(sweeps))
	}
	if len(sweeps) == 2 {
		if gap := sweeps[1].Sub(sweeps[0]); gap < tick {
			t.Fatalf("two sweeps %s apart, want at least %s", gap, tick)
		}
	}
}

// A report made while a sweep is running is answered by that sweep. When it
// passes, the report does not start another.
func TestSuspectTunnelReportDuringASweepIsAnsweredByIt(t *testing.T) {
	f := newSuspectFixture(t, 5*time.Millisecond)
	f.mu.Lock()
	f.entered, f.release = make(chan struct{}, 8), make(chan struct{})
	entered, release := f.entered, f.release
	f.mu.Unlock()

	f.SuspectTunnel()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the report never started a sweep")
	}
	f.SuspectTunnel() // the sweep that will answer it is already running
	close(release)

	f.settle()
	if got := len(f.sweepTimes()); got != 1 {
		t.Fatalf("%d health sweeps, want the one that was running when the second report came", got)
	}
	if got := f.events.noticesOf(NoticeFailoverStarted); len(got) != 0 {
		t.Fatalf("a healthy tunnel was retired: %+v", got)
	}
}

// A report with nothing promoted has nothing to check, and one left over from
// a run that is gone says nothing about the next.
func TestSuspectTunnelNeedsAPromotedTunnel(t *testing.T) {
	fixtures := []brokerapi.RelayDescriptor{relayAt("a", "JP", "Tokyo", "Japan", "127.0.0.10")}
	s, _ := newLadderService(t, func() []brokerapi.RelayDescriptor { return fixtures })
	s.SuspectTunnel() // no session at all

	sink := newTelemetrySink(t)
	s.healthTick = time.Hour
	s.suspectTick = time.Millisecond
	var sweeps atomic.Int32
	s.healthProbe = func(context.Context, int) error {
		sweeps.Add(1)
		return nil
	}
	readyGate, release := holdReadiness(s)
	if err := s.Connect(sink.srv.URL, "", ""); err != nil {
		t.Fatal(err)
	}
	<-readyGate
	s.SuspectTunnel() // a candidate is being tried, none is promoted
	release()
	waitForStatus(t, s, StatusConnected)
	time.Sleep(100 * time.Millisecond)
	if got := sweeps.Load(); got != 0 {
		t.Fatalf("%d health sweep(s) for a report made before the tunnel was promoted, want none", got)
	}
	_ = s.Disconnect()
	waitForStatus(t, s, StatusDisconnected)
	waitIdle(t, s)
}
