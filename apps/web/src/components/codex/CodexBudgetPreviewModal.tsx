import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { LoadingSpinner } from '@/components/ui/LoadingSpinner';
import { Modal } from '@/components/ui/Modal';
import type {
  CodexActivationSchedulePreviewResponse,
  CodexProbeBudgetPreviewResponse,
} from '@/types';
import styles from './CodexBudgetPreviewModal.module.scss';

export interface CodexBudgetPreviewModalProps {
  open: boolean;
  kind: 'activation' | 'probe';
  title?: string;
  description?: string;
  confirmLabel?: string;
  loading?: boolean;
  submitting?: boolean;
  error?: string;
  activationPreview?: CodexActivationSchedulePreviewResponse | null;
  probePreview?: CodexProbeBudgetPreviewResponse | null;
  onConfirm: (previewId: string) => void;
  onClose: () => void;
}

export function CodexBudgetPreviewModal({
  open,
  kind,
  title,
  description,
  confirmLabel,
  loading = false,
  submitting = false,
  error = '',
  activationPreview = null,
  probePreview = null,
  onConfirm,
  onClose,
}: CodexBudgetPreviewModalProps) {
  const { t } = useTranslation();

  const resolvedTitle =
    title ||
    (kind === 'activation'
      ? t('codex_ext.budget_preview_activation_title', {
          defaultValue: '激活计划预算与影响范围确认',
        })
      : t('codex_ext.budget_preview_probe_title', {
          defaultValue: '降智双探针预算与影响范围确认',
        }));

  const resolvedDescription =
    description ||
    (kind === 'activation'
      ? t('codex_ext.budget_preview_activation_desc', {
          defaultValue:
            '请确认以下计费预算与触发窗口预览。确认后将携带本次预览凭证直接提交，无需重复输入管理员密钥。',
        })
      : t('codex_ext.budget_preview_probe_desc', {
          defaultValue:
            '主动双探针会消耗少量推理额度（约 21–88 Tokens/目标）。确认后将携带本次预览凭证执行，无需重复输入管理员密钥。',
        }));

  const previewId =
    kind === 'activation'
      ? (activationPreview?.preview_id ?? '')
      : (probePreview?.preview_id ?? '');

  const canConfirm =
    !loading &&
    !submitting &&
    !error &&
    Boolean(previewId) &&
    (kind === 'activation'
      ? Boolean(activationPreview?.valid)
      : (probePreview?.eligible_count ?? 0) > 0);

  return (
    <Modal
      open={open}
      onClose={onClose}
      closeDisabled={submitting}
      width={620}
      title={resolvedTitle}
      footer={
        <div className={styles.footerActions}>
          <Button variant="secondary" size="sm" onClick={onClose} disabled={submitting}>
            {t('common.cancel', { defaultValue: '取消' })}
          </Button>
          <Button
            variant="primary"
            size="sm"
            loading={submitting}
            disabled={!canConfirm}
            data-testid="budget-preview-confirm-btn"
            onClick={() => onConfirm(previewId)}
          >
            {confirmLabel || t('codex_ext.confirm_execute', { defaultValue: '确认并提交' })}
          </Button>
        </div>
      }
    >
      <div className={styles.body} data-testid="codex-budget-preview-modal">
        <p className={styles.description}>{resolvedDescription}</p>

        {loading ? (
          <div className={styles.loadingBox}>
            <LoadingSpinner size={20} />
            <span>
              {t('codex_ext.preview_calculating', { defaultValue: '正在计算预算与影响范围...' })}
            </span>
          </div>
        ) : error ? (
          <div className={`${styles.alertBox} ${styles.alertError}`} role="alert">
            {error}
          </div>
        ) : kind === 'activation' && activationPreview ? (
          <>
            <div className={styles.summaryGrid}>
              <div className={styles.metricBox}>
                <span>{t('codex_ext.eligible_accounts', { defaultValue: '受影响账号数' })}</span>
                <strong data-testid="preview-eligible-accounts">
                  {activationPreview.eligible_accounts}
                </strong>
              </div>
              <div className={styles.metricBox}>
                <span>{t('codex_ext.estimated_daily_calls', { defaultValue: '预计日调用次数' })}</span>
                <strong data-testid="preview-daily-calls">
                  {activationPreview.estimated_daily_calls}
                </strong>
              </div>
              <div className={styles.metricBox}>
                <span>
                  {t('codex_ext.estimated_daily_tokens', { defaultValue: '预计日消耗 Tokens' })}
                </span>
                <strong data-testid="preview-daily-tokens">
                  {activationPreview.estimated_daily_tokens}
                </strong>
              </div>
            </div>

            {activationPreview.preview_id ? (
              <div className={styles.previewIdRow}>
                <span>preview_id</span>
                <code data-testid="preview-id-value">{activationPreview.preview_id}</code>
              </div>
            ) : null}

            {activationPreview.errors && activationPreview.errors.length > 0 ? (
              <div
                className={`${styles.alertBox} ${styles.alertError}`}
                role="alert"
                data-testid="preview-errors"
              >
                <strong>{t('codex_ext.preview_validation_errors', { defaultValue: '校验错误' })}</strong>
                <ul>
                  {activationPreview.errors.map((errItem) => (
                    <li key={errItem}>{errItem}</li>
                  ))}
                </ul>
              </div>
            ) : null}

            {activationPreview.warnings && activationPreview.warnings.length > 0 ? (
              <div
                className={`${styles.alertBox} ${styles.alertWarning}`}
                data-testid="preview-warnings"
              >
                <strong>{t('codex_ext.preview_warnings', { defaultValue: '风险提示' })}</strong>
                <ul>
                  {activationPreview.warnings.map((warnItem) => (
                    <li key={warnItem}>{warnItem}</li>
                  ))}
                </ul>
              </div>
            ) : null}

            {activationPreview.next_fire_times_iso &&
            activationPreview.next_fire_times_iso.length > 0 ? (
              <div className={styles.fireTimesCard}>
                <h4>
                  {t('codex_ext.next_fire_times_title', { defaultValue: '未来 5 次预计触发时刻' })}
                </h4>
                <ol className={styles.fireTimesList} data-testid="preview-fire-times">
                  {activationPreview.next_fire_times_iso.slice(0, 5).map((iso) => (
                    <li key={iso}>{iso}</li>
                  ))}
                </ol>
              </div>
            ) : null}
          </>
        ) : kind === 'probe' && probePreview ? (
          <>
            <div className={styles.summaryGrid}>
              <div className={styles.metricBox}>
                <span>{t('codex_ext.probe_eligible_count', { defaultValue: '可执行目标' })}</span>
                <strong data-testid="preview-probe-eligible">{probePreview.eligible_count}</strong>
              </div>
              <div className={styles.metricBox}>
                <span>{t('codex_ext.probe_blocked_count', { defaultValue: '受限/跳过目标' })}</span>
                <strong data-testid="preview-probe-blocked">{probePreview.blocked_count}</strong>
              </div>
              <div className={styles.metricBox}>
                <span>{t('codex_ext.probe_estimated_steps', { defaultValue: '预计总步数' })}</span>
                <strong data-testid="preview-probe-steps">
                  {probePreview.total_estimated_steps}
                </strong>
              </div>
              <div className={styles.metricBox}>
                <span>
                  {t('codex_ext.probe_estimated_tokens', { defaultValue: '预计消耗 Tokens' })}
                </span>
                <strong data-testid="preview-probe-tokens">
                  {probePreview.total_estimated_tokens}
                </strong>
              </div>
            </div>

            {probePreview.preview_id ? (
              <div className={styles.previewIdRow}>
                <span>preview_id</span>
                <code data-testid="preview-id-value">{probePreview.preview_id}</code>
              </div>
            ) : null}

            {probePreview.targets && probePreview.targets.length > 0 ? (
              <div className={styles.tableWrap}>
                <table className={styles.table} data-testid="preview-probe-targets-table">
                  <thead>
                    <tr>
                      <th>{t('codex_ext.col_target', { defaultValue: '目标' })}</th>
                      <th>{t('codex_ext.col_model', { defaultValue: '模型' })}</th>
                      <th>{t('codex_ext.col_hourly_budget', { defaultValue: '小时配额' })}</th>
                      <th>{t('codex_ext.col_estimated_tokens', { defaultValue: '预计 Tokens' })}</th>
                      <th>{t('codex_ext.col_status', { defaultValue: '状态' })}</th>
                    </tr>
                  </thead>
                  <tbody>
                    {probePreview.targets.map((target) => (
                      <tr key={`${target.target_kind}:${target.target_id}`}>
                        <td className={styles.mono}>
                          {target.target_kind}:{target.target_id}
                        </td>
                        <td className={styles.mono}>
                          {target.model}
                          {target.audio_capable ? ' (audio)' : ''}
                        </td>
                        <td>
                          {target.hourly_used} / {target.hourly_limit}
                        </td>
                        <td>{target.estimated_tokens}</td>
                        <td>
                          {target.can_run ? (
                            <span className={`${styles.statusPill} ${styles.statusCanRun}`}>
                              {t('codex_ext.status_can_run', { defaultValue: '可执行' })}
                            </span>
                          ) : (
                            <span
                              className={`${styles.statusPill} ${styles.statusBlocked}`}
                              title={target.blocked_reason}
                            >
                              {target.blocked_reason ||
                                t('codex_ext.status_blocked', { defaultValue: '受限' })}
                            </span>
                          )}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            ) : null}
          </>
        ) : null}
      </div>
    </Modal>
  );
}
