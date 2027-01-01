import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { usePanelFeatureAvailability } from '@/hooks/usePanelFeatureAvailability';
import { extensionsApi } from '@/services/api/extensions';
import { useAuthStore } from '@/stores';
import type { ExtensionReadStatus, GroupMemberKind, ProviderQuotaSnapshot } from '@/types';
import {
  computeCredentialFingerprint,
  getApiClientConnectionEpochSafe,
  useMonotonicScopeGeneration,
} from '@/utils/connectionScopeGeneration';
import type { ProviderRow } from '../ProviderTable/rowData';

export type ProviderQuotaMap = Map<string, ProviderQuotaSnapshot>;

const EMPTY_QUOTA_MAP: ProviderQuotaMap = new Map();

export interface ProviderQuotaRowIdentity {
  connectionEpoch: string;
  targetKind: GroupMemberKind;
  targetId: string;
  bindingRev: string;
  source: string;
  scopeKey: string;
}

/**
 * Builds the canonical row-level sequencing key:
 * `(connection_epoch, target_kind, target_id, binding_rev, source, scope_key)` (S3 / V06 / V07).
 * Never contains plaintext credentials.
 */
export function buildProviderQuotaRowIdentityKey(identity: ProviderQuotaRowIdentity): string {
  return [
    identity.connectionEpoch.trim(),
    identity.targetKind.trim().toLowerCase(),
    identity.targetId.trim(),
    identity.bindingRev.trim(),
    identity.source.trim().toLowerCase(),
    identity.scopeKey.trim(),
  ].join('\u001f');
}

/**
 * Resolves the canonical quota target_id for a provider row:
 * prefers persistent static `id`, then `authIndex`, then `kind:alias/name` or `row.key`.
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

/**
 * Computes a non-sensitive credential fingerprint for a provider row so credential
 * replacement (even under the same rowKey or alias) is detected immediately without
 * ever storing plaintext secrets in state or keys (V07).
 */
export function resolveProviderRowCredentialIdentity(
  row: ProviderRow,
  explicitBindingRev?: string
): string {
  const trimmedBindingRev = String(explicitBindingRev ?? '').trim();
  if (trimmedBindingRev) {
    return trimmedBindingRev;
  }
  if (row.kind === 'openai') {
    const entries = (row.raw.apiKeyEntries ?? [])
      .map((entry) =>
        [
          String(entry.id ?? '').trim(),
          String(entry.authIndex ?? '').trim(),
          computeCredentialFingerprint(entry.apiKey),
          String(entry.proxyUrl ?? '').trim(),
        ].join(':')
      )
      .join(',');
    return computeCredentialFingerprint(
      `${row.raw.id ?? ''}\u0000${row.raw.name ?? ''}\u0000${row.raw.baseUrl ?? ''}\u0000${entries}`
    );
  }
  return computeCredentialFingerprint(
    `${row.raw.id ?? ''}\u0000${row.raw.authIndex ?? ''}\u0000${row.raw.baseUrl ?? ''}\u0000${row.raw.apiKey ?? ''}`
  );
}

interface ResolvedRowQuotaMeta {
  rowKey: string;
  targetKind: GroupMemberKind;
  targetId: string;
  bindingRev: string;
  explicitBindingRev: string;
  source: string;
  scopeKey: string;
  identityKey: string;
}

interface StoredRowQuotaEntry {
  identityKey: string;
  bindingRev: string;
  snapshot: ProviderQuotaSnapshot;
}

export interface UseProviderQuotasOptions {
  rows: readonly ProviderRow[];
  enabled?: boolean;
  /** Optional authoritative Manager connection epoch (lossless decimal string or number). */
  connectionEpoch?: number | string;
  /** Optional live CPA catalog `binding_rev` keyed by `row.key` or `target_id`. */
  bindingRevsByTarget?: ReadonlyMap<string, string> | Record<string, string>;
  /** Optional per-row source/scope overrides for row-level sequence isolation. */
  rowScopeByKey?: ReadonlyMap<string, { source?: string; scopeKey?: string }>;
}

export interface UseProviderQuotasResult {
  quotasByRowKey: ProviderQuotaMap;
  status: ExtensionReadStatus | 'idle';
  loading: boolean;
  error: string;
  refreshQuotas: () => Promise<void>;
  /**
   * Call when a single-row refresh begins (or config save starts) to immediately
   * increment that row's monotonic sequence so any in-flight batch response cannot overwrite it.
   */
  beginRowRefresh: (rowKey: string) => number;
  /**
   * Invalidates a row's monotonic sequence (e.g. after quota config save or delete),
   * optionally clearing any cached value immediately.
   */
  invalidateRowQuota: (rowKey: string, options?: { clearValue?: boolean }) => number;
  /**
   * Publishes a fresh single-row snapshot if its identity and optional sequence token are still current.
   */
  updateRowQuota: (rowKey: string, snapshot: ProviderQuotaSnapshot, token?: number) => boolean;
  /**
   * Records a single-row refresh failure: preserves the historical value with timestamp
   * ONLY for the exact same `(connection_epoch, target_kind, target_id, binding_rev, source, scope_key)`
   * identity; discards stale data if the credential was deleted, replaced, or connection switched.
   */
  recordRowRefreshFailure: (
    rowKey: string,
    errorMessage: string,
    options?: { token?: number; checkedAtMs?: number }
  ) => void;
  /** Read current monotonic sequence for a row (useful for diagnostics & tests). */
  getRowSequence: (rowKey: string) => number;
}

interface ProviderQuotaHookState {
  scopeToken: string;
  entriesByRowKey: Map<string, StoredRowQuotaEntry>;
  status: ExtensionReadStatus | 'idle';
  loading: boolean;
  error: string;
}

const EMPTY_ENTRIES_MAP = new Map<string, StoredRowQuotaEntry>();

function lookupBindingRev(
  bindingRevsByTarget: UseProviderQuotasOptions['bindingRevsByTarget'],
  rowKey: string,
  targetId: string
): string {
  if (!bindingRevsByTarget) return '';
  if (bindingRevsByTarget instanceof Map) {
    return (bindingRevsByTarget.get(rowKey) ?? bindingRevsByTarget.get(targetId) ?? '').trim();
  }
  const rec = bindingRevsByTarget as Record<string, string>;
  return String(rec[rowKey] ?? rec[targetId] ?? '').trim();
}

export function useProviderQuotas({
  rows,
  enabled = true,
  connectionEpoch,
  bindingRevsByTarget,
  rowScopeByKey,
}: UseProviderQuotasOptions): UseProviderQuotasResult {
  const connectionStatus = useAuthStore((state) => state.connectionStatus);
  const apiBase = useAuthStore((state) => state.apiBase ?? '');
  const managementKey = useAuthStore((state) => state.managementKey);
  const { managerServiceAvailable, managerServiceBase } = usePanelFeatureAvailability();

  const canQuery =
    enabled &&
    connectionStatus === 'connected' &&
    managerServiceAvailable &&
    Boolean(managerServiceBase) &&
    Boolean(managementKey);

  const effectiveConnectionEpoch = useMemo(() => {
    if (connectionEpoch !== undefined && connectionEpoch !== null && String(connectionEpoch).trim() !== '') {
      return String(connectionEpoch).trim();
    }
    return String(getApiClientConnectionEpochSafe());
  }, [connectionEpoch]);

  // Monotonic non-sensitive scope generation (zero plaintext managementKey in state/keys).
  // Bumps permanently on connection switch (including A->B->A), credential change, epoch change, or unmount.
  const { scopeGeneration, scopeToken, generationRef, isCurrent } = useMonotonicScopeGeneration(
    [canQuery, managerServiceBase, apiBase, connectionStatus, effectiveConnectionEpoch],
    managementKey
  );

  const rowTargets = useMemo<ResolvedRowQuotaMeta[]>(
    () =>
      rows.map((row) => {
        const targetKind: GroupMemberKind = 'provider';
        const targetId = resolveProviderQuotaTargetId(row);
        const explicitBindingRev = lookupBindingRev(bindingRevsByTarget, row.key, targetId);
        const bindingRev = resolveProviderRowCredentialIdentity(row, explicitBindingRev);
        const scopeHint = rowScopeByKey?.get(row.key);
        const source = String(scopeHint?.source ?? '').trim().toLowerCase();
        const scopeKey = String(scopeHint?.scopeKey ?? '__global__').trim() || '__global__';
        const identityKey = buildProviderQuotaRowIdentityKey({
          connectionEpoch: effectiveConnectionEpoch,
          targetKind,
          targetId,
          bindingRev,
          source,
          scopeKey,
        });
        return {
          rowKey: row.key,
          targetKind,
          targetId,
          bindingRev,
          explicitBindingRev,
          source,
          scopeKey,
          identityKey,
        };
      }),
    [bindingRevsByTarget, effectiveConnectionEpoch, rowScopeByKey, rows]
  );

  const rowMetaByKey = useMemo(() => {
    const map = new Map<string, ResolvedRowQuotaMeta>();
    rowTargets.forEach((meta) => {
      map.set(meta.rowKey, meta);
    });
    return map;
  }, [rowTargets]);

  const targetsSignature = useMemo(
    () => rowTargets.map((item) => `${item.rowKey}=>${item.identityKey}`).join('|'),
    [rowTargets]
  );

  const [state, setState] = useState<ProviderQuotaHookState>({
    scopeToken: '',
    entriesByRowKey: EMPTY_ENTRIES_MAP,
    status: 'idle',
    loading: false,
    error: '',
  });

  const abortControllerRef = useRef<AbortController | null>(null);
  const batchRequestSeqRef = useRef(0);
  const rowSeqCounterRef = useRef(0);
  const rowSeqByRowKeyRef = useRef<Map<string, number>>(new Map());
  const rowIdentityByRowKeyRef = useRef<Map<string, string>>(new Map());
  const latestRowMetaByKeyRef = useRef<Map<string, ResolvedRowQuotaMeta>>(rowMetaByKey);

  useEffect(() => {
    latestRowMetaByKeyRef.current = rowMetaByKey;
  }, [rowMetaByKey]);

  const bumpRowSequenceInternal = useCallback((rowKey: string): number => {
    const next = (rowSeqCounterRef.current += 1);
    rowSeqByRowKeyRef.current.set(rowKey, next);
    return next;
  }, []);

  // Reset per-row sequence maps cleanly when scope generation changes (connection switch / A->B->A).
  useEffect(() => {
    batchRequestSeqRef.current += 1;
    abortControllerRef.current?.abort();
    rowSeqByRowKeyRef.current = new Map();
    rowIdentityByRowKeyRef.current = new Map();
  }, [scopeGeneration]);

  // Synchronize row additions, deletions, and credential replacements (different binding_rev/ID):
  // immediately bump sequences and prune stale snapshots for removed or replaced rows (V07).
  useEffect(() => {
    const prevIdentities = rowIdentityByRowKeyRef.current;
    const nextIdentities = new Map<string, string>();
    const invalidatedRowKeys: string[] = [];

    for (const [rowKey, meta] of rowMetaByKey.entries()) {
      nextIdentities.set(rowKey, meta.identityKey);
      const prevId = prevIdentities.get(rowKey);
      if (prevId !== undefined && prevId !== meta.identityKey) {
        bumpRowSequenceInternal(rowKey);
        invalidatedRowKeys.push(rowKey);
      }
    }

    for (const prevRowKey of prevIdentities.keys()) {
      if (!nextIdentities.has(prevRowKey)) {
        bumpRowSequenceInternal(prevRowKey);
        invalidatedRowKeys.push(prevRowKey);
      }
    }

    rowIdentityByRowKeyRef.current = nextIdentities;

    if (invalidatedRowKeys.length > 0) {
      setState((prev) => {
        if (prev.scopeToken !== scopeToken || prev.entriesByRowKey.size === 0) return prev;
        let mutated = false;
        const nextEntries = new Map(prev.entriesByRowKey);
        for (const key of invalidatedRowKeys) {
          if (nextEntries.delete(key)) {
            mutated = true;
          }
        }
        return mutated ? { ...prev, entriesByRowKey: nextEntries } : prev;
      });
    }
  }, [bumpRowSequenceInternal, rowMetaByKey, scopeToken]);

  const executeBatchQuery = useCallback(
    async (markLoadingImmediately: boolean) => {
      if (!canQuery || rowTargets.length === 0) {
        abortControllerRef.current?.abort();
        return;
      }

      const capturedGen = generationRef.current;
      const capturedToken = scopeToken;
      const batchSeq = (batchRequestSeqRef.current += 1);
      abortControllerRef.current?.abort();
      const controller = new AbortController();
      abortControllerRef.current = controller;

      // Capture per-row monotonic sequences & identities AT DISPATCH TIME (S3 / V06).
      const dispatchedByRowKey = new Map<
        string,
        { seq: number; meta: ResolvedRowQuotaMeta }
      >();
      const uniqueTargets = new Map<string, { target_kind: GroupMemberKind; target_id: string }>();
      const rowKeysByTargetKey = new Map<string, string[]>();
      const rowKeysByTargetId = new Map<string, string[]>();

      rowTargets.forEach((meta) => {
        if (!meta.targetId) return;
        const currentRowSeq = rowSeqByRowKeyRef.current.get(meta.rowKey) ?? 0;
        dispatchedByRowKey.set(meta.rowKey, { seq: currentRowSeq, meta });

        const targetCompositeKey = `${meta.targetKind}\u001f${meta.targetId}`;
        uniqueTargets.set(targetCompositeKey, {
          target_kind: meta.targetKind,
          target_id: meta.targetId,
        });
        const byComposite = rowKeysByTargetKey.get(targetCompositeKey) ?? [];
        byComposite.push(meta.rowKey);
        rowKeysByTargetKey.set(targetCompositeKey, byComposite);

        const byId = rowKeysByTargetId.get(meta.targetId) ?? [];
        byId.push(meta.rowKey);
        rowKeysByTargetId.set(meta.targetId, byId);
      });

      if (markLoadingImmediately) {
        setState((prev) => ({
          scopeToken: capturedToken,
          entriesByRowKey:
            prev.scopeToken === capturedToken ? prev.entriesByRowKey : EMPTY_ENTRIES_MAP,
          status: prev.scopeToken === capturedToken ? prev.status : 'idle',
          loading: true,
          error: '',
        }));
      }

      try {
        const response = await extensionsApi.queryQuotas(
          managerServiceBase,
          managementKey,
          { targets: Array.from(uniqueTargets.values()) },
          controller.signal
        );

        if (
          controller.signal.aborted ||
          !isCurrent(capturedGen)
        ) {
          return;
        }

        const responseEpoch =
          response.connection_epoch_str ??
          (response.connection_epoch !== undefined ? String(response.connection_epoch) : '');
        if (
          responseEpoch &&
          connectionEpoch !== undefined &&
          String(connectionEpoch).trim() !== '' &&
          responseEpoch !== String(connectionEpoch).trim()
        ) {
          return;
        }

        const nextStatus = response.status ?? 'ok';
        if (nextStatus === 'trial_hold_uninitialized') {
          setState({
            scopeToken: capturedToken,
            entriesByRowKey: EMPTY_ENTRIES_MAP,
            status: nextStatus,
            loading: false,
            error: '',
          });
          return;
        }

        setState((prev) => {
          const baseEntries =
            prev.scopeToken === capturedToken
              ? new Map(prev.entriesByRowKey)
              : new Map<string, StoredRowQuotaEntry>();

          // Prune any entries whose row was deleted or replaced while batch was in flight (V07).
          for (const [existingKey, existingEntry] of baseEntries.entries()) {
            const liveMeta = latestRowMetaByKeyRef.current.get(existingKey);
            if (!liveMeta || liveMeta.identityKey !== existingEntry.identityKey) {
              baseEntries.delete(existingKey);
            }
          }

          // Row-level merge: ONLY update rows whose sequence & identity STILL match dispatch (V06 / V07).
          response.items.forEach((snapshot) => {
            const compositeKey = `${snapshot.target_kind}\u001f${snapshot.target_id}`;
            const matchedKeys =
              rowKeysByTargetKey.get(compositeKey) ?? rowKeysByTargetId.get(snapshot.target_id);
            if (!matchedKeys) return;

            matchedKeys.forEach((rk) => {
              const dispatched = dispatchedByRowKey.get(rk);
              const liveMeta = latestRowMetaByKeyRef.current.get(rk);
              if (!dispatched || !liveMeta) return;
              // Identity changed (replaced credential / binding_rev / connection)? Drop stale batch item!
              if (liveMeta.identityKey !== dispatched.meta.identityKey) return;
              // Row sequence advanced (single-row refresh started/succeeded or config saved)? Preserve newer row!
              const currentRowSeq = rowSeqByRowKeyRef.current.get(rk) ?? 0;
              if (currentRowSeq !== dispatched.seq) return;
              // Snapshot binding_rev disagrees with live explicit binding_rev? Drop stale batch item!
              const snapRev = String(snapshot.binding_rev ?? '').trim();
              if (liveMeta.explicitBindingRev && snapRev && snapRev !== liveMeta.explicitBindingRev) {
                return;
              }
              baseEntries.set(rk, {
                identityKey: liveMeta.identityKey,
                bindingRev: snapRev || liveMeta.bindingRev,
                snapshot,
              });
            });
          });

          return {
            scopeToken: capturedToken,
            entriesByRowKey: baseEntries,
            status: nextStatus,
            loading: batchRequestSeqRef.current === batchSeq ? false : prev.loading,
            error: '',
          };
        });
      } catch (err: unknown) {
        if (controller.signal.aborted || !isCurrent(capturedGen)) {
          return;
        }
        // Preserve only entries whose identity is still current for this scope.
        setState((prev) => {
          const preserved = new Map<string, StoredRowQuotaEntry>();
          if (prev.scopeToken === capturedToken) {
            for (const [rk, entry] of prev.entriesByRowKey.entries()) {
              const liveMeta = latestRowMetaByKeyRef.current.get(rk);
              if (liveMeta && liveMeta.identityKey === entry.identityKey) {
                preserved.set(rk, entry);
              }
            }
          }
          return {
            scopeToken: capturedToken,
            entriesByRowKey: preserved,
            status: prev.scopeToken === capturedToken ? prev.status : 'idle',
            loading: batchRequestSeqRef.current === batchSeq ? false : prev.loading,
            error: err instanceof Error ? err.message : String(err ?? ''),
          };
        });
      }
    },
    [
      canQuery,
      connectionEpoch,
      generationRef,
      isCurrent,
      managementKey,
      managerServiceBase,
      rowTargets,
      scopeToken,
    ]
  );

  const refreshQuotas = useCallback(async () => {
    await executeBatchQuery(true);
  }, [executeBatchQuery]);

  useEffect(() => {
    if (!canQuery || rowTargets.length === 0) {
      abortControllerRef.current?.abort();
      return;
    }
    void executeBatchQuery(false);
    return () => {
      abortControllerRef.current?.abort();
    };
  }, [canQuery, executeBatchQuery, rowTargets.length, scopeGeneration, targetsSignature]);

  const beginRowRefresh = useCallback(
    (rowKey: string): number => bumpRowSequenceInternal(rowKey),
    [bumpRowSequenceInternal]
  );

  const invalidateRowQuota = useCallback(
    (rowKey: string, options?: { clearValue?: boolean }): number => {
      const nextSeq = bumpRowSequenceInternal(rowKey);
      if (options?.clearValue) {
        setState((prev) => {
          if (prev.scopeToken !== scopeToken || !prev.entriesByRowKey.has(rowKey)) {
            return prev;
          }
          const next = new Map(prev.entriesByRowKey);
          next.delete(rowKey);
          return { ...prev, entriesByRowKey: next };
        });
      }
      return nextSeq;
    },
    [bumpRowSequenceInternal, scopeToken]
  );

  const updateRowQuota = useCallback(
    (rowKey: string, snapshot: ProviderQuotaSnapshot, token?: number): boolean => {
      if (!canQuery) return false;
      const liveMeta = latestRowMetaByKeyRef.current.get(rowKey);
      if (!liveMeta) {
        // Row was deleted before single-row response returned (V07).
        return false;
      }
      if (snapshot.target_id && snapshot.target_id !== liveMeta.targetId) {
        // Credential target_id replaced while request was in flight (V07).
        return false;
      }
      const snapRev = String(snapshot.binding_rev ?? '').trim();
      if (liveMeta.explicitBindingRev && snapRev && snapRev !== liveMeta.explicitBindingRev) {
        // Binding revision changed while request was in flight (V07).
        return false;
      }
      const currentSeq = rowSeqByRowKeyRef.current.get(rowKey) ?? 0;
      if (token !== undefined && token !== currentSeq) {
        // Superseded by a newer refresh, save, replacement, or deletion.
        return false;
      }
      // Advance sequence when caller didn't pre-bump via beginRowRefresh so any in-flight batch
      // dispatched before this single-row update will never overwrite this row (V06).
      if (token === undefined) {
        bumpRowSequenceInternal(rowKey);
      }

      const activeToken = scopeToken;
      setState((prev) => {
        const base =
          prev.scopeToken === activeToken
            ? new Map(prev.entriesByRowKey)
            : new Map<string, StoredRowQuotaEntry>();
        base.set(rowKey, {
          identityKey: liveMeta.identityKey,
          bindingRev: snapRev || liveMeta.bindingRev,
          snapshot,
        });
        return {
          ...prev,
          scopeToken: activeToken,
          entriesByRowKey: base,
        };
      });
      return true;
    },
    [bumpRowSequenceInternal, canQuery, scopeToken]
  );

  const recordRowRefreshFailure = useCallback(
    (
      rowKey: string,
      errorMessage: string,
      options?: { token?: number; checkedAtMs?: number }
    ): void => {
      if (!canQuery) return;
      const liveMeta = latestRowMetaByKeyRef.current.get(rowKey);
      if (!liveMeta) return;
      const currentSeq = rowSeqByRowKeyRef.current.get(rowKey) ?? 0;
      if (options?.token !== undefined && options.token !== currentSeq) {
        return;
      }

      const activeToken = scopeToken;
      setState((prev) => {
        if (prev.scopeToken !== activeToken) return prev;
        const existing = prev.entriesByRowKey.get(rowKey);
        if (!existing || existing.identityKey !== liveMeta.identityKey) {
          // Never preserve historical data from a different identity/credential (V07).
          return prev;
        }
        const next = new Map(prev.entriesByRowKey);
        next.set(rowKey, {
          ...existing,
          snapshot: {
            ...existing.snapshot,
            stale: true,
            status: 'stale',
            error_message: errorMessage,
            checked_at_ms: options?.checkedAtMs ?? Date.now(),
          },
        });
        return {
          ...prev,
          entriesByRowKey: next,
        };
      });
    },
    [canQuery, scopeToken]
  );

  const getRowSequence = useCallback(
    (rowKey: string): number => rowSeqByRowKeyRef.current.get(rowKey) ?? 0,
    []
  );

  const inScope = canQuery && state.scopeToken === scopeToken;

  // Render-time projection guarantees immediate clearing on delete, replacement, or switch (V07).
  const quotasByRowKey = useMemo<ProviderQuotaMap>(() => {
    if (!inScope || state.entriesByRowKey.size === 0) {
      return EMPTY_QUOTA_MAP;
    }
    const projected: ProviderQuotaMap = new Map();
    for (const [rowKey, entry] of state.entriesByRowKey.entries()) {
      const liveMeta = rowMetaByKey.get(rowKey);
      if (liveMeta && liveMeta.identityKey === entry.identityKey) {
        projected.set(rowKey, entry.snapshot);
      }
    }
    return projected;
  }, [inScope, rowMetaByKey, state.entriesByRowKey]);

  return {
    quotasByRowKey,
    status: inScope ? state.status : 'idle',
    loading: inScope ? state.loading : false,
    error: inScope ? state.error : '',
    refreshQuotas,
    beginRowRefresh,
    invalidateRowQuota,
    updateRowQuota,
    recordRowRefreshFailure,
    getRowSequence,
  };
}
