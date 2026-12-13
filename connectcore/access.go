// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openrung/openrung/brokerapi"

	"github.com/openrung/openrung/connectcore/discovery"
)

// Per-user relay access (ADR-006 "Client enrollment and relay authorization").
//
// With an installation key the engine authenticates to the broker (challenge
// → signed auth → access token, cached in memory) and asks the access
// endpoint for relays before connecting. The answer is a signed relay list
// whose client_id values are this installation's short-lived credentials
// (leases), so it flows through the unchanged candidate pipeline: usability,
// targeting, ranking, the ladder and the WSS fallback. While connected the
// supervisor renews the connected relay's lease at about half its lifetime;
// the broker keeps the credential and moves the expiry, so the running tunnel
// never changes. A lease that expires anyway feeds the recovery ladder.
//
// Until relays enforce leases the public list still works, so every failure
// short of an operator disable falls back to it: no key, a broker without the
// access endpoints, an endpoint-unbound front, an error, no relay with
// per-user access for the target, or a broker that will not enroll a new key
// from the current network (which is also surfaced as a notice, since only
// the user can change networks). An empty answer therefore means "no leased
// relay for this target" at connect time (fall back) and "the connected relay
// is gone" at renewal time (reconnect through the ladder); the broker's
// contract for the empty answer is in docs/api.md. How each connect's access
// path went is reported through telemetry (access_outcome.go).
//
// One failed request does not end the access path. The exchange is three
// requests (challenge, auth, access); when a try fails in a way another
// front could answer differently, the next front of the same broker is asked
// (accessFailoverFronts), one at a time. A custom broker has one front, so it
// is asked a second time instead. An answer that would be the same on every
// front ends the exchange: a disabled installation, a refused enrollment, a
// broker without the endpoints, a rate limit, and a 503 (which the broker,
// not the front, produced; it is retried on the same front after a wait).
// The requests and waits of the access path in one relay fetch fit in
// accessBudget.
//
// The exchange belongs to the broker discovery chose. A custom broker whose
// exchange failed is not left for a built-in front; but when a recovery's
// rediscovery itself falls back from the custom broker to a built-in front
// (the custom broker did not serve the relay list either), the relays come
// from that broker and a new exchange starts there, as on a first connect.

var (
	// ErrAccessDisabled reports that the broker refused this installation
	// because an operator disabled it. It is terminal for the connect.
	ErrAccessDisabled = errors.New("this installation has been disabled and cannot connect; contact OpenRung support")

	// ErrEnrollmentRefused reports that the broker will not enroll this
	// (not yet enrolled) installation from the current network, because it
	// belongs to a datacenter or hosting provider. Retrying from the same
	// network cannot help, so the access path is not retried; an installation
	// enrolled once from another network is never refused this way.
	ErrEnrollmentRefused = errors.New("OpenRung cannot register this device from the current network, which belongs to a hosting or datacenter provider (often another VPN or a cloud server); connect once from your regular internet connection")

	// errAccessUnsupported marks a broker without the user/access endpoints.
	errAccessUnsupported = errors.New("broker does not issue per-user relay access")
	// errLeaseExpired and errLeaseReplaced end a session whose credential the
	// relay no longer accepts (or soon will not); recovery fetches a new one.
	errLeaseExpired  = errors.New("relay access expired")
	errLeaseReplaced = errors.New("relay access was replaced by the broker")
	// errLeaseRelayGone ends a session whose relay the broker no longer
	// lists: a renewal answered with no relays. The relay is most likely
	// gone, so recovery re-ladders at once instead of retrying it.
	errLeaseRelayGone = errors.New("the connected relay is no longer listed by the broker")
)

const (
	// accessTokenRefreshMargin re-authenticates before the token expires, so
	// a renewal never presents a token the broker is about to refuse.
	accessTokenRefreshMargin = 5 * time.Minute
	// accessUnappliedRetries bounds the 503 "issued but not installed yet"
	// retries of one access request (the broker marks that answer with
	// Retry-After); accessUnappliedMaxWait caps each wait.
	accessUnappliedRetries = 2
	accessUnappliedMaxWait = 5 * time.Second
	// accessBrokerRetryWait is the wait before the one retry of any other
	// 503: the broker could not serve the request, which another front
	// cannot change. A Retry-After up to accessUnappliedMaxWait is honoured
	// instead; a longer one ends the exchange.
	accessBrokerRetryWait = time.Second
	// accessBudget bounds the requests and waits of the access path in one
	// relay fetch: every front, every retry and every wait. When it runs out
	// the connect goes on without per-user access. The host's key and
	// persistence hooks are local calls that take no context: they are not
	// interrupted, and the time they take is counted against the budget.
	accessBudget = 30 * time.Second
	// accessTryTimeout bounds one try on one front: authentication when no
	// token is cached, then one access request. It is shorter than the sum
	// of brokerapi's own request timeouts so that a front that stops
	// answering leaves time for the next one; a try cut off during the
	// access request loses nothing, because the token is cached and the
	// leases persist at the broker.
	accessTryTimeout = 12 * time.Second
	// leaseRenewalPoll caps how long the renewer sleeps between wall-clock
	// checks, so a host that slept past the renewal time (timers do not run
	// during system sleep) renews or recovers soon after waking.
	leaseRenewalPoll = 30 * time.Second
	// leaseRenewalMaxBackoff caps the wait between failed renewals.
	leaseRenewalMaxBackoff = time.Minute
)

// accessLease describes the credentials of one access fetch: when they stop
// working (on the local clock, derived from the broker's server_time so
// clock skew cannot shorten or stretch it), how long they were issued for,
// and the front that issued them (where renewals go).
type accessLease struct {
	expiresAt time.Time
	lifetime  time.Duration
	front     string
	azureSNI  bool
}

func (l accessLease) valid() bool { return !l.expiresAt.IsZero() && l.lifetime > 0 }

// accessFront is one broker front in the TLS mode it is asked in.
type accessFront struct {
	url      string
	azureSNI bool
}

// unbound reports a front that authenticates a shared edge instead of the
// exact endpoint. It never carries the access exchange.
func (f accessFront) unbound() bool {
	return brokerapi.EndpointUnboundBrokerFront(f.url) && !f.azureSNI
}

// accessFailoverFronts lists the fronts one access exchange may ask, in
// order, starting with first (the front discovery just verified, or the
// pinned one). It follows discovery's own candidate policy
// (brokerapi.BrokerCandidates and the first phase of the race):
//
//   - A custom broker is the user's choice and its own broker: the exchange
//     stays on it and gets one more try there. This list never adds a
//     built-in front, which would be a different broker with a different
//     token; only discovery choosing another broker starts an exchange there.
//   - The built-in fronts are aliases of one broker and share the token
//     scope. The others follow first in discovery order, each in the mode
//     that authenticates the exact endpoint. The mode that does not is left
//     out: discovery tries it last for the public list only.
func accessFailoverFronts(first accessFront) []accessFront {
	candidates := brokerapi.BrokerCandidates(first.url)
	if candidates.OverrideFirst {
		return []accessFront{first, first}
	}
	fronts := []accessFront{first}
	for _, candidate := range candidates.URLs {
		if candidate == strings.TrimSpace(first.url) {
			continue
		}
		front := accessFront{url: candidate, azureSNI: candidates.AzureSNIFirst && brokerapi.EndpointUnboundBrokerFront(candidate)}
		if !front.unbound() {
			fronts = append(fronts, front)
		}
	}
	return fronts
}

// accessExchange is the access path of one relay fetch: what is left of its
// time budget, the fronts it asked and its first failure (for telemetry).
// Two facts belong to the broker being asked (scope, an accessTokenScopeFor
// value) and start afresh when discovery moves the fetch to another broker:
// whether a front gave an answer no other front of that broker would change,
// and whether the one re-authentication after a refused token was used.
type accessExchange struct {
	remaining       time.Duration
	fronts          []accessFront
	stage           string
	kind            string
	scope           string
	settled         bool
	reauthenticated bool
}

// enter starts (or continues) the exchange with the broker behind front.
func (x *accessExchange) enter(front accessFront) {
	if scope := accessTokenScopeFor(front.url); x.scope != scope {
		x.scope, x.settled, x.reauthenticated = scope, false, false
	}
}

// settledFor reports whether the broker behind front has already given this
// fetch an answer that asking it again would not change.
func (x *accessExchange) settledFor(front accessFront) bool {
	return x.settled && x.scope == accessTokenScopeFor(front.url)
}

func (x *accessExchange) asked(front accessFront) bool {
	return slices.Contains(x.fronts, front)
}

func (x *accessExchange) ask(front accessFront) {
	if !x.asked(front) {
		x.fronts = append(x.fronts, front)
	}
}

// noteFailure keeps the first failure only: it is the step that took the
// exchange off its normal path, and later ones often follow from it.
func (x *accessExchange) noteFailure(err error) {
	if x.stage == "" {
		x.stage, x.kind = accessFailureStage(err), accessFailureKind(err)
	}
}

// installationKey resolves the key hook: the desktop/CLI field, else the
// mobile host's.
func (s *Engine) installationKey() InstallationKey {
	if s.Key != nil {
		return s.Key
	}
	if s.Mobile != nil {
		return s.Mobile.Key
	}
	return nil
}

func (s *Engine) leaseNow() time.Time {
	if s.leaseClock != nil {
		return s.leaseClock()
	}
	// Strip the monotonic reading: lease expiry is a wall-clock fact, and a
	// host that slept must compare against the time that actually passed.
	return time.Now().Round(0)
}

func (s *Engine) leaseAfter(d time.Duration) <-chan time.Time {
	if s.leaseTimer != nil {
		return s.leaseTimer(d)
	}
	return time.After(d)
}

func (s *Engine) accessClient() *brokerapi.Client {
	return brokerapi.NewClient(s.tracedBrokerClient(), brokerapi.Options{
		AppVersion:      s.appVersion(),
		PlatformVersion: s.platformVersion(),
		Platform:        s.telemetryPlatform(),
	})
}

func (s *Engine) accessBudgetLimit() time.Duration {
	if s.accessBudget > 0 {
		return s.accessBudget
	}
	return accessBudget
}

func (s *Engine) accessTryLimit() time.Duration {
	if s.accessTryTimeout > 0 {
		return s.accessTryTimeout
	}
	return accessTryTimeout
}

func (s *Engine) accessFronts(first accessFront) []accessFront {
	if s.accessFrontsFor != nil {
		return s.accessFrontsFor(first)
	}
	return accessFailoverFronts(first)
}

// accessWanted reports whether this connect should try per-user access. A
// label target cannot be expressed to the broker (labels are not unique), so
// it keeps the public list until enforcement.
func (s *Engine) accessWanted(target RelayTarget) bool {
	if s.installationKey() == nil {
		return false
	}
	return strings.TrimSpace(target.RelayID) != "" || strings.TrimSpace(target.Label) == ""
}

// fetchAccess asks for per-user access to the target, starting with first
// and failing over to the other fronts of its broker (accessFailoverFronts)
// inside the fetch's time budget. ok=false (with a nil error) means "use the
// public list"; a non-nil error is terminal for the fetch (an operator
// disable, or cancellation). The front that answered is pinned for recovery
// and renewal; after a failure no front is, so the next fetch races again.
func (s *Engine) fetchAccess(ctx context.Context, conn *connection, first accessFront, target RelayTarget) (discovery.Fetch, bool, error) {
	if first.unbound() {
		// After an exchange that already ran in this fetch (a recovery's
		// pinned one), its outcome stands: front_unbound means no front was
		// asked at all.
		if len(conn.exchange.fronts) == 0 {
			conn.accessOutcome = accessOutcomeFrontUnbound
			s.appendLog("this broker front cannot carry per-user relay access; using the public relay list")
		}
		return discovery.Fetch{}, false, nil
	}
	request := brokerapi.AccessRequest{Limit: RelayLimit}
	if id := strings.TrimSpace(target.RelayID); id != "" {
		request.RelayID, request.Limit = id, 1
	} else if cc := strings.TrimSpace(target.Country); cc != "" {
		request.Country = strings.ToUpper(cc)
	}

	exchange := &conn.exchange
	exchange.enter(first)
	askedBefore := slices.Clone(exchange.fronts)
	var (
		resp     brokerapi.AccessResponse
		received time.Time
		err      error
		front    accessFront
		tried    bool
	)
	for _, candidate := range s.accessFronts(first) {
		// A front never carries the exchange in the unbound mode, wherever
		// the list came from, and a front an earlier pass of this fetch
		// asked is not asked again.
		if candidate.unbound() || slices.Contains(askedBefore, candidate) {
			continue
		}
		if exchange.remaining <= 0 {
			break
		}
		if tried {
			s.appendLog(fmt.Sprintf("per-user relay access failed (%v); asking another broker front", err))
		}
		tryCtx, cancel := context.WithTimeout(ctx, exchange.remaining)
		started := time.Now()
		exchange.ask(candidate)
		resp, received, err = s.requestAccess(tryCtx, candidate.url, candidate.azureSNI, request, s.accessTryLimit(), exchange)
		cancel()
		exchange.remaining -= time.Since(started)
		front, tried = candidate, true
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return discovery.Fetch{}, false, ctx.Err()
		}
		exchange.noteFailure(err)
		if !accessFailsOver(err) {
			exchange.settled = true
			break
		}
	}
	if !tried {
		// Nothing was left to ask (the budget is spent, or an earlier pass
		// asked every front): the earlier pass's outcome stands.
		if conn.accessOutcome == "" {
			conn.accessOutcome = accessOutcomeError
		}
		return discovery.Fetch{}, false, nil
	}
	if err == nil || (!accessFailsOver(err) && accessFailureStage(err) != accessStageKey) {
		// The front answered properly, whatever it said.
		conn.accessFront, conn.accessAzureSNI = front.url, front.azureSNI
	}
	switch {
	case err == nil:
	case errors.Is(err, ErrAccessDisabled):
		conn.accessOutcome = accessOutcomeDenied
		s.reportAccessDisabled()
		return discovery.Fetch{}, false, err
	case errors.Is(err, ErrEnrollmentRefused):
		// Pre-enforcement the public list still carries the connect, like
		// every other non-terminal access failure; the notice tells the
		// user why per-user access is missing.
		conn.accessOutcome = accessOutcomeEnrollmentRefused
		s.reportEnrollmentRefused()
		return discovery.Fetch{}, false, nil
	case errors.Is(err, errAccessUnsupported):
		conn.accessUnsupported = append(conn.accessUnsupported, accessTokenScopeFor(front.url))
		conn.accessOutcome = accessOutcomeUnsupported
		s.appendLog("broker does not issue per-user relay access; using the public relay list")
		return discovery.Fetch{}, false, nil
	default:
		if accessFailsOver(err) {
			// The next fetch races the fronts again instead of trusting one.
			conn.accessFront = ""
		}
		conn.accessOutcome = accessFailureOutcome(err)
		s.appendLog(fmt.Sprintf("per-user relay access failed (%v); using the public relay list", err))
		return discovery.Fetch{}, false, nil
	}
	exchange.settled = true
	// The answer must survive the same selection the ladder applies —
	// usability (e.g. direct exit) and the target filter — or the connect
	// would fail on it before any fallback could run. An answer with nothing
	// usable is treated like an empty one.
	usable := usableRelays(resp.RelayListResponse)
	if cands, _, err := FilterCandidates(usable, target); err != nil || len(cands) == 0 {
		conn.accessOutcome = accessOutcomeEmpty
		s.appendLog("no usable relay with per-user access matches; using the public relay list")
		return discovery.Fetch{}, false, nil
	}
	lifetime := resp.LeaseExpiresAt.Sub(resp.ServerTime)
	conn.lease = accessLease{expiresAt: received.Add(lifetime), lifetime: lifetime, front: front.url, azureSNI: front.azureSNI}
	conn.accessOutcome = accessOutcomeGranted
	s.appendLog(fmt.Sprintf("received per-user access to %d relay(s) for %s", len(resp.Relays), lifetime.Round(time.Second)))
	return discovery.Fetch{BrokerURL: front.url, AzureSNI: front.azureSNI, Response: resp.RelayListResponse}, true, nil
}

// accessStepError names the step of the access exchange an error came from.
// It reads and unwraps as the error it carries.
type accessStepError struct {
	stage string
	err   error
}

func (e *accessStepError) Error() string { return e.err.Error() }
func (e *accessStepError) Unwrap() error { return e.err }

func accessStep(stage string, err error) error {
	return &accessStepError{stage: stage, err: err}
}

// accessHTTPStatus reads the status and Retry-After of a non-2xx answer from
// any of the three requests.
func accessHTTPStatus(err error) (status int, retryAfter time.Duration, ok bool) {
	var access *brokerapi.AccessStatusError
	if errors.As(err, &access) {
		return access.StatusCode, access.RetryAfter, true
	}
	var auth *brokerapi.UserAuthStatusError
	if errors.As(err, &auth) {
		return auth.StatusCode, auth.RetryAfter, true
	}
	return 0, 0, false
}

// accessFailsOver reports whether another front could answer differently.
// It could not after an answer the broker itself gave about this
// installation or its own state (disabled, enrollment refused, no such
// endpoint, rate limited, 503, or a 401 on the access request, which
// requestAccess only returns after the broker refused a token issued during
// this exchange), nor after a failure on this device (the installation key).
func accessFailsOver(err error) bool {
	stage := accessFailureStage(err)
	switch {
	case errors.Is(err, ErrAccessDisabled), errors.Is(err, ErrEnrollmentRefused), errors.Is(err, errAccessUnsupported):
		return false
	case stage == accessStageKey:
		return false
	}
	if status, _, ok := accessHTTPStatus(err); ok {
		switch status {
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			return false
		case http.StatusUnauthorized:
			return stage != accessStageAccess
		}
	}
	return true
}

// accessFailureOutcome maps a failed access exchange onto its outcome token.
// Two answers of the access request have their own: 503 with Retry-After,
// which is how the broker says leases were issued but not installed yet, and
// 429. Every other failure is an error, including a 503 without Retry-After
// (the broker could not serve the request) and any failed authentication.
func accessFailureOutcome(err error) string {
	var status *brokerapi.AccessStatusError
	if errors.As(err, &status) {
		switch {
		case status.StatusCode == http.StatusServiceUnavailable && status.RetryAfter > 0:
			return accessOutcomeUnapplied
		case status.StatusCode == http.StatusTooManyRequests:
			return accessOutcomeRateLimited
		}
	}
	return accessOutcomeError
}

// accessUnsupportedAt reports whether the broker behind front has already
// answered this connection that it has no access endpoints. That is a fact
// about that broker alone: another broker discovery moves to is still asked.
func (c *connection) accessUnsupportedAt(front accessFront) bool {
	return slices.Contains(c.accessUnsupported, accessTokenScopeFor(front.url))
}

// runPublicFallback walks the public list after every leased candidate
// failed. During the compatibility phase relays without per-user access
// (tunnel-transport, not yet updated) still accept the shared credential, so
// a fleet that mixes both must not fail a connect a public-only relay could
// carry. It applies only when the failed ladder came from per-user access
// and failed remotely; ok=false leaves the caller's error as it was. The
// public list is the one the discovery race already returned, or a fresh
// race when the access request went straight to the pinned front. Relays
// already tried are skipped, failedRelayID (a recovery's dead relay) is
// demoted, and the lease is cleared so no renewal runs for a shared
// credential.
func (s *Engine) runPublicFallback(ctx context.Context, conn *connection, brokerURL string, target RelayTarget, tried []brokerapi.RelayDescriptor, port int, failedRelayID string, ladderErr error) (*candidateResult, ladderOrder, bool, error) {
	if !conn.lease.valid() || ctx.Err() != nil {
		return nil, ladderOrder{}, false, nil
	}
	if _, local := localCandidateErrorStage(ladderErr); local {
		return nil, ladderOrder{}, false, nil
	}
	lease := conn.lease
	conn.lease = accessLease{}
	knownEndpoints := conn.snapshotEndpoints()
	public := conn.publicFallback
	conn.publicFallback = nil
	if public == nil {
		limit := RelayLimit
		if target.Targeted() {
			limit = DirectoryRelayLimit
		}
		fetch, err := s.relayFetcher()(ctx, brokerURL, limit, managerClientID(conn.mgr), s.SessionID())
		if err != nil {
			return nil, ladderOrder{}, false, nil
		}
		_ = conn.mgr.SetBrokerFront(fetch.BrokerURL, fetch.AzureSNI)
		conn.rememberPublicEndpoints(fetch.Response)
		public = &fetch
	}
	// A leased relay this list gave an endpoint the ladder could not try —
	// unknown before, or changed since the cached one it fell back to — gets
	// one attempt there, still on its per-user credential, before the shared
	// credentials take over. Its WSS fronts were already tried.
	if retry := conn.leasedEndpointRetries(tried, knownEndpoints); len(retry) > 0 {
		conn.lease = lease
		retry = demoteRelay(retry, failedRelayID)
		s.appendLog(fmt.Sprintf("retrying %d relay(s) with per-user access at their public endpoint", len(retry)))
		res, err := s.runLadder(ctx, conn, retry, port)
		if err == nil {
			return res, ladderOrder{brokerOrder: retry, ranked: unranked(retry)}, true, nil
		}
		if _, local := localCandidateErrorStage(err); local || ctx.Err() != nil {
			return nil, ladderOrder{}, true, err
		}
		conn.lease = accessLease{}
	}
	cands, _, err := s.candidatesFor(public.Response, target)
	if err != nil {
		return nil, ladderOrder{}, false, nil
	}
	cands = s.adaptToAddressFamily(conn, cands)
	skip := make(map[string]bool, len(tried))
	for _, relay := range tried {
		skip[relay.ID] = true
	}
	remaining := make([]brokerapi.RelayDescriptor, 0, len(cands))
	for _, cand := range cands {
		if !skip[cand.ID] {
			remaining = append(remaining, cand)
		}
	}
	if len(remaining) == 0 {
		return nil, ladderOrder{}, false, nil
	}
	conn.accessOutcome = accessOutcomeFallbackPublic
	s.appendLog(fmt.Sprintf("relays with per-user access failed; trying %d relay(s) from the public list", len(remaining)))
	order := s.rankLadder(ctx, remaining, target)
	ladder := demoteRelay(order.candidates(), failedRelayID)
	s.mu.Lock()
	conn.candidates = ladder
	conn.brokerURL = public.BrokerURL
	s.mu.Unlock()
	res, err := s.runLadder(ctx, conn, ladder, port)
	return res, order, true, err
}

func (s *Engine) reportAccessDisabled() {
	s.appendLog("the broker refused access: this installation has been disabled")
	s.notify(Notice{Kind: NoticeAccessDenied, Reason: ErrAccessDisabled.Error()})
}

func (s *Engine) reportEnrollmentRefused() {
	s.appendLog("the broker does not register new devices from this network (a hosting or datacenter network); using the public relay list")
	s.notify(Notice{Kind: NoticeEnrollmentRefused, Reason: ErrEnrollmentRefused.Error()})
}

func (s *Engine) reportClockSkew() {
	s.appendLog(clockSkewReason)
	s.notify(Notice{Kind: NoticeClockSkew, Reason: clockSkewReason})
}

// clockSkewReason is the user-presentable text of NoticeClockSkew.
const clockSkewReason = "this device's date or time looks wrong; check that the date, time and time zone are set correctly, then try again"

// requestAccess runs the access exchange on one front: it authenticates
// when no valid token is cached, waits out a bounded number of 503 "issued
// but not installed yet" answers (the leases persist, so the retry returns
// the same credentials), and retries any other 503 once after a short wait.
// A token the broker refuses (401 on the access request) is forgotten at
// once, so it is never presented again, and answered by authenticating
// again, once; a second refusal is returned. tryTimeout bounds each try (0
// leaves brokerapi's request timeouts alone). exchange is the fetch this
// call is part of, or nil for a call on its own (a renewal): it is told
// every failed try, including those a retry here then recovers from, and it
// carries the one re-authentication across the fronts of the fetch.
// received is the local time the answer arrived, the anchor for its lease
// expiry. When ctx ends during a wait the 503 that caused the wait is
// returned; callers that can be cancelled check their own context first.
func (s *Engine) requestAccess(ctx context.Context, front string, azureSNI bool, request brokerapi.AccessRequest, tryTimeout time.Duration, exchange *accessExchange) (brokerapi.AccessResponse, time.Time, error) {
	ctx = brokerapi.WithAzureSNI(ctx, azureSNI)
	client := s.accessClient()
	if exchange == nil {
		exchange = &accessExchange{}
	}
	unapplied := 0
	brokerRetried := false
	for {
		resp, token, err := s.tryAccess(ctx, client, front, request, tryTimeout)
		if err == nil {
			s.diagnostics.learnRelays(resp.Relays)
			return resp, s.leaseNow(), nil
		}
		if ctx.Err() == nil {
			exchange.noteFailure(err)
		}
		status, retryAfter, ok := accessHTTPStatus(err)
		if !ok {
			return brokerapi.AccessResponse{}, time.Time{}, err
		}
		onAccess := accessFailureStage(err) == accessStageAccess
		var wait time.Duration
		switch {
		case status == http.StatusUnauthorized && onAccess:
			s.forgetAccessToken(token)
			if exchange.reauthenticated {
				// The broker refused a token issued during this exchange:
				// no other front is asked (accessFailsOver).
				return brokerapi.AccessResponse{}, time.Time{}, err
			}
			exchange.reauthenticated = true
			continue
		case status == http.StatusForbidden && onAccess:
			return brokerapi.AccessResponse{}, time.Time{}, accessStep(accessStageAccess, ErrAccessDisabled)
		case status == http.StatusNotFound && onAccess:
			return brokerapi.AccessResponse{}, time.Time{}, accessStep(accessStageAccess, errAccessUnsupported)
		case status == http.StatusServiceUnavailable && onAccess && retryAfter > 0:
			if unapplied >= accessUnappliedRetries {
				return brokerapi.AccessResponse{}, time.Time{}, err
			}
			unapplied++
			wait = min(retryAfter, accessUnappliedMaxWait)
			s.appendLog(fmt.Sprintf("relays are still installing access; retrying in %s", wait))
		case status == http.StatusServiceUnavailable:
			if brokerRetried || retryAfter > accessUnappliedMaxWait {
				return brokerapi.AccessResponse{}, time.Time{}, err
			}
			brokerRetried = true
			wait = max(retryAfter, accessBrokerRetryWait)
			s.appendLog(fmt.Sprintf("the broker could not answer the access request; retrying in %s", wait))
		default:
			return brokerapi.AccessResponse{}, time.Time{}, err
		}
		select {
		case <-ctx.Done():
			return brokerapi.AccessResponse{}, time.Time{}, err
		case <-s.leaseAfter(wait):
		}
	}
}

// tryAccess is one try on one front: a token (cached, or a new
// authentication) and one access request, inside tryTimeout. It returns the
// token it presented so a refused one can be forgotten. Its errors carry the
// step they came from.
func (s *Engine) tryAccess(ctx context.Context, client *brokerapi.Client, front string, request brokerapi.AccessRequest, tryTimeout time.Duration) (brokerapi.AccessResponse, string, error) {
	if tryTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, tryTimeout)
		defer cancel()
	}
	token, err := s.userAccessToken(ctx, client, front)
	if err != nil {
		return brokerapi.AccessResponse{}, "", err
	}
	request.AccessToken = token
	resp, err := client.RequestAccess(ctx, front, request)
	if err != nil {
		return brokerapi.AccessResponse{}, token, accessStep(accessAnswerStage(err), err)
	}
	return resp, token, nil
}

// forgetAccessToken drops the cached token when it is the one given, so a
// token the broker refused is not presented again: not after a failed
// re-authentication, not on another front and not by the next fetch.
func (s *Engine) forgetAccessToken(token string) {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	if s.accessToken == token {
		s.accessToken, s.accessTokenExpiry, s.accessTokenScope = "", time.Time{}, ""
	}
}

// accessTokenScopeFor names the broker a front belongs to, for scoping the
// cached bearer token. The compiled-in default fronts are explicitly trusted
// aliases of one broker and share a scope; any other URL (a custom broker, a
// development broker) is its own scope, so a token is never presented to a
// broker other than the one that issued it.
func accessTokenScopeFor(front string) string {
	front = strings.TrimSpace(front)
	for _, alias := range brokerapi.DefaultBrokerURLs() {
		if front == strings.TrimSpace(alias) {
			return "default"
		}
	}
	return "url:" + front
}

// userAccessToken returns the cached access token when it was issued by the
// broker behind front, or authenticates the installation key for a new one
// when none is cached for that broker or it is about to expire (a token the
// broker refused is no longer cached, see forgetAccessToken). Its errors
// carry the step they came from.
func (s *Engine) userAccessToken(ctx context.Context, client *brokerapi.Client, front string) (string, error) {
	scope := accessTokenScopeFor(front)
	s.accessMu.Lock()
	token, expiry, tokenScope := s.accessToken, s.accessTokenExpiry, s.accessTokenScope
	s.accessMu.Unlock()
	if token != "" && tokenScope == scope && s.leaseNow().Add(accessTokenRefreshMargin).Before(expiry) {
		return token, nil
	}

	key := s.installationKey()
	if key == nil {
		return "", accessStep(accessStageKey, errors.New("no installation key"))
	}
	spki, err := key.PublicKey()
	if err != nil {
		return "", accessStep(accessStageKey, fmt.Errorf("installation key: %w", err))
	}
	challenge, err := client.RequestUserChallenge(ctx, front)
	if err != nil {
		return "", accessStep(accessStageChallenge, userAuthError(err))
	}
	request, err := brokerapi.SignUserAuthWith(spki, challenge.Challenge, key.Sign)
	if err != nil {
		return "", accessStep(accessStageKey, fmt.Errorf("installation key: %w", err))
	}
	resp, err := client.AuthenticateUser(ctx, front, request)
	if err != nil {
		return "", accessStep(accessStageAuth, userAuthError(err))
	}
	s.diagnostics.learnSecret(resp.AccessToken, resp.UserID)
	s.accessMu.Lock()
	s.accessToken, s.accessTokenExpiry, s.accessTokenScope = resp.AccessToken, resp.TokenExpiresAt, scope
	s.accessMu.Unlock()
	if store, ok := s.Persistence.(UserIDPersistence); ok {
		_ = store.SaveUserID(resp.UserID)
	}
	return resp.AccessToken, nil
}

// userAuthError maps the user endpoints' refusals onto the access path's
// outcomes: a disabled user is terminal, a refused enrollment from a
// datacenter network is reported, a missing endpoint is "old broker".
func userAuthError(err error) error {
	var status *brokerapi.UserAuthStatusError
	if errors.As(err, &status) {
		switch status.StatusCode {
		case 403:
			if status.Code == brokerapi.UserAuthCodeDatacenterSource {
				return ErrEnrollmentRefused
			}
			return ErrAccessDisabled
		case 404:
			return errAccessUnsupported
		}
	}
	return err
}

// renewLease keeps the connected relay's credential alive: at about half the
// lease lifetime (jittered) it repeats the access request for exactly that
// relay, which extends the lease and returns the same credential. Failures
// retry with backoff until the lease expires. It reports on out — and exits —
// when the lease expired, the broker replaced the credential, or the user
// was disabled; it exits silently when ctx (the candidate's) ends. While the
// engine is paused it holds, and on resume renews at once or reports expiry.
func (s *Engine) renewLease(ctx context.Context, relay brokerapi.RelayDescriptor, lease accessLease, out chan<- error) {
	renewAt := lease.expiresAt.Add(-lease.lifetime).Add(jitter(lease.lifetime / 2))
	failures := 0
	for {
		now := s.leaseNow()
		if !now.Before(lease.expiresAt) {
			s.appendLog(fmt.Sprintf("access to relay %s expired before it could be renewed", relay.ID))
			out <- errLeaseExpired
			return
		}
		if now.Before(renewAt) {
			wait := min(renewAt.Sub(now), leaseRenewalPoll)
			select {
			case <-ctx.Done():
				return
			case <-s.leaseAfter(wait):
			}
			continue
		}
		if !s.awaitResumed(ctx) {
			return
		}
		if !s.leaseNow().Before(lease.expiresAt) {
			continue // slept past expiry while paused: report it above
		}
		resp, received, err := s.requestAccess(ctx, lease.front, lease.azureSNI, brokerapi.AccessRequest{Limit: 1, RelayID: relay.ID}, 0, nil)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrAccessDisabled) {
			s.reportAccessDisabled()
			out <- err
			return
		}
		if err == nil && len(resp.Relays) == 1 && resp.Relays[0].ID == relay.ID {
			if resp.Relays[0].ClientID != relay.ClientID {
				// The broker no longer holds this credential (it expired or was
				// revoked there); the running tunnel cannot use a new one.
				s.appendLog(fmt.Sprintf("access to relay %s was replaced; reconnecting", relay.ID))
				out <- errLeaseReplaced
				return
			}
			lifetime := resp.LeaseExpiresAt.Sub(resp.ServerTime)
			lease.expiresAt, lease.lifetime = received.Add(lifetime), lifetime
			renewAt = received.Add(jitter(lifetime / 2))
			failures = 0
			s.appendLog(fmt.Sprintf("renewed access to relay %s for %s", relay.ID, lifetime.Round(time.Second)))
			continue
		}
		if err == nil && len(resp.Relays) == 0 {
			// The broker answered and lists no relay for this ID: the relay
			// left the directory (it stopped heartbeating or was replaced).
			// Its lease cannot be renewed and the relay is probably dead, so
			// recover now rather than retrying it until the lease expires.
			s.appendLog(fmt.Sprintf("relay %s is no longer listed by the broker; reconnecting", relay.ID))
			out <- errLeaseRelayGone
			return
		}
		if err == nil {
			err = errors.New("the broker did not return the connected relay")
		}
		failures++
		delay := min(time.Duration(1<<min(failures, 6))*time.Second, leaseRenewalMaxBackoff)
		renewAt = s.leaseNow().Add(delay)
		s.appendLog(fmt.Sprintf("could not renew access to relay %s (%v); retrying in %s", relay.ID, err, delay))
	}
}
