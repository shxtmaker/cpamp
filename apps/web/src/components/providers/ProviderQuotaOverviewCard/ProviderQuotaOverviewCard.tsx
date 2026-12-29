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
import { resolveProviderQuotaTargetId } from '../hooks/useProviderQuotas';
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
  writable?: boolean;
  trialHold?: boolean;
  onSnapshotUpdated?: (rowKey: string, snapshot: ProviderQuotaSnapshot) => void;
}

export function ProviderQuotaOverviewCard({
  row,
  managerServiceAvailable,
  managerServiceBase,
  initialSnapshot = null,
  writable = false,
  trialHold = false,
  onSnapshotUpdated,
}: ProviderQuotaOverviewCardProps) {
  const { t } = useTranslation();
  const managementKey = useDirectAuthStore((state) => state.managementKey);

  const targetId = useMemo(() => resolveProviderQuotaTargetId(row), [row]);
  const scopeKey = `${managerServiceBase}\u001f${managementKey}\u001f${row.key}\u001f${targetId}`;

  const [overrideState, setOverrideState] = useState<{
    scopeKey: string;
    forInitialSnapshot: ProviderQuotaSnapshot | null;
    snapshot: ProviderQuotaSnapshot | null;
    loaded: boolean;
    refreshing: boolean;
    refreshError: string;
    trialHoldUninitialized: boolean;
  }>({
    scopeKey: '',
    forInitialSnapshot: null,
    snapshot: null,
    loaded: false,
    refreshing: false,
    refreshError: '',
    trialHoldUninitialized: false,
  });

  const [configModalOpen, setConfigModalOpen] = useState(false);
  const [keysExpandedState, setKeysExpandedState] = useState<{ scopeKey: string; open: boolean }>({
    scopeKey: '',
    open: false,
  });
  const [throttleUntilMs, setThrottleUntilMs] = useState(0);
  const [nowMs, setNowMs] = useState(() => Date.now());

  const abortControllerRef = useRef<AbortController | null>(null);
  const requestSeqRef = useRef(0);
  const activeScopeRef = useRef(scopeKey);

  useEffect(() => {
    activeScopeRef.current = scopeKey;
  }, [scopeKey]);

  const needsInitialQuery =
    managerServiceAvailable &&
    Boolean(managerServiceBase) &&
    Boolean(managementKey) &&
    Boolean(targetId) &&
    !trialHold &&
    !(initialSnapshot && initialSnapshot.target_id === targetId);

  // 当 Manager 可用且尚未传入初始快照时按需查询一次当前提供商快照。
  useEffect(() => {
    if (!needsInitialQuery) {
      return;
    }

    const reqSeq = (requestSeqRef.current += 1);
    const reqScope = scopeKey;
    const reqInitial = initialSnapshot;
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
          activeScopeRef.current !== reqScope
        ) {
          return;
        }
        if (res.status === 'trial_hold_uninitialized') {
          setOverrideState({
            scopeKey: reqScope,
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
        setOverrideState({
          scopeKey: reqScope,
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
          activeScopeRef.current !== reqScope
        ) {
          return;
        }
        setOverrideState((prev) => ({
          scopeKey: reqScope,
          forInitialSnapshot: reqInitial,
          snapshot:
            prev.scopeKey === reqScope && prev.forInitialSnapshot === reqInitial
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
    initialSnapshot,
    managementKey,
    managerServiceBase,
    needsInitialQuery,
    onSnapshotUpdated,
    row.key,
    scopeKey,
    targetId,
  ]);

  // 手动刷新 5 秒节流倒计时。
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
    overrideState.scopeKey === scopeKey && overrideState.forInitialSnapshot === initialSnapshot;
  const isRefreshing = hasScopedOverride && overrideState.refreshing;

  const handleManualRefresh = useCallback(async () => {
    if (!managerServiceAvailable || !managerServiceBase || !managementKey) return;
    const currentNow = Date.now();
    if (currentNow < throttleUntilMs || isRefreshing) return;

    setNowMs(currentNow);
    setThrottleUntilMs(currentNow + MANUAL_REFRESH_THROTTLE_MS);

    const reqSeq = (requestSeqRef.current += 1);
    const reqScope = scopeKey;
    const reqInitial = initialSnapshot;
    abortControllerRef.current?.abort();
    const controller = new AbortController();
    abortControllerRef.current = controller;

    // 手动刷新期间保留上一份快照，不闪烁为空态。
    setOverrideState((prev) => ({
      scopeKey: reqScope,
      forInitialSnapshot: reqInitial,
      snapshot:
        prev.scopeKey === reqScope && prev.forInitialSnapshot === reqInitial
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
        activeScopeRef.current !== reqScope
      ) {
        return;
      }
      setNowMs(Date.now());
      setOverrideState({
        scopeKey: reqScope,
        forInitialSnapshot: reqInitial,
        snapshot: fresh,
        loaded: true,
        refreshing: false,
        refreshError: fresh.status === 'error' ? fresh.error_message || '' : '',
        trialHoldUninitialized: fresh.status === 'trial_hold_uninitialized',
      });
      onSnapshotUpdated?.(row.key, fresh);
    } catch (err: unknown) {
      if (
        controller.signal.aborted ||
        requestSeqRef.current !== reqSeq ||
        activeScopeRef.current !== reqScope
      ) {
        return;
      }
      const errMsg = err instanceof Error ? err.message : String(err ?? '');
      // 刷新失败时保留上次成功快照并展示过期错误提示。
      setOverrideState((prev) => ({
        scopeKey: reqScope,
        forInitialSnapshot: reqInitial,
        snapshot:
          prev.scopeKey === reqScope && prev.forInitialSnapshot === reqInitial
            ? prev.snapshot
            : reqInitial,
        loaded: true,
        refreshing: false,
        refreshError: errMsg,
        trialHoldUninitialized: false,
      }));
    }
  }, [
    initialSnapshot,
    isRefreshing,
    managementKey,
    managerServiceAvailable,
    managerServiceBase,
    onSnapshotUpdated,
    row.key,
    scopeKey,
    targetId,
    throttleUntilMs,
  ]);

  // Panel Lite 模式下严格隐藏且零后台请求。
  if (!managerServiceAvailable) {
    return null;
  }

  const currentSnapshot = hasScopedOverride ? overrideState.snapshot : initialSnapshot;
  const refreshError = hasScopedOverride ? overrideState.refreshError : '';
  const isLoading = needsInitialQuery && (!hasScopedOverride || !overrideState.loaded);
  const keysExpanded = keysExpandedState.scopeKey === scopeKey && keysExpandedState.open;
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
                      scopeKey,
                      open: prev.scopeKey === scopeKey ? !prev.open : true,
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
          void handleManualRefresh();
        }}
      />
    </section>
  );
}
