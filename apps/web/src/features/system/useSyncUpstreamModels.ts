import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { formatLocalizedText } from '@/i18n/localizedText';
import { isGatewayPendingError, modelsApi } from '@/services/api/models';
import { getUsageServiceErrorCode } from '@/services/api/usageService';
import { useAuthStore, useModelsStore, useNotificationStore } from '@/stores';
import {
  buildModelsConnectionScopeKey,
  type FetchModelsResult,
  type FetchModelsScopeGuard,
} from '@/stores/useModelsStore';
import type { ModelInfo } from '@/utils/models';

type LegacyFetchModelsFn = (
  apiBase: string,
  apiKey?: string,
  forceRefresh?: boolean,
  managementKey?: string,
  guard?: FetchModelsScopeGuard
) => Promise<ModelInfo[]>;

export function getModelsStoreSnapshot() {
  return typeof useModelsStore.getState === 'function' ? useModelsStore.getState() : undefined;
}

export function syncActiveModelsConnectionScope(apiBase?: string, managementKey?: string): number {
  const store = getModelsStoreSnapshot();
  if (store && typeof store.syncConnectionScope === 'function') {
    return store.syncConnectionScope(apiBase, managementKey);
  }
  return store?.connectionEpoch ?? 0;
}

export async function runScopedModelsFetch(
  fallbackFetchModels: LegacyFetchModelsFn,
  apiBase: string,
  apiKey: string | undefined,
  forceRefresh: boolean,
  managementKey: string | undefined,
  guard?: FetchModelsScopeGuard
): Promise<FetchModelsResult> {
  const store = getModelsStoreSnapshot();
  if (store && typeof store.fetchModelsWithResult === 'function') {
    return store.fetchModelsWithResult(apiBase, apiKey, forceRefresh, managementKey, guard);
  }
  try {
    const models = await fallbackFetchModels(
      apiBase,
      apiKey,
      forceRefresh,
      managementKey,
      guard
    );
    return { status: 'ok', models: Array.isArray(models) ? models : [] };
  } catch (error: unknown) {
    return { status: 'error', error };
  }
}

export interface UseSyncUpstreamModelsOptions {
  apiBase: string;
  connectionStatus: string;
  managementKey: string;
  /**
   * Management key identifying the active auth scope in useModelsStore.
   * Defaults to `managementKey` when omitted (e.g. SystemPage).
   */
  scopeManagementKey?: string;
  reloadModels: (guard: FetchModelsScopeGuard) => Promise<FetchModelsResult>;
  onSyncSucceeded?: (models: ModelInfo[]) => void;
  onReadbackFailed?: () => void;
  notifyWhenDisconnected?: boolean;
}

export interface UseSyncUpstreamModelsResult {
  modelsSyncing: boolean;
  syncReadbackFailed: boolean;
  clearSyncReadbackFailed: () => void;
  syncUpstreamModels: () => Promise<void>;
  retryReloadModels: () => Promise<void>;
}

/**
 * Coordinates upstream model refresh (`POST /v8/management/models/refresh`) and
 * model-list read-back across SystemPage and RuntimeStatusPage.
 *
 * Captures monotonic connectionEpoch, scope signature, and mount state before
 * every awaited boundary so late responses after connection switches (including
 * A -> B and A -> B -> A) never trigger reads, mutate state, or emit stale toasts.
 */
export function useSyncUpstreamModels({
  apiBase,
  connectionStatus,
  managementKey,
  scopeManagementKey,
  reloadModels,
  onSyncSucceeded,
  onReadbackFailed,
  notifyWhenDisconnected = false,
}: UseSyncUpstreamModelsOptions): UseSyncUpstreamModelsResult {
  const { t } = useTranslation();
  const showNotification = useNotificationStore((state) => state.showNotification);

  const [modelsSyncing, setModelsSyncing] = useState(false);
  const [syncReadbackFailed, setSyncReadbackFailed] = useState(false);

  const mountedRef = useRef(true);
  const syncGenerationRef = useRef(0);
  const syncInFlightRef = useRef(false);

  const resolvedScopeManagementKey = scopeManagementKey ?? managementKey;
  const currentScopeKey = buildModelsConnectionScopeKey(apiBase, resolvedScopeManagementKey);
  const previousScopeRef = useRef(currentScopeKey);

  // Sync store connection scope immediately when auth scope changes or disconnects.
  useEffect(() => {
    const scopeChanged = previousScopeRef.current !== currentScopeKey;
    previousScopeRef.current = currentScopeKey;
    if (connectionStatus === 'connected' && apiBase) {
      syncActiveModelsConnectionScope(apiBase, resolvedScopeManagementKey);
    } else if (scopeChanged) {
      getModelsStoreSnapshot()?.advanceConnectionEpoch?.();
    }
    if (scopeChanged || connectionStatus !== 'connected') {
      syncGenerationRef.current += 1;
      syncInFlightRef.current = false;
      setModelsSyncing(false);
      setSyncReadbackFailed(false);
    }
  }, [apiBase, connectionStatus, currentScopeKey, resolvedScopeManagementKey]);

  // Subscribe directly to useAuthStore so even synchronous A -> B -> A switches
  // without intermediate renders advance the monotonic connection epoch and
  // invalidate any in-flight sync closures.
  useEffect(() => {
    if (typeof useAuthStore.subscribe !== 'function') {
      return undefined;
    }
    return useAuthStore.subscribe((next, prev) => {
      const prevScope = buildModelsConnectionScopeKey(prev.apiBase, prev.managementKey);
      const nextScope = buildModelsConnectionScopeKey(next.apiBase, next.managementKey);
      const disconnected =
        prev.connectionStatus === 'connected' && next.connectionStatus !== 'connected';
      if (prevScope !== nextScope || disconnected) {
        syncGenerationRef.current += 1;
        syncInFlightRef.current = false;
        if (next.connectionStatus === 'connected' && next.apiBase) {
          syncActiveModelsConnectionScope(next.apiBase, next.managementKey);
        } else {
          getModelsStoreSnapshot()?.advanceConnectionEpoch?.();
        }
        if (mountedRef.current) {
          setModelsSyncing(false);
          setSyncReadbackFailed(false);
        }
      }
    });
  }, []);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      syncGenerationRef.current += 1;
      syncInFlightRef.current = false;
    };
  }, []);

  const clearSyncReadbackFailed = useCallback(() => {
    setSyncReadbackFailed(false);
  }, []);

  const captureCurrentGuard = useCallback(() => {
    const liveAuth =
      typeof useAuthStore.getState === 'function' ? useAuthStore.getState() : undefined;
    const activeConnectionStatus = liveAuth?.connectionStatus ?? connectionStatus;
    const activeApiBase = liveAuth?.apiBase ?? apiBase;
    const activeAuthManagementKey = liveAuth?.managementKey ?? resolvedScopeManagementKey;
    const activeCredential = managementKey || activeAuthManagementKey;
    const effectiveScopeManagementKey = activeAuthManagementKey || activeCredential;
    const startedEpoch = syncActiveModelsConnectionScope(
      activeApiBase,
      effectiveScopeManagementKey
    );
    const startedScopeKey = buildModelsConnectionScopeKey(
      activeApiBase,
      effectiveScopeManagementKey
    );
    const startedAuthScopeKey = buildModelsConnectionScopeKey(
      activeApiBase,
      activeAuthManagementKey
    );

    return {
      activeConnectionStatus,
      activeApiBase,
      activeCredential,
      startedEpoch,
      startedScopeKey,
      startedAuthScopeKey,
    };
  }, [apiBase, connectionStatus, managementKey, resolvedScopeManagementKey]);

  const isOperationStillCurrent = useCallback(
    (startedGeneration: number, startedEpoch: number, startedAuthScopeKey: string): boolean => {
      if (!mountedRef.current) return false;
      if (syncGenerationRef.current !== startedGeneration) return false;
      const modelsStore = getModelsStoreSnapshot();
      if (modelsStore && modelsStore.connectionEpoch !== startedEpoch) {
        return false;
      }
      const liveAuth =
        typeof useAuthStore.getState === 'function' ? useAuthStore.getState() : undefined;
      if (liveAuth) {
        if (liveAuth.connectionStatus !== 'connected') return false;
        const liveAuthScope = buildModelsConnectionScopeKey(
          liveAuth.apiBase,
          liveAuth.managementKey
        );
        if (liveAuthScope !== startedAuthScopeKey) return false;
      }
      return true;
    },
    []
  );

  const syncUpstreamModels = useCallback(async () => {
    const captured = captureCurrentGuard();
    if (
      captured.activeConnectionStatus !== 'connected' ||
      !captured.activeApiBase ||
      !captured.activeCredential ||
      syncInFlightRef.current
    ) {
      if (notifyWhenDisconnected && !syncInFlightRef.current) {
        showNotification(t('notification.connection_required'), 'warning');
      }
      return;
    }

    const startedGeneration = ++syncGenerationRef.current;
    syncInFlightRef.current = true;
    setModelsSyncing(true);
    setSyncReadbackFailed(false);

    try {
      await modelsApi.refreshUpstreamModels(captured.activeApiBase, captured.activeCredential);

      if (
        !isOperationStillCurrent(
          startedGeneration,
          captured.startedEpoch,
          captured.startedAuthScopeKey
        )
      ) {
        return;
      }

      const readback = await reloadModels({
        expectedConnectionEpoch: captured.startedEpoch,
        expectedScopeKey: captured.startedScopeKey,
      });

      if (
        !isOperationStillCurrent(
          startedGeneration,
          captured.startedEpoch,
          captured.startedAuthScopeKey
        ) ||
        readback.status === 'stale_aborted'
      ) {
        return;
      }

      if (readback.status === 'ok') {
        setSyncReadbackFailed(false);
        onSyncSucceeded?.(readback.models);
        showNotification(
          t('system_info.models_sync_upstream_success', {
            count: readback.models.length,
          }),
          'success'
        );
        return;
      }

      setSyncReadbackFailed(true);
      onReadbackFailed?.();
      showNotification(
        t('system_info.models_sync_upstream_readback_failed', {
          defaultValue: 'Upstream models refreshed, but reloading the model list failed.',
        }),
        'warning'
      );
    } catch (err: unknown) {
      if (
        !isOperationStillCurrent(
          startedGeneration,
          captured.startedEpoch,
          captured.startedAuthScopeKey
        )
      ) {
        return;
      }
      const status =
        err && typeof err === 'object'
          ? ((err as { status?: number; response?: { status?: number } }).response?.status ??
            (err as { status?: number }).status)
          : undefined;
      if (status === 404 || status === 405) {
        showNotification(t('system_info.models_sync_upstream_unsupported'), 'warning');
      } else if (isGatewayPendingError(err) || status === 503) {
        showNotification(t('system_info.models_gateway_pending'), 'warning');
      } else {
        const code = getUsageServiceErrorCode(err);
        const detail = code
          ? formatLocalizedText(
              {
                key: `usage_service_errors.${code}`,
                fallbackKey: 'usage_service_errors.request_failed',
              },
              t
            )
          : err instanceof Error
            ? err.message
            : String(err);
        showNotification(
          t('system_info.models_sync_upstream_failed', { error: detail }),
          'error'
        );
      }
    } finally {
      if (mountedRef.current && syncGenerationRef.current === startedGeneration) {
        syncInFlightRef.current = false;
        setModelsSyncing(false);
      }
    }
  }, [
    captureCurrentGuard,
    isOperationStillCurrent,
    notifyWhenDisconnected,
    onReadbackFailed,
    onSyncSucceeded,
    reloadModels,
    showNotification,
    t,
  ]);

  const retryReloadModels = useCallback(async () => {
    const captured = captureCurrentGuard();
    if (
      captured.activeConnectionStatus !== 'connected' ||
      !captured.activeApiBase ||
      syncInFlightRef.current
    ) {
      return;
    }

    const startedGeneration = ++syncGenerationRef.current;
    const readback = await reloadModels({
      expectedConnectionEpoch: captured.startedEpoch,
      expectedScopeKey: captured.startedScopeKey,
    });

    if (
      !isOperationStillCurrent(
        startedGeneration,
        captured.startedEpoch,
        captured.startedAuthScopeKey
      ) ||
      readback.status === 'stale_aborted'
    ) {
      return;
    }

    if (readback.status === 'ok') {
      setSyncReadbackFailed(false);
      onSyncSucceeded?.(readback.models);
      showNotification(
        t('system_info.models_sync_upstream_success', {
          count: readback.models.length,
        }),
        'success'
      );
      return;
    }

    setSyncReadbackFailed(true);
    onReadbackFailed?.();
    showNotification(
      t('system_info.models_sync_upstream_readback_failed', {
        defaultValue: 'Upstream models refreshed, but reloading the model list failed.',
      }),
      'warning'
    );
  }, [
    captureCurrentGuard,
    isOperationStillCurrent,
    onReadbackFailed,
    onSyncSucceeded,
    reloadModels,
    showNotification,
    t,
  ]);

  return {
    modelsSyncing,
    syncReadbackFailed,
    clearSyncReadbackFailed,
    syncUpstreamModels,
    retryReloadModels,
  };
}
