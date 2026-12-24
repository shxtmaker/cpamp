import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { usePanelFeatureAvailability } from '@/hooks/usePanelFeatureAvailability';
import { extensionsApi } from '@/services/api/extensions';
import { useAuthStore } from '@/stores';
import type { ExtensionReadStatus, ProviderQuotaSnapshot } from '@/types';
import type { ProviderRow } from '../ProviderTable/rowData';

export type ProviderQuotaMap = Map<string, ProviderQuotaSnapshot>;

const EMPTY_QUOTA_MAP: ProviderQuotaMap = new Map();

/**
 * 解析提供商行的标准额度 target_id：优先持久化静态 `id`，其次服务端 `authIndex`，
 * 最后回退为 `kind:alias/name` 或 `row.key`。
 */
export function resolveProviderQuotaTargetId(row: ProviderRow): string {
  const staticId = String(row.raw.id ?? '').trim();
  if (staticId) return staticId;
  const authIndex = String(row.raw.authIndex ?? '').trim();
  if (authIndex) return authIndex;
  if (row.kind === 'openai') {
    const name = String(row.raw.name ?? '').trim();
    if (name) return `openai:${name}`;
  }
  const alias = String(row.alias ?? '').trim();
  if (alias) return `${row.kind}:${alias}`;
  return row.key;
}

export interface UseProviderQuotasOptions {
  rows: readonly ProviderRow[];
  enabled?: boolean;
}

export interface UseProviderQuotasResult {
  quotasByRowKey: ProviderQuotaMap;
  status: ExtensionReadStatus | 'idle';
  loading: boolean;
  error: string;
  refreshQuotas: () => Promise<void>;
  updateRowQuota: (rowKey: string, snapshot: ProviderQuotaSnapshot) => void;
}

interface ProviderQuotaHookState {
  scopeKey: string;
  quotasByRowKey: ProviderQuotaMap;
  status: ExtensionReadStatus | 'idle';
  loading: boolean;
  error: string;
}

export function useProviderQuotas({
  rows,
  enabled = true,
}: UseProviderQuotasOptions): UseProviderQuotasResult {
  const connectionStatus = useAuthStore((state) => state.connectionStatus);
  const managementKey = useAuthStore((state) => state.managementKey);
  const { managerServiceAvailable, managerServiceBase } = usePanelFeatureAvailability();

  const canQuery =
    enabled &&
    connectionStatus === 'connected' &&
    managerServiceAvailable &&
    Boolean(managerServiceBase) &&
    Boolean(managementKey);

  const rowTargets = useMemo(
    () =>
      rows.map((row) => ({
        rowKey: row.key,
        targetKind: 'provider' as const,
        targetId: resolveProviderQuotaTargetId(row),
      })),
    [rows]
  );

  const targetsSignature = useMemo(
    () => rowTargets.map((item) => `${item.rowKey}=>${item.targetId}`).join('|'),
    [rowTargets]
  );

  const scopeKey = canQuery ? `${managerServiceBase}\u001f${managementKey}` : '';

  const [state, setState] = useState<ProviderQuotaHookState>({
    scopeKey: '',
    quotasByRowKey: EMPTY_QUOTA_MAP,
    status: 'idle',
    loading: false,
    error: '',
  });

  const abortControllerRef = useRef<AbortController | null>(null);
  const requestSeqRef = useRef(0);
  const activeScopeRef = useRef(scopeKey);

  useEffect(() => {
    activeScopeRef.current = scopeKey;
    requestSeqRef.current += 1;
  }, [scopeKey]);

  const executeBatchQuery = useCallback(
    async (markLoadingImmediately: boolean) => {
      if (!canQuery || !scopeKey || rowTargets.length === 0) {
        abortControllerRef.current?.abort();
        return;
      }

      const requestSeq = (requestSeqRef.current += 1);
      const requestScope = scopeKey;
      abortControllerRef.current?.abort();
      const controller = new AbortController();
      abortControllerRef.current = controller;

      if (markLoadingImmediately) {
        setState((prev) => ({
          scopeKey: requestScope,
          quotasByRowKey: prev.scopeKey === requestScope ? prev.quotasByRowKey : EMPTY_QUOTA_MAP,
          status: prev.scopeKey === requestScope ? prev.status : 'idle',
          loading: true,
          error: '',
        }));
      }

      const uniqueTargets = new Map<string, { target_kind: 'provider'; target_id: string }>();
      const rowKeysByTargetId = new Map<string, string[]>();
      rowTargets.forEach(({ rowKey, targetKind, targetId }) => {
        if (!targetId) return;
        uniqueTargets.set(targetId, { target_kind: targetKind, target_id: targetId });
        const list = rowKeysByTargetId.get(targetId) ?? [];
        list.push(rowKey);
        rowKeysByTargetId.set(targetId, list);
      });

      try {
        const response = await extensionsApi.queryQuotas(
          managerServiceBase,
          managementKey,
          { targets: Array.from(uniqueTargets.values()) },
          controller.signal
        );

        if (
          controller.signal.aborted ||
          requestSeqRef.current !== requestSeq ||
          activeScopeRef.current !== requestScope
        ) {
          return;
        }

        const nextStatus = response.status ?? 'ok';
        if (nextStatus === 'trial_hold_uninitialized') {
          setState({
            scopeKey: requestScope,
            quotasByRowKey: EMPTY_QUOTA_MAP,
            status: nextStatus,
            loading: false,
            error: '',
          });
          return;
        }

        const nextMap: ProviderQuotaMap = new Map();
        response.items.forEach((snapshot) => {
          const matchedKeys = rowKeysByTargetId.get(snapshot.target_id);
          if (!matchedKeys) return;
          matchedKeys.forEach((rk) => {
            nextMap.set(rk, snapshot);
          });
        });

        setState({
          scopeKey: requestScope,
          quotasByRowKey: nextMap,
          status: nextStatus,
          loading: false,
          error: '',
        });
      } catch (err: unknown) {
        if (
          controller.signal.aborted ||
          requestSeqRef.current !== requestSeq ||
          activeScopeRef.current !== requestScope
        ) {
          return;
        }
        // 刷新失败时保留同作用域下的上次快照，仅记录错误。
        setState((prev) => ({
          scopeKey: requestScope,
          quotasByRowKey: prev.scopeKey === requestScope ? prev.quotasByRowKey : EMPTY_QUOTA_MAP,
          status: prev.scopeKey === requestScope ? prev.status : 'idle',
          loading: false,
          error: err instanceof Error ? err.message : String(err ?? ''),
        }));
      }
    },
    [canQuery, managementKey, managerServiceBase, rowTargets, scopeKey]
  );

  const refreshQuotas = useCallback(async () => {
    await executeBatchQuery(true);
  }, [executeBatchQuery]);

  useEffect(() => {
    if (!canQuery || !scopeKey || rowTargets.length === 0) {
      abortControllerRef.current?.abort();
      return;
    }
    void executeBatchQuery(false);
    return () => {
      abortControllerRef.current?.abort();
    };
  }, [canQuery, executeBatchQuery, rowTargets.length, scopeKey, targetsSignature]);

  const updateRowQuota = useCallback(
    (rowKey: string, snapshot: ProviderQuotaSnapshot) => {
      if (!scopeKey) return;
      setState((prev) => {
        const base = prev.scopeKey === scopeKey ? prev.quotasByRowKey : EMPTY_QUOTA_MAP;
        const next = new Map(base);
        next.set(rowKey, snapshot);
        return {
          ...prev,
          scopeKey,
          quotasByRowKey: next,
        };
      });
    },
    [scopeKey]
  );

  const inScope = canQuery && Boolean(scopeKey) && state.scopeKey === scopeKey;

  return {
    quotasByRowKey: inScope ? state.quotasByRowKey : EMPTY_QUOTA_MAP,
    status: inScope ? state.status : 'idle',
    loading: inScope ? state.loading : false,
    error: inScope ? state.error : '',
    refreshQuotas,
    updateRowQuota,
  };
}
