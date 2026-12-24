import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import {
  IconActivity,
  IconFileText,
  IconInfo,
  IconTriangleAlert,
} from '@/components/ui/icons';
import type { CodexTargetDegradationSummary } from '@/types';
import { CodexDegradationBadge } from './CodexDegradationBadge';
import {
  formatAudioProbeStatus,
  formatCodexTimestamp,
  formatTopPValue,
  isPanelLiteRuntime,
} from './codexFormatters';
import styles from './CodexDegradationStatusCard.module.scss';

export interface CodexDegradationStatusCardProps {
  managerServiceAvailable: boolean;
  summary?: CodexTargetDegradationSummary | null;
  trialHold?: boolean;
  writable?: boolean;
  probing?: boolean;
  onRunProbe?: () => void;
  onOpenReport?: () => void;
}

export function CodexDegradationStatusCard({
  managerServiceAvailable,
  summary = null,
  trialHold = false,
  writable = true,
  probing = false,
  onRunProbe,
  onOpenReport,
}: CodexDegradationStatusCardProps) {
  const { t, i18n } = useTranslation();

  // Panel Lite 模式下隐藏依赖 Manager SQLite 的降智探测卡片
  if (!managerServiceAvailable || isPanelLiteRuntime()) {
    return null;
  }

  const audioStatus = summary?.latest_audio_status
    ? formatAudioProbeStatus(summary.latest_audio_status, t).label
    : '—';

  return (
    <section
      className={styles.card}
      data-testid="codex-degradation-status-card"
      aria-label={t('codex_ext.degradation_card_title', { defaultValue: 'GPT 降智质量监测' })}
    >
      <div className={styles.header}>
        <div className={styles.titleGroup}>
          <div className={styles.titleRow}>
            <IconActivity size={15} />
            <h4>
              {t('codex_ext.degradation_card_title', { defaultValue: 'GPT 降智质量监测' })}
            </h4>
            {!trialHold ? (
              <CodexDegradationBadge
                summary={summary}
                onClick={summary?.latest_run_id && onOpenReport ? () => onOpenReport() : undefined}
              />
            ) : null}
          </div>
          {summary?.badge_reason ? (
            <span className={styles.subtitle}>{summary.badge_reason}</span>
          ) : null}
        </div>

        <div className={styles.actions}>
          {onOpenReport && summary?.latest_run_id && !trialHold ? (
            <Button
              variant="secondary"
              size="xs"
              data-testid="degradation-card-report-btn"
              onClick={onOpenReport}
            >
              <IconFileText size={13} />
              {t('codex_ext.view_report', { defaultValue: '诊断报告' })}
            </Button>
          ) : null}
          {onRunProbe && !trialHold ? (
            <Button
              variant="secondary"
              size="xs"
              disabled={!writable || probing}
              loading={probing}
              data-testid="degradation-card-probe-btn"
              onClick={onRunProbe}
            >
              {!probing ? <IconActivity size={13} /> : null}
              {t('codex_ext.run_single_probe', { defaultValue: '双探针自检' })}
            </Button>
          ) : null}
        </div>
      </div>

      {trialHold ? (
        <div className={styles.trialHoldBanner} data-testid="trial-hold-banner">
          <IconInfo size={15} />
          <span>
            {t('codex_ext.trial_hold_notice', {
              defaultValue:
                '系统正处于升级试运行写冻结期（trial_hold_uninitialized），暂以只读空态展示。',
            })}
          </span>
        </div>
      ) : !summary ? (
        <p className={styles.emptyHint}>
          {t('codex_ext.degradation_card_empty', {
            defaultValue: '暂无被动异常或主动双探针记录，可点击“双探针自检”执行一次预算预览探测。',
          })}
        </p>
      ) : (
        <>
          {summary.suppressed_reason ? (
            <div className={styles.suppressedBanner} data-testid="degradation-card-suppressed">
              <IconTriangleAlert size={15} />
              <span>
                {t('codex_ext.suppressed_action_notice', {
                  reason: summary.suppressed_reason,
                  defaultValue: `已抑制处置动作（无可用替代路径）：${summary.suppressed_reason}`,
                })}
              </span>
            </div>
          ) : null}

          <div className={styles.metricsGrid}>
            <div className={styles.metricCell}>
              <span>{t('codex_ext.metric_latest_top_p', { defaultValue: '最近 top_p' })}</span>
              <strong>{formatTopPValue(summary.latest_top_p)}</strong>
            </div>
            <div className={styles.metricCell}>
              <span>{t('codex_ext.metric_audio_status', { defaultValue: '音频探针' })}</span>
              <strong title={audioStatus}>{audioStatus}</strong>
            </div>
            <div className={styles.metricCell}>
              <span>{t('codex_ext.metric_service_tier', { defaultValue: 'Service Tier' })}</span>
              <strong>{summary.service_tier || '—'}</strong>
            </div>
            <div className={styles.metricCell}>
              <span>{t('codex_ext.metric_cf_pop', { defaultValue: 'CF PoP' })}</span>
              <strong>{summary.cf_ray_pop || '—'}</strong>
            </div>
            <div className={styles.metricCell}>
              <span>{t('codex_ext.metric_anomalies', { defaultValue: '被动 / 3h 主动异常' })}</span>
              <strong>
                {summary.passive_anomaly_count} / {summary.active_anomaly_count_3h}
              </strong>
            </div>
            <div className={styles.metricCell}>
              <span>{t('codex_ext.metric_last_probed', { defaultValue: '最近探测' })}</span>
              <strong>{formatCodexTimestamp(summary.last_probed_at_ms, i18n?.language)}</strong>
            </div>
          </div>
        </>
      )}
    </section>
  );
}
