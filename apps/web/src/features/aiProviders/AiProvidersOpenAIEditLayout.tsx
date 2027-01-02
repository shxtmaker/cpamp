import type { Dispatch, ReactNode, SetStateAction } from 'react';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Outlet, useLocation, useNavigate, useParams } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { useUnsavedChangesGuard } from '@/hooks/useUnsavedChangesGuard';
import { useExtensionCapabilities } from '@/components/providers/hooks/useExtensionCapabilities';
import { ProviderGroupBindingField } from './ProviderGroupBindingField';
import { useProviderGroupBinding } from './providerGroupBinding';
import {
  formatPendingStagedSaveNotice,
  formatProviderSavedGroupBindingFailedNotice,
  formatProviderSavedGroupPendingVerifyNotice,
  formatProviderStep1PendingVerifyNotice,
  formatStagedSaveButtonLabel,
  useStagedProviderSave,
} from './providerStagedSave';
import { providersApi } from '@/services/api';
import {
  useAuthStore,
  useConfigStore,
  useNotificationStore,
  useOpenAIEditDraftStore,
} from '@/stores';
import {
  cloneModelEntry,
  entriesToModels,
  hasInvalidThinkingLevels,
  modelsToEntries,
} from '@/components/ui/modelInputListUtils';
import {
  coolingPolicyFromOverride,
  coolingPolicyToOverride,
  toCommittedModelThinkingSnapshot,
  type ApiKeyEntry,
  type OpenAIProviderConfig,
} from '@/types';
import type { ModelInfo } from '@/utils/models';
import { normalizeAuthIndex } from '@/utils/authIndex';
import { buildHeaderObject, headersToEntries, normalizeHeaderEntries } from '@/utils/headers';
import { hasSubscriptionSessionHeadersCapability } from '@/utils/subscriptionSessionHeader';
import { areKeyValueEntriesEqual, areModelEntriesEqual } from '@/utils/compare';
import { buildApiKeyEntry, toCommittedOpenAIProviderSnapshot } from '@/components/providers/utils';
import {
  hasOpenAIKeyEntryConfiguration,
  preservePersistedOpenAIKeyEntry,
} from '@/utils/openAIKeyEntries';
import {
  buildProviderDraftKey,
  parseProviderIndexParam,
} from '@/features/aiProviders/model/routeParams';
import type {
  ModelEntry,
  OpenAIFormApiKeyEntry,
  OpenAIFormState,
} from '@/components/providers/types';
import type { KeyTestStatus, OpenAIEditBaseline } from '@/stores/useOpenAIEditDraftStore';
import {
  getCredentialWeightComparisonValue,
  getCredentialWeightError,
  normalizeCredentialWeight,
  type CredentialWeightComparisonValue,
} from '@/utils/credentialWeight';

type LocationState = { fromAiProviders?: boolean } | null;

export type OpenAIEditOutletContext = {
  hasIndexParam: boolean;
  editIndex: number | null;
  invalidIndexParam: boolean;
  invalidIndex: boolean;
  disableControls: boolean;
  loading: boolean;
  saving: boolean;
  form: OpenAIFormState;
  setForm: Dispatch<SetStateAction<OpenAIFormState>>;
  testModel: string;
  setTestModel: Dispatch<SetStateAction<string>>;
  testStatus: 'idle' | 'loading' | 'success' | 'error';
  setTestStatus: Dispatch<SetStateAction<'idle' | 'loading' | 'success' | 'error'>>;
  testMessage: string;
  setTestMessage: Dispatch<SetStateAction<string>>;
  keyTestStatuses: KeyTestStatus[];
  setDraftKeyTestStatus: (keyIndex: number, status: KeyTestStatus) => void;
  setDraftKeyTestStatuses: (statuses: KeyTestStatus[]) => void;
  resetDraftKeyTestStatuses: (count: number) => void;
  availableModels: string[];
  handleBack: () => void;
  handleSave: () => Promise<void>;
  mergeDiscoveredModels: (selectedModels: ModelInfo[]) => void;
  supportsKeyHeaders?: boolean;
  supportsSubscriptionSessionHeaders?: boolean;
  groupBindingSlot?: ReactNode;
  pendingGroupRetry?: boolean;
  saveButtonLabel?: string;
};

const buildEmptyForm = (): OpenAIFormState => ({
  name: '',
  priority: undefined,
  prefix: '',
  baseUrl: '',
  headers: [],
  apiKeyEntries: [buildApiKeyEntry()],
  modelEntries: [{ name: '', alias: '' }],
  testModel: undefined,
  disableCooling: 'inherit',
});

const getErrorMessage = (err: unknown) => {
  if (err instanceof Error) return err.message;
  if (typeof err === 'string') return err;
  return '';
};

const normalizeModelEntries = (entries: ModelEntry[]) =>
  (entries ?? []).reduce<ModelEntry[]>((acc, entry) => {
    const name = String(entry?.name ?? '').trim();
    let alias = String(entry?.alias ?? '').trim();
    if (name && (alias === '' || alias === name)) {
      alias = '';
    }
    if (!name && !alias) return acc;
    acc.push(cloneModelEntry(entry, { name, alias }));
    return acc;
  }, []);

const normalizeKeyHeaders = (headers: ApiKeyEntry['headers']) => {
  if (!headers || typeof headers !== 'object') return [];
  return Object.entries(headers)
    .map(([key, value]) => ({ key: String(key ?? '').trim(), value: String(value ?? '').trim() }))
    .filter((entry) => entry.key || entry.value)
    .sort((a, b) => {
      const byKey = a.key.toLowerCase().localeCompare(b.key.toLowerCase());
      if (byKey !== 0) return byKey;
      return a.value.localeCompare(b.value);
    });
};

const normalizeApiKeyEntries = (entries: OpenAIFormApiKeyEntry[]) =>
  (entries ?? []).reduce<
    Array<{
      apiKey: string;
      weight: CredentialWeightComparisonValue;
      proxyUrl: string;
      authIndex: string;
      headers: Array<{ key: string; value: string }>;
    }>
  >((acc, entry) => {
    const apiKey = String(entry?.apiKey ?? '').trim();
    const weight = getCredentialWeightComparisonValue(entry?.weight);
    const proxyUrl = String(entry?.proxyUrl ?? '').trim();
    const authIndex = normalizeAuthIndex(entry?.authIndex) ?? '';
    const headers = normalizeKeyHeaders(entry?.headers);
    if (!hasOpenAIKeyEntryConfiguration(entry) && headers.length === 0) return acc;
    acc.push({ apiKey, weight, proxyUrl, authIndex, headers });
    return acc;
  }, []);

const buildOpenAIBaseline = (form: OpenAIFormState, testModel: string): OpenAIEditBaseline => ({
  name: String(form.name ?? '').trim(),
  priority:
    form.priority !== undefined && Number.isFinite(form.priority)
      ? Math.trunc(form.priority)
      : null,
  prefix: String(form.prefix ?? '').trim(),
  baseUrl: String(form.baseUrl ?? '').trim(),
  disableCooling: form.disableCooling,
  headers: normalizeHeaderEntries(form.headers),
  apiKeyEntries: normalizeApiKeyEntries(form.apiKeyEntries),
  models: normalizeModelEntries(form.modelEntries).map(toCommittedModelThinkingSnapshot),
  testModel: String(testModel ?? '').trim(),
});

const areNormalizedApiKeyEntriesEqual = (
  a: OpenAIEditBaseline['apiKeyEntries'],
  b: ReturnType<typeof normalizeApiKeyEntries>
) => {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i += 1) {
    const left = a[i];
    const right = b[i];
    if (!left || !right) return false;
    // auth-index is server-generated runtime identity, not user configuration.
    // Editing a key intentionally clears it; restoring the original visible
    // configuration must therefore not remain dirty solely because the old
    // runtime identity is gone.
    if (
      left.apiKey !== right.apiKey ||
      left.weight !== right.weight ||
      left.proxyUrl !== right.proxyUrl
    ) {
      return false;
    }
    if (!areKeyValueEntriesEqual(left.headers, right.headers)) return false;
  }
  return true;
};

export function AiProvidersOpenAIEditLayout() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const location = useLocation();
  const { showNotification } = useNotificationStore();

  const params = useParams<{ index?: string }>();
  const hasIndexParam = typeof params.index === 'string';
  const editIndex = useMemo(() => parseProviderIndexParam(params.index), [params.index]);
  const invalidIndexParam = hasIndexParam && editIndex === null;

  const connectionStatus = useAuthStore((state) => state.connectionStatus);
  const disableControls = connectionStatus !== 'connected';

  const config = useConfigStore((state) => state.config);
  const fetchConfig = useConfigStore((state) => state.fetchConfig);
  const updateConfigValue = useConfigStore((state) => state.updateConfigValue);
  const tRef = useRef(t);
  useEffect(() => {
    tRef.current = t;
  }, [t]);

  const [providers, setProviders] = useState<OpenAIProviderConfig[]>(
    () => config?.openaiCompatibility ?? []
  );
  const [loadedFetchConfig, setLoadedFetchConfig] = useState<typeof fetchConfig | null>(null);
  const loading = loadedFetchConfig !== fetchConfig;

  const draftKey = useMemo(() => {
    return buildProviderDraftKey('openai', editIndex, invalidIndexParam, params.index);
  }, [editIndex, invalidIndexParam, params.index]);

  const draft = useOpenAIEditDraftStore((state) => state.drafts[draftKey]);
  const acquireDraft = useOpenAIEditDraftStore((state) => state.acquireDraft);
  const releaseDraft = useOpenAIEditDraftStore((state) => state.releaseDraft);
  const initDraft = useOpenAIEditDraftStore((state) => state.initDraft);
  const setDraftBaseline = useOpenAIEditDraftStore((state) => state.setDraftBaseline);
  const setDraftForm = useOpenAIEditDraftStore((state) => state.setDraftForm);
  const setDraftTestModel = useOpenAIEditDraftStore((state) => state.setDraftTestModel);
  const setDraftTestStatus = useOpenAIEditDraftStore((state) => state.setDraftTestStatus);
  const setDraftTestMessage = useOpenAIEditDraftStore((state) => state.setDraftTestMessage);
  const setDraftKeyTestStatus = useOpenAIEditDraftStore((state) => state.setDraftKeyTestStatus);
  const setDraftKeyTestStatuses = useOpenAIEditDraftStore((state) => state.setDraftKeyTestStatuses);
  const resetDraftKeyTestStatuses = useOpenAIEditDraftStore(
    (state) => state.resetDraftKeyTestStatuses
  );

  const form = draft?.form ?? buildEmptyForm();
  const testModel = draft?.testModel ?? '';
  const testStatus = draft?.testStatus ?? 'idle';
  const testMessage = draft?.testMessage ?? '';
  const keyTestStatuses = draft?.keyTestStatuses ?? [];

  const setForm: Dispatch<SetStateAction<OpenAIFormState>> = useCallback(
    (action) => {
      setDraftForm(draftKey, action);
    },
    [draftKey, setDraftForm]
  );

  const setTestModel: Dispatch<SetStateAction<string>> = useCallback(
    (action) => {
      setDraftTestModel(draftKey, action);
    },
    [draftKey, setDraftTestModel]
  );

  const setTestStatus: Dispatch<SetStateAction<'idle' | 'loading' | 'success' | 'error'>> =
    useCallback(
      (action) => {
        setDraftTestStatus(draftKey, action);
      },
      [draftKey, setDraftTestStatus]
    );

  const setTestMessage: Dispatch<SetStateAction<string>> = useCallback(
    (action) => {
      setDraftTestMessage(draftKey, action);
    },
    [draftKey, setDraftTestMessage]
  );

  const handleSetDraftKeyTestStatus = useCallback(
    (keyIndex: number, status: KeyTestStatus) => {
      setDraftKeyTestStatus(draftKey, keyIndex, status);
    },
    [draftKey, setDraftKeyTestStatus]
  );

  const handleSetDraftKeyTestStatuses = useCallback(
    (statuses: KeyTestStatus[]) => {
      setDraftKeyTestStatuses(draftKey, statuses);
    },
    [draftKey, setDraftKeyTestStatuses]
  );

  const handleResetDraftKeyTestStatuses = useCallback(
    (count: number) => {
      resetDraftKeyTestStatuses(draftKey, count);
    },
    [draftKey, resetDraftKeyTestStatuses]
  );

  const initialData = useMemo(() => {
    if (editIndex === null) return undefined;
    return providers[editIndex];
  }, [editIndex, providers]);

  const extensionCaps = useExtensionCapabilities();
  const groupBindingEnabled = extensionCaps.hasGroupRoutingV1 && !extensionCaps.trialHold;
  const canWriteGroupBinding = extensionCaps.canWriteGroupPolicy;
  const stagedSave = useStagedProviderSave(
    `${draftKey}\u001f${extensionCaps.runtimeMode}\u001f${extensionCaps.managerServiceBase}`,
    {
      permissionKey: `${canWriteGroupBinding}:${extensionCaps.connectionEpochStr ?? extensionCaps.connectionEpoch ?? ''}:${extensionCaps.serverId}:${extensionCaps.bootId}`,
    }
  );
  const saving = stagedSave.saving;
  const groupBinding = useProviderGroupBinding({
    enabled: groupBindingEnabled,
    runtimeMode: extensionCaps.runtimeMode,
    managerServiceBase: extensionCaps.managerServiceBase,
    capabilities: extensionCaps.response,
    connectionEpoch: extensionCaps.connectionEpoch,
    connectionEpochStr: extensionCaps.connectionEpochStr,
    canWrite: canWriteGroupBinding,
    providerKind: 'openai',
    staticId: initialData?.id,
    fallbackName: initialData?.name,
    sessionKey: draftKey,
    preserveDraft:
      stagedSave.lockedState !== null ||
      stagedSave.hasPendingGroupRetry ||
      stagedSave.hasPendingVerification,
  });

  const invalidIndex = editIndex !== null && !initialData;

  const availableModels = useMemo(
    () => form.modelEntries.map((entry) => entry.name.trim()).filter(Boolean),
    [form.modelEntries]
  );

  useEffect(() => {
    acquireDraft(draftKey);
    return () => releaseDraft(draftKey);
  }, [acquireDraft, draftKey, releaseDraft]);

  const handleBack = useCallback(() => {
    const state = location.state as LocationState;
    if (state?.fromAiProviders) {
      navigate(-1);
      return;
    }
    navigate('/ai-providers', { replace: true });
  }, [location.state, navigate]);

  useEffect(() => {
    let cancelled = false;

    providersApi
      .getOpenAIProviders()
      .then((value) => {
        if (cancelled) return;
        const nextProviders = value || [];
        setProviders(nextProviders);
        updateConfigValue('openai-compatibility', nextProviders);
      })
      .catch(async (err: unknown) => {
        if (cancelled) return;
        try {
          const fallback = await fetchConfig('openai-compatibility');
          if (cancelled) return;
          setProviders(Array.isArray(fallback) ? (fallback as OpenAIProviderConfig[]) : []);
        } catch {
          if (cancelled) return;
          const message = getErrorMessage(err) || tRef.current('notification.refresh_failed');
          showNotification(`${tRef.current('notification.load_failed')}: ${message}`, 'error');
        }
      })
      .finally(() => {
        if (cancelled) return;
        setLoadedFetchConfig(() => fetchConfig);
      });

    return () => {
      cancelled = true;
    };
  }, [fetchConfig, showNotification, updateConfigValue]);

  useEffect(() => {
    if (loading) return;
    if (draft?.initialized) return;

    if (initialData) {
      const modelEntries = modelsToEntries(initialData.models);
      const seededForm: OpenAIFormState = {
        name: initialData.name,
        priority: initialData.priority,
        prefix: initialData.prefix ?? '',
        baseUrl: initialData.baseUrl,
        headers: headersToEntries(initialData.headers),
        testModel: initialData.testModel,
        modelEntries,
        apiKeyEntries: initialData.apiKeyEntries?.length
          ? initialData.apiKeyEntries
          : [buildApiKeyEntry()],
        disableCooling: coolingPolicyFromOverride(initialData.disableCooling),
      };

      const available = modelEntries.map((entry) => entry.name.trim()).filter(Boolean);
      const initialTestModel =
        initialData.testModel && available.includes(initialData.testModel)
          ? initialData.testModel
          : available[0] || '';
      const baseline = buildOpenAIBaseline(seededForm, initialTestModel);
      initDraft(draftKey, {
        baseline,
        form: seededForm,
        testModel: initialTestModel,
        testStatus: 'idle',
        testMessage: '',
        keyTestStatuses: [],
      });
    } else {
      const emptyForm = buildEmptyForm();
      initDraft(draftKey, {
        baseline: buildOpenAIBaseline(emptyForm, ''),
        form: emptyForm,
        testModel: '',
        testStatus: 'idle',
        testMessage: '',
        keyTestStatuses: [],
      });
    }
  }, [draft?.initialized, draftKey, initDraft, initialData, loading]);

  useEffect(() => {
    if (loading) return;

    if (availableModels.length === 0) {
      if (testModel) {
        setTestModel('');
        setTestStatus('idle');
        setTestMessage('');
      }
      return;
    }

    if (!testModel || !availableModels.includes(testModel)) {
      setTestModel(availableModels[0]);
      setTestStatus('idle');
      setTestMessage('');
    }
  }, [availableModels, loading, setTestMessage, setTestModel, setTestStatus, testModel]);

  const mergeDiscoveredModels = useCallback(
    (selectedModels: ModelInfo[]) => {
      if (!selectedModels.length) return;

      let addedCount = 0;
      setForm((prev) => {
        const mergedMap = new Map<string, ModelEntry>();
        prev.modelEntries.forEach((entry) => {
          const name = entry.name.trim();
          if (!name) return;
          mergedMap.set(
            name.toLowerCase(),
            cloneModelEntry(entry, {
              name,
              alias: entry.alias?.trim() || '',
            })
          );
        });

        selectedModels.forEach((model) => {
          const name = model.name.trim();
          const key = name.toLowerCase();
          if (!name || mergedMap.has(key)) return;
          mergedMap.set(key, { name, alias: model.alias ?? '' });
          addedCount += 1;
        });

        const mergedEntries = Array.from(mergedMap.values());
        return {
          ...prev,
          modelEntries: mergedEntries.length ? mergedEntries : [{ name: '', alias: '' }],
        };
      });

      if (addedCount > 0) {
        showNotification(
          t('ai_providers.openai_models_fetch_added', { count: addedCount }),
          'success'
        );
      }
    },
    [setForm, showNotification, t]
  );

  const resolvedLoading = loading || !draft?.initialized;
  const baseline = draft?.baseline ?? null;
  const normalizedHeaders = useMemo(() => normalizeHeaderEntries(form.headers), [form.headers]);
  const normalizedModels = useMemo(
    () => normalizeModelEntries(form.modelEntries),
    [form.modelEntries]
  );
  const normalizedApiKeyEntries = useMemo(
    () => normalizeApiKeyEntries(form.apiKeyEntries),
    [form.apiKeyEntries]
  );
  const normalizedPriority = useMemo(() => {
    return form.priority !== undefined && Number.isFinite(form.priority)
      ? Math.trunc(form.priority)
      : null;
  }, [form.priority]);
  const normalizedTestModel = useMemo(() => String(testModel ?? '').trim(), [testModel]);
  const isHeadersDirty = useMemo(() => {
    if (!baseline) return false;
    return !areKeyValueEntriesEqual(baseline.headers, normalizedHeaders);
  }, [baseline, normalizedHeaders]);
  const isModelsDirty = useMemo(() => {
    if (!baseline) return false;
    return !areModelEntriesEqual(baseline.models, normalizedModels);
  }, [baseline, normalizedModels]);
  const isApiKeyEntriesDirty = useMemo(() => {
    if (!baseline) return false;
    return !areNormalizedApiKeyEntriesEqual(baseline.apiKeyEntries, normalizedApiKeyEntries);
  }, [baseline, normalizedApiKeyEntries]);
  const isProviderDirty =
    Boolean(draft?.initialized) &&
    baseline !== null &&
    (baseline.name !== form.name.trim() ||
      baseline.priority !== normalizedPriority ||
      baseline.prefix !== form.prefix.trim() ||
      baseline.baseUrl !== form.baseUrl.trim() ||
      baseline.disableCooling !== form.disableCooling ||
      baseline.testModel !== normalizedTestModel ||
      isHeadersDirty ||
      isApiKeyEntriesDirty ||
      isModelsDirty);
  const isDirty = isProviderDirty || groupBinding.isDirty;
  const isRetryingGroupOnly =
    stagedSave.phase === 'step1_pending_verify' ||
    (stagedSave.hasPendingGroupRetry && !isProviderDirty);
  const editorRootPath = useMemo(() => {
    if (hasIndexParam) {
      return `/ai-providers/openai/${params.index ?? ''}`;
    }
    return '/ai-providers/openai/new';
  }, [hasIndexParam, params.index]);
  const canGuard = !resolvedLoading && !saving && !invalidIndexParam && !invalidIndex;

  const { allowNextNavigation, blocker: unsavedChangesBlocker } = useUnsavedChangesGuard({
    // Registering a blocker at all makes react-router warn on manual
    // address-bar edits, so a clean editor registers none.
    enabled: canGuard && isDirty,
    shouldBlock: ({ nextLocation }) => {
      const nextPath = nextLocation.pathname;
      const isWithinRoot = nextPath === editorRootPath || nextPath.startsWith(`${editorRootPath}/`);
      return isDirty && !isWithinRoot;
    },
    dialog: {
      title: t('common.unsaved_changes_title'),
      message: t('common.unsaved_changes_message'),
      confirmText: t('common.leave'),
      cancelText: t('common.stay'),
      variant: 'danger',
    },
  });

  const handleReloadLatestGroups = useCallback(async () => {
    try {
      await groupBinding.reloadLatestPolicy({
        preserveDraft: true,
        extraIdentities: [
          stagedSave.lockedState?.staticId,
          stagedSave.pendingGroupRetry?.staticId,
          form.name.trim(),
        ],
      });
      stagedSave.clearPendingConflictNotice();
    } catch (err: unknown) {
      showNotification(`${t('notification.refresh_failed')}: ${getErrorMessage(err)}`, 'error');
    }
  }, [form.name, groupBinding, showNotification, stagedSave, t]);

  const handleSave = useCallback(async () => {
    const name = form.name.trim();
    const baseUrl = form.baseUrl.trim();
    if (!isRetryingGroupOnly) {
      const hasInvalidWeight = form.apiKeyEntries.some((entry) =>
        getCredentialWeightError(entry.weight)
      );

      if (!name || !baseUrl) {
        showNotification(t('notification.openai_provider_required'), 'error');
        return;
      }
      if (hasInvalidWeight) return;
      if (hasInvalidThinkingLevels(form.modelEntries)) return;
    }

    try {
      const canCommitGroupBinding = Boolean(
        groupBindingEnabled && canWriteGroupBinding && groupBinding.policy
      );
      const result = await stagedSave.runStagedSave<OpenAIProviderConfig>({
        providerKind: 'openai',
        routeEditIndex: editIndex,
        isProviderDirty,
        canCommitGroupBinding,
        isGroupBindingDirty: groupBinding.isDirty,
        existingStaticId: initialData?.id,
        providerName: name,
        authIndex: initialData?.authIndex,
        groupBinding,
        providerStep: {
          writeProvider: async ({
            effectiveEditIndex: stepEditIndex,
            staticId,
            isLegacyIdentityBackfill,
          }) => {
            const targetProvider = stepEditIndex !== null ? providers[stepEditIndex] : initialData;
            if (isLegacyIdentityBackfill && stepEditIndex !== null && targetProvider) {
              const backfillPayload: OpenAIProviderConfig = {
                ...targetProvider,
                id: staticId,
              };
              await providersApi.updateOpenAIProvider(
                targetProvider.name,
                stepEditIndex,
                backfillPayload
              );
              return;
            }
            const payload: OpenAIProviderConfig = {
              ...(targetProvider?.v8Source ? { v8Source: targetProvider.v8Source } : {}),
              ...(staticId ? { id: staticId } : {}),
              name,
              prefix: form.prefix?.trim() || undefined,
              baseUrl,
              headers: buildHeaderObject(form.headers),
              apiKeyEntries: form.apiKeyEntries
                .filter((entry) => hasOpenAIKeyEntryConfiguration(entry))
                .map((entry) =>
                  preservePersistedOpenAIKeyEntry(entry, {
                    ...(entry.id ? { id: entry.id } : {}),
                    apiKey: entry.apiKey.trim(),
                    weight: normalizeCredentialWeight(entry.weight),
                    proxyUrl: entry.proxyUrl?.trim() || undefined,
                    authIndex: normalizeAuthIndex(entry.authIndex) ?? undefined,
                    headers: entry.headers,
                  })
                ),
            };
            if (form.priority !== undefined && Number.isFinite(form.priority)) {
              payload.priority = Math.trunc(form.priority);
            }
            payload.disableCooling = coolingPolicyToOverride(form.disableCooling);
            if (targetProvider?.disabled !== undefined) {
              payload.disabled = targetProvider.disabled;
            }
            const resolvedTestModel = testModel.trim();
            if (resolvedTestModel) payload.testModel = resolvedTestModel;
            const models = entriesToModels(form.modelEntries);
            if (models.length) payload.models = models;

            if (stepEditIndex !== null) {
              await providersApi.updateOpenAIProvider(
                providers[stepEditIndex].name,
                stepEditIndex,
                payload
              );
            } else {
              await providersApi.createOpenAIProvider(payload);
            }
          },
          onWriteCommitted: () => {
            const committedForm = {
              ...form,
              modelEntries: form.modelEntries.map(toCommittedModelThinkingSnapshot),
            };
            setForm(committedForm);
            setDraftBaseline(draftKey, buildOpenAIBaseline(committedForm, testModel));
          },
          readBackProviders: async () => {
            const list = (await providersApi.getOpenAIProviders()).map(
              toCommittedOpenAIProviderSnapshot
            );
            return { items: list };
          },
          applySyncedList: ({ readBack }) => {
            const syncedProviders = [...readBack.items];
            setProviders(syncedProviders);
            updateConfigValue('openai-compatibility', syncedProviders);
            const committedForm = {
              ...form,
              modelEntries: form.modelEntries.map(toCommittedModelThinkingSnapshot),
            };
            setForm(committedForm);
            setDraftBaseline(draftKey, buildOpenAIBaseline(committedForm, testModel));
          },
          buildNotification: ({ effectiveEditIndex: stepEditIndex }) => ({
            message:
              stepEditIndex !== null
                ? t('notification.openai_provider_updated')
                : t('notification.openai_provider_added'),
            type: 'success',
          }),
        },
      });

      if (result.outcome === 'aborted') {
        return;
      }

      if (result.outcome === 'step1_pending_verify') {
        showNotification(
          formatProviderStep1PendingVerifyNotice(t, result.reason),
          'warning'
        );
        return;
      }

      if (result.outcome === 'step1_saved_group_pending') {
        showNotification(
          formatProviderSavedGroupPendingVerifyNotice(t, result.reason),
          'warning'
        );
        return;
      }

      if (result.outcome === 'step2_failed') {
        showNotification(
          formatProviderSavedGroupBindingFailedNotice(t, result.reason),
          'warning'
        );
        return;
      }

      if (result.outcome === 'completed_group_only') {
        showNotification(
          t('ai_providers.provider_group_binding_updated', {
            defaultValue: '供应商分组绑定已更新',
          }),
          'success'
        );
      } else {
        showNotification(
          result.notification?.message ??
            t('ai_providers.provider_group_binding_updated', {
              defaultValue: '供应商分组绑定已更新',
            }),
          result.notification?.type ?? 'success'
        );
      }
      allowNextNavigation();
      handleBack();
    } catch (err: unknown) {
      showNotification(`${t('notification.update_failed')}: ${getErrorMessage(err)}`, 'error');
    }
  }, [
    allowNextNavigation,
    canWriteGroupBinding,
    draftKey,
    editIndex,
    form,
    groupBinding,
    groupBindingEnabled,
    handleBack,
    initialData,
    isProviderDirty,
    isRetryingGroupOnly,
    providers,
    setDraftBaseline,
    setForm,
    showNotification,
    stagedSave,
    t,
    testModel,
    updateConfigValue,
  ]);

  const pendingRetryNotice = formatPendingStagedSaveNotice(t, stagedSave.pendingGroupRetry);
  const saveButtonLabel = formatStagedSaveButtonLabel(t, stagedSave.phase, isProviderDirty);

  const groupBindingSlot = (
    <ProviderGroupBindingField
      visible={groupBindingEnabled}
      availableGroups={groupBinding.availableGroups}
      selectedGroupIds={groupBinding.selectedGroupIds}
      onChange={groupBinding.setSelectedGroupIds}
      loading={groupBinding.loading}
      disabled={saving || disableControls || !canWriteGroupBinding}
      pendingRetryNotice={pendingRetryNotice}
      isConflict={stagedSave.pendingGroupRetry?.isConflict}
      onRecheckStatus={
        stagedSave.hasPendingVerification ? () => void handleSave() : undefined
      }
      onReloadLatestGroups={
        stagedSave.pendingGroupRetry ? () => void handleReloadLatestGroups() : undefined
      }
      reloading={groupBinding.reloading}
    />
  );

  return (
    <>
      {unsavedChangesBlocker}
      <Outlet
      context={
        {
          hasIndexParam,
          editIndex,
          invalidIndexParam,
          invalidIndex,
          disableControls,
          loading: resolvedLoading,
          saving,
          form,
          setForm,
          testModel,
          setTestModel,
          testStatus,
          setTestStatus,
          testMessage,
          setTestMessage,
          keyTestStatuses,
          setDraftKeyTestStatus: handleSetDraftKeyTestStatus,
          setDraftKeyTestStatuses: handleSetDraftKeyTestStatuses,
          resetDraftKeyTestStatuses: handleResetDraftKeyTestStatuses,
          availableModels,
          handleBack,
          handleSave,
          mergeDiscoveredModels,
          supportsKeyHeaders: extensionCaps.hasKeyHeadersV1,
          supportsSubscriptionSessionHeaders: hasSubscriptionSessionHeadersCapability(
            extensionCaps.capabilities
          ),
          groupBindingSlot,
          pendingGroupRetry: isRetryingGroupOnly,
          saveButtonLabel,
        } satisfies OpenAIEditOutletContext
      }
      />
    </>
  );
}
