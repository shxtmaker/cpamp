package extcodex

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/sqliteutil"
	_ "modernc.org/sqlite"
)

func TestExtCodexWithImmediateTxPropagatesSQLiteTxActiveAndBlocksAuthorityCalls(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave2(db); err != nil {
		t.Fatalf("MigrateExtCPAWave2: %v", err)
	}

	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-tx", "conn-tx", srv.URL, "secret", 1, srv.Client()).
		WithWritePolicy(cpaext.AllGuardedWritePolicy())
	repo := New(db)

	if err := repo.withImmediateTx(context.Background(), func(txCtx context.Context, _ *sql.Conn) error {
		if !sqliteutil.IsTxActive(txCtx) || !cpaext.IsSQLiteTxActive(txCtx) {
			t.Fatal("extcodex withImmediateTx callback ctx must carry SQLite tx active marker")
		}
		if _, err := auth.Do(txCtx, cpaext.ManagementRequest{Method: http.MethodGet, Path: cpaext.CapabilitiesPath}); !errors.Is(err, cpaext.ErrSQLiteTxActive) {
			t.Fatalf("Authority.Do inside extcodex withImmediateTx = %v, want ErrSQLiteTxActive", err)
		}
		if _, err := auth.DoGuardedWrite(txCtx, cpaext.WriteGuardSpec{
			Action:                  cpaext.ActionProbeAuto,
			ExpectedServerID:        "srv-1",
			ExpectedBootID:          "boot-1",
			ExpectedConnectionEpoch: cpaext.Uint64Ptr(1),
			RequirePersisted:        true,
		}, cpaext.ManagementRequest{Method: http.MethodPost, Path: "/v8/management/extensions/diagnostic-runs"}); !errors.Is(err, cpaext.ErrSQLiteTxActive) {
			t.Fatalf("Authority.DoGuardedWrite inside extcodex withImmediateTx = %v, want ErrSQLiteTxActive", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("extcodex withImmediateTx failed: %v", err)
	}

	if httpHits.Load() != 0 {
		t.Fatalf("Authority calls inside real extcodex SQLite transaction leaked %d HTTP requests, want 0", httpHits.Load())
	}
}
