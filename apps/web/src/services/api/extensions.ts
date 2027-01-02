import axios, { type AxiosRequestConfig } from 'axios';
import { apiClient } from './client';
import type {
  CodexAccountPoliciesResponse,
  CodexAccountPolicy,
  CodexActivationLogsResponse,
  CodexActivationSchedulePreviewRequest,
  CodexActivationSchedulePreviewResponse,
  CodexActivationSettings,
  CodexActivationSettingsResponse,
  CodexActivationTriggerRequest,
  CodexActivationTriggerResponse,
  CodexCoverageResponse,
  CodexObservationsResponse,
  CodexProbeBudgetPreviewResponse,
  CodexProbePolicyConfig,
  CodexProbePolicyResponse,
  CodexProbeRunDetailResponse,
  CodexProbeRunRecord,
  CodexProbeRunsResponse,
  CodexProbeTargetSpec,
  CodexTargetDegradationListResponse,
  ExtensionCapabilitiesResponse,
  ExtensionReadStatus,
  GroupPolicyResponse,
  GroupPolicySaveRequest,
  OAuthExtensionCallbackRequest,
  OAuthExtensionChannelsResponse,
  OAuthExtensionImportRequest,
  OAuthExtensionImportResponse,
  OAuthExtensionSession,
  OAuthExtensionSessionCreateRequest,
  ProviderQuotaConfig,
  ProviderQuotaQueryRequest,
  ProviderQuotaQueryResponse,
  ProviderQuotaSnapshot,
  ProviderQuotaSource,
  RoutingPreviewRequest,
  RoutingPreviewResponse,
  RoutingTargetsResponse,
  RuntimeOverrideSlot,
} from '@/types';
import { normalizeApiBase } from '@/utils/connection';
import { isStrongEtag, parseWireUint64 } from '@/utils/connectionScopeGeneration';
import { isProxyRedirectFailure, withSameOriginEdgeAuthAxiosConfig } from '@/utils/edgeAuthCookies';
import { isValidHeaderCredentialValue } from '@/utils/headerCredential';

export const CLIENT_SESSION_HEADER = 'X-CPAMP-Client-Session';
export const CPA_GUARD_HEADER = 'X-CPA-Guard';
export const CPA_SERVER_ID_HEADER = 'X-CPA-SERVER-ID';
export const CPA_BOOT_ID_HEADER = 'X-CPA-Boot-ID';
const CLIENT_SESSION_STORAGE_KEY = 'cpamp_client_session_id';
const EXTENSIONS_TIMEOUT_MS = 20_000;

let fallbackClientSessionId: string | null = null;

function generateSessionId(): string {
  const cryptoObj = globalThis.crypto;
  if (cryptoObj && typeof cryptoObj.randomUUID === 'function') {
    return cryptoObj.randomUUID();
  }
  if (cryptoObj && typeof cryptoObj.getRandomValues === 'function') {
    const bytes = new Uint8Array(16);
    cryptoObj.getRandomValues(bytes);
    return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
  }
  return `sess-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`;
}

/**
 * Returns a stable per-browser-tab session identifier for X-CPAMP-Client-Session.
 * Stored in sessionStorage so each browser tab owns an isolated session.
 */
export function getClientSessionId(): string {
  try {
    if (typeof window !== 'undefined' && window.sessionStorage) {
      const existing = window.sessionStorage.getItem(CLIENT_SESSION_STORAGE_KEY)?.trim();
      if (existing) {
        return existing;
      }
      const created = generateSessionId();
      window.sessionStorage.setItem(CLIENT_SESSION_STORAGE_KEY, created);
      return created;
    }
  } catch {
    // Fall back to in-memory per-tab session ID when storage is restricted.
  }
  if (!fallbackClientSessionId) {
    fallbackClientSessionId = generateSessionId();
  }
  return fallbackClientSessionId;
}

/** Test-only helper to reset in-memory session cache between isolated specs. */
export function resetClientSessionIdForTests(): void {
  fallbackClientSessionId = null;
  try {
    if (typeof window !== 'undefined' && window.sessionStorage) {
      window.sessionStorage.removeItem(CLIENT_SESSION_STORAGE_KEY);
    }
  } catch {
    // Ignore storage errors in restricted environments.
  }
}

/**
 * Resolves the Manager extensions base URL `<controlPrefix>/api/v2/extensions`
 * from `managerServiceBase` (which in Full Web ends with `/api/v2/cpamp`).
 */
export function resolveExtensionsBaseUrl(managerServiceBase: string): string {
  const normalized = normalizeApiBase(managerServiceBase).replace(/\/+$/, '');
  if (!normalized) return '';
  if (/\/api\/v2\/extensions$/i.test(normalized)) {
    return normalized;
  }
  if (/\/api\/v2\/cpamp$/i.test(normalized)) {
    return normalized.replace(/\/api\/v2\/cpamp$/i, '/api/v2/extensions');
  }
  if (/\/api\/v2$/i.test(normalized)) {
    return `${normalized}/extensions`;
  }
  return `${normalized}/api/v2/extensions`;
}

export interface ExtensionsApiError extends Error {
  status?: number;
  code?: string;
  details?: unknown;
  data?: unknown;
  proxyRedirect?: boolean;
}

const isRecord = (value: unknown): value is Record<string, unknown> =>
  value !== null && typeof value === 'object' && !Array.isArray(value);

const buildExtensionUrl = (managerServiceBase: string, subpath: string): string => {
  const base = resolveExtensionsBaseUrl(managerServiceBase);
  if (!base) {
    const err = new Error('Manager service base URL is not configured') as ExtensionsApiError;
    err.name = 'ExtensionsApiError';
    err.code = 'manager_service_unavailable';
    throw err;
  }
  const cleanPath = subpath.startsWith('/') ? subpath : `/${subpath}`;
  return `${base}${cleanPath}`;
};

const buildExtensionHeaders = (
  managementKey?: string,
  extraHeaders?: Record<string, string>
): Record<string, string> => {
  const headers: Record<string, string> = {
    [CLIENT_SESSION_HEADER]: getClientSessionId(),
    ...(extraHeaders ?? {}),
  };
  if (managementKey) {
    if (!isValidHeaderCredentialValue(managementKey)) {
      const err = new Error('Invalid admin key') as ExtensionsApiError;
      err.name = 'ExtensionsApiError';
      err.status = 401;
      err.code = 'invalid_admin_key';
      throw err;
    }
    headers.Authorization = `Bearer ${managementKey}`;
  }
  return headers;
};

const toExtensionsApiError = (error: unknown): ExtensionsApiError => {
  if (axios.isAxiosError(error)) {
    const data = error.response?.data;
    const record = isRecord(data) ? data : null;
    const rawError = typeof record?.error === 'string' ? record.error.trim() : '';
    const rawMessage = typeof record?.message === 'string' ? record.message.trim() : '';
    const message = rawMessage || rawError || error.message || 'Extension API request failed';
    const apiError = new Error(message) as ExtensionsApiError;
    apiError.name = 'ExtensionsApiError';
    apiError.status = error.response?.status;
    apiError.code = rawError || error.code;
    apiError.details = data;
    apiError.data = data;
    if (isProxyRedirectFailure(error)) {
      apiError.proxyRedirect = true;
    }
    return apiError;
  }
  if (error instanceof Error) {
    return error as ExtensionsApiError;
  }
  const fallback = new Error(
    typeof error === 'string' ? error : 'Extension API request failed'
  ) as ExtensionsApiError;
  fallback.name = 'ExtensionsApiError';
  return fallback;
};

const isPanelLiteBuild = (): boolean =>
  typeof __PANEL_LITE__ !== 'undefined' && Boolean(__PANEL_LITE__);

let v8OpenAIKeyHeadersSupported = false;

/**
 * 同步当前已连接 CPA 网关是否声明支持 `key_headers_v1` 扩展能力。
 * 未确认支持前保持 false，避免向旧版严格 KnownFields(true) 的 V8 接口写入未知 `headers` 字段。
 */
export const setV8OpenAIKeyHeadersSupported = (supported: boolean): void => {
  v8OpenAIKeyHeadersSupported = Boolean(supported);
};

export const isV8OpenAIKeyHeadersSupported = (): boolean => v8OpenAIKeyHeadersSupported;

const runRequest = async <T>(operation: () => Promise<T>): Promise<T> => {
  if (isPanelLiteBuild()) {
    throw toExtensionsApiError(new Error('Manager extension API is unavailable in Panel Lite'));
  }
  try {
    return await operation();
  } catch (error) {
    throw toExtensionsApiError(error);
  }
};

const makeAxiosConfig = (
  url: string,
  managementKey?: string,
  options?: {
    signal?: AbortSignal;
    extraHeaders?: Record<string, string>;
    timeout?: number;
    params?: Record<string, unknown>;
  }
): AxiosRequestConfig =>
  withSameOriginEdgeAuthAxiosConfig(url, {
    timeout: options?.timeout ?? EXTENSIONS_TIMEOUT_MS,
    signal: options?.signal,
    params: options?.params,
    headers: buildExtensionHeaders(managementKey, options?.extraHeaders),
  }) ?? {
    timeout: options?.timeout ?? EXTENSIONS_TIMEOUT_MS,
    signal: options?.signal,
    params: options?.params,
    headers: buildExtensionHeaders(managementKey, options?.extraHeaders),
  };

export interface ProviderQuotaConfigItem extends ProviderQuotaConfig {
  secret_ref_id?: string;
  policy_rev?: number;
}

export interface QuotaConfigSavePayload extends ProviderQuotaConfig {
  secret_ref_id?: string;
  previous_source?: ProviderQuotaSource | string;
  previous_scope_key?: string;
}

export interface QuotaFenceResult {
  status?: string;
  reconcile_status?: string;
  fenced_epoch?: number;
  revoked_slots?: number;
  cancelled_outbox?: number;
  pending_reconcile?: boolean;
  fenced_at_ms?: number;
  error_message?: string;
}

export interface QuotaConfigSaveResponse extends ProviderQuotaConfigItem {
  fence?: QuotaFenceResult;
  fence_pending?: boolean;
  disabled_configs?: ProviderQuotaConfigItem[];
}

export interface QuotaSecretSavePayload {
  target_id: string;
  source: string;
  secret: string;
  secret_ref_id?: string;
  staged?: boolean;
}

export interface QuotaSecretSaveResponse {
  status?: string;
  secret_ref_id?: string;
  target_id?: string;
  source?: string;
  has_secret: boolean;
  secret_updated_at_ms?: number;
}

export interface QuotaRefreshRequest {
  target_kind: 'provider' | 'key' | 'oauth_pool' | 'auth';
  target_id: string;
  source?: string;
}

export interface RuntimeLeasesResponse {
  status?: ExtensionReadStatus;
  server_id?: string;
  reconcile_status?: string;
  slots: RuntimeOverrideSlot[];
  items: RuntimeOverrideSlot[];
}

const readResponseHeaderValue = (headers: unknown, name: string): string => {
  if (!headers || typeof headers !== 'object') return '';
  const getter = (headers as { get?: (key: string) => unknown }).get;
  if (typeof getter === 'function') {
    const val = getter.call(headers, name);
    if (typeof val === 'string' && val.trim()) return val.trim();
  }
  const lower = name.toLowerCase();
  for (const [k, v] of Object.entries(headers as Record<string, unknown>)) {
    if (k.toLowerCase() === lower && typeof v === 'string' && v.trim()) {
      return v.trim();
    }
  }
  return '';
};

export interface DirectCpaGroupPolicySaveRequest {
  etag: string;
  expected_server_id: string;
  expected_boot_id: string;
  expected_applied_rev: number | string;
  'provider-groups': GroupPolicySaveRequest['provider-groups'];
  'group-routing': GroupPolicySaveRequest['group-routing'];
  provider_bindings?: GroupPolicySaveRequest['provider_bindings'];
}

export const UNSUPPORTED_CAPABILITIES_RESPONSE: ExtensionCapabilitiesResponse = {
  status: 'unsupported',
  mode: 'unknown',
  supported: false,
  writable: false,
  capabilities: [],
};

export const extensionsApi = {
  getCapabilities: async (
    managerServiceBase: string,
    managementKey?: string,
    signal?: AbortSignal
  ): Promise<ExtensionCapabilitiesResponse> => {
    if (isPanelLiteBuild()) {
      return { ...UNSUPPORTED_CAPABILITIES_RESPONSE };
    }
    const url = buildExtensionUrl(managerServiceBase, '/capabilities');
    try {
      const response = await axios.get<ExtensionCapabilitiesResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      const data = response.data;
      if (
        !isRecord(data) ||
        (data.capabilities !== undefined && !Array.isArray(data.capabilities)) ||
        (Array.isArray(data.capabilities) &&
          data.capabilities.some((item) => typeof item !== 'string')) ||
        (typeof data.supported !== 'boolean' &&
          !Array.isArray(data.capabilities) &&
          typeof data.status !== 'string')
      ) {
        const err = new Error('Malformed extension capabilities response') as ExtensionsApiError;
        err.name = 'ExtensionsApiError';
        err.code = 'malformed_capabilities_response';
        err.details = data;
        throw err;
      }
      return {
        ...data,
        supported: Boolean(data.supported),
        writable: Boolean(data.writable),
        capabilities: Array.isArray(data.capabilities) ? data.capabilities : [],
        // Preserve `allowed_actions` as undefined when omitted by an older Manager so
        // Full Web fails closed instead of synthesizing write permission.
        ...(Array.isArray(data.allowed_actions) ? { allowed_actions: data.allowed_actions } : {}),
      };
    } catch (error) {
      const normalized = toExtensionsApiError(error);
      if (normalized.status === 404 || normalized.status === 501) {
        return { ...UNSUPPORTED_CAPABILITIES_RESPONSE };
      }
      throw normalized;
    }
  },

  queryQuotas: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: ProviderQuotaQueryRequest,
    signal?: AbortSignal
  ): Promise<ProviderQuotaQueryResponse> => {
    if (!payload.targets.length) {
      return { status: 'ok', items: [] };
    }
    const url = buildExtensionUrl(managerServiceBase, '/quotas/query');
    return runRequest(async () => {
      const response = await axios.post<ProviderQuotaQueryResponse>(
        url,
        payload,
        makeAxiosConfig(url, managementKey, { signal })
      );
      const data = response.data;
      return {
        status: data?.status ?? 'ok',
        server_id: data?.server_id,
        ...(data?.connection_epoch !== undefined ? { connection_epoch: data.connection_epoch } : {}),
        ...(data?.connection_epoch_str !== undefined
          ? { connection_epoch_str: data.connection_epoch_str }
          : {}),
        items: Array.isArray(data?.items) ? data.items : [],
      };
    });
  },

  getQuotaConfigs: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    target: { target_kind: 'provider' | 'key' | 'oauth_pool' | 'auth'; target_id: string },
    signal?: AbortSignal
  ): Promise<ProviderQuotaConfigItem[]> => {
    const params = new URLSearchParams({
      target_kind: target.target_kind,
      target_id: target.target_id,
    });
    const url = buildExtensionUrl(managerServiceBase, `/quotas/config?${params.toString()}`);
    try {
      const response = await axios.get<
        | ProviderQuotaConfigItem
        | { status?: ExtensionReadStatus; items?: ProviderQuotaConfigItem[] }
        | { config?: ProviderQuotaConfigItem | null }
      >(url, makeAxiosConfig(url, managementKey, { signal }));
      const data = response.data;
      if (!data) return [];
      if (isRecord(data)) {
        if ('status' in data && data.status === 'trial_hold_uninitialized') {
          return [];
        }
        if ('items' in data && Array.isArray(data.items)) {
          const items = data.items as ProviderQuotaConfigItem[];
          const exactMatches = items.filter(
            (item) =>
              item.target_kind === target.target_kind && item.target_id === target.target_id
          );
          if (exactMatches.length > 0) return exactMatches;
          return items.filter((item) => item.target_id === target.target_id);
        }
        if ('config' in data) {
          return data.config ? [data.config as ProviderQuotaConfigItem] : [];
        }
      }
      return [data as ProviderQuotaConfigItem];
    } catch (error) {
      const normalized = toExtensionsApiError(error);
      if (normalized.status === 404) {
        return [];
      }
      throw normalized;
    }
  },

  getQuotaConfig: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    target: { target_kind: 'provider' | 'key' | 'oauth_pool' | 'auth'; target_id: string },
    signal?: AbortSignal
  ): Promise<ProviderQuotaConfigItem | null> => {
    const items = await extensionsApi.getQuotaConfigs(
      managerServiceBase,
      managementKey,
      target,
      signal
    );
    if (items.length === 0) return null;
    const normSource = (item: ProviderQuotaConfigItem) =>
      String(item.source || '').trim().toLowerCase();
    return (
      items.find(
        (item) => normSource(item) !== 'disabled' && item.enabled && item.auto_action !== 'none'
      ) ??
      items.find((item) => normSource(item) !== 'disabled' && item.enabled) ??
      items.find((item) => normSource(item) !== 'disabled' && item.auto_action !== 'none') ??
      items.find((item) => item.enabled || item.auto_action !== 'none') ??
      items.find((item) => normSource(item) !== 'disabled') ??
      items[0]
    );
  },

  saveQuotaConfig: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: QuotaConfigSavePayload
  ): Promise<QuotaConfigSaveResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/quotas/config');
    return runRequest(async () => {
      const response = await axios.put<
        | QuotaConfigSaveResponse
        | {
            status?: string;
            config?: ProviderQuotaConfigItem;
            fence?: QuotaFenceResult;
            fence_pending?: boolean;
            disabled_configs?: ProviderQuotaConfigItem[];
          }
      >(url, payload, makeAxiosConfig(url, managementKey));
      const data = response.data;
      if (isRecord(data) && 'config' in data && isRecord(data.config)) {
        const config = data.config as unknown as ProviderQuotaConfigItem;
        const fence = isRecord(data.fence) ? (data.fence as unknown as QuotaFenceResult) : undefined;
        const fencePending =
          typeof data.fence_pending === 'boolean'
            ? data.fence_pending
            : Boolean(fence?.pending_reconcile || fence?.reconcile_status === 'pending_reconcile');
        const disabledConfigs = Array.isArray(data.disabled_configs)
          ? (data.disabled_configs as ProviderQuotaConfigItem[])
          : undefined;
        return {
          ...config,
          ...(fence ? { fence } : {}),
          ...(fencePending || typeof data.fence_pending === 'boolean'
            ? { fence_pending: fencePending }
            : {}),
          ...(disabledConfigs ? { disabled_configs: disabledConfigs } : {}),
        };
      }
      if (isRecord(data)) {
        const fence = isRecord(data.fence) ? (data.fence as unknown as QuotaFenceResult) : undefined;
        const fencePending =
          typeof data.fence_pending === 'boolean'
            ? data.fence_pending
            : Boolean(fence?.pending_reconcile || fence?.reconcile_status === 'pending_reconcile');
        const disabledConfigs = Array.isArray(data.disabled_configs)
          ? (data.disabled_configs as ProviderQuotaConfigItem[])
          : undefined;
        return {
          ...(data as unknown as ProviderQuotaConfigItem),
          ...(fence ? { fence } : {}),
          ...(fencePending || typeof data.fence_pending === 'boolean'
            ? { fence_pending: fencePending }
            : {}),
          ...(disabledConfigs ? { disabled_configs: disabledConfigs } : {}),
        };
      }
      return data as QuotaConfigSaveResponse;
    });
  },

  saveQuotaSecret: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: QuotaSecretSavePayload
  ): Promise<QuotaSecretSaveResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/quotas/secrets');
    return runRequest(async () => {
      const response = await axios.put<QuotaSecretSaveResponse>(
        url,
        {
          target_id: payload.target_id,
          source: payload.source,
          secret: payload.secret,
          ...(payload.secret_ref_id ? { secret_ref_id: payload.secret_ref_id } : {}),
          ...(payload.staged ? { staged: true } : {}),
        },
        makeAxiosConfig(url, managementKey)
      );
      return response.data;
    });
  },

  refreshQuota: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: QuotaRefreshRequest,
    signal?: AbortSignal
  ): Promise<ProviderQuotaSnapshot> => {
    const url = buildExtensionUrl(managerServiceBase, '/quotas/refresh');
    return runRequest(async () => {
      const response = await axios.post<
        | ProviderQuotaSnapshot
        | { status?: string; item?: ProviderQuotaSnapshot; items?: ProviderQuotaSnapshot[] }
        | { snapshot?: ProviderQuotaSnapshot }
      >(url, payload, makeAxiosConfig(url, managementKey, { signal }));
      const data = response.data;
      if (isRecord(data)) {
        if ('item' in data && isRecord(data.item)) {
          return data.item as unknown as ProviderQuotaSnapshot;
        }
        if ('items' in data && Array.isArray(data.items) && isRecord(data.items[0])) {
          return data.items[0] as unknown as ProviderQuotaSnapshot;
        }
        if ('snapshot' in data && isRecord(data.snapshot)) {
          return data.snapshot as unknown as ProviderQuotaSnapshot;
        }
      }
      return data as ProviderQuotaSnapshot;
    });
  },

  listLeases: async (
    managerServiceBase: string,
    managementKey?: string,
    signal?: AbortSignal
  ): Promise<RuntimeLeasesResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/leases');
    return runRequest(async () => {
      const response = await axios.get<{
        status?: ExtensionReadStatus;
        server_id?: string;
        reconcile_status?: string;
        slots?: RuntimeOverrideSlot[];
        items?: RuntimeOverrideSlot[];
      }>(url, makeAxiosConfig(url, managementKey, { signal }));
      const data = response.data;
      const slots = Array.isArray(data?.slots)
        ? data.slots
        : Array.isArray(data?.items)
          ? data.items
          : [];
      return {
        status: data?.status ?? 'ok',
        server_id: data?.server_id,
        reconcile_status: data?.reconcile_status,
        slots,
        items: slots,
      };
    });
  },

  fenceLeases: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload?: { reason?: string; scope?: string }
  ): Promise<Record<string, unknown>> => {
    const url = buildExtensionUrl(managerServiceBase, '/leases/fence');
    return runRequest(async () => {
      const response = await axios.post<Record<string, unknown>>(
        url,
        payload ?? {},
        makeAxiosConfig(url, managementKey)
      );
      return response.data ?? {};
    });
  },

  getRoutingTargets: async (
    managerServiceBase: string,
    managementKey?: string,
    signal?: AbortSignal
  ): Promise<RoutingTargetsResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/routing/targets');
    return runRequest(async () => {
      const response = await axios.get<RoutingTargetsResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      const data = response.data;
      return {
        status: data?.status ?? 'ok',
        server_id: data?.server_id ?? '',
        boot_id: data?.boot_id,
        ...(data?.connection_epoch !== undefined ? { connection_epoch: data.connection_epoch } : {}),
        ...(data?.connection_epoch_str !== undefined
          ? { connection_epoch_str: data.connection_epoch_str }
          : {}),
        applied_rev: data?.applied_rev ?? 0,
        ...(data?.applied_rev_str !== undefined ? { applied_rev_str: data.applied_rev_str } : {}),
        targets: Array.isArray(data?.targets) ? data.targets : [],
      };
    });
  },

  getGroupPolicy: async (
    managerServiceBase: string,
    managementKey?: string,
    signal?: AbortSignal
  ): Promise<GroupPolicyResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/routing/group-policy');
    return runRequest(async () => {
      const response = await axios.get<GroupPolicyResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      const data = response.data;
      const responseEtag = readResponseHeaderValue(response.headers, 'etag');
      return {
        status: data?.status ?? 'ok',
        server_id: data?.server_id ?? '',
        boot_id: data?.boot_id,
        ...(data?.connection_epoch !== undefined ? { connection_epoch: data.connection_epoch } : {}),
        ...(data?.connection_epoch_str !== undefined
          ? { connection_epoch_str: data.connection_epoch_str }
          : {}),
        applied_rev: data?.applied_rev ?? 0,
        ...(data?.applied_rev_str !== undefined ? { applied_rev_str: data.applied_rev_str } : {}),
        etag: data?.etag || responseEtag || '',
        'provider-groups': Array.isArray(data?.['provider-groups']) ? data['provider-groups'] : [],
        'group-routing': data?.['group-routing'] ?? {
          enabled: false,
          'max-attempts': 3,
          'reserve-backup-attempt': true,
          'allow-group-prefix': true,
          'unbound-policy': 'default',
        },
      };
    });
  },

  previewGroupPolicy: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: RoutingPreviewRequest,
    signal?: AbortSignal
  ): Promise<RoutingPreviewResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/routing/preview');
    const extraHeaders: Record<string, string> = {};
    if (payload.etag?.trim()) {
      extraHeaders['If-Match'] = payload.etag.trim();
    }
    return runRequest(async () => {
      const response = await axios.post<RoutingPreviewResponse>(
        url,
        payload,
        makeAxiosConfig(url, managementKey, { signal, extraHeaders })
      );
      const data = response.data;
      return {
        ...(data?.status ? { status: data.status } : {}),
        preview_id: data?.preview_id ?? '',
        valid: Boolean(data?.valid),
        ...(typeof data?.preview_required === 'boolean'
          ? { preview_required: data.preview_required }
          : {}),
        warnings: Array.isArray(data?.warnings) ? data.warnings : [],
        errors: Array.isArray(data?.errors) ? data.errors : [],
        affected_clients: Array.isArray(data?.affected_clients) ? data.affected_clients : [],
        resolved_chain: Array.isArray(data?.resolved_chain) ? data.resolved_chain : [],
        ...(data?.server_id !== undefined ? { server_id: data.server_id } : {}),
        ...(data?.boot_id !== undefined ? { boot_id: data.boot_id } : {}),
        ...(data?.connection_epoch !== undefined ? { connection_epoch: data.connection_epoch } : {}),
        ...(data?.connection_epoch_str !== undefined
          ? { connection_epoch_str: data.connection_epoch_str }
          : {}),
        ...(data?.applied_rev !== undefined ? { applied_rev: data.applied_rev } : {}),
        ...(data?.applied_rev_str !== undefined ? { applied_rev_str: data.applied_rev_str } : {}),
        ...(data?.etag !== undefined ? { etag: data.etag } : {}),
        ...(Array.isArray(data?.member_diff) ? { member_diff: data.member_diff } : {}),
        ...(Array.isArray(data?.resolved_bindings)
          ? { resolved_bindings: data.resolved_bindings }
          : {}),
      };
    });
  },

  saveGroupPolicy: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: GroupPolicySaveRequest,
    signal?: AbortSignal
  ): Promise<GroupPolicyResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/routing/group-policy');
    const extraHeaders: Record<string, string> = {};
    if (payload.etag?.trim()) {
      extraHeaders['If-Match'] = payload.etag.trim();
    }
    return runRequest(async () => {
      const response = await axios.put<GroupPolicyResponse>(
        url,
        payload,
        makeAxiosConfig(url, managementKey, { signal, extraHeaders })
      );
      const data = response.data;
      const responseEtag = readResponseHeaderValue(response.headers, 'etag');
      if (isRecord(data) && !data.etag && responseEtag) {
        return { ...data, etag: responseEtag } as GroupPolicyResponse;
      }
      return data;
    });
  },

  // =========================================================================
  // Panel Lite Direct CPA v8 Routing API (no Manager-only preconditions)
  // =========================================================================

  getDirectCpaCapabilities: async (signal?: AbortSignal): Promise<ExtensionCapabilitiesResponse> => {
    try {
      const data = await apiClient.getV8<Partial<ExtensionCapabilitiesResponse>>(
        '/extensions/capabilities',
        { signal }
      );
      if (
        !isRecord(data) ||
        (data.capabilities !== undefined && !Array.isArray(data.capabilities)) ||
        (Array.isArray(data.capabilities) &&
          data.capabilities.some((item) => typeof item !== 'string')) ||
        (!Array.isArray(data.capabilities) && typeof data.contract_version !== 'string')
      ) {
        const err = new Error('Malformed extension capabilities response') as ExtensionsApiError;
        err.name = 'ExtensionsApiError';
        err.code = 'malformed_capabilities_response';
        err.details = data;
        throw err;
      }
      const caps = Array.isArray(data.capabilities) ? data.capabilities : [];
      const identityPersisted = data.identity_persisted !== false;
      const serverId = typeof data.server_id === 'string' ? data.server_id.trim() : '';
      const bootId = typeof data.boot_id === 'string' ? data.boot_id.trim() : '';
      return {
        status: 'ok',
        mode: 'external',
        supported: caps.length > 0 || Boolean(data.contract_version),
        writable: Boolean(identityPersisted && serverId && bootId),
        server_id: serverId,
        identity_persisted: identityPersisted,
        boot_id: bootId,
        contract_version: data.contract_version,
        ...(data.applied_rev !== undefined ? { applied_rev: data.applied_rev } : {}),
        capabilities: caps,
        ...(data.oauth_channels ? { oauth_channels: data.oauth_channels } : {}),
      };
    } catch (error) {
      const normalized = toExtensionsApiError(error);
      if (normalized.status === 404 || normalized.status === 501) {
        return { ...UNSUPPORTED_CAPABILITIES_RESPONSE };
      }
      throw normalized;
    }
  },

  getDirectCpaRoutingTargets: async (signal?: AbortSignal): Promise<RoutingTargetsResponse> => {
    try {
      const data = await apiClient.getV8<Partial<RoutingTargetsResponse>>('/routing/targets', {
        signal,
      });
      return {
        status: 'ok',
        server_id: data?.server_id ?? '',
        boot_id: data?.boot_id,
        applied_rev: data?.applied_rev ?? 0,
        targets: Array.isArray(data?.targets) ? data.targets : [],
      };
    } catch (error) {
      throw toExtensionsApiError(error);
    }
  },

  getDirectCpaGroupPolicy: async (signal?: AbortSignal): Promise<GroupPolicyResponse> => {
    try {
      const response = await apiClient.getRawV8<Partial<GroupPolicyResponse>>(
        '/routing/group-policy',
        { signal }
      );
      const data = response.data;
      const responseEtag = readResponseHeaderValue(response.headers, 'etag');
      const responseServerId = readResponseHeaderValue(response.headers, CPA_SERVER_ID_HEADER);
      const responseBootId = readResponseHeaderValue(response.headers, CPA_BOOT_ID_HEADER);
      return {
        status: 'ok',
        server_id: data?.server_id || responseServerId || '',
        boot_id: data?.boot_id || responseBootId || undefined,
        applied_rev: data?.applied_rev ?? 0,
        etag: data?.etag || responseEtag || '',
        'provider-groups': Array.isArray(data?.['provider-groups']) ? data['provider-groups'] : [],
        'group-routing': data?.['group-routing'] ?? {
          enabled: false,
          'max-attempts': 3,
          'reserve-backup-attempt': true,
          'allow-group-prefix': true,
          'unbound-policy': 'default',
        },
      };
    } catch (error) {
      throw toExtensionsApiError(error);
    }
  },

  saveDirectCpaGroupPolicy: async (
    payload: DirectCpaGroupPolicySaveRequest,
    signal?: AbortSignal
  ): Promise<GroupPolicyResponse> => {
    const etag = payload.etag?.trim() ?? '';
    if (!isStrongEtag(etag)) {
      const err = new Error('Strong If-Match ETag is required for direct CPA group policy write.') as ExtensionsApiError;
      err.name = 'ExtensionsApiError';
      err.status = 412;
      err.code = etag ? 'weak_etag_rejected' : 'precondition_required';
      throw err;
    }
    const serverId = payload.expected_server_id?.trim() ?? '';
    const bootId = payload.expected_boot_id?.trim() ?? '';
    if (!serverId || !bootId) {
      const err = new Error(
        'expected_server_id and expected_boot_id are required for direct CPA group policy write.'
      ) as ExtensionsApiError;
      err.name = 'ExtensionsApiError';
      err.status = 428;
      err.code = 'client_precondition_required';
      throw err;
    }
    const parsedRev =
      typeof payload.expected_applied_rev === 'string'
        ? parseWireUint64('expected_applied_rev', undefined, payload.expected_applied_rev)
        : parseWireUint64('expected_applied_rev', payload.expected_applied_rev, undefined);
    if (!parsedRev.ok || !parsedRev.isSafeNumber) {
      const err = new Error(
        !parsedRev.ok
          ? parsedRev.message
          : 'expected_applied_rev exceeds JavaScript safe integer limit for direct CPA write.'
      ) as ExtensionsApiError;
      err.name = 'ExtensionsApiError';
      err.status = 400;
      err.code = !parsedRev.ok ? parsedRev.code : 'unsafe_integer_precondition';
      throw err;
    }

    const body: Record<string, unknown> = {
      expected_applied_rev: parsedRev.value,
      'provider-groups': payload['provider-groups'],
      'group-routing': payload['group-routing'],
    };
    if (payload.provider_bindings && payload.provider_bindings.length > 0) {
      body.provider_bindings = payload.provider_bindings;
    }

    try {
      const response = await apiClient.putRawV8<GroupPolicyResponse>(
        '/routing/group-policy',
        body,
        {
          signal,
          headers: {
            'If-Match': etag,
            [CPA_GUARD_HEADER]: '1',
            [CPA_SERVER_ID_HEADER]: serverId,
            [CPA_BOOT_ID_HEADER]: bootId,
          },
        }
      );
      const data = response.data;
      const responseEtag = readResponseHeaderValue(response.headers, 'etag');
      const responseServerId = readResponseHeaderValue(response.headers, CPA_SERVER_ID_HEADER);
      const responseBootId = readResponseHeaderValue(response.headers, CPA_BOOT_ID_HEADER);
      return {
        status: 'ok',
        server_id: data?.server_id || responseServerId || serverId,
        boot_id: data?.boot_id || responseBootId || bootId,
        applied_rev: data?.applied_rev ?? Number(parsedRev.value),
        etag: data?.etag || responseEtag || '',
        'provider-groups': Array.isArray(data?.['provider-groups']) ? data['provider-groups'] : [],
        'group-routing': data?.['group-routing'] ?? payload['group-routing'],
      };
    } catch (error) {
      throw toExtensionsApiError(error);
    }
  },

  // =========================================================================
  // Wave 2: Codex Plus 5h 智能激活与 GPT 降智检测扩展 API
  // =========================================================================

  getCodexActivationSettings: async (
    managerServiceBase: string,
    managementKey?: string,
    signal?: AbortSignal
  ): Promise<CodexActivationSettingsResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/activation/settings');
    return runRequest(async () => {
      const response = await axios.get<CodexActivationSettingsResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return response.data;
    });
  },

  saveCodexActivationSettings: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: CodexActivationSettings
  ): Promise<CodexActivationSettingsResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/activation/settings');
    return runRequest(async () => {
      const response = await axios.put<CodexActivationSettingsResponse>(
        url,
        payload,
        makeAxiosConfig(url, managementKey)
      );
      return response.data;
    });
  },

  previewCodexActivationSchedule: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: CodexActivationSchedulePreviewRequest,
    signal?: AbortSignal
  ): Promise<CodexActivationSchedulePreviewResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/activation/preview');
    return runRequest(async () => {
      const response = await axios.post<CodexActivationSchedulePreviewResponse>(
        url,
        payload,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return response.data;
    });
  },

  listCodexAccountPolicies: async (
    managerServiceBase: string,
    managementKey?: string,
    signal?: AbortSignal
  ): Promise<CodexAccountPoliciesResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/activation/policies');
    return runRequest(async () => {
      const response = await axios.get<CodexAccountPoliciesResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return {
        status: response.data?.status ?? 'ok',
        items: Array.isArray(response.data?.items) ? response.data.items : [],
      };
    });
  },

  saveCodexAccountPolicy: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    accountId: string,
    payload: CodexAccountPolicy
  ): Promise<{ status?: ExtensionReadStatus; item: CodexAccountPolicy }> => {
    const url = buildExtensionUrl(
      managerServiceBase,
      `/codex/activation/policies/${encodeURIComponent(accountId)}`
    );
    return runRequest(async () => {
      const response = await axios.put<{ status?: ExtensionReadStatus; item: CodexAccountPolicy }>(
        url,
        payload,
        makeAxiosConfig(url, managementKey)
      );
      return response.data;
    });
  },

  listCodexActivationLogs: async (
    managerServiceBase: string,
    managementKey?: string,
    params?: { account_id?: string; limit?: number },
    signal?: AbortSignal
  ): Promise<CodexActivationLogsResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/activation/logs');
    return runRequest(async () => {
      const response = await axios.get<CodexActivationLogsResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal, params })
      );
      return {
        status: response.data?.status ?? 'ok',
        items: Array.isArray(response.data?.items) ? response.data.items : [],
      };
    });
  },

  triggerCodexActivation: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: CodexActivationTriggerRequest
  ): Promise<CodexActivationTriggerResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/activation/trigger');
    return runRequest(async () => {
      const response = await axios.post<CodexActivationTriggerResponse>(
        url,
        payload,
        makeAxiosConfig(url, managementKey)
      );
      return response.data;
    });
  },

  getCodexProbePolicy: async (
    managerServiceBase: string,
    managementKey?: string,
    signal?: AbortSignal
  ): Promise<CodexProbePolicyResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/probe/settings');
    return runRequest(async () => {
      const response = await axios.get<CodexProbePolicyResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return response.data;
    });
  },

  saveCodexProbePolicy: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: CodexProbePolicyConfig
  ): Promise<CodexProbePolicyResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/probe/settings');
    return runRequest(async () => {
      const response = await axios.put<CodexProbePolicyResponse>(
        url,
        payload,
        makeAxiosConfig(url, managementKey)
      );
      return response.data;
    });
  },

  previewCodexProbeBudget: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    targets: CodexProbeTargetSpec[],
    signal?: AbortSignal
  ): Promise<CodexProbeBudgetPreviewResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/probe/preview');
    return runRequest(async () => {
      const response = await axios.post<CodexProbeBudgetPreviewResponse>(
        url,
        { targets },
        makeAxiosConfig(url, managementKey, { signal })
      );
      return response.data;
    });
  },

  runCodexSingleProbe: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: { target: CodexProbeTargetSpec; trigger_source?: string; preview_id?: string }
  ): Promise<{ status?: string; item: CodexProbeRunRecord }> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/probe/run');
    return runRequest(async () => {
      const response = await axios.post<{ status?: string; item: CodexProbeRunRecord }>(
        url,
        payload,
        makeAxiosConfig(url, managementKey)
      );
      return response.data;
    });
  },

  runCodexBatchProbe: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: { targets: CodexProbeTargetSpec[]; trigger_source?: string; preview_id?: string }
  ): Promise<{ status?: string; items: CodexProbeRunRecord[] }> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/probe/batch');
    return runRequest(async () => {
      const response = await axios.post<{ status?: string; items: CodexProbeRunRecord[] }>(
        url,
        payload,
        makeAxiosConfig(url, managementKey)
      );
      return response.data;
    });
  },

  listCodexProbeRuns: async (
    managerServiceBase: string,
    managementKey?: string,
    params?: { target_id?: string; limit?: number },
    signal?: AbortSignal
  ): Promise<CodexProbeRunsResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/probe/runs');
    return runRequest(async () => {
      const response = await axios.get<CodexProbeRunsResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal, params })
      );
      return {
        status: response.data?.status ?? 'ok',
        items: Array.isArray(response.data?.items) ? response.data.items : [],
      };
    });
  },

  getCodexProbeRun: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    runId: string,
    signal?: AbortSignal
  ): Promise<CodexProbeRunDetailResponse> => {
    const url = buildExtensionUrl(
      managerServiceBase,
      `/codex/probe/runs/${encodeURIComponent(runId)}`
    );
    return runRequest(async () => {
      const response = await axios.get<CodexProbeRunDetailResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return response.data;
    });
  },

  listCodexTargetDegradations: async (
    managerServiceBase: string,
    managementKey?: string,
    signal?: AbortSignal
  ): Promise<CodexTargetDegradationListResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/probe/targets');
    return runRequest(async () => {
      const response = await axios.get<CodexTargetDegradationListResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return {
        status: response.data?.status ?? 'ok',
        items: Array.isArray(response.data?.items) ? response.data.items : [],
      };
    });
  },

  listCodexObservations: async (
    managerServiceBase: string,
    managementKey?: string,
    params?: { target_id?: string; limit?: number },
    signal?: AbortSignal
  ): Promise<CodexObservationsResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/observations');
    return runRequest(async () => {
      const response = await axios.get<CodexObservationsResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal, params })
      );
      return {
        status: response.data?.status ?? 'ok',
        items: Array.isArray(response.data?.items) ? response.data.items : [],
      };
    });
  },

  listCodexCoverageWindows: async (
    managerServiceBase: string,
    managementKey?: string,
    params?: { limit?: number },
    signal?: AbortSignal
  ): Promise<CodexCoverageResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/codex/coverage');
    return runRequest(async () => {
      const response = await axios.get<CodexCoverageResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal, params })
      );
      return {
        status: response.data?.status ?? 'ok',
        items: Array.isArray(response.data?.items) ? response.data.items : [],
      };
    });
  },

  // =========================================================================
  // Wave 3: 受控双模 OAuth 会话与离线 PAT/CLI JSON 导入扩展 API（禁走 /v0 回退）
  // =========================================================================

  getOAuthExtensionChannels: async (
    managerServiceBase: string,
    managementKey?: string,
    signal?: AbortSignal
  ): Promise<OAuthExtensionChannelsResponse> => {
    if (isPanelLiteBuild()) {
      return {
        status: 'unsupported',
        supported: false,
        writable: false,
        channels: {},
      };
    }
    const url = buildExtensionUrl(managerServiceBase, '/oauth/channels');
    try {
      const response = await axios.get<OAuthExtensionChannelsResponse>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      const data = response.data;
      return {
        status: data?.status ?? 'ok',
        supported: Boolean(data?.supported),
        writable: Boolean(data?.writable),
        read_only_reason: data?.read_only_reason,
        server_id: data?.server_id,
        boot_id: data?.boot_id,
        connection_epoch: data?.connection_epoch,
        channels: isRecord(data?.channels) ? data.channels : {},
      };
    } catch (error) {
      const normalized = toExtensionsApiError(error);
      if (normalized.status === 404 || normalized.status === 501) {
        return {
          status: 'unsupported',
          supported: false,
          writable: false,
          channels: {},
        };
      }
      throw normalized;
    }
  },

  createOAuthExtensionSession: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: OAuthExtensionSessionCreateRequest,
    signal?: AbortSignal
  ): Promise<OAuthExtensionSession> => {
    const url = buildExtensionUrl(managerServiceBase, '/oauth/sessions');
    return runRequest(async () => {
      const response = await axios.post<OAuthExtensionSession>(
        url,
        payload,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return response.data;
    });
  },

  getOAuthExtensionSession: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    sessionId: string,
    signal?: AbortSignal
  ): Promise<OAuthExtensionSession> => {
    const url = buildExtensionUrl(
      managerServiceBase,
      `/oauth/sessions/${encodeURIComponent(sessionId)}`
    );
    return runRequest(async () => {
      const response = await axios.get<OAuthExtensionSession>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return response.data;
    });
  },

  submitOAuthExtensionCallback: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    sessionId: string,
    payload: OAuthExtensionCallbackRequest,
    signal?: AbortSignal
  ): Promise<OAuthExtensionSession> => {
    const url = buildExtensionUrl(
      managerServiceBase,
      `/oauth/sessions/${encodeURIComponent(sessionId)}/callback`
    );
    return runRequest(async () => {
      const response = await axios.post<OAuthExtensionSession>(
        url,
        payload,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return response.data;
    });
  },

  cancelOAuthExtensionSession: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    sessionId: string,
    signal?: AbortSignal
  ): Promise<OAuthExtensionSession> => {
    const url = buildExtensionUrl(
      managerServiceBase,
      `/oauth/sessions/${encodeURIComponent(sessionId)}`
    );
    return runRequest(async () => {
      const response = await axios.delete<OAuthExtensionSession>(
        url,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return response.data;
    });
  },

  importOAuthExtensionCredential: async (
    managerServiceBase: string,
    managementKey: string | undefined,
    payload: OAuthExtensionImportRequest,
    signal?: AbortSignal
  ): Promise<OAuthExtensionImportResponse> => {
    const url = buildExtensionUrl(managerServiceBase, '/oauth/import');
    return runRequest(async () => {
      const response = await axios.post<OAuthExtensionImportResponse>(
        url,
        payload,
        makeAxiosConfig(url, managementKey, { signal })
      );
      return response.data;
    });
  },
};
