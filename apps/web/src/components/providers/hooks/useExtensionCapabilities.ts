import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { usePanelFeatureAvailability } from '@/hooks/usePanelFeatureAvailability';
import {
  extensionsApi,
  setV8OpenAIKeyHeadersSupported,
  UNSUPPORTED_CAPABILITIES_RESPONSE,
} from '@/services/api/extensions';
import { useAuthStore } from '@/stores';
import type {
  ExtensionCapabilitiesResponse,
  ExtensionCapabilityKey,
} from '@/types';

export interface ExtensionCapabilitiesState {
  checking: boolean;
  managerServiceAvailable: boolean;
  managerServiceBase: string;
  supported: boolean;
  writable: boolean;
  trialHold: boolean;
  readOnlyReason: string;
  capabilities: ReadonlySet<ExtensionCapabilityKey>;
  hasCapability: (key: ExtensionCapabilityKey) => boolean;
  hasGroupRoutingV1: boolean;
  hasQuotaReadV1: boolean;
  hasRuntimeLeaseV1: boolean;
  hasDiagnosticRunV1: boolean;
  hasKeyHeadersV1: boolean;
  response: ExtensionCapabilitiesResponse | null;
  refresh: () => Promise<void>;
}

const EMPTY_CAPABILITY_SET: ReadonlySet<ExtensionCapabilityKey> = new Set();

type CachedCapabilitiesEntry = {
  scopeKey: string;
  response: ExtensionCapabilitiesResponse;
};

let cachedCapabilities: CachedCapabilitiesEntry | null = null;

/** 仅用于单测重置模块级能力位缓存。 */
export function resetExtensionCapabilitiesCacheForTests(): void {
  cachedCapabilities = null;
}

export function useExtensionCapabilities(options?: {
  enabled?: boolean;
}): ExtensionCapabilitiesState {
  const enabled = options?.enabled ?? true;
  const connectionStatus = useAuthStore((state) => state.connectionStatus);
  const managementKey = useAuthStore((state) => state.managementKey);
  const {
    checking: availabilityChecking,
    managerServiceAvailable,
    managerServiceBase,
  } = usePanelFeatureAvailability();

  const canQuery =
    enabled &&
    connectionStatus === 'connected' &&
    managerServiceAvailable &&
    Boolean(managerServiceBase) &&
    Boolean(managementKey);

  const scopeKey = canQuery ? `${managerServiceBase}\u001f${managementKey}` : '';
  const hasCachedForScope = Boolean(scopeKey && cachedCapabilities?.scopeKey === scopeKey);

  const [state, setState] = useState<{
    scopeKey: string;
    loading: boolean;
    response: ExtensionCapabilitiesResponse | null;
  }>({
    scopeKey: '',
    loading: false,
    response: null,
  });

  const requestSeqRef = useRef(0);
  const abortControllerRef = useRef<AbortController | null>(null);

  const refresh = useCallback(async () => {
    if (!canQuery || !scopeKey) {
      abortControllerRef.current?.abort();
      return;
    }

    const requestSeq = (requestSeqRef.current += 1);
    abortControllerRef.current?.abort();
    const controller = new AbortController();
    abortControllerRef.current = controller;

    setState((prev) =>
      prev.scopeKey === scopeKey
        ? { ...prev, loading: true }
        : { scopeKey, loading: true, response: null }
    );

    try {
      const response = await extensionsApi.getCapabilities(
        managerServiceBase,
        managementKey,
        controller.signal
      );
      if (controller.signal.aborted || requestSeqRef.current !== requestSeq) {
        return;
      }
      cachedCapabilities = { scopeKey, response };
      setState({ scopeKey, loading: false, response });
    } catch {
      if (controller.signal.aborted || requestSeqRef.current !== requestSeq) {
        return;
      }
      setState((prev) => ({
        scopeKey,
        loading: false,
        response:
          prev.scopeKey === scopeKey && prev.response
            ? prev.response
            : { ...UNSUPPORTED_CAPABILITIES_RESPONSE },
      }));
    }
  }, [canQuery, managementKey, managerServiceBase, scopeKey]);

  useEffect(() => {
    if (!canQuery || !scopeKey) {
      abortControllerRef.current?.abort();
      return;
    }
    if (cachedCapabilities?.scopeKey === scopeKey) {
      return;
    }

    const requestSeq = (requestSeqRef.current += 1);
    abortControllerRef.current?.abort();
    const controller = new AbortController();
    abortControllerRef.current = controller;

    extensionsApi
      .getCapabilities(managerServiceBase, managementKey, controller.signal)
      .then((response) => {
        if (controller.signal.aborted || requestSeqRef.current !== requestSeq) {
          return;
        }
        cachedCapabilities = { scopeKey, response };
        setState({ scopeKey, loading: false, response });
      })
      .catch(() => {
        if (controller.signal.aborted || requestSeqRef.current !== requestSeq) {
          return;
        }
        setState((prev) => ({
          scopeKey,
          loading: false,
          response:
            prev.scopeKey === scopeKey && prev.response
              ? prev.response
              : { ...UNSUPPORTED_CAPABILITIES_RESPONSE },
        }));
      });

    return () => {
      controller.abort();
    };
  }, [canQuery, managementKey, managerServiceBase, scopeKey]);

  const effectiveResponse = useMemo(() => {
    if (!canQuery || !scopeKey) return null;
    if (state.scopeKey === scopeKey && state.response) {
      return state.response;
    }
    if (hasCachedForScope && cachedCapabilities?.scopeKey === scopeKey) {
      return cachedCapabilities.response;
    }
    return null;
  }, [canQuery, hasCachedForScope, scopeKey, state.response, state.scopeKey]);

  const effectiveLoading =
    canQuery && !hasCachedForScope && (state.scopeKey !== scopeKey || state.loading);

  const capabilitySet = useMemo<ReadonlySet<ExtensionCapabilityKey>>(() => {
    if (!effectiveResponse?.capabilities?.length) {
      return EMPTY_CAPABILITY_SET;
    }
    return new Set(effectiveResponse.capabilities);
  }, [effectiveResponse]);

  const hasCapability = useCallback(
    (key: ExtensionCapabilityKey) => capabilitySet.has(key),
    [capabilitySet]
  );

  const hasKeyHeadersV1 = capabilitySet.has('key_headers_v1');

  useEffect(() => {
    setV8OpenAIKeyHeadersSupported(hasKeyHeadersV1);
  }, [hasKeyHeadersV1]);

  return {
    checking: availabilityChecking || effectiveLoading,
    managerServiceAvailable,
    managerServiceBase,
    supported: Boolean(effectiveResponse?.supported),
    writable: Boolean(effectiveResponse?.writable),
    trialHold: effectiveResponse?.status === 'trial_hold_uninitialized',
    readOnlyReason: effectiveResponse?.read_only_reason ?? '',
    capabilities: capabilitySet,
    hasCapability,
    hasGroupRoutingV1: capabilitySet.has('group_routing_v1'),
    hasQuotaReadV1: capabilitySet.has('quota_read_v1'),
    hasRuntimeLeaseV1: capabilitySet.has('runtime_lease_v1'),
    hasDiagnosticRunV1: capabilitySet.has('diagnostic_run_v1'),
    hasKeyHeadersV1,
    response: effectiveResponse,
    refresh,
  };
}
