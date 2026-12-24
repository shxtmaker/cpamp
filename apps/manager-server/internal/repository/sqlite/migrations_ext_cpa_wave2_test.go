package sqlite

import (
	"context"
	"database/sql"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	_ "modernc.org/sqlite"
)

func TestMigrateExtCPAWave2AndTrialHoldWriteFreeze(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	defer db.Close()

	// 模拟 60s Trial Hold 写冻结：跳过建表，且读探测返回 (false, nil) 不报 SQL 500。
	middleware.EngageProcessStartupWriteFreeze()
	defer middleware.ReleaseProcessStartupWriteFreeze()

	if err := MigrateExtCPAWave2(db); err != nil {
		t.Fatalf("MigrateExtCPAWave2 under write freeze returned error: %v", err)
	}
	ready, err := IsExtCPAWave2SchemaReady(context.Background(), db)
	if err != nil {
		t.Fatalf("IsExtCPAWave2SchemaReady under write freeze returned error: %v", err)
	}
	if ready {
		t.Fatal("expected IsExtCPAWave2SchemaReady=false while write freeze prevented table creation")
	}

	// 解除写冻结后应幂等创建全部 Wave 2 表及索引。
	middleware.ReleaseProcessStartupWriteFreeze()
	if err := MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1 after release failed: %v", err)
	}
	if err := MigrateExtCPAWave2(db); err != nil {
		t.Fatalf("MigrateExtCPAWave2 after release failed: %v", err)
	}
	if err := MigrateExtCPAWave2(db); err != nil {
		t.Fatalf("second idempotent MigrateExtCPAWave2 failed: %v", err)
	}
	ready, err = IsExtCPAWave2SchemaReady(context.Background(), db)
	if err != nil {
		t.Fatalf("IsExtCPAWave2SchemaReady after migration returned error: %v", err)
	}
	if !ready {
		t.Fatal("expected IsExtCPAWave2SchemaReady=true after MigrateExtCPAWave2")
	}

	// 验证去重唯一索引：同 server_id + 非空 dedupe_key 禁止重复写入，空/NULL dedupe_key 允许重复记录跳过日志。
	_, err = db.Exec(`INSERT INTO ext_cpa_codex_activation_logs (log_id, server_id, account_id, dedupe_key, status, created_at_ms, updated_at_ms) VALUES ('l1', 'srv1', 'acc1', 'codex|acc1|ws1|5h|2026-12-24T12', 'dispatching', 1000, 1000)`)
	if err != nil {
		t.Fatalf("insert first dedupe claim failed: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ext_cpa_codex_activation_logs (log_id, server_id, account_id, dedupe_key, status, created_at_ms, updated_at_ms) VALUES ('l2', 'srv1', 'acc1', 'codex|acc1|ws1|5h|2026-12-24T12', 'dispatching', 1001, 1001)`); err == nil {
		t.Fatal("expected duplicate non-empty dedupe_key insert to fail unique constraint")
	}
	if _, err := db.Exec(`INSERT INTO ext_cpa_codex_activation_logs (log_id, server_id, account_id, dedupe_key, status, created_at_ms, updated_at_ms) VALUES ('s1', 'srv1', 'acc1', NULL, 'skipped', 1002, 1002), ('s2', 'srv1', 'acc1', NULL, 'skipped', 1003, 1003)`); err != nil {
		t.Fatalf("expected multiple NULL dedupe_key skip logs to succeed, got: %v", err)
	}
}
