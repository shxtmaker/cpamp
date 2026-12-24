package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
)

const (
	extCPAWave2MigrationVersion  = 2
	extCPAWave2MigrationChecksum = "ext_cpa_wave2_v1_20261224"
)

// ExtCPARequiredWave2Tables lists all tables required by Wave 2 Codex activation
// and GPT degradation detection features (including ext_cpa_audit_events).
var ExtCPARequiredWave2Tables = []string{
	"ext_cpa_codex_activation_settings",
	"ext_cpa_codex_account_policies",
	"ext_cpa_codex_activation_logs",
	"ext_cpa_task_budgets",
	"ext_cpa_task_steps",
	"ext_cpa_task_cost_items",
	"ext_cpa_codex_probe_runs",
	"ext_cpa_response_observations",
	"ext_cpa_coverage_windows",
	"ext_cpa_audit_events",
}

const createExtCPACodexActivationSettingsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_codex_activation_settings (
	server_id TEXT PRIMARY KEY,
	emergency_stop INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 0,
	allowed_plan_types_json TEXT NOT NULL DEFAULT '["plus"]',
	default_schedule_mode TEXT NOT NULL DEFAULT 'reset_follow',
	default_schedule_config_json TEXT NOT NULL DEFAULT '{}',
	default_daily_budget INTEGER NOT NULL DEFAULT 2,
	weekly_usage_ceiling_percent REAL NOT NULL DEFAULT 95.0,
	quiet_hours_json TEXT NOT NULL DEFAULT '{}',
	model TEXT NOT NULL DEFAULT 'gpt-6.3-astra',
	reasoning_effort TEXT NOT NULL DEFAULT 'low',
	post_reset_delay_sec INTEGER NOT NULL DEFAULT 30,
	probe_policy_json TEXT NOT NULL DEFAULT '{}',
	policy_rev INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL
);`

const createExtCPACodexAccountPoliciesTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_codex_account_policies (
	server_id TEXT NOT NULL,
	account_id TEXT NOT NULL,
	workspace_id TEXT NOT NULL DEFAULT '',
	auth_index TEXT NOT NULL DEFAULT '',
	display_name TEXT NOT NULL DEFAULT '',
	plan_type TEXT NOT NULL DEFAULT '',
	mode TEXT NOT NULL DEFAULT 'inherit',
	schedule_mode TEXT NOT NULL DEFAULT '',
	schedule_config_json TEXT NOT NULL DEFAULT '{}',
	daily_budget INTEGER NOT NULL DEFAULT 0,
	weekly_usage_ceiling_percent REAL NOT NULL DEFAULT 0,
	quiet_hours_json TEXT NOT NULL DEFAULT '{}',
	last_confirmed_reset_at_ms INTEGER NOT NULL DEFAULT 0,
	last_window_state TEXT NOT NULL DEFAULT '',
	last_checked_at_ms INTEGER NOT NULL DEFAULT 0,
	policy_rev INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (server_id, account_id)
);`

const createExtCPACodexActivationLogsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_codex_activation_logs (
	log_id TEXT PRIMARY KEY,
	server_id TEXT NOT NULL,
	billing_domain TEXT NOT NULL DEFAULT 'codex',
	account_id TEXT NOT NULL,
	workspace_id TEXT NOT NULL DEFAULT '',
	window_scope TEXT NOT NULL DEFAULT '5h',
	cycle_bucket TEXT NOT NULL DEFAULT '',
	dedupe_key TEXT,
	run_id TEXT NOT NULL DEFAULT '',
	step_id TEXT NOT NULL DEFAULT '',
	trigger_source TEXT NOT NULL DEFAULT '',
	schedule_mode TEXT NOT NULL DEFAULT '',
	window_state TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	skip_reason TEXT NOT NULL DEFAULT '',
	error_code TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	observed_used_percent REAL,
	observed_reset_at_ms INTEGER NOT NULL DEFAULT 0,
	confirmed_reset_at_ms INTEGER NOT NULL DEFAULT 0,
	weekly_used_percent REAL,
	latency_ms INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL
);`

const createExtCPATaskBudgetsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_task_budgets (
	server_id TEXT NOT NULL,
	task_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	bucket_key TEXT NOT NULL,
	used_count INTEGER NOT NULL DEFAULT 0,
	limit_count INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (server_id, task_kind, target_id, bucket_key)
);`

const createExtCPATaskStepsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_task_steps (
	server_id TEXT NOT NULL,
	run_id TEXT NOT NULL,
	step_id TEXT NOT NULL,
	task_kind TEXT NOT NULL,
	target_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	binding_rev TEXT NOT NULL DEFAULT '',
	template_version TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	inner_http_status INTEGER NOT NULL DEFAULT 0,
	error_code TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	result_json TEXT NOT NULL DEFAULT '{}',
	started_at_ms INTEGER NOT NULL,
	finished_at_ms INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (server_id, run_id, step_id)
);`

const createExtCPATaskCostItemsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_task_cost_items (
	item_id TEXT PRIMARY KEY,
	server_id TEXT NOT NULL,
	boot_id TEXT NOT NULL DEFAULT '',
	traffic_kind TEXT NOT NULL,
	run_id TEXT NOT NULL DEFAULT '',
	step_id TEXT NOT NULL DEFAULT '',
	attempt_id TEXT NOT NULL DEFAULT '',
	target_kind TEXT NOT NULL DEFAULT '',
	target_id TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	reasoning_tokens INTEGER NOT NULL DEFAULT 0,
	total_tokens INTEGER NOT NULL DEFAULT 0,
	latency_ms INTEGER NOT NULL DEFAULT 0,
	http_status INTEGER NOT NULL DEFAULT 0,
	created_at_ms INTEGER NOT NULL
);`

const createExtCPACodexProbeRunsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_codex_probe_runs (
	run_id TEXT PRIMARY KEY,
	server_id TEXT NOT NULL,
	boot_id TEXT NOT NULL DEFAULT '',
	target_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	binding_rev TEXT NOT NULL DEFAULT '',
	display_name TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	trigger_source TEXT NOT NULL DEFAULT 'manual',
	status TEXT NOT NULL,
	verdict TEXT NOT NULL DEFAULT 'unknown',
	text_step_status TEXT NOT NULL DEFAULT '',
	text_top_p REAL,
	text_top_p_ok INTEGER,
	text_latency_ms INTEGER NOT NULL DEFAULT 0,
	text_input_tokens INTEGER NOT NULL DEFAULT 0,
	text_output_tokens INTEGER NOT NULL DEFAULT 0,
	audio_capable INTEGER NOT NULL DEFAULT 0,
	audio_step_status TEXT NOT NULL DEFAULT '',
	audio_reply TEXT NOT NULL DEFAULT '',
	audio_http_status INTEGER NOT NULL DEFAULT 0,
	audio_latency_ms INTEGER NOT NULL DEFAULT 0,
	audio_input_tokens INTEGER NOT NULL DEFAULT 0,
	audio_output_tokens INTEGER NOT NULL DEFAULT 0,
	response_model TEXT NOT NULL DEFAULT '',
	service_tier TEXT NOT NULL DEFAULT '',
	safety_buffering_enabled INTEGER,
	safety_buffering_faster_model TEXT NOT NULL DEFAULT '',
	cf_ray TEXT NOT NULL DEFAULT '',
	cf_ray_pop TEXT NOT NULL DEFAULT '',
	action_taken TEXT NOT NULL DEFAULT '',
	detail_json TEXT NOT NULL DEFAULT '{}',
	started_at_ms INTEGER NOT NULL,
	finished_at_ms INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL
);`

const createExtCPAResponseObservationsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_response_observations (
	server_id TEXT NOT NULL,
	boot_id TEXT NOT NULL,
	attempt_id TEXT NOT NULL,
	logical_request_id TEXT NOT NULL DEFAULT '',
	traffic_kind TEXT NOT NULL DEFAULT 'business',
	target_kind TEXT NOT NULL DEFAULT '',
	target_id TEXT NOT NULL DEFAULT '',
	auth_id TEXT NOT NULL DEFAULT '',
	auth_index TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	response_model TEXT NOT NULL DEFAULT '',
	transport TEXT NOT NULL DEFAULT '',
	schema_version INTEGER NOT NULL DEFAULT 1,
	request_top_p REAL,
	request_top_p_source TEXT NOT NULL DEFAULT 'default',
	response_top_p REAL,
	top_p_comparable INTEGER NOT NULL DEFAULT 0,
	top_p_anomalous INTEGER NOT NULL DEFAULT 0,
	service_tier TEXT NOT NULL DEFAULT '',
	safety_buffering_enabled INTEGER,
	safety_buffering_faster_model TEXT NOT NULL DEFAULT '',
	cf_ray TEXT NOT NULL DEFAULT '',
	cf_ray_pop TEXT NOT NULL DEFAULT '',
	http_status INTEGER NOT NULL DEFAULT 200,
	observed_at_ms INTEGER NOT NULL,
	PRIMARY KEY (server_id, boot_id, attempt_id)
);`

const createExtCPACoverageWindowsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_coverage_windows (
	server_id TEXT NOT NULL,
	boot_id TEXT NOT NULL,
	window_start_ms INTEGER NOT NULL,
	window_end_ms INTEGER NOT NULL,
	first_seq INTEGER NOT NULL DEFAULT 0,
	last_seq INTEGER NOT NULL DEFAULT 0,
	expected_count INTEGER NOT NULL DEFAULT 0,
	observed_count INTEGER NOT NULL DEFAULT 0,
	complete INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (server_id, boot_id, window_start_ms, window_end_ms)
);`

var extCPAWave2Indexes = []string{
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_ext_cpa_codex_act_dedupe ON ext_cpa_codex_activation_logs (server_id, dedupe_key) WHERE dedupe_key IS NOT NULL AND dedupe_key != '';`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_codex_act_logs_account ON ext_cpa_codex_activation_logs (server_id, account_id, created_at_ms DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_codex_act_logs_confirmed ON ext_cpa_codex_activation_logs (server_id, account_id, confirmed_reset_at_ms DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_task_steps_target ON ext_cpa_task_steps (server_id, target_id, started_at_ms DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_task_cost_items_time ON ext_cpa_task_cost_items (server_id, traffic_kind, created_at_ms DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_codex_probe_runs_target ON ext_cpa_codex_probe_runs (server_id, target_id, started_at_ms DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_response_obs_target ON ext_cpa_response_observations (server_id, target_id, observed_at_ms DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_response_obs_auth ON ext_cpa_response_observations (server_id, auth_id, observed_at_ms DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_coverage_windows_time ON ext_cpa_coverage_windows (server_id, boot_id, window_end_ms DESC);`,
}

// MigrateExtCPAWave2 creates Wave 2 ext_cpa_* tables inside an IMMEDIATE
// transaction. During startup write freeze / 60s Trial Hold it returns nil
// without mutating SQLite.
func MigrateExtCPAWave2(db *sql.DB) error {
	if db == nil {
		return nil
	}
	if middleware.IsProcessStartupWriteFreezeActive() {
		return nil
	}
	statements := []string{
		createExtCPASchemaMigrationsTable,
		createExtCPAAuditEventsTable,
		createExtCPACodexActivationSettingsTable,
		createExtCPACodexAccountPoliciesTable,
		createExtCPACodexActivationLogsTable,
		createExtCPATaskBudgetsTable,
		createExtCPATaskStepsTable,
		createExtCPATaskCostItemsTable,
		createExtCPACodexProbeRunsTable,
		createExtCPAResponseObservationsTable,
		createExtCPACoverageWindowsTable,
	}
	statements = append(statements, extCPAWave2Indexes...)
	if err := execStatementsInImmediateTx(context.Background(), db, statements); err != nil {
		return fmt.Errorf("migrate ext_cpa wave2 tables: %w", err)
	}
	nowMS := time.Now().UTC().UnixMilli()
	if _, err := db.Exec(
		`INSERT INTO ext_cpa_schema_migrations (version, checksum, applied_at_ms)
		 VALUES (?, ?, ?)
		 ON CONFLICT(version) DO NOTHING`,
		extCPAWave2MigrationVersion,
		extCPAWave2MigrationChecksum,
		nowMS,
	); err != nil {
		return fmt.Errorf("record ext_cpa wave2 migration version: %w", err)
	}
	return nil
}

// IsExtCPAWave2SchemaReady probes sqlite_master to determine whether all Wave 2
// ext_cpa_* tables exist. During 60s Trial Hold write freeze, missing tables
// report (false, nil) so read endpoints return HTTP 200 with
// status="trial_hold_uninitialized" instead of SQL 500 errors.
func IsExtCPAWave2SchemaReady(ctx context.Context, db *sql.DB) (bool, error) {
	if db == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	placeholders := make([]string, len(ExtCPARequiredWave2Tables))
	args := make([]any, len(ExtCPARequiredWave2Tables))
	for i, name := range ExtCPARequiredWave2Tables {
		placeholders[i] = "?"
		args[i] = name
	}
	query := fmt.Sprintf(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN (%s)`,
		strings.Join(placeholders, ","),
	)
	var count int
	if err := db.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return false, err
	}
	return count == len(ExtCPARequiredWave2Tables), nil
}
