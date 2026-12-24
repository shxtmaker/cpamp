// Package extquota 实现 Wave 1 全部 ext_cpa_* 表的数据仓储，并内置
// IsExtCPASchemaReady 与 60s Trial Hold 写冻结安全空读守卫。
package extquota

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
)

const (
	// TrialHoldUninitializedStatus 透传自 Step 0 冻结常量，用于 HTTP 200 未初始化空态响应。
	TrialHoldUninitializedStatus = sqlite.ExtCPATrialHoldUninitializedStatus

	DefaultScopeKey   = "__global__"
	DefaultPoolKey    = "__default__"
	DefaultModelScope = "__all__"
	DefaultWindowKey  = "__default__"
	DefaultConstraint = "__default__"

	OutboxStatusPending   = "pending"
	OutboxStatusAcked     = "acked"
	OutboxStatusDead      = "dead"
	OutboxStatusCancelled = "cancelled"

	OutboxOpPut    = "put"
	OutboxOpDelete = "delete"

	LeaseStateActive  = "active"
	LeaseStateRevoked = "revoked"
	LeaseStateExpired = "expired"

	ReconcileStatusIdle             = "idle"
	ReconcileStatusActive           = "active"
	ReconcileStatusFenced           = "fenced"
	ReconcileStatusPendingReconcile = "pending_reconcile"
)

var (
	// ErrTrialHoldUninitialized 表示 Wave 1 扩展表尚未创建（例如处于 60s Trial Hold 写冻结期）。
	// 上层只读 HTTP 接口必须将其映射为 HTTP 200 + status="trial_hold_uninitialized" 空数据，绝不可抛 SQL 500。
	ErrTrialHoldUninitialized = errors.New("extquota: ext_cpa wave1 tables not initialized (trial hold)")

	// ErrWriteFrozen 表示进程正处于 60s Trial Hold 或启动写冻结，禁止任何 ext_cpa_* 写入。
	ErrWriteFrozen = errors.New("extquota: ext_cpa writes are frozen during trial hold")

	// ErrNotFound 表示记录不存在。
	ErrNotFound = errors.New("extquota: record not found")
)

// TargetBinding 对应 ext_cpa_target_bindings 表。
type TargetBinding struct {
	ServerID    string
	TargetKind  string
	TargetID    string
	BindingRev  string
	DisplayName string
	Provider    string
	StaticID    string
	Active      bool
	RetiredAtMS int64
	UpdatedAtMS int64
}

// ControlEpoch 对应 ext_cpa_control_epochs 表。
type ControlEpoch struct {
	InstallationID    string
	ConnectionID      string
	ServerID          string
	BootID            string
	ConnectionEpoch   uint64
	PolicyRev         uint64
	WriterEpoch       uint64
	WriterExpiresAtMS int64
	FencedEpoch       uint64
	ReconcileStatus   string
	UpdatedAtMS       int64
}

// QuotaConfigRecord 对应 ext_cpa_provider_quota_configs 表。
type QuotaConfigRecord struct {
	ServerID        string
	TargetKind      string
	TargetID        string
	Source          string
	ScopeKey        string
	Enabled         bool
	PollIntervalSec int
	AutoAction      string
	ThresholdJSON   string
	SecretRefID     string
	CustomEndpoint  string
	ExtraConfigJSON string
	PolicyRev       uint64
	UpdatedAtMS     int64
}

// SecretRefRecord 对应 ext_cpa_secret_refs 表（含 AES-256-GCM 密文）。
type SecretRefRecord struct {
	SecretRefID string
	ServerID    string
	TargetID    string
	Source      string
	KeyVersion  int
	Ciphertext  string
	UpdatedAtMS int64
}

// SecretRefMeta 仅暴露脱敏元数据，绝不包含密文或明文。
type SecretRefMeta struct {
	SecretRefID string
	ServerID    string
	TargetID    string
	Source      string
	KeyVersion  int
	UpdatedAtMS int64
}

// QuotaSnapshotRecord 对应 ext_cpa_provider_quota_snapshots 表。
type QuotaSnapshotRecord struct {
	ServerID             string
	TargetKind           string
	TargetID             string
	BindingRev           string
	Source               string
	PoolKey              string
	ModelScope           string
	WindowKey            string
	LastSuccessJSON      string
	LastSuccessAtMS      int64
	LastAttemptStatus    string
	LastAttemptError     string
	LastAttemptAtMS      int64
	ConsecutiveExhausted int
	ObservationSeq       int64
	Stale                bool
	UpdatedAtMS          int64
}

// TargetFilter 指定批量快照查询目标。
type TargetFilter struct {
	TargetKind string
	TargetID   string
}

// PolicyEvidenceRecord 对应 ext_cpa_policy_evidence 表。
type PolicyEvidenceRecord struct {
	EvidenceID   string
	ServerID     string
	TargetKind   string
	TargetID     string
	BindingRev   string
	Source       string
	ModelScope   string
	ConstraintID string
	Verdict      string
	SampleCount  int
	DetailJSON   string
	ObservedAtMS int64
}

// LeaseSlotRecord 对应 ext_cpa_lease_slots 表。
type LeaseSlotRecord struct {
	ServerID         string
	SlotID           string
	BootID           string
	TargetKind       string
	TargetID         string
	BindingRev       string
	ModelScope       string
	Source           string
	Reason           string
	ConstraintID     string
	Action           string
	DesiredState     string
	MaxRevision      uint64
	WriterEpoch      uint64
	PolicyRev        uint64
	PolicyDeadlineMS int64
	LeaseExpiresAtMS int64
	Suppressed       bool
	SuppressedReason string
	UpdatedAtMS      int64
}

// LeaseOutboxRecord 对应 ext_cpa_lease_outbox 表。
type LeaseOutboxRecord struct {
	ServerID      string
	BootID        string
	SlotID        string
	WriterEpoch   uint64
	Revision      uint64
	Op            string
	PayloadJSON   string
	Status        string
	Attempts      int
	LastError     string
	NextRetryAtMS int64
	AckedAtMS     int64
	UpdatedAtMS   int64
}

// AuditEventRecord 对应 ext_cpa_audit_events 表。
type AuditEventRecord struct {
	EventID      string
	ServerID     string
	Category     string
	Action       string
	ActorSession string
	TargetID     string
	DetailJSON   string
	CreatedAtMS  int64
}

// Repository 封装全部 Wave 1 ext_cpa_* 表访问及 60s Trial Hold 表就绪守卫。
type Repository struct {
	db          *sql.DB
	schemaReady atomic.Bool
}

// New 创建 Wave 1 ext_cpa_* 仓储实例。
func New(db *sql.DB) *Repository {
	return &Repository{db: db}
}

// SchemaReady 轻量检查 Wave 1 全部表是否已就绪；命中内存缓存后零 SQL 开销。
func (r *Repository) SchemaReady(ctx context.Context) (bool, error) {
	if r == nil || r.db == nil {
		return false, nil
	}
	if r.schemaReady.Load() {
		return true, nil
	}
	ready, err := sqlite.IsExtCPASchemaReady(ctx, r.db)
	if err != nil {
		return false, err
	}
	if ready {
		r.schemaReady.Store(true)
	}
	return ready, nil
}

// ResetSchemaReadyCache 清空内存表就绪缓存（用于测试或重连场景）。
func (r *Repository) ResetSchemaReadyCache() {
	if r != nil {
		r.schemaReady.Store(false)
	}
}

func (r *Repository) guardRead(ctx context.Context) error {
	if r == nil || r.db == nil {
		return ErrTrialHoldUninitialized
	}
	ready, err := r.SchemaReady(ctx)
	if err != nil {
		return err
	}
	if !ready {
		return ErrTrialHoldUninitialized
	}
	return nil
}

func (r *Repository) guardWrite(ctx context.Context) error {
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return ErrWriteFrozen
	}
	return r.guardRead(ctx)
}

func (r *Repository) withImmediateTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()
	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	committed = true
	return nil
}

// --- 1. ext_cpa_target_bindings ---

func (r *Repository) UpsertTargetBinding(ctx context.Context, rec TargetBinding) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if rec.UpdatedAtMS == 0 {
		rec.UpdatedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_target_bindings
		 (server_id, target_kind, target_id, binding_rev, display_name, provider, static_id, active, retired_at_ms, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(server_id, target_kind, target_id, binding_rev) DO UPDATE SET
		   display_name = excluded.display_name,
		   provider = excluded.provider,
		   static_id = excluded.static_id,
		   active = excluded.active,
		   retired_at_ms = excluded.retired_at_ms,
		   updated_at_ms = excluded.updated_at_ms`,
		rec.ServerID, rec.TargetKind, rec.TargetID, rec.BindingRev,
		rec.DisplayName, rec.Provider, rec.StaticID, boolToInt(rec.Active),
		rec.RetiredAtMS, rec.UpdatedAtMS,
	)
	return err
}

func (r *Repository) ListActiveTargetBindings(ctx context.Context, serverID string) ([]TargetBinding, error) {
	if err := r.guardRead(ctx); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT server_id, target_kind, target_id, binding_rev, display_name, provider, static_id, active, retired_at_ms, updated_at_ms
		 FROM ext_cpa_target_bindings
		 WHERE server_id = ? AND active = 1
		 ORDER BY target_kind ASC, target_id ASC`,
		serverID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TargetBinding
	for rows.Next() {
		var item TargetBinding
		var activeInt int
		if err := rows.Scan(
			&item.ServerID, &item.TargetKind, &item.TargetID, &item.BindingRev,
			&item.DisplayName, &item.Provider, &item.StaticID, &activeInt,
			&item.RetiredAtMS, &item.UpdatedAtMS,
		); err != nil {
			return nil, err
		}
		item.Active = activeInt != 0
		out = append(out, item)
	}
	return out, rows.Err()
}

func (r *Repository) RetireStaleTargetBindings(ctx context.Context, serverID, targetKind, targetID, activeBindingRev string, nowMS int64) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if nowMS == 0 {
		nowMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`UPDATE ext_cpa_target_bindings
		 SET active = 0, retired_at_ms = ?, updated_at_ms = ?
		 WHERE server_id = ? AND target_kind = ? AND target_id = ? AND binding_rev <> ? AND active = 1`,
		nowMS, nowMS, serverID, targetKind, targetID, activeBindingRev,
	)
	return err
}

// --- 2. ext_cpa_control_epochs ---

func (r *Repository) GetControlEpoch(ctx context.Context, installationID, connectionID string) (ControlEpoch, error) {
	if err := r.guardRead(ctx); err != nil {
		return ControlEpoch{}, err
	}
	var rec ControlEpoch
	var connEpoch, policyRev, writerEpoch, fencedEpoch int64
	err := r.db.QueryRowContext(ctx,
		`SELECT installation_id, connection_id, server_id, boot_id, connection_epoch, policy_rev,
		        writer_epoch, writer_expires_at_ms, fenced_epoch, reconcile_status, updated_at_ms
		 FROM ext_cpa_control_epochs
		 WHERE installation_id = ? AND connection_id = ?`,
		installationID, connectionID,
	).Scan(
		&rec.InstallationID, &rec.ConnectionID, &rec.ServerID, &rec.BootID,
		&connEpoch, &policyRev, &writerEpoch, &rec.WriterExpiresAtMS,
		&fencedEpoch, &rec.ReconcileStatus, &rec.UpdatedAtMS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ControlEpoch{}, ErrNotFound
	}
	if err != nil {
		return ControlEpoch{}, err
	}
	rec.ConnectionEpoch = uint64(max(0, connEpoch))
	rec.PolicyRev = uint64(max(0, policyRev))
	rec.WriterEpoch = uint64(max(0, writerEpoch))
	rec.FencedEpoch = uint64(max(0, fencedEpoch))
	return rec, nil
}

func (r *Repository) UpsertControlEpoch(ctx context.Context, rec ControlEpoch) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if rec.ReconcileStatus == "" {
		rec.ReconcileStatus = ReconcileStatusIdle
	}
	if rec.UpdatedAtMS == 0 {
		rec.UpdatedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_control_epochs
		 (installation_id, connection_id, server_id, boot_id, connection_epoch, policy_rev,
		  writer_epoch, writer_expires_at_ms, fenced_epoch, reconcile_status, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(installation_id, connection_id) DO UPDATE SET
		   server_id = excluded.server_id,
		   boot_id = excluded.boot_id,
		   connection_epoch = excluded.connection_epoch,
		   policy_rev = excluded.policy_rev,
		   writer_epoch = excluded.writer_epoch,
		   writer_expires_at_ms = excluded.writer_expires_at_ms,
		   fenced_epoch = excluded.fenced_epoch,
		   reconcile_status = excluded.reconcile_status,
		   updated_at_ms = excluded.updated_at_ms`,
		rec.InstallationID, rec.ConnectionID, rec.ServerID, rec.BootID,
		int64(rec.ConnectionEpoch), int64(rec.PolicyRev),
		int64(rec.WriterEpoch), rec.WriterExpiresAtMS,
		int64(rec.FencedEpoch), rec.ReconcileStatus, rec.UpdatedAtMS,
	)
	return err
}

// BumpPolicyRev 原子递增控制面的 policy_rev，用于策略修改或停用时作废旧异步样本。
func (r *Repository) BumpPolicyRev(ctx context.Context, installationID, connectionID, serverID, bootID string, connectionEpoch uint64, nowMS int64) (uint64, error) {
	if err := r.guardWrite(ctx); err != nil {
		return 0, err
	}
	if nowMS == 0 {
		nowMS = nowMillis()
	}
	var nextRev uint64
	err := r.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var cur int64
		scanErr := conn.QueryRowContext(ctx,
			`SELECT policy_rev FROM ext_cpa_control_epochs WHERE installation_id = ? AND connection_id = ?`,
			installationID, connectionID,
		).Scan(&cur)
		if errors.Is(scanErr, sql.ErrNoRows) {
			nextRev = 1
			_, execErr := conn.ExecContext(ctx,
				`INSERT INTO ext_cpa_control_epochs
				 (installation_id, connection_id, server_id, boot_id, connection_epoch, policy_rev,
				  writer_epoch, writer_expires_at_ms, fenced_epoch, reconcile_status, updated_at_ms)
				 VALUES (?, ?, ?, ?, ?, 1, 0, 0, 0, ?, ?)`,
				installationID, connectionID, serverID, bootID, int64(connectionEpoch), ReconcileStatusIdle, nowMS,
			)
			return execErr
		}
		if scanErr != nil {
			return scanErr
		}
		nextRev = uint64(max(0, cur)) + 1
		_, execErr := conn.ExecContext(ctx,
			`UPDATE ext_cpa_control_epochs
			 SET policy_rev = ?, updated_at_ms = ?
			 WHERE installation_id = ? AND connection_id = ?`,
			int64(nextRev), nowMS, installationID, connectionID,
		)
		return execErr
	})
	return nextRev, err
}

// --- 3. ext_cpa_provider_quota_configs ---

func (r *Repository) UpsertQuotaConfig(ctx context.Context, rec QuotaConfigRecord) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	rec.ScopeKey = defaultString(rec.ScopeKey, DefaultScopeKey)
	rec.AutoAction = defaultString(rec.AutoAction, "none")
	rec.ThresholdJSON = defaultString(rec.ThresholdJSON, "{}")
	rec.ExtraConfigJSON = defaultString(rec.ExtraConfigJSON, "{}")
	if rec.PollIntervalSec <= 0 {
		rec.PollIntervalSec = 300
	}
	if rec.UpdatedAtMS == 0 {
		rec.UpdatedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_provider_quota_configs
		 (server_id, target_kind, target_id, source, scope_key, enabled, poll_interval_sec,
		  auto_action, threshold_json, secret_ref_id, custom_endpoint, extra_config_json, policy_rev, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(server_id, target_kind, target_id, source, scope_key) DO UPDATE SET
		   enabled = excluded.enabled,
		   poll_interval_sec = excluded.poll_interval_sec,
		   auto_action = excluded.auto_action,
		   threshold_json = excluded.threshold_json,
		   secret_ref_id = excluded.secret_ref_id,
		   custom_endpoint = excluded.custom_endpoint,
		   extra_config_json = excluded.extra_config_json,
		   policy_rev = excluded.policy_rev,
		   updated_at_ms = excluded.updated_at_ms`,
		rec.ServerID, rec.TargetKind, rec.TargetID, rec.Source, rec.ScopeKey,
		boolToInt(rec.Enabled), rec.PollIntervalSec, rec.AutoAction,
		rec.ThresholdJSON, rec.SecretRefID, rec.CustomEndpoint, rec.ExtraConfigJSON,
		int64(rec.PolicyRev), rec.UpdatedAtMS,
	)
	return err
}

func (r *Repository) GetQuotaConfig(ctx context.Context, serverID, targetKind, targetID, source, scopeKey string) (QuotaConfigRecord, error) {
	if err := r.guardRead(ctx); err != nil {
		return QuotaConfigRecord{}, err
	}
	scopeKey = defaultString(scopeKey, DefaultScopeKey)
	var rec QuotaConfigRecord
	var enabledInt int
	var policyRev int64
	err := r.db.QueryRowContext(ctx,
		`SELECT server_id, target_kind, target_id, source, scope_key, enabled, poll_interval_sec,
		        auto_action, threshold_json, secret_ref_id, custom_endpoint, extra_config_json, policy_rev, updated_at_ms
		 FROM ext_cpa_provider_quota_configs
		 WHERE server_id = ? AND target_kind = ? AND target_id = ? AND source = ? AND scope_key = ?`,
		serverID, targetKind, targetID, source, scopeKey,
	).Scan(
		&rec.ServerID, &rec.TargetKind, &rec.TargetID, &rec.Source, &rec.ScopeKey,
		&enabledInt, &rec.PollIntervalSec, &rec.AutoAction, &rec.ThresholdJSON,
		&rec.SecretRefID, &rec.CustomEndpoint, &rec.ExtraConfigJSON, &policyRev, &rec.UpdatedAtMS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return QuotaConfigRecord{}, ErrNotFound
	}
	if err != nil {
		return QuotaConfigRecord{}, err
	}
	rec.Enabled = enabledInt != 0
	rec.PolicyRev = uint64(max(0, policyRev))
	return rec, nil
}

func (r *Repository) ListQuotaConfigs(ctx context.Context, serverID string, enabledOnly bool) ([]QuotaConfigRecord, error) {
	if err := r.guardRead(ctx); err != nil {
		return nil, err
	}
	query := `SELECT server_id, target_kind, target_id, source, scope_key, enabled, poll_interval_sec,
	                 auto_action, threshold_json, secret_ref_id, custom_endpoint, extra_config_json, policy_rev, updated_at_ms
	          FROM ext_cpa_provider_quota_configs
	          WHERE server_id = ?`
	if enabledOnly {
		query += ` AND enabled = 1`
	}
	query += ` ORDER BY target_kind ASC, target_id ASC, source ASC, scope_key ASC`
	rows, err := r.db.QueryContext(ctx, query, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaConfigRecord
	for rows.Next() {
		var rec QuotaConfigRecord
		var enabledInt int
		var policyRev int64
		if err := rows.Scan(
			&rec.ServerID, &rec.TargetKind, &rec.TargetID, &rec.Source, &rec.ScopeKey,
			&enabledInt, &rec.PollIntervalSec, &rec.AutoAction, &rec.ThresholdJSON,
			&rec.SecretRefID, &rec.CustomEndpoint, &rec.ExtraConfigJSON, &policyRev, &rec.UpdatedAtMS,
		); err != nil {
			return nil, err
		}
		rec.Enabled = enabledInt != 0
		rec.PolicyRev = uint64(max(0, policyRev))
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *Repository) DeleteQuotaConfig(ctx context.Context, serverID, targetKind, targetID, source, scopeKey string) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	scopeKey = defaultString(scopeKey, DefaultScopeKey)
	_, err := r.db.ExecContext(ctx,
		`DELETE FROM ext_cpa_provider_quota_configs
		 WHERE server_id = ? AND target_kind = ? AND target_id = ? AND source = ? AND scope_key = ?`,
		serverID, targetKind, targetID, source, scopeKey,
	)
	return err
}

// --- 4. ext_cpa_secret_refs ---

func (r *Repository) UpsertSecretRef(ctx context.Context, rec SecretRefRecord) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if rec.KeyVersion <= 0 {
		rec.KeyVersion = 1
	}
	if rec.UpdatedAtMS == 0 {
		rec.UpdatedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_secret_refs
		 (secret_ref_id, server_id, target_id, source, key_version, ciphertext, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(secret_ref_id) DO UPDATE SET
		   server_id = excluded.server_id,
		   target_id = excluded.target_id,
		   source = excluded.source,
		   key_version = excluded.key_version,
		   ciphertext = excluded.ciphertext,
		   updated_at_ms = excluded.updated_at_ms`,
		rec.SecretRefID, rec.ServerID, rec.TargetID, rec.Source, rec.KeyVersion, rec.Ciphertext, rec.UpdatedAtMS,
	)
	return err
}

func (r *Repository) GetSecretRef(ctx context.Context, secretRefID string) (SecretRefRecord, error) {
	if err := r.guardRead(ctx); err != nil {
		return SecretRefRecord{}, err
	}
	var rec SecretRefRecord
	err := r.db.QueryRowContext(ctx,
		`SELECT secret_ref_id, server_id, target_id, source, key_version, ciphertext, updated_at_ms
		 FROM ext_cpa_secret_refs
		 WHERE secret_ref_id = ?`,
		secretRefID,
	).Scan(&rec.SecretRefID, &rec.ServerID, &rec.TargetID, &rec.Source, &rec.KeyVersion, &rec.Ciphertext, &rec.UpdatedAtMS)
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRefRecord{}, ErrNotFound
	}
	return rec, err
}

func (r *Repository) GetSecretMeta(ctx context.Context, secretRefID string) (SecretRefMeta, error) {
	if err := r.guardRead(ctx); err != nil {
		return SecretRefMeta{}, err
	}
	var meta SecretRefMeta
	err := r.db.QueryRowContext(ctx,
		`SELECT secret_ref_id, server_id, target_id, source, key_version, updated_at_ms
		 FROM ext_cpa_secret_refs
		 WHERE secret_ref_id = ?`,
		secretRefID,
	).Scan(&meta.SecretRefID, &meta.ServerID, &meta.TargetID, &meta.Source, &meta.KeyVersion, &meta.UpdatedAtMS)
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRefMeta{}, ErrNotFound
	}
	return meta, err
}

func (r *Repository) ListSecretMetas(ctx context.Context, serverID string) ([]SecretRefMeta, error) {
	if err := r.guardRead(ctx); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT secret_ref_id, server_id, target_id, source, key_version, updated_at_ms
		 FROM ext_cpa_secret_refs
		 WHERE server_id = ?
		 ORDER BY updated_at_ms DESC, secret_ref_id ASC`,
		serverID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SecretRefMeta
	for rows.Next() {
		var meta SecretRefMeta
		if err := rows.Scan(&meta.SecretRefID, &meta.ServerID, &meta.TargetID, &meta.Source, &meta.KeyVersion, &meta.UpdatedAtMS); err != nil {
			return nil, err
		}
		out = append(out, meta)
	}
	return out, rows.Err()
}

func (r *Repository) DeleteSecretRef(ctx context.Context, secretRefID string) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	_, err := r.db.ExecContext(ctx, `DELETE FROM ext_cpa_secret_refs WHERE secret_ref_id = ?`, secretRefID)
	return err
}

// --- 5. ext_cpa_provider_quota_snapshots ---

// UpsertQuotaSnapshot 写入或更新快照。
// 若 preserveSuccess 为 true（采集失败或分页不完整场景），保留同主键下既有的 last_success_json 与 last_success_at_ms，
// 并将 stale 置为 true、consecutive_exhausted 重置为 0，绝不清空上次成功快照。
func (r *Repository) UpsertQuotaSnapshot(ctx context.Context, rec QuotaSnapshotRecord, preserveSuccess bool) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	rec.PoolKey = defaultString(rec.PoolKey, DefaultPoolKey)
	rec.ModelScope = defaultString(rec.ModelScope, DefaultModelScope)
	rec.WindowKey = defaultString(rec.WindowKey, DefaultWindowKey)
	if rec.UpdatedAtMS == 0 {
		rec.UpdatedAtMS = nowMillis()
	}

	if preserveSuccess {
		_, err := r.db.ExecContext(ctx,
			`INSERT INTO ext_cpa_provider_quota_snapshots
			 (server_id, target_kind, target_id, binding_rev, source, pool_key, model_scope, window_key,
			  last_success_json, last_success_at_ms, last_attempt_status, last_attempt_error, last_attempt_at_ms,
			  consecutive_exhausted, observation_seq, stale, updated_at_ms)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(server_id, target_kind, target_id, binding_rev, source, pool_key, model_scope, window_key) DO UPDATE SET
			   last_attempt_status = excluded.last_attempt_status,
			   last_attempt_error = excluded.last_attempt_error,
			   last_attempt_at_ms = excluded.last_attempt_at_ms,
			   consecutive_exhausted = excluded.consecutive_exhausted,
			   stale = CASE WHEN ext_cpa_provider_quota_snapshots.last_success_at_ms > 0 THEN 1 ELSE excluded.stale END,
			   updated_at_ms = excluded.updated_at_ms`,
			rec.ServerID, rec.TargetKind, rec.TargetID, rec.BindingRev, rec.Source,
			rec.PoolKey, rec.ModelScope, rec.WindowKey,
			rec.LastSuccessJSON, rec.LastSuccessAtMS,
			rec.LastAttemptStatus, rec.LastAttemptError, rec.LastAttemptAtMS,
			rec.ConsecutiveExhausted, rec.ObservationSeq, boolToInt(rec.Stale), rec.UpdatedAtMS,
		)
		return err
	}

	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_provider_quota_snapshots
		 (server_id, target_kind, target_id, binding_rev, source, pool_key, model_scope, window_key,
		  last_success_json, last_success_at_ms, last_attempt_status, last_attempt_error, last_attempt_at_ms,
		  consecutive_exhausted, observation_seq, stale, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(server_id, target_kind, target_id, binding_rev, source, pool_key, model_scope, window_key) DO UPDATE SET
		   last_success_json = excluded.last_success_json,
		   last_success_at_ms = excluded.last_success_at_ms,
		   last_attempt_status = excluded.last_attempt_status,
		   last_attempt_error = excluded.last_attempt_error,
		   last_attempt_at_ms = excluded.last_attempt_at_ms,
		   consecutive_exhausted = excluded.consecutive_exhausted,
		   observation_seq = excluded.observation_seq,
		   stale = excluded.stale,
		   updated_at_ms = excluded.updated_at_ms`,
		rec.ServerID, rec.TargetKind, rec.TargetID, rec.BindingRev, rec.Source,
		rec.PoolKey, rec.ModelScope, rec.WindowKey,
		rec.LastSuccessJSON, rec.LastSuccessAtMS,
		rec.LastAttemptStatus, rec.LastAttemptError, rec.LastAttemptAtMS,
		rec.ConsecutiveExhausted, rec.ObservationSeq, boolToInt(rec.Stale), rec.UpdatedAtMS,
	)
	return err
}

func (r *Repository) GetQuotaSnapshot(
	ctx context.Context,
	serverID, targetKind, targetID, bindingRev, source, poolKey, modelScope, windowKey string,
) (QuotaSnapshotRecord, error) {
	if err := r.guardRead(ctx); err != nil {
		return QuotaSnapshotRecord{}, err
	}
	poolKey = defaultString(poolKey, DefaultPoolKey)
	modelScope = defaultString(modelScope, DefaultModelScope)
	windowKey = defaultString(windowKey, DefaultWindowKey)

	var rec QuotaSnapshotRecord
	var staleInt int
	err := r.db.QueryRowContext(ctx,
		`SELECT server_id, target_kind, target_id, binding_rev, source, pool_key, model_scope, window_key,
		        last_success_json, last_success_at_ms, last_attempt_status, last_attempt_error, last_attempt_at_ms,
		        consecutive_exhausted, observation_seq, stale, updated_at_ms
		 FROM ext_cpa_provider_quota_snapshots
		 WHERE server_id = ? AND target_kind = ? AND target_id = ? AND binding_rev = ?
		   AND source = ? AND pool_key = ? AND model_scope = ? AND window_key = ?`,
		serverID, targetKind, targetID, bindingRev, source, poolKey, modelScope, windowKey,
	).Scan(
		&rec.ServerID, &rec.TargetKind, &rec.TargetID, &rec.BindingRev, &rec.Source,
		&rec.PoolKey, &rec.ModelScope, &rec.WindowKey,
		&rec.LastSuccessJSON, &rec.LastSuccessAtMS,
		&rec.LastAttemptStatus, &rec.LastAttemptError, &rec.LastAttemptAtMS,
		&rec.ConsecutiveExhausted, &rec.ObservationSeq, &staleInt, &rec.UpdatedAtMS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return QuotaSnapshotRecord{}, ErrNotFound
	}
	if err != nil {
		return QuotaSnapshotRecord{}, err
	}
	rec.Stale = staleInt != 0
	return rec, nil
}

func (r *Repository) ListQuotaSnapshots(ctx context.Context, serverID string, targets []TargetFilter) ([]QuotaSnapshotRecord, error) {
	if err := r.guardRead(ctx); err != nil {
		return nil, err
	}
	var (
		query strings.Builder
		args  []any
	)
	query.WriteString(
		`SELECT server_id, target_kind, target_id, binding_rev, source, pool_key, model_scope, window_key,
		        last_success_json, last_success_at_ms, last_attempt_status, last_attempt_error, last_attempt_at_ms,
		        consecutive_exhausted, observation_seq, stale, updated_at_ms
		 FROM ext_cpa_provider_quota_snapshots
		 WHERE server_id = ?`,
	)
	args = append(args, serverID)
	if len(targets) > 0 {
		clauses := make([]string, 0, len(targets))
		for _, t := range targets {
			if strings.TrimSpace(t.TargetID) == "" {
				continue
			}
			if strings.TrimSpace(t.TargetKind) != "" {
				clauses = append(clauses, `(target_kind = ? AND target_id = ?)`)
				args = append(args, t.TargetKind, t.TargetID)
			} else {
				clauses = append(clauses, `(target_id = ?)`)
				args = append(args, t.TargetID)
			}
		}
		if len(clauses) == 0 {
			return []QuotaSnapshotRecord{}, nil
		}
		query.WriteString(` AND (`)
		query.WriteString(strings.Join(clauses, ` OR `))
		query.WriteString(`)`)
	}
	query.WriteString(` ORDER BY updated_at_ms DESC, target_id ASC`)

	rows, err := r.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaSnapshotRecord
	for rows.Next() {
		var rec QuotaSnapshotRecord
		var staleInt int
		if err := rows.Scan(
			&rec.ServerID, &rec.TargetKind, &rec.TargetID, &rec.BindingRev, &rec.Source,
			&rec.PoolKey, &rec.ModelScope, &rec.WindowKey,
			&rec.LastSuccessJSON, &rec.LastSuccessAtMS,
			&rec.LastAttemptStatus, &rec.LastAttemptError, &rec.LastAttemptAtMS,
			&rec.ConsecutiveExhausted, &rec.ObservationSeq, &staleInt, &rec.UpdatedAtMS,
		); err != nil {
			return nil, err
		}
		rec.Stale = staleInt != 0
		out = append(out, rec)
	}
	return out, rows.Err()
}

// --- 6. ext_cpa_policy_evidence ---

func (r *Repository) InsertPolicyEvidence(ctx context.Context, rec PolicyEvidenceRecord) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	rec.ModelScope = defaultString(rec.ModelScope, DefaultModelScope)
	rec.ConstraintID = defaultString(rec.ConstraintID, DefaultConstraint)
	rec.DetailJSON = defaultString(rec.DetailJSON, "{}")
	if rec.ObservedAtMS == 0 {
		rec.ObservedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_policy_evidence
		 (evidence_id, server_id, target_kind, target_id, binding_rev, source, model_scope,
		  constraint_id, verdict, sample_count, detail_json, observed_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(evidence_id) DO NOTHING`,
		rec.EvidenceID, rec.ServerID, rec.TargetKind, rec.TargetID, rec.BindingRev,
		rec.Source, rec.ModelScope, rec.ConstraintID, rec.Verdict, rec.SampleCount,
		rec.DetailJSON, rec.ObservedAtMS,
	)
	return err
}

func (r *Repository) ListRecentPolicyEvidence(ctx context.Context, serverID, targetID string, limit int) ([]PolicyEvidenceRecord, error) {
	if err := r.guardRead(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT evidence_id, server_id, target_kind, target_id, binding_rev, source, model_scope,
		        constraint_id, verdict, sample_count, detail_json, observed_at_ms
		 FROM ext_cpa_policy_evidence
		 WHERE server_id = ? AND target_id = ?
		 ORDER BY observed_at_ms DESC
		 LIMIT ?`,
		serverID, targetID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PolicyEvidenceRecord
	for rows.Next() {
		var rec PolicyEvidenceRecord
		if err := rows.Scan(
			&rec.EvidenceID, &rec.ServerID, &rec.TargetKind, &rec.TargetID, &rec.BindingRev,
			&rec.Source, &rec.ModelScope, &rec.ConstraintID, &rec.Verdict, &rec.SampleCount,
			&rec.DetailJSON, &rec.ObservedAtMS,
		); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// --- 7. ext_cpa_lease_slots & ext_cpa_lease_outbox ---

// AdvanceLeaseSlotAndEnqueueOutbox 在同一 IMMEDIATE 事务内单调递增 slot.max_revision，
// 更新 ext_cpa_lease_slots 并写入对应 revision 的 ext_cpa_lease_outbox 条目，确保单调水位零乱序。
func (r *Repository) AdvanceLeaseSlotAndEnqueueOutbox(
	ctx context.Context,
	slot LeaseSlotRecord,
	op string,
	payloadFn func(revision uint64) (string, error),
	nowMS int64,
) (LeaseSlotRecord, LeaseOutboxRecord, error) {
	if err := r.guardWrite(ctx); err != nil {
		return LeaseSlotRecord{}, LeaseOutboxRecord{}, err
	}
	if nowMS == 0 {
		nowMS = nowMillis()
	}
	slot.ModelScope = defaultString(slot.ModelScope, DefaultModelScope)
	slot.ConstraintID = defaultString(slot.ConstraintID, DefaultConstraint)
	slot.UpdatedAtMS = nowMS

	var outSlot LeaseSlotRecord
	var outBox LeaseOutboxRecord
	err := r.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var curMaxRev int64
		var curBootID string
		scanErr := conn.QueryRowContext(ctx,
			`SELECT max_revision, boot_id FROM ext_cpa_lease_slots WHERE server_id = ? AND slot_id = ?`,
			slot.ServerID, slot.SlotID,
		).Scan(&curMaxRev, &curBootID)
		if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}
		var nextRev uint64
		if errors.Is(scanErr, sql.ErrNoRows) {
			nextRev = 1
		} else {
			nextRev = uint64(max(0, curMaxRev)) + 1
		}
		if slot.MaxRevision >= nextRev {
			nextRev = slot.MaxRevision
		}
		slot.MaxRevision = nextRev

		payloadJSON := "{}"
		if payloadFn != nil {
			var pErr error
			payloadJSON, pErr = payloadFn(nextRev)
			if pErr != nil {
				return pErr
			}
		}

		// 若同一槽位已有未发出的更旧 pending 条目，将其标记为 cancelled，仅投递最新单调修订。
		if _, err := conn.ExecContext(ctx,
			`UPDATE ext_cpa_lease_outbox
			 SET status = ?, updated_at_ms = ?
			 WHERE server_id = ? AND slot_id = ? AND status = ? AND revision < ?`,
			OutboxStatusCancelled, nowMS, slot.ServerID, slot.SlotID, OutboxStatusPending, int64(nextRev),
		); err != nil {
			return err
		}

		if _, err := conn.ExecContext(ctx,
			`INSERT INTO ext_cpa_lease_slots
			 (server_id, slot_id, boot_id, target_kind, target_id, binding_rev, model_scope,
			  source, reason, constraint_id, action, desired_state, max_revision, writer_epoch,
			  policy_rev, policy_deadline_ms, lease_expires_at_ms, suppressed, suppressed_reason, updated_at_ms)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(server_id, slot_id) DO UPDATE SET
			   boot_id = excluded.boot_id,
			   target_kind = excluded.target_kind,
			   target_id = excluded.target_id,
			   binding_rev = excluded.binding_rev,
			   model_scope = excluded.model_scope,
			   source = excluded.source,
			   reason = excluded.reason,
			   constraint_id = excluded.constraint_id,
			   action = excluded.action,
			   desired_state = excluded.desired_state,
			   max_revision = excluded.max_revision,
			   writer_epoch = excluded.writer_epoch,
			   policy_rev = excluded.policy_rev,
			   policy_deadline_ms = excluded.policy_deadline_ms,
			   lease_expires_at_ms = excluded.lease_expires_at_ms,
			   suppressed = excluded.suppressed,
			   suppressed_reason = excluded.suppressed_reason,
			   updated_at_ms = excluded.updated_at_ms`,
			slot.ServerID, slot.SlotID, slot.BootID, slot.TargetKind, slot.TargetID, slot.BindingRev,
			slot.ModelScope, slot.Source, slot.Reason, slot.ConstraintID, slot.Action, slot.DesiredState,
			int64(slot.MaxRevision), int64(slot.WriterEpoch), int64(slot.PolicyRev),
			slot.PolicyDeadlineMS, slot.LeaseExpiresAtMS, boolToInt(slot.Suppressed), slot.SuppressedReason,
			slot.UpdatedAtMS,
		); err != nil {
			return err
		}

		outBox = LeaseOutboxRecord{
			ServerID:      slot.ServerID,
			BootID:        slot.BootID,
			SlotID:        slot.SlotID,
			WriterEpoch:   slot.WriterEpoch,
			Revision:      nextRev,
			Op:            op,
			PayloadJSON:   payloadJSON,
			Status:        OutboxStatusPending,
			Attempts:      0,
			NextRetryAtMS: nowMS,
			UpdatedAtMS:   nowMS,
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO ext_cpa_lease_outbox
			 (server_id, boot_id, slot_id, writer_epoch, revision, op, payload_json,
			  status, attempts, last_error, next_retry_at_ms, acked_at_ms, updated_at_ms)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, 0, ?)`,
			outBox.ServerID, outBox.BootID, outBox.SlotID,
			int64(outBox.WriterEpoch), int64(outBox.Revision),
			outBox.Op, outBox.PayloadJSON, outBox.Status, outBox.Attempts,
			outBox.NextRetryAtMS, outBox.UpdatedAtMS,
		); err != nil {
			return err
		}

		outSlot = slot
		return nil
	})
	return outSlot, outBox, err
}

func (r *Repository) GetLeaseSlot(ctx context.Context, serverID, slotID string) (LeaseSlotRecord, error) {
	if err := r.guardRead(ctx); err != nil {
		return LeaseSlotRecord{}, err
	}
	var rec LeaseSlotRecord
	var maxRev, writerEpoch, policyRev int64
	var suppressedInt int
	err := r.db.QueryRowContext(ctx,
		`SELECT server_id, slot_id, boot_id, target_kind, target_id, binding_rev, model_scope,
		        source, reason, constraint_id, action, desired_state, max_revision, writer_epoch,
		        policy_rev, policy_deadline_ms, lease_expires_at_ms, suppressed, suppressed_reason, updated_at_ms
		 FROM ext_cpa_lease_slots
		 WHERE server_id = ? AND slot_id = ?`,
		serverID, slotID,
	).Scan(
		&rec.ServerID, &rec.SlotID, &rec.BootID, &rec.TargetKind, &rec.TargetID, &rec.BindingRev,
		&rec.ModelScope, &rec.Source, &rec.Reason, &rec.ConstraintID, &rec.Action, &rec.DesiredState,
		&maxRev, &writerEpoch, &policyRev, &rec.PolicyDeadlineMS, &rec.LeaseExpiresAtMS,
		&suppressedInt, &rec.SuppressedReason, &rec.UpdatedAtMS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return LeaseSlotRecord{}, ErrNotFound
	}
	if err != nil {
		return LeaseSlotRecord{}, err
	}
	rec.MaxRevision = uint64(max(0, maxRev))
	rec.WriterEpoch = uint64(max(0, writerEpoch))
	rec.PolicyRev = uint64(max(0, policyRev))
	rec.Suppressed = suppressedInt != 0
	return rec, nil
}

func (r *Repository) ListLeaseSlots(ctx context.Context, serverID string, activeOnly bool) ([]LeaseSlotRecord, error) {
	if err := r.guardRead(ctx); err != nil {
		return nil, err
	}
	query := `SELECT server_id, slot_id, boot_id, target_kind, target_id, binding_rev, model_scope,
	                 source, reason, constraint_id, action, desired_state, max_revision, writer_epoch,
	                 policy_rev, policy_deadline_ms, lease_expires_at_ms, suppressed, suppressed_reason, updated_at_ms
	          FROM ext_cpa_lease_slots
	          WHERE server_id = ?`
	args := []any{serverID}
	if activeOnly {
		query += ` AND desired_state = ?`
		args = append(args, LeaseStateActive)
	}
	query += ` ORDER BY updated_at_ms DESC, slot_id ASC`
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LeaseSlotRecord
	for rows.Next() {
		var rec LeaseSlotRecord
		var maxRev, writerEpoch, policyRev int64
		var suppressedInt int
		if err := rows.Scan(
			&rec.ServerID, &rec.SlotID, &rec.BootID, &rec.TargetKind, &rec.TargetID, &rec.BindingRev,
			&rec.ModelScope, &rec.Source, &rec.Reason, &rec.ConstraintID, &rec.Action, &rec.DesiredState,
			&maxRev, &writerEpoch, &policyRev, &rec.PolicyDeadlineMS, &rec.LeaseExpiresAtMS,
			&suppressedInt, &rec.SuppressedReason, &rec.UpdatedAtMS,
		); err != nil {
			return nil, err
		}
		rec.MaxRevision = uint64(max(0, maxRev))
		rec.WriterEpoch = uint64(max(0, writerEpoch))
		rec.PolicyRev = uint64(max(0, policyRev))
		rec.Suppressed = suppressedInt != 0
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *Repository) UpdateLeaseSlotSync(
	ctx context.Context,
	serverID, slotID, desiredState string,
	leaseExpiresAtMS int64,
	suppressed bool,
	suppressedReason string,
	nowMS int64,
) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if nowMS == 0 {
		nowMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`UPDATE ext_cpa_lease_slots
		 SET desired_state = ?, lease_expires_at_ms = ?, suppressed = ?, suppressed_reason = ?, updated_at_ms = ?
		 WHERE server_id = ? AND slot_id = ?`,
		desiredState, leaseExpiresAtMS, boolToInt(suppressed), suppressedReason, nowMS, serverID, slotID,
	)
	return err
}

func (r *Repository) MarkMatchingLeaseSlotsRevoked(ctx context.Context, serverID, source, targetKind, targetID string, nowMS int64) (int64, error) {
	if err := r.guardWrite(ctx); err != nil {
		return 0, err
	}
	if nowMS == 0 {
		nowMS = nowMillis()
	}
	var (
		query strings.Builder
		args  []any
	)
	query.WriteString(`UPDATE ext_cpa_lease_slots SET desired_state = ?, lease_expires_at_ms = 0, updated_at_ms = ? WHERE server_id = ? AND desired_state = ?`)
	args = append(args, LeaseStateRevoked, nowMS, serverID, LeaseStateActive)
	if source != "" {
		query.WriteString(` AND source = ?`)
		args = append(args, source)
	}
	if targetKind != "" {
		query.WriteString(` AND target_kind = ?`)
		args = append(args, targetKind)
	}
	if targetID != "" {
		query.WriteString(` AND target_id = ?`)
		args = append(args, targetID)
	}
	res, err := r.db.ExecContext(ctx, query.String(), args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (r *Repository) ListPendingOutbox(ctx context.Context, serverID string, nowMS int64, limit int) ([]LeaseOutboxRecord, error) {
	if err := r.guardRead(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 64
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT server_id, boot_id, slot_id, writer_epoch, revision, op, payload_json,
		        status, attempts, last_error, next_retry_at_ms, acked_at_ms, updated_at_ms
		 FROM ext_cpa_lease_outbox
		 WHERE server_id = ? AND status = ? AND next_retry_at_ms <= ?
		 ORDER BY writer_epoch ASC, revision ASC
		 LIMIT ?`,
		serverID, OutboxStatusPending, nowMS, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LeaseOutboxRecord
	for rows.Next() {
		var rec LeaseOutboxRecord
		var writerEpoch, revision int64
		if err := rows.Scan(
			&rec.ServerID, &rec.BootID, &rec.SlotID, &writerEpoch, &revision,
			&rec.Op, &rec.PayloadJSON, &rec.Status, &rec.Attempts, &rec.LastError,
			&rec.NextRetryAtMS, &rec.AckedAtMS, &rec.UpdatedAtMS,
		); err != nil {
			return nil, err
		}
		rec.WriterEpoch = uint64(max(0, writerEpoch))
		rec.Revision = uint64(max(0, revision))
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *Repository) MarkOutboxStatus(
	ctx context.Context,
	serverID, bootID, slotID string,
	writerEpoch, revision uint64,
	status, lastError string,
	attempts int,
	nextRetryAtMS, ackedAtMS, nowMS int64,
) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if nowMS == 0 {
		nowMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`UPDATE ext_cpa_lease_outbox
		 SET status = ?, attempts = ?, last_error = ?, next_retry_at_ms = ?, acked_at_ms = ?, updated_at_ms = ?
		 WHERE server_id = ? AND boot_id = ? AND slot_id = ? AND writer_epoch = ? AND revision = ?`,
		status, attempts, lastError, nextRetryAtMS, ackedAtMS, nowMS,
		serverID, bootID, slotID, int64(writerEpoch), int64(revision),
	)
	return err
}

func (r *Repository) CancelPendingOutboxPuts(ctx context.Context, serverID, source, targetKind, targetID string, nowMS int64) (int64, error) {
	if err := r.guardWrite(ctx); err != nil {
		return 0, err
	}
	if nowMS == 0 {
		nowMS = nowMillis()
	}
	if source == "" && targetKind == "" && targetID == "" {
		res, err := r.db.ExecContext(ctx,
			`UPDATE ext_cpa_lease_outbox
			 SET status = ?, updated_at_ms = ?
			 WHERE server_id = ? AND status = ? AND op = ?`,
			OutboxStatusCancelled, nowMS, serverID, OutboxStatusPending, OutboxOpPut,
		)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}

	var (
		sub  strings.Builder
		args []any
	)
	args = append(args, OutboxStatusCancelled, nowMS, serverID, OutboxStatusPending, OutboxOpPut, serverID)
	sub.WriteString(`SELECT slot_id FROM ext_cpa_lease_slots WHERE server_id = ?`)
	if source != "" {
		sub.WriteString(` AND source = ?`)
		args = append(args, source)
	}
	if targetKind != "" {
		sub.WriteString(` AND target_kind = ?`)
		args = append(args, targetKind)
	}
	if targetID != "" {
		sub.WriteString(` AND target_id = ?`)
		args = append(args, targetID)
	}
	query := fmt.Sprintf(
		`UPDATE ext_cpa_lease_outbox
		 SET status = ?, updated_at_ms = ?
		 WHERE server_id = ? AND status = ? AND op = ? AND slot_id IN (%s)`,
		sub.String(),
	)
	res, err := r.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- 8. ext_cpa_audit_events ---

func (r *Repository) InsertAuditEvent(ctx context.Context, rec AuditEventRecord) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	rec.DetailJSON = defaultString(rec.DetailJSON, "{}")
	if rec.CreatedAtMS == 0 {
		rec.CreatedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_audit_events
		 (event_id, server_id, category, action, actor_session, target_id, detail_json, created_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.EventID, rec.ServerID, rec.Category, rec.Action, rec.ActorSession,
		rec.TargetID, rec.DetailJSON, rec.CreatedAtMS,
	)
	return err
}

func (r *Repository) ListAuditEvents(ctx context.Context, serverID string, limit int) ([]AuditEventRecord, error) {
	if err := r.guardRead(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT event_id, server_id, category, action, actor_session, target_id, detail_json, created_at_ms
		 FROM ext_cpa_audit_events
		 WHERE server_id = ?
		 ORDER BY created_at_ms DESC
		 LIMIT ?`,
		serverID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEventRecord
	for rows.Next() {
		var rec AuditEventRecord
		if err := rows.Scan(
			&rec.EventID, &rec.ServerID, &rec.Category, &rec.Action,
			&rec.ActorSession, &rec.TargetID, &rec.DetailJSON, &rec.CreatedAtMS,
		); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func defaultString(val, fallback string) string {
	if strings.TrimSpace(val) == "" {
		return fallback
	}
	return val
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func nowMillis() int64 {
	return time.Now().UTC().UnixMilli()
}
