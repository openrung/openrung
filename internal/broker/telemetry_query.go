package broker

import (
	"cmp"
	"sort"
	"strings"
	"time"
)

// TelemetryQuerier is the dashboard's read path, mirroring its two admin API
// endpoints. The in-memory implementation aggregates a TelemetryReader's
// records in Go; the Postgres telemetry store aggregates in SQL so dashboard
// cost does not scale with event volume.
type TelemetryQuerier interface {
	TelemetryOverview(now time.Time, window time.Duration) (telemetryOverview, error)
	// TelemetrySessions returns one page of the window's sessions in the
	// given order (the zero sessionSort is newest last-seen first), plus the
	// total session count in the window.
	TelemetrySessions(now time.Time, window time.Duration, offset, limit int, order sessionSort) ([]sessionSummary, int, error)
	// TelemetryRelayStats aggregates the window per relay for the relays page,
	// busiest first. registeredIDs is the broker's own set of currently
	// registered relay IDs: rows for those IDs are always kept, while
	// telemetry-only IDs need an in-window attested class stamp (see
	// relayTelemetryStats) — a current registration attests an ID exactly as
	// trustably as a stamp, so an online relay keeps its telemetry even when
	// every window event landed during a lease gap.
	TelemetryRelayStats(now time.Time, window time.Duration, registeredIDs []string) (relayTelemetryStats, error)
}

// telemetryAppCounter is the optional capability a TelemetryReader exposes
// when it keeps an hourly application-connection rollup (the JSONL sink does);
// the dashboard's top-apps panel is fed from it, never from stored records.
type telemetryAppCounter interface {
	AppConnectionCounts(now time.Time, window time.Duration) map[string]int
}

// telemetryReaderQuerier adapts any TelemetryReader (the JSONL sink's bounded
// in-memory record set) to the dashboard's query interface by aggregating in
// Go on every request.
type telemetryReaderQuerier struct {
	reader TelemetryReader
	apps   telemetryAppCounter
}

func newTelemetryReaderQuerier(reader TelemetryReader) telemetryReaderQuerier {
	querier := telemetryReaderQuerier{reader: reader}
	if counter, ok := reader.(telemetryAppCounter); ok {
		querier.apps = counter
	}
	return querier
}

func (q telemetryReaderQuerier) TelemetryOverview(now time.Time, window time.Duration) (telemetryOverview, error) {
	var appCounts map[string]int
	if q.apps != nil {
		appCounts = q.apps.AppConnectionCounts(now, window)
	}
	return buildTelemetryOverview(q.reader.TelemetryRecords(now.Add(-window)), appCounts, now, window), nil
}

func (q telemetryReaderQuerier) TelemetrySessions(now time.Time, window time.Duration, offset, limit int, order sessionSort) ([]sessionSummary, int, error) {
	overview := buildTelemetryOverview(q.reader.TelemetryRecords(now.Add(-window)), nil, now, window)
	sortSessions(overview.Recent, order)
	total := len(overview.Recent)
	if offset > total {
		offset = total
	}
	end := min(offset+limit, total)
	return append([]sessionSummary{}, overview.Recent[offset:end]...), total, nil
}

// sessionSort orders the sessions page by one of its columns. The zero value
// is the default order: newest last-seen first. Under a column sort, sessions
// with no value for the column come last in either direction and ties keep
// the default order, identically on both queriers.
type sessionSort struct {
	// Key names a sessionSortKeys entry; "" is the default order.
	Key  string
	Desc bool
}

// sessionSortValue is one session's value for a sort column: a number or a
// text, compared in that order. The zero value means the session has none.
type sessionSortValue struct {
	num  int64
	text string
}

// sessionSortText joins a column's non-empty fields with a space.
func sessionSortText(parts ...string) sessionSortValue {
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			kept = append(kept, part)
		}
	}
	return sessionSortValue{text: strings.Join(kept, " ")}
}

// sessionSortKeys maps each sortable column of the sessions page to the value
// it sorts by. sessionSortSQL carries the same definitions for Postgres.
var sessionSortKeys = map[string]func(sessionSummary) sessionSortValue{
	"status":      func(s sessionSummary) sessionSortValue { return sessionSortText(sessionBadge(s)) },
	"failure":     func(s sessionSummary) sessionSortValue { return sessionSortText(s.FailureStage, s.FailureReason) },
	"session":     func(s sessionSummary) sessionSortValue { return sessionSortText(s.SessionID) },
	"client":      func(s sessionSummary) sessionSortValue { return sessionSortText(s.ClientID) },
	"device":      func(s sessionSummary) sessionSortValue { return sessionSortText(s.DeviceInfo) },
	"app_version": func(s sessionSummary) sessionSortValue { return sessionSortText(s.AppVersion) },
	"source_ip":   func(s sessionSummary) sessionSortValue { return sessionSortText(s.SourceIP) },
	"location":    func(s sessionSummary) sessionSortValue { return sessionSortText(s.City, s.Country) },
	"relay":       func(s sessionSummary) sessionSortValue { return sessionSortText(s.RelayID) },
	"last_heartbeat": func(s sessionSummary) sessionSortValue {
		if s.LastHeartbeatAt == nil {
			return sessionSortValue{}
		}
		return sessionSortValue{num: s.LastHeartbeatAt.UnixMicro()}
	},
	"started":  func(s sessionSummary) sessionSortValue { return sessionSortValue{num: s.StartedAt.UnixMicro()} },
	"duration": func(s sessionSummary) sessionSortValue { return sessionSortValue{num: s.DurationMS} },
	"data":     func(s sessionSummary) sessionSortValue { return sessionSortValue{num: s.BytesSent + s.BytesReceived} },
}

// sessionBadge is the label the sessions page shows for a session's status:
// live sessions read "active", finished successful ones "ended", and failed,
// still-connecting or merely seen ones keep their status.
func sessionBadge(s sessionSummary) string {
	switch {
	case s.Status == "failed" || s.Status == "attempting":
		return s.Status
	case s.Active:
		return "active"
	case s.Status == "succeeded":
		return "ended"
	}
	return s.Status
}

// sessionSortNames lists the accepted sort values for error messages.
const sessionSortNames = "status, failure, session, client, device, app_version, source_ip, location, relay, last_heartbeat, started, duration or data"

// sortSessions reorders sessions already in the default order.
func sortSessions(sessions []sessionSummary, order sessionSort) {
	value, ok := sessionSortKeys[order.Key]
	if !ok {
		return
	}
	sort.SliceStable(sessions, func(i, j int) bool {
		a, b := value(sessions[i]), value(sessions[j])
		if a == b {
			return false
		}
		if none := (sessionSortValue{}); a == none || b == none {
			return b == none
		}
		c := cmp.Compare(a.num, b.num)
		if c == 0 {
			c = strings.Compare(a.text, b.text)
		}
		return (c < 0) != order.Desc
	})
}

// Sort direction, shared by the sessions and users lists: ?order=asc|desc,
// descending when absent.
const sortOrderError = "order must be asc or desc"

func parseSortOrder(raw string) (ascending, ok bool) {
	switch raw {
	case "", "desc":
		return false, true
	case "asc":
		return true, true
	}
	return false, false
}

func sortOrderName(ascending bool) string {
	if ascending {
		return "asc"
	}
	return "desc"
}

func (q telemetryReaderQuerier) TelemetryRelayStats(now time.Time, window time.Duration, registeredIDs []string) (relayTelemetryStats, error) {
	return buildRelayTelemetryStats(q.reader.TelemetryRecords(now.Add(-window)), now, window, registeredIDs), nil
}
