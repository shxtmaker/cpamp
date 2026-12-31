package extquota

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

func TestWithImmediateTxPropagatesSQLiteTxActiveAndBlocksAuthorityCalls(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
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
	ctx := context.Background()

	if sqliteutil.IsTxActive(ctx) || cpaext.IsSQLiteTxActive(ctx) {
		t.Fatal("base context must not report active SQLite tx")
	}

	if err := repo.withImmediateTx(ctx, func(txCtx context.Context, _ *sql.Conn) error {
		if !sqliteutil.IsTxActive(txCtx) || !cpaext.IsSQLiteTxActive(txCtx) {
			t.Fatal("withImmediateTx callback ctx must carry SQLite tx active marker")
		}
		if _, err := auth.Do(txCtx, cpaext.ManagementRequest{Method: http.MethodGet, Path: cpaext.CapabilitiesPath}); !errors.Is(err, cpaext.ErrSQLiteTxActive) {
			t.Fatalf("Authority.Do inside withImmediateTx = %v, want ErrSQLiteTxActive", err)
		}
		if _, err := auth.DoGuardedWrite(txCtx, cpaext.WriteGuardSpec{
			Action:                  cpaext.ActionQuotaAuto,
			ExpectedServerID:        "srv-1",
			ExpectedBootID:          "boot-1",
			ExpectedConnectionEpoch: cpaext.Uint64Ptr(1),
			RequirePersisted:        true,
		}, cpaext.ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/runtime-overrides/s1"}); !errors.Is(err, cpaext.ErrSQLiteTxActive) {
			t.Fatalf("Authority.DoGuardedWrite inside withImmediateTx = %v, want ErrSQLiteTxActive", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("withImmediateTx failed: %v", err)
	}

	if httpHits.Load() != 0 {
		t.Fatalf("Authority calls inside real SQLite transaction leaked %d HTTP requests, want 0", httpHits.Load())
	}
}
