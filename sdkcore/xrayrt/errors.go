// SPDX-License-Identifier: MPL-2.0

package xrayrt

import (
	"errors"
	"os"
	"strings"
	"sync"
	"syscall"
)

// ErrRunStopped is returned by a run's DialContext once the run has stopped.
var ErrRunStopped = errors.New("xrayrt: the tunnel run has stopped")

// outboundError is the failure Xray-core reported for one connection. A dial
// through the core returns before the relay is contacted, so this is the only
// place the reason a relay could not be reached becomes visible: it is
// returned from the connection's Read and Write in place of the bare
// closed-pipe error the core's pipe gives.
//
// Error carries Xray's own text. cause is the typed equivalent the shared
// failure classifier (clienttelemetry.ClassifyError) matches on, when the
// text names one. TelemetrySafe drops Xray's text, which can name the
// destination of the connection.
type outboundError struct {
	text  string
	cause error
}

func (e *outboundError) Error() string { return "tunnel core: " + e.text }

func (e *outboundError) Unwrap() error { return e.cause }

func (e *outboundError) TelemetrySafe() string {
	if e.cause != nil {
		return "tunnel core: outbound failed: " + e.cause.Error()
	}
	return "tunnel core: outbound failed"
}

func newOutboundError(reported error) *outboundError {
	return &outboundError{text: reported.Error(), cause: typedCause(reported)}
}

// typedCause recovers the operating-system error behind an Xray failure.
// Xray retries a dial and then reports the attempts as text, so the typed
// error is usually gone by the time the failure is reported; the text of the
// standard library's errors is what remains.
func typedCause(reported error) error {
	var errno syscall.Errno
	if errors.As(reported, &errno) {
		return errno
	}
	text := strings.ToLower(reported.Error())
	switch {
	case strings.Contains(text, "connection refused"):
		return syscall.ECONNREFUSED
	case strings.Contains(text, "connection reset"):
		return syscall.ECONNRESET
	case strings.Contains(text, "network is unreachable"):
		return syscall.ENETUNREACH
	case strings.Contains(text, "no route to host"):
		return syscall.EHOSTUNREACH
	case strings.Contains(text, "i/o timeout"),
		strings.Contains(text, "timed out"),
		strings.Contains(text, "deadline exceeded"):
		return os.ErrDeadlineExceeded
	}
	return nil
}

// errorTracker receives the outbound's failure for one connection. Xray
// submits it before it interrupts the connection's pipes, so a Read that
// fails because of the outbound always finds it here.
type errorTracker struct {
	mu  sync.Mutex
	err *outboundError
}

// SubmitError implements session.TrackedRequestErrorFeedback.
func (t *errorTracker) SubmitError(err error) {
	if err == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err == nil {
		t.err = newOutboundError(err)
	}
}

func (t *errorTracker) reported() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err == nil {
		return nil
	}
	return t.err
}
