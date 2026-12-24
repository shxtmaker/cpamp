import { useCallback, useEffect, useRef, useState } from 'react';
import { extensionsApi } from '@/services/api/extensions';
import { useAuthStore as useDirectAuthStore } from '@/stores/useAuthStore';
import type { GroupPolicyResponse, ProviderGroupConfig } from '@/types';

/**
 * 为提供商生成或保留持久化静态 ID，供单事务分组绑定
 * (`PUT /api/v2/extensions/routing/group-policy`) 携带。
 */
export function ensureProviderStaticId(
  existingId: string | undefined,
  kind: string,
  name?: string
): string {
  const trimmed = String(existingId ?? '').trim();
  if (trimmed) return trimmed;
  const slug = String(name ?? kind)
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '_')
    .replace(/^_+|_+$/g, '')
    .slice(0, 20);
  const cryptoObj = globalThis.crypto;
  let suffix = '';
  if (cryptoObj && typeof cryptoObj.randomUUID === 'function') {
    suffix = cryptoObj.randomUUID().replace(/-/g, '').slice(0, 8);
  } else {
    suffix = `${Date.now().toString(36)}${Math.random().toString(36).slice(2, 6)}`.slice(0, 8);
  }
  return `p_${slug || kind}_${suffix}`;
}

export interface CommitProviderGroupBindingInput {
  managerServiceBase: string;
  managementKey: string;
  policy: GroupPolicyResponse;
  staticId: string;
  providerName?: string;
  authIndex?: string;
  selectedGroupIds: readonly string[];
}

/**
 * 通过单次 `PUT /api/v2/extensions/routing/group-policy` 事务原子更新
 * 提供商在各分组中的成员关系并附带 `provider_bindings`。
 */
export async function commitProviderGroupBindings({
  managerServiceBase,
  managementKey,
  policy,
  staticId,
  providerName,
  authIndex,
  selectedGroupIds,
}: CommitProviderGroupBindingInput): Promise<GroupPolicyResponse> {
  const selectedSet = new Set(selectedGroupIds);
  const nextGroups: ProviderGroupConfig[] = (policy['provider-groups'] ?? []).map((group) => {
    const existingMembers = group.members ?? [];
    const hasMember = existingMembers.some(
      (member) => member.kind === 'provider' && member.id === staticId
    );
    const shouldInclude = selectedSet.has(group.id);
    if (shouldInclude && !hasMember) {
      return {
        ...group,
        members: [...existingMembers, { kind: 'provider', id: staticId, weight: 1, enabled: true }],
      };
    }
    if (!shouldInclude && hasMember) {
      return {
        ...group,
        members: existingMembers.filter(
          (member) => !(member.kind === 'provider' && member.id === staticId)
        ),
      };
    }
    return group;
  });

  return extensionsApi.saveGroupPolicy(managerServiceBase, managementKey, {
    etag: policy.etag,
    expected_applied_rev: policy.applied_rev,
    'provider-groups': nextGroups,
    'group-routing': policy['group-routing'],
    provider_bindings: [
      {
        kind: 'provider',
        static_id: staticId,
        ...(providerName?.trim() ? { name: providerName.trim() } : {}),
        ...(authIndex?.trim() ? { auth_index: authIndex.trim() } : {}),
      },
    ],
  });
}

export interface UseProviderGroupBindingOptions {
  enabled: boolean;
  managerServiceBase: string;
  staticId?: string;
  fallbackName?: string;
}

export interface ProviderGroupBindingState {
  loading: boolean;
  policy: GroupPolicyResponse | null;
  availableGroups: ProviderGroupConfig[];
  initialGroupIds: string[];
  selectedGroupIds: string[];
  setSelectedGroupIds: (next: string[]) => void;
  isDirty: boolean;
  commitBindings: (params: {
    staticId: string;
    providerName?: string;
    authIndex?: string;
  }) => Promise<GroupPolicyResponse | null>;
}

const EMPTY_STRING_LIST: string[] = [];
const EMPTY_GROUPS: ProviderGroupConfig[] = [];

const areIdSetsEqual = (a: readonly string[], b: readonly string[]): boolean => {
  if (a.length !== b.length) return false;
  const setA = new Set(a);
  return b.every((id) => setA.has(id));
};

export function useProviderGroupBinding({
  enabled,
  managerServiceBase,
  staticId,
  fallbackName,
}: UseProviderGroupBindingOptions): ProviderGroupBindingState {
  const managementKey = useDirectAuthStore((state) => state.managementKey);
  const canQuery = Boolean(enabled && managerServiceBase && managementKey);
  const scopeKey = canQuery
    ? `${managerServiceBase}\u001f${managementKey}\u001f${staticId ?? ''}\u001f${fallbackName ?? ''}`
    : '';

  const [state, setState] = useState<{
    scopeKey: string;
    loaded: boolean;
    policy: GroupPolicyResponse | null;
    initialGroupIds: string[];
    selectedGroupIds: string[];
  }>({
    scopeKey: '',
    loaded: false,
    policy: null,
    initialGroupIds: EMPTY_STRING_LIST,
    selectedGroupIds: EMPTY_STRING_LIST,
  });
  const abortRef = useRef<AbortController | null>(null);

  const matchIds = useCallback(
    (groups: ProviderGroupConfig[]): string[] => {
      const candidates = new Set<string>();
      if (staticId?.trim()) candidates.add(staticId.trim());
      if (fallbackName?.trim()) candidates.add(fallbackName.trim());
      if (candidates.size === 0) return [];
      return groups
        .filter((group) =>
          (group.members ?? []).some(
            (member) => member.kind === 'provider' && candidates.has(member.id)
          )
        )
        .map((group) => group.id);
    },
    [fallbackName, staticId]
  );

  useEffect(() => {
    if (!canQuery || !scopeKey) {
      abortRef.current?.abort();
      return;
    }

    const controller = new AbortController();
    abortRef.current?.abort();
    abortRef.current = controller;

    extensionsApi
      .getGroupPolicy(managerServiceBase, managementKey, controller.signal)
      .then((res) => {
        if (controller.signal.aborted) return;
        if (res.status === 'trial_hold_uninitialized') {
          setState({
            scopeKey,
            loaded: true,
            policy: null,
            initialGroupIds: EMPTY_STRING_LIST,
            selectedGroupIds: EMPTY_STRING_LIST,
          });
          return;
        }
        const matched = matchIds(res['provider-groups'] ?? []);
        setState({
          scopeKey,
          loaded: true,
          policy: res,
          initialGroupIds: matched,
          selectedGroupIds: matched,
        });
      })
      .catch(() => {
        if (controller.signal.aborted) return;
        setState({
          scopeKey,
          loaded: true,
          policy: null,
          initialGroupIds: EMPTY_STRING_LIST,
          selectedGroupIds: EMPTY_STRING_LIST,
        });
      });

    return () => controller.abort();
  }, [canQuery, managementKey, managerServiceBase, matchIds, scopeKey]);

  const inScope = Boolean(scopeKey) && state.scopeKey === scopeKey;
  const policy = inScope ? state.policy : null;
  const initialGroupIds = inScope ? state.initialGroupIds : EMPTY_STRING_LIST;
  const selectedGroupIds = inScope ? state.selectedGroupIds : EMPTY_STRING_LIST;
  const loading = canQuery && (!inScope || !state.loaded);
  const isDirty = !areIdSetsEqual(initialGroupIds, selectedGroupIds);

  const setSelectedGroupIds = useCallback(
    (next: string[]) => {
      if (!scopeKey) return;
      setState((prev) =>
        prev.scopeKey === scopeKey
          ? { ...prev, selectedGroupIds: next }
          : {
              scopeKey,
              loaded: true,
              policy: null,
              initialGroupIds: EMPTY_STRING_LIST,
              selectedGroupIds: next,
            }
      );
    },
    [scopeKey]
  );

  const commitBindings = useCallback(
    async ({
      staticId: resolvedStaticId,
      providerName,
      authIndex,
    }: {
      staticId: string;
      providerName?: string;
      authIndex?: string;
    }) => {
      if (!canQuery || !policy || !managerServiceBase || !managementKey || !isDirty) {
        return null;
      }
      const saved = await commitProviderGroupBindings({
        managerServiceBase,
        managementKey,
        policy,
        staticId: resolvedStaticId,
        providerName,
        authIndex,
        selectedGroupIds,
      });
      setState((prev) =>
        prev.scopeKey === scopeKey
          ? {
              ...prev,
              policy: saved,
              initialGroupIds: [...selectedGroupIds],
            }
          : prev
      );
      return saved;
    },
    [canQuery, isDirty, managementKey, managerServiceBase, policy, scopeKey, selectedGroupIds]
  );

  return {
    loading,
    policy,
    availableGroups: policy?.['provider-groups'] ?? EMPTY_GROUPS,
    initialGroupIds,
    selectedGroupIds,
    setSelectedGroupIds,
    isDirty,
    commitBindings,
  };
}
