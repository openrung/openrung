// SPDX-License-Identifier: MPL-2.0

package clienttelemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openrung/openrung/brokerapi"
)

const (
	dedicatedHost = "dedicated.example.com"
	winnerHost    = "winner.example.com"
)

var errUnreachable = errors.New("connection refused")

// frontRig is a Manager whose uploads end at two fake fronts: the dedicated
// one and discovery's winner. Each accepts a batch unless answer says
// otherwise. It runs in a synctest bubble, so its timeouts take no real time.
type frontRig struct {
	*Manager
	front *DedicatedFront
	// pending counts the queued events, on disk or in memory.
	pending func() int

	mu        sync.Mutex
	answer    map[string]func(ctx context.Context, events []Event) (int, error)
	attempts  []string
	delivered map[string][]string // front host to event names
	sni       map[string]bool
}

func status(code int) func(context.Context, []Event) (int, error) {
	return func(context.Context, []Event) (int, error) { return code, nil }
}

func hang(ctx context.Context, _ []Event) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

func unreachable(context.Context, []Event) (int, error) { return 0, errUnreachable }

func (r *frontRig) RoundTrip(req *http.Request) (*http.Response, error) {
	var batch decodedBatch
	if err := json.NewDecoder(req.Body).Decode(&batch); err != nil {
		return nil, err
	}
	host := req.URL.Host
	r.mu.Lock()
	r.attempts = append(r.attempts, host)
	r.sni[host] = brokerapi.AzureSNIRequested(req.Context())
	answer := r.answer[host]
	r.mu.Unlock()
	code := http.StatusAccepted
	if answer != nil {
		var err error
		if code, err = answer(req.Context(), batch.Events); err != nil {
			return nil, err
		}
	}
	if code < 300 {
		r.mu.Lock()
		for _, event := range batch.Events {
			r.delivered[host] = append(r.delivered[host], event.Event)
		}
		r.mu.Unlock()
	}
	return jsonResponse(req, code, `{}`), nil
}

func (r *frontRig) set(host string, answer func(context.Context, []Event) (int, error)) {
	r.mu.Lock()
	r.answer[host] = answer
	r.mu.Unlock()
}

// tried returns the fronts asked since the last call, in order.
func (r *frontRig) tried() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	attempts := r.attempts
	r.attempts = nil
	return attempts
}

func (r *frontRig) expectTried(t *testing.T, step string, want ...string) {
	t.Helper()
	if got := r.tried(); !slices.Equal(got, want) {
		t.Fatalf("%s: fronts tried = %v, want %v", step, got, want)
	}
}

func newFrontRig(t *testing.T, persistent bool, front *DedicatedFront) *frontRig {
	t.Helper()
	r := &frontRig{front: front, answer: map[string]func(context.Context, []Event) (int, error){},
		delivered: map[string][]string{}, sni: map[string]bool{}}
	httpClient := &http.Client{Transport: r}
	mgr, err := NewWithClientID("https://"+winnerHost+"/", "test", brokerapi.PlatformNone, "client", httpClient)
	if err != nil {
		t.Fatal(err)
	}
	r.Manager = mgr
	r.pending = func() int {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		return len(mgr.outbox)
	}
	if persistent {
		// The send function classifies a refusal the way the hosts' do.
		outbox, err := NewOutbox(t.TempDir(), testOutboxFileName, func(ctx context.Context, brokerURL string, events []Event) error {
			err := HTTPClient{BaseURL: brokerURL, HTTP: httpClient}.Send(ctx, events)
			if refused(err) {
				return fmt.Errorf("%w: %w", ErrBatchRejected, err)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(outbox.Close)
		mgr.UsePersistentOutbox(outbox)
		r.pending = outbox.PendingCount
	}
	mgr.SetDedicatedFront(front)
	r.begin(t)
	return r
}

func (r *frontRig) begin(t *testing.T) {
	t.Helper()
	if _, err := r.BeginSession(); err != nil {
		t.Fatal(err)
	}
	r.MarkConnected("relay")
}

func newTestFront() *DedicatedFront { return NewDedicatedFront("https://" + dedicatedHost + "/") }

// onBothQueues runs test with the in-memory queue and with the disk queue.
func onBothQueues(t *testing.T, test func(t *testing.T, r *frontRig)) {
	for name, persistent := range map[string]bool{"memory": false, "disk": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, newFrontRig(t, persistent, newTestFront())) })
		})
	}
}

func TestUploadsUseTheDedicatedFrontFirst(t *testing.T) {
	onBothQueues(t, func(t *testing.T, r *frontRig) {
		r.Record("queued", "", nil, nil)
		if err := r.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.Record("flushed", "", nil, nil)
		if err := r.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.expectTried(t, "heartbeat and flush", dedicatedHost, dedicatedHost)
		if want := []string{"queued", "session_heartbeat", "flushed"}; !slices.Equal(r.delivered[dedicatedHost], want) {
			t.Fatalf("delivered = %v, want %v", r.delivered[dedicatedHost], want)
		}
		if !r.sni[dedicatedHost] {
			t.Fatal("the dedicated front was not asked for with its certificate checked by name")
		}
		if r.pending() != 0 {
			t.Fatalf("%d events left in the queue", r.pending())
		}
	})
}

// Every way the dedicated front can fail sends the same upload to the winner
// and leaves the front out for 30 minutes.
func TestDedicatedFrontFailureFallsBackAndIsRemembered(t *testing.T) {
	for name, failure := range map[string]func(context.Context, []Event) (int, error){
		"unreachable": unreachable, "hang": hang,
		"403": status(403), "404": status(404), "408": status(408), "500": status(500), "503": status(503),
	} {
		t.Run(name, func(t *testing.T) {
			onBothQueues(t, func(t *testing.T, r *frontRig) {
				r.set(dedicatedHost, failure)
				r.Record("queued", "", nil, nil)
				start := time.Now()
				if err := r.Heartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
				wantTime := time.Duration(0)
				if name == "hang" {
					wantTime = 5 * time.Second
				}
				if took := time.Since(start); took != wantTime {
					t.Fatalf("upload took %s, want %s", took, wantTime)
				}
				r.expectTried(t, "first upload", dedicatedHost, winnerHost)
				if want := []string{"queued", "session_heartbeat"}; !slices.Equal(r.delivered[winnerHost], want) {
					t.Fatalf("delivered to the winner = %v, want %v", r.delivered[winnerHost], want)
				}
				if r.sni[winnerHost] {
					t.Fatal("the winner was asked in the dedicated front's TLS mode")
				}

				r.set(dedicatedHost, nil)
				time.Sleep(30*time.Minute - time.Nanosecond)
				if err := r.Heartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
				r.expectTried(t, "within 30 minutes", winnerHost)
				time.Sleep(time.Nanosecond)
				if err := r.Heartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
				r.expectTried(t, "after 30 minutes", dedicatedHost)
			})
		})
	}
}

// A rate limit is the broker's own answer: it is not sent again elsewhere and
// says nothing against the front.
func TestDedicatedFrontRateLimitIsNotSentAgain(t *testing.T) {
	onBothQueues(t, func(t *testing.T, r *frontRig) {
		r.set(dedicatedHost, status(429))
		r.Record("queued", "", nil, nil)
		if err := r.Flush(t.Context()); httpStatus(err) != 429 {
			t.Fatalf("flush = %v, want the rate limit", err)
		}
		r.expectTried(t, "rate limited", dedicatedHost)
		if r.pending() != 1 {
			t.Fatalf("%d events queued, want the rate-limited one", r.pending())
		}
		r.set(dedicatedHost, nil)
		if err := r.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.expectTried(t, "next upload", dedicatedHost)
	})
}

// When the winner fails too, nothing shows that the dedicated front is at
// fault, and a refusal by that front alone deletes nothing.
func TestBothFrontsFailingKeepsTheQueueAndTheFront(t *testing.T) {
	for name, failure := range map[string]func(context.Context, []Event) (int, error){
		"offline": unreachable, "refused by the dedicated front": status(400),
	} {
		t.Run(name, func(t *testing.T) {
			onBothQueues(t, func(t *testing.T, r *frontRig) {
				r.set(dedicatedHost, failure)
				r.set(winnerHost, unreachable)
				r.Record("queued", "", nil, nil)
				if err := r.Flush(t.Context()); !errors.Is(err, errUnreachable) || errors.Is(err, ErrBatchRejected) {
					t.Fatalf("flush = %v, want the winner's failure", err)
				}
				r.expectTried(t, "both failing", dedicatedHost, winnerHost)
				if r.pending() != 1 {
					t.Fatalf("%d events queued, want 1", r.pending())
				}
				r.set(dedicatedHost, nil)
				if err := r.Flush(t.Context()); err != nil {
					t.Fatal(err)
				}
				r.expectTried(t, "next upload", dedicatedHost)
			})
		})
	}
}

// A call that ends while the dedicated front refuses a batch must not pass
// that refusal on: the winner was never asked, so the batch stays.
func TestDedicatedFrontRefusalWithoutTimeForTheWinnerDeletesNothing(t *testing.T) {
	onBothQueues(t, func(t *testing.T, r *frontRig) {
		ctx, cancel := context.WithCancel(t.Context())
		r.set(dedicatedHost, func(context.Context, []Event) (int, error) {
			cancel()
			return 400, nil
		})
		r.Record("queued", "", nil, nil)
		if err := r.Flush(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("flush = %v, want canceled", err)
		}
		if r.pending() != 1 {
			t.Fatalf("%d events queued, want 1", r.pending())
		}
	})
}

// A batch both fronts refuse is deleted, alone: the queue behind it drains,
// and the dedicated front stays in use.
func TestBatchRefusedByBothFrontsIsDeletedAlone(t *testing.T) {
	onBothQueues(t, func(t *testing.T, r *frontRig) {
		refuseBad := func(_ context.Context, events []Event) (int, error) {
			if events[0].Event == "bad" {
				return 400, nil
			}
			return 202, nil
		}
		r.set(dedicatedHost, refuseBad)
		r.set(winnerHost, refuseBad)
		// Fill the first batch so the good event starts a new one on either queue.
		for range uploadBatchSize {
			r.Record("bad", "", nil, nil)
		}
		r.Record("good", "", nil, nil)

		err := r.Flush(t.Context())
		if httpStatus(err) != 400 {
			t.Fatalf("flush = %v, want the refusal", err)
		}
		if r.store != nil && !errors.Is(err, ErrBatchRejected) {
			t.Fatalf("outbox lost ErrBatchRejected: %v", err)
		}
		r.expectTried(t, "refused batch", dedicatedHost, winnerHost)
		if r.pending() != 1 {
			t.Fatalf("%d events queued, want the good one", r.pending())
		}
		if err := r.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.expectTried(t, "batch behind it", dedicatedHost)
		if !slices.Equal(r.delivered[dedicatedHost], []string{"good"}) || r.pending() != 0 {
			t.Fatalf("delivered = %v with %d left", r.delivered[dedicatedHost], r.pending())
		}
	})
}

// A rejected heartbeat may itself be at fault. Retry its queued events alone.
func TestRefusedHeartbeatKeepsQueuedEvents(t *testing.T) {
	onBothQueues(t, func(t *testing.T, r *frontRig) {
		r.set(dedicatedHost, status(400))
		r.set(winnerHost, status(400))
		r.Record("queued", "", nil, nil)
		if err := r.Heartbeat(t.Context()); httpStatus(err) != 400 {
			t.Fatalf("heartbeat = %v, want the refusal", err)
		}
		// Together, then the heartbeat alone.
		r.expectTried(t, "refused heartbeat", dedicatedHost, winnerHost, dedicatedHost, winnerHost)
		r.set(dedicatedHost, nil)
		if err := r.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := r.delivered[dedicatedHost]; !slices.Equal(got, []string{"queued"}) {
			t.Fatalf("delivered = %v, want only the queued event", got)
		}
	})
}

// A queued event the broker refuses does not hold back the heartbeat, and is
// dropped at once, so the next heartbeat is an ordinary one.
func TestHeartbeatPassesARefusedQueuedEvent(t *testing.T) {
	onBothQueues(t, func(t *testing.T, r *frontRig) {
		refuseBad := func(_ context.Context, events []Event) (int, error) {
			if slices.ContainsFunc(events, func(e Event) bool { return e.Event == "bad" }) {
				return 400, nil
			}
			return 202, nil
		}
		r.set(dedicatedHost, refuseBad)
		r.set(winnerHost, refuseBad)
		r.Record("bad", "", nil, nil)
		if err := r.Heartbeat(t.Context()); httpStatus(err) != 400 {
			t.Fatalf("heartbeat = %v, want the queue's refusal", err)
		}
		r.expectTried(t, "together, the heartbeat alone, the queue alone",
			dedicatedHost, winnerHost, dedicatedHost, dedicatedHost, winnerHost)
		if r.pending() != 0 {
			t.Fatalf("%d events queued, want the refused one dropped", r.pending())
		}
		if err := r.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.expectTried(t, "next heartbeat", dedicatedHost)
		if got := r.delivered[dedicatedHost]; !slices.Equal(got, []string{"session_heartbeat", "session_heartbeat"}) {
			t.Fatalf("delivered = %v, want two heartbeats", got)
		}
	})
}

// The fallback is whatever discovery chose last, in its own TLS mode.
func TestFallbackFollowsTheDiscoveryWinner(t *testing.T) {
	onBothQueues(t, func(t *testing.T, r *frontRig) {
		const recovered = "recovered.example.com"
		r.set(dedicatedHost, unreachable)
		if err := r.SetBrokerFront("https://"+recovered+"/", true); err != nil {
			t.Fatal(err)
		}
		r.Record("queued", "", nil, nil)
		if err := r.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.expectTried(t, "after a recovery", dedicatedHost, recovered)
		if !r.sni[recovered] {
			t.Fatal("the new winner lost its TLS mode")
		}

		// Without a dedicated front uploads go straight to the winner.
		r.SetDedicatedFront(nil)
		r.Record("queued", "", nil, nil)
		if err := r.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.expectTried(t, "no dedicated front", recovered)
	})
}

// flushFinal is the last upload of a session as the engine sends it: budget in
// all, 40% of it for the dedicated front. It returns how long that took.
func flushFinal(t *testing.T, r *frontRig, budget time.Duration) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	dedicatedCtx, cancelDedicated := context.WithTimeout(ctx, budget*2/5)
	defer cancelDedicated()
	start := time.Now()
	r.Record("last", "", nil, nil)
	if err := r.FlushFinal(ctx, dedicatedCtx); err != nil {
		t.Fatalf("final flush: %v", err)
	}
	if r.pending() != 0 {
		t.Fatalf("%d events left after the final flush", r.pending())
	}
	return time.Since(start)
}

func TestFinalFlushUsesTheDedicatedFrontOnlyOnceItWorked(t *testing.T) {
	onBothQueues(t, func(t *testing.T, r *frontRig) {
		flushFinal(t, r, time.Second)
		r.expectTried(t, "not used before", winnerHost)

		if err := r.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.expectTried(t, "heartbeat", dedicatedHost)
		flushFinal(t, r, time.Second)
		r.expectTried(t, "worked before", dedicatedHost)

		// It worked in the session before this one, not in this one.
		r.begin(t)
		flushFinal(t, r, time.Second)
		r.expectTried(t, "new session", winnerHost)

		// It worked in this session and then failed.
		if err := r.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.set(dedicatedHost, status(503))
		if err := r.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.tried()
		flushFinal(t, r, time.Second)
		r.expectTried(t, "being left out", winnerHost)
	})
}

func TestFinalFlushArrivesWhenTheDedicatedFrontHangs(t *testing.T) {
	for _, budget := range []time.Duration{time.Second, 5 * time.Second, 20 * time.Second} {
		t.Run(budget.String(), func(t *testing.T) {
			onBothQueues(t, func(t *testing.T, r *frontRig) {
				if err := r.Heartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
				r.tried()
				r.set(dedicatedHost, hang)
				// A share longer than the ordinary limit does not extend it.
				want := min(budget*2/5, 5*time.Second)
				if took := flushFinal(t, r, budget); took != want {
					t.Fatalf("the final flush took %s, want %s", took, want)
				}
				r.expectTried(t, "final flush", dedicatedHost, winnerHost)
				if got := r.delivered[winnerHost]; !slices.Contains(got, "last") {
					t.Fatalf("delivered to the winner = %v", got)
				}

				// Only a full 5-second attempt counts as a failure.
				r.set(dedicatedHost, nil)
				if err := r.Heartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
				next := dedicatedHost
				if want == 5*time.Second {
					next = winnerHost
				}
				r.expectTried(t, "next upload", next)
			})
		})
	}
}

// A front that fails by itself is remembered however long the winner then takes.
func TestFinalFlushRemembersAFailureWhenTheWinnerIsSlow(t *testing.T) {
	onBothQueues(t, func(t *testing.T, r *frontRig) {
		if err := r.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.set(dedicatedHost, unreachable)
		r.set(winnerHost, func(context.Context, []Event) (int, error) {
			time.Sleep(3 * time.Second) // past the dedicated front's 2 seconds
			return 202, nil
		})
		flushFinal(t, r, 5*time.Second)
		r.tried()
		if err := r.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.expectTried(t, "next upload", winnerHost)
	})
}

// A dial may report its timeout at the deadline before the context does. That
// is still the end of the share, not a failure of the front.
func TestFinalFlushTimeoutAtTheDeadlineIsNotAFailure(t *testing.T) {
	onBothQueues(t, func(t *testing.T, r *frontRig) {
		if err := r.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.set(dedicatedHost, func(ctx context.Context, _ []Event) (int, error) {
			deadline, _ := ctx.Deadline()
			time.Sleep(time.Until(deadline))
			return 0, os.ErrDeadlineExceeded
		})
		flushFinal(t, r, 5*time.Second)
		r.set(dedicatedHost, nil)
		r.tried()
		if err := r.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.expectTried(t, "next upload", dedicatedHost)
	})
}

// The share is for the whole last upload: once it is used up, the remaining
// batches go straight to the winner.
func TestFinalFlushSharesTheTimeBetweenAllBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFrontRig(t, true, newTestFront())
		for range 3 {
			r.Record("earlier", "", nil, nil)
			r.begin(t)
		}
		r.Manager.mu.Lock()
		r.dedicatedWorked = true
		r.Manager.mu.Unlock()
		r.set(dedicatedHost, hang)
		if took := flushFinal(t, r, 5*time.Second); took != 2*time.Second {
			t.Fatalf("the final flush took %s, want 2s", took)
		}
		r.expectTried(t, "four batches", dedicatedHost, winnerHost, winnerHost, winnerHost, winnerHost)
	})
}

// Managers of successive sessions share one front, and so its failures.
func TestDedicatedFrontFailureIsSharedBetweenManagers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		front := newTestFront()
		first := newFrontRig(t, false, front)
		first.set(dedicatedHost, status(503))
		if err := first.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		second := newFrontRig(t, false, front)
		if err := second.Heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		second.expectTried(t, "next session", winnerHost)
	})
}

// heartbeatTimes runs the loop and returns when each heartbeat was sent.
func heartbeatTimes(t *testing.T, r *frontRig, interval time.Duration) (times func() []time.Time, stop func()) {
	var mu sync.Mutex
	var sent []time.Time
	r.set(dedicatedHost, func(context.Context, []Event) (int, error) {
		mu.Lock()
		sent = append(sent, time.Now())
		mu.Unlock()
		return 202, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.RunHeartbeatLoopGated(ctx, interval, nil)
	}()
	return func() []time.Time {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(sent)
		}, func() {
			cancel()
			<-done
		}
}

func between(t *testing.T, what string, got, low, high time.Duration) {
	t.Helper()
	if got < low || got > high {
		t.Fatalf("%s after %s, want %s to %s", what, got, low, high)
	}
}

func TestHeartbeatCadence(t *testing.T) {
	for range 20 { // the delays are random
		synctest.Test(t, func(t *testing.T) {
			r := newFrontRig(t, false, newTestFront())
			start := time.Now()
			times, stop := heartbeatTimes(t, r, 0)
			defer stop()
			time.Sleep(10 * time.Minute)
			sent := times()
			if len(sent) < 3 {
				t.Fatalf("%d heartbeats in 10 minutes", len(sent))
			}
			between(t, "first heartbeat", sent[0].Sub(start), 50*time.Second, 70*time.Second)
			for i := 1; i < len(sent); i++ {
				between(t, "next heartbeat", sent[i].Sub(sent[i-1]), 150*time.Second, 210*time.Second)
			}
		})
	}
}

func TestHeartbeatComesEarlyOnANewRelay(t *testing.T) {
	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			r := newFrontRig(t, false, newTestFront())
			times, stop := heartbeatTimes(t, r, 0)
			defer stop()
			time.Sleep(71 * time.Second) // the first heartbeat is out

			r.MarkConnected("relay") // the same relay again changes nothing
			time.Sleep(71 * time.Second)
			if got := len(times()); got != 1 {
				t.Fatalf("%d heartbeats, want 1: the relay did not change", got)
			}

			moved := time.Now()
			r.MarkConnected("other")
			time.Sleep(71 * time.Second)
			sent := times()
			if len(sent) < 2 {
				t.Fatal("no heartbeat within 70 seconds of moving to another relay")
			}
			// No later than 70 seconds, and no later than it was due anyway.
			between(t, "heartbeat on the new relay", sent[1].Sub(moved), 0, 70*time.Second)
			if low := min(50*time.Second, 150*time.Second-moved.Sub(sent[0])); sent[1].Sub(moved) < low {
				t.Fatalf("heartbeat %s after the move, want at least %s", sent[1].Sub(moved), low)
			}
			time.Sleep(4 * time.Minute)
			sent = times()
			between(t, "the one after it", sent[2].Sub(sent[1]), 150*time.Second, 210*time.Second)
		})
	}
}

// A move made while an upload is in flight counts from the move, not from the
// end of the upload.
func TestHeartbeatOnANewRelayCountsFromTheMove(t *testing.T) {
	for _, upload := range []time.Duration{16 * time.Second, 90 * time.Second} {
		t.Run(upload.String(), func(t *testing.T) {
			for range 20 {
				synctest.Test(t, func(t *testing.T) {
					r := newFrontRig(t, false, nil)
					var sent []time.Time
					r.set(winnerHost, func(context.Context, []Event) (int, error) {
						sent = append(sent, time.Now())
						if len(sent) == 1 {
							r.MarkConnected("other")
							time.Sleep(upload)
						}
						return 202, nil
					})
					ctx, cancel := context.WithTimeout(t.Context(), 7*time.Minute)
					defer cancel()
					r.RunHeartbeatLoop(ctx)
					if len(sent) < 3 {
						t.Fatalf("%d heartbeats, want 3", len(sent))
					}
					// At once when the upload took longer than the early delay.
					between(t, "heartbeat on the new relay", sent[1].Sub(sent[0]), max(50*time.Second, upload), max(70*time.Second, upload))
					between(t, "the one after it", sent[2].Sub(sent[1]), 150*time.Second, 210*time.Second)
				})
			}
		})
	}
}

// A heartbeat held by a pause reports the relay the session moved to meanwhile,
// so the move does not bring the next one forward.
func TestHeartbeatHeldByAPauseCoversTheMove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFrontRig(t, false, nil)
		var sent []time.Time
		r.set(winnerHost, func(context.Context, []Event) (int, error) {
			sent = append(sent, time.Now())
			return 202, nil
		})
		held := false
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		r.RunHeartbeatLoopGated(ctx, 0, func(context.Context) bool {
			if !held {
				held = true
				r.MarkConnected("other")
				time.Sleep(2 * time.Minute)
			}
			return true
		})
		if len(sent) < 2 {
			t.Fatalf("%d heartbeats, want at least 2", len(sent))
		}
		between(t, "next heartbeat", sent[1].Sub(sent[0]), 150*time.Second, 210*time.Second)
	})
}

func TestFixedHeartbeatIntervalIgnoresRelayChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFrontRig(t, false, newTestFront())
		start := time.Now()
		times, stop := heartbeatTimes(t, r, 10*time.Minute)
		defer stop()
		time.Sleep(time.Minute)
		r.MarkConnected("other")
		time.Sleep(20 * time.Minute)
		sent := times()
		if len(sent) != 2 || sent[0].Sub(start) != 10*time.Minute || sent[1].Sub(start) != 20*time.Minute {
			t.Fatalf("heartbeats at %v from %v", sent, start)
		}
	})
}
