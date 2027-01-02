import { useCallback, useLayoutEffect, useMemo, useRef, useSyncExternalStore } from 'react';
import { usePanelFeatureAvailability } from '@/hooks/usePanelFeatureAvailability';
import {
  extensionsApi,
  setV8OpenAIKeyHeadersSupported,
  UNSUPPORTED_CAPABILITIES_RESPONSE,
} from '@/services/api/extensions';
import { useAuthStore } from '@/stores';
import type {
  ExtensionAllowedAction,
  ExtensionCapabilitiesResponse,
  ExtensionCapabilityKey,
  ExtensionWriteMode,
} from '@/types';
import {
  computeCredentialFingerprint,
  getApiClientConnectionEpochSafe,
} from '@/utils/connectionScopeGeneration';

export type ExtensionRuntimeMode = 'full_web' | 'panel_lite';

export type ExtensionCapabilitiesResolutionState = 'loading' | 'ready' | 'unsupported' | 'error';

export interface ExtensionCapabilitiesSnapshot {
  /** Monotonic connection-scoped token bound to the active server connection. */
  scopeToken: string;
  /** False when the caller's expectedScopeToken no longer matches the active connection. */
  scopeMatched: boolean;
  resolutionState: ExtensionCapabilitiesResolutionState;
  capabilities: ReadonlySet<ExtensionCapabilityKey>;
  response: ExtensionCapabilitiesResponse | null;
  error: Error | null;
}

export interface ExtensionCapabilitiesState {
  checking: boolean;
  resolutionState: ExtensionCapabilitiesResolutionState;
  scopeToken: string;
  capabilityError: Error | null;
  runtimeMode: ExtensionRuntimeMode;
  managerServiceAvailable: boolean;
  managerServiceBase: string;
  supported: boolean;
  writable: boolean;
  canWriteGroupPolicy: boolean;
  trialHold: boolean;
  readOnlyReason: string;
  writeMode?: ExtensionWriteMode;
  serverId: string;
  bootId: string;
  connectionEpoch?: number;
  connectionEpochStr?: string;
  lastConfirmedAtMs?: number;
  pendingReconcileCount: number;
  capabilities: ReadonlySet<ExtensionCapabilityKey>;
  hasCapability: (key: ExtensionCapabilityKey) => boolean;
  allowedActions: ReadonlySet<string>;
  hasAllowedActionsField: boolean;
  hasAllowedAction: (action: ExtensionAllowedAction | string) => boolean;
  hasGroupRoutingV1: boolean;
  hasGroupBindingGuardV1: boolean;
  hasQuotaReadV1: boolean;
  hasRuntimeLeaseV1: boolean;
  hasLeaseGuardV1: boolean;
  hasDiagnosticRunV1: boolean;
  hasDiagnosticBindingV1: boolean;
  hasKeyHeadersV1: boolean;
  hasExcludedModelsOverrideV1: boolean;
  hasSubscriptionSessionHeadersV1: boolean;
  response: ExtensionCapabilitiesResponse | null;
  refresh: () => Promise<void>;
}

const EMPTY_CAPABILITY_SET: ReadonlySet<ExtensionCapabilityKey> = new Set();
const EMPTY_ACTION_SET: ReadonlySet<string> = new Set();

const DEFAULT_UNSUPPORTED_SNAPSHOT: ExtensionCapabilitiesSnapshot = Object.freeze({
  scopeToken: '',
  scopeMatched: true,
  resolutionState: 'unsupported',
  capabilities: EMPTY_CAPABILITY_SET,
  response: null,
  error: null,
});

const isPanelLiteBuild = (): boolean =>
  typeof __PANEL_LITE__ !== 'undefined' && Boolean(__PANEL_LITE__);

const readErrorStatus = (error: unknown): number | undefined => {
  if (!error || typeof error !== 'object') return undefined;
  if ('status' in error && typeof (error as { status?: unknown }).status === 'number') {
    return (error as { status: number }).status;
  }
  const response = (error as { response?: { status?: unknown } }).response;
  if (response && typeof response.status === 'number') {
    return response.status;
  }
  return undefined;
};

const isAbortError = (error: unknown): boolean =>
  Boolean(
    error &&
      typeof error === 'object' &&
      ((error as { name?: unknown }).name === 'AbortError' ||
        (error as { name?: unknown }).name === 'CanceledError' ||
        (error as { code?: unknown }).code === 'ERR_CANCELED')
  );

type ClassifiedCapabilitiesResponse =
  | {
      resolutionState: 'ready';
      response: ExtensionCapabilitiesResponse;
      capabilities: ReadonlySet<ExtensionCapabilityKey>;
    }
  | {
      resolutionState: 'unsupported';
      response: ExtensionCapabilitiesResponse;
      capabilities: ReadonlySet<ExtensionCapabilityKey>;
    }
  | {
      resolutionState: 'error';
      response: ExtensionCapabilitiesResponse | null;
      capabilities: ReadonlySet<ExtensionCapabilityKey>;
      error: Error;
    };

function classifyCapabilitiesResponse(raw: unknown): ClassifiedCapabilitiesResponse {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
    return {
      resolutionState: 'error',
      response: null,
      capabilities: EMPTY_CAPABILITY_SET,
      error: new Error('Malformed extension capabilities response'),
    };
  }

  const candidate = raw as Partial<ExtensionCapabilitiesResponse>;
  if (candidate.capabilities !== undefined && !Array.isArray(candidate.capabilities)) {
    return {
      resolutionState: 'error',
      response: null,
      capabilities: EMPTY_CAPABILITY_SET,
      error: new Error('Malformed extension capabilities list'),
    };
  }
  if (
    Array.isArray(candidate.capabilities) &&
    candidate.capabilities.some((item) => typeof item !== 'string')
  ) {
    return {
      resolutionState: 'error',
      response: null,
      capabilities: EMPTY_CAPABILITY_SET,
      error: new Error('Malformed extension capabilities entries'),
    };
  }

  if (candidate.status === 'unsupported') {
    return {
      resolutionState: 'unsupported',
      response: {
        ...candidate,
        status: 'unsupported',
        supported: false,
        writable: false,
        capabilities: [],
      },
      capabilities: EMPTY_CAPABILITY_SET,
    };
  }

  if (candidate.status === 'trial_hold_uninitialized') {
    return {
      resolutionState: 'error',
      response: {
        ...candidate,
        status: 'trial_hold_uninitialized',
        supported: false,
        writable: false,
        capabilities: [],
      },
      capabilities: EMPTY_CAPABILITY_SET,
      error: new Error('Extension capabilities unavailable during trial hold initialization'),
    };
  }

  if (typeof candidate.supported !== 'boolean') {
    return {
      resolutionState: 'error',
      response: null,
      capabilities: EMPTY_CAPABILITY_SET,
      error: new Error('Malformed extension capabilities payload'),
    };
  }

  if (candidate.status !== undefined && candidate.status !== 'ok') {
    return {
      resolutionState: 'error',
      response: null,
      capabilities: EMPTY_CAPABILITY_SET,
      error: new Error(`Unexpected extension capabilities status: ${String(candidate.status)}`),
    };
  }

  if (!candidate.supported) {
    return {
      resolutionState: 'unsupported',
      response: {
        ...candidate,
        status: candidate.status ?? 'unsupported',
        supported: false,
        writable: false,
        capabilities: [],
      },
      capabilities: EMPTY_CAPABILITY_SET,
    };
  }

  if (!Array.isArray(candidate.capabilities)) {
    return {
      resolutionState: 'error',
      response: null,
      capabilities: EMPTY_CAPABILITY_SET,
      error: new Error('Missing extension capabilities array'),
    };
  }

  const normalizedResponse: ExtensionCapabilitiesResponse = {
    ...candidate,
    supported: true,
    writable: Boolean(candidate.writable),
    capabilities: [...candidate.capabilities],
  };

  return {
    resolutionState: 'ready',
    response: normalizedResponse,
    capabilities:
      normalizedResponse.capabilities.length > 0
        ? new Set(normalizedResponse.capabilities)
        : EMPTY_CAPABILITY_SET,
  };
}

/**
 * Dual-runtime group policy write gating (Correction #4 / V03 / V32):
 * - Full Web: MUST gate on Manager's explicit `allowed_actions` containing `'group_write'`
 *   (if `allowed_actions` is omitted by an older Manager, group writes stay disabled)
 *   plus CPA `group_routing_v1` and `group_binding_guard_v1`.
 * - Panel Lite: gates on CPA `group_routing_v1` + `group_binding_guard_v1` + persisted identity
 *   (`server_id` and `boot_id`), never requiring Manager-only `allowed_actions` or `connection_epoch`.
 */
export function resolveCanWriteGroupPolicyForRuntime(
  runtimeMode: ExtensionRuntimeMode,
  response: ExtensionCapabilitiesResponse | null
): boolean {
  if (!response || !response.supported) return false;
  if (response.status === 'trial_hold_uninitialized') return false;
  const caps = new Set(response.capabilities ?? []);
  if (!caps.has('group_routing_v1') || !caps.has('group_binding_guard_v1')) {
    return false;
  }

  if (runtimeMode === 'panel_lite') {
    if (response.identity_persisted === false) return false;
    return Boolean(response.server_id?.trim() && response.boot_id?.trim());
  }

  // Full Web: strictly require Manager `allowed_actions` containing `group_write`.
  if (!response.writable) return false;
  if (!Array.isArray(response.allowed_actions)) return false;
  return response.allowed_actions.includes('group_write');
}

type CapabilityStoreKind = 'query' | 'pending' | 'unsupported';

interface CapabilityStoreRecord {
  kind: CapabilityStoreKind;
  /** Non-sensitive connection key (hashed credential + client epoch, never plaintext secret). */
  cacheKey: string;
  /** Shared connection base key (`clientEpoch + credHash`) so non-querying consumers do not clobber active query state. */
  connectionAuthKey: string;
  scopeToken: string;
  resolutionState: ExtensionCapabilitiesResolutionState;
  response: ExtensionCapabilitiesResponse | null;
  capabilities: ReadonlySet<ExtensionCapabilityKey>;
  error: Error | null;
  requestSeq: number;
  inFlightAbortController: AbortController | null;
  inFlightPromise: Promise<void> | null;
  snapshot: ExtensionCapabilitiesSnapshot;
}

let activeRecord: CapabilityStoreRecord | null = null;
let scopeTokenSequence = 0;
let lastSyncedV8OpenAIKeyHeadersSupported: boolean | null = null;
const storeListeners = new Set<() => void>();
const consumersByCacheKey = new Map<string, Set<symbol>>();

function createFrozenSnapshot(record: {
  scopeToken: string;
  resolutionState: ExtensionCapabilitiesResolutionState;
  capabilities: ReadonlySet<ExtensionCapabilityKey>;
  response: ExtensionCapabilitiesResponse | null;
  error: Error | null;
}): ExtensionCapabilitiesSnapshot {
  return Object.freeze({
    scopeToken: record.scopeToken,
    scopeMatched: true,
    resolutionState: record.resolutionState,
    capabilities: record.capabilities,
    response: record.response,
    error: record.error,
  });
}

function nextScopeToken(): string {
  scopeTokenSequence += 1;
  return `capscope:${scopeTokenSequence}`;
}

function emitStoreChange(): void {
  for (const listener of [...storeListeners]) {
    listener();
  }
}

/**
 * Single global sync point for `setV8OpenAIKeyHeadersSupported` so multiple mounted
 * capability consumers never race or overwrite the flag with stale/disabled values.
 */
function syncV8OpenAIKeyHeadersSupport(record: CapabilityStoreRecord | null): void {
  const nextSupported = Boolean(
    record &&
      record.resolutionState === 'ready' &&
      record.capabilities.has('key_headers_v1')
  );
  if (lastSyncedV8OpenAIKeyHeadersSupported === nextSupported) {
    return;
  }
  lastSyncedV8OpenAIKeyHeadersSupported = nextSupported;
  setV8OpenAIKeyHeadersSupported(nextSupported);
}

function setActiveRecord(next: CapabilityStoreRecord | null): void {
  if (activeRecord && activeRecord !== next) {
    activeRecord.inFlightAbortController?.abort();
    activeRecord.inFlightAbortController = null;
    activeRecord.inFlightPromise = null;
  }
  activeRecord = next;
  syncV8OpenAIKeyHeadersSupport(activeRecord);
  emitStoreChange();
}

function updateActiveRecordFields(
  target: CapabilityStoreRecord,
  patch: {
    resolutionState: ExtensionCapabilitiesResolutionState;
    response: ExtensionCapabilitiesResponse | null;
    capabilities: ReadonlySet<ExtensionCapabilityKey>;
    error: Error | null;
    inFlightAbortController?: AbortController | null;
    inFlightPromise?: Promise<void> | null;
  }
): void {
  if (activeRecord !== target) return;
  target.resolutionState = patch.resolutionState;
  target.response = patch.response;
  target.capabilities = patch.capabilities;
  target.error = patch.error;
  if ('inFlightAbortController' in patch) {
    target.inFlightAbortController = patch.inFlightAbortController ?? null;
  }
  if ('inFlightPromise' in patch) {
    target.inFlightPromise = patch.inFlightPromise ?? null;
  }
  target.snapshot = createFrozenSnapshot(target);
  syncV8OpenAIKeyHeadersSupport(target);
  emitStoreChange();
}

function activateConnectionScope(options: {
  kind: CapabilityStoreKind;
  cacheKey: string;
  connectionAuthKey: string;
  initialResolutionState: ExtensionCapabilitiesResolutionState;
}): CapabilityStoreRecord {
  if (activeRecord && activeRecord.cacheKey === options.cacheKey) {
    return activeRecord;
  }
  const scopeToken = nextScopeToken();
  const next: CapabilityStoreRecord = {
    kind: options.kind,
    cacheKey: options.cacheKey,
    connectionAuthKey: options.connectionAuthKey,
    scopeToken,
    resolutionState: options.initialResolutionState,
    response: null,
    capabilities: EMPTY_CAPABILITY_SET,
    error: null,
    requestSeq: 0,
    inFlightAbortController: null,
    inFlightPromise: null,
    snapshot: createFrozenSnapshot({
      scopeToken,
      resolutionState: options.initialResolutionState,
      capabilities: EMPTY_CAPABILITY_SET,
      response: null,
      error: null,
    }),
  };
  setActiveRecord(next);
  return next;
}

function startCapabilityFetch(
  record: CapabilityStoreRecord,
  fetcher: (signal: AbortSignal) => Promise<ExtensionCapabilitiesResponse>,
  options?: { forceRefresh?: boolean }
): Promise<void> {
  const forceRefresh = options?.forceRefresh === true;
  if (!forceRefresh && record.inFlightPromise) {
    return record.inFlightPromise;
  }
  if (!forceRefresh && record.resolutionState !== 'loading') {
    return Promise.resolve();
  }

  record.inFlightAbortController?.abort();
  const controller = new AbortController();
  const requestSeq = (record.requestSeq += 1);
  record.inFlightAbortController = controller;

  if (forceRefresh || record.resolutionState !== 'loading') {
    updateActiveRecordFields(record, {
      resolutionState: 'loading',
      response: null,
      capabilities: EMPTY_CAPABILITY_SET,
      error: null,
      inFlightAbortController: controller,
      inFlightPromise: null,
    });
  }

  const fetchPromise = (async () => {
    try {
      const rawResponse = await fetcher(controller.signal);
      if (
        controller.signal.aborted ||
        activeRecord !== record ||
        record.requestSeq !== requestSeq
      ) {
        return;
      }
      const classified = classifyCapabilitiesResponse(rawResponse);
      if (classified.resolutionState === 'ready') {
        updateActiveRecordFields(record, {
          resolutionState: 'ready',
          response: classified.response,
          capabilities: classified.capabilities,
          error: null,
          inFlightAbortController: null,
          inFlightPromise: null,
        });
      } else if (classified.resolutionState === 'unsupported') {
        updateActiveRecordFields(record, {
          resolutionState: 'unsupported',
          response: classified.response,
          capabilities: EMPTY_CAPABILITY_SET,
          error: null,
          inFlightAbortController: null,
          inFlightPromise: null,
        });
      } else {
        updateActiveRecordFields(record, {
          resolutionState: 'error',
          response: classified.response,
          capabilities: EMPTY_CAPABILITY_SET,
          error: classified.error,
          inFlightAbortController: null,
          inFlightPromise: null,
        });
      }
    } catch (err: unknown) {
      if (
        controller.signal.aborted ||
        isAbortError(err) ||
        activeRecord !== record ||
        record.requestSeq !== requestSeq
      ) {
        return;
      }
      const status = readErrorStatus(err);
      if (status === 404 || status === 501) {
        updateActiveRecordFields(record, {
          resolutionState: 'unsupported',
          response: { ...UNSUPPORTED_CAPABILITIES_RESPONSE },
          capabilities: EMPTY_CAPABILITY_SET,
          error: null,
          inFlightAbortController: null,
          inFlightPromise: null,
        });
        return;
      }
      updateActiveRecordFields(record, {
        resolutionState: 'error',
        response: null,
        capabilities: EMPTY_CAPABILITY_SET,
        error: err instanceof Error ? err : new Error(String(err || 'Capability probe failed')),
        inFlightAbortController: null,
        inFlightPromise: null,
      });
    }
  })();

  record.inFlightPromise = fetchPromise;
  return fetchPromise;
}

function subscribeCapabilityStore(listener: () => void): () => void {
  storeListeners.add(listener);
  return () => {
    storeListeners.delete(listener);
  };
}

function getCurrentStoreSnapshot(): ExtensionCapabilitiesSnapshot {
  return activeRecord ? activeRecord.snapshot : DEFAULT_UNSUPPORTED_SNAPSHOT;
}

/**
 * Synchronously reads the active connection-scoped capability snapshot for pre-submit
 * verification. When `expectedScopeToken` is provided and no longer matches the active
 * connection (e.g. after a server switch or disconnect), returns `scopeMatched: false`
 * with fail-closed `resolutionState: 'loading'` and an empty capability set.
 */
export function getLatestCapabilitySnapshot(
  expectedScopeToken?: string
): ExtensionCapabilitiesSnapshot {
  if (!activeRecord) {
    if (expectedScopeToken !== undefined && expectedScopeToken !== '') {
      return {
        scopeToken: '',
        scopeMatched: false,
        resolutionState: 'loading',
        capabilities: EMPTY_CAPABILITY_SET,
        response: null,
        error: null,
      };
    }
    return DEFAULT_UNSUPPORTED_SNAPSHOT;
  }

  if (expectedScopeToken !== undefined && activeRecord.scopeToken !== expectedScopeToken) {
    return {
      scopeToken: activeRecord.scopeToken,
      scopeMatched: false,
      resolutionState: 'loading',
      capabilities: EMPTY_CAPABILITY_SET,
      response: null,
      error: null,
    };
  }

  return activeRecord.snapshot;
}

/**
 * Read-only subscriber for components/hooks that need the active connection's
 * 4-state capability machine without spawning duplicate capability requests or
 * touching the `key_headers_v1` global flag.
 */
export function useExtensionCapabilitiesSnapshot(): ExtensionCapabilitiesSnapshot {
  return useSyncExternalStore(
    subscribeCapabilityStore,
    getCurrentStoreSnapshot,
    getCurrentStoreSnapshot
  );
}

/** Test-only helper to reset the module-level capability cache and listeners. */
export function resetExtensionCapabilitiesCacheForTests(): void {
  activeRecord?.inFlightAbortController?.abort();
  activeRecord = null;
  consumersByCacheKey.clear();
  scopeTokenSequence = 0;
  lastSyncedV8OpenAIKeyHeadersSupported = null;
  setV8OpenAIKeyHeadersSupported(false);
  emitStoreChange();
}

/** Test-only helper to seed the module-level capability state machine deterministically. */
export function setExtensionCapabilitiesSnapshotForTests(options: {
  scopeToken?: string;
  cacheKey?: string;
  resolutionState: ExtensionCapabilitiesResolutionState;
  capabilities?: readonly ExtensionCapabilityKey[] | ReadonlySet<ExtensionCapabilityKey>;
  response?: ExtensionCapabilitiesResponse | null;
  error?: Error | null;
}): string {
  const scopeToken = options.scopeToken ?? nextScopeToken();
  const cacheKey = options.cacheKey ?? `test\u001f${scopeToken}`;
  const capabilitySet: ReadonlySet<ExtensionCapabilityKey> =
    options.capabilities instanceof Set
      ? new Set(options.capabilities)
      : Array.isArray(options.capabilities) && options.capabilities.length > 0
        ? new Set(options.capabilities)
        : EMPTY_CAPABILITY_SET;
  const response: ExtensionCapabilitiesResponse | null =
    options.response !== undefined
      ? options.response
      : options.resolutionState === 'ready'
        ? {
            status: 'ok',
            supported: true,
            writable: true,
            capabilities: Array.from(capabilitySet),
          }
        : options.resolutionState === 'unsupported'
          ? { ...UNSUPPORTED_CAPABILITIES_RESPONSE }
          : null;
  const record: CapabilityStoreRecord = {
    kind: options.resolutionState === 'unsupported' ? 'unsupported' : 'query',
    cacheKey,
    connectionAuthKey: cacheKey,
    scopeToken,
    resolutionState: options.resolutionState,
    response,
    capabilities: options.resolutionState === 'ready' ? capabilitySet : EMPTY_CAPABILITY_SET,
    error: options.error ?? null,
    requestSeq: 0,
    inFlightAbortController: null,
    inFlightPromise: null,
    snapshot: createFrozenSnapshot({
      scopeToken,
      resolutionState: options.resolutionState,
      capabilities: options.resolutionState === 'ready' ? capabilitySet : EMPTY_CAPABILITY_SET,
      response,
      error: options.error ?? null,
    }),
  };
  setActiveRecord(record);
  return scopeToken;
}

export function useExtensionCapabilities(options?: {
  enabled?: boolean;
  /**
   * When running in Panel Lite (no Manager service), allow direct CPA `/v8/management/extensions/capabilities`
   * probing. Enabled automatically in Panel Lite builds (`__PANEL_LITE__ === true`), opt-in otherwise
   * so external panel tests without Manager remain free of background extension requests.
   */
  allowDirectCpaCapabilities?: boolean;
}): ExtensionCapabilitiesState {
  const enabled = options?.enabled ?? true;
  const allowDirectCpa = options?.allowDirectCpaCapabilities ?? isPanelLiteBuild();
  const connectionStatus = useAuthStore((state) => state?.connectionStatus ?? 'disconnected');
  const apiBase = useAuthStore((state) => state?.apiBase ?? '');
  const managementKey = useAuthStore((state) => state?.managementKey ?? '');
  const {
    checking: availabilityChecking,
    managerServiceAvailable,
    managerServiceBase,
  } = usePanelFeatureAvailability();

  const runtimeMode: ExtensionRuntimeMode = managerServiceAvailable ? 'full_web' : 'panel_lite';

  const canQueryFullWeb =
    enabled &&
    !availabilityChecking &&
    connectionStatus === 'connected' &&
    managerServiceAvailable &&
    Boolean(managerServiceBase) &&
    Boolean(managementKey);

  const canQueryPanelLite =
    enabled &&
    !availabilityChecking &&
    !managerServiceAvailable &&
    allowDirectCpa &&
    connectionStatus === 'connected' &&
    Boolean(apiBase) &&
    Boolean(managementKey);

  const canQuery = canQueryFullWeb || canQueryPanelLite;
  const pendingAvailability = enabled && connectionStatus === 'connected' && availabilityChecking;
  const pendingConnecting = enabled && connectionStatus === 'connecting';

  // Cache key uses SHA-256 credential fingerprint + client connection epoch (zero plaintext secrets).
  const { connectionAuthKey, targetKind, targetCacheKey } = useMemo(() => {
    if (!enabled) {
      return {
        connectionAuthKey: '',
        targetKind: 'disabled' as const,
        targetCacheKey: '',
      };
    }
    const credHash = computeCredentialFingerprint(managementKey);
    const clientEpoch = getApiClientConnectionEpochSafe();
    const authKey = `${clientEpoch}\u001f${credHash}`;

    if (canQuery) {
      const base = runtimeMode === 'full_web' ? managerServiceBase : apiBase;
      return {
        connectionAuthKey: authKey,
        targetKind: 'query' as const,
        targetCacheKey: `${runtimeMode}\u001f${base}\u001f${clientEpoch}\u001f${credHash}`,
      };
    }
    if (pendingAvailability || pendingConnecting) {
      return {
        connectionAuthKey: authKey,
        targetKind: 'pending' as const,
        targetCacheKey: `pending\u001f${apiBase}\u001f${clientEpoch}\u001f${credHash}`,
      };
    }
    if (connectionStatus === 'connected') {
      return {
        connectionAuthKey: authKey,
        targetKind: 'unsupported' as const,
        targetCacheKey: `unsupported\u001f${apiBase}\u001f${clientEpoch}\u001f${credHash}`,
      };
    }
    return {
      connectionAuthKey: authKey,
      targetKind: 'cleared' as const,
      targetCacheKey: '',
    };
  }, [
    apiBase,
    canQuery,
    connectionStatus,
    enabled,
    managementKey,
    managerServiceBase,
    pendingAvailability,
    pendingConnecting,
    runtimeMode,
  ]);

  const consumerTokenRef = useRef<symbol | null>(null);
  if (consumerTokenRef.current === null) {
    consumerTokenRef.current = Symbol('extension-capabilities-consumer');
  }

  const storeSnapshot = useSyncExternalStore(
    subscribeCapabilityStore,
    getCurrentStoreSnapshot,
    getCurrentStoreSnapshot
  );

  const fetchCapabilitiesForMode = useCallback(
    (signal: AbortSignal): Promise<ExtensionCapabilitiesResponse> => {
      if (runtimeMode === 'full_web') {
        return extensionsApi.getCapabilities(managerServiceBase, managementKey, signal);
      }
      return extensionsApi.getDirectCpaCapabilities(signal);
    },
    [managementKey, managerServiceBase, runtimeMode]
  );

  const fetchCapabilitiesForModeRef = useRef(fetchCapabilitiesForMode);
  fetchCapabilitiesForModeRef.current = fetchCapabilitiesForMode;

  useLayoutEffect(() => {
    if (targetKind === 'disabled') {
      return;
    }

    if (targetKind === 'cleared') {
      if (activeRecord !== null) {
        setActiveRecord(null);
      }
      return;
    }

    if (targetKind === 'pending') {
      activateConnectionScope({
        kind: 'pending',
        cacheKey: targetCacheKey,
        connectionAuthKey,
        initialResolutionState: 'loading',
      });
      return;
    }

    if (targetKind === 'unsupported') {
      // Do not clobber an active query record owned by another consumer on the same connection.
      if (
        activeRecord &&
        activeRecord.kind === 'query' &&
        activeRecord.connectionAuthKey === connectionAuthKey
      ) {
        return;
      }
      activateConnectionScope({
        kind: 'unsupported',
        cacheKey: targetCacheKey,
        connectionAuthKey,
        initialResolutionState: 'unsupported',
      });
      return;
    }

    const consumerToken = consumerTokenRef.current!;
    let consumers = consumersByCacheKey.get(targetCacheKey);
    if (!consumers) {
      consumers = new Set();
      consumersByCacheKey.set(targetCacheKey, consumers);
    }
    consumers.add(consumerToken);

    const record = activateConnectionScope({
      kind: 'query',
      cacheKey: targetCacheKey,
      connectionAuthKey,
      initialResolutionState: 'loading',
    });

    if (record.resolutionState === 'loading' && !record.inFlightPromise) {
      void startCapabilityFetch(record, (signal) => fetchCapabilitiesForModeRef.current(signal));
    }

    return () => {
      const currentConsumers = consumersByCacheKey.get(targetCacheKey);
      if (currentConsumers) {
        currentConsumers.delete(consumerToken);
        if (currentConsumers.size === 0) {
          consumersByCacheKey.delete(targetCacheKey);
          if (
            activeRecord &&
            activeRecord.cacheKey === targetCacheKey &&
            activeRecord.inFlightAbortController
          ) {
            activeRecord.inFlightAbortController.abort();
            activeRecord.inFlightAbortController = null;
            activeRecord.inFlightPromise = null;
          }
        }
      }
    };
  }, [connectionAuthKey, targetCacheKey, targetKind]);

  const refresh = useCallback(async () => {
    if (!canQuery || !targetCacheKey) {
      return;
    }
    const record = activateConnectionScope({
      kind: 'query',
      cacheKey: targetCacheKey,
      connectionAuthKey,
      initialResolutionState: 'loading',
    });
    await startCapabilityFetch(
      record,
      (signal) => fetchCapabilitiesForModeRef.current(signal),
      { forceRefresh: true }
    );
  }, [canQuery, connectionAuthKey, targetCacheKey]);

  const matchesCurrentScope = Boolean(
    enabled &&
      activeRecord &&
      ((targetKind === 'query' && activeRecord.cacheKey === targetCacheKey) ||
        (targetKind === 'pending' && activeRecord.cacheKey === targetCacheKey) ||
        (targetKind === 'unsupported' &&
          (activeRecord.cacheKey === targetCacheKey ||
            (activeRecord.kind === 'query' &&
              activeRecord.connectionAuthKey === connectionAuthKey))))
  );

  const resolutionState: ExtensionCapabilitiesResolutionState = !enabled
    ? 'unsupported'
    : targetKind === 'pending'
      ? 'loading'
      : targetKind === 'cleared'
        ? 'unsupported'
        : matchesCurrentScope
          ? storeSnapshot.resolutionState
          : targetKind === 'query'
            ? 'loading'
            : 'unsupported';

  const effectiveScopeToken = matchesCurrentScope ? storeSnapshot.scopeToken : '';
  const effectiveResponse =
    matchesCurrentScope && (resolutionState === 'ready' || resolutionState === 'unsupported' || storeSnapshot.response?.status === 'trial_hold_uninitialized')
      ? storeSnapshot.response
      : null;
  const effectiveError = matchesCurrentScope ? storeSnapshot.error : null;

  const capabilitySet = useMemo<ReadonlySet<ExtensionCapabilityKey>>(() => {
    if (resolutionState !== 'ready' || !matchesCurrentScope) {
      return EMPTY_CAPABILITY_SET;
    }
    return storeSnapshot.capabilities;
  }, [matchesCurrentScope, resolutionState, storeSnapshot.capabilities]);

  const hasAllowedActionsField = Array.isArray(effectiveResponse?.allowed_actions);

  const allowedActions = useMemo<ReadonlySet<string>>(() => {
    if (
      resolutionState !== 'ready' ||
      !Array.isArray(effectiveResponse?.allowed_actions) ||
      effectiveResponse.allowed_actions.length === 0
    ) {
      return EMPTY_ACTION_SET;
    }
    return new Set(effectiveResponse.allowed_actions);
  }, [effectiveResponse, resolutionState]);

  const hasCapability = useCallback(
    (key: ExtensionCapabilityKey) => capabilitySet.has(key),
    [capabilitySet]
  );

  const hasAllowedAction = useCallback(
    (action: ExtensionAllowedAction | string) =>
      hasAllowedActionsField && allowedActions.has(action),
    [allowedActions, hasAllowedActionsField]
  );

  const hasKeyHeadersV1 = capabilitySet.has('key_headers_v1');
  const hasExcludedModelsOverrideV1 = capabilitySet.has('excluded_models_override_v1');
  const hasSubscriptionSessionHeadersV1 = capabilitySet.has('subscription_session_headers_v1');

  const canWriteGroupPolicy = useMemo(
    () =>
      resolutionState === 'ready'
        ? resolveCanWriteGroupPolicyForRuntime(runtimeMode, effectiveResponse)
        : false,
    [effectiveResponse, resolutionState, runtimeMode]
  );

  return {
    checking: enabled && (availabilityChecking || resolutionState === 'loading'),
    resolutionState,
    scopeToken: effectiveScopeToken,
    capabilityError: effectiveError,
    runtimeMode,
    managerServiceAvailable,
    managerServiceBase,
    supported: resolutionState === 'ready' && Boolean(effectiveResponse?.supported),
    writable: resolutionState === 'ready' && Boolean(effectiveResponse?.writable),
    canWriteGroupPolicy,
    trialHold: effectiveResponse?.status === 'trial_hold_uninitialized',
    readOnlyReason: effectiveResponse?.read_only_reason ?? '',
    writeMode: effectiveResponse?.write_mode,
    serverId: effectiveResponse?.server_id ?? '',
    bootId: effectiveResponse?.boot_id ?? '',
    connectionEpoch: effectiveResponse?.connection_epoch,
    connectionEpochStr: effectiveResponse?.connection_epoch_str,
    lastConfirmedAtMs: effectiveResponse?.last_confirmed_at_ms,
    pendingReconcileCount: effectiveResponse?.pending_reconcile_count ?? 0,
    capabilities: capabilitySet,
    hasCapability,
    allowedActions,
    hasAllowedActionsField,
    hasAllowedAction,
    hasGroupRoutingV1: capabilitySet.has('group_routing_v1'),
    hasGroupBindingGuardV1: capabilitySet.has('group_binding_guard_v1'),
    hasQuotaReadV1: capabilitySet.has('quota_read_v1'),
    hasRuntimeLeaseV1: capabilitySet.has('runtime_lease_v1'),
    hasLeaseGuardV1: capabilitySet.has('lease_guard_v1'),
    hasDiagnosticRunV1: capabilitySet.has('diagnostic_run_v1'),
    hasDiagnosticBindingV1: capabilitySet.has('diagnostic_binding_v1'),
    hasKeyHeadersV1,
    hasExcludedModelsOverrideV1,
    hasSubscriptionSessionHeadersV1,
    response: effectiveResponse,
    refresh,
  };
}
