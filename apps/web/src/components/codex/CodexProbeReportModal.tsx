import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { IconInfo, IconRefreshCw, IconTriangleAlert } from '@/components/ui/icons';
import { LoadingSpinner } from '@/components/ui/LoadingSpinner';
import { Modal } from '@/components/ui/Modal';
import { extensionsApi } from '@/services/api/extensions';
import { useAuthStore } from '@/stores';
import type { CodexProbeRunRecord } from '@/types';
import {
  formatAudioProbeStatus,
  formatCodexTimestamp,
  formatLatencyMs,
  formatProbeAction,
  formatProbeVerdict,
  formatTokenPair,
  formatTopPValue,
  isPanelLiteRuntime,
  isTopPNormal,
  type SemanticTone,
} from './codexFormatters';
import styles from './CodexProbeReportModal.module.scss';

export interface CodexProbeReportModalProps {
  open: boolean;
  onClose: () => void;
  run?: CodexProbeRunRecord | null;
  runId?: string | null;
  managerServiceBase?: string;
  managementKey?: string;
  onReprobe?: () => void;
  reprobeDisabled?: boolean;
}

const pillToneClass: Record<SemanticTone, string> = {
  success: styles.pillSuccess,
  warning: styles.pillWarning,
  danger: styles.pillDanger,
  info: styles.pillInfo,
  neutral: styles.pillNeutral,
};

function formatPrettyDetailJson(raw?: string): string {
  if (!raw?.trim()) return '';
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}

export function CodexProbeReportModal({
  open,
  onClose,
  run: initialRun = null,
  runId = null,
  managerServiceBase = '',
  managementKey: managementKeyProp,
  onReprobe,
  reprobeDisabled = false,
}: CodexProbeReportModalProps) {
  const { t, i18n } = useTranslation();
  const storeManagementKey = useAuthStore((state) => state?.managementKey ?? '');
  const managementKey = managementKeyProp ?? storeManagementKey;

  const [fetchedState, setFetchedState] = useState<{
    runId: string;
    loading: boolean;
    error: string;
    trialHold: boolean;
    item: CodexProbeRunRecord | null;
  }>({
    runId: '',
    loading: false,
    error: '',
    trialHold: false,
    item: null,
  });

  const needsFetch =
    open &&
    !initialRun &&
    Boolean(runId) &&
    Boolean(managerServiceBase) &&
    Boolean(managementKey) &&
    !isPanelLiteRuntime();

  useEffect(() => {
    if (!needsFetch || !runId) return;
    const controller = new AbortController();

    extensionsApi
      .getCodexProbeRun(managerServiceBase, managementKey, runId, controller.signal)
      .then((res) => {
        if (controller.signal.aborted) return;
        if (res.status === 'trial_hold_uninitialized') {
          setFetchedState({
            runId,
            loading: false,
            error: '',
            trialHold: true,
            item: null,
          });
          return;
        }
        setFetchedState({
          runId,
          loading: false,
          error: '',
          trialHold: false,
          item: res.item ?? null,
        });
      })
      .catch((err: unknown) => {
        if (controller.signal.aborted) return;
        setFetchedState({
          runId,
          loading: false,
          error: err instanceof Error ? err.message : String(err ?? ''),
          trialHold: false,
          item: null,
        });
      });

    return () => {
      controller.abort();
    };
  }, [managementKey, managerServiceBase, needsFetch, runId]);

  const activeRun =
    initialRun ?? (runId && fetchedState.runId === runId ? fetchedState.item : null);
  const isLoading = needsFetch && (fetchedState.runId !== runId || fetchedState.loading);
  const loadError = runId && fetchedState.runId === runId ? fetchedState.error : '';
  const isTrialHold = runId && fetchedState.runId === runId ? fetchedState.trialHold : false;

  const verdictInfo = activeRun ? formatProbeVerdict(activeRun.verdict, t) : null;
  const actionInfo = activeRun
    ? formatProbeAction(activeRun.action_taken, activeRun.suppressed_reason, t)
    : null;
  const audioInfo = activeRun ? formatAudioProbeStatus(activeRun.audio_step_status, t) : null;
  const topPOk = activeRun ? isTopPNormal(activeRun.text_top_p, activeRun.text_top_p_ok) : null;
  const formattedDetail = formatPrettyDetailJson(activeRun?.detail_json);

  return (
    <Modal
      open={open}
      onClose={onClose}
      width={720}
      title={t('codex_ext.report_modal_title', { defaultValue: 'GPT 降智双探针诊断报告' })}
      footer={
        <div className={styles.footerActions}>
          {onReprobe ? (
            <Button
              variant="secondary"
              size="sm"
              disabled={reprobeDisabled || isLoading}
              onClick={onReprobe}
            >
              <IconRefreshCw size={14} />
              {t('codex_ext.reprobe_button', { defaultValue: '再次探测' })}
            </Button>
          ) : null}
          <Button variant="primary" size="sm" onClick={onClose}>
            {t('common.close', { defaultValue: '关闭' })}
          </Button>
        </div>
      }
    >
      <div className={styles.body} data-testid="codex-probe-report-modal">
        {isLoading ? (
          <div className={styles.loadingBox}>
            <LoadingSpinner size={20} />
            <span>{t('common.loading', { defaultValue: '加载中...' })}</span>
          </div>
        ) : isTrialHold ? (
          <div className={styles.noticeBanner} data-testid="trial-hold-banner">
            <IconInfo size={16} />
            <span>
              {t('codex_ext.trial_hold_notice', {
                defaultValue:
                  '系统正处于升级试运行写冻结期（trial_hold_uninitialized），扩展表尚未初始化，暂时无法读取探针历史报告。',
              })}
            </span>
          </div>
        ) : loadError ? (
          <div className={`${styles.noticeBanner} ${styles.noticeDanger}`} role="alert">
            <IconTriangleAlert size={16} />
            <span>{loadError}</span>
          </div>
        ) : !activeRun ? (
          <div className={styles.noticeBanner}>
            <IconInfo size={16} />
            <span>
              {t('codex_ext.report_empty', {
                defaultValue: '暂无可用的双探针诊断报告记录，请先执行一次主动探测。',
              })}
            </span>
          </div>
        ) : (
          <>
            <section className={styles.verdictCard} data-testid="probe-report-verdict">
              <div className={styles.verdictTop}>
                <div className={styles.targetHeading}>
                  <strong>{activeRun.display_name || activeRun.target_id}</strong>
                  <span>
                    {activeRun.target_kind}:{activeRun.target_id} · {activeRun.model}
                  </span>
                </div>
                <div className={styles.verdictPills}>
                  {verdictInfo ? (
                    <span
                      className={`${styles.pill} ${pillToneClass[verdictInfo.tone]}`}
                      data-testid="probe-verdict-pill"
                    >
                      {verdictInfo.label}
                    </span>
                  ) : null}
                  {actionInfo ? (
                    <span
                      className={`${styles.pill} ${pillToneClass[actionInfo.tone]}`}
                      data-testid="probe-action-pill"
                    >
                      {actionInfo.label}
                    </span>
                  ) : null}
                </div>
              </div>

              <div className={styles.metaStrip}>
                <span>
                  {t('codex_ext.report_run_id', { defaultValue: 'Run ID' })}:{' '}
                  <code>{activeRun.run_id}</code>
                </span>
                <span>
                  {t('codex_ext.report_trigger', { defaultValue: '触发来源' })}:{' '}
                  <code>{activeRun.trigger_source}</code>
                </span>
                <span>
                  {t('codex_ext.report_started_at', { defaultValue: '开始时间' })}:{' '}
                  {formatCodexTimestamp(activeRun.started_at_ms, i18n?.language)}
                </span>
                {activeRun.finished_at_ms ? (
                  <span>
                    {t('codex_ext.report_finished_at', { defaultValue: '完成时间' })}:{' '}
                    {formatCodexTimestamp(activeRun.finished_at_ms, i18n?.language)}
                  </span>
                ) : null}
              </div>

              {activeRun.suppressed_reason ? (
                <div
                  className={`${styles.noticeBanner} ${styles.noticeWarning}`}
                  data-testid="probe-suppressed-banner"
                >
                  <IconTriangleAlert size={16} />
                  <span>
                    {t('codex_ext.suppressed_action_notice', {
                      reason: activeRun.suppressed_reason,
                      defaultValue: `已抑制处置动作（无可用替代路径）：${activeRun.suppressed_reason}`,
                    })}
                  </span>
                </div>
              ) : null}
            </section>

            <div className={styles.sectionGrid}>
              <section className={styles.sectionCard} data-testid="probe-report-text-section">
                <div className={styles.sectionHeader}>
                  <h4>
                    {t('codex_ext.text_probe_title', { defaultValue: '步骤 1 · 文本采样探针' })}
                  </h4>
                  <span
                    className={`${styles.pill} ${
                      topPOk === true
                        ? styles.pillSuccess
                        : topPOk === false
                          ? styles.pillDanger
                          : styles.pillNeutral
                    }`}
                  >
                    {topPOk === true
                      ? t('codex_ext.top_p_pass', { defaultValue: 'top_p 通过' })
                      : topPOk === false
                        ? t('codex_ext.top_p_fail', { defaultValue: 'top_p 异常偏离' })
                        : activeRun.text_step_status || '—'}
                  </span>
                </div>

                <dl className={styles.kvList}>
                  <div className={styles.kvRow}>
                    <dt>{t('codex_ext.step_status', { defaultValue: '步骤状态' })}</dt>
                    <dd className={styles.mono}>{activeRun.text_step_status || '—'}</dd>
                  </div>
                  <div className={styles.kvRow}>
                    <dt>{t('codex_ext.top_p_value', { defaultValue: '返回 top_p' })}</dt>
                    <dd
                      className={`${styles.mono} ${
                        topPOk === true
                          ? styles.passText
                          : topPOk === false
                            ? styles.failText
                            : ''
                      }`}
                      data-testid="probe-text-top-p"
                    >
                      {formatTopPValue(activeRun.text_top_p)}{' '}
                      {topPOk === true
                        ? '(|top_p - 1.0| < 1e-9 ✓)'
                        : topPOk === false
                          ? '(|top_p - 1.0| >= 1e-9 ✗)'
                          : ''}
                    </dd>
                  </div>
                  <div className={styles.kvRow}>
                    <dt>{t('codex_ext.latency', { defaultValue: '延迟' })}</dt>
                    <dd data-testid="probe-text-latency">
                      {formatLatencyMs(activeRun.text_latency_ms)}
                    </dd>
                  </div>
                  <div className={styles.kvRow}>
                    <dt>{t('codex_ext.tokens_in_out', { defaultValue: '输入 / 输出 Tokens' })}</dt>
                    <dd data-testid="probe-text-tokens">
                      {formatTokenPair(activeRun.text_input_tokens, activeRun.text_output_tokens)}
                    </dd>
                  </div>
                </dl>
              </section>

              <section className={styles.sectionCard} data-testid="probe-report-audio-section">
                <div className={styles.sectionHeader}>
                  <h4>
                    {t('codex_ext.audio_probe_title', { defaultValue: '步骤 2 · 音频模态探针' })}
                  </h4>
                  {audioInfo ? (
                    <span
                      className={`${styles.pill} ${pillToneClass[audioInfo.tone]}`}
                      data-testid="probe-audio-status-pill"
                    >
                      {audioInfo.label}
                    </span>
                  ) : null}
                </div>

                <dl className={styles.kvList}>
                  <div className={styles.kvRow}>
                    <dt>{t('codex_ext.audio_capable', { defaultValue: '模型声明音频能力' })}</dt>
                    <dd data-testid="probe-audio-capable">
                      {activeRun.audio_capable
                        ? t('codex_ext.audio_capable_yes', { defaultValue: '支持 (audio_capable)' })
                        : t('codex_ext.audio_capable_no', { defaultValue: '未声明音频能力' })}
                    </dd>
                  </div>
                  <div className={styles.kvRow}>
                    <dt>{t('codex_ext.audio_reply', { defaultValue: '音频识别回复' })}</dt>
                    <dd className={styles.mono} data-testid="probe-audio-reply">
                      {activeRun.audio_reply || '—'}
                    </dd>
                  </div>
                  <div className={styles.kvRow}>
                    <dt>{t('codex_ext.audio_http_status', { defaultValue: 'HTTP 状态码' })}</dt>
                    <dd className={styles.mono} data-testid="probe-audio-http-status">
                      {activeRun.audio_http_status ? `HTTP ${activeRun.audio_http_status}` : '—'}
                    </dd>
                  </div>
                  <div className={styles.kvRow}>
                    <dt>{t('codex_ext.latency', { defaultValue: '延迟' })}</dt>
                    <dd data-testid="probe-audio-latency">
                      {formatLatencyMs(activeRun.audio_latency_ms)}
                    </dd>
                  </div>
                  <div className={styles.kvRow}>
                    <dt>{t('codex_ext.tokens_in_out', { defaultValue: '输入 / 输出 Tokens' })}</dt>
                    <dd data-testid="probe-audio-tokens">
                      {formatTokenPair(activeRun.audio_input_tokens, activeRun.audio_output_tokens)}
                    </dd>
                  </div>
                </dl>
              </section>
            </div>

            <section className={styles.sectionCard} data-testid="probe-report-metadata-section">
              <div className={styles.sectionHeader}>
                <h4>
                  {t('codex_ext.response_metadata_title', { defaultValue: '上游响应头与模型元数据' })}
                </h4>
              </div>
              <dl className={styles.kvList}>
                <div className={styles.kvRow}>
                  <dt>response_model</dt>
                  <dd className={styles.mono} data-testid="probe-meta-response-model">
                    {activeRun.response_model || '—'}
                  </dd>
                </div>
                <div className={styles.kvRow}>
                  <dt>service_tier</dt>
                  <dd className={styles.mono} data-testid="probe-meta-service-tier">
                    {activeRun.service_tier || '—'}
                  </dd>
                </div>
                <div className={styles.kvRow}>
                  <dt>x-codex-safety-buffering-enabled</dt>
                  <dd
                    className={`${styles.mono} ${
                      activeRun.safety_buffering_enabled === true ? styles.warnText : ''
                    }`}
                    data-testid="probe-meta-safety-buffering"
                  >
                    {typeof activeRun.safety_buffering_enabled === 'boolean'
                      ? String(activeRun.safety_buffering_enabled)
                      : '—'}
                  </dd>
                </div>
                <div className={styles.kvRow}>
                  <dt>x-codex-safety-buffering-faster-model</dt>
                  <dd className={styles.mono} data-testid="probe-meta-faster-model">
                    {activeRun.safety_buffering_faster_model || '—'}
                  </dd>
                </div>
                <div className={styles.kvRow}>
                  <dt>cf-ray / PoP</dt>
                  <dd className={styles.mono} data-testid="probe-meta-cf-ray">
                    {activeRun.cf_ray || activeRun.cf_ray_pop
                      ? [
                          activeRun.cf_ray || '—',
                          activeRun.cf_ray_pop ? `PoP: ${activeRun.cf_ray_pop}` : null,
                        ]
                          .filter(Boolean)
                          .join(' · ')
                      : '—'}
                  </dd>
                </div>
              </dl>
            </section>

            {formattedDetail ? (
              <details className={styles.rawDetails}>
                <summary>
                  {t('codex_ext.raw_detail_json', { defaultValue: '原始诊断明细 (detail_json)' })}
                </summary>
                <pre>{formattedDetail}</pre>
              </details>
            ) : null}
          </>
        )}
      </div>
    </Modal>
  );
}
