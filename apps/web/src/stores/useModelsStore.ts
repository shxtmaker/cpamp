/**
 * Model list state store with scoped caching and monotonic connection epochs.
 */

import { create } from 'zustand';
import { modelsApi } from '@/services/api/models';
import { CACHE_EXPIRY_MS } from '@/utils/constants';
import type { ModelInfo } from '@/utils/models';

interface ModelsCache {
  data: ModelInfo[];
  timestamp: number;
  apiBase: string;
  apiKey: string;
  managementKey: string;
}

export type FetchModelsResult =
  | { status: 'ok'; models: ModelInfo[] }
  | { status: 'stale_aborted' }
  | { status: 'error'; error: unknown };

export interface FetchModelsScopeGuard {
  expectedConnectionEpoch?: number;
  expectedScopeKey?: string;
}

export function buildModelsConnectionScopeKey(
  apiBase?: string,
  managementKey?: string
): string {
  const normalizedBase = String(apiBase ?? '').trim();
  const normalizedManagementKey = String(managementKey ?? '').trim();
  return `${normalizedBase}\u0000${normalizedManagementKey}`;
}

interface ModelsState {
  models: ModelInfo[];
  loading: boolean;
  error: string | null;
  cache: ModelsCache | null;
  connectionEpoch: number;
  activeConnectionScopeKey: string | null;

  fetchModels: (
    apiBase: string,
    apiKey?: string,
    forceRefresh?: boolean,
    managementKey?: string,
    guard?: FetchModelsScopeGuard
  ) => Promise<ModelInfo[]>;
  fetchModelsWithResult: (
    apiBase: string,
    apiKey?: string,
    forceRefresh?: boolean,
    managementKey?: string,
    guard?: FetchModelsScopeGuard
  ) => Promise<FetchModelsResult>;
  syncConnectionScope: (apiBase?: string, managementKey?: string) => number;
  advanceConnectionEpoch: () => number;
  clearCache: () => void;
  isCacheValid: (apiBase: string, apiKey?: string, managementKey?: string) => boolean;
}

let requestGeneration = 0;

export const useModelsStore = create<ModelsState>((set, get) => ({
  models: [],
  loading: false,
  error: null,
  cache: null,
  connectionEpoch: 0,
  activeConnectionScopeKey: null,

  syncConnectionScope: (apiBase, managementKey) => {
    const nextScopeKey = buildModelsConnectionScopeKey(apiBase, managementKey);
    const { activeConnectionScopeKey, connectionEpoch } = get();
    if (activeConnectionScopeKey === nextScopeKey) {
      return connectionEpoch;
    }
    const nextEpoch = connectionEpoch + 1;
    requestGeneration += 1;
    set({
      connectionEpoch: nextEpoch,
      activeConnectionScopeKey: nextScopeKey,
      models: [],
      cache: null,
      loading: false,
      error: null,
    });
    return nextEpoch;
  },

  advanceConnectionEpoch: () => {
    requestGeneration += 1;
    let nextEpoch = 0;
    set((state) => {
      nextEpoch = state.connectionEpoch + 1;
      return {
        connectionEpoch: nextEpoch,
        activeConnectionScopeKey: null,
        cache: null,
        models: [],
        loading: false,
        error: null,
      };
    });
    return nextEpoch;
  },

  fetchModelsWithResult: async (
    apiBase,
    apiKey,
    forceRefresh = false,
    managementKey,
    guard
  ): Promise<FetchModelsResult> => {
    const apiKeyScope = apiKey?.trim() || '';
    const managementKeyScope = managementKey?.trim() || '';
    const inferredScopeKey = buildModelsConnectionScopeKey(apiBase, managementKeyScope);
    const currentState = get();

    // Validate caller-supplied epoch and scope signature before issuing work.
    if (
      guard?.expectedConnectionEpoch !== undefined &&
      guard.expectedConnectionEpoch !== currentState.connectionEpoch
    ) {
      return { status: 'stale_aborted' };
    }
    if (
      guard?.expectedScopeKey !== undefined &&
      currentState.activeConnectionScopeKey !== null &&
      guard.expectedScopeKey !== currentState.activeConnectionScopeKey
    ) {
      return { status: 'stale_aborted' };
    }

    const targetScopeKey = guard?.expectedScopeKey ?? inferredScopeKey;
    const switchedWithoutGuard =
      !guard &&
      currentState.activeConnectionScopeKey !== null &&
      currentState.activeConnectionScopeKey !== targetScopeKey;
    const startedEpoch = switchedWithoutGuard
      ? currentState.connectionEpoch + 1
      : (guard?.expectedConnectionEpoch ?? currentState.connectionEpoch);

    const generation = ++requestGeneration;
    const { cache, isCacheValid } = currentState;

    // Serve valid cache for the same scope when not forcing a refresh.
    if (
      !forceRefresh &&
      !switchedWithoutGuard &&
      isCacheValid(apiBase, apiKeyScope, managementKeyScope) &&
      cache
    ) {
      set({
        models: cache.data,
        error: null,
        loading: false,
        activeConnectionScopeKey: currentState.activeConnectionScopeKey ?? targetScopeKey,
      });
      return { status: 'ok', models: cache.data };
    }

    const sameScope =
      !switchedWithoutGuard &&
      cache?.apiBase === apiBase &&
      cache.apiKey === apiKeyScope &&
      cache.managementKey === managementKeyScope;

    // A refresh keeps the last successful list for the same scope visible;
    // switching connection scope clears it immediately instead of showing
    // another server's models while the new list is pending.
    set({
      loading: true,
      error: null,
      connectionEpoch: startedEpoch,
      activeConnectionScopeKey: targetScopeKey,
      ...(sameScope ? {} : { models: [], cache: null }),
    });

    const isStale = (): boolean => {
      const latest = get();
      if (generation !== requestGeneration) return true;
      if (latest.connectionEpoch !== startedEpoch) return true;
      if (
        latest.activeConnectionScopeKey !== null &&
        latest.activeConnectionScopeKey !== targetScopeKey
      ) {
        return true;
      }
      return false;
    };

    try {
      // The Fresh Console bridge is a same-origin Manager API. Its canonical
      // boundary requires the verified Manager admin credential; a CPA client
      // key alone is intentionally insufficient when the saved CPA connection
      // has no configured key yet. Standalone Panel callers keep their
      // existing CPA-key behavior by leaving this header empty.
      const requestHeaders: Record<string, string> = managementKeyScope
        ? { Authorization: `Bearer ${managementKeyScope}` }
        : {};
      const list = await modelsApi.fetchModels(apiBase, apiKeyScope || undefined, requestHeaders);
      // Re-check generation, monotonic epoch, and scope after await.
      if (isStale()) {
        return { status: 'stale_aborted' };
      }

      const now = Date.now();
      set({
        models: list,
        loading: false,
        error: null,
        activeConnectionScopeKey: targetScopeKey,
        cache: {
          data: list,
          timestamp: now,
          apiBase,
          apiKey: apiKeyScope,
          managementKey: managementKeyScope,
        },
      });

      return { status: 'ok', models: list };
    } catch (error: unknown) {
      if (isStale()) {
        return { status: 'stale_aborted' };
      }
      const message =
        error instanceof Error
          ? error.message
          : typeof error === 'string'
            ? error
            : 'Failed to fetch models';
      // Keep the last successful list on failure; only the error is new.
      set({
        error: message,
        loading: false,
      });
      return { status: 'error', error };
    }
  },

  fetchModels: async (apiBase, apiKey, forceRefresh = false, managementKey, guard) => {
    const result = await get().fetchModelsWithResult(
      apiBase,
      apiKey,
      forceRefresh,
      managementKey,
      guard
    );
    if (result.status === 'ok') {
      return result.models;
    }
    if (result.status === 'error') {
      throw result.error;
    }
    return [];
  },

  clearCache: () => {
    requestGeneration += 1;
    set((state) => ({
      connectionEpoch: state.connectionEpoch + 1,
      activeConnectionScopeKey: null,
      cache: null,
      models: [],
      loading: false,
      error: null,
    }));
  },

  isCacheValid: (apiBase, apiKey, managementKey) => {
    const { cache } = get();
    if (!cache) return false;
    if (cache.apiBase !== apiBase) return false;
    const apiKeyScope = apiKey?.trim() || '';
    if ((cache.apiKey || '') !== apiKeyScope) return false;
    const managementKeyScope = managementKey?.trim() || '';
    if ((cache.managementKey || '') !== managementKeyScope) return false;
    return Date.now() - cache.timestamp < CACHE_EXPIRY_MS;
  },
}));
