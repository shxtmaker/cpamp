import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { extensionsApi } from '@/services/api/extensions';
import { useAuthStore } from '@/stores';
import type { CodexTargetDegradationSummary, ExtensionReadStatus } from '@/types';
import { isPanelLiteRuntime } from './codexFormatters';

export interface UseCodexDegradationsOptions {
  enabled: boolean;
  managerServiceBase: string;
  managementKey?: string;
  trialHold?: boolean;
}

export interface UseCodexDegradationsResult {
  items: CodexTargetDegradationSummary[];
  status: ExtensionReadStatus | 'idle';
  trialHoldUninitialized: boolean;
  loading: boolean;
  error: string;
  refresh: () => Promise<void>;
  findSummary: (
    candidates: ReadonlyArray<string | null | undefined>,
    preferredKind?: string
  ) => CodexTargetDegradationSummary | null;
}

const normalizeLookupKey = (value?: string | null): string =>
  String(value ?? '')
    .trim()
    .toLowerCase();

export function useCodexDegradations({
  enabled,
  managerServiceBase,
  managementKey: managementKeyProp,
  trialHold = false,
}: UseCodexDegradationsOptions): UseCodexDegradationsResult {
  const storeManagementKey = useAuthStore((state) => state?.managementKey ?? '');
  const connectionStatus = useAuthStore((state) => state?.connectionStatus ?? 'connected');
  const managementKey = managementKeyProp ?? storeManagementKey;

  const canQuery =
    enabled &&
    !trialHold &&
    !isPanelLiteRuntime() &&
    connectionStatus === 'connected' &&
    Boolean(managerServiceBase) &&
    Boolean(managementKey);

  const scopeKey = canQuery ? `${managerServiceBase}\u001f${managementKey}` : '';

  const [state, setState] = useState<{
    scopeKey: string;
    items: CodexTargetDegradationSummary[];
    status: ExtensionReadStatus | 'idle';
    loading: boolean;
    error: string;
  }>({
    scopeKey: '',
    items: [],
    status: 'idle',
    loading: false,
    error: '',
  });

  const abortRef = useRef<AbortController | null>(null);
  const reqSeqRef = useRef(0);
  const scopeRef = useRef(scopeKey);
  useEffect(() => {
    scopeRef.current = scopeKey;
    reqSeqRef.current += 1;
  }, [scopeKey]);

  const executeFetch = useCallback(
    async (showLoading: boolean) => {
      if (!canQuery || !scopeKey) {
        abortRef.current?.abort();
        return;
      }

      const seq = (reqSeqRef.current += 1);
      const reqScope = scopeKey;
      abortRef.current?.abort();
      const controller = new AbortController();
      abortRef.current = controller;

      if (showLoading) {
        setState((prev) => ({
          scopeKey: reqScope,
          items: prev.scopeKey === reqScope ? prev.items : [],
          status: prev.scopeKey === reqScope ? prev.status : 'idle',
          loading: true,
          error: '',
        }));
      }

      try {
        const res = await extensionsApi.listCodexTargetDegradations(
          managerServiceBase,
          managementKey,
          controller.signal
        );
        if (
          controller.signal.aborted ||
          reqSeqRef.current !== seq ||
          scopeRef.current !== reqScope
        ) {
          return;
        }
        setState({
          scopeKey: reqScope,
          items: res.status === 'trial_hold_uninitialized' ? [] : res.items,
          status: res.status ?? 'ok',
          loading: false,
          error: '',
        });
      } catch (err: unknown) {
        if (
          controller.signal.aborted ||
          reqSeqRef.current !== seq ||
          scopeRef.current !== reqScope
        ) {
          return;
        }
        setState((prev) => ({
          scopeKey: reqScope,
          items: prev.scopeKey === reqScope ? prev.items : [],
          status: prev.scopeKey === reqScope ? prev.status : 'idle',
          loading: false,
          error: err instanceof Error ? err.message : String(err ?? ''),
        }));
      }
    },
    [canQuery, managementKey, managerServiceBase, scopeKey]
  );

  useEffect(() => {
    if (!canQuery || !scopeKey) {
      abortRef.current?.abort();
      return;
    }
    void executeFetch(false);
    return () => {
      abortRef.current?.abort();
    };
  }, [canQuery, executeFetch, scopeKey]);

  const inScope = canQuery && Boolean(scopeKey) && state.scopeKey === scopeKey;
  const scopedItems = useMemo(() => (inScope ? state.items : []), [inScope, state.items]);

  const lookupIndex = useMemo(() => {
    const byKindAndId = new Map<string, CodexTargetDegradationSummary>();
    const byId = new Map<string, CodexTargetDegradationSummary>();
    const byDisplayName = new Map<string, CodexTargetDegradationSummary>();
    for (const item of scopedItems) {
      const idKey = normalizeLookupKey(item.target_id);
      const kindKey = normalizeLookupKey(item.target_kind);
      const nameKey = normalizeLookupKey(item.display_name);
      if (idKey) {
        if (kindKey) {
          byKindAndId.set(`${kindKey}:${idKey}`, item);
        }
        if (!byId.has(idKey)) {
          byId.set(idKey, item);
        }
      }
      if (nameKey && !byDisplayName.has(nameKey)) {
        byDisplayName.set(nameKey, item);
      }
    }
    return { byKindAndId, byId, byDisplayName };
  }, [scopedItems]);

  const findSummary = useCallback(
    (
      candidates: ReadonlyArray<string | null | undefined>,
      preferredKind?: string
    ): CodexTargetDegradationSummary | null => {
      if (scopedItems.length === 0) return null;
      const kindNorm = normalizeLookupKey(preferredKind);
      for (const candidate of candidates) {
        const key = normalizeLookupKey(candidate);
        if (!key) continue;
        if (kindNorm) {
          const exact = lookupIndex.byKindAndId.get(`${kindNorm}:${key}`);
          if (exact) return exact;
        }
        const byId = lookupIndex.byId.get(key);
        if (byId) return byId;
      }
      for (const candidate of candidates) {
        const key = normalizeLookupKey(candidate);
        if (!key) continue;
        const byName = lookupIndex.byDisplayName.get(key);
        if (byName) return byName;
      }
      return null;
    },
    [lookupIndex, scopedItems.length]
  );

  const refresh = useCallback(async () => {
    await executeFetch(true);
  }, [executeFetch]);

  return {
    items: scopedItems,
    status: trialHold ? 'trial_hold_uninitialized' : inScope ? state.status : 'idle',
    trialHoldUninitialized:
      trialHold || (inScope && state.status === 'trial_hold_uninitialized'),
    loading: inScope ? state.loading : false,
    error: inScope ? state.error : '',
    refresh,
    findSummary,
  };
}
