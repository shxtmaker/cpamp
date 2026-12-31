// Package extcodex 实现 Wave 2 Codex Plus 5h 智能激活与 GPT 降智检测的 SQLite 数据仓储，
// 实现 codexcontract.Store 接口，并内置 60s Trial Hold 写冻结安全空读守卫与 IMMEDIATE 事务抢占。
package extcodex

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/sqliteutil"
	modernsqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	defaultQueryLimit      = 100
	maxImmediateTxRetries  = 25
	immediateTxBaseBackoff = 4 * time.Millisecond
)

type statusCodedError struct {
	code int
	msg  string
}

func (e *statusCodedError) Error() string   { return e.msg }
func (e *statusCodedError) HTTPStatus() int { return e.code }

var (
	// ErrTrialHoldUninitialized 表示 Wave 2 扩展表尚未初始化（60s Trial Hold 写冻结期）。
	ErrTrialHoldUninitialized error = &statusCodedError{
		code: 503,
		msg:  "extcodex: ext_cpa wave2 tables not initialized (" + cpaext.TrialHoldUninitializedStatus + ")",
	}

	// ErrWriteFrozen 表示当前进程处于 60s Trial Hold 或启动写冻结，禁止写入。
	ErrWriteFrozen error = &statusCodedError{
		code: 503,
		msg:  "extcodex: ext_cpa wave2 writes are write_frozen during trial_hold",
	}

	errExplicitRollback = errors.New("extcodex: explicit rollback")
)

// Compile-time interface assertion.
var _ codexcontract.Store = (*Repository)(nil)

// Repository 是 codexcontract.Store 的 SQLite 生产实现。
type Repository struct {
	db          *sql.DB
	schemaReady atomic.Bool
}

// New 创建 Wave 2 extcodex SQLite 仓储实例。
func New(db *sql.DB) *Repository {
	return &Repository{db: db}
}

// IsSchemaReady 探测全部 Wave 2 ext_cpa_* 表是否已创建；一旦就绪则原子缓存，避免热路径反复查询 sqlite_master。
func (r *Repository) IsSchemaReady(ctx context.Context) (bool, error) {
	if r == nil || r.db == nil {
		return false, nil
	}
	if r.schemaReady.Load() {
		return true, nil
	}
	ready, err := sqlite.IsExtCPAWave2SchemaReady(ctx, r.db)
	if err != nil {
		return false, err
	}
	if ready {
		r.schemaReady.Store(true)
	}
	return ready, nil
}

// ResetSchemaReadyCache 清空表就绪原子缓存（用于测试或重连）。
func (r *Repository) ResetSchemaReadyCache() {
	if r != nil {
		r.schemaReady.Store(false)
	}
}

// checkReadReady 在每次只读查询前校验 Wave 2 表是否就绪。
// 若未就绪（例如 60s Trial Hold 写冻结跳过建表），返回 (trialHold=true, nil)，严禁抛 SQL no such table 500。
func (r *Repository) checkReadReady(ctx context.Context) (trialHold bool, err error) {
	if r == nil || r.db == nil {
		return true, nil
	}
	ready, err := r.IsSchemaReady(ctx)
	if err != nil {
		return false, err
	}
	if !ready {
		return true, nil
	}
	return false, nil
}

func (r *Repository) guardWrite(ctx context.Context) error {
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return ErrWriteFrozen
	}
	if r == nil || r.db == nil {
		return ErrTrialHoldUninitialized
	}
	ready, err := r.IsSchemaReady(ctx)
	if err != nil {
		return err
	}
	if !ready {
		return ErrTrialHoldUninitialized
	}
	return nil
}

func (r *Repository) withImmediateTx(ctx context.Context, fn func(txCtx context.Context, conn *sql.Conn) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var lastErr error
	for attempt := 0; attempt < maxImmediateTxRetries; attempt++ {
		err := r.execImmediateTxOnce(ctx, fn)
		if err == nil {
			return nil
		}
		if errors.Is(err, errExplicitRollback) {
			return nil
		}
		if !sqliteutil.IsBusyError(err) {
			return err
		}
		lastErr = err
		backoff := immediateTxBaseBackoff * time.Duration(attempt+1)
		if backoff > 50*time.Millisecond {
			backoff = 50 * time.Millisecond
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}

func (r *Repository) execImmediateTxOnce(ctx context.Context, fn func(txCtx context.Context, conn *sql.Conn) error) error {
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
	txCtx := sqliteutil.WithTxActive(ctx)
	if err := fn(txCtx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(txCtx, `COMMIT`); err != nil {
		return err
	}
	committed = true
	return nil
}

// --- Activation Settings & Probe Policy ---

func (r *Repository) GetActivationSettings(ctx context.Context, serverID string) (codexcontract.ActivationSettings, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return codexcontract.ActivationSettings{}, trialHold, err
	}
	var (
		out             codexcontract.ActivationSettings
		emergencyStop   int
		enabled         int
		allowedPlansRaw string
		scheduleCfgRaw  string
		quietHoursRaw   string
		policyRev       int64
	)
	err := r.db.QueryRowContext(ctx,
		`SELECT server_id, emergency_stop, enabled, allowed_plan_types_json, default_schedule_mode,
		        default_schedule_config_json, default_daily_budget, weekly_usage_ceiling_percent,
		        quiet_hours_json, model, reasoning_effort, post_reset_delay_sec, policy_rev, updated_at_ms
		 FROM ext_cpa_codex_activation_settings
		 WHERE server_id = ?`,
		serverID,
	).Scan(
		&out.ServerID, &emergencyStop, &enabled, &allowedPlansRaw, &out.DefaultScheduleMode,
		&scheduleCfgRaw, &out.DefaultDailyBudget, &out.WeeklyUsageCeilingPercent,
		&quietHoursRaw, &out.Model, &out.ReasoningEffort, &out.PostResetDelaySec, &policyRev, &out.UpdatedAtMS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return codexcontract.ActivationSettings{}, false, nil
	}
	if err != nil {
		return codexcontract.ActivationSettings{}, false, err
	}
	out.EmergencyStop = emergencyStop != 0
	out.Enabled = enabled != 0
	out.PolicyRev = uint64(max(0, policyRev))
	if strings.TrimSpace(allowedPlansRaw) != "" {
		_ = json.Unmarshal([]byte(allowedPlansRaw), &out.AllowedPlanTypes)
	}
	if strings.TrimSpace(scheduleCfgRaw) != "" {
		_ = json.Unmarshal([]byte(scheduleCfgRaw), &out.DefaultScheduleConfig)
	}
	if strings.TrimSpace(quietHoursRaw) != "" {
		_ = json.Unmarshal([]byte(quietHoursRaw), &out.QuietHours)
	}
	return out, false, nil
}

func (r *Repository) SaveActivationSettings(ctx context.Context, settings codexcontract.ActivationSettings) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if settings.UpdatedAtMS == 0 {
		settings.UpdatedAtMS = nowMillis()
	}
	allowedPlans := settings.AllowedPlanTypes
	if len(allowedPlans) == 0 {
		allowedPlans = []string{"plus"}
	}
	allowedJSON, err := json.Marshal(allowedPlans)
	if err != nil {
		return fmt.Errorf("marshal allowed_plan_types: %w", err)
	}
	schedJSON, err := json.Marshal(settings.DefaultScheduleConfig)
	if err != nil {
		return fmt.Errorf("marshal default_schedule_config: %w", err)
	}
	quietJSON, err := json.Marshal(settings.QuietHours)
	if err != nil {
		return fmt.Errorf("marshal quiet_hours: %w", err)
	}
	// 注意：ON CONFLICT 更新仅修改激活设置列，绝不覆盖同一行中的 probe_policy_json。
	_, err = r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_codex_activation_settings
		 (server_id, emergency_stop, enabled, allowed_plan_types_json, default_schedule_mode,
		  default_schedule_config_json, default_daily_budget, weekly_usage_ceiling_percent,
		  quiet_hours_json, model, reasoning_effort, post_reset_delay_sec, policy_rev, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(server_id) DO UPDATE SET
		   emergency_stop = excluded.emergency_stop,
		   enabled = excluded.enabled,
		   allowed_plan_types_json = excluded.allowed_plan_types_json,
		   default_schedule_mode = excluded.default_schedule_mode,
		   default_schedule_config_json = excluded.default_schedule_config_json,
		   default_daily_budget = excluded.default_daily_budget,
		   weekly_usage_ceiling_percent = excluded.weekly_usage_ceiling_percent,
		   quiet_hours_json = excluded.quiet_hours_json,
		   model = excluded.model,
		   reasoning_effort = excluded.reasoning_effort,
		   post_reset_delay_sec = excluded.post_reset_delay_sec,
		   policy_rev = excluded.policy_rev,
		   updated_at_ms = excluded.updated_at_ms`,
		settings.ServerID, boolToInt(settings.EmergencyStop), boolToInt(settings.Enabled),
		string(allowedJSON), defaultString(settings.DefaultScheduleMode, codexcontract.ScheduleModeResetFollow),
		string(schedJSON), settings.DefaultDailyBudget, settings.WeeklyUsageCeilingPercent,
		string(quietJSON), defaultString(settings.Model, "gpt-6.3-astra"),
		defaultString(settings.ReasoningEffort, "low"), settings.PostResetDelaySec,
		int64(settings.PolicyRev), settings.UpdatedAtMS,
	)
	return err
}

func (r *Repository) GetProbePolicy(ctx context.Context, serverID string) (codexcontract.ProbePolicyConfig, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return codexcontract.ProbePolicyConfig{}, trialHold, err
	}
	var raw string
	err := r.db.QueryRowContext(ctx,
		`SELECT probe_policy_json FROM ext_cpa_codex_activation_settings WHERE server_id = ?`,
		serverID,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return codexcontract.ProbePolicyConfig{}, false, nil
	}
	if err != nil {
		return codexcontract.ProbePolicyConfig{}, false, err
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return codexcontract.ProbePolicyConfig{}, false, nil
	}
	var policy codexcontract.ProbePolicyConfig
	if err := json.Unmarshal([]byte(trimmed), &policy); err != nil {
		return codexcontract.ProbePolicyConfig{}, false, fmt.Errorf("decode probe_policy_json: %w", err)
	}
	if policy.ServerID == "" {
		policy.ServerID = serverID
	}
	return policy, false, nil
}

func (r *Repository) SaveProbePolicy(ctx context.Context, policy codexcontract.ProbePolicyConfig) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if policy.UpdatedAtMS == 0 {
		policy.UpdatedAtMS = nowMillis()
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return fmt.Errorf("marshal probe_policy: %w", err)
	}
	// 注意：仅写入/更新 probe_policy_json，不破坏已有激活设置列。
	_, err = r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_codex_activation_settings (server_id, probe_policy_json, updated_at_ms)
		 VALUES (?, ?, ?)
		 ON CONFLICT(server_id) DO UPDATE SET
		   probe_policy_json = excluded.probe_policy_json`,
		policy.ServerID, string(raw), policy.UpdatedAtMS,
	)
	return err
}

// --- Account Policies ---

func (r *Repository) ListAccountPolicies(ctx context.Context, serverID string) ([]codexcontract.AccountPolicy, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return nil, trialHold, err
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT server_id, account_id, workspace_id, auth_index, display_name, plan_type, mode,
		        schedule_mode, schedule_config_json, daily_budget, weekly_usage_ceiling_percent,
		        quiet_hours_json, last_confirmed_reset_at_ms, last_window_state, last_checked_at_ms,
		        policy_rev, updated_at_ms
		 FROM ext_cpa_codex_account_policies
		 WHERE server_id = ?
		 ORDER BY account_id ASC`,
		serverID,
	)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	out := make([]codexcontract.AccountPolicy, 0)
	for rows.Next() {
		item, scanErr := scanAccountPolicy(rows)
		if scanErr != nil {
			return nil, false, scanErr
		}
		out = append(out, item)
	}
	return out, false, rows.Err()
}

func (r *Repository) GetAccountPolicy(ctx context.Context, serverID, accountID string) (codexcontract.AccountPolicy, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return codexcontract.AccountPolicy{}, trialHold, err
	}
	row := r.db.QueryRowContext(ctx,
		`SELECT server_id, account_id, workspace_id, auth_index, display_name, plan_type, mode,
		        schedule_mode, schedule_config_json, daily_budget, weekly_usage_ceiling_percent,
		        quiet_hours_json, last_confirmed_reset_at_ms, last_window_state, last_checked_at_ms,
		        policy_rev, updated_at_ms
		 FROM ext_cpa_codex_account_policies
		 WHERE server_id = ? AND account_id = ?`,
		serverID, accountID,
	)
	item, err := scanAccountPolicy(row)
	if errors.Is(err, sql.ErrNoRows) {
		return codexcontract.AccountPolicy{}, false, nil
	}
	if err != nil {
		return codexcontract.AccountPolicy{}, false, err
	}
	return item, false, nil
}

func (r *Repository) UpsertAccountPolicy(ctx context.Context, policy codexcontract.AccountPolicy) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if policy.UpdatedAtMS == 0 {
		policy.UpdatedAtMS = nowMillis()
	}
	policy.Mode = defaultString(policy.Mode, codexcontract.AccountPolicyInherit)
	schedJSON, err := json.Marshal(policy.ScheduleConfig)
	if err != nil {
		return fmt.Errorf("marshal account schedule_config: %w", err)
	}
	quietJSON, err := json.Marshal(policy.QuietHours)
	if err != nil {
		return fmt.Errorf("marshal account quiet_hours: %w", err)
	}
	_, err = r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_codex_account_policies
		 (server_id, account_id, workspace_id, auth_index, display_name, plan_type, mode,
		  schedule_mode, schedule_config_json, daily_budget, weekly_usage_ceiling_percent,
		  quiet_hours_json, last_confirmed_reset_at_ms, last_window_state, last_checked_at_ms,
		  policy_rev, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(server_id, account_id) DO UPDATE SET
		   workspace_id = CASE WHEN excluded.workspace_id != '' THEN excluded.workspace_id ELSE ext_cpa_codex_account_policies.workspace_id END,
		   auth_index = CASE WHEN excluded.auth_index != '' THEN excluded.auth_index ELSE ext_cpa_codex_account_policies.auth_index END,
		   display_name = CASE WHEN excluded.display_name != '' THEN excluded.display_name ELSE ext_cpa_codex_account_policies.display_name END,
		   plan_type = CASE WHEN excluded.plan_type != '' THEN excluded.plan_type ELSE ext_cpa_codex_account_policies.plan_type END,
		   mode = excluded.mode,
		   schedule_mode = excluded.schedule_mode,
		   schedule_config_json = excluded.schedule_config_json,
		   daily_budget = excluded.daily_budget,
		   weekly_usage_ceiling_percent = excluded.weekly_usage_ceiling_percent,
		   quiet_hours_json = excluded.quiet_hours_json,
		   last_confirmed_reset_at_ms = CASE WHEN excluded.last_confirmed_reset_at_ms > 0 THEN excluded.last_confirmed_reset_at_ms ELSE ext_cpa_codex_account_policies.last_confirmed_reset_at_ms END,
		   last_window_state = CASE WHEN excluded.last_window_state != '' THEN excluded.last_window_state ELSE ext_cpa_codex_account_policies.last_window_state END,
		   last_checked_at_ms = CASE WHEN excluded.last_checked_at_ms > 0 THEN excluded.last_checked_at_ms ELSE ext_cpa_codex_account_policies.last_checked_at_ms END,
		   policy_rev = excluded.policy_rev,
		   updated_at_ms = excluded.updated_at_ms`,
		policy.ServerID, policy.AccountID, policy.WorkspaceID, policy.AuthIndex, policy.DisplayName,
		policy.PlanType, policy.Mode, policy.ScheduleMode, string(schedJSON), policy.DailyBudget,
		policy.WeeklyUsageCeilingPercent, string(quietJSON), policy.LastConfirmedResetAtMS,
		policy.LastWindowState, policy.LastCheckedAtMS, int64(policy.PolicyRev), policy.UpdatedAtMS,
	)
	return err
}

func (r *Repository) UpdateAccountConfirmedAnchor(ctx context.Context, serverID, accountID, windowState string, confirmedResetAtMS, checkedAtMS int64) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	nowMS := checkedAtMS
	if nowMS <= 0 {
		nowMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_codex_account_policies
		 (server_id, account_id, mode, last_confirmed_reset_at_ms, last_window_state, last_checked_at_ms, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(server_id, account_id) DO UPDATE SET
		   last_confirmed_reset_at_ms = CASE WHEN excluded.last_confirmed_reset_at_ms > 0 THEN excluded.last_confirmed_reset_at_ms ELSE ext_cpa_codex_account_policies.last_confirmed_reset_at_ms END,
		   last_window_state = CASE WHEN excluded.last_window_state != '' THEN excluded.last_window_state ELSE ext_cpa_codex_account_policies.last_window_state END,
		   last_checked_at_ms = excluded.last_checked_at_ms,
		   updated_at_ms = excluded.updated_at_ms`,
		serverID, accountID, codexcontract.AccountPolicyInherit, confirmedResetAtMS, windowState, nowMS, nowMS,
	)
	return err
}

// --- Activation Logs & Atomic Dispatch Claim ---

// ClaimActivationDispatch 在 SQLite BEGIN IMMEDIATE 事务中执行三步原子抢占：
//  1. 检查 ext_cpa_task_budgets 日预算（used_count >= limit_count 则回滚并返回 BudgetExhausted=true）；
//  2. 向 ext_cpa_codex_activation_logs 写入非空 dedupe_key 且 status='dispatching' 的记录，唯一索引冲突则回滚并返回 DuplicateCycle=true 与已有记录；
//  3. 原子递增 ext_cpa_task_budgets 并提交，确保任何网络发送发生前已完成持久化防重。
func (r *Repository) ClaimActivationDispatch(ctx context.Context, input codexcontract.ClaimActivationDispatchInput) (codexcontract.ClaimActivationDispatchResult, error) {
	if err := r.guardWrite(ctx); err != nil {
		return codexcontract.ClaimActivationDispatchResult{}, err
	}
	entry := input.Log
	entry.BillingDomain = defaultString(entry.BillingDomain, "codex")
	entry.WindowScope = defaultString(entry.WindowScope, "5h")
	if strings.TrimSpace(entry.DedupeKey) == "" {
		entry.DedupeKey = fmt.Sprintf("%s|%s|%s|%s|%s",
			entry.BillingDomain, entry.AccountID, entry.WorkspaceID, entry.WindowScope, entry.CycleBucket)
	}
	if strings.TrimSpace(entry.LogID) == "" {
		return codexcontract.ClaimActivationDispatchResult{}, errors.New("extcodex: activation log_id is required")
	}
	if strings.TrimSpace(entry.ServerID) == "" || strings.TrimSpace(entry.AccountID) == "" {
		return codexcontract.ClaimActivationDispatchResult{}, errors.New("extcodex: server_id and account_id are required")
	}
	nowMS := entry.CreatedAtMS
	if nowMS <= 0 {
		nowMS = nowMillis()
		entry.CreatedAtMS = nowMS
	}
	if entry.UpdatedAtMS <= 0 {
		entry.UpdatedAtMS = nowMS
	}
	entry.Status = codexcontract.ActivationStatusDispatching

	var res codexcontract.ClaimActivationDispatchResult
	txErr := r.withImmediateTx(ctx, func(txCtx context.Context, conn *sql.Conn) error {
		// 0. 原子拦截该账号尚未收敛的 dispatching / uncertain 飞行任务，防止跨 5h 墙钟桶边界并发重发新 run_id。
		if unresolved, uErr := queryUnresolvedActivationLogConn(txCtx, conn, entry.ServerID, entry.AccountID); uErr == nil {
			existingCopy := unresolved
			var curUsed int
			_ = conn.QueryRowContext(txCtx,
				`SELECT used_count FROM ext_cpa_task_budgets
				 WHERE server_id = ? AND task_kind = 'activation' AND target_id = ? AND bucket_key = ?`,
				entry.ServerID, entry.AccountID, input.DailyBucket,
			).Scan(&curUsed)
			res = codexcontract.ClaimActivationDispatchResult{
				Claimed:        false,
				DuplicateCycle: true,
				DailyUsed:      curUsed,
				ExistingLog:    &existingCopy,
			}
			return errExplicitRollback
		} else if !errors.Is(uErr, sql.ErrNoRows) {
			return uErr
		}

		// 1. 检查日预算
		var usedCount, storedLimit int
		budgetErr := conn.QueryRowContext(txCtx,
			`SELECT used_count, limit_count FROM ext_cpa_task_budgets
			 WHERE server_id = ? AND task_kind = 'activation' AND target_id = ? AND bucket_key = ?`,
			entry.ServerID, entry.AccountID, input.DailyBucket,
		).Scan(&usedCount, &storedLimit)
		if budgetErr != nil && !errors.Is(budgetErr, sql.ErrNoRows) {
			return budgetErr
		}
		effectiveLimit := input.DailyLimit
		if effectiveLimit <= 0 && storedLimit > 0 {
			effectiveLimit = storedLimit
		}
		if effectiveLimit > 0 && usedCount >= effectiveLimit {
			res = codexcontract.ClaimActivationDispatchResult{
				Claimed:         false,
				BudgetExhausted: true,
				DailyUsed:       usedCount,
			}
			return errExplicitRollback
		}

		// 2. 写入 status='dispatching' 与非空 dedupe_key，依赖唯一索引防并发重发
		_, insErr := conn.ExecContext(txCtx,
			`INSERT INTO ext_cpa_codex_activation_logs
			 (log_id, server_id, billing_domain, account_id, workspace_id, window_scope, cycle_bucket,
			  dedupe_key, run_id, step_id, trigger_source, schedule_mode, window_state, status,
			  skip_reason, error_code, error_message, observed_used_percent, observed_reset_at_ms,
			  confirmed_reset_at_ms, weekly_used_percent, latency_ms, input_tokens, output_tokens,
			  created_at_ms, updated_at_ms)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			entry.LogID, entry.ServerID, entry.BillingDomain, entry.AccountID, entry.WorkspaceID,
			entry.WindowScope, entry.CycleBucket, entry.DedupeKey, entry.RunID, entry.StepID,
			entry.TriggerSource, entry.ScheduleMode, entry.WindowState, entry.Status,
			entry.SkipReason, entry.ErrorCode, entry.ErrorMessage,
			nullFloat64(entry.ObservedUsedPercent), entry.ObservedResetAtMS, entry.ConfirmedResetAtMS,
			nullFloat64(entry.WeeklyUsedPercent), entry.LatencyMS, entry.InputTokens, entry.OutputTokens,
			entry.CreatedAtMS, entry.UpdatedAtMS,
		)
		if insErr != nil {
			if isSQLiteUniqueConstraintError(insErr) {
				existing, findErr := queryActivationLogByDedupeConn(txCtx, conn, entry.ServerID, entry.DedupeKey)
				if findErr != nil && !errors.Is(findErr, sql.ErrNoRows) {
					return findErr
				}
				var existingPtr *codexcontract.ActivationLog
				if findErr == nil {
					existingCopy := existing
					existingPtr = &existingCopy
				}
				res = codexcontract.ClaimActivationDispatchResult{
					Claimed:        false,
					DuplicateCycle: true,
					DailyUsed:      usedCount,
					ExistingLog:    existingPtr,
				}
				return errExplicitRollback
			}
			return insErr
		}

		// 3. 原子递增日预算并提交
		nextUsed := usedCount + 1
		limitToStore := effectiveLimit
		if limitToStore <= 0 {
			limitToStore = storedLimit
		}
		_, budUpsertErr := conn.ExecContext(txCtx,
			`INSERT INTO ext_cpa_task_budgets
			 (server_id, task_kind, target_id, bucket_key, used_count, limit_count, updated_at_ms)
			 VALUES (?, 'activation', ?, ?, ?, ?, ?)
			 ON CONFLICT(server_id, task_kind, target_id, bucket_key) DO UPDATE SET
			   used_count = ext_cpa_task_budgets.used_count + 1,
			   limit_count = excluded.limit_count,
			   updated_at_ms = excluded.updated_at_ms`,
			entry.ServerID, entry.AccountID, input.DailyBucket, nextUsed, limitToStore, nowMS,
		)
		if budUpsertErr != nil {
			return budUpsertErr
		}
		res = codexcontract.ClaimActivationDispatchResult{
			Claimed:   true,
			DailyUsed: nextUsed,
		}
		return nil
	})
	if txErr != nil {
		return codexcontract.ClaimActivationDispatchResult{}, txErr
	}
	return res, nil
}

func (r *Repository) UpdateActivationLog(ctx context.Context, entry codexcontract.ActivationLog) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if entry.UpdatedAtMS <= 0 {
		entry.UpdatedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`UPDATE ext_cpa_codex_activation_logs
		 SET run_id = CASE WHEN ? != '' THEN ? ELSE run_id END,
		     step_id = CASE WHEN ? != '' THEN ? ELSE step_id END,
		     window_state = CASE WHEN ? != '' THEN ? ELSE window_state END,
		     status = ?,
		     skip_reason = ?,
		     error_code = ?,
		     error_message = ?,
		     observed_used_percent = COALESCE(?, observed_used_percent),
		     observed_reset_at_ms = CASE WHEN ? > 0 THEN ? ELSE observed_reset_at_ms END,
		     confirmed_reset_at_ms = CASE WHEN ? > 0 THEN ? ELSE confirmed_reset_at_ms END,
		     weekly_used_percent = COALESCE(?, weekly_used_percent),
		     latency_ms = CASE WHEN ? > 0 THEN ? ELSE latency_ms END,
		     input_tokens = CASE WHEN ? > 0 THEN ? ELSE input_tokens END,
		     output_tokens = CASE WHEN ? > 0 THEN ? ELSE output_tokens END,
		     updated_at_ms = ?
		 WHERE log_id = ?`,
		entry.RunID, entry.RunID,
		entry.StepID, entry.StepID,
		entry.WindowState, entry.WindowState,
		entry.Status, entry.SkipReason, entry.ErrorCode, entry.ErrorMessage,
		nullFloat64(entry.ObservedUsedPercent),
		entry.ObservedResetAtMS, entry.ObservedResetAtMS,
		entry.ConfirmedResetAtMS, entry.ConfirmedResetAtMS,
		nullFloat64(entry.WeeklyUsedPercent),
		entry.LatencyMS, entry.LatencyMS,
		entry.InputTokens, entry.InputTokens,
		entry.OutputTokens, entry.OutputTokens,
		entry.UpdatedAtMS, entry.LogID,
	)
	return err
}

func (r *Repository) InsertActivationSkipLog(ctx context.Context, entry codexcontract.ActivationLog) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	entry.BillingDomain = defaultString(entry.BillingDomain, "codex")
	entry.WindowScope = defaultString(entry.WindowScope, "5h")
	if entry.Status == "" {
		entry.Status = codexcontract.ActivationStatusSkipped
	}
	if entry.CreatedAtMS <= 0 {
		entry.CreatedAtMS = nowMillis()
	}
	if entry.UpdatedAtMS <= 0 {
		entry.UpdatedAtMS = entry.CreatedAtMS
	}
	// 跳过日志使用 NULL dedupe_key，避免污染唯一去重索引。
	var dedupeKey sql.NullString
	if strings.TrimSpace(entry.DedupeKey) != "" {
		dedupeKey = sql.NullString{String: entry.DedupeKey, Valid: true}
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_codex_activation_logs
		 (log_id, server_id, billing_domain, account_id, workspace_id, window_scope, cycle_bucket,
		  dedupe_key, run_id, step_id, trigger_source, schedule_mode, window_state, status,
		  skip_reason, error_code, error_message, observed_used_percent, observed_reset_at_ms,
		  confirmed_reset_at_ms, weekly_used_percent, latency_ms, input_tokens, output_tokens,
		  created_at_ms, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.LogID, entry.ServerID, entry.BillingDomain, entry.AccountID, entry.WorkspaceID,
		entry.WindowScope, entry.CycleBucket, dedupeKey, entry.RunID, entry.StepID,
		entry.TriggerSource, entry.ScheduleMode, entry.WindowState, entry.Status,
		entry.SkipReason, entry.ErrorCode, entry.ErrorMessage,
		nullFloat64(entry.ObservedUsedPercent), entry.ObservedResetAtMS, entry.ConfirmedResetAtMS,
		nullFloat64(entry.WeeklyUsedPercent), entry.LatencyMS, entry.InputTokens, entry.OutputTokens,
		entry.CreatedAtMS, entry.UpdatedAtMS,
	)
	return err
}

func (r *Repository) ListActivationLogs(ctx context.Context, serverID, accountID string, limit int) ([]codexcontract.ActivationLog, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return nil, trialHold, err
	}
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	var (
		query strings.Builder
		args  []any
	)
	query.WriteString(
		`SELECT log_id, server_id, billing_domain, account_id, workspace_id, window_scope, cycle_bucket,
		        dedupe_key, run_id, step_id, trigger_source, schedule_mode, window_state, status,
		        skip_reason, error_code, error_message, observed_used_percent, observed_reset_at_ms,
		        confirmed_reset_at_ms, weekly_used_percent, latency_ms, input_tokens, output_tokens,
		        created_at_ms, updated_at_ms
		 FROM ext_cpa_codex_activation_logs
		 WHERE server_id = ?`,
	)
	args = append(args, serverID)
	if strings.TrimSpace(accountID) != "" {
		query.WriteString(` AND account_id = ?`)
		args = append(args, accountID)
	}
	query.WriteString(` ORDER BY created_at_ms DESC, log_id DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]codexcontract.ActivationLog, 0)
	for rows.Next() {
		item, scanErr := scanActivationLog(rows)
		if scanErr != nil {
			return nil, false, scanErr
		}
		out = append(out, item)
	}
	return out, false, rows.Err()
}

func (r *Repository) FindLatestConfirmedResetAtMS(ctx context.Context, serverID, accountID string) (int64, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return 0, trialHold, err
	}
	var latestLog sql.NullInt64
	if err := r.db.QueryRowContext(ctx,
		`SELECT MAX(confirmed_reset_at_ms)
		 FROM ext_cpa_codex_activation_logs
		 WHERE server_id = ? AND account_id = ? AND status = ? AND confirmed_reset_at_ms > 0`,
		serverID, accountID, codexcontract.ActivationStatusConfirmed,
	).Scan(&latestLog); err != nil {
		return 0, false, err
	}
	var latestPolicy sql.NullInt64
	if err := r.db.QueryRowContext(ctx,
		`SELECT last_confirmed_reset_at_ms
		 FROM ext_cpa_codex_account_policies
		 WHERE server_id = ? AND account_id = ?`,
		serverID, accountID,
	).Scan(&latestPolicy); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	best := int64(0)
	if latestLog.Valid && latestLog.Int64 > best {
		best = latestLog.Int64
	}
	if latestPolicy.Valid && latestPolicy.Int64 > best {
		best = latestPolicy.Int64
	}
	return best, false, nil
}

func (r *Repository) ListUncertainActivationLogs(ctx context.Context, serverID string, limit int) ([]codexcontract.ActivationLog, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return nil, trialHold, err
	}
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	// 同时返回 status='uncertain' 与崩溃遗留的 status='dispatching' 记录，确保均能按原 run_id 对账收敛，绝不新发 run_id。
	rows, err := r.db.QueryContext(ctx,
		`SELECT log_id, server_id, billing_domain, account_id, workspace_id, window_scope, cycle_bucket,
		        dedupe_key, run_id, step_id, trigger_source, schedule_mode, window_state, status,
		        skip_reason, error_code, error_message, observed_used_percent, observed_reset_at_ms,
		        confirmed_reset_at_ms, weekly_used_percent, latency_ms, input_tokens, output_tokens,
		        created_at_ms, updated_at_ms
		 FROM ext_cpa_codex_activation_logs
		 WHERE server_id = ? AND status IN (?, ?)
		 ORDER BY created_at_ms ASC, log_id ASC
		 LIMIT ?`,
		serverID, codexcontract.ActivationStatusUncertain, codexcontract.ActivationStatusDispatching, limit,
	)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]codexcontract.ActivationLog, 0)
	for rows.Next() {
		item, scanErr := scanActivationLog(rows)
		if scanErr != nil {
			return nil, false, scanErr
		}
		out = append(out, item)
	}
	return out, false, rows.Err()
}

// --- Task Budgets & Steps ---

func (r *Repository) GetTaskBudget(ctx context.Context, serverID, taskKind, targetID, bucketKey string) (codexcontract.TaskBudgetRecord, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return codexcontract.TaskBudgetRecord{}, trialHold, err
	}
	var rec codexcontract.TaskBudgetRecord
	err := r.db.QueryRowContext(ctx,
		`SELECT server_id, task_kind, target_id, bucket_key, used_count, limit_count, updated_at_ms
		 FROM ext_cpa_task_budgets
		 WHERE server_id = ? AND task_kind = ? AND target_id = ? AND bucket_key = ?`,
		serverID, taskKind, targetID, bucketKey,
	).Scan(&rec.ServerID, &rec.TaskKind, &rec.TargetID, &rec.BucketKey, &rec.UsedCount, &rec.LimitCount, &rec.UpdatedAtMS)
	if errors.Is(err, sql.ErrNoRows) {
		return codexcontract.TaskBudgetRecord{}, false, nil
	}
	if err != nil {
		return codexcontract.TaskBudgetRecord{}, false, err
	}
	return rec, false, nil
}

// ReserveTaskBudget 在 BEGIN IMMEDIATE 事务中原子校验并递增探针/激活的小时或日预算桶。
func (r *Repository) ReserveTaskBudget(ctx context.Context, serverID, taskKind, targetID, bucketKey string, limit int, nowMS int64) (bool, int, error) {
	if err := r.guardWrite(ctx); err != nil {
		return false, 0, err
	}
	if nowMS <= 0 {
		nowMS = nowMillis()
	}
	var (
		claimed bool
		used    int
	)
	txErr := r.withImmediateTx(ctx, func(txCtx context.Context, conn *sql.Conn) error {
		var curUsed, curLimit int
		err := conn.QueryRowContext(txCtx,
			`SELECT used_count, limit_count FROM ext_cpa_task_budgets
			 WHERE server_id = ? AND task_kind = ? AND target_id = ? AND bucket_key = ?`,
			serverID, taskKind, targetID, bucketKey,
		).Scan(&curUsed, &curLimit)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		effectiveLimit := limit
		if effectiveLimit <= 0 && curLimit > 0 {
			effectiveLimit = curLimit
		}
		if effectiveLimit > 0 && curUsed >= effectiveLimit {
			claimed = false
			used = curUsed
			return errExplicitRollback
		}
		nextUsed := curUsed + 1
		_, err = conn.ExecContext(txCtx,
			`INSERT INTO ext_cpa_task_budgets
			 (server_id, task_kind, target_id, bucket_key, used_count, limit_count, updated_at_ms)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(server_id, task_kind, target_id, bucket_key) DO UPDATE SET
			   used_count = ext_cpa_task_budgets.used_count + 1,
			   limit_count = excluded.limit_count,
			   updated_at_ms = excluded.updated_at_ms`,
			serverID, taskKind, targetID, bucketKey, nextUsed, effectiveLimit, nowMS,
		)
		if err != nil {
			return err
		}
		claimed = true
		used = nextUsed
		return nil
	})
	if txErr != nil {
		return false, 0, txErr
	}
	return claimed, used, nil
}

func (r *Repository) UpsertTaskStep(ctx context.Context, step codexcontract.TaskStepRecord) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if step.StartedAtMS <= 0 {
		step.StartedAtMS = nowMillis()
	}
	if step.UpdatedAtMS <= 0 {
		step.UpdatedAtMS = nowMillis()
	}
	step.ResultJSON = defaultString(step.ResultJSON, "{}")
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_task_steps
		 (server_id, run_id, step_id, task_kind, target_kind, target_id, binding_rev, template_version,
		  status, inner_http_status, error_code, error_message, result_json, started_at_ms, finished_at_ms, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(server_id, run_id, step_id) DO UPDATE SET
		   task_kind = excluded.task_kind,
		   target_kind = excluded.target_kind,
		   target_id = excluded.target_id,
		   binding_rev = excluded.binding_rev,
		   template_version = excluded.template_version,
		   status = excluded.status,
		   inner_http_status = excluded.inner_http_status,
		   error_code = excluded.error_code,
		   error_message = excluded.error_message,
		   result_json = excluded.result_json,
		   finished_at_ms = excluded.finished_at_ms,
		   updated_at_ms = excluded.updated_at_ms`,
		step.ServerID, step.RunID, step.StepID, step.TaskKind, step.TargetKind, step.TargetID,
		step.BindingRev, step.TemplateVersion, step.Status, step.InnerHTTPStatus,
		step.ErrorCode, step.ErrorMessage, step.ResultJSON, step.StartedAtMS, step.FinishedAtMS, step.UpdatedAtMS,
	)
	return err
}

func (r *Repository) GetTaskStep(ctx context.Context, serverID, runID, stepID string) (codexcontract.TaskStepRecord, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return codexcontract.TaskStepRecord{}, trialHold, err
	}
	var step codexcontract.TaskStepRecord
	err := r.db.QueryRowContext(ctx,
		`SELECT server_id, run_id, step_id, task_kind, target_kind, target_id, binding_rev, template_version,
		        status, inner_http_status, error_code, error_message, result_json, started_at_ms, finished_at_ms, updated_at_ms
		 FROM ext_cpa_task_steps
		 WHERE server_id = ? AND run_id = ? AND step_id = ?`,
		serverID, runID, stepID,
	).Scan(
		&step.ServerID, &step.RunID, &step.StepID, &step.TaskKind, &step.TargetKind, &step.TargetID,
		&step.BindingRev, &step.TemplateVersion, &step.Status, &step.InnerHTTPStatus,
		&step.ErrorCode, &step.ErrorMessage, &step.ResultJSON, &step.StartedAtMS, &step.FinishedAtMS, &step.UpdatedAtMS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return codexcontract.TaskStepRecord{}, false, nil
	}
	if err != nil {
		return codexcontract.TaskStepRecord{}, false, err
	}
	return step, false, nil
}

// --- ObservationSink: Response Observations & Task Cost Items ---

func (r *Repository) RecordResponseObservation(ctx context.Context, obs codexcontract.ResponseObservationRecord) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if obs.SchemaVersion <= 0 {
		obs.SchemaVersion = 1
	}
	if obs.TrafficKind == "" {
		obs.TrafficKind = "business"
	}
	if obs.RequestTopPSource == "" {
		obs.RequestTopPSource = "default"
	}
	if obs.ObservedAtMS <= 0 {
		obs.ObservedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_response_observations
		 (server_id, boot_id, attempt_id, logical_request_id, traffic_kind, target_kind, target_id,
		  auth_id, auth_index, provider, model, response_model, transport, schema_version,
		  request_top_p, request_top_p_source, response_top_p, top_p_comparable, top_p_anomalous,
		  service_tier, safety_buffering_enabled, safety_buffering_faster_model, cf_ray, cf_ray_pop,
		  http_status, observed_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(server_id, boot_id, attempt_id) DO NOTHING`,
		obs.ServerID, obs.BootID, obs.AttemptID, obs.LogicalRequestID, obs.TrafficKind,
		obs.TargetKind, obs.TargetID, obs.AuthID, obs.AuthIndex, obs.Provider, obs.Model,
		obs.ResponseModel, obs.Transport, obs.SchemaVersion,
		nullFloat64(obs.RequestTopP), obs.RequestTopPSource, nullFloat64(obs.ResponseTopP),
		boolToInt(obs.TopPComparable), boolToInt(obs.TopPAnomalous),
		obs.ServiceTier, nullBoolInt(obs.SafetyBufferingEnabled), obs.SafetyBufferingFastModel,
		obs.CFRay, obs.CFRayPop, obs.HTTPStatus, obs.ObservedAtMS,
	)
	return err
}

func (r *Repository) RecordTaskCostItem(ctx context.Context, item codexcontract.TaskCostItemRecord) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if item.CreatedAtMS <= 0 {
		item.CreatedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_task_cost_items
		 (item_id, server_id, boot_id, traffic_kind, run_id, step_id, attempt_id, target_kind, target_id,
		  model, input_tokens, output_tokens, reasoning_tokens, total_tokens, latency_ms, http_status, created_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(item_id) DO NOTHING`,
		item.ItemID, item.ServerID, item.BootID, item.TrafficKind, item.RunID, item.StepID,
		item.AttemptID, item.TargetKind, item.TargetID, item.Model,
		item.InputTokens, item.OutputTokens, item.ReasoningTokens, item.TotalTokens,
		item.LatencyMS, item.HTTPStatus, item.CreatedAtMS,
	)
	return err
}

// --- Probe Runs, Observations & Coverage Windows ---

func (r *Repository) UpsertProbeRun(ctx context.Context, run codexcontract.ProbeRunRecord) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if run.StartedAtMS <= 0 {
		run.StartedAtMS = nowMillis()
	}
	if run.UpdatedAtMS <= 0 {
		run.UpdatedAtMS = nowMillis()
	}
	run.TriggerSource = defaultString(run.TriggerSource, "manual")
	run.Verdict = defaultString(run.Verdict, codexcontract.ProbeVerdictUnknown)
	detailJSON := encodeProbeRunDetailJSON(run.DetailJSON, run.SuppressedReason)

	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_codex_probe_runs
		 (run_id, server_id, boot_id, target_kind, target_id, binding_rev, display_name, model,
		  trigger_source, status, verdict, text_step_status, text_top_p, text_top_p_ok,
		  text_latency_ms, text_input_tokens, text_output_tokens, audio_capable, audio_step_status,
		  audio_reply, audio_http_status, audio_latency_ms, audio_input_tokens, audio_output_tokens,
		  response_model, service_tier, safety_buffering_enabled, safety_buffering_faster_model,
		  cf_ray, cf_ray_pop, action_taken, detail_json, started_at_ms, finished_at_ms, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(run_id) DO UPDATE SET
		   boot_id = excluded.boot_id,
		   binding_rev = excluded.binding_rev,
		   display_name = excluded.display_name,
		   model = excluded.model,
		   status = excluded.status,
		   verdict = excluded.verdict,
		   text_step_status = excluded.text_step_status,
		   text_top_p = excluded.text_top_p,
		   text_top_p_ok = excluded.text_top_p_ok,
		   text_latency_ms = excluded.text_latency_ms,
		   text_input_tokens = excluded.text_input_tokens,
		   text_output_tokens = excluded.text_output_tokens,
		   audio_capable = excluded.audio_capable,
		   audio_step_status = excluded.audio_step_status,
		   audio_reply = excluded.audio_reply,
		   audio_http_status = excluded.audio_http_status,
		   audio_latency_ms = excluded.audio_latency_ms,
		   audio_input_tokens = excluded.audio_input_tokens,
		   audio_output_tokens = excluded.audio_output_tokens,
		   response_model = excluded.response_model,
		   service_tier = excluded.service_tier,
		   safety_buffering_enabled = excluded.safety_buffering_enabled,
		   safety_buffering_faster_model = excluded.safety_buffering_faster_model,
		   cf_ray = excluded.cf_ray,
		   cf_ray_pop = excluded.cf_ray_pop,
		   action_taken = excluded.action_taken,
		   detail_json = excluded.detail_json,
		   finished_at_ms = excluded.finished_at_ms,
		   updated_at_ms = excluded.updated_at_ms`,
		run.RunID, run.ServerID, run.BootID, run.TargetKind, run.TargetID, run.BindingRev,
		run.DisplayName, run.Model, run.TriggerSource, run.Status, run.Verdict,
		run.TextStepStatus, nullFloat64(run.TextTopP), nullBoolInt(run.TextTopPOk),
		run.TextLatencyMS, run.TextInputTokens, run.TextOutputTokens,
		boolToInt(run.AudioCapable), run.AudioStepStatus, run.AudioReply, run.AudioHTTPStatus,
		run.AudioLatencyMS, run.AudioInputTokens, run.AudioOutputTokens,
		run.ResponseModel, run.ServiceTier, nullBoolInt(run.SafetyBufferingEnabled),
		run.SafetyBufferingFastModel, run.CFRay, run.CFRayPop, run.ActionTaken, detailJSON,
		run.StartedAtMS, run.FinishedAtMS, run.UpdatedAtMS,
	)
	return err
}

func (r *Repository) GetProbeRun(ctx context.Context, serverID, runID string) (codexcontract.ProbeRunRecord, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return codexcontract.ProbeRunRecord{}, trialHold, err
	}
	row := r.db.QueryRowContext(ctx,
		`SELECT run_id, server_id, boot_id, target_kind, target_id, binding_rev, display_name, model,
		        trigger_source, status, verdict, text_step_status, text_top_p, text_top_p_ok,
		        text_latency_ms, text_input_tokens, text_output_tokens, audio_capable, audio_step_status,
		        audio_reply, audio_http_status, audio_latency_ms, audio_input_tokens, audio_output_tokens,
		        response_model, service_tier, safety_buffering_enabled, safety_buffering_faster_model,
		        cf_ray, cf_ray_pop, action_taken, detail_json, started_at_ms, finished_at_ms, updated_at_ms
		 FROM ext_cpa_codex_probe_runs
		 WHERE server_id = ? AND run_id = ?`,
		serverID, runID,
	)
	rec, err := scanProbeRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return codexcontract.ProbeRunRecord{}, false, nil
	}
	if err != nil {
		return codexcontract.ProbeRunRecord{}, false, err
	}
	return rec, false, nil
}

func (r *Repository) ListProbeRuns(ctx context.Context, serverID, targetID string, sinceMS int64, limit int) ([]codexcontract.ProbeRunRecord, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return nil, trialHold, err
	}
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	var (
		query strings.Builder
		args  []any
	)
	query.WriteString(
		`SELECT run_id, server_id, boot_id, target_kind, target_id, binding_rev, display_name, model,
		        trigger_source, status, verdict, text_step_status, text_top_p, text_top_p_ok,
		        text_latency_ms, text_input_tokens, text_output_tokens, audio_capable, audio_step_status,
		        audio_reply, audio_http_status, audio_latency_ms, audio_input_tokens, audio_output_tokens,
		        response_model, service_tier, safety_buffering_enabled, safety_buffering_faster_model,
		        cf_ray, cf_ray_pop, action_taken, detail_json, started_at_ms, finished_at_ms, updated_at_ms
		 FROM ext_cpa_codex_probe_runs
		 WHERE server_id = ?`,
	)
	args = append(args, serverID)
	if strings.TrimSpace(targetID) != "" {
		query.WriteString(` AND target_id = ?`)
		args = append(args, targetID)
	}
	if sinceMS > 0 {
		query.WriteString(` AND started_at_ms >= ?`)
		args = append(args, sinceMS)
	}
	query.WriteString(` ORDER BY started_at_ms DESC, run_id DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]codexcontract.ProbeRunRecord, 0)
	for rows.Next() {
		item, scanErr := scanProbeRun(rows)
		if scanErr != nil {
			return nil, false, scanErr
		}
		out = append(out, item)
	}
	return out, false, rows.Err()
}

func (r *Repository) ListResponseObservations(ctx context.Context, serverID, targetID string, sinceMS int64, limit int) ([]codexcontract.ResponseObservationRecord, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return nil, trialHold, err
	}
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	var (
		query strings.Builder
		args  []any
	)
	query.WriteString(
		`SELECT server_id, boot_id, attempt_id, logical_request_id, traffic_kind, target_kind, target_id,
		        auth_id, auth_index, provider, model, response_model, transport, schema_version,
		        request_top_p, request_top_p_source, response_top_p, top_p_comparable, top_p_anomalous,
		        service_tier, safety_buffering_enabled, safety_buffering_faster_model, cf_ray, cf_ray_pop,
		        http_status, observed_at_ms
		 FROM ext_cpa_response_observations
		 WHERE server_id = ?`,
	)
	args = append(args, serverID)
	if strings.TrimSpace(targetID) != "" {
		query.WriteString(` AND (target_id = ? OR auth_id = ? OR auth_index = ?)`)
		args = append(args, targetID, targetID, targetID)
	}
	if sinceMS > 0 {
		query.WriteString(` AND observed_at_ms >= ?`)
		args = append(args, sinceMS)
	}
	query.WriteString(` ORDER BY observed_at_ms DESC, attempt_id DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]codexcontract.ResponseObservationRecord, 0)
	for rows.Next() {
		var (
			rec            codexcontract.ResponseObservationRecord
			reqTopP        sql.NullFloat64
			respTopP       sql.NullFloat64
			topPComparable int
			topPAnomalous  int
			safetyBuf      sql.NullInt64
		)
		if err := rows.Scan(
			&rec.ServerID, &rec.BootID, &rec.AttemptID, &rec.LogicalRequestID, &rec.TrafficKind,
			&rec.TargetKind, &rec.TargetID, &rec.AuthID, &rec.AuthIndex, &rec.Provider, &rec.Model,
			&rec.ResponseModel, &rec.Transport, &rec.SchemaVersion,
			&reqTopP, &rec.RequestTopPSource, &respTopP, &topPComparable, &topPAnomalous,
			&rec.ServiceTier, &safetyBuf, &rec.SafetyBufferingFastModel, &rec.CFRay, &rec.CFRayPop,
			&rec.HTTPStatus, &rec.ObservedAtMS,
		); err != nil {
			return nil, false, err
		}
		rec.RequestTopP = floatPtrFromNull(reqTopP)
		rec.ResponseTopP = floatPtrFromNull(respTopP)
		rec.TopPComparable = topPComparable != 0
		rec.TopPAnomalous = topPAnomalous != 0
		rec.SafetyBufferingEnabled = boolPtrFromNullInt(safetyBuf)
		out = append(out, rec)
	}
	return out, false, rows.Err()
}

func (r *Repository) UpsertCoverageWindow(ctx context.Context, win codexcontract.CoverageWindowRecord) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	if win.UpdatedAtMS <= 0 {
		win.UpdatedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_coverage_windows
		 (server_id, boot_id, window_start_ms, window_end_ms, first_seq, last_seq,
		  expected_count, observed_count, complete, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(server_id, boot_id, window_start_ms, window_end_ms) DO UPDATE SET
		   first_seq = excluded.first_seq,
		   last_seq = excluded.last_seq,
		   expected_count = excluded.expected_count,
		   observed_count = excluded.observed_count,
		   complete = excluded.complete,
		   updated_at_ms = excluded.updated_at_ms`,
		win.ServerID, win.BootID, win.WindowStartMS, win.WindowEndMS,
		int64(win.FirstSeq), int64(win.LastSeq), int64(win.ExpectedCount), int64(win.ObservedCount),
		boolToInt(win.Complete), win.UpdatedAtMS,
	)
	return err
}

func (r *Repository) ListCoverageWindows(ctx context.Context, serverID, bootID string, limit int) ([]codexcontract.CoverageWindowRecord, bool, error) {
	if trialHold, err := r.checkReadReady(ctx); err != nil || trialHold {
		return nil, trialHold, err
	}
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	var (
		query strings.Builder
		args  []any
	)
	query.WriteString(
		`SELECT server_id, boot_id, window_start_ms, window_end_ms, first_seq, last_seq,
		        expected_count, observed_count, complete, updated_at_ms
		 FROM ext_cpa_coverage_windows
		 WHERE server_id = ?`,
	)
	args = append(args, serverID)
	if strings.TrimSpace(bootID) != "" {
		query.WriteString(` AND boot_id = ?`)
		args = append(args, bootID)
	}
	query.WriteString(` ORDER BY window_end_ms DESC, window_start_ms DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]codexcontract.CoverageWindowRecord, 0)
	for rows.Next() {
		var (
			rec                                        codexcontract.CoverageWindowRecord
			firstSeq, lastSeq, expectedCount, obsCount int64
			completeInt                                int
		)
		if err := rows.Scan(
			&rec.ServerID, &rec.BootID, &rec.WindowStartMS, &rec.WindowEndMS,
			&firstSeq, &lastSeq, &expectedCount, &obsCount, &completeInt, &rec.UpdatedAtMS,
		); err != nil {
			return nil, false, err
		}
		rec.FirstSeq = uint64(max(0, firstSeq))
		rec.LastSeq = uint64(max(0, lastSeq))
		rec.ExpectedCount = uint64(max(0, expectedCount))
		rec.ObservedCount = uint64(max(0, obsCount))
		rec.Complete = completeInt != 0
		out = append(out, rec)
	}
	return out, false, rows.Err()
}

// --- Audit Events ---

func (r *Repository) InsertAuditEvent(ctx context.Context, ev codexcontract.AuditEventRecord) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	ev.DetailJSON = defaultString(ev.DetailJSON, "{}")
	if ev.CreatedAtMS <= 0 {
		ev.CreatedAtMS = nowMillis()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_audit_events
		 (event_id, server_id, category, action, actor_session, target_id, detail_json, created_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.EventID, ev.ServerID, ev.Category, ev.Action, ev.ActorSession,
		ev.TargetID, ev.DetailJSON, ev.CreatedAtMS,
	)
	return err
}

// --- Row Scan & Helpers ---

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAccountPolicy(s rowScanner) (codexcontract.AccountPolicy, error) {
	var (
		item           codexcontract.AccountPolicy
		scheduleCfgRaw string
		quietHoursRaw  string
		policyRev      int64
	)
	if err := s.Scan(
		&item.ServerID, &item.AccountID, &item.WorkspaceID, &item.AuthIndex, &item.DisplayName,
		&item.PlanType, &item.Mode, &item.ScheduleMode, &scheduleCfgRaw, &item.DailyBudget,
		&item.WeeklyUsageCeilingPercent, &quietHoursRaw, &item.LastConfirmedResetAtMS,
		&item.LastWindowState, &item.LastCheckedAtMS, &policyRev, &item.UpdatedAtMS,
	); err != nil {
		return codexcontract.AccountPolicy{}, err
	}
	item.PolicyRev = uint64(max(0, policyRev))
	if strings.TrimSpace(scheduleCfgRaw) != "" {
		_ = json.Unmarshal([]byte(scheduleCfgRaw), &item.ScheduleConfig)
	}
	if strings.TrimSpace(quietHoursRaw) != "" {
		_ = json.Unmarshal([]byte(quietHoursRaw), &item.QuietHours)
	}
	return item, nil
}

func scanActivationLog(s rowScanner) (codexcontract.ActivationLog, error) {
	var (
		item       codexcontract.ActivationLog
		dedupeKey  sql.NullString
		obsUsed    sql.NullFloat64
		weeklyUsed sql.NullFloat64
	)
	if err := s.Scan(
		&item.LogID, &item.ServerID, &item.BillingDomain, &item.AccountID, &item.WorkspaceID,
		&item.WindowScope, &item.CycleBucket, &dedupeKey, &item.RunID, &item.StepID,
		&item.TriggerSource, &item.ScheduleMode, &item.WindowState, &item.Status,
		&item.SkipReason, &item.ErrorCode, &item.ErrorMessage,
		&obsUsed, &item.ObservedResetAtMS, &item.ConfirmedResetAtMS,
		&weeklyUsed, &item.LatencyMS, &item.InputTokens, &item.OutputTokens,
		&item.CreatedAtMS, &item.UpdatedAtMS,
	); err != nil {
		return codexcontract.ActivationLog{}, err
	}
	if dedupeKey.Valid {
		item.DedupeKey = dedupeKey.String
	}
	item.ObservedUsedPercent = floatPtrFromNull(obsUsed)
	item.WeeklyUsedPercent = floatPtrFromNull(weeklyUsed)
	return item, nil
}

func queryActivationLogByDedupeConn(ctx context.Context, conn *sql.Conn, serverID, dedupeKey string) (codexcontract.ActivationLog, error) {
	row := conn.QueryRowContext(ctx,
		`SELECT log_id, server_id, billing_domain, account_id, workspace_id, window_scope, cycle_bucket,
		        dedupe_key, run_id, step_id, trigger_source, schedule_mode, window_state, status,
		        skip_reason, error_code, error_message, observed_used_percent, observed_reset_at_ms,
		        confirmed_reset_at_ms, weekly_used_percent, latency_ms, input_tokens, output_tokens,
		        created_at_ms, updated_at_ms
		 FROM ext_cpa_codex_activation_logs
		 WHERE server_id = ? AND dedupe_key = ?
		 LIMIT 1`,
		serverID, dedupeKey,
	)
	return scanActivationLog(row)
}

func queryUnresolvedActivationLogConn(ctx context.Context, conn *sql.Conn, serverID, accountID string) (codexcontract.ActivationLog, error) {
	row := conn.QueryRowContext(ctx,
		`SELECT log_id, server_id, billing_domain, account_id, workspace_id, window_scope, cycle_bucket,
		        dedupe_key, run_id, step_id, trigger_source, schedule_mode, window_state, status,
		        skip_reason, error_code, error_message, observed_used_percent, observed_reset_at_ms,
		        confirmed_reset_at_ms, weekly_used_percent, latency_ms, input_tokens, output_tokens,
		        created_at_ms, updated_at_ms
		 FROM ext_cpa_codex_activation_logs
		 WHERE server_id = ? AND account_id = ? AND status IN (?, ?)
		 ORDER BY created_at_ms DESC, log_id DESC
		 LIMIT 1`,
		serverID, accountID, codexcontract.ActivationStatusDispatching, codexcontract.ActivationStatusUncertain,
	)
	return scanActivationLog(row)
}

func scanProbeRun(s rowScanner) (codexcontract.ProbeRunRecord, error) {
	var (
		rec       codexcontract.ProbeRunRecord
		textTopP  sql.NullFloat64
		textOK    sql.NullInt64
		audioCap  int
		safetyBuf sql.NullInt64
	)
	if err := s.Scan(
		&rec.RunID, &rec.ServerID, &rec.BootID, &rec.TargetKind, &rec.TargetID, &rec.BindingRev,
		&rec.DisplayName, &rec.Model, &rec.TriggerSource, &rec.Status, &rec.Verdict,
		&rec.TextStepStatus, &textTopP, &textOK,
		&rec.TextLatencyMS, &rec.TextInputTokens, &rec.TextOutputTokens,
		&audioCap, &rec.AudioStepStatus, &rec.AudioReply, &rec.AudioHTTPStatus,
		&rec.AudioLatencyMS, &rec.AudioInputTokens, &rec.AudioOutputTokens,
		&rec.ResponseModel, &rec.ServiceTier, &safetyBuf,
		&rec.SafetyBufferingFastModel, &rec.CFRay, &rec.CFRayPop, &rec.ActionTaken,
		&rec.DetailJSON, &rec.StartedAtMS, &rec.FinishedAtMS, &rec.UpdatedAtMS,
	); err != nil {
		return codexcontract.ProbeRunRecord{}, err
	}
	rec.TextTopP = floatPtrFromNull(textTopP)
	rec.TextTopPOk = boolPtrFromNullInt(textOK)
	rec.AudioCapable = audioCap != 0
	rec.SafetyBufferingEnabled = boolPtrFromNullInt(safetyBuf)
	rec.SuppressedReason = extractSuppressedReasonFromDetailJSON(rec.DetailJSON)
	return rec, nil
}

func encodeProbeRunDetailJSON(detailJSON, suppressedReason string) string {
	trimmed := strings.TrimSpace(detailJSON)
	if suppressedReason == "" {
		return defaultString(trimmed, "{}")
	}
	var obj map[string]any
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
			obj = map[string]any{"raw_detail": trimmed}
		}
	} else {
		obj = map[string]any{}
	}
	obj["suppressed_reason"] = suppressedReason
	encoded, err := json.Marshal(obj)
	if err != nil {
		return defaultString(trimmed, "{}")
	}
	return string(encoded)
}

func extractSuppressedReasonFromDetailJSON(detailJSON string) string {
	trimmed := strings.TrimSpace(detailJSON)
	if trimmed == "" || !strings.Contains(trimmed, "suppressed_reason") {
		return ""
	}
	var obj struct {
		SuppressedReason string `json:"suppressed_reason"`
	}
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return ""
	}
	return strings.TrimSpace(obj.SuppressedReason)
}

func isSQLiteUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr *modernsqlite.Error
	if errors.As(err, &sqliteErr) {
		code := sqliteErr.Code()
		return code == sqlite3.SQLITE_CONSTRAINT_UNIQUE ||
			code == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY ||
			(code&0xff) == sqlite3.SQLITE_CONSTRAINT
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") ||
		strings.Contains(msg, "constraint failed")
}

func nullFloat64(v *float64) sql.NullFloat64 {
	if v == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *v, Valid: true}
}

func floatPtrFromNull(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	val := v.Float64
	return &val
}

func nullBoolInt(v *bool) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	if *v {
		return sql.NullInt64{Int64: 1, Valid: true}
	}
	return sql.NullInt64{Int64: 0, Valid: true}
}

func boolPtrFromNullInt(v sql.NullInt64) *bool {
	if !v.Valid {
		return nil
	}
	val := v.Int64 != 0
	return &val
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
