import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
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
  useMonotonicScopeGeneration,
} from '@/utils/connectionScopeGeneration';

export type ExtensionRuntimeMode = 'full_web' | 'panel_lite';

export interface ExtensionCapabilitiesState {
  checking: boolean;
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
  response: ExtensionCapabilitiesResponse | null;
  refresh: () => Promise<void>;
}

const EMPTY_CAPABILITY_SET: ReadonlySet<ExtensionCapabilityKey> = new Set();
const EMPTY_ACTION_SET: ReadonlySet<string> = new Set();

const isPanelLiteBuild = (): boolean =>
  typeof __PANEL_LITE__ !== 'undefined' && Boolean(__PANEL_LITE__);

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

type CachedCapabilitiesEntry = {
  /** Non-sensitive cache key (hashed credential + connection epoch, never plaintext secret). */
  cacheKey: string;
  response: ExtensionCapabilitiesResponse;
};

let cachedCapabilities: CachedCapabilitiesEntry | null = null;

/** Test-only helper to reset the module-level capability cache. */
export function resetExtensionCapabilitiesCacheForTests(): void {
  cachedCapabilities = null;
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
  const connectionStatus = useAuthStore((state) => state.connectionStatus);
  const apiBase = useAuthStore((state) => state.apiBase ?? '');
  const managementKey = useAuthStore((state) => state.managementKey);
  const {
    checking: availabilityChecking,
    managerServiceAvailable,
    managerServiceBase,
  } = usePanelFeatureAvailability();

  const runtimeMode: ExtensionRuntimeMode = managerServiceAvailable ? 'full_web' : 'panel_lite';

  const canQueryFullWeb =
    enabled &&
    connectionStatus === 'connected' &&
    managerServiceAvailable &&
    Boolean(managerServiceBase) &&
    Boolean(managementKey);

  const canQueryPanelLite =
    enabled &&
    !managerServiceAvailable &&
    allowDirectCpa &&
    connectionStatus === 'connected' &&
    Boolean(apiBase) &&
    Boolean(managementKey);

  const canQuery = canQueryFullWeb || canQueryPanelLite;

  const { scopeGeneration, scopeToken, generationRef } = useMonotonicScopeGeneration(
    [runtimeMode, canQuery, managerServiceBase, apiBase, connectionStatus],
    managementKey
  );

  // Cache key uses SHA-256 credential fingerprint + client connection epoch (zero plaintext secrets).
  const cacheKey = useMemo(() => {
    if (!canQuery) return '';
    const credHash = computeCredentialFingerprint(managementKey);
    const clientEpoch = getApiClientConnectionEpochSafe();
    const base = runtimeMode === 'full_web' ? managerServiceBase : apiBase;
    return `${runtimeMode}\u001f${base}\u001f${clientEpoch}\u001f${credHash}`;
  }, [apiBase, canQuery, managementKey, managerServiceBase, runtimeMode]);

  const hasCachedForScope = Boolean(cacheKey && cachedCapabilities?.cacheKey === cacheKey);

  const [state, setState] = useState<{
    scopeToken: string;
    loading: boolean;
    response: ExtensionCapabilitiesResponse | null;
  }>({
    scopeToken: '',
    loading: false,
    response: null,
  });

  const requestSeqRef = useRef(0);
  const abortControllerRef = useRef<AbortController | null>(null);

  const fetchCapabilitiesForMode = useCallback(
    (signal: AbortSignal): Promise<ExtensionCapabilitiesResponse> => {
      if (runtimeMode === 'full_web') {
        return extensionsApi.getCapabilities(managerServiceBase, managementKey, signal);
      }
      return extensionsApi.getDirectCpaCapabilities(signal);
    },
    [managementKey, managerServiceBase, runtimeMode]
  );

  const refresh = useCallback(async () => {
    if (!canQuery || !cacheKey) {
      abortControllerRef.current?.abort();
      return;
    }

    const capturedGen = generationRef.current;
    const capturedScopeToken = scopeToken;
    const requestSeq = (requestSeqRef.current += 1);
    abortControllerRef.current?.abort();
    const controller = new AbortController();
    abortControllerRef.current = controller;

    setState((prev) =>
      prev.scopeToken === capturedScopeToken
        ? { ...prev, loading: true }
        : { scopeToken: capturedScopeToken, loading: true, response: null }
    );

    try {
      const response = await fetchCapabilitiesForMode(controller.signal);
      if (
        controller.signal.aborted ||
        requestSeqRef.current !== requestSeq ||
        generationRef.current !== capturedGen
      ) {
        return;
      }
      cachedCapabilities = { cacheKey, response };
      setState({ scopeToken: capturedScopeToken, loading: false, response });
    } catch {
      if (
        controller.signal.aborted ||
        requestSeqRef.current !== requestSeq ||
        generationRef.current !== capturedGen
      ) {
        return;
      }
      setState((prev) => ({
        scopeToken: capturedScopeToken,
        loading: false,
        response:
          prev.scopeToken === capturedScopeToken && prev.response
            ? prev.response
            : { ...UNSUPPORTED_CAPABILITIES_RESPONSE },
      }));
    }
  }, [cacheKey, canQuery, fetchCapabilitiesForMode, generationRef, scopeToken]);

  useEffect(() => {
    if (!canQuery || !cacheKey) {
      abortControllerRef.current?.abort();
      return;
    }
    if (cachedCapabilities?.cacheKey === cacheKey) {
      return;
    }

    const capturedGen = scopeGeneration;
    const capturedScopeToken = scopeToken;
    const requestSeq = (requestSeqRef.current += 1);
    abortControllerRef.current?.abort();
    const controller = new AbortController();
    abortControllerRef.current = controller;

    fetchCapabilitiesForMode(controller.signal)
      .then((response) => {
        if (
          controller.signal.aborted ||
          requestSeqRef.current !== requestSeq ||
          generationRef.current !== capturedGen
        ) {
          return;
        }
        cachedCapabilities = { cacheKey, response };
        setState({ scopeToken: capturedScopeToken, loading: false, response });
      })
      .catch(() => {
        if (
          controller.signal.aborted ||
          requestSeqRef.current !== requestSeq ||
          generationRef.current !== capturedGen
        ) {
          return;
        }
        setState((prev) => ({
          scopeToken: capturedScopeToken,
          loading: false,
          response:
            prev.scopeToken === capturedScopeToken && prev.response
              ? prev.response
              : { ...UNSUPPORTED_CAPABILITIES_RESPONSE },
        }));
      });

    return () => {
      controller.abort();
    };
  }, [cacheKey, canQuery, fetchCapabilitiesForMode, generationRef, scopeGeneration, scopeToken]);

  const effectiveResponse = useMemo(() => {
    if (!canQuery || !cacheKey) return null;
    if (state.scopeToken === scopeToken && state.response) {
      return state.response;
    }
    if (hasCachedForScope && cachedCapabilities?.cacheKey === cacheKey) {
      return cachedCapabilities.response;
    }
    return null;
  }, [cacheKey, canQuery, hasCachedForScope, scopeToken, state.response, state.scopeToken]);

  const effectiveLoading =
    canQuery && !hasCachedForScope && (state.scopeToken !== scopeToken || state.loading);

  const capabilitySet = useMemo<ReadonlySet<ExtensionCapabilityKey>>(() => {
    if (!effectiveResponse?.capabilities?.length) {
      return EMPTY_CAPABILITY_SET;
    }
    return new Set(effectiveResponse.capabilities);
  }, [effectiveResponse]);

  const hasAllowedActionsField = Array.isArray(effectiveResponse?.allowed_actions);

  const allowedActions = useMemo<ReadonlySet<string>>(() => {
    if (!Array.isArray(effectiveResponse?.allowed_actions) || effectiveResponse.allowed_actions.length === 0) {
      return EMPTY_ACTION_SET;
    }
    return new Set(effectiveResponse.allowed_actions);
  }, [effectiveResponse]);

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

  useEffect(() => {
    setV8OpenAIKeyHeadersSupported(hasKeyHeadersV1);
  }, [hasKeyHeadersV1]);

  const canWriteGroupPolicy = useMemo(
    () => resolveCanWriteGroupPolicyForRuntime(runtimeMode, effectiveResponse),
    [effectiveResponse, runtimeMode]
  );

  return {
    checking: availabilityChecking || effectiveLoading,
    runtimeMode,
    managerServiceAvailable,
    managerServiceBase,
    supported: Boolean(effectiveResponse?.supported),
    writable: Boolean(effectiveResponse?.writable),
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
    response: effectiveResponse,
    refresh,
  };
}
