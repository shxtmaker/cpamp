import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { Input } from '@/components/ui/Input';
import { Modal } from '@/components/ui/Modal';
import { Select } from '@/components/ui/Select';
import { ToggleSwitch } from '@/components/ui/ToggleSwitch';
import {
  extensionsApi,
  type ProviderQuotaConfigItem,
  type QuotaConfigSavePayload,
  type QuotaConfigSaveResponse,
  type QuotaFenceResult,
} from '@/services/api/extensions';
import { useNotificationStore } from '@/stores';
import type { ProviderQuotaConfig, ProviderQuotaSource } from '@/types';
import { formatQuotaSourceLabel, QUOTA_SOURCE_LABELS } from './quotaFormatters';
import styles from './ProviderQuotaOverviewCard.module.scss';

export interface ProviderQuotaConfigModalProps {
  open: boolean;
  onClose: () => void;
  managerServiceBase: string;
  managementKey: string;
  targetKind: 'provider' | 'key' | 'oauth_pool' | 'auth';
  targetId: string;
  providerLabel: string;
  writable: boolean;
  onSaved?: (config: ProviderQuotaConfig) => void;
}

export type QuotaConfigLoadState =
  | 'idle'
  | 'loading'
  | 'loaded_existing'
  | 'loaded_unconfigured'
  | 'load_error';

const DEFAULT_QUOTA_SCOPE_KEY = '__global__';

const SOURCE_OPTIONS: Array<{ value: ProviderQuotaSource; label: string }> = [
  'auto',
  'disabled',
  'deepseek',
  'siliconflow',
  'moonshot',
  'openrouter',
  'openrouter-account',
  'opencode',
  'opencode-allowance',
  'commandcode',
  'fireworks',
  'opendesign',
  'newapi-token',
  'newapi-user',
  'zhipu',
  'subscription',
].map((value) => ({
  value: value as ProviderQuotaSource,
  label: QUOTA_SOURCE_LABELS[value] ?? value,
}));

const SOURCES_WITH_INDEPENDENT_SECRET = new Set([
  'openrouter-account',
  'opendesign',
  'newapi-user',
  'zhipu',
]);

const DECIMAL_RE = /^[+-]?(?:\d+(?:\.\d*)?|\.\d+)$/;

const normalizeSource = (source?: string): string =>
  String(source ?? '').trim().toLowerCase();

const normalizeScopeKey = (scopeKey?: string): string => {
  const trimmed = String(scopeKey ?? '').trim();
  return trimmed || DEFAULT_QUOTA_SCOPE_KEY;
};

const getConfigRowKey = (row: Pick<ProviderQuotaConfig, 'source' | 'scope_key'>): string =>
  `${normalizeSource(row.source)}::${normalizeScopeKey(row.scope_key)}`;

const isConfigRowActive = (row: ProviderQuotaConfig): boolean =>
  Boolean(row.enabled) || row.auto_action !== 'none';

const selectPrimaryConfig = (
  items: ProviderQuotaConfigItem[]
): ProviderQuotaConfigItem | null => {
  if (items.length === 0) return null;
  return (
    items.find(
      (item) =>
        normalizeSource(item.source) !== 'disabled' && item.enabled && item.auto_action !== 'none'
    ) ??
    items.find((item) => normalizeSource(item.source) !== 'disabled' && item.enabled) ??
    items.find(
      (item) => normalizeSource(item.source) !== 'disabled' && item.auto_action !== 'none'
    ) ??
    items.find((item) => item.enabled || item.auto_action !== 'none') ??
    items.find((item) => normalizeSource(item.source) !== 'disabled') ??
    items[0]
  );
};

const stripResponseOnlyFields = (cfg: QuotaConfigSaveResponse): ProviderQuotaConfigItem => {
  const clean: QuotaConfigSaveResponse = { ...cfg };
  delete clean.fence;
  delete clean.fence_pending;
  delete clean.disabled_configs;
  return clean;
};

const isFencePendingResponse = (saved: QuotaConfigSaveResponse | undefined | null): boolean =>
  Boolean(
    saved?.fence_pending ||
      saved?.fence?.pending_reconcile ||
      saved?.fence?.reconcile_status === 'pending_reconcile'
  );

/**
 * Strips shadow keys (`account_id`, `workspace_id`) from `extra_config` while
 * preserving all other unknown extension keys (F15).
 */
const sanitizeExtraConfig = (
  extraConfig?: Record<string, unknown>
): Record<string, unknown> | undefined => {
  if (!extraConfig || typeof extraConfig !== 'object') return undefined;
  const cleaned: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(extraConfig)) {
    const lower = key.trim().toLowerCase();
    if (lower === 'account_id' || lower === 'workspace_id') {
      continue;
    }
    cleaned[key] = value;
  }
  return Object.keys(cleaned).length > 0 ? cleaned : undefined;
};

/**
 * Generates a unique staged secret reference ID so updating an independent
 * credential does not overwrite the live config's existing `secret_ref_id` in place (S08).
 */
const generateStagedSecretRefId = (existingRefId?: string): string => {
  const cryptoObj = globalThis.crypto;
  let token = '';
  if (cryptoObj && typeof cryptoObj.randomUUID === 'function') {
    token = cryptoObj.randomUUID().replace(/-/g, '').slice(0, 16);
  } else if (cryptoObj && typeof cryptoObj.getRandomValues === 'function') {
    const bytes = new Uint8Array(8);
    cryptoObj.getRandomValues(bytes);
    token = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
  } else {
    token = `${Date.now().toString(36)}${Math.random().toString(36).slice(2, 10)}`;
  }
  const candidate = `sec_staged_${token}`;
  return candidate === existingRefId ? `${candidate}_1` : candidate;
};

const validateCustomEndpoint = (raw: string): boolean => {
  const trimmed = raw.trim();
  if (!trimmed) return true;
  if (/[?#\\%\s]/.test(trimmed)) return false;
  for (let i = 0; i < trimmed.length; i += 1) {
    const code = trimmed.charCodeAt(i);
    if (code <= 0x20 || code === 0x7f) return false;
  }
  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    return false;
  }
  if (parsed.protocol !== 'https:' || !parsed.hostname) return false;
  if (parsed.username || parsed.password || parsed.search || parsed.hash) return false;
  for (const seg of parsed.pathname.split('/')) {
    if (seg === '.' || seg === '..') return false;
  }
  return true;
};

const buildDefaultConfig = (
  targetKind: 'provider' | 'key' | 'oauth_pool' | 'auth',
  targetId: string
): ProviderQuotaConfigItem => ({
  target_kind: targetKind,
  target_id: targetId,
  source: 'auto',
  enabled: false,
  poll_interval_sec: 300,
  auto_action: 'none',
  threshold: {
    consecutive_samples: 2,
  },
});

const buildStrictPutPayload = (
  cfg: ProviderQuotaConfigItem,
  overrides: {
    targetKind: 'provider' | 'key' | 'oauth_pool' | 'auth';
    targetId: string;
    source: string;
    enabled: boolean;
    pollIntervalSec: number;
    autoAction: ProviderQuotaConfig['auto_action'];
    secretRefId?: string;
    previousSource?: string;
    previousScopeKey?: string;
  }
): QuotaConfigSavePayload => {
  const cleanedExtraConfig = sanitizeExtraConfig(cfg.extra_config);
  const payload: QuotaConfigSavePayload = {
    target_kind: overrides.targetKind,
    target_id: overrides.targetId,
    source: overrides.source,
    enabled: overrides.enabled,
    poll_interval_sec: overrides.pollIntervalSec,
    auto_action: overrides.autoAction,
    account_id: (cfg.account_id ?? '').trim(),
    workspace_id: (cfg.workspace_id ?? '').trim(),
  };
  if (cfg.scope_key) payload.scope_key = cfg.scope_key;
  if (cfg.threshold) payload.threshold = cfg.threshold;
  if (typeof cfg.has_secret === 'boolean') payload.has_secret = cfg.has_secret;
  if (typeof cfg.secret_updated_at_ms === 'number') {
    payload.secret_updated_at_ms = cfg.secret_updated_at_ms;
  }
  if (overrides.secretRefId) payload.secret_ref_id = overrides.secretRefId;
  if (cfg.custom_endpoint) payload.custom_endpoint = cfg.custom_endpoint;
  if (cleanedExtraConfig) payload.extra_config = cleanedExtraConfig;
  if (overrides.previousSource) payload.previous_source = overrides.previousSource;
  if (overrides.previousScopeKey) payload.previous_scope_key = overrides.previousScopeKey;
  return payload;
};

const upsertConfigRows = (
  existing: ProviderQuotaConfigItem[],
  updates: ProviderQuotaConfigItem[]
): ProviderQuotaConfigItem[] => {
  const next = [...existing];
  for (const item of updates) {
    const key = getConfigRowKey(item);
    const idx = next.findIndex((row) => getConfigRowKey(row) === key);
    if (idx >= 0) {
      next[idx] = item;
    } else {
      next.push(item);
    }
  }
  return next;
};

interface ValidationErrors {
  workspace_id?: string;
  custom_endpoint?: string;
  min_remaining?: string;
  recovery_remaining?: string;
  form?: string;
}

export function ProviderQuotaConfigModal({
  open,
  onClose,
  managerServiceBase,
  managementKey,
  targetKind,
  targetId,
  providerLabel,
  writable,
  onSaved,
}: ProviderQuotaConfigModalProps) {
  const { t } = useTranslation();
  const showNotification = useNotificationStore((state) => state.showNotification);

  const [loadState, setLoadState] = useState<QuotaConfigLoadState>('idle');
  const [loadErrorMessage, setLoadErrorMessage] = useState('');
  const [saving, setSaving] = useState(false);
  const [cleaningLegacyKey, setCleaningLegacyKey] = useState<string | null>(null);
  const [error, setError] = useState('');
  const [fieldErrors, setFieldErrors] = useState<ValidationErrors>({});
  const [fencePendingNotice, setFencePendingNotice] = useState<{
    message: string;
    fence?: QuotaFenceResult;
  } | null>(null);
  const [serverConfigs, setServerConfigs] = useState<ProviderQuotaConfigItem[]>([]);
  const [primaryBaseline, setPrimaryBaseline] = useState<{
    source: string;
    scopeKey: string;
  } | null>(null);
  const [config, setConfig] = useState<ProviderQuotaConfigItem>(() =>
    buildDefaultConfig(targetKind, targetId)
  );
  const [secretInput, setSecretInput] = useState('');

  const scopeGenRef = useRef(0);
  const loadControllerRef = useRef<AbortController | null>(null);

  const tRef = useRef(t);
  tRef.current = t;

  const loadConfigsForCurrentScope = useCallback(
    (isRetry: boolean) => {
      loadControllerRef.current?.abort();
      const gen = (scopeGenRef.current += 1);

      if (!isRetry) {
        setServerConfigs([]);
        setPrimaryBaseline(null);
        setConfig(buildDefaultConfig(targetKind, targetId));
        setFencePendingNotice(null);
        setSecretInput('');
      }
      setError('');
      setLoadErrorMessage('');
      setFieldErrors({});
      setSaving(false);
      setCleaningLegacyKey(null);

      if (!open || !managerServiceBase || !targetId) {
        setLoadState('idle');
        loadControllerRef.current = null;
        return;
      }

      const controller = new AbortController();
      loadControllerRef.current = controller;
      setLoadState('loading');

      const fetchAllConfigs = async (): Promise<ProviderQuotaConfigItem[]> => {
        const target = { target_kind: targetKind, target_id: targetId };
        if (typeof extensionsApi.getQuotaConfigs === 'function') {
          return extensionsApi.getQuotaConfigs(
            managerServiceBase,
            managementKey,
            target,
            controller.signal
          );
        }
        const single = await extensionsApi.getQuotaConfig(
          managerServiceBase,
          managementKey,
          target,
          controller.signal
        );
        return single ? [single] : [];
      };

      fetchAllConfigs()
        .then((loadedList) => {
          if (controller.signal.aborted || scopeGenRef.current !== gen) return;
          setServerConfigs(loadedList);
          const primary = selectPrimaryConfig(loadedList);
          if (primary) {
            setConfig(primary);
            setPrimaryBaseline({
              source: normalizeSource(primary.source) || 'auto',
              scopeKey: normalizeScopeKey(primary.scope_key),
            });
            setLoadState('loaded_existing');
          } else {
            setConfig(buildDefaultConfig(targetKind, targetId));
            setPrimaryBaseline(null);
            setLoadState('loaded_unconfigured');
          }
        })
        .catch((err: unknown) => {
          if (controller.signal.aborted || scopeGenRef.current !== gen) return;
          const message = err instanceof Error ? err.message : String(err ?? '');
          setLoadErrorMessage(
            message ||
              tRef.current('ai_providers.quota_config_load_failed', {
                defaultValue: '额度配置读取失败，请重试后再编辑。',
              })
          );
          setServerConfigs([]);
          setPrimaryBaseline(null);
          setConfig(buildDefaultConfig(targetKind, targetId));
          setLoadState('load_error');
        });
    },
    [managementKey, managerServiceBase, open, targetId, targetKind]
  );

  useEffect(() => {
    loadConfigsForCurrentScope(false);
    return () => {
      loadControllerRef.current?.abort();
      loadControllerRef.current = null;
      scopeGenRef.current += 1;
    };
  }, [loadConfigsForCurrentScope]);

  const isLoaded = loadState === 'loaded_existing' || loadState === 'loaded_unconfigured';
  const isLoadError = loadState === 'load_error';
  const isLoading = loadState === 'loading';

  const validateBeforeSave = (
    draft: ProviderQuotaConfigItem,
    resolvedSource: string
  ): ValidationErrors => {
    const errors: ValidationErrors = {};

    if (resolvedSource === 'opendesign' && !(draft.workspace_id ?? '').trim()) {
      errors.workspace_id = t('ai_providers.quota_config_workspace_required_error', {
        defaultValue: 'OpenDesign 查账来源必须填写 Workspace ID。',
      });
    }

    const minRemaining = (draft.threshold?.min_remaining ?? '').trim();
    if (minRemaining && !DECIMAL_RE.test(minRemaining)) {
      errors.min_remaining = t('ai_providers.quota_config_invalid_decimal', {
        defaultValue: '请输入有效的十进制数字。',
      });
    }

    const recoveryRemaining = (draft.threshold?.recovery_remaining ?? '').trim();
    if (recoveryRemaining && !DECIMAL_RE.test(recoveryRemaining)) {
      errors.recovery_remaining = t('ai_providers.quota_config_invalid_decimal', {
        defaultValue: '请输入有效的十进制数字。',
      });
    }

    const customEndpoint = (draft.custom_endpoint ?? '').trim();
    if (customEndpoint && !validateCustomEndpoint(customEndpoint)) {
      errors.custom_endpoint = t('ai_providers.quota_config_invalid_endpoint', {
        defaultValue: '自定义站点 Base URL 必须为合法的 HTTPS 地址，且不能包含查询参数、片段或路径穿越。',
      });
    }

    const cleanedExtra = sanitizeExtraConfig(draft.extra_config);
    if (cleanedExtra) {
      for (const key of Object.keys(cleanedExtra)) {
        const lower = key.trim().toLowerCase();
        if (lower === 'test_origin' || lower.startsWith('test_') || lower.startsWith('__')) {
          errors.form = t('ai_providers.quota_config_forbidden_extra_key', {
            key,
            defaultValue: `扩展配置包含被禁止的字段：${key}`,
          });
          break;
        }
      }
    }

    return errors;
  };

  const formatFencePendingMessage = (fence?: QuotaFenceResult): string => {
    const detail = fence?.error_message?.trim();
    if (detail) {
      return t('ai_providers.quota_config_fence_pending_detail', {
        detail,
        defaultValue: `配置已保存且旧来源已在本地封存，但上游网关租约撤销待核对（${detail}）。恢复连接后系统会自动对账。`,
      });
    }
    return t('ai_providers.quota_config_fence_pending', {
      defaultValue:
        '配置已保存且旧来源已在本地封存，但上游网关租约撤销待核对。恢复连接后系统会自动对账。',
    });
  };

  const handleSourceChange = (nextSource: string) => {
    const normalized = normalizeSource(nextSource) || 'auto';
    const currentNorm = normalizeSource(config.source);
    setFieldErrors({});
    setError('');
    setConfig((prev) => {
      const prevNorm = normalizeSource(prev.source);
      const sourceChanged = prevNorm !== normalized;
      const existingMatch = sourceChanged
        ? serverConfigs.find(
            (row) =>
              normalizeSource(row.source) === normalized &&
              normalizeScopeKey(row.scope_key) === normalizeScopeKey(prev.scope_key)
          )
        : undefined;
      const base: ProviderQuotaConfigItem = sourceChanged
        ? {
            ...prev,
            has_secret: existingMatch?.has_secret,
            secret_updated_at_ms: existingMatch?.secret_updated_at_ms,
            secret_ref_id: existingMatch?.secret_ref_id,
          }
        : prev;
      if (normalized === 'disabled') {
        return {
          ...base,
          source: 'disabled',
          enabled: false,
          auto_action: 'none',
        };
      }
      return {
        ...base,
        source: nextSource,
      };
    });
    if (currentNorm !== normalized) {
      setSecretInput('');
    }
  };

  const handleSave = async () => {
    // S07: Block all writes unless baseline load succeeded (loaded_existing or loaded_unconfigured).
    if (!writable || !isLoaded || saving || cleaningLegacyKey !== null) return;

    const gen = scopeGenRef.current;
    const clampedInterval = Math.min(3600, Math.max(30, Math.trunc(config.poll_interval_sec || 300)));
    const trimmedSecret = secretInput.trim();
    const resolvedSource = normalizeSource(config.source) || 'auto';
    const isDisabledSource = resolvedSource === 'disabled';
    const resolvedEnabled = isDisabledSource ? false : Boolean(config.enabled);
    const resolvedAutoAction: ProviderQuotaConfig['auto_action'] = isDisabledSource
      ? 'none'
      : config.auto_action;
    const resolvedScopeKey = normalizeScopeKey(config.scope_key);

    // S08: Validate complete form BEFORE issuing ANY network write request (including saveQuotaSecret).
    const validationErrors = validateBeforeSave(config, resolvedSource);
    const firstValidationMessage =
      validationErrors.workspace_id ||
      validationErrors.min_remaining ||
      validationErrors.recovery_remaining ||
      validationErrors.custom_endpoint ||
      validationErrors.form;
    if (firstValidationMessage) {
      setFieldErrors(validationErrors);
      setError(firstValidationMessage);
      return;
    }

    setFieldErrors({});
    const isReplacingPrimary =
      primaryBaseline !== null &&
      (primaryBaseline.source !== resolvedSource || primaryBaseline.scopeKey !== resolvedScopeKey);

    setSaving(true);
    setError('');
    try {
      const isSourceChanged =
        primaryBaseline !== null && primaryBaseline.source !== resolvedSource;
      const existingTargetRow = isSourceChanged
        ? serverConfigs.find(
            (row) =>
              normalizeSource(row.source) === resolvedSource &&
              normalizeScopeKey(row.scope_key) === resolvedScopeKey
          )
        : undefined;
      const secretMetaSource: ProviderQuotaConfigItem | undefined = isSourceChanged
        ? existingTargetRow
        : config;
      const existingSecretRefId =
        typeof secretMetaSource?.secret_ref_id === 'string' && secretMetaSource.secret_ref_id.trim()
          ? secretMetaSource.secret_ref_id
          : undefined;
      let secretRefId = existingSecretRefId;
      let secretMeta: { has_secret: boolean; secret_updated_at_ms?: number } | null = null;

      if (trimmedSecret && SOURCES_WITH_INDEPENDENT_SECRET.has(resolvedSource)) {
        // S08: When replacing an existing secret, stage under a fresh versioned secret_ref_id
        // with `staged: true` (never overwriting the live ref in place), so if Step 2
        // (saveQuotaConfig) fails, the live server config continues pointing to its previous
        // working credential.
        const shouldStageNewRef = Boolean(existingSecretRefId || secretMetaSource?.has_secret);
        const stagedRefId = shouldStageNewRef
          ? generateStagedSecretRefId(existingSecretRefId)
          : undefined;

        const savedSecret = await extensionsApi.saveQuotaSecret(managerServiceBase, managementKey, {
          target_id: targetId,
          source: resolvedSource,
          secret: trimmedSecret,
          ...(stagedRefId ? { secret_ref_id: stagedRefId, staged: true } : {}),
        });
        if (scopeGenRef.current !== gen) return;
        if (savedSecret?.secret_ref_id) {
          secretRefId = savedSecret.secret_ref_id;
        } else if (stagedRefId) {
          secretRefId = stagedRefId;
        }
        secretMeta = {
          has_secret: Boolean(savedSecret?.has_secret ?? true),
          secret_updated_at_ms: savedSecret?.secret_updated_at_ms,
        };
      }

      const payloadSourceConfig: ProviderQuotaConfigItem = isSourceChanged
        ? {
            ...config,
            has_secret: existingTargetRow?.has_secret,
            secret_updated_at_ms: existingTargetRow?.secret_updated_at_ms,
            secret_ref_id: existingTargetRow?.secret_ref_id,
          }
        : config;

      const payload = buildStrictPutPayload(payloadSourceConfig, {
        targetKind,
        targetId,
        source: resolvedSource,
        enabled: resolvedEnabled,
        pollIntervalSec: clampedInterval,
        autoAction: resolvedAutoAction,
        secretRefId,
        ...(isReplacingPrimary && primaryBaseline
          ? {
              previousSource: primaryBaseline.source,
              previousScopeKey: primaryBaseline.scopeKey,
            }
          : {}),
      });

      const saved = await extensionsApi.saveQuotaConfig(managerServiceBase, managementKey, payload);
      if (scopeGenRef.current !== gen) return;

      const fencePending = isFencePendingResponse(saved);
      const cleanSaved = stripResponseOnlyFields(saved);
      const mergedSaved: ProviderQuotaConfigItem = secretMeta
        ? {
            ...cleanSaved,
            has_secret: cleanSaved.has_secret || secretMeta.has_secret,
            secret_updated_at_ms:
              cleanSaved.secret_updated_at_ms ?? secretMeta.secret_updated_at_ms,
          }
        : cleanSaved;

      setConfig(mergedSaved);
      setLoadState('loaded_existing');
      setPrimaryBaseline({
        source: normalizeSource(mergedSaved.source) || resolvedSource,
        scopeKey: normalizeScopeKey(mergedSaved.scope_key),
      });
      setServerConfigs((prev) => {
        const disabledUpdates = Array.isArray(saved.disabled_configs)
          ? saved.disabled_configs
          : isReplacingPrimary && primaryBaseline
            ? prev
                .filter(
                  (row) =>
                    normalizeSource(row.source) === primaryBaseline.source &&
                    normalizeScopeKey(row.scope_key) === primaryBaseline.scopeKey
                )
                .map((row) => ({ ...row, enabled: false, auto_action: 'none' as const }))
            : [];
        return upsertConfigRows(prev, [...disabledUpdates, mergedSaved]);
      });

      onSaved?.(mergedSaved);

      if (fencePending) {
        const noticeMsg = formatFencePendingMessage(saved.fence);
        setFencePendingNotice({ message: noticeMsg, fence: saved.fence });
        showNotification(noticeMsg, 'warning');
      } else {
        setFencePendingNotice(null);
        showNotification(
          t('ai_providers.quota_config_saved', { defaultValue: '额度配置已保存' }),
          'success'
        );
        onClose();
      }
    } catch (err: unknown) {
      if (scopeGenRef.current !== gen) return;
      const message = err instanceof Error ? err.message : String(err ?? '');
      setError(message);
      showNotification(
        `${t('notification.update_failed', { defaultValue: '更新失败' })}: ${message}`,
        'error'
      );
    } finally {
      if (scopeGenRef.current === gen) {
        setSaving(false);
      }
    }
  };

  const handleDisableLegacyRow = async (row: ProviderQuotaConfigItem) => {
    if (!writable || !isLoaded || saving || cleaningLegacyKey !== null) return;
    const gen = scopeGenRef.current;
    const rowKey = getConfigRowKey(row);
    const clampedInterval = Math.min(3600, Math.max(30, Math.trunc(row.poll_interval_sec || 300)));

    setCleaningLegacyKey(rowKey);
    setError('');
    try {
      const payload = buildStrictPutPayload(
        { ...row, scope_key: normalizeScopeKey(row.scope_key) },
        {
          targetKind,
          targetId,
          source: normalizeSource(row.source) || 'disabled',
          enabled: false,
          pollIntervalSec: clampedInterval,
          autoAction: 'none',
          secretRefId: row.secret_ref_id,
        }
      );
      const saved = await extensionsApi.saveQuotaConfig(managerServiceBase, managementKey, payload);
      if (scopeGenRef.current !== gen) return;

      const cleanSaved = stripResponseOnlyFields(saved);
      setServerConfigs((prev) => upsertConfigRows(prev, [cleanSaved]));

      const targetRowSource = normalizeSource(row.source);
      const targetRowScope = normalizeScopeKey(row.scope_key);
      setConfig((prev) => {
        if (
          normalizeSource(prev.source) === targetRowSource &&
          normalizeScopeKey(prev.scope_key) === targetRowScope
        ) {
          return { ...prev, enabled: false, auto_action: 'none' };
        }
        return prev;
      });

      onSaved?.(cleanSaved);

      if (isFencePendingResponse(saved)) {
        const noticeMsg = formatFencePendingMessage(saved.fence);
        setFencePendingNotice({ message: noticeMsg, fence: saved.fence });
        showNotification(noticeMsg, 'warning');
      } else {
        showNotification(
          t('ai_providers.quota_config_legacy_disabled', {
            source: formatQuotaSourceLabel(row.source),
            defaultValue: `已停用旧来源配置（${formatQuotaSourceLabel(row.source)}）`,
          }),
          'success'
        );
      }
    } catch (err: unknown) {
      if (scopeGenRef.current !== gen) return;
      const message = err instanceof Error ? err.message : String(err ?? '');
      setError(message);
      showNotification(
        `${t('notification.update_failed', { defaultValue: '更新失败' })}: ${message}`,
        'error'
      );
    } finally {
      if (scopeGenRef.current === gen) {
        setCleaningLegacyKey(null);
      }
    }
  };

  const currentPrimaryKey = primaryBaseline
    ? `${primaryBaseline.source}::${primaryBaseline.scopeKey}`
    : null;
  const activeSecondaryLegacyRows = serverConfigs.filter(
    (row) => getConfigRowKey(row) !== currentPrimaryKey && isConfigRowActive(row)
  );

  const handleDisableAllSecondaryLegacyRows = async () => {
    if (
      !writable ||
      !isLoaded ||
      saving ||
      cleaningLegacyKey !== null ||
      activeSecondaryLegacyRows.length === 0
    ) {
      return;
    }
    const gen = scopeGenRef.current;
    setCleaningLegacyKey('__all__');
    setError('');
    let anyFencePending = false;
    let lastPendingFence: QuotaFenceResult | undefined;
    let lastSaved: ProviderQuotaConfigItem | null = null;

    try {
      for (const row of activeSecondaryLegacyRows) {
        const clampedInterval = Math.min(3600, Math.max(30, Math.trunc(row.poll_interval_sec || 300)));
        const payload = buildStrictPutPayload(
          { ...row, scope_key: normalizeScopeKey(row.scope_key) },
          {
            targetKind,
            targetId,
            source: normalizeSource(row.source) || 'disabled',
            enabled: false,
            pollIntervalSec: clampedInterval,
            autoAction: 'none',
            secretRefId: row.secret_ref_id,
          }
        );
        const saved = await extensionsApi.saveQuotaConfig(
          managerServiceBase,
          managementKey,
          payload
        );
        if (scopeGenRef.current !== gen) return;

        const cleanSaved = stripResponseOnlyFields(saved);
        lastSaved = cleanSaved;
        setServerConfigs((prev) => upsertConfigRows(prev, [cleanSaved]));

        if (isFencePendingResponse(saved)) {
          anyFencePending = true;
          lastPendingFence = saved.fence;
        }
      }

      if (lastSaved) {
        onSaved?.(lastSaved);
      }

      if (anyFencePending) {
        const noticeMsg = formatFencePendingMessage(lastPendingFence);
        setFencePendingNotice({ message: noticeMsg, fence: lastPendingFence });
        showNotification(noticeMsg, 'warning');
      } else {
        showNotification(
          t('ai_providers.quota_config_legacy_all_disabled', {
            count: activeSecondaryLegacyRows.length,
            defaultValue: `已停用 ${activeSecondaryLegacyRows.length} 条其余旧来源配置`,
          }),
          'success'
        );
      }
    } catch (err: unknown) {
      if (scopeGenRef.current !== gen) return;
      const message = err instanceof Error ? err.message : String(err ?? '');
      setError(message);
      showNotification(
        `${t('notification.update_failed', { defaultValue: '更新失败' })}: ${message}`,
        'error'
      );
    } finally {
      if (scopeGenRef.current === gen) {
        setCleaningLegacyKey(null);
      }
    }
  };

  const formatAutoActionLabel = (action: ProviderQuotaConfig['auto_action']): string => {
    if (action === 'cooldown') {
      return t('ai_providers.quota_action_cooldown', { defaultValue: '冷却切走（有替代时）' });
    }
    if (action === 'deprioritize') {
      return t('ai_providers.quota_action_deprioritize', { defaultValue: '软降权（保底可用）' });
    }
    return t('ai_providers.quota_action_none', { defaultValue: '仅展示（默认只读）' });
  };

  const normalizedSource = normalizeSource(config.source);
  const isDisabledSource = normalizedSource === 'disabled';
  const isWorkspaceRequired = normalizedSource === 'opendesign';
  const showSecretSection = SOURCES_WITH_INDEPENDENT_SECRET.has(normalizedSource);
  const controlsDisabled = !isLoaded || saving || cleaningLegacyKey !== null || !writable;

  return (
    <Modal
      open={open}
      onClose={onClose}
      title={t('ai_providers.quota_config_modal_title', {
        name: providerLabel,
        defaultValue: `额度与积分配置 · ${providerLabel}`,
      })}
      width={560}
      footer={
        <>
          <Button
            variant="secondary"
            size="sm"
            onClick={onClose}
            disabled={saving || cleaningLegacyKey !== null}
          >
            {t('common.cancel')}
          </Button>
          <Button
            variant="primary"
            size="sm"
            data-testid="quota-config-save-btn"
            onClick={() => void handleSave()}
            loading={saving}
            disabled={controlsDisabled}
          >
            {t('common.save')}
          </Button>
        </>
      }
    >
      <div className={styles.modalBody} data-load-state={loadState}>
        {isLoadError && (
          <div
            className={styles.modalError}
            role="alert"
            data-testid="quota-config-load-error-banner"
          >
            <div className={styles.keysHeader}>
              <span>
                {t('ai_providers.quota_config_load_error_detail', {
                  message: loadErrorMessage,
                  defaultValue: `读取服务端额度配置失败，当前表单已锁定为只读，避免误用默认值覆盖服务端配置：${loadErrorMessage}`,
                })}
              </span>
              <Button
                type="button"
                variant="secondary"
                size="xs"
                data-testid="quota-config-retry-load-btn"
                onClick={() => loadConfigsForCurrentScope(true)}
                loading={isLoading}
              >
                {t('ai_providers.quota_config_retry_load_btn', { defaultValue: '重试加载' })}
              </Button>
            </div>
          </div>
        )}

        {error && (
          <div className={styles.modalError} role="alert" data-testid="quota-config-error-banner">
            {error}
          </div>
        )}

        {fencePendingNotice && (
          <div
            className={styles.staleBanner}
            role="status"
            data-testid="quota-config-fence-pending-banner"
          >
            <span>{fencePendingNotice.message}</span>
            <span className={`${styles.pill} ${styles.pillWarning}`}>
              {t('ai_providers.quota_config_fence_pending_badge', {
                defaultValue: '撤销待核对',
              })}
            </span>
          </div>
        )}

        {isLoaded && serverConfigs.length > 1 && (
          <div className={styles.subSection} data-testid="quota-legacy-configs-section">
            <div className={styles.keysHeader}>
              <div className={styles.addonMeta}>
                <h5 className={styles.subSectionTitle}>
                  {t('ai_providers.quota_config_legacy_title', {
                    count: serverConfigs.length,
                    defaultValue: `已存在多条查账来源配置 (${serverConfigs.length})`,
                  })}
                </h5>
                <span className={`${styles.pill} ${styles.pillWarning}`}>
                  {t('ai_providers.quota_config_legacy_badge', {
                    defaultValue: '历史多来源',
                  })}
                </span>
              </div>
              {writable && activeSecondaryLegacyRows.length > 0 && (
                <Button
                  type="button"
                  variant="secondary"
                  size="xs"
                  data-testid="quota-legacy-disable-all-btn"
                  loading={cleaningLegacyKey === '__all__'}
                  disabled={controlsDisabled}
                  onClick={() => void handleDisableAllSecondaryLegacyRows()}
                >
                  {t('ai_providers.quota_config_legacy_disable_all_btn', {
                    count: activeSecondaryLegacyRows.length,
                    defaultValue: `停用其余旧来源 (${activeSecondaryLegacyRows.length})`,
                  })}
                </Button>
              )}
            </div>
            <p className={styles.secretMeta}>
              {t('ai_providers.quota_config_legacy_desc', {
                defaultValue:
                  '以下为服务端该目标的全部来源配置；单主来源替换仅自动停用当前主来源，请确认停用不再使用的历史旧来源。',
              })}
            </p>
            <div className={styles.addonList}>
              {serverConfigs.map((row) => {
                const rowKey = getConfigRowKey(row);
                const rowScope = normalizeScopeKey(row.scope_key);
                const isPrimaryRow = rowKey === currentPrimaryKey;
                const rowActive = isConfigRowActive(row);
                const scopeLabel =
                  rowScope === DEFAULT_QUOTA_SCOPE_KEY
                    ? t('ai_providers.quota_config_scope_global', { defaultValue: '全局默认' })
                    : rowScope;

                return (
                  <div
                    key={rowKey}
                    className={styles.addonRow}
                    data-testid={`quota-legacy-config-row-${normalizeSource(row.source)}-${rowScope}`}
                  >
                    <div className={styles.addonMeta}>
                      <span className={styles.addonName}>
                        {formatQuotaSourceLabel(row.source)}
                      </span>
                      <span className={styles.addonExpiry}>{scopeLabel}</span>
                      {isPrimaryRow && (
                        <span className={`${styles.pill} ${styles.pillInfo}`}>
                          {t('ai_providers.quota_config_legacy_primary_badge', {
                            defaultValue: '当前主配置',
                          })}
                        </span>
                      )}
                      <span
                        className={`${styles.pill} ${
                          row.enabled ? styles.pillSuccess : styles.pillNeutral
                        }`}
                      >
                        {row.enabled
                          ? t('ai_providers.quota_config_polling_enabled', {
                              defaultValue: '轮询已开启',
                            })
                          : t('ai_providers.quota_config_polling_disabled', {
                              defaultValue: '轮询已关闭',
                            })}
                      </span>
                      <span
                        className={`${styles.pill} ${
                          row.auto_action === 'cooldown'
                            ? styles.pillWarning
                            : row.auto_action === 'deprioritize'
                              ? styles.pillInfo
                              : styles.pillNeutral
                        }`}
                      >
                        {formatAutoActionLabel(row.auto_action)}
                      </span>
                    </div>
                    {writable && rowActive && (
                      <Button
                        type="button"
                        variant="secondary"
                        size="xs"
                        data-testid={`quota-legacy-disable-btn-${normalizeSource(row.source)}-${rowScope}`}
                        loading={cleaningLegacyKey === rowKey}
                        disabled={controlsDisabled}
                        onClick={() => void handleDisableLegacyRow(row)}
                      >
                        {t('ai_providers.quota_config_legacy_disable_btn', {
                          defaultValue: '停用',
                        })}
                      </Button>
                    )}
                  </div>
                );
              })}
            </div>
          </div>
        )}

        <div className={styles.modalGridTwo}>
          <div className="form-group">
            <label>{t('ai_providers.quota_config_source_label', { defaultValue: '查账来源模板' })}</label>
            <Select
              value={String(config.source || 'auto')}
              options={SOURCE_OPTIONS}
              onChange={handleSourceChange}
              disabled={controlsDisabled}
              ariaLabel={t('ai_providers.quota_config_source_label', { defaultValue: '查账来源模板' })}
            />
          </div>

          <div className="form-group">
            <label>{t('ai_providers.quota_config_auto_action_label', { defaultValue: '耗尽自动处置' })}</label>
            <Select
              value={isDisabledSource ? 'none' : config.auto_action}
              options={[
                {
                  value: 'none',
                  label: t('ai_providers.quota_action_none', { defaultValue: '仅展示（默认只读）' }),
                },
                {
                  value: 'deprioritize',
                  label: t('ai_providers.quota_action_deprioritize', { defaultValue: '软降权（保底可用）' }),
                },
                {
                  value: 'cooldown',
                  label: t('ai_providers.quota_action_cooldown', { defaultValue: '冷却切走（有替代时）' }),
                },
              ]}
              onChange={(autoAction) =>
                setConfig((prev) => ({
                  ...prev,
                  auto_action: autoAction as ProviderQuotaConfig['auto_action'],
                }))
              }
              disabled={controlsDisabled || isDisabledSource}
              ariaLabel={t('ai_providers.quota_config_auto_action_label', { defaultValue: '耗尽自动处置' })}
            />
            {!isDisabledSource && config.auto_action !== 'none' && (
              <p className={styles.secretMeta} data-testid="quota-config-alternative-hint">
                {t('ai_providers.quota_config_alternative_hint', {
                  defaultValue: '仅当同组存在其他健康替代候选时生效，不会移走最后一个可用候选。',
                })}
              </p>
            )}
          </div>
        </div>

        <div className={styles.modalGridTwo}>
          <div className="form-group">
            <label>{t('ai_providers.quota_config_polling_label', { defaultValue: '后台轮询' })}</label>
            <ToggleSwitch
              size="sm"
              checked={isDisabledSource ? false : config.enabled}
              onChange={(enabled) => setConfig((prev) => ({ ...prev, enabled }))}
              disabled={controlsDisabled || isDisabledSource}
              label={
                !isDisabledSource && config.enabled
                  ? t('common.enabled', { defaultValue: '已开启' })
                  : t('common.disabled', { defaultValue: '未开启' })
              }
            />
          </div>

          <Input
            label={t('ai_providers.quota_config_interval_label', { defaultValue: '轮询间隔（秒，30-3600）' })}
            type="number"
            min={30}
            max={3600}
            value={config.poll_interval_sec ?? 300}
            onChange={(e) => {
              const parsed = Number(e.target.value);
              setConfig((prev) => ({
                ...prev,
                poll_interval_sec: Number.isFinite(parsed) ? parsed : 300,
              }));
            }}
            disabled={controlsDisabled}
          />
        </div>

        <div className={styles.modalGridTwo}>
          <Input
            label={t('ai_providers.quota_config_min_remaining', { defaultValue: '触发阈值（最低剩余）' })}
            placeholder="0"
            value={config.threshold?.min_remaining ?? ''}
            error={fieldErrors.min_remaining}
            onChange={(e) => {
              if (fieldErrors.min_remaining) {
                setFieldErrors((prev) => ({ ...prev, min_remaining: undefined }));
              }
              setConfig((prev) => ({
                ...prev,
                threshold: {
                  ...prev.threshold,
                  min_remaining: e.target.value.trim() || undefined,
                },
              }));
            }}
            disabled={controlsDisabled}
          />
          <Input
            label={t('ai_providers.quota_config_recovery_remaining', { defaultValue: '恢复滞回阈值' })}
            placeholder="5"
            value={config.threshold?.recovery_remaining ?? ''}
            error={fieldErrors.recovery_remaining}
            onChange={(e) => {
              if (fieldErrors.recovery_remaining) {
                setFieldErrors((prev) => ({ ...prev, recovery_remaining: undefined }));
              }
              setConfig((prev) => ({
                ...prev,
                threshold: {
                  ...prev.threshold,
                  recovery_remaining: e.target.value.trim() || undefined,
                },
              }));
            }}
            disabled={controlsDisabled}
          />
        </div>

        <div className={styles.modalGridTwo}>
          <Input
            data-testid="quota-config-account-id-input"
            label={t('ai_providers.quota_config_account_id', { defaultValue: 'Account / User ID（可选）' })}
            value={config.account_id ?? ''}
            onChange={(e) =>
              setConfig((prev) => ({
                ...prev,
                account_id: e.target.value.trim() || undefined,
                extra_config: sanitizeExtraConfig(prev.extra_config),
              }))
            }
            disabled={controlsDisabled}
          />
          <Input
            data-testid="quota-config-workspace-id-input"
            label={
              isWorkspaceRequired
                ? t('ai_providers.quota_config_workspace_id_required', {
                    defaultValue: 'Workspace ID（必填）',
                  })
                : t('ai_providers.quota_config_workspace_id', {
                    defaultValue: 'Workspace ID（可选）',
                  })
            }
            required={isWorkspaceRequired}
            value={config.workspace_id ?? ''}
            error={fieldErrors.workspace_id}
            onChange={(e) => {
              if (fieldErrors.workspace_id) {
                setFieldErrors((prev) => ({ ...prev, workspace_id: undefined }));
              }
              setConfig((prev) => ({
                ...prev,
                workspace_id: e.target.value.trim() || undefined,
                extra_config: sanitizeExtraConfig(prev.extra_config),
              }));
            }}
            disabled={controlsDisabled}
          />
        </div>

        <Input
          data-testid="quota-config-custom-endpoint-input"
          label={t('ai_providers.quota_config_custom_endpoint', { defaultValue: '自定义站点 Base URL（仅已登记域名）' })}
          placeholder="https://relay.example.com"
          value={config.custom_endpoint ?? ''}
          error={fieldErrors.custom_endpoint}
          onChange={(e) => {
            if (fieldErrors.custom_endpoint) {
              setFieldErrors((prev) => ({ ...prev, custom_endpoint: undefined }));
            }
            setConfig((prev) => ({ ...prev, custom_endpoint: e.target.value.trim() || undefined }));
          }}
          disabled={controlsDisabled}
        />

        {showSecretSection && (
          <div className="form-group">
            <Input
              data-testid="quota-config-secret-input"
              label={t('ai_providers.quota_config_secret_label', {
                defaultValue: '独立查账凭据（AES-256-GCM 加密存储，只写不回显）',
              })}
              type="password"
              autoComplete="new-password"
              placeholder={
                config.has_secret
                  ? t('ai_providers.quota_config_secret_configured_placeholder', {
                      defaultValue: '已配置，留空保持不变，输入新值将覆盖',
                    })
                  : t('ai_providers.quota_config_secret_placeholder', {
                      defaultValue: '输入 Management Key / Access Token / Cookie',
                    })
              }
              value={secretInput}
              onChange={(e) => setSecretInput(e.target.value)}
              disabled={controlsDisabled}
            />
            {config.has_secret && (
              <p className={styles.secretMeta}>
                {t('ai_providers.quota_config_secret_status', {
                  updatedAt: config.secret_updated_at_ms
                    ? new Date(config.secret_updated_at_ms).toLocaleString()
                    : '—',
                  defaultValue: `已加密配置 · 更新于 ${
                    config.secret_updated_at_ms
                      ? new Date(config.secret_updated_at_ms).toLocaleString()
                      : '—'
                  }`,
                })}
              </p>
            )}
          </div>
        )}
      </div>
    </Modal>
  );
}
