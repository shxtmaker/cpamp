package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/collector"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/config"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/domain/bootstrap"
	extcodexctrl "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/controller/extcodex"
	extoauthctrl "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/controller/extoauth"
	extquotactrl "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/controller/extquota"
	extroutingctrl "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/controller/extrouting"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	extcodexrepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extcodex"
	extquotarepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/upgradeoperation"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/security"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexactivation"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexprobe"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpa"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/extrouting"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/freshkeyapply"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
	subadapters "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota/adapters"
)

// extSchemaLifecycle serializes Wave 1/2/3 migration, repository readiness cache
// reset, and fence state restoration after Trial Hold / startup write freeze exits.
// On checksum or schema mismatch it stays read-only and never starts polling.
type extSchemaLifecycle struct {
	mu                     sync.Mutex
	db                     *sql.DB
	quotaRepo              *extquotarepo.Repository
	onFenceRestore         func(ctx context.Context) error
	onStartupIntegrityHook func(ctx context.Context)
	ready                  bool
	lastErr                error
}

func (l *extSchemaLifecycle) EnsureReady(ctx context.Context) (bool, error) {
	if l == nil || l.db == nil {
		return false, nil
	}
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ready {
		return true, nil
	}
	if errors.Is(l.lastErr, sqliterepo.ErrExtCPASchemaMismatch) {
		return false, l.lastErr
	}

	// Probe Wave 3 first so an existing checksum/column mismatch fails closed
	// before executing any DDL statements.
	w3Ready, w3Err := sqliterepo.IsExtCPAWave3SchemaReady(ctx, l.db)
	if w3Err != nil {
		l.lastErr = w3Err
		log.Printf("ext_cpa: schema verification failed, keeping extensions read-only: %v", w3Err)
		return false, w3Err
	}

	w1Ready, w1Err := sqliterepo.IsExtCPASchemaReady(ctx, l.db)
	if w1Err != nil {
		l.lastErr = w1Err
		log.Printf("ext_cpa: wave1 schema check failed, keeping extensions read-only: %v", w1Err)
		return false, w1Err
	}
	w2Ready, w2Err := sqliterepo.IsExtCPAWave2SchemaReady(ctx, l.db)
	if w2Err != nil {
		l.lastErr = w2Err
		log.Printf("ext_cpa: wave2 schema check failed, keeping extensions read-only: %v", w2Err)
		return false, w2Err
	}

	if !w1Ready {
		if err := sqliterepo.MigrateExtCPAWave1(l.db); err != nil {
			l.lastErr = err
			log.Printf("ext_cpa: wave1 migration failed, keeping extensions read-only: %v", err)
			return false, err
		}
	}
	if !w2Ready {
		if err := sqliterepo.MigrateExtCPAWave2(l.db); err != nil {
			l.lastErr = err
			log.Printf("ext_cpa: wave2 migration failed, keeping extensions read-only: %v", err)
			return false, err
		}
	}
	if !w3Ready {
		if err := sqliterepo.MigrateExtCPAWave3(l.db); err != nil {
			l.lastErr = err
			log.Printf("ext_cpa: wave3 migration failed, keeping extensions read-only: %v", err)
			return false, err
		}
	}

	// Reset cached readiness flags after serial migrations finish.
	if l.quotaRepo != nil {
		l.quotaRepo.ResetSchemaReadyCache()
	}

	// Restore persisted fence state BEFORE any polling or outbox delivery starts.
	if l.onFenceRestore != nil {
		if err := l.onFenceRestore(ctx); err != nil {
			l.lastErr = err
			log.Printf("ext_cpa: fence state restore failed, keeping extensions read-only: %v", err)
			return false, err
		}
	}

	// Run startup custom-bundle integrity self-check before starting background workers.
	if l.onStartupIntegrityHook != nil {
		l.onStartupIntegrityHook(ctx)
	}

	l.lastErr = nil
	l.ready = true
	return true, nil
}

func (l *extSchemaLifecycle) LastError() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastErr
}

// extensionServices 封装 Wave 1/2/3 扩展后台服务集合，统一由 fresh 与 upgrade 服务器管理启停生命周期。
type extensionServices struct {
	mu         sync.Mutex
	started    bool
	lifecycle  *extSchemaLifecycle
	quota      *providerquota.Service
	activation *codexactivation.Service
	probe      *codexprobe.Service
}

func (s *extensionServices) Start(ctx context.Context) {
	if s == nil || ctx == nil {
		return
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	// Never run DDL/backfill/cleanup or start polling during Trial Hold or startup write freeze.
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return
	}
	if s.lifecycle != nil {
		ready, err := s.lifecycle.EnsureReady(ctx)
		if err != nil || !ready {
			return
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return
	}
	s.started = true
	if s.quota != nil {
		s.quota.Start(ctx)
	}
	if s.activation != nil {
		s.activation.Start(ctx)
	}
	if s.probe != nil {
		s.probe.Start(ctx)
	}
}

func (s *extensionServices) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	wasStarted := s.started
	s.started = false
	s.mu.Unlock()
	if !wasStarted {
		return
	}
	if s.probe != nil {
		s.probe.Stop()
	}
	if s.activation != nil {
		s.activation.Stop()
	}
	if s.quota != nil {
		s.quota.Stop()
	}
}

func restoreLocalFencesFromDB(ctx context.Context, authority cpaext.GatewayExtensionAuthority, quotaRepo *extquotarepo.Repository, outbox *providerquota.LeaseOutboxWorker) error {
	if authority == nil || quotaRepo == nil || outbox == nil {
		return nil
	}
	snap, err := authority.Snapshot(ctx)
	if err != nil || strings.TrimSpace(snap.ServerID) == "" || strings.TrimSpace(snap.BootID) == "" {
		// Without verified current (server_id, boot_id), do not apply historical fence ops
		// from unrelated connections/boots; LeaseOutboxWorker.ReconcileFenceOps runs before
		// polling/dispatch once authority is reachable.
		return nil
	}
	ops, err := quotaRepo.ListFenceOps(ctx, snap.ServerID, snap.BootID, []string{
		extquotarepo.FenceOpStatePending,
		extquotarepo.FenceOpStateUnknown,
	})
	if err != nil {
		return err
	}
	for _, op := range ops {
		if snap.InstallationID != "" && op.InstallationID != "" && op.InstallationID != snap.InstallationID {
			continue
		}
		if snap.ConnectionID != "" && op.ConnectionID != "" && op.ConnectionID != snap.ConnectionID {
			continue
		}
		if snap.ConnectionEpoch > 0 && op.ConnectionEpoch != snap.ConnectionEpoch {
			continue
		}
		if op.RevokeAll {
			outbox.FenceScopeLocal("", "", "")
			continue
		}
		outbox.FenceScopeLocal(op.Source, op.TargetKind, op.TargetID)
	}
	return nil
}

func checkAllExtCPASchemasReady(ctx context.Context, db *sql.DB) (bool, error) {
	w1, err := sqliterepo.IsExtCPASchemaReady(ctx, db)
	if err != nil || !w1 {
		return false, err
	}
	w2, err := sqliterepo.IsExtCPAWave2SchemaReady(ctx, db)
	if err != nil || !w2 {
		return false, err
	}
	return sqliterepo.IsExtCPAWave3SchemaReady(ctx, db)
}

func newCachedServerIDResolver(authority cpaext.GatewayExtensionAuthority) func() string {
	var (
		mu          sync.Mutex
		cachedID    string
		lastAttempt time.Time
	)
	return func() string {
		mu.Lock()
		if cachedID != "" && time.Since(lastAttempt) < 30*time.Second {
			id := cachedID
			mu.Unlock()
			return id
		}
		if !lastAttempt.IsZero() && time.Since(lastAttempt) < 5*time.Second {
			id := cachedID
			mu.Unlock()
			return id
		}
		lastAttempt = time.Now()
		mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		snap, err := authority.Snapshot(ctx)
		if err == nil && strings.TrimSpace(snap.ServerID) != "" {
			mu.Lock()
			cachedID = strings.TrimSpace(snap.ServerID)
			mu.Unlock()
			return cachedID
		}
		mu.Lock()
		defer mu.Unlock()
		return cachedID
	}
}

func buildExtensionRouter(
	db *sql.DB,
	cfg config.Config,
	writerID string,
	authority cpaext.GatewayExtensionAuthority,
	quotaWriter codexactivation.QuotaSnapshotWriter,
	collectorMgr *collector.Manager,
) (*extmount.Router, *extensionServices) {
	if db == nil || authority == nil {
		return &extmount.Router{}, nil
	}
	quotaRepo := extquotarepo.New(db)
	var vault *providerquota.SecretVault
	if key, err := security.LoadExistingDataKey(cfg.DataKey, cfg.DataKeyPath); err == nil && len(key) > 0 {
		if v, errVault := providerquota.NewSecretVault(quotaRepo, key); errVault == nil {
			vault = v
		}
	}
	subadapters.RegisterAll(authority)
	quotaSvc := providerquota.NewService(authority, quotaRepo, vault, providerquota.ServiceOptions{
		WriterID: writerID,
	})
	quotaHandler := extquotactrl.NewHandler(authority, quotaRepo, quotaSvc)
	routingSvc := extrouting.New(authority, extrouting.Options{
		DB: db,
	})
	routingHandler := extroutingctrl.NewHandler(routingSvc)

	codexRepo := extcodexrepo.New(db)
	activationSvc := codexactivation.New(codexactivation.Config{
		Authority:   authority,
		Store:       codexRepo,
		QuotaWriter: quotaWriter,
	})
	probeSvc := codexprobe.New(authority, codexRepo, quotaSvc.Outbox(), codexprobe.Options{
		SlotReader: quotaRepo,
	})
	codexHandler := extcodexctrl.NewHandler(authority, activationSvc, probeSvc)
	oauthHandler := extoauthctrl.NewHandler(authority)

	if collectorMgr != nil {
		collectorMgr.SetObservationSink(codexRepo)
		collectorMgr.SetPassiveObservationHandler(probeSvc.OnPassiveObservation)
		collectorMgr.SetObservationServerIDResolver(newCachedServerIDResolver(authority))
	}

	lifecycle := &extSchemaLifecycle{
		db:        db,
		quotaRepo: quotaRepo,
		onFenceRestore: func(ctx context.Context) error {
			return restoreLocalFencesFromDB(ctx, authority, quotaRepo, quotaSvc.Outbox())
		},
		onStartupIntegrityHook: func(ctx context.Context) {
			checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			snap, err := authority.Snapshot(checkCtx)
			if err != nil {
				return
			}
			if !snap.Writable && (snap.ReadOnlyReason == cpaext.ReasonCustomBundleBinaryMismatch ||
				snap.ReadOnlyReason == cpaext.ReasonCustomBundleCapabilityMissing ||
				snap.ReadOnlyReason == cpaext.ReasonCustomBundleIntegrityUnverified) {
				log.Printf("ext_cpa: startup custom-bundle integrity self-check failed (%s); locking effective write mode to observe read-only", snap.ReadOnlyReason)
			}
		},
	}

	return &extmount.Router{
		QuotaHandler:   quotaHandler,
		RoutingHandler: routingHandler,
		CodexHandler:   codexHandler,
		OAuthHandler:   oauthHandler,
	}, &extensionServices{
		lifecycle:  lifecycle,
		quota:      quotaSvc,
		activation: activationSvc,
		probe:      probeSvc,
	}
}

// resolveExtensionWritePolicy 统一解析 fresh 与 upgrade 入口的全局扩展写入总闸策略：
// CPAMP_EXT_WRITE_MODE=observe|guarded（缺失、空值或非法值一律失败关闭为 observe）
// 与 CPAMP_EXT_ENABLED_ACTIONS（默认空集合，仅允许 {quota_auto, probe_auto, auto_recover, group_write}）。
func resolveExtensionWritePolicy(cfg config.Config) cpaext.WritePolicy {
	modeRaw := strings.TrimSpace(cfg.ExtWriteMode)
	if modeRaw == "" {
		modeRaw = os.Getenv(cpaext.EnvExtWriteMode)
	}
	actionsRaw := strings.TrimSpace(cfg.ExtEnabledActions)
	if actionsRaw == "" {
		actionsRaw = os.Getenv(cpaext.EnvExtEnabledActions)
	}
	return cpaext.ParseWritePolicy(modeRaw, actionsRaw)
}

// buildCustomBundleIntegrityChecker constructs the live startup/runtime
// integrity checker shared by Fresh and Upgrade managed entrypoints.
func buildCustomBundleIntegrityChecker(
	runtimeStatus func(ctx context.Context) (model.RuntimeObservedStatus, error),
) cpaext.BundleIntegrityChecker {
	return func(ctx context.Context, posture cpaext.PostureState, caps cpaext.CapabilitiesDTO, supported bool) cpaext.BundleIntegrityCheckResult {
		return cpaext.EvaluateBundleIntegrity(ctx, cpaext.BundleIntegrityInput{
			Mode:            posture.Mode,
			EnvBundleFlavor: os.Getenv(cpaext.EnvBundleFlavor),
			ManifestPath:    os.Getenv(cpaext.EnvCPAArtifactManifest),
			RuntimeStatus:   runtimeStatus,
			Supported:       supported,
			Caps:            caps,
		})
	}
}

func (a *freshApplication) initExtensions(db *sql.DB, cfg config.Config) {
	if a == nil || db == nil {
		return
	}
	writePolicy := resolveExtensionWritePolicy(cfg)
	authority := cpaext.NewAuthority(cpaext.AuthorityConfig{
		WritePolicy:              writePolicy,
		RequireConfirmedSnapshot: true,
		SchemaReadyCheck: func(ctx context.Context) (bool, error) {
			return checkAllExtCPASchemasReady(ctx, db)
		},
		BundleIntegrityCheck: buildCustomBundleIntegrityChecker(func(checkCtx context.Context) (model.RuntimeObservedStatus, error) {
			if a == nil || a.runtime == nil {
				return model.RuntimeObservedStatus{}, errors.New("fresh embedded runtime client is unavailable")
			}
			return a.runtime.Status(checkCtx)
		}),
		ResolvePosture: func(ctx context.Context) (cpaext.PostureState, error) {
			rec, err := a.store.Load(ctx)
			if err != nil {
				return cpaext.PostureState{}, err
			}
			op := rec.Operation
			state := cpaext.PostureState{
				InstallationID:  op.Identity.InstallationID,
				ConnectionID:    string(op.Identity.OperationID),
				ConnectionEpoch: op.Strategy.TargetGeneration,
				ProductComplete: op.ProductComplete,
			}
			switch {
			case isCommittedExternalStrategy(op.Strategy):
				state.Mode = cpaext.ModeExternal
				state.ExternalGate = a.runExternalSavedCredentialCall
				state.ExternalEpochInLockFn = func(callCtx context.Context) (uint64, error) {
					latest, loadErr := a.store.Load(callCtx)
					if loadErr != nil {
						return 0, fmt.Errorf("read live fresh external connection epoch: %w", loadErr)
					}
					if !isCommittedExternalStrategy(latest.Operation.Strategy) {
						return 0, cpaext.ErrAuthorityNotConfigured
					}
					return latest.Operation.Strategy.TargetGeneration, nil
				}
			case !a.cfg.IsLinuxUserExternal() && freshkeyapply.ManagerOwnedStrategy(op.Strategy):
				state.Mode = cpaext.ModeManaged
				if a.managedSource != nil {
					install, srcErr := a.managedSource(ctx)
					if srcErr != nil {
						return cpaext.PostureState{}, srcErr
					}
					state.ManagedBaseURL = install.BaseURL
					state.ManagedManagementKey = install.ManagementKey
				}
			default:
				state.Mode = cpaext.ModeUnknown
			}
			return state, nil
		},
	})
	writerID := "cpamp-fresh"
	if rec, err := a.store.Load(context.Background()); err == nil && strings.TrimSpace(rec.Operation.Identity.InstallationID) != "" {
		writerID = "cpamp-" + strings.TrimSpace(rec.Operation.Identity.InstallationID)
	}
	var quotaWriter codexactivation.QuotaSnapshotWriter
	var collectorMgr *collector.Manager
	if a.legacyApp != nil {
		if a.legacyApp.QuotaSnapshotService != nil {
			quotaWriter = a.legacyApp.QuotaSnapshotService
		}
		collectorMgr = a.legacyApp.Collector
	}
	a.extRouter, a.extServices = buildExtensionRouter(db, cfg, writerID, authority, quotaWriter, collectorMgr)
	if a.extServices != nil && a.closeCtx != nil {
		a.extServices.Start(a.closeCtx)
	}
}

func (a *freshApplication) serveExtensions(w http.ResponseWriter, r *http.Request, op bootstrap.FreshOperation, subpath string) {
	rt := a.extRouter
	if rt == nil {
		rt = &extmount.Router{}
	}
	rt.ServeSubpath(w, r, subpath, op.ProductComplete)
}

func (u *upgradeCanonicalServer) initExtensions(ctx context.Context, cfg config.Config) {
	if u == nil || u.db == nil || u.db.SQLDB() == nil {
		return
	}
	sqlDB := u.db.SQLDB()
	var externalGateMu sync.Mutex
	externalGate := func(ctx context.Context, call func(requestCtx context.Context, target cpa.ExternalSavedCredentialTarget) error) error {
		externalGateMu.Lock()
		defer externalGateMu.Unlock()
		install, credDigest, err := u.precheckExternalCredential(ctx)
		if err != nil {
			return err
		}
		var observedOuterErr error
		callCtx := cpa.WithExternalHeaderObserver(ctx, func(statusCode int, _ bool) {
			if statusCode == http.StatusUnauthorized {
				observedOuterErr = cpa.ErrManagementRejected
				u.recordExternalAuthFailureIfMatching(ctx, install, credDigest, cpa.ErrManagementRejected)
			} else if statusCode == http.StatusForbidden {
				observedOuterErr = cpa.ErrManagementClientForbidden
				u.recordExternalAuthFailureIfMatching(ctx, install, credDigest, cpa.ErrManagementClientForbidden)
			}
		})
		err = call(callCtx, cpa.ExternalSavedCredentialTarget{
			BaseURL:       install.BaseURL,
			ManagementKey: install.ManagementKey,
		})
		if err != nil {
			if errors.Is(err, cpa.ErrManagementRejected) || errors.Is(err, cpa.ErrManagementClientForbidden) {
				u.recordExternalAuthFailureIfMatching(ctx, install, credDigest, err)
			}
			return err
		}
		return observedOuterErr
	}

	writePolicy := resolveExtensionWritePolicy(cfg)
	authority := cpaext.NewAuthority(cpaext.AuthorityConfig{
		WritePolicy:              writePolicy,
		RequireConfirmedSnapshot: true,
		SchemaReadyCheck: func(ctx context.Context) (bool, error) {
			return checkAllExtCPASchemasReady(ctx, sqlDB)
		},
		BundleIntegrityCheck: buildCustomBundleIntegrityChecker(func(checkCtx context.Context) (model.RuntimeObservedStatus, error) {
			if u == nil || u.runtime == nil {
				return model.RuntimeObservedStatus{}, errors.New("upgrade embedded runtime client is unavailable")
			}
			return u.runtime.Status(checkCtx)
		}),
		ResolvePosture: func(ctx context.Context) (cpaext.PostureState, error) {
			op, err := u.loadCurrentOp(ctx)
			if err != nil {
				return cpaext.PostureState{}, err
			}
			state := cpaext.PostureState{
				InstallationID:  u.sourceFingerprint,
				ConnectionID:    "upgrade-" + u.targetMode,
				ConnectionEpoch: uint64(op.Revision),
				ProductComplete: op.Stage == model.UpgradeStageComplete,
			}
			switch u.targetMode {
			case model.UpgradeTargetExternal:
				state.Mode = cpaext.ModeExternal
				state.ExternalGate = externalGate
				// 外部连接模式下必须与 ExternalEpochInLockFn 严格同源（install.Checkpoint），
				// 绝不暴露不同语义的 op.Revision；若外部凭据预检失败则直接返回错误 fail-closed。
				install, _, preErr := u.precheckExternalCredential(ctx)
				if preErr != nil {
					return cpaext.PostureState{}, fmt.Errorf("read upgrade external connection epoch: %w", preErr)
				}
				state.ConnectionEpoch = install.Checkpoint
				state.ExternalEpochInLockFn = func(callCtx context.Context) (uint64, error) {
					liveInstall, _, liveErr := u.precheckExternalCredential(callCtx)
					if liveErr != nil {
						return 0, fmt.Errorf("read live upgrade external connection epoch: %w", liveErr)
					}
					return liveInstall.Checkpoint, nil
				}
			case model.UpgradeTargetManaged:
				if cfg.IsLinuxUserExternal() {
					state.Mode = cpaext.ModeUnknown
					return state, nil
				}
				state.Mode = cpaext.ModeManaged
				if u.workspace == nil || u.runtime == nil {
					return cpaext.PostureState{}, errors.New("managed upgrade runtime unavailable")
				}
				if _, ev, ok, loadErr := loadVerifiedCompletedUpgradeOperation(ctx, upgradeoperation.New(sqlDB)); loadErr != nil || !ok || ev.TargetMode != model.UpgradeTargetManaged {
					return cpaext.PostureState{}, errors.New("managed upgrade operation unverified")
				}
				rec, secret, loadErr := u.workspace.loadManagedDestination(ctx)
				if loadErr != nil {
					return cpaext.PostureState{}, loadErr
				}
				_, epoch, _, verErr := verifyUpgradeManagedLiveRuntime(ctx, u.runtime, rec)
				if verErr != nil {
					return cpaext.PostureState{}, verErr
				}
				state.ConnectionEpoch = epoch
				state.ManagedBaseURL = rec.BaseURL
				state.ManagedManagementKey = secret
			default:
				state.Mode = cpaext.ModeUnknown
			}
			return state, nil
		},
	})
	writerID := "cpamp-upgrade"
	if strings.TrimSpace(u.sourceFingerprint) != "" {
		writerID = "cpamp-upgrade-" + strings.TrimSpace(u.sourceFingerprint)
	}
	var quotaWriter codexactivation.QuotaSnapshotWriter
	var collectorMgr *collector.Manager
	if u.appCtx != nil {
		if u.appCtx.QuotaSnapshotService != nil {
			quotaWriter = u.appCtx.QuotaSnapshotService
		}
		collectorMgr = u.appCtx.Collector
	}
	u.extRouter, u.extServices = buildExtensionRouter(sqlDB, cfg, writerID, authority, quotaWriter, collectorMgr)
	if u.extServices != nil && ctx != nil {
		svcs := u.extServices
		svcs.Start(ctx)
		u.bgWG.Add(1)
		go func() {
			defer u.bgWG.Done()
			<-ctx.Done()
			svcs.Stop()
		}()
	}
}

func (u *upgradeCanonicalServer) serveExtensions(w http.ResponseWriter, r *http.Request, op model.UpgradeOperation, subpath string) {
	rt := u.extRouter
	if rt == nil {
		rt = &extmount.Router{}
	}
	rt.ServeSubpath(w, r, subpath, op.Stage == model.UpgradeStageComplete)
}
