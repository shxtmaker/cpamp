package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// extensionServices 封装 Wave 1/Wave 2 扩展后台服务集合，统一由 fresh 与 upgrade 服务器管理启停生命周期。
type extensionServices struct {
	quota      *providerquota.Service
	activation *codexactivation.Service
	probe      *codexprobe.Service
}

func (s *extensionServices) Start(ctx context.Context) {
	if s == nil || ctx == nil {
		return
	}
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

	return &extmount.Router{
		QuotaHandler:   quotaHandler,
		RoutingHandler: routingHandler,
		CodexHandler:   codexHandler,
		OAuthHandler:   oauthHandler,
	}, &extensionServices{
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

func (a *freshApplication) initExtensions(db *sql.DB, cfg config.Config) {
	if a == nil || db == nil {
		return
	}
	writePolicy := resolveExtensionWritePolicy(cfg)
	authority := cpaext.NewAuthority(cpaext.AuthorityConfig{
		WritePolicy:              writePolicy,
		RequireConfirmedSnapshot: true,
		SchemaReadyCheck: func(ctx context.Context) (bool, error) {
			w1, err := sqliterepo.IsExtCPASchemaReady(ctx, db)
			if err != nil || !w1 {
				return false, err
			}
			return sqliterepo.IsExtCPAWave2SchemaReady(ctx, db)
		},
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
			w1, err := sqliterepo.IsExtCPASchemaReady(ctx, sqlDB)
			if err != nil || !w1 {
				return false, err
			}
			return sqliterepo.IsExtCPAWave2SchemaReady(ctx, sqlDB)
		},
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
