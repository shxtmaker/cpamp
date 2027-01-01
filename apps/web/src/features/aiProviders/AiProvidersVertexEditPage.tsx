import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useLocation, useNavigate, useParams } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { Card } from '@/components/ui/Card';
import { Button } from '@/components/ui/Button';
import { Input } from '@/components/ui/Input';
import { HeaderInputList } from '@/components/ui/HeaderInputList';
import { ModelInputList } from '@/components/ui/ModelInputList';
import { entriesToModels, modelsToEntries } from '@/components/ui/modelInputListUtils';
import { hasOpenDrawer, hasOpenModal } from '@/components/ui/overlayEscapeStack';
import { useEdgeSwipeBack } from '@/hooks/useEdgeSwipeBack';
import { useUnsavedChangesGuard } from '@/hooks/useUnsavedChangesGuard';
import { SecondaryScreenShell } from '@/components/common/SecondaryScreenShell';
import { usePageTransitionLayer } from '@/components/common/PageTransitionLayer';
import { providersApi } from '@/services/api';
import { useAuthStore, useConfigStore, useNotificationStore } from '@/stores';
import {
  coolingPolicyFromOverride,
  coolingPolicyToOverride,
  type ProviderKeyConfig,
} from '@/types';
import { excludedModelsToText, parseExcludedModels } from '@/components/providers/utils';
import { buildHeaderObject, headersToEntries, normalizeHeaderEntries } from '@/utils/headers';
import { normalizeAuthIndex } from '@/utils/authIndex';
import {
  areKeyValueEntriesEqual,
  areModelEntriesEqual,
  areStringArraysEqual,
} from '@/utils/compare';
import {
  CoolingPolicySelect,
  CredentialWeightInput,
  type VertexFormState,
} from '@/components/providers';
import {
  getCredentialWeightComparisonValue,
  getCredentialWeightError,
  normalizeCredentialWeight,
} from '@/utils/credentialWeight';
import { parseProviderIndexParam } from '@/features/aiProviders/model/routeParams';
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
import layoutStyles from './AiProvidersEditLayout.module.scss';
import styles from './AiProvidersPage.module.scss';

type LocationState = { fromAiProviders?: boolean } | null;

const buildEmptyForm = (): VertexFormState => ({
  name: '',
  apiKey: '',
  weight: undefined,
  prefix: '',
  baseUrl: '',
  proxyUrl: '',
  headers: [],
  models: [],
  excludedModels: [],
  modelEntries: [{ name: '', alias: '' }],
  excludedText: '',
  disableCooling: 'inherit',
});

const normalizeModelEntries = (entries: Array<{ name: string; alias: string }>) =>
  (entries ?? []).reduce<Array<{ name: string; alias: string }>>((acc, entry) => {
    const name = String(entry?.name ?? '').trim();
    const alias = String(entry?.alias ?? '').trim();
    if (!name && !alias) return acc;
    acc.push({ name, alias });
    return acc;
  }, []);

type VertexFormBaseline = {
  name: string;
  apiKey: string;
  authIndex: string;
  priority: number | null;
  weight: number | null;
  prefix: string;
  baseUrl: string;
  proxyUrl: string;
  disableCooling: VertexFormState['disableCooling'];
  headers: ReturnType<typeof normalizeHeaderEntries>;
  models: ReturnType<typeof normalizeModelEntries>;
  excludedModels: string[];
};

const buildVertexBaseline = (form: VertexFormState): VertexFormBaseline => ({
  name: String(form.name ?? '').trim(),
  apiKey: String(form.apiKey ?? '').trim(),
  authIndex: normalizeAuthIndex(form.authIndex) ?? '',
  priority:
    form.priority !== undefined && Number.isFinite(form.priority)
      ? Math.trunc(form.priority)
      : null,
  weight: normalizeCredentialWeight(form.weight) ?? null,
  prefix: String(form.prefix ?? '').trim(),
  baseUrl: String(form.baseUrl ?? '').trim(),
  proxyUrl: String(form.proxyUrl ?? '').trim(),
  disableCooling: form.disableCooling,
  headers: normalizeHeaderEntries(form.headers),
  models: normalizeModelEntries(form.modelEntries),
  excludedModels: parseExcludedModels(form.excludedText ?? ''),
});

export function AiProvidersVertexEditPage() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const location = useLocation();
  const params = useParams<{ index?: string }>();

  const { showNotification } = useNotificationStore();
  const connectionStatus = useAuthStore((state) => state.connectionStatus);
  const disableControls = connectionStatus !== 'connected';

  const config = useConfigStore((state) => state.config);
  const fetchConfig = useConfigStore((state) => state.fetchConfig);
  const updateConfigValue = useConfigStore((state) => state.updateConfigValue);
  const clearCache = useConfigStore((state) => state.clearCache);
  const tRef = useRef(t);
  useEffect(() => {
    tRef.current = t;
  }, [t]);

  const [configs, setConfigs] = useState<ProviderKeyConfig[]>(() => config?.vertexApiKeys ?? []);
  const [loadedFetchConfig, setLoadedFetchConfig] = useState<typeof fetchConfig | null>(null);
  const loading = loadedFetchConfig !== fetchConfig;
  const [error, setError] = useState('');
  const [form, setForm] = useState<VertexFormState>(() => buildEmptyForm());
  const [baseline, setBaseline] = useState(() => buildVertexBaseline(buildEmptyForm()));

  const hasIndexParam = typeof params.index === 'string';
  const editIndex = useMemo(() => parseProviderIndexParam(params.index), [params.index]);
  const invalidIndexParam = hasIndexParam && editIndex === null;
  const sessionKey = hasIndexParam ? `vertex:${params.index ?? ''}` : 'vertex:new';
  const [initializedSessionKey, setInitializedSessionKey] = useState<string | null>(null);

  const initialData = useMemo(() => {
    if (editIndex === null) return undefined;
    return configs[editIndex];
  }, [configs, editIndex]);

  const extensionCaps = useExtensionCapabilities();
  const groupBindingEnabled = extensionCaps.hasGroupRoutingV1 && !extensionCaps.trialHold;
  const canWriteGroupBinding = extensionCaps.canWriteGroupPolicy;
  const stagedSave = useStagedProviderSave(
    `${sessionKey}\u001f${extensionCaps.runtimeMode}\u001f${extensionCaps.managerServiceBase}`,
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
    providerKind: 'vertex',
    staticId: initialData?.id,
    fallbackName: initialData?.name,
    sessionKey,
    preserveDraft:
      stagedSave.lockedState !== null ||
      stagedSave.hasPendingGroupRetry ||
      stagedSave.hasPendingVerification,
  });

  const invalidIndex = editIndex !== null && !initialData;

  const title =
    editIndex !== null
      ? t('ai_providers.vertex_edit_modal_title')
      : t('ai_providers.vertex_add_modal_title');

  const handleBack = useCallback(() => {
    const state = location.state as LocationState;
    if (state?.fromAiProviders) {
      navigate(-1);
      return;
    }
    navigate('/ai-providers', { replace: true });
  }, [location.state, navigate]);

  const pageTransitionLayer = usePageTransitionLayer();
  const isCurrentLayer = pageTransitionLayer ? pageTransitionLayer.isCurrentLayer : true;
  const swipeRef = useEdgeSwipeBack({ onBack: handleBack });

  useEffect(() => {
    const handleKeyDown = (event: KeyboardEvent) => {
      if (
        !isCurrentLayer ||
        event.key !== 'Escape' ||
        event.defaultPrevented ||
        hasOpenModal() ||
        hasOpenDrawer()
      ) {
        return;
      }
      event.preventDefault();
      handleBack();
    };
    window.addEventListener('keydown', handleKeyDown);
    return () => window.removeEventListener('keydown', handleKeyDown);
  }, [handleBack, isCurrentLayer]);

  useEffect(() => {
    let cancelled = false;

    Promise.all([fetchConfig('vertex-api-key'), providersApi.getVertexConfigs()])
      .then(([configResult, vertexResult]) => {
        if (cancelled) return;

        const list = Array.isArray(vertexResult)
          ? (vertexResult as ProviderKeyConfig[])
          : Array.isArray(configResult)
            ? (configResult as ProviderKeyConfig[])
            : [];
        setConfigs(list);
        setError('');
        updateConfigValue('vertex-api-key', list);
        clearCache('vertex-api-key');
      })
      .catch((err: unknown) => {
        if (cancelled) return;
        const message = err instanceof Error ? err.message : '';
        setError(message || tRef.current('notification.refresh_failed'));
      })
      .finally(() => {
        if (cancelled) return;
        setLoadedFetchConfig(() => fetchConfig);
      });

    return () => {
      cancelled = true;
    };
  }, [clearCache, fetchConfig, updateConfigValue]);

  if (!loading && initializedSessionKey !== sessionKey) {
    setInitializedSessionKey(sessionKey);
    if (initialData) {
      const nextForm: VertexFormState = {
        ...initialData,
        name: initialData.name ?? '',
        disableCooling: coolingPolicyFromOverride(initialData.disableCooling),
        headers: headersToEntries(initialData.headers),
        modelEntries: modelsToEntries(initialData.models),
        excludedText: excludedModelsToText(initialData.excludedModels),
      };
      setForm(nextForm);
      setBaseline(buildVertexBaseline(nextForm));
    } else {
      const nextForm = buildEmptyForm();
      setForm(nextForm);
      setBaseline(buildVertexBaseline(nextForm));
    }
  }

  const normalizedHeaders = useMemo(() => normalizeHeaderEntries(form.headers), [form.headers]);
  const normalizedModels = useMemo(
    () => normalizeModelEntries(form.modelEntries),
    [form.modelEntries]
  );
  const normalizedExcludedModels = useMemo(
    () => parseExcludedModels(form.excludedText ?? ''),
    [form.excludedText]
  );
  const normalizedPriority = useMemo(() => {
    return form.priority !== undefined && Number.isFinite(form.priority)
      ? Math.trunc(form.priority)
      : null;
  }, [form.priority]);
  const comparableWeight = getCredentialWeightComparisonValue(form.weight);
  const isHeadersDirty = useMemo(
    () => !areKeyValueEntriesEqual(baseline.headers, normalizedHeaders),
    [baseline.headers, normalizedHeaders]
  );
  const isModelsDirty = useMemo(
    () => !areModelEntriesEqual(baseline.models, normalizedModels),
    [baseline.models, normalizedModels]
  );
  const isExcludedModelsDirty = useMemo(
    () => !areStringArraysEqual(baseline.excludedModels, normalizedExcludedModels),
    [baseline.excludedModels, normalizedExcludedModels]
  );
  const isProviderDirty =
    baseline.name !== String(form.name ?? '').trim() ||
    baseline.apiKey !== form.apiKey.trim() ||
    baseline.authIndex !== (normalizeAuthIndex(form.authIndex) ?? '') ||
    baseline.priority !== normalizedPriority ||
    baseline.weight !== comparableWeight ||
    baseline.prefix !== String(form.prefix ?? '').trim() ||
    baseline.baseUrl !== String(form.baseUrl ?? '').trim() ||
    baseline.proxyUrl !== String(form.proxyUrl ?? '').trim() ||
    baseline.disableCooling !== form.disableCooling ||
    isHeadersDirty ||
    isModelsDirty ||
    isExcludedModelsDirty;
  const isDirty = isProviderDirty || groupBinding.isDirty;
  const isRetryingGroupOnly =
    stagedSave.phase === 'step1_pending_verify' ||
    (stagedSave.hasPendingGroupRetry && !isProviderDirty);
  const canSave =
    !disableControls &&
    !saving &&
    !loading &&
    !invalidIndexParam &&
    !invalidIndex &&
    (isRetryingGroupOnly || !getCredentialWeightError(form.weight));
  const canGuard = !loading && !saving && !invalidIndexParam && !invalidIndex;

  const { allowNextNavigation, blocker: unsavedChangesBlocker } = useUnsavedChangesGuard({
    // Registering a blocker at all makes react-router warn on manual
    // address-bar edits, so a clean editor registers none.
    enabled: canGuard && isDirty,
    shouldBlock: ({ currentLocation, nextLocation }) =>
      isDirty && currentLocation.pathname !== nextLocation.pathname,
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
          form.name?.trim(),
        ],
      });
      stagedSave.clearPendingConflictNotice();
      setError('');
    } catch (err: unknown) {
      const message = err instanceof Error ? err.message : '';
      showNotification(`${t('notification.refresh_failed')}: ${message}`, 'error');
    }
  }, [form.name, groupBinding, showNotification, stagedSave, t]);

  const handleSave = useCallback(async () => {
    if (!canSave) return;

    const trimmedBaseUrl = (form.baseUrl ?? '').trim();
    const baseUrl = trimmedBaseUrl || undefined;

    setError('');
    try {
      const canCommitGroupBinding = Boolean(
        groupBindingEnabled && canWriteGroupBinding && groupBinding.policy
      );
      const result = await stagedSave.runStagedSave<ProviderKeyConfig>({
        providerKind: 'vertex',
        routeEditIndex: editIndex,
        isProviderDirty,
        canCommitGroupBinding,
        isGroupBindingDirty: groupBinding.isDirty,
        existingStaticId: initialData?.id,
        providerName: form.name?.trim() || undefined,
        authIndex: normalizeAuthIndex(form.authIndex) ?? initialData?.authIndex,
        groupBinding,
        providerStep: {
          writeProvider: async ({
            effectiveEditIndex: stepEditIndex,
            staticId,
            isLegacyIdentityBackfill,
          }) => {
            const existingConfig = stepEditIndex !== null ? configs[stepEditIndex] : undefined;
            if (isLegacyIdentityBackfill && stepEditIndex !== null && existingConfig) {
              const backfillPayload: ProviderKeyConfig = {
                ...existingConfig,
                id: staticId,
              };
              await providersApi.updateVertexConfig(existingConfig, backfillPayload);
              return;
            }
            const v8Source = form.v8Source ?? existingConfig?.v8Source;
            const payload: ProviderKeyConfig = {
              ...(v8Source ? { v8Source } : {}),
              ...(staticId ? { id: staticId } : {}),
              name: form.name?.trim() || undefined,
              apiKey: form.apiKey.trim(),
              priority:
                form.priority !== undefined && Number.isFinite(form.priority)
                  ? Math.trunc(form.priority)
                  : undefined,
              weight: normalizeCredentialWeight(form.weight),
              prefix: form.prefix?.trim() || undefined,
              baseUrl,
              proxyUrl: form.proxyUrl?.trim() || undefined,
              headers: buildHeaderObject(form.headers),
              models: entriesToModels(form.modelEntries),
              authIndex: normalizeAuthIndex(form.authIndex) ?? undefined,
              excludedModels: parseExcludedModels(form.excludedText),
              disableCooling: coolingPolicyToOverride(form.disableCooling),
            };

            if (stepEditIndex !== null) {
              await providersApi.updateVertexConfig(configs[stepEditIndex], payload);
            } else {
              await providersApi.createVertexConfig(payload);
            }
          },
          onWriteCommitted: () => {
            setBaseline(buildVertexBaseline(form));
          },
          readBackProviders: async () => {
            const list = await providersApi.getVertexConfigs();
            return { items: list };
          },
          applySyncedList: ({ readBack }) => {
            const syncedList = [...readBack.items];
            setConfigs(syncedList);
            updateConfigValue('vertex-api-key', syncedList);
            clearCache('vertex-api-key');
            setBaseline(buildVertexBaseline(form));
          },
          onReadBackUnavailable: () => {
            clearCache('vertex-api-key');
          },
          buildNotification: ({ effectiveEditIndex: stepEditIndex }) => ({
            message:
              stepEditIndex !== null
                ? t('notification.vertex_config_updated')
                : t('notification.vertex_config_added'),
            type: 'success',
          }),
        },
      });

      if (result.outcome === 'aborted') {
        return;
      }

      if (result.outcome === 'step1_pending_verify') {
        const notice = formatProviderStep1PendingVerifyNotice(t, result.reason);
        setError(notice);
        showNotification(notice, 'warning');
        return;
      }

      if (result.outcome === 'step1_saved_group_pending') {
        const notice = formatProviderSavedGroupPendingVerifyNotice(t, result.reason);
        setError(notice);
        showNotification(notice, 'warning');
        return;
      }

      if (result.outcome === 'step2_failed') {
        const notice = formatProviderSavedGroupBindingFailedNotice(t, result.reason);
        setError(notice);
        showNotification(notice, 'warning');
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
      const message = err instanceof Error ? err.message : '';
      setError(message);
      showNotification(`${t('notification.update_failed')}: ${message}`, 'error');
    }
  }, [
    allowNextNavigation,
    canSave,
    canWriteGroupBinding,
    clearCache,
    configs,
    editIndex,
    form,
    groupBinding,
    groupBindingEnabled,
    handleBack,
    initialData,
    isProviderDirty,
    showNotification,
    stagedSave,
    t,
    updateConfigValue,
  ]);

  const pendingRetryNotice = formatPendingStagedSaveNotice(t, stagedSave.pendingGroupRetry);
  const saveButtonLabel = formatStagedSaveButtonLabel(t, stagedSave.phase, isProviderDirty);

  return (
    <>
      {unsavedChangesBlocker}
      <SecondaryScreenShell
      ref={swipeRef}
      contentClassName={layoutStyles.content}
      title={title}
      onBack={handleBack}
      backLabel={t('common.back')}
      backAriaLabel={t('common.back')}
      hideTopBarBackButton
      hideTopBarRightAction
      floatingAction={
        <div className={layoutStyles.floatingActions}>
          <Button
            variant="secondary"
            size="sm"
            onClick={handleBack}
            className={layoutStyles.floatingBackButton}
          >
            {t('common.back')}
          </Button>
          <Button
            size="sm"
            onClick={handleSave}
            loading={saving}
            disabled={!canSave}
            className={layoutStyles.floatingSaveButton}
          >
            {saveButtonLabel}
          </Button>
        </div>
      }
      isLoading={loading}
      loadingLabel={t('common.loading')}
    >
      <Card>
        {error && <div className="error-box">{error}</div>}
        {invalidIndexParam || invalidIndex ? (
          <div className="hint">{t('common.invalid_provider_index')}</div>
        ) : (
          <div className={styles.providerEditForm}>
            <Input
              label={t('ai_providers.name_label', { defaultValue: '名称 / 别名' })}
              placeholder={t('ai_providers.name_placeholder_optional', {
                defaultValue: '可选，如主力池（留空自动生成）',
              })}
              value={form.name ?? ''}
              onChange={(e) => setForm((prev) => ({ ...prev, name: e.target.value }))}
              disabled={disableControls || saving}
            />
            <Input
              label={t('ai_providers.vertex_add_modal_key_label')}
              placeholder={t('ai_providers.vertex_add_modal_key_placeholder')}
              value={form.apiKey}
              onChange={(e) => setForm((prev) => ({ ...prev, apiKey: e.target.value }))}
              disabled={disableControls || saving}
            />
            <Input
              label={t('ai_providers.prefix_label')}
              placeholder={t('ai_providers.prefix_placeholder')}
              value={form.prefix ?? ''}
              onChange={(e) => setForm((prev) => ({ ...prev, prefix: e.target.value }))}
              hint={t('ai_providers.prefix_hint')}
              disabled={disableControls || saving}
            />
            <CredentialWeightInput
              value={form.weight}
              onChange={(weight) => setForm((prev) => ({ ...prev, weight }))}
              disabled={disableControls || saving}
            />
            <Input
              label={t('ai_providers.vertex_add_modal_url_label')}
              placeholder={t('ai_providers.vertex_add_modal_url_placeholder')}
              value={form.baseUrl ?? ''}
              onChange={(e) => setForm((prev) => ({ ...prev, baseUrl: e.target.value }))}
              disabled={disableControls || saving}
            />
            <Input
              label={t('ai_providers.vertex_add_modal_proxy_label')}
              placeholder={t('ai_providers.vertex_add_modal_proxy_placeholder')}
              value={form.proxyUrl ?? ''}
              onChange={(e) => setForm((prev) => ({ ...prev, proxyUrl: e.target.value }))}
              hint={t('ai_providers.model_discovery_proxy_version_hint')}
              disabled={disableControls || saving}
            />
            <HeaderInputList
              entries={form.headers}
              onChange={(entries) => setForm((prev) => ({ ...prev, headers: entries }))}
              addLabel={t('common.custom_headers_add')}
              keyPlaceholder={t('common.custom_headers_key_placeholder')}
              valuePlaceholder={t('common.custom_headers_value_placeholder')}
              removeButtonTitle={t('common.delete')}
              removeButtonAriaLabel={t('common.delete')}
              disabled={disableControls || saving}
            />
            <CoolingPolicySelect
              value={form.disableCooling}
              onChange={(value) => setForm((prev) => ({ ...prev, disableCooling: value }))}
              disabled={disableControls || saving}
              id="vertex-page-cooling-policy"
              legacyProviderSupported={false}
            />
            <div className="form-group">
              <label>{t('ai_providers.vertex_models_label')}</label>
              <ModelInputList
                entries={form.modelEntries}
                onChange={(entries) => setForm((prev) => ({ ...prev, modelEntries: entries }))}
                addLabel={t('ai_providers.vertex_models_add_btn')}
                namePlaceholder={t('common.model_name_placeholder')}
                aliasPlaceholder={t('common.model_alias_placeholder')}
                removeButtonTitle={t('common.delete')}
                removeButtonAriaLabel={t('common.delete')}
                disabled={disableControls || saving}
              />
            </div>
            <div className="form-group">
              <label>{t('ai_providers.excluded_models_label')}</label>
              <textarea
                className="input"
                placeholder={t('ai_providers.excluded_models_placeholder')}
                value={form.excludedText}
                onChange={(e) => setForm((prev) => ({ ...prev, excludedText: e.target.value }))}
                rows={4}
                disabled={disableControls || saving}
              />
              <div className="hint">{t('ai_providers.excluded_models_hint')}</div>
            </div>
            <ProviderGroupBindingField
              visible={groupBindingEnabled}
              availableGroups={groupBinding.availableGroups}
              selectedGroupIds={groupBinding.selectedGroupIds}
              onChange={groupBinding.setSelectedGroupIds}
              loading={groupBinding.loading}
              disabled={disableControls || saving || !canWriteGroupBinding}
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
          </div>
        )}
      </Card>
      </SecondaryScreenShell>
    </>
  );
}
