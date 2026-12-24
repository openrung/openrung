// SPDX-License-Identifier: MPL-2.0

package clienttelemetry

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/openrung/openrung/brokerapi"
)

const (
	// dedicatedFrontTimeout bounds one upload's attempt at the dedicated front.
	dedicatedFrontTimeout = 5 * time.Second
	// dedicatedFrontSkip is how long uploads leave the dedicated front out
	// after it failed one that the broker then answered elsewhere.
	dedicatedFrontSkip = 30 * time.Minute
)

// DedicatedFront is a broker front that serves only telemetry uploads. A
// Manager that has one tries it first and falls back to the front discovery
// chose. It remembers a failure for dedicatedFrontSkip; the engine shares one
// DedicatedFront between its sessions, so that memory outlives a reconnect.
type DedicatedFront struct {
	url string

	mu        sync.Mutex
	skipUntil time.Time
}

// NewDedicatedFront returns the front at url, or nil (no dedicated front) for
// an empty one.
func NewDedicatedFront(url string) *DedicatedFront {
	if url == "" {
		return nil
	}
	return &DedicatedFront{url: url}
}

func (f *DedicatedFront) skipped() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return time.Now().Before(f.skipUntil)
}

func (f *DedicatedFront) skip() {
	f.mu.Lock()
	f.skipUntil = time.Now().Add(dedicatedFrontSkip)
	f.mu.Unlock()
}

// SetDedicatedFront makes uploads try front first; nil sends them straight to
// the front set by SetBrokerFront. An upload in flight is not affected.
func (m *Manager) SetDedicatedFront(front *DedicatedFront) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.dedicated = front
	m.mu.Unlock()
}

// uploader sends the batches of one Heartbeat or Flush call. It holds the
// fronts as they were when the call began.
type uploader struct {
	manager *Manager
	// poster addresses the front discovery chose.
	poster HTTPClient
	// dedicated is tried first, while dedicatedCtx lasts; nil means it is not
	// used by this call.
	dedicated    *DedicatedFront
	dedicatedCtx context.Context
}

func (m *Manager) uploaderLocked(ctx context.Context) uploader {
	return uploader{manager: m, poster: m.poster, dedicated: m.dedicated, dedicatedCtx: ctx}
}

// send passes one batch to post, which uploads it to the given broker URL:
// first to the dedicated front, then, when that fails, to the front discovery
// chose. The TLS mode of each front travels in the context.
//
// The result is always the discovery front's when it was asked. In particular
// a refusal by the dedicated front alone is never returned, so it can never
// make a caller discard the batch.
func (u uploader) send(ctx context.Context, post func(ctx context.Context, brokerURL string) error) error {
	fallback := func() error {
		return post(brokerapi.WithAzureSNI(ctx, u.poster.AzureSNI), u.poster.BaseURL)
	}
	if u.dedicated == nil || u.dedicatedCtx.Err() != nil || u.dedicated.skipped() {
		return fallback()
	}

	attempt, cancel := context.WithTimeout(brokerapi.WithAzureSNI(u.dedicatedCtx, true), dedicatedFrontTimeout)
	err := post(attempt, u.dedicated.url)
	cancel()
	// Read now: the time may also run out while the fallback is under way.
	cutShort := timeUp(u.dedicatedCtx)
	switch {
	case err == nil:
		u.manager.markDedicatedWorked(u.dedicated)
		return nil
	case httpStatus(err) == http.StatusTooManyRequests:
		// The broker's own answer: the other front would only repeat it.
		return err
	case ctx.Err() != nil:
		return ctx.Err()
	}

	fallbackErr := fallback()
	switch {
	case cutShort:
		// The attempt ended with its share of the last upload's time, which is
		// not a failure of the front.
	case !answered(fallbackErr):
		// Neither front got through to the broker, which says nothing about
		// this one.
	case refused(err) && refused(fallbackErr):
		// The broker does not take this batch from anyone.
	default:
		u.dedicated.skip()
	}
	return fallbackErr
}

// sendEvents is send for the in-memory queue, which posts through poster.
func (u uploader) sendEvents(ctx context.Context, events []Event) error {
	return u.send(ctx, func(ctx context.Context, brokerURL string) error {
		poster := u.poster
		poster.BaseURL, poster.AzureSNI = brokerURL, brokerapi.AzureSNIRequested(ctx)
		return poster.Send(ctx, events)
	})
}

func (m *Manager) markDedicatedWorked(front *DedicatedFront) {
	m.mu.Lock()
	if m.dedicated == front {
		m.dedicatedWorked = true
	}
	m.mu.Unlock()
}

// timeUp reports whether ctx is over. A network timeout set to ctx's deadline
// can end an attempt just before ctx itself reports it, so the clock counts too.
func timeUp(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && !time.Now().Before(deadline)
}

// answered reports whether an upload that ended with err got the broker's
// answer: accepted, refused or rate limited, but not a server error, which a
// front also returns when it cannot reach the broker.
func answered(err error) bool {
	status := httpStatus(err)
	return err == nil || refused(err) || status > 0 && status < http.StatusInternalServerError
}

// refused reports a definitive refusal of the batch, which no retry changes.
func refused(err error) bool {
	status := httpStatus(err)
	return errors.Is(err, ErrBatchRejected) ||
		status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}

func httpStatus(err error) int {
	var status interface{ HTTPStatus() int }
	if errors.As(err, &status) {
		return status.HTTPStatus()
	}
	return 0
}
