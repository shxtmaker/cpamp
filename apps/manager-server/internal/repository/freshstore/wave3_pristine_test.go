package freshstore

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	_ "modernc.org/sqlite"
)

func openPristineMigratedDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(db); err != nil {
		t.Fatalf("sqlite.Migrate: %v", err)
	}
	return db
}

func TestValidatePristineAcceptsExactThreeWaveMigrationsAndEmptyWave3Tables(t *testing.T) {
	ctx := context.Background()
	db := openPristineMigratedDB(t)
	if err := ValidatePristine(ctx, db); err != nil {
		t.Fatalf("ValidatePristine on freshly migrated DB failed: %v", err)
	}
}

func TestValidatePristineRejectsWave3DriftAndNonEmptyTables(t *testing.T) {
	ctx := context.Background()

	t.Run("missing_wave3_marker", func(t *testing.T) {
		db := openPristineMigratedDB(t)
		if _, err := db.Exec(`DELETE FROM ext_cpa_schema_migrations WHERE version = 3`); err != nil {
			t.Fatal(err)
		}
		if err := ValidatePristine(ctx, db); !errors.Is(err, ErrNotFresh) {
			t.Fatalf("expected ErrNotFresh when version 3 marker missing, got %v", err)
		}
	})

	t.Run("wrong_wave3_checksum", func(t *testing.T) {
		db := openPristineMigratedDB(t)
		if _, err := db.Exec(`UPDATE ext_cpa_schema_migrations SET checksum = 'wrong' WHERE version = 3`); err != nil {
			t.Fatal(err)
		}
		if err := ValidatePristine(ctx, db); !errors.Is(err, ErrNotFresh) {
			t.Fatalf("expected ErrNotFresh for wrong version 3 checksum, got %v", err)
		}
	})

	t.Run("extra_migration_row", func(t *testing.T) {
		db := openPristineMigratedDB(t)
		if _, err := db.Exec(`INSERT INTO ext_cpa_schema_migrations (version, checksum, applied_at_ms) VALUES (4, 'extra', 1000)`); err != nil {
			t.Fatal(err)
		}
		if err := ValidatePristine(ctx, db); !errors.Is(err, ErrNotFresh) {
			t.Fatalf("expected ErrNotFresh for extra migration row, got %v", err)
		}
	})

	t.Run("non_empty_fence_ops", func(t *testing.T) {
		db := openPristineMigratedDB(t)
		_, err := db.Exec(`INSERT INTO ext_cpa_fence_ops (
			op_id, installation_id, connection_id, connection_epoch, server_id, boot_id,
			writer_id, fence_through, control_rev, source, target_kind, target_id,
			revoke_all, state, updated_at_ms, last_code
		) VALUES (
			'op-1', 'i1', 'c1', 1, 's1', 'b1', 'w1', 1, 1, 'deepseek', 'provider', 'p1', 0, 'pending', 1000, ''
		)`)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidatePristine(ctx, db); !errors.Is(err, ErrNotFresh) {
			t.Fatalf("expected ErrNotFresh when ext_cpa_fence_ops is non-empty, got %v", err)
		}
	})

	t.Run("non_empty_evidence_heads", func(t *testing.T) {
		db := openPristineMigratedDB(t)
		_, err := db.Exec(`INSERT INTO ext_cpa_evidence_heads (
			installation_id, connection_id, connection_epoch, server_id, boot_id, source,
			target_kind, target_id, binding_rev, scope_key, constraint_id, model_scope, slot_id,
			config_rev, observed_ms, consumed_ms, last_sample_id, consumed_sample_id, streak, reset_at_ms
		) VALUES (
			'i1', 'c1', 1, 's1', 'b1', 'deepseek', 'provider', 'p1', 'r1', '__global__', 'c1', '*', 'slot1',
			1, 100, 0, 's1', '', 1, 0
		)`)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidatePristine(ctx, db); !errors.Is(err, ErrNotFresh) {
			t.Fatalf("expected ErrNotFresh when ext_cpa_evidence_heads is non-empty, got %v", err)
		}
	})

	t.Run("non_empty_delivery_guards", func(t *testing.T) {
		db := openPristineMigratedDB(t)
		_, err := db.Exec(`INSERT INTO ext_cpa_delivery_guards (
			server_id, boot_id, slot_id, writer_epoch, revision,
			installation_id, connection_id, connection_epoch, control_rev,
			policy_kind, policy_rev, scope_key, expected_slot_rev,
			input_kind, input_id, input_binding_rev,
			guard_state, claim_token, claim_until_ms, last_code
		) VALUES (
			's1', 'b1', 'slot1', 1, 1,
			'i1', 'c1', 1, 1,
			'quota', 1, '__global__', NULL,
			'provider', 'p1', 'r1',
			'ready', NULL, NULL, ''
		)`)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidatePristine(ctx, db); !errors.Is(err, ErrNotFresh) {
			t.Fatalf("expected ErrNotFresh when ext_cpa_delivery_guards is non-empty, got %v", err)
		}
	})
}
