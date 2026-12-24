import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { usePanelFeatureAvailability } from '@/hooks/usePanelFeatureAvailability';
import { extensionsApi } from '@/services/api/extensions';
import { useAuthStore } from '@/stores';
import type { OAuthChannelCapability } from '@/types';

export interface SubscriptionOAuthChannelsState {
  loading: boolean;
  supported: boolean;
  writable: boolean;
  readOnlyReason?: string;
  managerServiceBase: string;
  channels: Record<string, OAuthChannelCapability>;
  error: string | null;
  refresh: () => Promise<void>;
}

interface LoadedChannelsSnapshot {
  scopeKey: string;
  supported: boolean;
  writable: boolean;
  readOnlyReason?: string;
  channels: Record<string, OAuthChannelCapability>;
  error: string | null;
}

export function useSubscriptionOAuthChannels(): SubscriptionOAuthChannelsState {
  const connectionStatus = useAuthStore((state) => state.connectionStatus);
  const managementKey = useAuthStore((state) => state.managementKey);
  const availability = usePanelFeatureAvailability();
  const managerServiceBase = availability.managerServiceBase;

  const canFetch = connectionStatus === 'connected' && Boolean(managerServiceBase);
  const scopeKey = canFetch ? `${managerServiceBase}\u0000${managementKey ?? ''}` : '';

  const [snapshot, setSnapshot] = useState<LoadedChannelsSnapshot | null>(null);
  const [loadingScope, setLoadingScope] = useState<string>('');
  const abortRef = useRef<AbortController | null>(null);

  const fetchForCurrentScope = useCallback(
    async (signal: AbortSignal, activeScope: string) => {
      try {
        const resp = await extensionsApi.getOAuthExtensionChannels(
          managerServiceBase,
          managementKey,
          signal
        );
        if (signal.aborted) return;
        setSnapshot({
          scopeKey: activeScope,
          supported: Boolean(resp.supported),
          writable: Boolean(resp.writable),
          readOnlyReason: resp.read_only_reason,
          channels: resp.channels ?? {},
          error: null,
        });
      } catch (err) {
        if (signal.aborted) return;
        setSnapshot({
          scopeKey: activeScope,
          supported: false,
          writable: false,
          readOnlyReason: 'capabilities_load_failed',
          channels: {},
          error: err instanceof Error ? err.message : '加载区域订阅能力矩阵失败',
        });
      } finally {
        if (!signal.aborted) {
          setLoadingScope((prev) => (prev === activeScope ? '' : prev));
        }
      }
    },
    [managementKey, managerServiceBase]
  );

  const refresh = useCallback(async () => {
    if (abortRef.current) {
      abortRef.current.abort();
      abortRef.current = null;
    }
    if (!canFetch || !scopeKey) return;
    const controller = new AbortController();
    abortRef.current = controller;
    setLoadingScope(scopeKey);
    await fetchForCurrentScope(controller.signal, scopeKey);
  }, [canFetch, fetchForCurrentScope, scopeKey]);

  useEffect(() => {
    if (!canFetch || !scopeKey) {
      return;
    }
    const controller = new AbortController();
    abortRef.current = controller;
    void Promise.resolve().then(() => {
      if (controller.signal.aborted) return;
      setLoadingScope(scopeKey);
      return fetchForCurrentScope(controller.signal, scopeKey);
    });
    return () => {
      controller.abort();
      if (abortRef.current === controller) {
        abortRef.current = null;
      }
    };
  }, [canFetch, fetchForCurrentScope, scopeKey]);

  return useMemo(() => {
    if (!canFetch || !scopeKey) {
      return {
        loading: false,
        supported: false,
        writable: false,
        readOnlyReason: managerServiceBase ? 'disconnected' : 'manager_service_unavailable',
        managerServiceBase,
        channels: {},
        error: null,
        refresh,
      };
    }
    const active = snapshot && snapshot.scopeKey === scopeKey ? snapshot : null;
    return {
      loading: loadingScope === scopeKey,
      supported: active ? active.supported : false,
      writable: active ? active.writable : false,
      readOnlyReason: active?.readOnlyReason,
      managerServiceBase,
      channels: active ? active.channels : {},
      error: active ? active.error : null,
      refresh,
    };
  }, [canFetch, loadingScope, managerServiceBase, refresh, scopeKey, snapshot]);
}
