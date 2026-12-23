package broker

import "time"

// activeSessionTimeout is how long after its latest heartbeat a session still
// counts as active. It leaves room for one missed heartbeat of a client that
// sends one every three minutes.
const activeSessionTimeout = 450 * time.Second

// operationalSince is the start of what the status counters read: the window,
// or the active timeout when that reaches further back.
func operationalSince(now time.Time, window time.Duration) time.Time {
	return now.Add(-max(window, activeSessionTimeout))
}

type OperationalTelemetryStats struct {
	ClientsSeen     int
	SessionsStarted int
	Failures        int
	ActiveClients   int
	ActiveSessions  int
}

// OperationalTelemetryQuerier is implemented by telemetry stores that can
// compute the status counters where the events are stored. The Postgres store
// does, so the periodic status log does not read every event of its window
// back into the broker.
type OperationalTelemetryQuerier interface {
	OperationalTelemetryStats(now time.Time, window time.Duration) (OperationalTelemetryStats, error)
}

// OperationalTelemetry returns the status counters for the window ending at
// now, with the sessions active at now however short the window is, from the
// store itself when it can aggregate and otherwise from its records.
// BuildOperationalTelemetryStats defines what is counted; a store
// that keeps heartbeat state per session rather than as records says where
// its reading of that state differs (see telemetryOperationalStatsQueryFor).
func OperationalTelemetry(reader TelemetryReader, now time.Time, window time.Duration) (OperationalTelemetryStats, error) {
	if querier, ok := reader.(OperationalTelemetryQuerier); ok {
		return querier.OperationalTelemetryStats(now, window)
	}
	return BuildOperationalTelemetryStats(reader.TelemetryRecords(operationalSince(now, window)), now, window), nil
}

func BuildOperationalTelemetryStats(records []TelemetryRecord, now time.Time, window time.Duration) OperationalTelemetryStats {
	start, since := now.Add(-window), operationalSince(now, window)
	clients := make(map[string]struct{})
	sessionsStarted := make(map[string]struct{})
	failures := make(map[string]struct{})
	type activity struct {
		clientID      string
		lastHeartbeat time.Time
		terminal      bool
	}
	activityBySession := make(map[string]*activity)
	stats := OperationalTelemetryStats{}

	for _, record := range records {
		event := record.Event
		if event.OccurredAt.Before(since) || event.OccurredAt.After(now) {
			continue
		}
		inWindow := !event.OccurredAt.Before(start)
		if inWindow && event.ClientID != "" {
			clients[event.ClientID] = struct{}{}
		}
		sessionActivity := activityBySession[event.SessionID]
		if sessionActivity == nil {
			sessionActivity = &activity{clientID: event.ClientID}
			activityBySession[event.SessionID] = sessionActivity
		}
		switch event.Event {
		case "connection_attempted":
			if inWindow && event.SessionID != "" {
				sessionsStarted[event.SessionID] = struct{}{}
			}
		case "connection_failed":
			sessionActivity.terminal = true
			if !inWindow {
				continue
			}
			key := event.EventID
			if key == "" {
				key = event.SessionID
			}
			failures[key] = struct{}{}
		case "connection_ended", "tunnel_stopped":
			sessionActivity.terminal = true
		case "session_heartbeat":
			if record.ReceivedAt.After(sessionActivity.lastHeartbeat) {
				sessionActivity.lastHeartbeat = record.ReceivedAt
			}
		}
	}

	stats.ClientsSeen = len(clients)
	stats.SessionsStarted = len(sessionsStarted)
	stats.Failures = len(failures)
	activeClients := make(map[string]struct{})
	for _, activity := range activityBySession {
		if !activity.terminal && activity.lastHeartbeat.After(now.Add(-activeSessionTimeout)) {
			stats.ActiveSessions++
			activeClients[activity.clientID] = struct{}{}
		}
	}
	stats.ActiveClients = len(activeClients)
	return stats
}
