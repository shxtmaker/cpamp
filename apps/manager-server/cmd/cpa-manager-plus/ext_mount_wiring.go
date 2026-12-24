package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/config"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/domain/bootstrap"
	extquotactrl "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/controller/extquota"
	extroutingctrl "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/controller/extrouting"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	extquotarepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/upgradeoperation"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/security"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpa"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/extrouting"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/freshkeyapply"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
)

func buildExtensionRouter(
	db *sql.DB,
	cfg config.Config,
	writerID string,
	authority cpaext.GatewayExtensionAuthority,
) (*extmount.Router, *providerquota.Service) {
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
	quotaSvc := providerquota.NewService(authority, quotaRepo, vault, providerquota.ServiceOptions{
		WriterID: writerID,
	})
	quotaHandler := extquotactrl.NewHandler(authority, quotaRepo, quotaSvc)
	routingSvc := extrouting.New(authority, extrouting.Options{
		DB: db,
	})
	routingHandler := extroutingctrl.NewHandler(routingSvc)
	return &extmount.Router{
		QuotaHandler:   quotaHandler,
		RoutingHandler: routingHandler,
	}, quotaSvc
}

func (a *freshApplication) initExtensions(db *sql.DB, cfg config.Config) {
	if a == nil || db == nil {
		return
	}
	authority := cpaext.NewAuthority(cpaext.AuthorityConfig{
		SchemaReadyCheck: func(ctx context.Context) (bool, error) {
			return sqliterepo.IsExtCPASchemaReady(ctx, db)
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
				state.ExternalEpochInLockFn = func(callCtx context.Context) uint64 {
					latest, loadErr := a.store.Load(callCtx)
					if loadErr != nil {
						return state.ConnectionEpoch
					}
					return latest.Operation.Strategy.TargetGeneration
				}
			case freshkeyapply.ManagerOwnedStrategy(op.Strategy):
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
	a.extRouter, a.extQuotaSvc = buildExtensionRouter(db, cfg, writerID, authority)
	if a.extQuotaSvc != nil && a.closeCtx != nil {
		a.extQuotaSvc.Start(a.closeCtx)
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

	authority := cpaext.NewAuthority(cpaext.AuthorityConfig{
		SchemaReadyCheck: func(ctx context.Context) (bool, error) {
			return sqliterepo.IsExtCPASchemaReady(ctx, sqlDB)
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
				state.ExternalEpochInLockFn = func(callCtx context.Context) uint64 {
					install, _, preErr := u.precheckExternalCredential(callCtx)
					if preErr != nil {
						return state.ConnectionEpoch
					}
					return install.Checkpoint
				}
			case model.UpgradeTargetManaged:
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
	u.extRouter, u.extQuotaSvc = buildExtensionRouter(sqlDB, cfg, writerID, authority)
	if u.extQuotaSvc != nil && ctx != nil {
		svc := u.extQuotaSvc
		svc.Start(ctx)
		u.bgWG.Add(1)
		go func() {
			defer u.bgWG.Done()
			<-ctx.Done()
			svc.Stop()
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
