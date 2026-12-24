-- SPDX-License-Identifier: GPL-3.0-or-later
--
-- Takes the session archive out of the database, for going back to a broker from
-- before 0.23.0. See "Upgrading to the session archive" in README.md.
--
-- The earlier version is already running by now. A session that has reported to
-- it since is in both tables, because that version started the session again: its
-- row there (s) holds the later events, and the archived one (EXCLUDED) all the
-- earlier ones.

BEGIN;

INSERT INTO telemetry_sessions AS s (
	session_id, client_id, client_ids, started_at, last_occurred_at, last_seen_at,
	last_seen_hour,
	relay_id, relay_node_class, operating_system, device_manufacturer, device_model, app_version,
	country, city, organization, asn, isp, failure_stage, failure_reason, failure_detail,
	observed_client_ip, reported_client_ip, fallback_source_ip,
	last_heartbeat_at, running_duration_ms, ended_duration_ms, bytes_sent, bytes_received,
	attempted, succeeded, failed, terminal, first_seen_at, first_occurred_at)
SELECT session_id, client_id, client_ids, started_at, last_occurred_at, last_seen_at,
	date_trunc('hour', last_seen_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC',
	relay_id, relay_node_class, operating_system, device_manufacturer, device_model, app_version,
	country, '', '', '', '', failure_stage, failure_reason, failure_detail,
	'', '', '',
	last_heartbeat_at, running_duration_ms, ended_duration_ms, bytes_sent, bytes_received,
	attempted, succeeded, failed, terminal, started_at, started_at
FROM telemetry_sessions_archive
ON CONFLICT (session_id) DO UPDATE SET
	-- The first client names the session.
	client_id = EXCLUDED.client_id,
	first_seen_at = EXCLUDED.first_seen_at,
	first_occurred_at = EXCLUDED.first_occurred_at,
	client_ids = ARRAY(SELECT DISTINCT unnest(s.client_ids || EXCLUDED.client_ids)),
	started_at = LEAST(s.started_at, EXCLUDED.started_at),
	last_occurred_at = GREATEST(s.last_occurred_at, EXCLUDED.last_occurred_at),
	-- What the later events left blank keeps its earlier value.
	relay_id = CASE WHEN s.relay_id = '' THEN EXCLUDED.relay_id ELSE s.relay_id END,
	relay_node_class = CASE WHEN s.relay_id = '' THEN EXCLUDED.relay_node_class ELSE s.relay_node_class END,
	operating_system = COALESCE(NULLIF(s.operating_system, ''), EXCLUDED.operating_system),
	device_manufacturer = COALESCE(NULLIF(s.device_manufacturer, ''), EXCLUDED.device_manufacturer),
	device_model = COALESCE(NULLIF(s.device_model, ''), EXCLUDED.device_model),
	app_version = COALESCE(NULLIF(s.app_version, ''), EXCLUDED.app_version),
	country = COALESCE(NULLIF(s.country, ''), EXCLUDED.country),
	failure_stage = COALESCE(NULLIF(s.failure_stage, ''), EXCLUDED.failure_stage),
	failure_reason = COALESCE(NULLIF(s.failure_reason, ''), EXCLUDED.failure_reason),
	failure_detail = COALESCE(NULLIF(s.failure_detail, ''), EXCLUDED.failure_detail),
	ended_duration_ms = CASE WHEN s.ended_at IS NULL THEN EXCLUDED.ended_duration_ms ELSE s.ended_duration_ms END,
	last_heartbeat_at = GREATEST(s.last_heartbeat_at, EXCLUDED.last_heartbeat_at),
	running_duration_ms = GREATEST(s.running_duration_ms, EXCLUDED.running_duration_ms),
	bytes_sent = GREATEST(s.bytes_sent, EXCLUDED.bytes_sent),
	bytes_received = GREATEST(s.bytes_received, EXCLUDED.bytes_received),
	attempted = s.attempted OR EXCLUDED.attempted,
	succeeded = s.succeeded OR EXCLUDED.succeeded,
	failed = s.failed OR EXCLUDED.failed,
	terminal = s.terminal OR EXCLUDED.terminal;

DROP TABLE telemetry_sessions_archive;

COMMIT;
