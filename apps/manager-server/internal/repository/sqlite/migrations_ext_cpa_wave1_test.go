package sqlite

import (
	"context"
	"database/sql"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	_ "modernc.org/sqlite"
)

func TestMigrateExtCPAWave1AndTrialHoldWriteFreeze(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	defer db.Close()

	// Simulate startup write freeze (60s Trial Hold): migration skips creating tables
	// and IsExtCPASchemaReady reports (false, nil) without throwing SQL errors.
	middleware.EngageProcessStartupWriteFreeze()
	defer middleware.ReleaseProcessStartupWriteFreeze()

	if err := MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1 under write freeze returned error: %v", err)
	}
	ready, err := IsExtCPASchemaReady(context.Background(), db)
	if err != nil {
		t.Fatalf("IsExtCPASchemaReady under write freeze returned error: %v", err)
	}
	if ready {
		t.Fatal("expected IsExtCPASchemaReady=false while write freeze prevented table creation")
	}

	// Once write freeze is released, migration creates all Wave 1 tables idempotently.
	middleware.ReleaseProcessStartupWriteFreeze()
	if err := MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1 after release failed: %v", err)
	}
	if err := MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("second idempotent MigrateExtCPAWave1 failed: %v", err)
	}
	ready, err = IsExtCPASchemaReady(context.Background(), db)
	if err != nil {
		t.Fatalf("IsExtCPASchemaReady after migration returned error: %v", err)
	}
	if !ready {
		t.Fatal("expected IsExtCPASchemaReady=true after MigrateExtCPAWave1")
	}
}
