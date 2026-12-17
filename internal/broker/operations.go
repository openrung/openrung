package broker

import "time"

const activeSessionTimeout = 150 * time.Second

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
// now, from the store itself when it can aggregate and otherwise from its
// records. BuildOperationalTelemetryStats defines what is counted; a store
// that keeps heartbeat state per session rather than as records says where
// its reading of that state differs (see telemetryOperationalStatsQueryFor).
func OperationalTelemetry(reader TelemetryReader, now time.Time, window time.Duration) (OperationalTelemetryStats, error) {
	if querier, ok := reader.(OperationalTelemetryQuerier); ok {
		return querier.OperationalTelemetryStats(now, window)
	}
	return BuildOperationalTelemetryStats(reader.TelemetryRecords(now.Add(-window)), now, window), nil
}

func BuildOperationalTelemetryStats(records []TelemetryRecord, now time.Time, window time.Duration) OperationalTelemetryStats {
	start := now.Add(-window)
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
		if event.OccurredAt.Before(start) || event.OccurredAt.After(now) {
			continue
		}
		if event.ClientID != "" {
			clients[event.ClientID] = struct{}{}
		}
		sessionActivity := activityBySession[event.SessionID]
		if sessionActivity == nil {
			sessionActivity = &activity{clientID: event.ClientID}
			activityBySession[event.SessionID] = sessionActivity
		}
		switch event.Event {
		case "connection_attempted":
			if event.SessionID != "" {
				sessionsStarted[event.SessionID] = struct{}{}
			}
		case "connection_failed":
			sessionActivity.terminal = true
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
