package sqliteutil

import "context"

type sqliteTxActiveKey struct{}

// WithTxActive marks ctx as currently holding an active SQLite transaction.
// Network calls (cpaext.Authority.Do / DoGuardedWrite) and ExternalSavedCredentialGate
// re-entry MUST reject any context carrying this marker.
func WithTxActive(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sqliteTxActiveKey{}, true)
}

// IsTxActive reports whether ctx is currently executing inside an active SQLite transaction.
func IsTxActive(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	active, _ := ctx.Value(sqliteTxActiveKey{}).(bool)
	return active
}
