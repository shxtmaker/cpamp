package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
)

const (
	// ExtCPAWave3MigrationVersion is the immutable schema migration version for Wave 3.
	ExtCPAWave3MigrationVersion = 3
	// ExtCPAWave3MigrationChecksum is the immutable checksum for the frozen Wave 3 DDL.
	ExtCPAWave3MigrationChecksum = "ext_cpa_wave3_v1_20261231"
)

// ErrExtCPASchemaMismatch is returned when ext_cpa_schema_migrations records a
// different checksum for version 3 or when Wave 3 table columns do not match
// the expected schema. Callers must keep extension writes read-only.
var ErrExtCPASchemaMismatch = errors.New("sqlite: ext_cpa wave3 schema or checksum mismatch")

// ExtCPARequiredWave3Tables lists all tables provisioned by Wave 3 migrations.
var ExtCPARequiredWave3Tables = []string{
	"ext_cpa_fence_ops",
	"ext_cpa_evidence_heads",
	"ext_cpa_delivery_guards",
}

const createExtCPAFenceOpsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_fence_ops (
	op_id TEXT PRIMARY KEY NOT NULL,
	installation_id TEXT NOT NULL,
	connection_id TEXT NOT NULL,
	connection_epoch INTEGER NOT NULL,
	server_id TEXT NOT NULL,
	boot_id TEXT NOT NULL,
	writer_id TEXT NOT NULL,
	fence_through INTEGER NOT NULL CHECK(fence_through >= 0),
	control_rev INTEGER NOT NULL,
	source TEXT NOT NULL,
	target_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	revoke_all INTEGER NOT NULL CHECK(revoke_all IN (0,1)),
	state TEXT NOT NULL CHECK(state IN ('pending','unknown','confirmed','released')),
	updated_at_ms INTEGER NOT NULL,
	last_code TEXT NOT NULL DEFAULT '',
	CHECK (revoke_all = 1 OR (source <> '' OR target_kind <> '' OR target_id <> ''))
);`

const createExtCPAEvidenceHeadsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_evidence_heads (
	installation_id TEXT NOT NULL,
	connection_id TEXT NOT NULL,
	connection_epoch INTEGER NOT NULL,
	server_id TEXT NOT NULL,
	boot_id TEXT NOT NULL,
	source TEXT NOT NULL,
	target_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	binding_rev TEXT NOT NULL,
	scope_key TEXT NOT NULL,
	constraint_id TEXT NOT NULL,
	model_scope TEXT NOT NULL,
	slot_id TEXT NOT NULL,
	config_rev INTEGER NOT NULL,
	observed_ms INTEGER NOT NULL DEFAULT 0,
	consumed_ms INTEGER NOT NULL DEFAULT 0,
	last_sample_id TEXT NOT NULL DEFAULT '',
	consumed_sample_id TEXT NOT NULL DEFAULT '',
	streak INTEGER NOT NULL DEFAULT 0,
	reset_at_ms INTEGER NOT NULL DEFAULT 0,
	CHECK (consumed_ms >= 0 AND consumed_ms <= observed_ms AND streak >= 0),
	PRIMARY KEY(installation_id, connection_id, connection_epoch, server_id, boot_id,
		source, target_kind, target_id, binding_rev, scope_key, constraint_id, model_scope, slot_id)
);`

const createExtCPADeliveryGuardsTable = `
CREATE TABLE IF NOT EXISTS ext_cpa_delivery_guards (
	server_id TEXT NOT NULL,
	boot_id TEXT NOT NULL,
	slot_id TEXT NOT NULL,
	writer_epoch INTEGER NOT NULL,
	revision INTEGER NOT NULL,
	installation_id TEXT NOT NULL,
	connection_id TEXT NOT NULL,
	connection_epoch INTEGER NOT NULL,
	control_rev INTEGER NOT NULL,
	policy_kind TEXT NOT NULL CHECK(policy_kind IN ('quota','probe','cleanup')),
	policy_rev INTEGER NOT NULL,
	scope_key TEXT NOT NULL,
	expected_slot_rev INTEGER,
	input_kind TEXT NOT NULL,
	input_id TEXT NOT NULL,
	input_binding_rev TEXT NOT NULL,
	guard_state TEXT NOT NULL CHECK(guard_state IN ('ready','held','blocked','done')),
	claim_token TEXT,
	claim_until_ms INTEGER,
	last_code TEXT NOT NULL DEFAULT '',
	CHECK((guard_state='held' AND claim_token IS NOT NULL AND claim_until_ms IS NOT NULL)
		OR (guard_state<>'held' AND claim_token IS NULL AND claim_until_ms IS NULL)),
	PRIMARY KEY(server_id, boot_id, slot_id, writer_epoch, revision)
);`

var extCPAWave3Indexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_fence_work ON ext_cpa_fence_ops(server_id, boot_id, state, control_rev);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_evidence_slot ON ext_cpa_evidence_heads(server_id, boot_id, slot_id, config_rev);`,
	`CREATE INDEX IF NOT EXISTS idx_ext_cpa_delivery_guard_work ON ext_cpa_delivery_guards(server_id, boot_id, guard_state, claim_until_ms);`,
}

type expectedColumnSpec struct {
	name    string
	colType string
	notNull int
	pk      int
}

var expectedExtCPAWave3Columns = map[string][]expectedColumnSpec{
	"ext_cpa_fence_ops": {
		{name: "op_id", colType: "TEXT", notNull: 1, pk: 1},
		{name: "installation_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "connection_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "connection_epoch", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "server_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "boot_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "writer_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "fence_through", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "control_rev", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "source", colType: "TEXT", notNull: 1, pk: 0},
		{name: "target_kind", colType: "TEXT", notNull: 1, pk: 0},
		{name: "target_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "revoke_all", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "state", colType: "TEXT", notNull: 1, pk: 0},
		{name: "updated_at_ms", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "last_code", colType: "TEXT", notNull: 1, pk: 0},
	},
	"ext_cpa_evidence_heads": {
		{name: "installation_id", colType: "TEXT", notNull: 1, pk: 1},
		{name: "connection_id", colType: "TEXT", notNull: 1, pk: 2},
		{name: "connection_epoch", colType: "INTEGER", notNull: 1, pk: 3},
		{name: "server_id", colType: "TEXT", notNull: 1, pk: 4},
		{name: "boot_id", colType: "TEXT", notNull: 1, pk: 5},
		{name: "source", colType: "TEXT", notNull: 1, pk: 6},
		{name: "target_kind", colType: "TEXT", notNull: 1, pk: 7},
		{name: "target_id", colType: "TEXT", notNull: 1, pk: 8},
		{name: "binding_rev", colType: "TEXT", notNull: 1, pk: 9},
		{name: "scope_key", colType: "TEXT", notNull: 1, pk: 10},
		{name: "constraint_id", colType: "TEXT", notNull: 1, pk: 11},
		{name: "model_scope", colType: "TEXT", notNull: 1, pk: 12},
		{name: "slot_id", colType: "TEXT", notNull: 1, pk: 13},
		{name: "config_rev", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "observed_ms", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "consumed_ms", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "last_sample_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "consumed_sample_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "streak", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "reset_at_ms", colType: "INTEGER", notNull: 1, pk: 0},
	},
	"ext_cpa_delivery_guards": {
		{name: "server_id", colType: "TEXT", notNull: 1, pk: 1},
		{name: "boot_id", colType: "TEXT", notNull: 1, pk: 2},
		{name: "slot_id", colType: "TEXT", notNull: 1, pk: 3},
		{name: "writer_epoch", colType: "INTEGER", notNull: 1, pk: 4},
		{name: "revision", colType: "INTEGER", notNull: 1, pk: 5},
		{name: "installation_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "connection_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "connection_epoch", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "control_rev", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "policy_kind", colType: "TEXT", notNull: 1, pk: 0},
		{name: "policy_rev", colType: "INTEGER", notNull: 1, pk: 0},
		{name: "scope_key", colType: "TEXT", notNull: 1, pk: 0},
		{name: "expected_slot_rev", colType: "INTEGER", notNull: 0, pk: 0},
		{name: "input_kind", colType: "TEXT", notNull: 1, pk: 0},
		{name: "input_id", colType: "TEXT", notNull: 1, pk: 0},
		{name: "input_binding_rev", colType: "TEXT", notNull: 1, pk: 0},
		{name: "guard_state", colType: "TEXT", notNull: 1, pk: 0},
		{name: "claim_token", colType: "TEXT", notNull: 0, pk: 0},
		{name: "claim_until_ms", colType: "INTEGER", notNull: 0, pk: 0},
		{name: "last_code", colType: "TEXT", notNull: 1, pk: 0},
	},
}

// MigrateExtCPAWave3 creates and verifies Wave 3 ext_cpa_* tables and writes
// the version 3 migration marker inside a single IMMEDIATE transaction.
// During startup write freeze or 60s Trial Hold it returns nil without mutating SQLite.
func MigrateExtCPAWave3(db *sql.DB) error {
	if db == nil {
		return nil
	}
	if middleware.IsProcessStartupWriteFreezeActive() || middleware.IsProcessTrialHoldActive() {
		return nil
	}

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migrate ext_cpa wave3 acquire conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("migrate ext_cpa wave3 begin immediate: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	// Check existing version marker before running DDL so a checksum mismatch
	// fails immediately without mutating anything.
	var hasMigrationsTable int
	if err := conn.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'ext_cpa_schema_migrations'`,
	).Scan(&hasMigrationsTable); err != nil {
		return fmt.Errorf("migrate ext_cpa wave3 probe migrations table: %w", err)
	}

	alreadyRecorded := false
	if hasMigrationsTable > 0 {
		var existingChecksum string
		scanErr := conn.QueryRowContext(ctx,
			`SELECT checksum FROM ext_cpa_schema_migrations WHERE version = ?`,
			ExtCPAWave3MigrationVersion,
		).Scan(&existingChecksum)
		if scanErr == nil {
			if existingChecksum != ExtCPAWave3MigrationChecksum {
				return fmt.Errorf("%w: version %d checksum %q != %q",
					ErrExtCPASchemaMismatch, ExtCPAWave3MigrationVersion, existingChecksum, ExtCPAWave3MigrationChecksum)
			}
			alreadyRecorded = true
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("migrate ext_cpa wave3 read version marker: %w", scanErr)
		}
	}

	statements := []string{
		createExtCPASchemaMigrationsTable,
		createExtCPAFenceOpsTable,
		createExtCPAEvidenceHeadsTable,
		createExtCPADeliveryGuardsTable,
	}
	statements = append(statements, extCPAWave3Indexes...)
	for _, stmt := range statements {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate ext_cpa wave3 exec ddl: %w", err)
		}
	}

	if err := verifyExtCPAWave3ColumnsOnQueryer(ctx, conn); err != nil {
		return err
	}

	if !alreadyRecorded {
		nowMS := time.Now().UTC().UnixMilli()
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO ext_cpa_schema_migrations (version, checksum, applied_at_ms) VALUES (?, ?, ?)`,
			ExtCPAWave3MigrationVersion,
			ExtCPAWave3MigrationChecksum,
			nowMS,
		); err != nil {
			return fmt.Errorf("record ext_cpa wave3 migration version: %w", err)
		}
	}

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("migrate ext_cpa wave3 commit: %w", err)
	}
	committed = true
	return nil
}

// IsExtCPAWave3SchemaReady verifies that all Wave 3 tables exist, the version 3
// migration marker matches ExtCPAWave3MigrationChecksum, and every table's column
// definitions match the frozen Wave 3 schema. Returns (false, nil) when Wave 3
// has not been applied yet, and (false, ErrExtCPASchemaMismatch) when checksum
// or schema definitions diverge.
func IsExtCPAWave3SchemaReady(ctx context.Context, db *sql.DB) (bool, error) {
	if db == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// Check migrations table and version 3 marker first.
	var hasMigrations int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'ext_cpa_schema_migrations'`,
	).Scan(&hasMigrations); err != nil {
		return false, err
	}

	placeholders := make([]string, len(ExtCPARequiredWave3Tables))
	args := make([]any, len(ExtCPARequiredWave3Tables))
	for i, name := range ExtCPARequiredWave3Tables {
		placeholders[i] = "?"
		args[i] = name
	}
	var tableCount int
	query := fmt.Sprintf(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN (%s)`,
		strings.Join(placeholders, ","),
	)
	if err := db.QueryRowContext(ctx, query, args...).Scan(&tableCount); err != nil {
		return false, err
	}

	if hasMigrations > 0 {
		var checksum string
		scanErr := db.QueryRowContext(ctx,
			`SELECT checksum FROM ext_cpa_schema_migrations WHERE version = ?`,
			ExtCPAWave3MigrationVersion,
		).Scan(&checksum)
		if scanErr == nil {
			if checksum != ExtCPAWave3MigrationChecksum {
				return false, fmt.Errorf("%w: version %d checksum %q != %q",
					ErrExtCPASchemaMismatch, ExtCPAWave3MigrationVersion, checksum, ExtCPAWave3MigrationChecksum)
			}
			if tableCount != len(ExtCPARequiredWave3Tables) {
				return false, fmt.Errorf("%w: version %d recorded but only %d/%d tables exist",
					ErrExtCPASchemaMismatch, ExtCPAWave3MigrationVersion, tableCount, len(ExtCPARequiredWave3Tables))
			}
			if err := verifyExtCPAWave3ColumnsOnQueryer(ctx, db); err != nil {
				return false, err
			}
			return true, nil
		}
		if !errors.Is(scanErr, sql.ErrNoRows) {
			return false, scanErr
		}
	}

	// If any Wave 3 table exists without the version 3 marker, reject as schema mismatch.
	if tableCount > 0 {
		return false, fmt.Errorf("%w: %d wave3 tables exist without version %d marker",
			ErrExtCPASchemaMismatch, tableCount, ExtCPAWave3MigrationVersion)
	}
	return false, nil
}

// VerifyExtCPAWave3Schema asserts that Wave 3 is fully applied and matches both
// the frozen checksum and exact column definitions.
func VerifyExtCPAWave3Schema(ctx context.Context, db *sql.DB) error {
	ready, err := IsExtCPAWave3SchemaReady(ctx, db)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("%w: version %d not applied", ErrExtCPASchemaMismatch, ExtCPAWave3MigrationVersion)
	}
	return nil
}

type tableInfoQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func verifyExtCPAWave3ColumnsOnQueryer(ctx context.Context, q tableInfoQueryer) error {
	for _, table := range ExtCPARequiredWave3Tables {
		expected := expectedExtCPAWave3Columns[table]
		rows, err := q.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
		if err != nil {
			return fmt.Errorf("verify wave3 schema table_info(%s): %w", table, err)
		}
		var actual []expectedColumnSpec
		for rows.Next() {
			var (
				cid       int
				name      string
				colType   string
				notNull   int
				dfltValue sql.NullString
				pk        int
			)
			if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); scanErr != nil {
				_ = rows.Close()
				return fmt.Errorf("scan wave3 schema table_info(%s): %w", table, scanErr)
			}
			actual = append(actual, expectedColumnSpec{
				name:    name,
				colType: strings.ToUpper(strings.TrimSpace(colType)),
				notNull: notNull,
				pk:      pk,
			})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate wave3 schema table_info(%s): %w", table, err)
		}
		_ = rows.Close()

		if len(actual) != len(expected) {
			return fmt.Errorf("%w: table %s has %d columns, want %d",
				ErrExtCPASchemaMismatch, table, len(actual), len(expected))
		}
		for i, exp := range expected {
			got := actual[i]
			if got.name != exp.name || got.colType != exp.colType || got.notNull != exp.notNull || got.pk != exp.pk {
				return fmt.Errorf("%w: table %s column %d mismatch: got (%s %s notnull=%d pk=%d), want (%s %s notnull=%d pk=%d)",
					ErrExtCPASchemaMismatch, table, i,
					got.name, got.colType, got.notNull, got.pk,
					exp.name, exp.colType, exp.notNull, exp.pk)
			}
		}
	}
	return nil
}
