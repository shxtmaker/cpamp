package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	_ "modernc.org/sqlite"
)

func TestMigrateExtCPAWave3AndTrialHoldWriteFreeze(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Under startup write freeze / Trial Hold, Wave 3 must skip DDL cleanly.
	middleware.EngageProcessStartupWriteFreeze()
	defer middleware.ReleaseProcessStartupWriteFreeze()

	if err := MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3 under write freeze returned error: %v", err)
	}
	ready, err := IsExtCPAWave3SchemaReady(context.Background(), db)
	if err != nil {
		t.Fatalf("IsExtCPAWave3SchemaReady under write freeze returned error: %v", err)
	}
	if ready {
		t.Fatal("expected IsExtCPAWave3SchemaReady=false while write freeze prevented table creation")
	}

	// Trial Hold alone must also skip Wave 3 DDL.
	middleware.ReleaseProcessStartupWriteFreeze()
	middleware.EngageProcessTrialHold()
	defer middleware.ReleaseProcessTrialHold()
	if err := MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3 under trial hold returned error: %v", err)
	}
	if ready, err := IsExtCPAWave3SchemaReady(context.Background(), db); err != nil || ready {
		t.Fatalf("expected (false, nil) under trial hold, got (%v, %v)", ready, err)
	}

	// Release Trial Hold and run Wave 1 -> 2 -> 3 idempotently.
	middleware.ReleaseProcessTrialHold()
	if err := MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1 failed: %v", err)
	}
	if err := MigrateExtCPAWave2(db); err != nil {
		t.Fatalf("MigrateExtCPAWave2 failed: %v", err)
	}
	if err := MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3 failed: %v", err)
	}
	if err := MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("second idempotent MigrateExtCPAWave3 failed: %v", err)
	}

	ready, err = IsExtCPAWave3SchemaReady(context.Background(), db)
	if err != nil || !ready {
		t.Fatalf("expected IsExtCPAWave3SchemaReady=(true, nil), got (%v, %v)", ready, err)
	}
	if err := VerifyExtCPAWave3Schema(context.Background(), db); err != nil {
		t.Fatalf("VerifyExtCPAWave3Schema failed: %v", err)
	}

	// Verify exact 3 migration rows exist with immutable checksums.
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ext_cpa_schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if count != 3 {
		t.Fatalf("ext_cpa_schema_migrations count = %d, want 3", count)
	}

	// Verify ext_cpa_evidence_heads supports last_sample_id & consumed_sample_id
	// for timestamp-less direct subscription sources.
	_, err = db.Exec(`INSERT INTO ext_cpa_evidence_heads (
		installation_id, connection_id, connection_epoch, server_id, boot_id, source,
		target_kind, target_id, binding_rev, scope_key, constraint_id, model_scope, slot_id,
		config_rev, observed_ms, consumed_ms, last_sample_id, consumed_sample_id, streak, reset_at_ms
	) VALUES (
		'i1', 'c1', 1, 'srv1', 'boot1', 'direct_sub',
		'provider', 'p1', 'rev1', '__global__', 'c1', '*', 'slot1',
		1, 0, 0, 'sample-abc', 'sample-abc', 1, 0
	)`)
	if err != nil {
		t.Fatalf("insert timestamp-less sample_id evidence head failed: %v", err)
	}
	// Verify CHECK (consumed_ms <= observed_ms).
	if _, err := db.Exec(`INSERT INTO ext_cpa_evidence_heads (
		installation_id, connection_id, connection_epoch, server_id, boot_id, source,
		target_kind, target_id, binding_rev, scope_key, constraint_id, model_scope, slot_id,
		config_rev, observed_ms, consumed_ms, last_sample_id, consumed_sample_id, streak, reset_at_ms
	) VALUES (
		'i1', 'c1', 1, 'srv1', 'boot1', 'direct_sub',
		'provider', 'p1', 'rev1', '__global__', 'c2', '*', 'slot2',
		1, 100, 200, '', '', 0, 0
	)`); err == nil {
		t.Fatal("expected consumed_ms > observed_ms CHECK failure")
	}

	// Verify ext_cpa_delivery_guards CHECK constraint on held claim_token / claim_until_ms.
	if _, err := db.Exec(`INSERT INTO ext_cpa_delivery_guards (
		server_id, boot_id, slot_id, writer_epoch, revision,
		installation_id, connection_id, connection_epoch, control_rev,
		policy_kind, policy_rev, scope_key, expected_slot_rev,
		input_kind, input_id, input_binding_rev,
		guard_state, claim_token, claim_until_ms, last_code
	) VALUES (
		'srv1', 'boot1', 'slot1', 1, 1,
		'i1', 'c1', 1, 1,
		'quota', 1, '__global__', NULL,
		'provider', 'p1', 'rev1',
		'held', NULL, NULL, ''
	)`); err == nil {
		t.Fatal("expected held guard without claim_token/claim_until_ms to fail CHECK constraint")
	}
}

func TestMigrateExtCPAWave3RejectsChecksumAndSchemaMismatch(t *testing.T) {
	ctx := context.Background()

	// Case 1: Checksum mismatch must fail closed without overwriting the row.
	t.Run("checksum_mismatch", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		defer func() { _ = db.Close() }()
		if err := MigrateExtCPAWave1(db); err != nil {
			t.Fatal(err)
		}
		if err := MigrateExtCPAWave2(db); err != nil {
			t.Fatal(err)
		}
		if err := MigrateExtCPAWave3(db); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE ext_cpa_schema_migrations SET checksum = 'tampered_checksum' WHERE version = 3`); err != nil {
			t.Fatal(err)
		}
		if err := MigrateExtCPAWave3(db); !errors.Is(err, ErrExtCPASchemaMismatch) {
			t.Fatalf("MigrateExtCPAWave3 with tampered checksum = %v, want ErrExtCPASchemaMismatch", err)
		}
		if ready, err := IsExtCPAWave3SchemaReady(ctx, db); ready || !errors.Is(err, ErrExtCPASchemaMismatch) {
			t.Fatalf("IsExtCPAWave3SchemaReady = (%v, %v), want (false, ErrExtCPASchemaMismatch)", ready, err)
		}
		var checksum string
		if err := db.QueryRow(`SELECT checksum FROM ext_cpa_schema_migrations WHERE version = 3`).Scan(&checksum); err != nil {
			t.Fatal(err)
		}
		if checksum != "tampered_checksum" {
			t.Fatalf("migration must not overwrite mismatched checksum; got %q", checksum)
		}
	})

	// Case 2: Missing/altered column must fail schema verification.
	t.Run("column_mismatch", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		defer func() { _ = db.Close() }()
		if err := MigrateExtCPAWave1(db); err != nil {
			t.Fatal(err)
		}
		if err := MigrateExtCPAWave2(db); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE ext_cpa_fence_ops (op_id TEXT PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO ext_cpa_schema_migrations (version, checksum, applied_at_ms) VALUES (3, ?, 12345)`, ExtCPAWave3MigrationChecksum); err != nil {
			t.Fatal(err)
		}
		if err := VerifyExtCPAWave3Schema(ctx, db); !errors.Is(err, ErrExtCPASchemaMismatch) {
			t.Fatalf("VerifyExtCPAWave3Schema with wrong table shape = %v, want ErrExtCPASchemaMismatch", err)
		}
	})

	// Case 3: Table exists without version 3 marker must fail schema verification.
	t.Run("missing_marker", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		defer func() { _ = db.Close() }()
		if err := MigrateExtCPAWave1(db); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(createExtCPAFenceOpsTable); err != nil {
			t.Fatal(err)
		}
		if ready, err := IsExtCPAWave3SchemaReady(ctx, db); ready || !errors.Is(err, ErrExtCPASchemaMismatch) {
			t.Fatalf("IsExtCPAWave3SchemaReady with orphan table = (%v, %v), want (false, ErrExtCPASchemaMismatch)", ready, err)
		}
	})
}
