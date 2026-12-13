// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/openrung/openrung/brokerapi"
)

// Access-path telemetry (ADR-006 follow-up).
//
// Every connect that reaches the relay fetch records how per-user access
// went as an `access_outcome` attribute on its terminal connect event
// (connection_succeeded or connection_failed), and a successful connect also
// records `relay_source`: whether the relay it ended up on came from the
// access answer (a lease credential) or from the public list (the shared
// credential). Both are closed token sets, pinned by
// contract/vectors/access_outcome.json exactly like failure_reason is pinned
// by classification.json: the broker dashboard groups by them, so a token
// cannot change meaning after clients have shipped it. A connect that ends
// before the fetch (a local setup failure, a cancel) carries neither.
//
// A connect whose access exchange sent a request also records how many
// broker fronts it asked (`access_fronts_tried`), and one whose exchange had
// a failing step records the first such step: where it failed
// (`access_failure_stage`) and how (`access_failure_kind`). The first failure
// is reported even when a later try succeeded, so `granted` with a stage is a
// connect a retry or another front rescued. These three are closed token
// sets in the same vector file. None carries free text, a hostname or a
// status code.

// access_outcome tokens.
const (
	// accessOutcomeGranted: the access answer was used as the candidate list.
	accessOutcomeGranted = "granted"
	// accessOutcomeNoKey: this installation has no key, so the public list
	// was used without asking.
	accessOutcomeNoKey = "no_key"
	// accessOutcomeNotRequested: a key exists but the connect's target cannot
	// be expressed to the access endpoint (a label-only target), so the
	// public list was used without asking.
	accessOutcomeNotRequested = "not_requested"
	// accessOutcomeUnsupported: the broker has no user/access endpoints.
	accessOutcomeUnsupported = "unsupported"
	// accessOutcomeFrontUnbound: the only reachable front cannot carry an
	// authenticated request (the endpoint-unbound no-SNI mode).
	accessOutcomeFrontUnbound = "front_unbound"
	// accessOutcomeDenied: the broker refused this installation (403); the
	// connect ends there.
	accessOutcomeDenied = "denied"
	// accessOutcomeUnapplied: the broker issued leases but no relay installed
	// them within the bounded retries (503).
	accessOutcomeUnapplied = "unapplied"
	// accessOutcomeRateLimited: the access request was rate limited (429).
	accessOutcomeRateLimited = "rate_limited"
	// accessOutcomeEmpty: the answer named no relay the ladder could use for
	// the target.
	accessOutcomeEmpty = "empty"
	// accessOutcomeError: any other failure of the access request.
	accessOutcomeError = "error"
	// accessOutcomeFallbackPublic: access was granted, every leased candidate
	// failed, and the public list carried the connect instead.
	accessOutcomeFallbackPublic = "fallback_public"
	// accessOutcomeEnrollmentRefused: the broker refused to enroll this
	// installation from the current (datacenter) network; the public list
	// was used.
	accessOutcomeEnrollmentRefused = "enrollment_refused"
)

// accessOutcomes is the closed set, in the order the vector file lists it.
var accessOutcomes = []string{
	accessOutcomeGranted, accessOutcomeNoKey, accessOutcomeNotRequested,
	accessOutcomeUnsupported, accessOutcomeFrontUnbound, accessOutcomeDenied,
	accessOutcomeUnapplied, accessOutcomeRateLimited, accessOutcomeEmpty,
	accessOutcomeError, accessOutcomeFallbackPublic, accessOutcomeEnrollmentRefused,
}

// relay_source tokens: where the connected relay's descriptor came from.
const (
	relaySourceAccess = "access"
	relaySourcePublic = "public"
)

var relaySources = []string{relaySourceAccess, relaySourcePublic}

// access_failure_stage tokens: the step of the access exchange that failed.
const (
	// accessStageKey: reading the installation key or signing with it.
	accessStageKey = "key"
	// accessStageChallenge: the challenge request.
	accessStageChallenge = "challenge"
	// accessStageAuth: the authentication request.
	accessStageAuth = "auth"
	// accessStageAccess: the access request, up to and including its status.
	accessStageAccess = "access"
	// accessStageVerify: the access answer arrived with a success status
	// and was rejected.
	accessStageVerify = "verify"
)

var accessFailureStages = []string{
	accessStageKey, accessStageChallenge, accessStageAuth, accessStageAccess, accessStageVerify,
}

// access_failure_kind tokens: how that step failed.
const (
	// accessKindTimeout: no answer within the time allowed.
	accessKindTimeout = "timeout"
	// accessKindTransport: the connection failed or broke off (name
	// resolution, connect, TLS, reset, truncated body).
	accessKindTransport = "transport"
	// accessKindStatus4xx, accessKindStatus5xx: an HTTP error status in that
	// class, other than 429.
	accessKindStatus4xx = "status_4xx"
	accessKindStatus5xx = "status_5xx"
	// accessKindRateLimited: HTTP 429.
	accessKindRateLimited = "rate_limited"
	// accessKindStatusOther: any other non-success status (a redirect, which
	// is never followed).
	accessKindStatusOther = "status_other"
	// accessKindClock: rejected in a way a wrong device clock produces (an
	// expired signed answer or an expired certificate).
	accessKindClock = "clock"
	// accessKindSignature: the access answer did not verify (signature,
	// channel or schema).
	accessKindSignature = "signature"
	// accessKindInvalid: an answer with a success status that could not be
	// used (malformed, missing fields, oversized).
	accessKindInvalid = "invalid"
	// accessKindLocal: a step on this device failed (the installation key
	// could not be read or could not sign).
	accessKindLocal = "local"
)

var accessFailureKinds = []string{
	accessKindTimeout, accessKindTransport, accessKindStatus4xx, accessKindStatus5xx,
	accessKindRateLimited, accessKindStatusOther, accessKindClock, accessKindSignature,
	accessKindInvalid, accessKindLocal,
}

// access_fronts_tried tokens: the count of distinct broker fronts the access
// exchange sent a request to, as a decimal string; the last token also
// stands for any larger count.
var accessFrontsTriedTokens = []string{"1", "2", "3", "4"}

func accessFrontsTriedToken(fronts int) string {
	return strconv.Itoa(min(fronts, len(accessFrontsTriedTokens)))
}

// accessFailureStage reads the step an access exchange error came from.
func accessFailureStage(err error) string {
	var step *accessStepError
	if errors.As(err, &step) {
		return step.stage
	}
	return accessStageAccess
}

// accessAnswerStage places a failed access request: before or at its status
// (access), or after a success status, when the answer itself was rejected
// (verify).
func accessAnswerStage(err error) string {
	var verification *brokerapi.RelayListVerificationError
	if errors.As(err, &verification) || accessFailureKind(err) == accessKindInvalid {
		return accessStageVerify
	}
	return accessStageAccess
}

// accessFailureKind classifies an access exchange error into its kind token.
func accessFailureKind(err error) string {
	if accessFailureStage(err) == accessStageKey {
		return accessKindLocal
	}
	if errors.Is(err, ErrAccessDisabled) || errors.Is(err, ErrEnrollmentRefused) || errors.Is(err, errAccessUnsupported) {
		return accessKindStatus4xx // the 403 and 404 answers these stand for
	}
	if status, _, ok := accessHTTPStatus(err); ok {
		switch {
		case status == http.StatusTooManyRequests:
			return accessKindRateLimited
		case status >= 400 && status < 500:
			return accessKindStatus4xx
		case status >= 500 && status < 600:
			return accessKindStatus5xx
		}
		return accessKindStatusOther
	}
	if brokerapi.ClockSkewSuspected(err) {
		return accessKindClock
	}
	var verification *brokerapi.RelayListVerificationError
	if errors.As(err, &verification) {
		return accessKindSignature
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return accessKindTimeout
	}
	var urlErr *url.Error
	var opErr *net.OpError
	if errors.As(err, &urlErr) || errors.As(err, &opErr) || errors.As(err, &netErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return accessKindTransport
	}
	return accessKindInvalid
}

// accessAttributes stamps the access-path attributes on a connect event's
// attribute map. relaySource is added only for a success (connected is
// true); a failed connect never reached a relay.
func (c *connection) accessAttributes(attrs map[string]string, connected bool) {
	if c.accessOutcome != "" {
		attrs["access_outcome"] = c.accessOutcome
	}
	if fronts := len(c.exchange.fronts); fronts > 0 {
		attrs["access_fronts_tried"] = accessFrontsTriedToken(fronts)
	}
	if c.exchange.stage != "" {
		attrs["access_failure_stage"] = c.exchange.stage
		attrs["access_failure_kind"] = c.exchange.kind
	}
	if connected {
		if c.lease.valid() {
			attrs["relay_source"] = relaySourceAccess
		} else {
			attrs["relay_source"] = relaySourcePublic
		}
	}
}
