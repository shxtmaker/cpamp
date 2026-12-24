import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  CodexBudgetPreviewModal,
  COMMON_IANA_TIMEZONES,
  DEFAULT_ACTIVATION_MODEL,
  DEFAULT_DAILY_BUDGET,
  DEFAULT_POST_RESET_DELAY_SEC,
  DEFAULT_REASONING_EFFORT,
  DEFAULT_WEEKLY_CEILING_PERCENT,
  PLAN_TYPE_OPTIONS,
  detectBrowserTimeZone,
  formatActivationStatus,
  formatCodexTimestamp,
  formatLatencyMs,
  formatTokenPair,
  formatWindowState,
  isPanelLiteRuntime,
  parseTimePointList,
  validateCronExpressionClient,
  type SemanticTone,
} from '@/components/codex';
import { Button } from '@/components/ui/Button';
import {
  IconClock,
  IconInfo,
  IconRefreshCw,
  IconShield,
  IconTriangleAlert,
} from '@/components/ui/icons';
import { Input } from '@/components/ui/Input';
import { LoadingSpinner } from '@/components/ui/LoadingSpinner';
import { Modal } from '@/components/ui/Modal';
import { Select, type SelectOption } from '@/components/ui/Select';
import { ToggleSwitch } from '@/components/ui/ToggleSwitch';
import { extensionsApi } from '@/services/api/extensions';
import { useAuthStore, useNotificationStore } from '@/stores';
import type {
  CodexAccountPolicy,
  CodexAccountPolicyMode,
  CodexActivationLog,
  CodexActivationSchedulePreviewResponse,
  CodexActivationSettings,
  CodexQuietHoursConfig,
  CodexScheduleConfig,
  CodexScheduleMode,
} from '@/types';
import styles from './CodexActivationPanel.module.scss';

export interface CodexActivationPanelProps {
  managerServiceAvailable: boolean;
  managerServiceBase: string;
  managementKey?: string;
  writable?: boolean;
  trialHold?: boolean;
}

const DEFAULT_SETTINGS: CodexActivationSettings = {
  emergency_stop: false,
  enabled: false,
  allowed_plan_types: ['plus'],
  default_schedule_mode: 'time_points',
  default_schedule_config: {
    timezone: 'Asia/Shanghai',
    time_points: ['06:30', '11:35'],
    weekdays_only: false,
    interval_minutes: 305,
    anchor_time: '06:30',
    cron_expression: '30 6,11 * * *',
    post_reset_delay_sec: DEFAULT_POST_RESET_DELAY_SEC,
  },
  default_daily_budget: DEFAULT_DAILY_BUDGET,
  weekly_usage_ceiling_percent: DEFAULT_WEEKLY_CEILING_PERCENT,
  quiet_hours: {
    enabled: true,
    start: '23:00',
    end: '06:00',
    timezone: 'Asia/Shanghai',
  },
  model: DEFAULT_ACTIVATION_MODEL,
  reasoning_effort: DEFAULT_REASONING_EFFORT,
  post_reset_delay_sec: DEFAULT_POST_RESET_DELAY_SEC,
};

const pillToneClass: Record<SemanticTone, string> = {
  success: styles.pillSuccess,
  warning: styles.pillWarning,
  danger: styles.pillDanger,
  info: styles.pillInfo,
  neutral: styles.pillNeutral,
};

function normalizeSettings(raw?: CodexActivationSettings | null): CodexActivationSettings {
  const browserTz = detectBrowserTimeZone();
  const cfg = raw?.default_schedule_config ?? {};
  const qh = raw?.quiet_hours;
  return {
    ...DEFAULT_SETTINGS,
    ...(raw ?? {}),
    emergency_stop: Boolean(raw?.emergency_stop),
    enabled: Boolean(raw?.enabled),
    allowed_plan_types:
      Array.isArray(raw?.allowed_plan_types) && raw.allowed_plan_types.length > 0
        ? [...raw.allowed_plan_types]
        : ['plus'],
    default_schedule_mode: raw?.default_schedule_mode || 'time_points',
    default_schedule_config: {
      timezone: cfg.timezone || browserTz,
      time_points: Array.isArray(cfg.time_points) ? [...cfg.time_points] : ['06:30', '11:35'],
      weekdays_only: Boolean(cfg.weekdays_only),
      interval_minutes:
        typeof cfg.interval_minutes === 'number' && cfg.interval_minutes > 0
          ? cfg.interval_minutes
          : 305,
      anchor_time: cfg.anchor_time || '06:30',
      cron_expression: cfg.cron_expression || '30 6,11 * * *',
      post_reset_delay_sec:
        typeof cfg.post_reset_delay_sec === 'number' && cfg.post_reset_delay_sec >= 0
          ? cfg.post_reset_delay_sec
          : (raw?.post_reset_delay_sec ?? DEFAULT_POST_RESET_DELAY_SEC),
    },
    default_daily_budget:
      typeof raw?.default_daily_budget === 'number' && raw.default_daily_budget >= 0
        ? raw.default_daily_budget
        : DEFAULT_DAILY_BUDGET,
    weekly_usage_ceiling_percent:
      typeof raw?.weekly_usage_ceiling_percent === 'number' &&
      raw.weekly_usage_ceiling_percent > 0
        ? raw.weekly_usage_ceiling_percent
        : DEFAULT_WEEKLY_CEILING_PERCENT,
    quiet_hours: {
      enabled: Boolean(qh?.enabled),
      start: qh?.start || '23:00',
      end: qh?.end || '06:00',
      timezone: qh?.timezone || cfg.timezone || browserTz,
    },
    model: raw?.model || DEFAULT_ACTIVATION_MODEL,
    reasoning_effort: raw?.reasoning_effort || DEFAULT_REASONING_EFFORT,
    post_reset_delay_sec:
      typeof raw?.post_reset_delay_sec === 'number' && raw.post_reset_delay_sec >= 0
        ? raw.post_reset_delay_sec
        : DEFAULT_POST_RESET_DELAY_SEC,
  };
}

export function CodexActivationPanel({
  managerServiceAvailable,
  managerServiceBase,
  managementKey: managementKeyProp,
  writable = true,
  trialHold = false,
}: CodexActivationPanelProps) {
  const { t, i18n } = useTranslation();
  const storeManagementKey = useAuthStore((state) => state?.managementKey ?? '');
  const managementKey = managementKeyProp ?? storeManagementKey;
  const showNotification = useNotificationStore((state) => state?.showNotification);

  const isPanelLite = !managerServiceAvailable || isPanelLiteRuntime();

  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState('');
  const [trialHoldUninitialized, setTrialHoldUninitialized] = useState(trialHold);
  const [saving, setSaving] = useState(false);

  const [draft, setDraft] = useState<CodexActivationSettings>(DEFAULT_SETTINGS);
  const [timePointsInput, setTimePointsInput] = useState('06:30, 11:35');

  const [policies, setPolicies] = useState<CodexAccountPolicy[]>([]);
  const [logs, setLogs] = useState<CodexActivationLog[]>([]);
  const [logAccountFilter, setLogAccountFilter] = useState('');
  const [logStatusFilter, setLogStatusFilter] = useState('all');
  const [reconciling, setReconciling] = useState(false);

  // Cron 实时预览状态
  const [cronPreviewLoading, setCronPreviewLoading] = useState(false);
  const [cronPreviewError, setCronPreviewError] = useState('');
  const [cronPreview, setCronPreview] = useState<CodexActivationSchedulePreviewResponse | null>(
    null
  );

  // 预算与影响范围确认弹窗状态（用于启用自动激活保存 或 手动触发激活）
  const [budgetModalState, setBudgetModalState] = useState<{
    open: boolean;
    intent: 'save_enable' | 'manual_trigger';
    accountIds?: string[];
    loading: boolean;
    submitting: boolean;
    error: string;
    preview: CodexActivationSchedulePreviewResponse | null;
  }>({
    open: false,
    intent: 'save_enable',
    loading: false,
    submitting: false,
    error: '',
    preview: null,
  });

  // 单账号策略编辑弹窗状态
  const [editingPolicy, setEditingPolicy] = useState<CodexAccountPolicy | null>(null);
  const [policyTimePointsInput, setPolicyTimePointsInput] = useState('');
  const [savingPolicy, setSavingPolicy] = useState(false);

  const abortRef = useRef<AbortController | null>(null);
  const tRef = useRef(t);
  tRef.current = t;
  const logAccountFilterRef = useRef(logAccountFilter);
  logAccountFilterRef.current = logAccountFilter;

  const buildPayloadFromDraft = useCallback(
    (source: CodexActivationSettings, rawTimePoints: string): CodexActivationSettings => {
      const parsedTp = parseTimePointList(rawTimePoints);
      const nextScheduleConfig: CodexScheduleConfig = {
        ...source.default_schedule_config,
        time_points:
          parsedTp.valid.length > 0
            ? parsedTp.valid
            : (source.default_schedule_config.time_points ?? []),
        post_reset_delay_sec: source.post_reset_delay_sec,
      };
      return {
        ...source,
        default_schedule_config: nextScheduleConfig,
      };
    },
    []
  );

  const loadAll = useCallback(
    async (accountFilter?: string) => {
      if (isPanelLite || !managerServiceBase || !managementKey) return;
      abortRef.current?.abort();
      const controller = new AbortController();
      abortRef.current = controller;

      setLoading(true);
      setLoadError('');

      try {
        const [settingsRes, policiesRes, logsRes] = await Promise.all([
          extensionsApi.getCodexActivationSettings(
            managerServiceBase,
            managementKey,
            controller.signal
          ),
          extensionsApi.listCodexAccountPolicies(
            managerServiceBase,
            managementKey,
            controller.signal
          ),
          extensionsApi.listCodexActivationLogs(
            managerServiceBase,
            managementKey,
            {
              account_id: (accountFilter ?? logAccountFilterRef.current).trim() || undefined,
              limit: 100,
            },
            controller.signal
          ),
        ]);
        if (controller.signal.aborted) return;

        const isTrial =
          trialHold ||
          settingsRes.status === 'trial_hold_uninitialized' ||
          policiesRes.status === 'trial_hold_uninitialized' ||
          logsRes.status === 'trial_hold_uninitialized';
        setTrialHoldUninitialized(isTrial);

        if (!isTrial && settingsRes.settings) {
          const normalized = normalizeSettings(settingsRes.settings);
          setDraft(normalized);
          setTimePointsInput((normalized.default_schedule_config.time_points ?? []).join(', '));
        }
        setPolicies(isTrial ? [] : policiesRes.items);
        setLogs(isTrial ? [] : logsRes.items);
      } catch (err: unknown) {
        if (controller.signal.aborted) return;
        setLoadError(
          err instanceof Error
            ? err.message
            : tRef.current('codex_ext.load_failed', { defaultValue: '加载 Codex 激活配置失败' })
        );
      } finally {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      }
    },
    [isPanelLite, managementKey, managerServiceBase, trialHold]
  );

  useEffect(() => {
    if (isPanelLite) return;
    void loadAll();
    return () => {
      abortRef.current?.abort();
    };
  }, [isPanelLite, loadAll]);

  const timeZoneOptions = useMemo<SelectOption[]>(() => {
    const browserTz = detectBrowserTimeZone();
    const tzSet = new Set<string>([
      ...COMMON_IANA_TIMEZONES,
      browserTz,
      draft.default_schedule_config.timezone || '',
      draft.quiet_hours.timezone || '',
    ]);
    return Array.from(tzSet)
      .filter(Boolean)
      .map((tz) => ({ value: tz, label: tz }));
  }, [draft.default_schedule_config.timezone, draft.quiet_hours.timezone]);

  const reasoningOptions = useMemo<SelectOption[]>(
    () => [
      { value: 'low', label: 'low（推荐 · 最低开销）' },
      { value: 'medium', label: 'medium' },
      { value: 'high', label: 'high' },
    ],
    []
  );

  const logStatusOptions = useMemo<SelectOption[]>(
    () => [
      { value: 'all', label: t('codex_ext.filter_all_status', { defaultValue: '全部状态' }) },
      { value: 'confirmed', label: 'confirmed' },
      { value: 'skipped', label: 'skipped' },
      { value: 'yielded', label: 'yielded' },
      { value: 'uncertain', label: 'uncertain' },
      { value: 'failed', label: 'failed' },
    ],
    [t]
  );

  const parsedTimePoints = useMemo(() => parseTimePointList(timePointsInput), [timePointsInput]);
  const clientCronError = useMemo(
    () =>
      draft.default_schedule_mode === 'cron'
        ? validateCronExpressionClient(draft.default_schedule_config.cron_expression ?? '')
        : null,
    [draft.default_schedule_config.cron_expression, draft.default_schedule_mode]
  );

  const handleRunCronPreview = useCallback(async () => {
    if (isPanelLite || !managerServiceBase || !managementKey) return;
    const payload = buildPayloadFromDraft(draft, timePointsInput);
    setCronPreviewLoading(true);
    setCronPreviewError('');
    try {
      const res = await extensionsApi.previewCodexActivationSchedule(
        managerServiceBase,
        managementKey,
        {
          schedule_mode: payload.default_schedule_mode,
          schedule_config: payload.default_schedule_config,
          quiet_hours: payload.quiet_hours,
          daily_budget: payload.default_daily_budget,
          allowed_plan_types: payload.allowed_plan_types,
          count: 5,
        }
      );
      setCronPreview(res);
    } catch (err: unknown) {
      setCronPreviewError(
        err instanceof Error
          ? err.message
          : t('codex_ext.cron_preview_failed', { defaultValue: '调度预览计算失败' })
      );
    } finally {
      setCronPreviewLoading(false);
    }
  }, [
    buildPayloadFromDraft,
    draft,
    isPanelLite,
    managementKey,
    managerServiceBase,
    t,
    timePointsInput,
  ]);

  const commitSaveSettings = useCallback(
    async (nextSettings: CodexActivationSettings) => {
      if (isPanelLite || !managerServiceBase || !managementKey) return;
      setSaving(true);
      try {
        const res = await extensionsApi.saveCodexActivationSettings(
          managerServiceBase,
          managementKey,
          nextSettings
        );
        if (res.settings) {
          const normalized = normalizeSettings(res.settings);
          setDraft(normalized);
          setTimePointsInput((normalized.default_schedule_config.time_points ?? []).join(', '));
        }
        showNotification?.(
          t('codex_ext.activation_settings_saved', { defaultValue: 'Codex 激活配置已保存' }),
          'success'
        );
      } catch (err: unknown) {
        const message =
          err instanceof Error
            ? err.message
            : t('codex_ext.save_failed', { defaultValue: '保存配置失败' });
        showNotification?.(message, 'error');
        throw err;
      } finally {
        setSaving(false);
      }
    },
    [isPanelLite, managementKey, managerServiceBase, showNotification, t]
  );

  const handleToggleEmergencyStop = useCallback(async () => {
    const nextEmergency = !draft.emergency_stop;
    const payload = buildPayloadFromDraft(
      { ...draft, emergency_stop: nextEmergency },
      timePointsInput
    );
    await commitSaveSettings(payload);
  }, [buildPayloadFromDraft, commitSaveSettings, draft, timePointsInput]);

  const openActivationBudgetPreview = useCallback(
    async (intent: 'save_enable' | 'manual_trigger', accountIds?: string[]) => {
      if (isPanelLite || !managerServiceBase || !managementKey) return;
      const payload = buildPayloadFromDraft(draft, timePointsInput);
      setBudgetModalState({
        open: true,
        intent,
        accountIds,
        loading: true,
        submitting: false,
        error: '',
        preview: null,
      });

      try {
        const preview = await extensionsApi.previewCodexActivationSchedule(
          managerServiceBase,
          managementKey,
          {
            schedule_mode: payload.default_schedule_mode,
            schedule_config: payload.default_schedule_config,
            quiet_hours: payload.quiet_hours,
            daily_budget: payload.default_daily_budget,
            allowed_plan_types: payload.allowed_plan_types,
            count: 5,
          }
        );
        setBudgetModalState((prev) => ({
          ...prev,
          loading: false,
          preview,
        }));
      } catch (err: unknown) {
        setBudgetModalState((prev) => ({
          ...prev,
          loading: false,
          error:
            err instanceof Error
              ? err.message
              : t('codex_ext.preview_failed', { defaultValue: '预算预览计算失败' }),
        }));
      }
    },
    [buildPayloadFromDraft, draft, isPanelLite, managementKey, managerServiceBase, t, timePointsInput]
  );

  const handleRequestSaveSettings = useCallback(() => {
    const payload = buildPayloadFromDraft(draft, timePointsInput);
    if (payload.default_schedule_mode === 'time_points' && parsedTimePoints.invalid.length > 0) {
      showNotification?.(
        t('codex_ext.invalid_time_points', {
          defaultValue: `存在无效时间点：${parsedTimePoints.invalid.join(', ')}`,
        }),
        'error'
      );
      return;
    }
    if (payload.default_schedule_mode === 'cron' && clientCronError) {
      showNotification?.(clientCronError, 'error');
      return;
    }

    // 启用付费自动激活任务前必须经过预算与影响范围预览确认弹窗
    if (payload.enabled && !payload.emergency_stop) {
      void openActivationBudgetPreview('save_enable');
      return;
    }
    void commitSaveSettings(payload);
  }, [
    buildPayloadFromDraft,
    clientCronError,
    commitSaveSettings,
    draft,
    openActivationBudgetPreview,
    parsedTimePoints.invalid,
    showNotification,
    t,
    timePointsInput,
  ]);

  const handleConfirmBudgetModal = useCallback(
    async (previewId: string) => {
      if (isPanelLite || !managerServiceBase || !managementKey) return;
      setBudgetModalState((prev) => ({ ...prev, submitting: true, error: '' }));
      try {
        if (budgetModalState.intent === 'save_enable') {
          const payload = buildPayloadFromDraft(draft, timePointsInput);
          await commitSaveSettings(payload);
          setBudgetModalState((prev) => ({ ...prev, open: false, submitting: false }));
          return;
        }

        const res = await extensionsApi.triggerCodexActivation(managerServiceBase, managementKey, {
          account_ids: budgetModalState.accountIds,
          preview_id: previewId,
        });
        setBudgetModalState((prev) => ({ ...prev, open: false, submitting: false }));
        showNotification?.(
          t('codex_ext.manual_trigger_done', {
            count: res.results?.length ?? 0,
            defaultValue: `手动激活已执行，返回 ${res.results?.length ?? 0} 条记录`,
          }),
          'success'
        );
        await loadAll();
      } catch (err: unknown) {
        setBudgetModalState((prev) => ({
          ...prev,
          submitting: false,
          error:
            err instanceof Error
              ? err.message
              : t('codex_ext.trigger_failed', { defaultValue: '操作执行失败' }),
        }));
      }
    },
    [
      budgetModalState.accountIds,
      budgetModalState.intent,
      buildPayloadFromDraft,
      commitSaveSettings,
      draft,
      isPanelLite,
      loadAll,
      managementKey,
      managerServiceBase,
      showNotification,
      t,
      timePointsInput,
    ]
  );

  const handleReconcileUncertain = useCallback(
    async (accountIds?: string[]) => {
      if (isPanelLite || !managerServiceBase || !managementKey) return;
      setReconciling(true);
      try {
        const res = await extensionsApi.triggerCodexActivation(managerServiceBase, managementKey, {
          account_ids: accountIds,
          reconcile_only: true,
        });
        showNotification?.(
          t('codex_ext.reconcile_done', {
            count: res.results?.length ?? 0,
            defaultValue: `已完成不确定记录对账（更新 ${res.results?.length ?? 0} 条）`,
          }),
          'success'
        );
        await loadAll();
      } catch (err: unknown) {
        showNotification?.(
          err instanceof Error
            ? err.message
            : t('codex_ext.reconcile_failed', { defaultValue: '对账失败' }),
          'error'
        );
      } finally {
        setReconciling(false);
      }
    },
    [isPanelLite, loadAll, managementKey, managerServiceBase, showNotification, t]
  );

  const handleQuickPolicyModeChange = useCallback(
    async (policy: CodexAccountPolicy, mode: CodexAccountPolicyMode) => {
      if (isPanelLite || !managerServiceBase || !managementKey) return;
      try {
        const updated: CodexAccountPolicy = {
          ...policy,
          mode,
        };
        const res = await extensionsApi.saveCodexAccountPolicy(
          managerServiceBase,
          managementKey,
          policy.account_id,
          updated
        );
        const savedItem = res.item ?? updated;
        setPolicies((prev) =>
          prev.map((item) => (item.account_id === policy.account_id ? savedItem : item))
        );
        showNotification?.(
          t('codex_ext.account_policy_saved', {
            account: policy.display_name || policy.account_id,
            defaultValue: `已更新账号 ${policy.display_name || policy.account_id} 激活策略`,
          }),
          'success'
        );
      } catch (err: unknown) {
        showNotification?.(
          err instanceof Error
            ? err.message
            : t('codex_ext.save_failed', { defaultValue: '保存策略失败' }),
          'error'
        );
      }
    },
    [isPanelLite, managementKey, managerServiceBase, showNotification, t]
  );

  const openPolicyEditor = useCallback((policy: CodexAccountPolicy) => {
    setEditingPolicy({
      ...policy,
      schedule_mode: policy.schedule_mode || 'time_points',
      schedule_config: {
        timezone: policy.schedule_config?.timezone || detectBrowserTimeZone(),
        time_points: policy.schedule_config?.time_points ?? ['06:30', '11:35'],
        weekdays_only: Boolean(policy.schedule_config?.weekdays_only),
        interval_minutes: policy.schedule_config?.interval_minutes ?? 305,
        anchor_time: policy.schedule_config?.anchor_time || '06:30',
        cron_expression: policy.schedule_config?.cron_expression || '30 6,11 * * *',
        post_reset_delay_sec:
          policy.schedule_config?.post_reset_delay_sec ?? DEFAULT_POST_RESET_DELAY_SEC,
      },
      daily_budget: policy.daily_budget ?? DEFAULT_DAILY_BUDGET,
      weekly_usage_ceiling_percent:
        policy.weekly_usage_ceiling_percent ?? DEFAULT_WEEKLY_CEILING_PERCENT,
      quiet_hours: policy.quiet_hours ?? {
        enabled: true,
        start: '23:00',
        end: '06:00',
        timezone: detectBrowserTimeZone(),
      },
    });
    setPolicyTimePointsInput((policy.schedule_config?.time_points ?? ['06:30', '11:35']).join(', '));
  }, []);

  const handleSavePolicyModal = useCallback(async () => {
    if (!editingPolicy || isPanelLite || !managerServiceBase || !managementKey) return;
    setSavingPolicy(true);
    try {
      const parsed = parseTimePointList(policyTimePointsInput);
      const nextPolicy: CodexAccountPolicy = {
        ...editingPolicy,
        schedule_config: {
          ...editingPolicy.schedule_config,
          time_points:
            parsed.valid.length > 0
              ? parsed.valid
              : (editingPolicy.schedule_config?.time_points ?? []),
        },
      };
      const res = await extensionsApi.saveCodexAccountPolicy(
        managerServiceBase,
        managementKey,
        editingPolicy.account_id,
        nextPolicy
      );
      const savedItem = res.item ?? nextPolicy;
      setPolicies((prev) =>
        prev.map((item) => (item.account_id === editingPolicy.account_id ? savedItem : item))
      );
      setEditingPolicy(null);
      showNotification?.(
        t('codex_ext.account_policy_saved', {
          account: editingPolicy.display_name || editingPolicy.account_id,
          defaultValue: '单账号激活策略已保存',
        }),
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
  }, [
    editingPolicy,
    isPanelLite,
    managementKey,
    managerServiceBase,
    policyTimePointsInput,
    showNotification,
    t,
  ]);

  const handleFilterLogsByAccount = useCallback(
    async (nextAccountId: string) => {
      setLogAccountFilter(nextAccountId);
      if (isPanelLite || !managerServiceBase || !managementKey) return;
      try {
        const res = await extensionsApi.listCodexActivationLogs(managerServiceBase, managementKey, {
          account_id: nextAccountId.trim() || undefined,
          limit: 100,
        });
        setLogs(res.status === 'trial_hold_uninitialized' ? [] : res.items);
      } catch (err: unknown) {
        showNotification?.(
          err instanceof Error ? err.message : String(err ?? ''),
          'error'
        );
      }
    },
    [isPanelLite, managementKey, managerServiceBase, showNotification]
  );

  const filteredLogs = useMemo(() => {
    const accountKeyword = logAccountFilter.trim().toLowerCase();
    return logs.filter((item) => {
      if (logStatusFilter !== 'all' && item.status !== logStatusFilter) {
        return false;
      }
      if (
        accountKeyword &&
        !item.account_id.toLowerCase().includes(accountKeyword) &&
        !(item.workspace_id ?? '').toLowerCase().includes(accountKeyword)
      ) {
        return false;
      }
      return true;
    });
  }, [logAccountFilter, logStatusFilter, logs]);

  const uncertainCount = useMemo(
    () => logs.filter((item) => item.status === 'uncertain').length,
    [logs]
  );

  const togglePlanType = (plan: string) => {
    setDraft((prev) => {
      const exists = prev.allowed_plan_types.includes(plan);
      const next = exists
        ? prev.allowed_plan_types.filter((item) => item !== plan)
        : [...prev.allowed_plan_types, plan];
      return {
        ...prev,
        allowed_plan_types: next.length > 0 ? next : ['plus'],
      };
    });
  };

  const updateScheduleConfig = (patch: Partial<CodexScheduleConfig>) => {
    setDraft((prev) => ({
      ...prev,
      default_schedule_config: {
        ...prev.default_schedule_config,
        ...patch,
      },
    }));
  };

  const updateQuietHours = (patch: Partial<CodexQuietHoursConfig>) => {
    setDraft((prev) => ({
      ...prev,
      quiet_hours: {
        ...prev.quiet_hours,
        ...patch,
      },
    }));
  };

  // Panel Lite 模式下彻底隐藏，且零后台扩展请求
  if (isPanelLite) {
    return null;
  }

  const controlsDisabled = !writable || trialHoldUninitialized || saving;
  const scheduleModes: ReadonlyArray<{ id: CodexScheduleMode; label: string }> = [
    { id: 'time_points', label: t('codex_ext.mode_time_points', { defaultValue: '固定时刻 (time_points)' }) },
    { id: 'interval', label: t('codex_ext.mode_interval', { defaultValue: '固定间隔 (interval)' }) },
    { id: 'cron', label: t('codex_ext.mode_cron', { defaultValue: 'Cron 表达式 (cron)' }) },
    { id: 'reset_follow', label: t('codex_ext.mode_reset_follow', { defaultValue: '重置跟随 (reset_follow)' }) },
  ];

  const policyModeOptions: SelectOption[] = [
    { value: 'inherit', label: t('codex_ext.policy_mode_inherit', { defaultValue: '继承全局 (inherit)' }) },
    { value: 'custom', label: t('codex_ext.policy_mode_custom', { defaultValue: '自定义覆盖 (custom)' }) },
    { value: 'disabled', label: t('codex_ext.policy_mode_disabled', { defaultValue: '显式禁用 (disabled)' }) },
  ];

  return (
    <div className={styles.panel} data-testid="codex-activation-panel">
      {/* 紧急总停横幅 */}
      <div
        className={`${styles.killSwitchBanner} ${
          draft.emergency_stop ? styles.killSwitchActive : ''
        }`}
        data-testid="emergency-stop-banner"
      >
        <div className={styles.killSwitchContent}>
          {draft.emergency_stop ? <IconTriangleAlert size={18} /> : <IconShield size={18} />}
          <div>
            <strong>
              {draft.emergency_stop
                ? t('codex_ext.emergency_stop_on_title', {
                    defaultValue: '紧急总停已激活（Emergency Kill Switch ON）',
                  })
                : t('codex_ext.emergency_stop_off_title', {
                    defaultValue: '紧急总停开关（Emergency Kill Switch）',
                  })}
            </strong>
            <span>
              {draft.emergency_stop
                ? t('codex_ext.emergency_stop_on_desc', {
                    defaultValue:
                      '最高优先级总闸已阻断所有自动与手动 Codex 5h 激活发送，仅保留只读观测与对账能力。',
                  })
                : t('codex_ext.emergency_stop_off_desc', {
                    defaultValue:
                      '遇到异常配额消耗时可一键切断全部激活任务，优先级高于全局总开关与单账号自定义策略。',
                  })}
            </span>
          </div>
        </div>
        <Button
          variant={draft.emergency_stop ? 'secondary' : 'danger'}
          size="sm"
          disabled={controlsDisabled}
          loading={saving}
          data-testid="emergency-stop-toggle-btn"
          onClick={() => void handleToggleEmergencyStop()}
        >
          {draft.emergency_stop
            ? t('codex_ext.emergency_stop_release', { defaultValue: '解除紧急总停' })
            : t('codex_ext.emergency_stop_engage', { defaultValue: '立即紧急总停' })}
        </Button>
      </div>

      {trialHoldUninitialized ? (
        <div className={styles.noticeBanner} data-testid="trial-hold-banner">
          <IconInfo size={16} />
          <span>
            {t('codex_ext.trial_hold_activation_notice', {
              defaultValue:
                '系统处于升级试运行写冻结期（trial_hold_uninitialized），Codex 激活扩展表尚未初始化，当前仅展示安全空态且已禁用写入与计费调度。',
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

      {loading && policies.length === 0 && logs.length === 0 ? (
        <div className={styles.loadingBox}>
          <LoadingSpinner size={22} />
          <span>{t('common.loading', { defaultValue: '加载中...' })}</span>
        </div>
      ) : null}

      {/* 全局策略与四模式调度编辑器 */}
      <section className={styles.sectionCard} data-testid="codex-activation-settings-section">
        <div className={styles.sectionHeader}>
          <div className={styles.sectionHeading}>
            <h3>
              <IconClock size={16} />
              {t('codex_ext.activation_title', { defaultValue: 'Codex Plus 5h 智能窗口激活' })}
            </h3>
            <p>
              {t('codex_ext.activation_subtitle', {
                defaultValue:
                  '基于 wham/usage 锚点对比与 3s 二次漂移判定精准识别未激活浮动窗口，按预算护栏仅发单次最小激活请求。',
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
            <Button
              variant="secondary"
              size="sm"
              disabled={controlsDisabled || draft.emergency_stop}
              data-testid="manual-trigger-activation-btn"
              onClick={() => void openActivationBudgetPreview('manual_trigger')}
            >
              {t('codex_ext.manual_trigger_btn', { defaultValue: '手动触发激活（预览预算）' })}
            </Button>
          </div>
        </div>

        <div className={styles.formGrid}>
          <div className={`${styles.field} ${styles.fieldWide}`}>
            <div className={styles.switchRow}>
              <div className={styles.switchMeta}>
                <strong>
                  {t('codex_ext.global_enable_label', { defaultValue: '全局自动激活总开关' })}
                </strong>
                <span>
                  {t('codex_ext.global_enable_desc', {
                    defaultValue:
                      '默认关闭；启用前将通过预算与影响范围预览确认，无需重输管理员密钥。',
                  })}
                </span>
              </div>
              <ToggleSwitch
                size="sm"
                checked={draft.enabled}
                disabled={controlsDisabled}
                ariaLabel={t('codex_ext.global_enable_label', {
                  defaultValue: '全局自动激活总开关',
                })}
                onChange={(checked) => setDraft((prev) => ({ ...prev, enabled: checked }))}
              />
            </div>
          </div>

          <div className={`${styles.field} ${styles.fieldWide}`}>
            <span className={styles.fieldLabel}>
              {t('codex_ext.allowed_plans_label', { defaultValue: '允许参与激活的套餐白名单' })}
            </span>
            <div className={styles.planChips} data-testid="plan-type-allowlist">
              {PLAN_TYPE_OPTIONS.map((plan) => {
                const active = draft.allowed_plan_types.includes(plan);
                return (
                  <button
                    key={plan}
                    type="button"
                    disabled={controlsDisabled}
                    aria-pressed={active}
                    data-plan-type={plan}
                    className={`${styles.planChip} ${active ? styles.planChipActive : ''}`}
                    onClick={() => togglePlanType(plan)}
                  >
                    {plan}
                  </button>
                );
              })}
            </div>
            <span className={styles.fieldHint}>
              {t('codex_ext.allowed_plans_hint', {
                defaultValue:
                  '默认仅对已验证 plus 账号生效，可按需勾选同构 5h 滚动窗口套餐 prolite / team。',
              })}
            </span>
          </div>

          <div className={styles.field}>
            <Input
              id="codex-daily-budget"
              label={t('codex_ext.daily_budget_label', { defaultValue: '单账号每日预算上限' })}
              type="number"
              min="0"
              max="20"
              disabled={controlsDisabled}
              value={String(draft.default_daily_budget)}
              onChange={(event) =>
                setDraft((prev) => ({
                  ...prev,
                  default_daily_budget: Math.max(0, Number(event.target.value) || 0),
                }))
              }
            />
          </div>

          <div className={styles.field}>
            <Input
              id="codex-weekly-ceiling"
              label={t('codex_ext.weekly_ceiling_label', { defaultValue: '7天周窗口熔断上限 (%)' })}
              type="number"
              min="1"
              max="100"
              disabled={controlsDisabled}
              value={String(draft.weekly_usage_ceiling_percent)}
              onChange={(event) =>
                setDraft((prev) => ({
                  ...prev,
                  weekly_usage_ceiling_percent: Math.min(
                    100,
                    Math.max(1, Number(event.target.value) || DEFAULT_WEEKLY_CEILING_PERCENT)
                  ),
                }))
              }
            />
          </div>

          <div className={styles.field}>
            <Input
              id="codex-activation-model"
              label={t('codex_ext.activation_model_label', { defaultValue: '激活模型' })}
              disabled={controlsDisabled}
              value={draft.model}
              onChange={(event) => setDraft((prev) => ({ ...prev, model: event.target.value }))}
            />
          </div>

          <div className={styles.field}>
            <span className={styles.fieldLabel}>
              {t('codex_ext.reasoning_effort_label', { defaultValue: '推理强度 (reasoning.effort)' })}
            </span>
            <Select
              value={draft.reasoning_effort}
              options={reasoningOptions}
              disabled={controlsDisabled}
              ariaLabel={t('codex_ext.reasoning_effort_label', { defaultValue: '推理强度' })}
              onChange={(value) => setDraft((prev) => ({ ...prev, reasoning_effort: value }))}
            />
          </div>
        </div>

        {/* 4-Mode 调度编辑器 */}
        <div className={styles.scheduleBox} data-testid="schedule-mode-editor">
          <div className={styles.modeTabs} role="tablist" aria-label="激活定时模式">
            {scheduleModes.map((mode) => {
              const active = draft.default_schedule_mode === mode.id;
              return (
                <button
                  key={mode.id}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  data-testid={`schedule-mode-tab-${mode.id}`}
                  disabled={controlsDisabled}
                  className={`${styles.modeTabBtn} ${active ? styles.modeTabBtnActive : ''}`}
                  onClick={() =>
                    setDraft((prev) => ({ ...prev, default_schedule_mode: mode.id }))
                  }
                >
                  {mode.label}
                </button>
              );
            })}
          </div>

          {draft.default_schedule_mode === 'time_points' ? (
            <div className={styles.formGrid} data-testid="schedule-panel-time_points">
              <div className={styles.field}>
                <Input
                  id="codex-time-points"
                  label={t('codex_ext.time_points_label', {
                    defaultValue: '每日固定时刻列表 (HH:MM)',
                  })}
                  placeholder="06:30, 11:35, 16:40"
                  disabled={controlsDisabled}
                  value={timePointsInput}
                  onChange={(event) => setTimePointsInput(event.target.value)}
                />
                {parsedTimePoints.invalid.length > 0 ? (
                  <span className={styles.fieldHint} role="alert">
                    {t('codex_ext.invalid_time_points', {
                      defaultValue: `格式无效：${parsedTimePoints.invalid.join(', ')}（需 HH:MM）`,
                    })}
                  </span>
                ) : (
                  <span className={styles.fieldHint}>
                    {t('codex_ext.time_points_hint', {
                      defaultValue: '逗号分隔多个时刻，夏令时缺失时刻跳过、重复时刻单次执行。',
                    })}
                  </span>
                )}
              </div>

              <div className={styles.field}>
                <span className={styles.fieldLabel}>
                  {t('codex_ext.timezone_label', { defaultValue: 'IANA 时区' })}
                </span>
                <Select
                  value={draft.default_schedule_config.timezone || 'Asia/Shanghai'}
                  options={timeZoneOptions}
                  disabled={controlsDisabled}
                  ariaLabel={t('codex_ext.timezone_label', { defaultValue: 'IANA 时区' })}
                  onChange={(value) => updateScheduleConfig({ timezone: value })}
                />
              </div>

              <div className={`${styles.field} ${styles.fieldWide}`}>
                <div className={styles.switchRow}>
                  <div className={styles.switchMeta}>
                    <strong>
                      {t('codex_ext.weekdays_only_label', { defaultValue: '仅工作日执行 (周一至周五)' })}
                    </strong>
                    <span>
                      {t('codex_ext.weekdays_only_desc', {
                        defaultValue: '开启后周末自动跳过固定时刻激活。',
                      })}
                    </span>
                  </div>
                  <ToggleSwitch
                    size="sm"
                    checked={Boolean(draft.default_schedule_config.weekdays_only)}
                    disabled={controlsDisabled}
                    ariaLabel={t('codex_ext.weekdays_only_label', { defaultValue: '仅工作日执行' })}
                    onChange={(checked) => updateScheduleConfig({ weekdays_only: checked })}
                  />
                </div>
              </div>
            </div>
          ) : null}

          {draft.default_schedule_mode === 'interval' ? (
            <div className={styles.formGrid} data-testid="schedule-panel-interval">
              <div className={styles.field}>
                <Input
                  id="codex-interval-minutes"
                  label={t('codex_ext.interval_minutes_label', { defaultValue: '固定间隔（分钟）' })}
                  type="number"
                  min="30"
                  disabled={controlsDisabled}
                  value={String(draft.default_schedule_config.interval_minutes ?? 305)}
                  onChange={(event) =>
                    updateScheduleConfig({
                      interval_minutes: Math.max(1, Number(event.target.value) || 305),
                    })
                  }
                />
              </div>
              <div className={styles.field}>
                <Input
                  id="codex-interval-anchor"
                  label={t('codex_ext.interval_anchor_label', { defaultValue: '对齐锚点时刻 (HH:MM)' })}
                  placeholder="06:30"
                  disabled={controlsDisabled}
                  value={draft.default_schedule_config.anchor_time ?? ''}
                  onChange={(event) => updateScheduleConfig({ anchor_time: event.target.value })}
                />
              </div>
              <div className={styles.field}>
                <span className={styles.fieldLabel}>
                  {t('codex_ext.timezone_label', { defaultValue: 'IANA 时区' })}
                </span>
                <Select
                  value={draft.default_schedule_config.timezone || 'Asia/Shanghai'}
                  options={timeZoneOptions}
                  disabled={controlsDisabled}
                  ariaLabel={t('codex_ext.timezone_label', { defaultValue: 'IANA 时区' })}
                  onChange={(value) => updateScheduleConfig({ timezone: value })}
                />
              </div>
              <div className={`${styles.field} ${styles.fieldWide}`}>
                <span className={styles.fieldHint}>
                  {t('codex_ext.interval_hint', {
                    defaultValue: '服务停机漏跑周期不会补发爆发请求，按锚点对齐下一未来周期。',
                  })}
                </span>
              </div>
            </div>
          ) : null}

          {draft.default_schedule_mode === 'cron' ? (
            <div className={styles.formGrid} data-testid="schedule-panel-cron">
              <div className={styles.field}>
                <Input
                  id="codex-cron-expr"
                  label={t('codex_ext.cron_expr_label', { defaultValue: '5 段式 Cron 表达式' })}
                  placeholder="30 6,11 * * 1-5"
                  disabled={controlsDisabled}
                  value={draft.default_schedule_config.cron_expression ?? ''}
                  onChange={(event) =>
                    updateScheduleConfig({ cron_expression: event.target.value })
                  }
                />
                {clientCronError ? (
                  <span
                    className={styles.fieldHint}
                    role="alert"
                    data-testid="cron-client-error"
                  >
                    {clientCronError}
                  </span>
                ) : null}
              </div>

              <div className={styles.field}>
                <span className={styles.fieldLabel}>
                  {t('codex_ext.timezone_label', { defaultValue: 'IANA 时区' })}
                </span>
                <Select
                  value={draft.default_schedule_config.timezone || 'Asia/Shanghai'}
                  options={timeZoneOptions}
                  disabled={controlsDisabled}
                  ariaLabel={t('codex_ext.timezone_label', { defaultValue: 'IANA 时区' })}
                  onChange={(value) => updateScheduleConfig({ timezone: value })}
                />
              </div>

              <div className={`${styles.field} ${styles.fieldWide}`}>
                <div className={styles.cronPreviewCard} data-testid="cron-preview-box">
                  <div className={styles.cronPreviewHeader}>
                    <strong>
                      {t('codex_ext.cron_live_preview_title', {
                        defaultValue: '未来 5 次触发时刻实时校验预览',
                      })}
                    </strong>
                    <Button
                      variant="secondary"
                      size="xs"
                      loading={cronPreviewLoading}
                      disabled={trialHoldUninitialized || cronPreviewLoading}
                      data-testid="cron-preview-btn"
                      onClick={() => void handleRunCronPreview()}
                    >
                      {t('codex_ext.preview_next_5_btn', { defaultValue: '预览未来 5 次触发' })}
                    </Button>
                  </div>

                  {cronPreviewError ? (
                    <div
                      className={`${styles.noticeBanner} ${styles.noticeDanger}`}
                      role="alert"
                    >
                      {cronPreviewError}
                    </div>
                  ) : null}

                  {cronPreview ? (
                    <>
                      {cronPreview.errors && cronPreview.errors.length > 0 ? (
                        <div
                          className={`${styles.noticeBanner} ${styles.noticeDanger}`}
                          role="alert"
                          data-testid="cron-preview-errors"
                        >
                          {cronPreview.errors.join('；')}
                        </div>
                      ) : null}
                      {cronPreview.warnings && cronPreview.warnings.length > 0 ? (
                        <div className={`${styles.noticeBanner} ${styles.noticeWarning}`}>
                          {cronPreview.warnings.join('；')}
                        </div>
                      ) : null}
                      {cronPreview.next_fire_times_iso &&
                      cronPreview.next_fire_times_iso.length > 0 ? (
                        <ol className={styles.fireTimeList} data-testid="cron-next-fire-times">
                          {cronPreview.next_fire_times_iso.slice(0, 5).map((iso) => (
                            <li key={iso}>{iso}</li>
                          ))}
                        </ol>
                      ) : null}
                      <div className={styles.cronMetaRow}>
                        <span>
                          {t('codex_ext.eligible_accounts', { defaultValue: '受影响账号' })}:{' '}
                          {cronPreview.eligible_accounts}
                        </span>
                        <span>
                          {t('codex_ext.estimated_daily_calls', { defaultValue: '预计日调用' })}:{' '}
                          {cronPreview.estimated_daily_calls}
                        </span>
                        <span>
                          {t('codex_ext.estimated_daily_tokens', { defaultValue: '预计日 Tokens' })}:{' '}
                          {cronPreview.estimated_daily_tokens}
                        </span>
                      </div>
                    </>
                  ) : (
                    <span className={styles.fieldHint}>
                      {t('codex_ext.cron_preview_idle', {
                        defaultValue: '点击“预览未来 5 次触发”以验证 Cron 表达式与最小间隔护栏。',
                      })}
                    </span>
                  )}
                </div>
              </div>
            </div>
          ) : null}

          {draft.default_schedule_mode === 'reset_follow' ? (
            <div className={styles.formGrid} data-testid="schedule-panel-reset_follow">
              <div className={styles.field}>
                <Input
                  id="codex-post-reset-delay"
                  label={t('codex_ext.post_reset_delay_label', {
                    defaultValue: '5h 重置后延迟触发（秒）',
                  })}
                  type="number"
                  min="0"
                  max="3600"
                  disabled={controlsDisabled}
                  value={String(draft.post_reset_delay_sec)}
                  onChange={(event) => {
                    const sec = Math.max(0, Number(event.target.value) || 0);
                    setDraft((prev) => ({
                      ...prev,
                      post_reset_delay_sec: sec,
                      default_schedule_config: {
                        ...prev.default_schedule_config,
                        post_reset_delay_sec: sec,
                      },
                    }));
                  }}
                />
              </div>

              <div className={`${styles.field} ${styles.fieldWide}`}>
                <div className={styles.quietHoursCard}>
                  <div className={styles.switchRow}>
                    <div className={styles.switchMeta}>
                      <strong>
                        {t('codex_ext.quiet_hours_label', { defaultValue: '免打扰静默时段顺延' })}
                      </strong>
                      <span>
                        {t('codex_ext.quiet_hours_desc', {
                          defaultValue: '落入静默时段的窗口重置触发不会立即消耗额度。',
                        })}
                      </span>
                    </div>
                    <ToggleSwitch
                      size="sm"
                      checked={draft.quiet_hours.enabled}
                      disabled={controlsDisabled}
                      ariaLabel={t('codex_ext.quiet_hours_label', { defaultValue: '免打扰静默时段' })}
                      onChange={(checked) => updateQuietHours({ enabled: checked })}
                    />
                  </div>

                  {draft.quiet_hours.enabled ? (
                    <>
                      <div className={styles.formGrid}>
                        <div className={styles.field}>
                          <Input
                            id="codex-quiet-start"
                            label={t('codex_ext.quiet_start_label', { defaultValue: '静默开始 (HH:MM)' })}
                            placeholder="23:00"
                            disabled={controlsDisabled}
                            value={draft.quiet_hours.start ?? '23:00'}
                            onChange={(event) => updateQuietHours({ start: event.target.value })}
                          />
                        </div>
                        <div className={styles.field}>
                          <Input
                            id="codex-quiet-end"
                            label={t('codex_ext.quiet_end_label', { defaultValue: '静默结束 / 顺延起点 (HH:MM)' })}
                            placeholder="06:00"
                            disabled={controlsDisabled}
                            value={draft.quiet_hours.end ?? '06:00'}
                            onChange={(event) => updateQuietHours({ end: event.target.value })}
                          />
                        </div>
                        <div className={styles.field}>
                          <span className={styles.fieldLabel}>
                            {t('codex_ext.quiet_timezone_label', { defaultValue: '静默时区' })}
                          </span>
                          <Select
                            value={draft.quiet_hours.timezone || 'Asia/Shanghai'}
                            options={timeZoneOptions}
                            disabled={controlsDisabled}
                            ariaLabel={t('codex_ext.quiet_timezone_label', { defaultValue: '静默时区' })}
                            onChange={(value) => updateQuietHours({ timezone: value })}
                          />
                        </div>
                      </div>
                      <div
                        className={styles.noticeBanner}
                        data-testid="quiet-hours-deferral-notice"
                      >
                        <IconInfo size={15} />
                        <span>
                          {t('codex_ext.quiet_hours_deferral_notice', {
                            start: draft.quiet_hours.start || '23:00',
                            end: draft.quiet_hours.end || '06:00',
                            timezone: draft.quiet_hours.timezone || 'Asia/Shanghai',
                            defaultValue: `顺延规则：若 5h 重置后 +${draft.post_reset_delay_sec}s 落入 ${draft.quiet_hours.start || '23:00'}–${draft.quiet_hours.end || '06:00'}（${draft.quiet_hours.timezone || 'Asia/Shanghai'}）免打扰时段，任务将自动顺延至活跃时段起点 ${draft.quiet_hours.end || '06:00'} 执行。`,
                          })}
                        </span>
                      </div>
                    </>
                  ) : null}
                </div>
              </div>
            </div>
          ) : null}
        </div>

        <div className={styles.formFooter}>
          <span className={styles.priorityLegend}>
            {t('codex_ext.priority_order_legend', {
              defaultValue: '优先级：紧急总停 > 全局总开关 > 单账号禁用 > 单账号覆盖 > 全局计划',
            })}
          </span>
          <Button
            variant="primary"
            size="sm"
            loading={saving}
            disabled={controlsDisabled}
            data-testid="save-activation-settings-btn"
            onClick={handleRequestSaveSettings}
          >
            {t('codex_ext.save_activation_settings', { defaultValue: '保存激活配置' })}
          </Button>
        </div>
      </section>

      {/* 单账号策略覆盖表 */}
      <section className={styles.sectionCard} data-testid="codex-account-policies-section">
        <div className={styles.sectionHeader}>
          <div className={styles.sectionHeading}>
            <h3>
              {t('codex_ext.account_policies_title', { defaultValue: '单账号激活策略覆盖' })}
            </h3>
            <p>
              {t('codex_ext.account_policies_desc', {
                defaultValue:
                  '支持逐个 Codex 账号设置为继承全局（inherit）、自定义计划（custom）或显式禁用（disabled），并展示本地已确认 5h 重置锚点。',
              })}
            </p>
          </div>
        </div>

        <div className={styles.tableWrap}>
          <table className={styles.table} data-testid="account-policies-table">
            <thead>
              <tr>
                <th>{t('codex_ext.col_account', { defaultValue: '账号' })}</th>
                <th>{t('codex_ext.col_plan', { defaultValue: '套餐' })}</th>
                <th>{t('codex_ext.col_policy_mode', { defaultValue: '策略模式' })}</th>
                <th>{t('codex_ext.col_window_state', { defaultValue: '上次窗口状态' })}</th>
                <th>{t('codex_ext.col_confirmed_reset', { defaultValue: '已确认重置锚点' })}</th>
                <th>{t('codex_ext.col_actions', { defaultValue: '操作' })}</th>
              </tr>
            </thead>
            <tbody>
              {policies.length === 0 ? (
                <tr>
                  <td colSpan={6} className={styles.emptyRow}>
                    {t('codex_ext.account_policies_empty', {
                      defaultValue: '暂无可配置的 Codex 账号策略记录。',
                    })}
                  </td>
                </tr>
              ) : (
                policies.map((policy) => {
                  const windowInfo = formatWindowState(policy.last_window_state, t);
                  return (
                    <tr key={policy.account_id} data-account-policy-row={policy.account_id}>
                      <td>
                        <div>
                          <strong>{policy.display_name || policy.account_id}</strong>
                        </div>
                        <div className={styles.mono}>{policy.account_id}</div>
                      </td>
                      <td>
                        <span className={`${styles.pill} ${styles.pillInfo}`}>
                          {policy.plan_type || 'unknown'}
                        </span>
                      </td>
                      <td>
                        <Select
                          value={policy.mode}
                          options={policyModeOptions}
                          disabled={controlsDisabled}
                          ariaLabel={`mode-${policy.account_id}`}
                          onChange={(value) =>
                            void handleQuickPolicyModeChange(
                              policy,
                              value as CodexAccountPolicyMode
                            )
                          }
                        />
                      </td>
                      <td>
                        <span className={`${styles.pill} ${pillToneClass[windowInfo.tone]}`}>
                          {windowInfo.label}
                        </span>
                      </td>
                      <td className={styles.mono}>
                        {formatCodexTimestamp(policy.last_confirmed_reset_at_ms, i18n?.language)}
                      </td>
                      <td>
                        <div className={styles.inlineActions}>
                          <Button
                            variant="secondary"
                            size="xs"
                            disabled={controlsDisabled}
                            data-testid={`edit-policy-${policy.account_id}`}
                            onClick={() => openPolicyEditor(policy)}
                          >
                            {t('codex_ext.edit_override', { defaultValue: '自定义配置' })}
                          </Button>
                          <Button
                            variant="ghost"
                            size="xs"
                            disabled={controlsDisabled || draft.emergency_stop}
                            onClick={() =>
                              void openActivationBudgetPreview('manual_trigger', [
                                policy.account_id,
                              ])
                            }
                          >
                            {t('codex_ext.trigger_single', { defaultValue: '激活' })}
                          </Button>
                        </div>
                      </td>
                    </tr>
                  );
                })
              )}
            </tbody>
          </table>
        </div>
      </section>

      {/* 激活与跳过原因日志 */}
      <section className={styles.sectionCard} data-testid="codex-activation-logs-section">
        <div className={styles.sectionHeader}>
          <div className={styles.sectionHeading}>
            <h3>{t('codex_ext.activation_logs_title', { defaultValue: '激活与跳过原因日志' })}</h3>
            <p>
              {t('codex_ext.activation_logs_desc', {
                defaultValue:
                  '完整追踪每次预检的窗口判定状态、跳过原因、Token 开销与延迟；uncertain 记录严禁重复补发，仅可通过对账查询原 run_id 终态。',
              })}
            </p>
          </div>
          <div className={styles.headerActions}>
            <Button
              variant="secondary"
              size="sm"
              loading={reconciling}
              disabled={controlsDisabled || reconciling}
              data-testid="reconcile-uncertain-btn"
              onClick={() => void handleReconcileUncertain()}
            >
              {t('codex_ext.reconcile_uncertain_btn', {
                count: uncertainCount,
                defaultValue:
                  uncertainCount > 0
                    ? `对账不确定记录 (${uncertainCount})`
                    : '对账不确定记录 (Reconcile Uncertain)',
              })}
            </Button>
          </div>
        </div>

        <div className={styles.filterBar}>
          <div className={styles.filterField}>
            <Input
              id="codex-log-account-filter"
              label={t('codex_ext.filter_by_account', { defaultValue: '按账号筛选' })}
              placeholder="account_id..."
              value={logAccountFilter}
              onChange={(event) => void handleFilterLogsByAccount(event.target.value)}
            />
          </div>
          <div className={styles.filterField}>
            <span className={styles.fieldLabel}>
              {t('codex_ext.filter_by_status', { defaultValue: '执行状态' })}
            </span>
            <Select
              value={logStatusFilter}
              options={logStatusOptions}
              ariaLabel={t('codex_ext.filter_by_status', { defaultValue: '执行状态' })}
              onChange={setLogStatusFilter}
            />
          </div>
        </div>

        <div className={styles.tableWrap}>
          <table className={styles.table} data-testid="activation-logs-table">
            <thead>
              <tr>
                <th>{t('codex_ext.col_time', { defaultValue: '时间' })}</th>
                <th>{t('codex_ext.col_account', { defaultValue: '账号' })}</th>
                <th>{t('codex_ext.col_window_state', { defaultValue: '窗口状态' })}</th>
                <th>{t('codex_ext.col_status', { defaultValue: '状态' })}</th>
                <th>{t('codex_ext.col_skip_reason', { defaultValue: '跳过 / 失败原因' })}</th>
                <th>{t('codex_ext.col_tokens', { defaultValue: 'Tokens (入/出)' })}</th>
                <th>{t('codex_ext.col_latency', { defaultValue: '延迟' })}</th>
                <th>{t('codex_ext.col_actions', { defaultValue: '操作' })}</th>
              </tr>
            </thead>
            <tbody>
              {filteredLogs.length === 0 ? (
                <tr>
                  <td colSpan={8} className={styles.emptyRow}>
                    {t('codex_ext.activation_logs_empty', {
                      defaultValue: '暂无符合条件的激活日志记录。',
                    })}
                  </td>
                </tr>
              ) : (
                filteredLogs.map((log) => {
                  const winInfo = formatWindowState(log.window_state, t);
                  const statusInfo = formatActivationStatus(log.status, t);
                  const reasonText =
                    log.skip_reason ||
                    [log.error_code, log.error_message].filter(Boolean).join(': ') ||
                    '—';
                  return (
                    <tr key={log.log_id} data-activation-log-row={log.log_id}>
                      <td className={styles.mono}>
                        {formatCodexTimestamp(log.created_at_ms, i18n?.language)}
                      </td>
                      <td className={styles.mono}>{log.account_id}</td>
                      <td>
                        <span className={`${styles.pill} ${pillToneClass[winInfo.tone]}`}>
                          {winInfo.label}
                        </span>
                      </td>
                      <td>
                        <span className={`${styles.pill} ${pillToneClass[statusInfo.tone]}`}>
                          {statusInfo.label}
                        </span>
                      </td>
                      <td title={reasonText}>{reasonText}</td>
                      <td className={styles.mono}>
                        {formatTokenPair(log.input_tokens, log.output_tokens)}
                      </td>
                      <td className={styles.mono}>{formatLatencyMs(log.latency_ms)}</td>
                      <td>
                        {log.status === 'uncertain' ? (
                          <Button
                            variant="secondary"
                            size="xs"
                            disabled={controlsDisabled || reconciling}
                            data-testid={`reconcile-row-${log.log_id}`}
                            onClick={() => void handleReconcileUncertain([log.account_id])}
                          >
                            {t('codex_ext.reconcile_row_btn', { defaultValue: '对账' })}
                          </Button>
                        ) : (
                          '—'
                        )}
                      </td>
                    </tr>
                  );
                })
              )}
            </tbody>
          </table>
        </div>
      </section>

      {/* 预算与影响范围确认弹窗 */}
      <CodexBudgetPreviewModal
        open={budgetModalState.open}
        kind="activation"
        loading={budgetModalState.loading}
        submitting={budgetModalState.submitting}
        error={budgetModalState.error}
        activationPreview={budgetModalState.preview}
        confirmLabel={
          budgetModalState.intent === 'save_enable'
            ? t('codex_ext.confirm_enable_activation', { defaultValue: '确认并启用自动激活' })
            : t('codex_ext.confirm_manual_trigger', { defaultValue: '确认并立即激活' })
        }
        onConfirm={(previewId) => void handleConfirmBudgetModal(previewId)}
        onClose={() =>
          setBudgetModalState((prev) =>
            prev.submitting ? prev : { ...prev, open: false, error: '' }
          )
        }
      />

      {/* 单账号策略覆盖编辑弹窗 */}
      <Modal
        open={Boolean(editingPolicy)}
        onClose={() => {
          if (!savingPolicy) setEditingPolicy(null);
        }}
        closeDisabled={savingPolicy}
        width={560}
        title={t('codex_ext.edit_account_policy_title', {
          account: editingPolicy?.display_name || editingPolicy?.account_id || '',
          defaultValue: `单账号激活覆盖：${editingPolicy?.display_name || editingPolicy?.account_id || ''}`,
        })}
        footer={
          <div className={styles.modalFooter}>
            <Button
              variant="secondary"
              size="sm"
              disabled={savingPolicy}
              onClick={() => setEditingPolicy(null)}
            >
              {t('common.cancel', { defaultValue: '取消' })}
            </Button>
            <Button
              variant="primary"
              size="sm"
              loading={savingPolicy}
              data-testid="save-account-policy-modal-btn"
              onClick={() => void handleSavePolicyModal()}
            >
              {t('common.save', { defaultValue: '保存' })}
            </Button>
          </div>
        }
      >
        {editingPolicy ? (
          <div className={styles.modalForm} data-testid="account-policy-modal">
            <div className={styles.field}>
              <span className={styles.fieldLabel}>
                {t('codex_ext.col_policy_mode', { defaultValue: '策略模式' })}
              </span>
              <Select
                value={editingPolicy.mode}
                options={policyModeOptions}
                ariaLabel="account-policy-mode-select"
                onChange={(value) =>
                  setEditingPolicy((prev) =>
                    prev ? { ...prev, mode: value as CodexAccountPolicyMode } : null
                  )
                }
              />
            </div>

            {editingPolicy.mode === 'custom' ? (
              <>
                <div className={styles.formGrid}>
                  <div className={styles.field}>
                    <span className={styles.fieldLabel}>
                      {t('codex_ext.schedule_mode_label', { defaultValue: '定时模式' })}
                    </span>
                    <Select
                      value={editingPolicy.schedule_mode || 'time_points'}
                      options={scheduleModes.map((m) => ({ value: m.id, label: m.label }))}
                      ariaLabel="account-policy-schedule-mode"
                      onChange={(value) =>
                        setEditingPolicy((prev) =>
                          prev ? { ...prev, schedule_mode: value as CodexScheduleMode } : null
                        )
                      }
                    />
                  </div>
                  <div className={styles.field}>
                    <Input
                      id="policy-daily-budget"
                      label={t('codex_ext.daily_budget_label', { defaultValue: '每日预算上限' })}
                      type="number"
                      min="0"
                      value={String(editingPolicy.daily_budget ?? DEFAULT_DAILY_BUDGET)}
                      onChange={(event) =>
                        setEditingPolicy((prev) =>
                          prev
                            ? {
                                ...prev,
                                daily_budget: Math.max(0, Number(event.target.value) || 0),
                              }
                            : null
                        )
                      }
                    />
                  </div>
                  <div className={styles.field}>
                    <Input
                      id="policy-weekly-ceiling"
                      label={t('codex_ext.weekly_ceiling_label', {
                        defaultValue: '7天周窗口上限 (%)',
                      })}
                      type="number"
                      min="1"
                      max="100"
                      value={String(
                        editingPolicy.weekly_usage_ceiling_percent ??
                          DEFAULT_WEEKLY_CEILING_PERCENT
                      )}
                      onChange={(event) =>
                        setEditingPolicy((prev) =>
                          prev
                            ? {
                                ...prev,
                                weekly_usage_ceiling_percent: Math.min(
                                  100,
                                  Math.max(
                                    1,
                                    Number(event.target.value) || DEFAULT_WEEKLY_CEILING_PERCENT
                                  )
                                ),
                              }
                            : null
                        )
                      }
                    />
                  </div>
                  <div className={styles.field}>
                    <Input
                      id="policy-time-points"
                      label={t('codex_ext.time_points_label', { defaultValue: '时间点 (HH:MM)' })}
                      value={policyTimePointsInput}
                      onChange={(event) => setPolicyTimePointsInput(event.target.value)}
                    />
                  </div>
                </div>
              </>
            ) : null}
          </div>
        ) : null}
      </Modal>
    </div>
  );
}
