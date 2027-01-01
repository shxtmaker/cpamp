import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import {
  IconChevronDown,
  IconChevronUp,
  IconDollarSign,
  IconInfo,
  IconRefreshCw,
  IconSettings,
} from '@/components/ui/icons';
import { extensionsApi } from '@/services/api/extensions';
import { useAuthStore as useDirectAuthStore } from '@/stores/useAuthStore';
import type { ProviderQuotaSnapshot } from '@/types';
import { useMonotonicScopeGeneration } from '@/utils/connectionScopeGeneration';
import {
  resolveProviderQuotaTargetId,
  resolveProviderRowCredentialIdentity,
} from '../hooks/useProviderQuotas';
import type { ProviderRow } from '../ProviderTable/rowData';
import { ProviderQuotaConfigModal } from './ProviderQuotaConfigModal';
import {
  computeAdditiveKeySummary,
  formatQuotaMetricPrimaryValue,
  formatQuotaSourceLabel,
  formatRelativeSampleTime,
  formatResetCountdown,
  resolveLeaseBadgeInfo,
  resolveWindowUsedPercent,
} from './quotaFormatters';
import styles from './ProviderQuotaOverviewCard.module.scss';

export const MANUAL_REFRESH_THROTTLE_MS = 5_000;

export interface ProviderQuotaOverviewCardProps {
  row: ProviderRow;
  managerServiceAvailable: boolean;
  managerServiceBase: string;
  initialSnapshot?: ProviderQuotaSnapshot | null;
  connectionEpoch?: number | string;
  bindingRev?: string;
  writable?: boolean;
  trialHold?: boolean;
  onRefreshStart?: (rowKey: string) => number | void;
  onConfigSaved?: (rowKey: string) => void;
  onSnapshotUpdated?: (rowKey: string, snapshot: ProviderQuotaSnapshot, token?: number) => void;
  onRefreshFailed?: (rowKey: string, errorMessage: string, token?: number) => void;
}

export function ProviderQuotaOverviewCard({
  row,
  managerServiceAvailable,
  managerServiceBase,
  initialSnapshot = null,
  connectionEpoch,
  bindingRev,
  writable = false,
  trialHold = false,
  onRefreshStart,
  onConfigSaved,
  onSnapshotUpdated,
  onRefreshFailed,
}: ProviderQuotaOverviewCardProps) {
  const { t } = useTranslation();
  const apiBase = useDirectAuthStore((state) => state?.apiBase ?? '');
  const managementKey = useDirectAuthStore((state) => state.managementKey);

  const targetId = useMemo(() => resolveProviderQuotaTargetId(row), [row]);
  const credentialIdentity = useMemo(
    () => resolveProviderRowCredentialIdentity(row, bindingRev),
    [bindingRev, row]
  );
  const { scopeGeneration, scopeToken, generationRef, isCurrent } = useMonotonicScopeGeneration(
    [
      managerServiceAvailable,
      managerServiceBase,
      apiBase,
      connectionEpoch ?? '',
      row.key,
      targetId,
      credentialIdentity,
    ],
    managementKey
  );

  const [overrideState, setOverrideState] = useState<{
    scopeToken: string;
    forInitialSnapshot: ProviderQuotaSnapshot | null;
    snapshot: ProviderQuotaSnapshot | null;
    loaded: boolean;
    refreshing: boolean;
    refreshError: string;
    trialHoldUninitialized: boolean;
  }>({
    scopeToken: '',
    forInitialSnapshot: null,
    snapshot: null,
    loaded: false,
    refreshing: false,
    refreshError: '',
    trialHoldUninitialized: false,
  });

  const [configModalOpen, setConfigModalOpen] = useState(false);
  const [keysExpandedState, setKeysExpandedState] = useState<{ scopeToken: string; open: boolean }>({
    scopeToken: '',
    open: false,
  });
  const [throttleUntilMs, setThrottleUntilMs] = useState(0);
  const [nowMs, setNowMs] = useState(() => Date.now());

  const abortControllerRef = useRef<AbortController | null>(null);
  const requestSeqRef = useRef(0);

  const initialSnapshotMatchesRow = useMemo(() => {
    if (!initialSnapshot) return false;
    if (initialSnapshot.target_id !== targetId) return false;
    const snapRev = String(initialSnapshot.binding_rev ?? '').trim();
    const expectedRev = String(bindingRev ?? '').trim();
    if (expectedRev && snapRev && snapRev !== expectedRev) return false;
    return true;
  }, [bindingRev, initialSnapshot, targetId]);

  const effectiveInitialSnapshot = initialSnapshotMatchesRow ? initialSnapshot : null;

  const needsInitialQuery =
    managerServiceAvailable &&
    Boolean(managerServiceBase) &&
    Boolean(managementKey) &&
    Boolean(targetId) &&
    !trialHold &&
    !initialSnapshotMatchesRow;

  // Query current provider snapshot on demand when Manager is available and no matching initial snapshot exists.
  useEffect(() => {
    if (!needsInitialQuery) {
      return;
    }

    const capturedGen = scopeGeneration;
    const reqSeq = (requestSeqRef.current += 1);
    const reqScopeToken = scopeToken;
    const reqInitial = effectiveInitialSnapshot;
    abortControllerRef.current?.abort();
    const controller = new AbortController();
    abortControllerRef.current = controller;

    extensionsApi
      .queryQuotas(
        managerServiceBase,
        managementKey,
        { targets: [{ target_kind: 'provider', target_id: targetId }] },
        controller.signal
      )
      .then((res) => {
        if (
          controller.signal.aborted ||
          requestSeqRef.current !== reqSeq ||
          !isCurrent(capturedGen)
        ) {
          return;
        }
        if (res.status === 'trial_hold_uninitialized') {
          setOverrideState({
            scopeToken: reqScopeToken,
            forInitialSnapshot: reqInitial,
            snapshot: null,
            loaded: true,
            refreshing: false,
            refreshError: '',
            trialHoldUninitialized: true,
          });
          return;
        }
        const matched =
          res.items.find((item) => item.target_id === targetId) ?? res.items[0] ?? null;
        if (matched && matched.target_id !== targetId) {
          return;
        }
        const matchedRev = String(matched?.binding_rev ?? '').trim();
        const expectedRev = String(bindingRev ?? '').trim();
        if (matched && expectedRev && matchedRev && matchedRev !== expectedRev) {
          return;
        }
        setOverrideState({
          scopeToken: reqScopeToken,
          forInitialSnapshot: reqInitial,
          snapshot: matched,
          loaded: true,
          refreshing: false,
          refreshError: '',
          trialHoldUninitialized: matched?.status === 'trial_hold_uninitialized',
        });
        if (matched) {
          onSnapshotUpdated?.(row.key, matched);
        }
      })
      .catch((err: unknown) => {
        if (
          controller.signal.aborted ||
          requestSeqRef.current !== reqSeq ||
          !isCurrent(capturedGen)
        ) {
          return;
        }
        setOverrideState((prev) => ({
          scopeToken: reqScopeToken,
          forInitialSnapshot: reqInitial,
          snapshot:
            prev.scopeToken === reqScopeToken && prev.forInitialSnapshot === reqInitial
              ? prev.snapshot
              : reqInitial,
          loaded: true,
          refreshing: false,
          refreshError: err instanceof Error ? err.message : String(err ?? ''),
          trialHoldUninitialized: false,
        }));
      });

    return () => {
      controller.abort();
    };
  }, [
    bindingRev,
    effectiveInitialSnapshot,
    isCurrent,
    managementKey,
    managerServiceBase,
    needsInitialQuery,
    onSnapshotUpdated,
    row.key,
    scopeGeneration,
    scopeToken,
    targetId,
  ]);

  // Manual refresh 5-second throttle countdown.
  useEffect(() => {
    if (throttleUntilMs <= Date.now()) return;
    const timer = globalThis.setInterval(() => {
      const current = Date.now();
      setNowMs(current);
      if (current >= throttleUntilMs) {
        globalThis.clearInterval(timer);
      }
    }, 500);
    return () => globalThis.clearInterval(timer);
  }, [throttleUntilMs]);

  const throttleRemainingSec = Math.max(0, Math.ceil((throttleUntilMs - nowMs) / 1000));
  const hasScopedOverride =
    overrideState.scopeToken === scopeToken &&
    overrideState.forInitialSnapshot === effectiveInitialSnapshot;
  const isRefreshing = hasScopedOverride && overrideState.refreshing;

  const handleManualRefresh = useCallback(async () => {
    if (!managerServiceAvailable || !managerServiceBase || !managementKey) return;
    const currentNow = Date.now();
    if (currentNow < throttleUntilMs || isRefreshing) return;

    setNowMs(currentNow);
    setThrottleUntilMs(currentNow + MANUAL_REFRESH_THROTTLE_MS);

    const capturedGen = generationRef.current;
    const reqSeq = (requestSeqRef.current += 1);
    const reqScopeToken = scopeToken;
    const reqInitial = effectiveInitialSnapshot;
    const rowSeqToken = onRefreshStart?.(row.key);
    abortControllerRef.current?.abort();
    const controller = new AbortController();
    abortControllerRef.current = controller;

    // Retain the same-identity previous snapshot while refreshing so metrics do not flicker.
    setOverrideState((prev) => ({
      scopeToken: reqScopeToken,
      forInitialSnapshot: reqInitial,
      snapshot:
        prev.scopeToken === reqScopeToken && prev.forInitialSnapshot === reqInitial
          ? prev.snapshot
          : reqInitial,
      loaded: true,
      refreshing: true,
      refreshError: '',
      trialHoldUninitialized: false,
    }));

    try {
      const fresh = await extensionsApi.refreshQuota(
        managerServiceBase,
        managementKey,
        { target_kind: 'provider', target_id: targetId },
        controller.signal
      );
      if (
        controller.signal.aborted ||
        requestSeqRef.current !== reqSeq ||
        !isCurrent(capturedGen)
      ) {
        return;
      }
      if (fresh.target_id && fresh.target_id !== targetId) {
        return;
      }
      const freshRev = String(fresh.binding_rev ?? '').trim();
      const expectedRev = String(bindingRev ?? '').trim();
      if (expectedRev && freshRev && freshRev !== expectedRev) {
        return;
      }
      setNowMs(Date.now());
      setOverrideState({
        scopeToken: reqScopeToken,
        forInitialSnapshot: reqInitial,
        snapshot: fresh,
        loaded: true,
        refreshing: false,
        refreshError: fresh.status === 'error' ? fresh.error_message || '' : '',
        trialHoldUninitialized: fresh.status === 'trial_hold_uninitialized',
      });
      onSnapshotUpdated?.(row.key, fresh, typeof rowSeqToken === 'number' ? rowSeqToken : undefined);
    } catch (err: unknown) {
      if (
        controller.signal.aborted ||
        requestSeqRef.current !== reqSeq ||
        !isCurrent(capturedGen)
      ) {
        return;
      }
      const errMsg = err instanceof Error ? err.message : String(err ?? '');
      // Preserve historical value ONLY for the exact same scope/identity with its timestamp (V07).
      setOverrideState((prev) => ({
        scopeToken: reqScopeToken,
        forInitialSnapshot: reqInitial,
        snapshot:
          prev.scopeToken === reqScopeToken && prev.forInitialSnapshot === reqInitial
            ? prev.snapshot
            : reqInitial,
        loaded: true,
        refreshing: false,
        refreshError: errMsg,
        trialHoldUninitialized: false,
      }));
      onRefreshFailed?.(row.key, errMsg, typeof rowSeqToken === 'number' ? rowSeqToken : undefined);
    }
  }, [
    bindingRev,
    effectiveInitialSnapshot,
    generationRef,
    isCurrent,
    isRefreshing,
    managementKey,
    managerServiceAvailable,
    managerServiceBase,
    onRefreshFailed,
    onRefreshStart,
    onSnapshotUpdated,
    row.key,
    scopeToken,
    targetId,
    throttleUntilMs,
  ]);

  // Panel Lite模式下严格隐藏且零后台请求。
  if (!managerServiceAvailable) {
    return null;
  }

  const currentSnapshot = hasScopedOverride ? overrideState.snapshot : effectiveInitialSnapshot;
  const refreshError = hasScopedOverride ? overrideState.refreshError : '';
  const isLoading = needsInitialQuery && (!hasScopedOverride || !overrideState.loaded);
  const keysExpanded = keysExpandedState.scopeToken === scopeToken && keysExpandedState.open;
  const isTrialHold =
    trialHold ||
    (hasScopedOverride && overrideState.trialHoldUninitialized) ||
    currentSnapshot?.status === 'trial_hold_uninitialized';
  const isBindingUnverified =
    currentSnapshot?.status === 'binding_unverified' ||
    currentSnapshot?.error_code === 'binding_unverified' ||
    currentSnapshot?.error_code === 'binding_rev_mismatch';
  const isStale =
    Boolean(refreshError) ||
    Boolean(currentSnapshot?.stale) ||
    currentSnapshot?.status === 'stale';
  const leaseBadge = resolveLeaseBadgeInfo(currentSnapshot, t);

  const metrics = currentSnapshot?.metrics ?? [];
  const balanceMetrics = metrics.filter((m) => m.kind === 'balance');
  const primaryCreditMetrics = metrics.filter(
    (m) => m.kind === 'credits' && m.pool !== 'addon'
  );
  const addonCreditMetrics = metrics.filter(
    (m) => m.kind === 'credits' && m.pool === 'addon'
  );
  const windowMetrics = metrics.filter((m) => m.kind === 'window');
  const reportingMetrics = metrics.filter((m) => m.kind === 'tokens' || m.kind === 'cost');
  const keyBreakdowns = currentSnapshot?.key_breakdowns ?? [];
  const additiveKeySummaries = currentSnapshot ? computeAdditiveKeySummary(currentSnapshot) : [];

  const sampleTime = formatRelativeSampleTime(
    currentSnapshot?.last_success_at_ms ?? currentSnapshot?.checked_at_ms,
    nowMs,
    t
  );

  return (
    <section
      className={styles.card}
      data-testid="provider-quota-overview-card"
      aria-label={t('ai_providers.quota_overview_title', { defaultValue: '额度与积分概览' })}
    >
      <div className={styles.header}>
        <div className={styles.titleArea}>
          <div className={styles.titleRow}>
            <IconDollarSign size={15} />
            <h4>{t('ai_providers.quota_overview_title', { defaultValue: '额度与积分概览' })}</h4>
            {currentSnapshot && !isTrialHold && (
              <span className={`${styles.pill} ${styles.pillNeutral}`}>
                {formatQuotaSourceLabel(currentSnapshot.source)}
              </span>
            )}
            {isBindingUnverified && currentSnapshot && !isTrialHold && (
              <span
                className={`${styles.pill} ${styles.pillWarning}`}
                data-testid="quota-binding-unverified-badge"
              >
                {t('ai_providers.quota_binding_unverified_badge', {
                  defaultValue: '待核对',
                })}
              </span>
            )}
            {isStale && currentSnapshot && (
              <span
                className={`${styles.pill} ${styles.pillWarning}`}
                data-testid="quota-stale-badge"
              >
                {t('ai_providers.quota_stale_badge', { defaultValue: '更新失败 · 上次数据' })}
              </span>
            )}
            {leaseBadge && (
              <span
                className={`${styles.pill} ${
                  leaseBadge.tone === 'danger'
                    ? styles.pillDanger
                    : leaseBadge.tone === 'warning'
                      ? styles.pillWarning
                      : styles.pillInfo
                }`}
                title={leaseBadge.title}
                data-testid="quota-lease-badge"
              >
                {leaseBadge.label}
              </span>
            )}
          </div>
          {!isTrialHold && currentSnapshot && (
            <div className={styles.metaRow}>
              <span title={sampleTime.full || undefined}>
                {t('ai_providers.quota_sampled_label', {
                  time: sampleTime.relative,
                  defaultValue: `采样：${sampleTime.relative}`,
                })}
              </span>
              {currentSnapshot.note && <span>· {currentSnapshot.note}</span>}
            </div>
          )}
        </div>

        <div className={styles.actions}>
          <Button
            type="button"
            variant="secondary"
            size="xs"
            onClick={() => void handleManualRefresh()}
            loading={isRefreshing}
            disabled={isTrialHold || isRefreshing || throttleRemainingSec > 0}
            data-testid="quota-manual-refresh-btn"
          >
            {!isRefreshing && <IconRefreshCw size={13} />}
            {throttleRemainingSec > 0
              ? t('ai_providers.quota_refresh_throttled', {
                  seconds: throttleRemainingSec,
                  defaultValue: `刷新 (${throttleRemainingSec}s)`,
                })
              : t('ai_providers.quota_manual_refresh', { defaultValue: '手动刷新' })}
          </Button>
          <Button
            type="button"
            variant="secondary"
            size="xs"
            onClick={() => setConfigModalOpen(true)}
            disabled={isTrialHold}
            data-testid="quota-config-btn"
          >
            <IconSettings size={13} />
            {t('ai_providers.quota_config_button', { defaultValue: '额度配置' })}
          </Button>
        </div>
      </div>

      {isTrialHold ? (
        <div className={styles.noticeBox} role="status" data-testid="quota-trial-hold-notice">
          <IconInfo size={15} />
          <span>
            {t('ai_providers.quota_trial_hold_notice', {
              defaultValue:
                '系统处于升级试运行写冻结期，扩展额度数据表尚未初始化；观察期结束后将自动恢复只读查询与配置。',
            })}
          </span>
        </div>
      ) : isLoading && !currentSnapshot ? (
        <div className={styles.emptyState}>{t('common.loading')}</div>
      ) : !currentSnapshot ||
        currentSnapshot.status === 'unconfigured' ||
        currentSnapshot.status === 'unsupported' ? (
        <div className={styles.emptyState}>
          {currentSnapshot?.status === 'unsupported'
            ? t('ai_providers.quota_unsupported_hint', {
                defaultValue: '当前网关版本暂未启用扩展额度读取接口。',
              })
            : t('ai_providers.quota_unconfigured_hint', {
                defaultValue: '尚未配置该提供商的额度/积分查账来源，点击右上角「额度配置」即可启用。',
              })}
        </div>
      ) : (
        <>
          {isBindingUnverified && (
            <div
              className={styles.staleBanner}
              role="status"
              data-testid="quota-binding-unverified-banner"
            >
              <span>
                {currentSnapshot.error_message
                  ? t('ai_providers.quota_binding_unverified_detail', {
                      error: currentSnapshot.error_message,
                      defaultValue: `目标绑定版本待核对，当前已暂停自动处置（${currentSnapshot.error_message}）`,
                    })
                  : t('ai_providers.quota_binding_unverified_notice', {
                      defaultValue:
                        '目标绑定版本待核对（网关目录版本缺失或已漂移），当前已暂停自动处置。',
                    })}
              </span>
            </div>
          )}

          {isStale && !isBindingUnverified && (refreshError || currentSnapshot.error_message) && (
            <div className={styles.staleBanner} role="status">
              <span>
                {t('ai_providers.quota_stale_detail', {
                  error: refreshError || currentSnapshot.error_message,
                  defaultValue: `更新失败 · 保留上次成功数据（${
                    refreshError || currentSnapshot.error_message
                  }）`,
                })}
              </span>
            </div>
          )}

          {/* 余额与主套餐积分核心区 */}
          {(balanceMetrics.length > 0 || primaryCreditMetrics.length > 0) && (
            <div className={styles.metricsGrid}>
              {[...balanceMetrics, ...primaryCreditMetrics].map((metric) => (
                <div key={metric.key} className={styles.metricTile}>
                  <div className={styles.metricTileHeader}>
                    <span className={styles.metricLabel}>
                      {metric.label ||
                        (metric.kind === 'balance'
                          ? t('ai_providers.quota_balance_label', { defaultValue: '可用余额' })
                          : t('ai_providers.quota_primary_credits_label', {
                              defaultValue: '主套餐积分',
                            }))}
                    </span>
                    {metric.pool && (
                      <span className={`${styles.pill} ${styles.pillNeutral}`}>
                        {metric.pool === 'primary'
                          ? t('ai_providers.quota_pool_primary', { defaultValue: '主池' })
                          : metric.pool === 'bonus'
                            ? t('ai_providers.quota_pool_bonus', { defaultValue: '赠金' })
                            : metric.pool === 'paid'
                              ? t('ai_providers.quota_pool_paid', { defaultValue: '充值' })
                              : metric.pool}
                      </span>
                    )}
                  </div>
                  <div className={styles.metricValue}>
                    {formatQuotaMetricPrimaryValue(metric, t)}
                  </div>
                  {metric.note && <div className={styles.metricSub}>{metric.note}</div>}
                  {metric.expires_at_ms && (
                    <div className={styles.metricSub}>
                      {t('ai_providers.quota_expires_at', {
                        date: new Date(metric.expires_at_ms).toLocaleDateString(),
                        defaultValue: `到期：${new Date(metric.expires_at_ms).toLocaleDateString()}`,
                      })}
                    </div>
                  )}
                </div>
              ))}
            </div>
          )}

          {/* 独立加油包 Add-on Packs 分项明细 */}
          {addonCreditMetrics.length > 0 && (
            <div className={styles.subSection} data-testid="quota-addon-packs">
              <h5 className={styles.subSectionTitle}>
                {t('ai_providers.quota_addon_packs_title', {
                  defaultValue: '独立加油包（Add-on Packs）',
                })}
              </h5>
              <div className={styles.addonList}>
                {addonCreditMetrics.map((pack) => (
                  <div key={pack.key} className={styles.addonRow}>
                    <div className={styles.addonMeta}>
                      <span className={styles.addonName}>{pack.label || pack.key}</span>
                      {pack.expires_at_ms && (
                        <span className={styles.addonExpiry}>
                          {t('ai_providers.quota_expires_at', {
                            date: new Date(pack.expires_at_ms).toLocaleDateString(),
                            defaultValue: `到期：${new Date(pack.expires_at_ms).toLocaleDateString()}`,
                          })}
                        </span>
                      )}
                    </div>
                    <span className={styles.addonAmount}>
                      {formatQuotaMetricPrimaryValue(pack, t)}
                    </span>
                  </div>
                ))}
              </div>
            </div>
          )}

          {/* 5h / 7d / 30d 窗口进度条与重置倒计时 */}
          {windowMetrics.length > 0 && (
            <div className={styles.subSection} data-testid="quota-windows-section">
              <h5 className={styles.subSectionTitle}>
                {t('ai_providers.quota_windows_title', { defaultValue: '配额滚动窗口' })}
              </h5>
              <div className={styles.windowList}>
                {windowMetrics.map((win) => {
                  const usedPct = resolveWindowUsedPercent(win);
                  const countdown = formatResetCountdown(
                    win.reset_at_ms,
                    win.reset_after_seconds,
                    nowMs,
                    t
                  );
                  const fillTone =
                    usedPct !== null && usedPct >= 95
                      ? styles.progressFillDanger
                      : usedPct !== null && usedPct >= 80
                        ? styles.progressFillWarn
                        : '';
                  return (
                    <div key={win.key} className={styles.windowRow}>
                      <div className={styles.windowHeader}>
                        <span className={styles.windowLabel}>
                          {win.label || win.period || win.key}
                        </span>
                        <span className={styles.windowMeta}>
                          <span>{formatQuotaMetricPrimaryValue(win, t)}</span>
                          {countdown && <span>· {countdown}</span>}
                        </span>
                      </div>
                      {usedPct !== null && (
                        <div
                          className={styles.progressTrack}
                          role="progressbar"
                          aria-valuenow={Math.round(usedPct)}
                          aria-valuemin={0}
                          aria-valuemax={100}
                        >
                          <div
                            className={`${styles.progressFill} ${fillTone}`}
                            style={{ width: `${usedPct}%` }}
                          />
                        </div>
                      )}
                    </div>
                  );
                })}
              </div>
            </div>
          )}

          {/* Tokens 与周期消费报告（仅展示） */}
          {reportingMetrics.length > 0 && (
            <div className={styles.subSection}>
              <div className={styles.metricsGrid}>
                {reportingMetrics.map((metric) => (
                  <div key={metric.key} className={styles.metricTile}>
                    <div className={styles.metricTileHeader}>
                      <span className={styles.metricLabel}>{metric.label || metric.key}</span>
                      {metric.kind === 'cost' && (
                        <span className={`${styles.pill} ${styles.pillNeutral}`}>
                          {t('ai_providers.quota_reporting_only', { defaultValue: '仅展示' })}
                        </span>
                      )}
                    </div>
                    <div className={styles.metricValue}>
                      {formatQuotaMetricPrimaryValue(metric, t)}
                    </div>
                  </div>
                ))}
              </div>
            </div>
          )}

          {/* 多 Key 独立展开（严格仅当 can_sum_keys === true 显示合计） */}
          {keyBreakdowns.length > 0 && (
            <div className={styles.subSection} data-testid="quota-key-breakdowns">
              <div className={styles.keysHeader}>
                <div className={styles.metaRow}>
                  <span className={styles.subSectionTitle}>
                    {t('ai_providers.quota_multi_key_title', {
                      count: keyBreakdowns.length,
                      defaultValue: `多 Key 额度明细 (${keyBreakdowns.length})`,
                    })}
                  </span>
                  {currentSnapshot.can_sum_keys === true && additiveKeySummaries.length > 0 ? (
                    <span
                      className={`${styles.pill} ${styles.pillSuccess}`}
                      data-testid="quota-key-sum-total"
                    >
                      {t('ai_providers.quota_sum_total_label', {
                        value: additiveKeySummaries.map((item) => item.value).join(' · '),
                        defaultValue: `合计：${additiveKeySummaries
                          .map((item) => item.value)
                          .join(' · ')}`,
                      })}
                    </span>
                  ) : (
                    <span
                      className={`${styles.pill} ${styles.pillNeutral}`}
                      data-testid="quota-key-non-additive-note"
                    >
                      {t('ai_providers.quota_non_additive_note', {
                        defaultValue: '共享账户/独立维度，不累加合计',
                      })}
                    </span>
                  )}
                </div>
                <Button
                  type="button"
                  variant="ghost"
                  size="xs"
                  onClick={() =>
                    setKeysExpandedState((prev) => ({
                      scopeToken,
                      open: prev.scopeToken === scopeToken ? !prev.open : true,
                    }))
                  }
                  aria-expanded={keysExpanded}
                >
                  {keysExpanded
                    ? t('common.collapse', { defaultValue: '收起' })
                    : t('common.expand', { defaultValue: '展开' })}
                  {keysExpanded ? <IconChevronUp size={13} /> : <IconChevronDown size={13} />}
                </Button>
              </div>

              {keysExpanded && (
                <div className={styles.keysList}>
                  {keyBreakdowns.map((keyItem) => (
                    <div key={keyItem.target_id} className={styles.keyRow}>
                      <span className={styles.keyIdentity}>
                        <span>{keyItem.label}</span>
                        {keyItem.stale && (
                          <span className={`${styles.pill} ${styles.pillWarning}`}>
                            {t('ai_providers.quota_stale_short', { defaultValue: '上次数据' })}
                          </span>
                        )}
                      </span>
                      <div className={styles.keyMetrics}>
                        {keyItem.metrics.map((metric) => (
                          <span key={metric.key} className={`${styles.pill} ${styles.pillNeutral}`}>
                            {metric.label ? `${metric.label}: ` : ''}
                            {formatQuotaMetricPrimaryValue(metric, t)}
                          </span>
                        ))}
                      </div>
                    </div>
                  ))}
                </div>
              )}
            </div>
          )}
        </>
      )}

      <ProviderQuotaConfigModal
        open={configModalOpen}
        onClose={() => setConfigModalOpen(false)}
        managerServiceBase={managerServiceBase}
        managementKey={managementKey}
        targetKind="provider"
        targetId={targetId}
        providerLabel={row.label}
        writable={writable && !isTrialHold}
        onSaved={() => {
          onConfigSaved?.(row.key);
          void handleManualRefresh();
        }}
      />
    </section>
  );
}
