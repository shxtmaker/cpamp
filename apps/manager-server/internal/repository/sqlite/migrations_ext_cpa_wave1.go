package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
)

// ExtCPATrialHoldUninitializedStatus is returned with HTTP 200 by read-only
// extension endpoints when the process is in startup write freeze / 60s Trial Hold
// and ext_cpa_* tables have not been created yet.
const ExtCPATrialHoldUninitializedStatus = "trial_hold_uninitialized"

const (
	extCPAWave1MigrationVersion  = 1
	extCPAWave1MigrationChecksum = "ext_cpa_wave1_v1_20261224"
)

// ExtCPARequiredWave1Tables lists all tables provisioned by Wave 1 migrations.
var ExtCPARequiredWave1Tables = []string{
	"ext_cpa_schema_migrations",
	"ext_cpa_target_bindings",
	"ext_cpa_control_epochs",
	"ext_cpa_provider_quota_configs",
	"ext_cpa_secret_refs",
	"ext_cpa_provider_quota_snapshots",
	"ext_cpa_policy_evidence",
	"ext_cpa_lease_slots",
	"ext_cpa_lease_outbox",
	"ext_cpa_audit_events",
}

const createExtCPASchemaMigrationsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_schema_migrations (
	version INTEGER PRIMARY KEY,
	checksum TEXT NOT NULL,
	applied_at_ms INTEGER NOT NULL
);`

const createExtCPATargetBindingsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_target_bindings (
	server_id TEXT NOT NULL,
	target_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	binding_rev TEXT NOT NULL,
	display_name TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL DEFAULT '',
	static_id TEXT NOT NULL DEFAULT '',
	active INTEGER NOT NULL DEFAULT 1,
	retired_at_ms INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (server_id, target_kind, target_id, binding_rev)
);`

const createExtCPAControlEpochsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_control_epochs (
	installation_id TEXT NOT NULL,
	connection_id TEXT NOT NULL,
	server_id TEXT NOT NULL DEFAULT '',
	boot_id TEXT NOT NULL DEFAULT '',
	connection_epoch INTEGER NOT NULL DEFAULT 0,
	policy_rev INTEGER NOT NULL DEFAULT 0,
	writer_epoch INTEGER NOT NULL DEFAULT 0,
	writer_expires_at_ms INTEGER NOT NULL DEFAULT 0,
	fenced_epoch INTEGER NOT NULL DEFAULT 0,
	reconcile_status TEXT NOT NULL DEFAULT 'idle',
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (installation_id, connection_id)
);`

const createExtCPAProviderQuotaConfigsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_provider_quota_configs (
	server_id TEXT NOT NULL,
	target_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	source TEXT NOT NULL,
	scope_key TEXT NOT NULL DEFAULT '__global__',
	enabled INTEGER NOT NULL DEFAULT 0,
	poll_interval_sec INTEGER NOT NULL DEFAULT 300,
	auto_action TEXT NOT NULL DEFAULT 'none',
	threshold_json TEXT NOT NULL DEFAULT '{}',
	secret_ref_id TEXT NOT NULL DEFAULT '',
	custom_endpoint TEXT NOT NULL DEFAULT '',
	extra_config_json TEXT NOT NULL DEFAULT '{}',
	policy_rev INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (server_id, target_kind, target_id, source, scope_key)
);`

const createExtCPASecretRefsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_secret_refs (
	secret_ref_id TEXT PRIMARY KEY,
	server_id TEXT NOT NULL,
	target_id TEXT NOT NULL DEFAULT '',
	source TEXT NOT NULL,
	key_version INTEGER NOT NULL DEFAULT 1,
	ciphertext TEXT NOT NULL,
	updated_at_ms INTEGER NOT NULL
);`

const createExtCPAProviderQuotaSnapshotsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_provider_quota_snapshots (
	server_id TEXT NOT NULL,
	target_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	binding_rev TEXT NOT NULL,
	source TEXT NOT NULL,
	pool_key TEXT NOT NULL DEFAULT '__default__',
	model_scope TEXT NOT NULL DEFAULT '__all__',
	window_key TEXT NOT NULL DEFAULT '__default__',
	last_success_json TEXT NOT NULL DEFAULT '',
	last_success_at_ms INTEGER NOT NULL DEFAULT 0,
	last_attempt_status TEXT NOT NULL DEFAULT '',
	last_attempt_error TEXT NOT NULL DEFAULT '',
	last_attempt_at_ms INTEGER NOT NULL DEFAULT 0,
	consecutive_exhausted INTEGER NOT NULL DEFAULT 0,
	observation_seq INTEGER NOT NULL DEFAULT 0,
	stale INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (server_id, target_kind, target_id, binding_rev, source, pool_key, model_scope, window_key)
);`

const createExtCPAPolicyEvidenceTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_policy_evidence (
	evidence_id TEXT PRIMARY KEY,
	server_id TEXT NOT NULL,
	target_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	binding_rev TEXT NOT NULL,
	source TEXT NOT NULL,
	model_scope TEXT NOT NULL DEFAULT '__all__',
	constraint_id TEXT NOT NULL DEFAULT '__default__',
	verdict TEXT NOT NULL,
	sample_count INTEGER NOT NULL DEFAULT 0,
	detail_json TEXT NOT NULL DEFAULT '{}',
	observed_at_ms INTEGER NOT NULL
);`

const createExtCPALeaseSlotsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_lease_slots (
	server_id TEXT NOT NULL,
	slot_id TEXT NOT NULL,
	boot_id TEXT NOT NULL DEFAULT '',
	target_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	binding_rev TEXT NOT NULL,
	model_scope TEXT NOT NULL DEFAULT '__all__',
	source TEXT NOT NULL,
	reason TEXT NOT NULL,
	constraint_id TEXT NOT NULL DEFAULT '__default__',
	action TEXT NOT NULL,
	desired_state TEXT NOT NULL,
	max_revision INTEGER NOT NULL DEFAULT 0,
	writer_epoch INTEGER NOT NULL DEFAULT 0,
	policy_rev INTEGER NOT NULL DEFAULT 0,
	policy_deadline_ms INTEGER NOT NULL DEFAULT 0,
	lease_expires_at_ms INTEGER NOT NULL DEFAULT 0,
	suppressed INTEGER NOT NULL DEFAULT 0,
	suppressed_reason TEXT NOT NULL DEFAULT '',
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (server_id, slot_id)
);`

const createExtCPALeaseOutboxTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_lease_outbox (
	server_id TEXT NOT NULL,
	boot_id TEXT NOT NULL,
	slot_id TEXT NOT NULL,
	writer_epoch INTEGER NOT NULL,
	revision INTEGER NOT NULL,
	op TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	attempts INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	next_retry_at_ms INTEGER NOT NULL DEFAULT 0,
	acked_at_ms INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (server_id, boot_id, slot_id, writer_epoch, revision)
);`

const createExtCPAAuditEventsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_audit_events (
	event_id TEXT PRIMARY KEY,
	server_id TEXT NOT NULL,
	category TEXT NOT NULL,
	action TEXT NOT NULL,
	actor_session TEXT NOT NULL DEFAULT '',
	target_id TEXT NOT NULL DEFAULT '',
	detail_json TEXT NOT NULL DEFAULT '{}',
	created_at_ms INTEGER NOT NULL
);`

var extCPAWave1Indexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_target_bindings_active ON ext_cpa_target_bindings (server_id, active, target_kind);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_quota_snapshots_target ON ext_cpa_provider_quota_snapshots (server_id, target_id, updated_at_ms DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_policy_evidence_target ON ext_cpa_policy_evidence (server_id, target_id, observed_at_ms DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_lease_outbox_status ON ext_cpa_lease_outbox (server_id, status, next_retry_at_ms);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_audit_events_time ON ext_cpa_audit_events (server_id, created_at_ms DESC);`,
}

// MigrateExtCPAWave1 creates Wave 1 ext_cpa_* tables inside an IMMEDIATE
// transaction. During startup write freeze / 60s Trial Hold it returns nil
// without mutating SQLite.
func MigrateExtCPAWave1(db *sql.DB) error {
	if db == nil {
		return nil
	}
	if middleware.IsProcessStartupWriteFreezeActive() {
		return nil
	}
	statements := []string{
		createExtCPASchemaMigrationsTable,
		createExtCPATargetBindingsTable,
		createExtCPAControlEpochsTable,
		createExtCPAProviderQuotaConfigsTable,
		createExtCPASecretRefsTable,
		createExtCPAProviderQuotaSnapshotsTable,
		createExtCPAPolicyEvidenceTable,
		createExtCPALeaseSlotsTable,
		createExtCPALeaseOutboxTable,
		createExtCPAAuditEventsTable,
	}
	statements = append(statements, extCPAWave1Indexes...)
	if err := execStatementsInImmediateTx(context.Background(), db, statements); err != nil {
		return fmt.Errorf("migrate ext_cpa wave1 tables: %w", err)
	}
	nowMS := time.Now().UTC().UnixMilli()
	if _, err := db.Exec(
		`INSERT INTO ext_cpa_schema_migrations (version, checksum, applied_at_ms)
		 VALUES (?, ?, ?)
		 ON CONFLICT(version) DO NOTHING`,
		extCPAWave1MigrationVersion,
		extCPAWave1MigrationChecksum,
		nowMS,
	); err != nil {
		return fmt.Errorf("record ext_cpa wave1 migration version: %w", err)
	}
	return nil
}

// IsExtCPASchemaReady probes sqlite_master to determine whether all Wave 1
// ext_cpa_* tables exist. During 60s Trial Hold write freeze, missing tables
// report (false, nil) so read endpoints return HTTP 200 with
// status="trial_hold_uninitialized" instead of SQL 500 errors.
func IsExtCPASchemaReady(ctx context.Context, db *sql.DB) (bool, error) {
	if db == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	placeholders := make([]string, len(ExtCPARequiredWave1Tables))
	args := make([]any, len(ExtCPARequiredWave1Tables))
	for i, name := range ExtCPARequiredWave1Tables {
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
	return count == len(ExtCPARequiredWave1Tables), nil
}
