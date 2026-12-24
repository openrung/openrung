package clienttelemetry

import (
	"context"
	"errors"
	"math/rand"
	"net/http"
	"sync"
	"time"

	"github.com/openrung/openrung/brokerapi"
)

const (
	maxQueuedEvents = 500
	uploadBatchSize = 200
	// A heartbeat is due every heartbeatMin to heartbeatMax, but the first one
	// on a relay already after firstHeartbeatMin to firstHeartbeatMax.
	heartbeatMin      = 150 * time.Second
	heartbeatMax      = 210 * time.Second
	firstHeartbeatMin = 50 * time.Second
	firstHeartbeatMax = 70 * time.Second
)

// Session holds the identity and timing for one connect run, mirroring the
// Android TelemetryManager.Session.
type Session struct {
	ID          string
	ClientID    string
	BrokerURL   string
	RelayID     string
	StartedAt   time.Time
	ConnectedAt time.Time
}

// Manager owns the session lifecycle and the in-memory outbox. It is the CLI
// analog of the Android TelemetryManager. All methods are safe for concurrent
// use. The outbox lives only for the process; the CLI connect command is a
// single foreground session, so events are flushed on success, on each
// heartbeat, and on shutdown rather than persisted to disk.
type Manager struct {
	hostIdentity   bool
	hostAttributes func() map[string]string
	statsMu        sync.Mutex
	sent, received int64
	mu             sync.Mutex
	session        *Session
	outbox         []Event
	store          *Outbox
	poster         HTTPClient
	appVersion     string
	clientID       string
	platformLabel  string
	geo            map[string]string
	traffic        TrafficCounters
	now            func() time.Time
	// dedicated is tried before poster's front for every upload; nil means
	// there is none. dedicatedWorked records that it delivered a batch in this
	// session, which the session's last upload requires (see FlushFinal).
	dedicated       *DedicatedFront
	dedicatedWorked bool
	// relayChanged tells the heartbeat loop when the session moved to another
	// relay; capacity one, the earliest move not yet taken is kept.
	relayChanged chan time.Time
}

// TrafficCounters reports the session's cumulative tunneled traffic in bytes:
// sent is client-to-relay upload, received is download. Implementations must be
// safe for concurrent use and must not call back into the Manager.
type TrafficCounters func() (sent, received int64)

// New builds a Manager for the given broker. It resolves the persistent client
// id up front so every event in the session shares it.
func New(brokerURL, appVersion string, httpClient *http.Client) (*Manager, error) {
	return NewWithPlatform(brokerURL, appVersion, brokerapi.PlatformNone, httpClient)
}

// NewWithPlatform builds a Manager whose broker requests carry the shared,
// fixed platform marker selected by brokerapi.
func NewWithPlatform(
	brokerURL string,
	appVersion string,
	platform brokerapi.Platform,
	httpClient *http.Client,
) (*Manager, error) {
	clientID, err := ClientID()
	if err != nil {
		return nil, err
	}
	return NewWithClientID(brokerURL, appVersion, platform, clientID, httpClient)
}

// NewWithClientID is NewWithPlatform with a client identifier the caller has
// already resolved (see ClientIDIn), instead of the one under the user
// configuration directory. Everything else about the Manager is the same.
func NewWithClientID(
	brokerURL string,
	appVersion string,
	platform brokerapi.Platform,
	clientID string,
	httpClient *http.Client,
) (*Manager, error) {
	if clientID == "" {
		return nil, errors.New("empty client ID")
	}
	return &Manager{
		poster: HTTPClient{
			BaseURL:    brokerURL,
			HTTP:       httpClient,
			AppVersion: appVersion,
			Platform:   platform,
		},
		appVersion:   appVersion,
		clientID:     clientID,
		now:          time.Now,
		relayChanged: make(chan time.Time, 1),
	}, nil
}

// UsePersistentOutbox routes the manager's queue through the shared on-disk
// outbox (see Outbox): Record enqueues durably, Flush drains identity-
// homogeneous batches, Heartbeat piggybacks through the outbox's policy, and
// SetGeoAttributes back-patches the session's queued events the way the
// mobile TelemetryManagers do. Events recorded by a session that never
// flushed — a jetsam kill, an expired Shutdown budget — are uploaded by the
// next session on the same outbox. Attach before the first Record; the
// in-memory queue remains the default for hosts without a durable directory
// (the CLI's single foreground session).
func (m *Manager) UsePersistentOutbox(store *Outbox) {
	if m == nil || store == nil {
		return
	}
	m.mu.Lock()
	m.store = store
	m.mu.Unlock()
}

// ClientID returns the resolved persistent client identifier.
func (m *Manager) ClientID() string {
	if m == nil {
		return ""
	}
	return m.clientID
}

// BeginSession starts a new session and returns it. Identity headers for the
// relay-list request come from the returned session. A nil Manager (telemetry
// unavailable) returns a nil session so callers can stay branch-free.
func (m *Manager) BeginSession() (*Session, error) {
	if m == nil {
		return nil, nil
	}
	id, err := newUUID()
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	session := &Session{
		ID:        id,
		ClientID:  m.clientID,
		BrokerURL: m.poster.BaseURL,
		StartedAt: m.now(),
	}
	m.session = session
	m.dedicatedWorked = false
	m.statsMu.Lock()
	m.sent, m.received = 0, 0
	m.statsMu.Unlock()
	copied := *session
	return &copied, nil
}

// SetPlatformLabel attaches attrs["platform"] to every event the manager
// records, so dashboards can tell apart clients that share an operating_system
// label (a terminal session and a GUI session on the same OS). The broker
// stores it as an ordinary free-form attribute; no ingest change is needed.
// Empty (the default) omits the attribute — the desktop app predates the label
// and its events must stay unchanged.
func (m *Manager) SetPlatformLabel(label string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.platformLabel = label
	m.mu.Unlock()
}

// SetGeoAttributes attaches public-IP geo attributes (country, city, isp, ...)
// to every event the session reports, mirroring the Android TelemetryManager
// geoAttributes. Best-effort: a nil/empty map is ignored.
func (m *Manager) SetGeoAttributes(geo map[string]string) {
	if m == nil || len(geo) == 0 {
		return
	}
	copied := make(map[string]string, len(geo))
	for k, v := range geo {
		copied[k] = v
	}
	m.mu.Lock()
	m.geo = copied
	store := m.store
	var sessionID string
	if m.session != nil {
		sessionID = m.session.ID
	}
	m.mu.Unlock()
	if store != nil && sessionID != "" {
		// The mobile geo back-patch: events recorded before the public-IP
		// lookup resolved still get the session's geo. The in-memory queue
		// keeps its merge-at-record behavior — its sessions are short and
		// its events few.
		store.ApplySessionAttributes(sessionID, copied)
	}
}

// SetTrafficCounters registers the source of cumulative session byte counts.
// When set, session_heartbeat and connection_ended events carry bytes_sent /
// bytes_received measurements so the broker dashboard can show per-session
// data usage.
func (m *Manager) SetTrafficCounters(counters TrafficCounters) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.traffic = counters
	m.mu.Unlock()
}

// MarkConnected records the current relay and, on the first promotion only,
// the session's connect time. Mid-session relay failover must not reset the
// connected-duration clock; it brings the next heartbeat forward instead, so
// the broker soon counts the session on its new relay.
func (m *Manager) MarkConnected(relayID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session == nil {
		return
	}
	changed := m.session.RelayID != relayID
	m.session.RelayID = relayID
	if m.session.ConnectedAt.IsZero() {
		m.session.ConnectedAt = m.now()
	} else if changed {
		select {
		case m.relayChanged <- time.Now():
		default:
		}
	}
}

// Record enqueues a telemetry event for the active session. Device attributes
// and host metadata are merged first so caller-supplied attributes win, except
// host app_version, platform, engine and engine_version identify the release.
func (m *Manager) Record(event, relayID string, attrs map[string]string, meas map[string]int64) {
	if m == nil {
		return
	}
	host := m.attributes()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session == nil {
		return
	}

	merged := DeviceAttributes(m.appVersion)
	if m.platformLabel != "" {
		merged["platform"] = m.platformLabel
	}
	for k, v := range m.geo {
		merged[k] = v
	}
	for k, v := range host {
		merged[k] = v
	}
	for k, v := range attrs {
		merged[k] = v
	}
	for _, key := range []string{"app_version", "platform", "engine", "engine_version"} {
		if value, ok := host[key]; ok {
			merged[key] = value
		}
	}

	resolvedRelay := relayID
	if resolvedRelay == "" {
		resolvedRelay = m.session.RelayID
	}

	eventID, err := newUUID()
	if err != nil {
		return
	}
	built := Event{
		SchemaVersion: SchemaVersion,
		EventID:       eventID,
		Event:         event,
		OccurredAt:    m.now().UTC(),
		ClientID:      m.session.ClientID,
		SessionID:     m.session.ID,
		RelayID:       resolvedRelay,
		Attributes:    merged,
		Measurements:  meas,
	}
	// The store has its own lock and lands events on disk; holding m.mu
	// across it is fine (the store never calls back), and keeps Record atomic
	// with the session snapshot above. Any in-memory fallback events migrate
	// FIRST: newer events must not resume landing in the store while older
	// ones would drain behind them (Flush is store-then-memory), so either
	// the whole stream is in the store, in order, or this event joins the
	// fallback behind its elders.
	if m.store != nil && m.migrateFallbackLocked() && m.store.Enqueue(built) {
		return
	}
	// No store, or the store is unavailable this operation (locked out,
	// unreadable): fall back to the in-memory queue, the behavior a host
	// without a durable directory has always had — a broken outbox must
	// degrade telemetry's durability, never silence it. Flush drains both.
	m.enqueueLocked(built)
}

// migrateFallbackLocked moves the in-memory fallback into the store, oldest
// first, reporting whether the fallback is now empty (an unavailable store
// stops the migration; the remainder keeps its order and later events queue
// behind it). Caller holds m.mu.
func (m *Manager) migrateFallbackLocked() bool {
	for len(m.outbox) > 0 {
		head := m.outbox[0]
		if _, valid := validateOutboxEvent(head); valid && !m.store.Enqueue(head) {
			return false
		}
		// Migrated — or invalid, which no queue can ever send: drop it rather
		// than wedge the migration.
		m.outbox = m.outbox[1:]
	}
	return true
}

// EndSession emits connection_ended with session/connection durations and clears
// the active session. Mirrors TelemetryManager.endSession.
func (m *Manager) EndSession(reason string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	session := m.session
	traffic := m.traffic
	now := m.now()
	m.mu.Unlock()
	if session == nil {
		return
	}

	meas := map[string]int64{
		"session_duration_ms": durationMs(session.StartedAt, now),
	}
	if !session.ConnectedAt.IsZero() {
		meas["connection_duration_ms"] = durationMs(session.ConnectedAt, now)
	}
	addTrafficMeasurements(meas, traffic)
	m.Record("connection_ended", session.RelayID, map[string]string{"reason": reason}, meas)

	m.mu.Lock()
	if m.session != nil && m.session.ID == session.ID {
		m.session = nil
	}
	m.mu.Unlock()
}

// Heartbeat sends a session_heartbeat plus up to uploadBatchSize-1 queued events,
// then drains any remaining outbox. It is a no-op until the session is connected.
// Mirrors TelemetryManager.sendHeartbeat + buildSessionHeartbeat.
func (m *Manager) Heartbeat(ctx context.Context) error {
	if m == nil {
		return nil
	}
	host := m.attributes()
	m.mu.Lock()
	heartbeat, ok := m.buildHeartbeatLocked(host)
	upload := m.uploaderLocked(ctx)
	if !ok {
		m.mu.Unlock()
		return nil
	}
	// Migrate the fallback before the heartbeat touches the store, exactly as
	// Record does: a recovered store must not carry (or piggyback) the stream
	// ahead of older events still sitting in memory — migrated, they join the
	// store in order and ride this very piggyback. An INCOMPLETE migration
	// (the store is still unavailable) falls through to the memory piggyback
	// path below instead: the stranded events then ride ahead of the
	// heartbeat in the same request, preserving order without delaying the
	// cadence.
	if store := m.store; store != nil && m.migrateFallbackLocked() {
		m.mu.Unlock()
		// The outbox owns the piggyback policy: the queue head rides along
		// only when it matches the heartbeat's own identity, so a historical
		// backlog never delays the cadence. The remainder drains through
		// Flush afterwards.
		if _, _, err := store.sendHeartbeat(ctx, upload.send, heartbeat); err != nil {
			return err
		}
		return m.Flush(ctx)
	}
	queued := m.snapshotLocked(uploadBatchSize - 1)
	m.mu.Unlock()

	if err := upload.sendEvents(ctx, append(queued, heartbeat)); err != nil {
		// As in the disk outbox: a refused event must not hold back the
		// heartbeat. Accepted alone, it leaves the queue to Flush below.
		if len(queued) == 0 || !refused(err) || upload.sendEvents(ctx, []Event{heartbeat}) != nil {
			return err
		}
		return m.Flush(ctx)
	}
	if len(queued) > 0 {
		m.removeSent(queued)
		return m.Flush(ctx)
	}
	return nil
}

// Flush drains the outbox to the broker in batches of at most uploadBatchSize.
func (m *Manager) Flush(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	upload := m.uploaderLocked(ctx)
	m.mu.Unlock()
	return m.drain(ctx, upload)
}

// FlushFinal is Flush for a session's last upload, whose time is short. The
// dedicated front takes part only when it already delivered a batch in this
// session, and only until dedicatedCtx, which must derive from ctx, ends: the
// rest of ctx's time is left to the front discovery chose.
func (m *Manager) FlushFinal(ctx, dedicatedCtx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	upload := m.uploaderLocked(dedicatedCtx)
	if !m.dedicatedWorked {
		upload.dedicated = nil
	}
	m.mu.Unlock()
	return m.drain(ctx, upload)
}

func (m *Manager) drain(ctx context.Context, upload uploader) error {
	m.mu.Lock()
	store := m.store
	m.mu.Unlock()
	if store != nil {
	storeDrain:
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			_, pending, err := store.flushNextBatch(ctx, upload.send)
			switch {
			case errors.Is(err, ErrOutboxUnavailable):
				// The store is not ours this operation (locked out, unreadable);
				// its events belong to the owner. The in-memory fallback below
				// is exactly for this — drain it instead of failing.
				break storeDrain
			case err != nil:
				return err
			case pending == 0:
				break storeDrain
			}
		}
		// Fall through: the in-memory queue may hold events recorded while
		// the store was unavailable (or before it was attached).
	}
	for {
		m.mu.Lock()
		batch := m.snapshotLocked(uploadBatchSize)
		m.mu.Unlock()
		if len(batch) == 0 {
			return nil
		}
		if err := upload.sendEvents(ctx, batch); err != nil {
			// Match the disk outbox: a permanent refusal from the discovery
			// front discards just this batch and still reaches the caller.
			if refused(err) {
				m.removeSent(batch)
			}
			return err
		}
		m.removeSent(batch)
	}
}

// RunHeartbeatLoop sends heartbeats on the randomized cadence until ctx is
// cancelled.
func (m *Manager) RunHeartbeatLoop(ctx context.Context) {
	m.RunHeartbeatLoopGated(ctx, 0, nil)
}

// RunHeartbeatLoopGated is RunHeartbeatLoop with the loop's two host knobs:
// interval replaces the randomized cadence, including its early heartbeat on
// a new relay, by a fixed one (zero or negative keeps the cadence), and
// gate — when non-nil — runs after each interval elapses, before the
// heartbeat is sent. The connectcore engine passes its pause gate so a
// suspended host uploads nothing and a heartbeat held by the pause is sent on
// resume; a false return ends the loop (the gate observed ctx end). One loop
// serves every caller, so cadence and policy changes cannot fork.
func (m *Manager) RunHeartbeatLoopGated(ctx context.Context, interval time.Duration, gate func(context.Context) bool) {
	if m == nil {
		return
	}
	relayChanged := m.relayChanged
	next := nextHeartbeatDelay
	delay := firstHeartbeatDelay()
	if interval > 0 {
		relayChanged = nil
		next = func() time.Duration { return interval }
		delay = interval
	}
	for {
		due := time.Now().Add(delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case changed := <-relayChanged:
			timer.Stop()
			// Counted from the move itself, which an upload in flight may have
			// kept from being taken here until now.
			delay = min(time.Until(due), time.Until(changed.Add(firstHeartbeatDelay())))
			continue
		case <-timer.C:
		}
		if gate != nil && !gate(ctx) {
			return
		}
		// This heartbeat already reports the relay of a move made before it.
		select {
		case <-relayChanged:
		default:
		}
		_ = m.Heartbeat(ctx)
		delay = next()
	}
}

func (m *Manager) buildHeartbeatLocked(hosts ...map[string]string) (Event, bool) {
	if m.session == nil || m.session.RelayID == "" || m.session.ConnectedAt.IsZero() {
		return Event{}, false
	}
	eventID, err := newUUID()
	if err != nil {
		return Event{}, false
	}
	now := m.now()
	attrs := DeviceAttributes(m.appVersion)
	if m.platformLabel != "" {
		attrs["platform"] = m.platformLabel
	}
	for k, v := range m.geo {
		attrs[k] = v
	}
	for _, host := range hosts {
		for k, v := range host {
			attrs[k] = v
		}
	}
	attrs["connection_state"] = "connected"
	meas := map[string]int64{
		"session_duration_ms":   durationMs(m.session.StartedAt, now),
		"connected_duration_ms": durationMs(m.session.ConnectedAt, now),
	}
	addTrafficMeasurements(meas, m.traffic)
	return Event{
		SchemaVersion: SchemaVersion,
		EventID:       eventID,
		Event:         "session_heartbeat",
		OccurredAt:    now.UTC(),
		ClientID:      m.session.ClientID,
		SessionID:     m.session.ID,
		RelayID:       m.session.RelayID,
		Attributes:    attrs,
		Measurements:  meas,
	}, true
}

// addTrafficMeasurements attaches cumulative session byte counts when a
// traffic source is registered. Zero values are skipped so sessions without
// traffic reporting stay byte-free on the dashboard rather than showing 0.
func addTrafficMeasurements(meas map[string]int64, traffic TrafficCounters) {
	if traffic == nil {
		return
	}
	sent, received := traffic()
	if sent > 0 {
		meas["bytes_sent"] = sent
	}
	if received > 0 {
		meas["bytes_received"] = received
	}
}

func (m *Manager) enqueueLocked(event Event) {
	m.outbox = append(m.outbox, event)
	if len(m.outbox) > maxQueuedEvents {
		m.outbox = append([]Event(nil), m.outbox[len(m.outbox)-maxQueuedEvents:]...)
	}
}

// snapshotLocked returns a copy of up to limit leading outbox events.
func (m *Manager) snapshotLocked(limit int) []Event {
	if m.hostIdentity {
		// A temporarily unavailable borrowed outbox must not make reduced
		// mobile counts exceed the broker budget through the memory fallback.
		batch, oversized := outboxUploadBatch(m.outbox, limit, outboxBatchByteBudget)
		if len(oversized) > 0 {
			ids := make(map[string]bool, len(oversized))
			for _, event := range oversized {
				ids[event.EventID] = true
			}
			kept := m.outbox[:0]
			for _, event := range m.outbox {
				if !ids[event.EventID] {
					kept = append(kept, event)
				}
			}
			m.outbox = kept
		}
		return batch
	}
	n := len(m.outbox)
	if n > limit {
		n = limit
	}
	if n == 0 {
		return nil
	}
	return append([]Event(nil), m.outbox[:n]...)
}

func (m *Manager) removeSent(sent []Event) {
	sentIDs := make(map[string]struct{}, len(sent))
	for _, event := range sent {
		sentIDs[event.EventID] = struct{}{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.outbox[:0]
	for _, event := range m.outbox {
		if _, ok := sentIDs[event.EventID]; !ok {
			kept = append(kept, event)
		}
	}
	m.outbox = kept
}

func durationMs(from, to time.Time) int64 {
	ms := to.Sub(from).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

func nextHeartbeatDelay() time.Duration {
	return randomDelay(heartbeatMin, heartbeatMax)
}

func firstHeartbeatDelay() time.Duration {
	return randomDelay(firstHeartbeatMin, firstHeartbeatMax)
}

func randomDelay(shortest, longest time.Duration) time.Duration {
	return shortest + time.Duration(rand.Int63n(int64(longest-shortest)+1))
}
