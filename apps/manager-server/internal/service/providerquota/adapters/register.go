// Package adapters mounts Wave 3 regional coding subscription quota adapters
// into providerquota's SubscriptionQuotaProvider registry without modifying core wiring files.
package adapters

import (
	"sync"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

var (
	registerMu          sync.RWMutex
	subscriptionRegHook func(authority cpaext.GatewayExtensionAuthority)
)

// SetSubscriptionRegistrar registers the Wave 3 subscription adapter factory (called by subscriptions.go init).
func SetSubscriptionRegistrar(fn func(authority cpaext.GatewayExtensionAuthority)) {
	registerMu.Lock()
	subscriptionRegHook = fn
	registerMu.Unlock()
}

// RegisterAll installs all available Wave 3 subscription quota adapters backed by authority.
func RegisterAll(authority cpaext.GatewayExtensionAuthority) {
	if authority == nil {
		return
	}
	registerMu.RLock()
	fn := subscriptionRegHook
	registerMu.RUnlock()
	if fn != nil {
		fn(authority)
	}
}
