package main

import (
	"net/http"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/domain/bootstrap"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
)

func (a *freshApplication) serveExtensions(w http.ResponseWriter, r *http.Request, op bootstrap.FreshOperation, subpath string) {
	rt := a.extRouter
	if rt == nil {
		rt = &extmount.Router{}
	}
	rt.ServeSubpath(w, r, subpath, op.ProductComplete)
}

func (u *upgradeCanonicalServer) serveExtensions(w http.ResponseWriter, r *http.Request, op model.UpgradeOperation, subpath string) {
	rt := u.extRouter
	if rt == nil {
		rt = &extmount.Router{}
	}
	rt.ServeSubpath(w, r, subpath, op.Stage == model.UpgradeStageComplete)
}
