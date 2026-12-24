import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  CodexBudgetPreviewModal,
  CodexDegradationBadge,
  CodexProbeReportModal,
  DEFAULT_ACTIVATION_MODEL,
  formatAudioProbeStatus,
  formatCodexTimestamp,
  formatLatencyMs,
  formatProbeAction,
  formatProbeVerdict,
  formatTokenPair,
  formatTopPValue,
  isPanelLiteRuntime,
  useCodexSingleProbe,
  type SemanticTone,
} from '@/components/codex';
import { Button } from '@/components/ui/Button';
import {
  IconActivity,
  IconFileText,
  IconInfo,
  IconPlus,
  IconRefreshCw,
  IconTriangleAlert,
} from '@/components/ui/icons';
import { Input } from '@/components/ui/Input';
import { LoadingSpinner } from '@/components/ui/LoadingSpinner';
import { Select, type SelectOption } from '@/components/ui/Select';
import { SelectionCheckbox } from '@/components/ui/SelectionCheckbox';
import { ToggleSwitch } from '@/components/ui/ToggleSwitch';
import { extensionsApi } from '@/services/api/extensions';
import { useAuthStore, useNotificationStore } from '@/stores';
import type {
  CodexCoverageWindowRecord,
  CodexProbeAction,
  CodexProbeBudgetPreviewResponse,
  CodexProbePolicyConfig,
  CodexProbeRunRecord,
  CodexProbeTargetSpec,
  CodexResponseObservationRecord,
  CodexTargetDegradationSummary,
} from '@/types';
import styles from './CodexDegradationConsole.module.scss';

export interface CodexDegradationConsoleProps {
  managerServiceAvailable: boolean;
  managerServiceBase: string;
  managementKey?: string;
  writable?: boolean;
  trialHold?: boolean;
}

type ConsoleSubTab = 'targets' | 'runs' | 'observations' | 'coverage';

const DEFAULT_PROBE_POLICY: CodexProbePolicyConfig = {
  action: 'alert_only',
  auto_recheck_on_passive: true,
  scheduled_enabled: false,
  scheduled_interval_min: 180,
  hourly_budget_per_target: 1,
  default_model: DEFAULT_ACTIVATION_MODEL,
  audio_capable_models: [DEFAULT_ACTIVATION_MODEL],
  lease_duration_sec: 600,
};

const pillToneClass: Record<SemanticTone, string> = {
  success: styles.pillSuccess,
  warning: styles.pillWarning,
  danger: styles.pillDanger,
  info: styles.pillInfo,
  neutral: styles.pillNeutral,
};

function normalizePolicy(raw?: CodexProbePolicyConfig | null): CodexProbePolicyConfig {
  return {
    ...DEFAULT_PROBE_POLICY,
    ...(raw ?? {}),
    action: raw?.action || 'alert_only',
    auto_recheck_on_passive: raw?.auto_recheck_on_passive ?? true,
    scheduled_enabled: Boolean(raw?.scheduled_enabled),
    scheduled_interval_min:
      typeof raw?.scheduled_interval_min === 'number' && raw.scheduled_interval_min > 0
        ? raw.scheduled_interval_min
        : 180,
    hourly_budget_per_target:
      typeof raw?.hourly_budget_per_target === 'number' && raw.hourly_budget_per_target >= 0
        ? raw.hourly_budget_per_target
        : 1,
    default_model: raw?.default_model || DEFAULT_ACTIVATION_MODEL,
    audio_capable_models: Array.isArray(raw?.audio_capable_models)
      ? [...raw.audio_capable_models]
      : [DEFAULT_ACTIVATION_MODEL],
    lease_duration_sec:
      typeof raw?.lease_duration_sec === 'number' && raw.lease_duration_sec > 0
        ? raw.lease_duration_sec
        : 600,
  };
}

function toTargetSpec(
  summary: CodexTargetDegradationSummary,
  policy: CodexProbePolicyConfig
): CodexProbeTargetSpec {
  const model = summary.model || policy.default_model || DEFAULT_ACTIVATION_MODEL;
  const audioCapable = (policy.audio_capable_models ?? []).includes(model);
  return {
    target_kind:
      summary.target_kind === 'provider' || summary.target_kind === 'key'
        ? summary.target_kind
        : 'auth',
    target_id: summary.target_id,
    binding_rev: summary.binding_rev,
    display_name: summary.display_name,
    model,
    audio_capable: audioCapable,
  };
}

export function CodexDegradationConsole({
  managerServiceAvailable,
  managerServiceBase,
  managementKey: managementKeyProp,
  writable = true,
  trialHold = false,
}: CodexDegradationConsoleProps) {
  const { t, i18n } = useTranslation();
  const storeManagementKey = useAuthStore((state) => state?.managementKey ?? '');
  const managementKey = managementKeyProp ?? storeManagementKey;
  const showNotification = useNotificationStore((state) => state?.showNotification);

  const isPanelLite = !managerServiceAvailable || isPanelLiteRuntime();

  const [activeTab, setActiveTab] = useState<ConsoleSubTab>('targets');
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState('');
  const [trialHoldUninitialized, setTrialHoldUninitialized] = useState(trialHold);

  const [policy, setPolicy] = useState<CodexProbePolicyConfig>(DEFAULT_PROBE_POLICY);
  const [newAudioModel, setNewAudioModel] = useState('');
  const [savingPolicy, setSavingPolicy] = useState(false);

  const [targets, setTargets] = useState<CodexTargetDegradationSummary[]>([]);
  const [selectedTargetKeys, setSelectedTargetKeys] = useState<Set<string>>(() => new Set());
  const [runs, setRuns] = useState<CodexProbeRunRecord[]>([]);
  const [runsTargetFilter, setRunsTargetFilter] = useState('');
  const [observations, setObservations] = useState<CodexResponseObservationRecord[]>([]);
  const [coverageWindows, setCoverageWindows] = useState<CodexCoverageWindowRecord[]>([]);

  // 批量双探针预算预览弹窗状态
  const [batchPreviewState, setBatchPreviewState] = useState<{
    open: boolean;
    loading: boolean;
    submitting: boolean;
    error: string;
    targets: CodexProbeTargetSpec[];
    preview: CodexProbeBudgetPreviewResponse | null;
  }>({
    open: false,
    loading: false,
    submitting: false,
    error: '',
    targets: [],
    preview: null,
  });

  const abortRef = useRef<AbortController | null>(null);
  const tRef = useRef(t);
  tRef.current = t;

  const loadAll = useCallback(async () => {
    if (isPanelLite || !managerServiceBase || !managementKey) return;
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;

    setLoading(true);
    setLoadError('');

    try {
      const [policyRes, targetsRes, runsRes, obsRes, covRes] = await Promise.all([
        extensionsApi.getCodexProbePolicy(managerServiceBase, managementKey, controller.signal),
        extensionsApi.listCodexTargetDegradations(
          managerServiceBase,
          managementKey,
          controller.signal
        ),
        extensionsApi.listCodexProbeRuns(
          managerServiceBase,
          managementKey,
          { limit: 50 },
          controller.signal
        ),
        extensionsApi.listCodexObservations(
          managerServiceBase,
          managementKey,
          { limit: 80 },
          controller.signal
        ),
        extensionsApi.listCodexCoverageWindows(
          managerServiceBase,
          managementKey,
          { limit: 30 },
          controller.signal
        ),
      ]);
      if (controller.signal.aborted) return;

      const isTrial =
        trialHold ||
        policyRes.status === 'trial_hold_uninitialized' ||
        targetsRes.status === 'trial_hold_uninitialized' ||
        runsRes.status === 'trial_hold_uninitialized' ||
        obsRes.status === 'trial_hold_uninitialized' ||
        covRes.status === 'trial_hold_uninitialized';
      setTrialHoldUninitialized(isTrial);

      if (!isTrial && policyRes.policy) {
        setPolicy(normalizePolicy(policyRes.policy));
      }
      setTargets(isTrial ? [] : targetsRes.items);
      setRuns(isTrial ? [] : runsRes.items);
      setObservations(isTrial ? [] : obsRes.items);
      setCoverageWindows(isTrial ? [] : covRes.items);
    } catch (err: unknown) {
      if (controller.signal.aborted) return;
      setLoadError(
        err instanceof Error
          ? err.message
          : tRef.current('codex_ext.load_probe_failed', { defaultValue: '加载 GPT 降智巡检数据失败' })
      );
    } finally {
      if (!controller.signal.aborted) {
        setLoading(false);
      }
    }
  }, [isPanelLite, managementKey, managerServiceBase, trialHold]);

  useEffect(() => {
    if (isPanelLite) return;
    void loadAll();
    return () => {
      abortRef.current?.abort();
    };
  }, [isPanelLite, loadAll]);

  const singleProbe = useCodexSingleProbe({
    managerServiceBase,
    managementKey,
    onProbeCompleted: async () => {
      await loadAll();
    },
  });

  const handleSavePolicy = useCallback(async () => {
    if (isPanelLite || !managerServiceBase || !managementKey) return;
    setSavingPolicy(true);
    try {
      const res = await extensionsApi.saveCodexProbePolicy(
        managerServiceBase,
        managementKey,
        policy
      );
      if (res.policy) {
        setPolicy(normalizePolicy(res.policy));
      }
      showNotification?.(
        t('codex_ext.probe_policy_saved', { defaultValue: '降智巡检策略已保存' }),
        'success'
      );
    } catch (err: unknown) {
      showNotification?.(
        err instanceof Error
          ? err.message
          : t('codex_ext.save_failed', { defaultValue: '保存策略失败' }),
        'error'
      );
    } finally {
      setSavingPolicy(false);
    }
  }, [isPanelLite, managementKey, managerServiceBase, policy, showNotification, t]);

  const handleAddAudioModel = () => {
    const trimmed = newAudioModel.trim();
    if (!trimmed) return;
    const parts = trimmed
      .split(/[\s,;，；]+/)
      .map((item) => item.trim())
      .filter(Boolean);
    setPolicy((prev) => {
      const next = new Set(prev.audio_capable_models ?? []);
      parts.forEach((p) => next.add(p));
      return { ...prev, audio_capable_models: Array.from(next) };
    });
    setNewAudioModel('');
  };

  const handleRemoveAudioModel = (model: string) => {
    setPolicy((prev) => ({
      ...prev,
      audio_capable_models: (prev.audio_capable_models ?? []).filter((m) => m !== model),
    }));
  };

  const targetKey = (item: CodexTargetDegradationSummary) =>
    `${item.target_kind}:${item.target_id}`;

  const toggleTargetSelection = (key: string) => {
    setSelectedTargetKeys((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  };

  const allTargetsSelected =
    targets.length > 0 && targets.every((item) => selectedTargetKeys.has(targetKey(item)));

  const toggleSelectAllTargets = (checked: boolean) => {
    if (checked) {
      setSelectedTargetKeys(new Set(targets.map(targetKey)));
    } else {
      setSelectedTargetKeys(new Set());
    }
  };

  const handleOpenBatchProbePreview = useCallback(async () => {
    if (isPanelLite || !managerServiceBase || !managementKey) return;
    const selectedItems =
      selectedTargetKeys.size > 0
        ? targets.filter((item) => selectedTargetKeys.has(targetKey(item)))
        : targets;
    if (selectedItems.length === 0) return;

    const specs = selectedItems.map((item) => toTargetSpec(item, policy));
    setBatchPreviewState({
      open: true,
      loading: true,
      submitting: false,
      error: '',
      targets: specs,
      preview: null,
    });

    try {
      const preview = await extensionsApi.previewCodexProbeBudget(
        managerServiceBase,
        managementKey,
        specs
      );
      setBatchPreviewState((prev) => ({
        ...prev,
        loading: false,
        preview,
      }));
    } catch (err: unknown) {
      setBatchPreviewState((prev) => ({
        ...prev,
        loading: false,
        error:
          err instanceof Error
            ? err.message
            : t('codex_ext.probe_preview_failed', { defaultValue: '批量预算预览失败' }),
      }));
    }
  }, [isPanelLite, managementKey, managerServiceBase, policy, selectedTargetKeys, t, targets]);

  const handleConfirmBatchProbe = useCallback(
    async (previewId: string) => {
      if (isPanelLite || !managerServiceBase || !managementKey) return;
      setBatchPreviewState((prev) => ({ ...prev, submitting: true, error: '' }));
      try {
        const res = await extensionsApi.runCodexBatchProbe(managerServiceBase, managementKey, {
          targets: batchPreviewState.targets,
          trigger_source: 'manual_batch',
          preview_id: previewId,
        });
        setBatchPreviewState((prev) => ({ ...prev, open: false, submitting: false }));
        showNotification?.(
          t('codex_ext.batch_probe_done', {
            count: res.items?.length ?? 0,
            defaultValue: `批量双探针已完成，共生成 ${res.items?.length ?? 0} 份诊断报告`,
          }),
          'success'
        );
        await loadAll();
      } catch (err: unknown) {
        setBatchPreviewState((prev) => ({
          ...prev,
          submitting: false,
          error:
            err instanceof Error
              ? err.message
              : t('codex_ext.batch_probe_failed', { defaultValue: '批量双探针执行失败' }),
        }));
      }
    },
    [
      batchPreviewState.targets,
      isPanelLite,
      loadAll,
      managementKey,
      managerServiceBase,
      showNotification,
      t,
    ]
  );

  const filteredRuns = useMemo(() => {
    const keyword = runsTargetFilter.trim().toLowerCase();
    if (!keyword) return runs;
    return runs.filter(
      (run) =>
        run.target_id.toLowerCase().includes(keyword) ||
        (run.display_name ?? '').toLowerCase().includes(keyword) ||
        run.model.toLowerCase().includes(keyword)
    );
  }, [runs, runsTargetFilter]);

  const actionOptions = useMemo<SelectOption[]>(
    () => [
      {
        value: 'alert_only',
        label: t('codex_ext.action_alert_only', { defaultValue: '仅告警 (alert_only)' }),
      },
      {
        value: 'deprioritize',
        label: t('codex_ext.action_deprioritize', { defaultValue: '软降权 (deprioritize)' }),
      },
      {
        value: 'cooldown_switch',
        label: t('codex_ext.action_cooldown_switch', {
          defaultValue: '临时冷却切换 (cooldown_switch)',
        }),
      },
    ],
    [t]
  );

  // Panel Lite 模式下彻底隐藏，且零后台扩展请求
  if (isPanelLite) {
    return null;
  }

  const controlsDisabled = !writable || trialHoldUninitialized || savingPolicy;

  return (
    <div className={styles.console} data-testid="codex-degradation-console">
      {trialHoldUninitialized ? (
        <div className={styles.noticeBanner} data-testid="trial-hold-banner">
          <IconInfo size={16} />
          <span>
            {t('codex_ext.trial_hold_probe_notice', {
              defaultValue:
                '系统处于升级试运行写冻结期（trial_hold_uninitialized），降智观测与探针表尚未初始化，已切换为只读安全空态。',
            })}
          </span>
        </div>
      ) : null}

      {loadError ? (
        <div className={`${styles.noticeBanner} ${styles.noticeDanger}`} role="alert">
          <IconTriangleAlert size={16} />
          <span>{loadError}</span>
        </div>
      ) : null}

      {/* 降智检测与自动处置策略配置卡片 */}
      <section className={styles.sectionCard} data-testid="codex-probe-policy-section">
        <div className={styles.sectionHeader}>
          <div className={styles.sectionHeading}>
            <h3>
              <IconActivity size={16} />
              {t('codex_ext.degradation_console_title', {
                defaultValue: 'GPT 降智主被动巡检与处置策略',
              })}
            </h3>
            <p>
              {t('codex_ext.degradation_console_desc', {
                defaultValue:
                  '解耦静默降智与 HTTP 失败率：结合被动响应 top_p / safety-buffering 嗅探与能力感知双探针（文本 top_p + 0.5s WAV BEEP/SILENCE），按租约安全门禁执行处置。',
              })}
            </p>
          </div>
          <div className={styles.headerActions}>
            <Button
              variant="secondary"
              size="sm"
              disabled={loading}
              onClick={() => void loadAll()}
            >
              <IconRefreshCw size={14} />
              {t('common.refresh', { defaultValue: '刷新' })}
            </Button>
          </div>
        </div>

        <div className={styles.formGrid}>
          <div className={styles.field}>
            <span className={styles.fieldLabel}>
              {t('codex_ext.probe_action_label', { defaultValue: '确认降智处置动作 (action)' })}
            </span>
            <Select
              value={policy.action}
              options={actionOptions}
              disabled={controlsDisabled}
              ariaLabel="probe-policy-action"
              onChange={(value) =>
                setPolicy((prev) => ({ ...prev, action: value as CodexProbeAction }))
              }
            />
            <span className={styles.fieldHint}>
              {t('codex_ext.probe_action_hint', {
                defaultValue:
                  '仅在受影响客户端授权组存在健康替代节点时才执行降权/冷却，无替代时自动抑制。',
              })}
            </span>
          </div>

          <div className={styles.field}>
            <Input
              id="probe-hourly-budget"
              label={t('codex_ext.hourly_budget_label', {
                defaultValue: '单目标每小时主动探测预算',
              })}
              type="number"
              min="0"
              max="12"
              disabled={controlsDisabled}
              value={String(policy.hourly_budget_per_target)}
              onChange={(event) =>
                setPolicy((prev) => ({
                  ...prev,
                  hourly_budget_per_target: Math.max(0, Number(event.target.value) || 0),
                }))
              }
            />
          </div>

          <div className={styles.field}>
            <Input
              id="probe-default-model"
              label={t('codex_ext.probe_default_model_label', { defaultValue: '默认探针模型' })}
              disabled={controlsDisabled}
              value={policy.default_model}
              onChange={(event) =>
                setPolicy((prev) => ({ ...prev, default_model: event.target.value }))
              }
            />
          </div>

          <div className={styles.field}>
            <Input
              id="probe-lease-duration"
              label={t('codex_ext.lease_duration_label', { defaultValue: '租约时长上限（秒）' })}
              type="number"
              min="60"
              max="900"
              disabled={controlsDisabled}
              value={String(policy.lease_duration_sec)}
              onChange={(event) =>
                setPolicy((prev) => ({
                  ...prev,
                  lease_duration_sec: Math.min(900, Math.max(60, Number(event.target.value) || 600)),
                }))
              }
            />
          </div>

          <div className={styles.field}>
            <div className={styles.switchRow}>
              <div className={styles.switchMeta}>
                <strong>
                  {t('codex_ext.auto_recheck_passive_label', {
                    defaultValue: '被动异常自动触发主动复核',
                  })}
                </strong>
                <span>
                  {t('codex_ext.auto_recheck_passive_desc', {
                    defaultValue: '被动流检出 top_p != 1.0 且小时预算允许时自动派发 1 次独立双探针。',
                  })}
                </span>
              </div>
              <ToggleSwitch
                size="sm"
                checked={policy.auto_recheck_on_passive}
                disabled={controlsDisabled}
                ariaLabel="auto-recheck-passive-toggle"
                onChange={(checked) =>
                  setPolicy((prev) => ({ ...prev, auto_recheck_on_passive: checked }))
                }
              />
            </div>
          </div>

          <div className={styles.field}>
            <div className={styles.switchRow}>
              <div className={styles.switchMeta}>
                <strong>
                  {t('codex_ext.scheduled_probe_label', { defaultValue: '定时周期主动巡检' })}
                </strong>
                <span>
                  {t('codex_ext.scheduled_probe_desc', {
                    defaultValue: `每 ${policy.scheduled_interval_min} 分钟轮巡一次目标池。`,
                  })}
                </span>
              </div>
              <ToggleSwitch
                size="sm"
                checked={policy.scheduled_enabled}
                disabled={controlsDisabled}
                ariaLabel="scheduled-probe-toggle"
                onChange={(checked) =>
                  setPolicy((prev) => ({ ...prev, scheduled_enabled: checked }))
                }
              />
            </div>
          </div>

          <div className={`${styles.field} ${styles.fieldWide}`}>
            <span className={styles.fieldLabel}>
              {t('codex_ext.audio_capable_models_label', {
                defaultValue: '声明支持音频输入的模型白名单 (audio_capable_models)',
              })}
            </span>
            <div className={styles.modelTagsRow} data-testid="audio-capable-models-list">
              {(policy.audio_capable_models ?? []).map((model) => (
                <span key={model} className={styles.modelTag}>
                  <span>{model}</span>
                  <button
                    type="button"
                    className={styles.modelTagRemove}
                    disabled={controlsDisabled}
                    aria-label={`remove-${model}`}
                    onClick={() => handleRemoveAudioModel(model)}
                  >
                    ×
                  </button>
                </span>
              ))}
            </div>
            <div className={styles.modelAddRow}>
              <div className={styles.modelAddInput}>
                <Input
                  id="probe-audio-model-input"
                  placeholder="gpt-6.3-astra, gpt-4o-audio-preview"
                  disabled={controlsDisabled}
                  value={newAudioModel}
                  onChange={(event) => setNewAudioModel(event.target.value)}
                />
              </div>
              <Button
                variant="secondary"
                size="sm"
                disabled={controlsDisabled || !newAudioModel.trim()}
                data-testid="add-audio-model-btn"
                onClick={handleAddAudioModel}
              >
                <IconPlus size={14} />
                {t('codex_ext.add_model_btn', { defaultValue: '添加模型' })}
              </Button>
            </div>
          </div>
        </div>

        <div className={styles.formFooter}>
          <span className={styles.fieldHint}>
            {t('codex_ext.audio_capable_models_hint', {
              defaultValue:
                '白名单内模型拒收内置 WAV（400/415/422）或偏离 BEEP 时将记为 audio_degraded；未声明音频能力的模型跳过或记为 audio_unsupported。',
            })}
          </span>
          <Button
            variant="primary"
            size="sm"
            loading={savingPolicy}
            disabled={controlsDisabled}
            data-testid="save-probe-policy-btn"
            onClick={() => void handleSavePolicy()}
          >
            {t('codex_ext.save_probe_policy_btn', { defaultValue: '保存巡检策略' })}
          </Button>
        </div>
      </section>

      {/* 目标矩阵 / 探针历史 / 被动流观测 / 采样完整性 */}
      <section className={styles.sectionCard}>
        <div className={styles.subTabsBar}>
          <div className={styles.subTabs} role="tablist" aria-label="降智诊断视图切换">
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === 'targets'}
              data-testid="probe-tab-targets"
              className={`${styles.subTabBtn} ${activeTab === 'targets' ? styles.subTabBtnActive : ''}`}
              onClick={() => setActiveTab('targets')}
            >
              {t('codex_ext.tab_targets', { defaultValue: '目标矩阵与批量探测' })} ({targets.length})
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === 'runs'}
              data-testid="probe-tab-runs"
              className={`${styles.subTabBtn} ${activeTab === 'runs' ? styles.subTabBtnActive : ''}`}
              onClick={() => setActiveTab('runs')}
            >
              {t('codex_ext.tab_runs', { defaultValue: '双探针记录' })} ({runs.length})
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === 'observations'}
              data-testid="probe-tab-observations"
              className={`${styles.subTabBtn} ${activeTab === 'observations' ? styles.subTabBtnActive : ''}`}
              onClick={() => setActiveTab('observations')}
            >
              {t('codex_ext.tab_observations', { defaultValue: '被动流观测' })} ({observations.length})
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === 'coverage'}
              data-testid="probe-tab-coverage"
              className={`${styles.subTabBtn} ${activeTab === 'coverage' ? styles.subTabBtnActive : ''}`}
              onClick={() => setActiveTab('coverage')}
            >
              {t('codex_ext.tab_coverage', { defaultValue: '采样完整性' })} ({coverageWindows.length})
            </button>
          </div>

          {activeTab === 'targets' ? (
            <div className={styles.headerActions}>
              <Button
                variant="primary"
                size="sm"
                disabled={controlsDisabled || targets.length === 0}
                data-testid="batch-probe-trigger-btn"
                onClick={() => void handleOpenBatchProbePreview()}
              >
                <IconActivity size={14} />
                {selectedTargetKeys.size > 0
                  ? t('codex_ext.batch_probe_selected', {
                      count: selectedTargetKeys.size,
                      defaultValue: `批量双探针检测（已选 ${selectedTargetKeys.size}）`,
                    })
                  : t('codex_ext.batch_probe_all', { defaultValue: '批量双探针检测（全部目标）' })}
              </Button>
            </div>
          ) : null}
        </div>

        {loading && targets.length === 0 && runs.length === 0 ? (
          <div className={styles.loadingBox}>
            <LoadingSpinner size={20} />
            <span>{t('common.loading', { defaultValue: '加载中...' })}</span>
          </div>
        ) : null}

        {activeTab === 'targets' ? (
          <div className={styles.tableWrap}>
            <table className={styles.table} data-testid="degradation-targets-table">
              <thead>
                <tr>
                  <th>
                    <SelectionCheckbox
                      checked={allTargetsSelected}
                      disabled={targets.length === 0}
                      ariaLabel="select-all-probe-targets"
                      onChange={toggleSelectAllTargets}
                    />
                  </th>
                  <th>{t('codex_ext.col_target', { defaultValue: '目标' })}</th>
                  <th>{t('codex_ext.col_badge', { defaultValue: '降智状态' })}</th>
                  <th>{t('codex_ext.col_anomalies', { defaultValue: '被动 / 3h 主动异常' })}</th>
                  <th>{t('codex_ext.col_top_p_audio', { defaultValue: 'top_p / 音频' })}</th>
                  <th>{t('codex_ext.col_tier_pop', { defaultValue: 'Tier / CF PoP' })}</th>
                  <th>{t('codex_ext.col_actions', { defaultValue: '操作' })}</th>
                </tr>
              </thead>
              <tbody>
                {targets.length === 0 ? (
                  <tr>
                    <td colSpan={7} className={styles.emptyRow}>
                      {t('codex_ext.targets_empty', {
                        defaultValue: '暂无纳管的 Codex / OpenAI 兼容探测目标。',
                      })}
                    </td>
                  </tr>
                ) : (
                  targets.map((item) => {
                    const key = targetKey(item);
                    const spec = toTargetSpec(item, policy);
                    const audioInfo = formatAudioProbeStatus(item.latest_audio_status, t);
                    return (
                      <tr key={key} data-degradation-target-row={item.target_id}>
                        <td>
                          <SelectionCheckbox
                            checked={selectedTargetKeys.has(key)}
                            ariaLabel={`select-target-${item.target_id}`}
                            onChange={() => toggleTargetSelection(key)}
                          />
                        </td>
                        <td>
                          <div>
                            <strong>{item.display_name || item.target_id}</strong>
                          </div>
                          <div className={styles.mono}>
                            {item.target_kind}:{item.target_id}
                            {item.model ? ` · ${item.model}` : ''}
                          </div>
                        </td>
                        <td>
                          <CodexDegradationBadge
                            summary={item}
                            onClick={
                              item.latest_run_id
                                ? () => singleProbe.openReportForSummary(item, spec)
                                : undefined
                            }
                          />
                        </td>
                        <td className={styles.mono}>
                          {item.passive_anomaly_count} / {item.active_anomaly_count_3h}
                        </td>
                        <td className={styles.mono}>
                          {formatTopPValue(item.latest_top_p)} · {audioInfo.label}
                        </td>
                        <td className={styles.mono}>
                          {item.service_tier || '—'} / {item.cf_ray_pop || '—'}
                        </td>
                        <td>
                          <div className={styles.inlineActions}>
                            <Button
                              variant="secondary"
                              size="xs"
                              disabled={controlsDisabled}
                              data-testid={`single-probe-btn-${item.target_id}`}
                              onClick={() => void singleProbe.startSingleProbe(spec)}
                            >
                              {t('codex_ext.probe_once_btn', { defaultValue: '单次探测' })}
                            </Button>
                            {item.latest_run_id ? (
                              <Button
                                variant="ghost"
                                size="xs"
                                data-testid={`view-report-btn-${item.target_id}`}
                                onClick={() => singleProbe.openReportForSummary(item, spec)}
                              >
                                <IconFileText size={13} />
                                {t('codex_ext.view_report', { defaultValue: '报告' })}
                              </Button>
                            ) : null}
                          </div>
                        </td>
                      </tr>
                    );
                  })
                )}
              </tbody>
            </table>
          </div>
        ) : null}

        {activeTab === 'runs' ? (
          <>
            <div className={styles.filterRow}>
              <div className={styles.filterInput}>
                <Input
                  id="probe-runs-filter"
                  label={t('codex_ext.filter_runs_label', { defaultValue: '筛选目标或模型' })}
                  placeholder="target_id / model..."
                  value={runsTargetFilter}
                  onChange={(event) => setRunsTargetFilter(event.target.value)}
                />
              </div>
            </div>
            <div className={styles.tableWrap}>
              <table className={styles.table} data-testid="probe-runs-table">
                <thead>
                  <tr>
                    <th>{t('codex_ext.col_time', { defaultValue: '时间' })}</th>
                    <th>{t('codex_ext.col_target', { defaultValue: '目标' })}</th>
                    <th>{t('codex_ext.col_verdict', { defaultValue: '结论 / 处置' })}</th>
                    <th>{t('codex_ext.col_top_p', { defaultValue: 'top_p' })}</th>
                    <th>{t('codex_ext.col_audio', { defaultValue: '音频探针' })}</th>
                    <th>{t('codex_ext.col_tokens_latency', { defaultValue: '耗时 / Tokens' })}</th>
                    <th>{t('codex_ext.col_actions', { defaultValue: '操作' })}</th>
                  </tr>
                </thead>
                <tbody>
                  {filteredRuns.length === 0 ? (
                    <tr>
                      <td colSpan={7} className={styles.emptyRow}>
                        {t('codex_ext.runs_empty', { defaultValue: '暂无主动双探针历史记录。' })}
                      </td>
                    </tr>
                  ) : (
                    filteredRuns.map((run) => {
                      const verdictInfo = formatProbeVerdict(run.verdict, t);
                      const actionInfo = formatProbeAction(
                        run.action_taken,
                        run.suppressed_reason,
                        t
                      );
                      const audioInfo = formatAudioProbeStatus(run.audio_step_status, t);
                      return (
                        <tr key={run.run_id} data-probe-run-row={run.run_id}>
                          <td className={styles.mono}>
                            {formatCodexTimestamp(run.started_at_ms, i18n?.language)}
                          </td>
                          <td>
                            <div>
                              <strong>{run.display_name || run.target_id}</strong>
                            </div>
                            <div className={styles.mono}>{run.model}</div>
                          </td>
                          <td>
                            <div className={styles.inlineActions}>
                              <span className={`${styles.pill} ${pillToneClass[verdictInfo.tone]}`}>
                                {verdictInfo.label}
                              </span>
                              <span className={`${styles.pill} ${pillToneClass[actionInfo.tone]}`}>
                                {actionInfo.label}
                              </span>
                            </div>
                          </td>
                          <td className={styles.mono}>{formatTopPValue(run.text_top_p)}</td>
                          <td className={styles.mono}>
                            {audioInfo.label}
                            {run.audio_reply ? ` (${run.audio_reply})` : ''}
                          </td>
                          <td className={styles.mono}>
                            {formatLatencyMs(run.text_latency_ms + run.audio_latency_ms)} ·{' '}
                            {formatTokenPair(
                              run.text_input_tokens + run.audio_input_tokens,
                              run.text_output_tokens + run.audio_output_tokens
                            )}
                          </td>
                          <td>
                            <Button
                              variant="secondary"
                              size="xs"
                              data-testid={`open-run-report-${run.run_id}`}
                              onClick={() => singleProbe.openReportForRun(run)}
                            >
                              {t('codex_ext.view_full_report', { defaultValue: '完整报告' })}
                            </Button>
                          </td>
                        </tr>
                      );
                    })
                  )}
                </tbody>
              </table>
            </div>
          </>
        ) : null}

        {activeTab === 'observations' ? (
          <div className={styles.tableWrap}>
            <table className={styles.table} data-testid="passive-observations-table">
              <thead>
                <tr>
                  <th>{t('codex_ext.col_time', { defaultValue: '观测时间' })}</th>
                  <th>{t('codex_ext.col_traffic', { defaultValue: '流量类型' })}</th>
                  <th>{t('codex_ext.col_target', { defaultValue: '目标 / 模型' })}</th>
                  <th>{t('codex_ext.col_top_p_compare', { defaultValue: '请求 vs 响应 top_p' })}</th>
                  <th>{t('codex_ext.col_safety_buffering', { defaultValue: 'Safety Buffering' })}</th>
                  <th>{t('codex_ext.col_tier_pop', { defaultValue: 'Tier / CF PoP' })}</th>
                  <th>HTTP</th>
                </tr>
              </thead>
              <tbody>
                {observations.length === 0 ? (
                  <tr>
                    <td colSpan={7} className={styles.emptyRow}>
                      {t('codex_ext.observations_empty', {
                        defaultValue: '暂无被动流响应观测记录。',
                      })}
                    </td>
                  </tr>
                ) : (
                  observations.map((obs) => (
                    <tr key={obs.attempt_id} data-observation-row={obs.attempt_id}>
                      <td className={styles.mono}>
                        {formatCodexTimestamp(obs.observed_at_ms, i18n?.language)}
                      </td>
                      <td>
                        <span className={`${styles.pill} ${styles.pillInfo}`}>
                          {obs.traffic_kind}
                        </span>
                      </td>
                      <td className={styles.mono}>
                        {obs.target_id || obs.auth_id || obs.provider || '—'} ·{' '}
                        {obs.response_model || obs.model || '—'}
                      </td>
                      <td className={styles.mono}>
                        {formatTopPValue(obs.request_top_p)} → {formatTopPValue(obs.response_top_p)}{' '}
                        {obs.top_p_anomalous ? (
                          <span className={`${styles.pill} ${styles.pillDanger}`}>
                            {t('codex_ext.anomalous_tag', { defaultValue: '异常' })}
                          </span>
                        ) : null}
                      </td>
                      <td className={styles.mono}>
                        {typeof obs.safety_buffering_enabled === 'boolean'
                          ? String(obs.safety_buffering_enabled)
                          : '—'}
                        {obs.safety_buffering_faster_model
                          ? ` (${obs.safety_buffering_faster_model})`
                          : ''}
                      </td>
                      <td className={styles.mono}>
                        {obs.service_tier || '—'} / {obs.cf_ray_pop || '—'}
                      </td>
                      <td className={styles.mono}>{obs.http_status}</td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>
        ) : null}

        {activeTab === 'coverage' ? (
          <div className={styles.tableWrap}>
            <table className={styles.table} data-testid="coverage-windows-table">
              <thead>
                <tr>
                  <th>{t('codex_ext.col_window_range', { defaultValue: '窗口时间范围' })}</th>
                  <th>boot_id</th>
                  <th>{t('codex_ext.col_seq_range', { defaultValue: '连续序号范围' })}</th>
                  <th>{t('codex_ext.col_observed_expected', { defaultValue: '已观测 / 应收' })}</th>
                  <th>{t('codex_ext.col_completeness', { defaultValue: '采样完整性' })}</th>
                </tr>
              </thead>
              <tbody>
                {coverageWindows.length === 0 ? (
                  <tr>
                    <td colSpan={5} className={styles.emptyRow}>
                      {t('codex_ext.coverage_empty', {
                        defaultValue: '暂无已完成的采样覆盖完整性窗口。',
                      })}
                    </td>
                  </tr>
                ) : (
                  coverageWindows.map((win) => (
                    <tr
                      key={`${win.boot_id ?? ''}:${win.window_start_ms}:${win.first_seq}`}
                      data-coverage-window-row={String(win.window_start_ms)}
                    >
                      <td className={styles.mono}>
                        {formatCodexTimestamp(win.window_start_ms, i18n?.language)} ~{' '}
                        {formatCodexTimestamp(win.window_end_ms, i18n?.language)}
                      </td>
                      <td className={styles.mono}>{win.boot_id || '—'}</td>
                      <td className={styles.mono}>
                        #{win.first_seq} – #{win.last_seq}
                      </td>
                      <td className={styles.mono}>
                        {win.observed_count} / {win.expected_count}
                      </td>
                      <td>
                        <span
                          className={`${styles.pill} ${
                            win.complete ? styles.pillSuccess : styles.pillWarning
                          }`}
                        >
                          {win.complete
                            ? t('codex_ext.coverage_complete', { defaultValue: '完整' })
                            : t('codex_ext.coverage_incomplete', { defaultValue: '存在缺口' })}
                        </span>
                      </td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>
        ) : null}
      </section>

      {/* 批量探测预算预览确认弹窗 */}
      <CodexBudgetPreviewModal
        open={batchPreviewState.open}
        kind="probe"
        loading={batchPreviewState.loading}
        submitting={batchPreviewState.submitting}
        error={batchPreviewState.error}
        probePreview={batchPreviewState.preview}
        confirmLabel={t('codex_ext.confirm_batch_probe', { defaultValue: '确认并执行批量双探针' })}
        onConfirm={(previewId) => void handleConfirmBatchProbe(previewId)}
        onClose={() =>
          setBatchPreviewState((prev) =>
            prev.submitting ? prev : { ...prev, open: false, error: '' }
          )
        }
      />

      {/* 单目标探测预算预览确认弹窗 */}
      <CodexBudgetPreviewModal
        open={singleProbe.previewOpen}
        kind="probe"
        loading={singleProbe.previewLoading}
        submitting={singleProbe.previewSubmitting}
        error={singleProbe.previewError}
        probePreview={singleProbe.previewData}
        confirmLabel={t('codex_ext.confirm_single_probe', { defaultValue: '确认并执行双探针' })}
        onConfirm={(previewId) => void singleProbe.confirmSingleProbe(previewId)}
        onClose={singleProbe.closePreview}
      />

      {/* 完整双探针诊断自检报告弹窗 */}
      <CodexProbeReportModal
        open={singleProbe.reportOpen}
        onClose={singleProbe.closeReport}
        run={singleProbe.reportRun}
        runId={singleProbe.reportRunId}
        managerServiceBase={managerServiceBase}
        managementKey={managementKey}
        onReprobe={singleProbe.reprobeCurrentReportTarget}
        reprobeDisabled={controlsDisabled}
      />
    </div>
  );
}
