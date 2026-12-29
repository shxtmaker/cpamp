import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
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

export type ProviderGroupBindingConflictReason =
  | 'missing_etag'
  | 'trial_hold'
  | 'group_list_changed'
  | 'target_membership_changed';

export class ProviderGroupBindingConflictError extends Error {
  readonly code = 'group_policy_conflict';
  readonly reason: ProviderGroupBindingConflictReason;
  readonly latestPolicy?: GroupPolicyResponse;

  constructor(
    reason: ProviderGroupBindingConflictReason,
    message: string,
    latestPolicy?: GroupPolicyResponse
  ) {
    super(message);
    this.name = 'ProviderGroupBindingConflictError';
    this.reason = reason;
    this.latestPolicy = latestPolicy;
  }
}

const EMPTY_STRING_LIST: string[] = [];
const EMPTY_GROUPS: ProviderGroupConfig[] = [];

const areIdSetsEqual = (a: readonly string[], b: readonly string[]): boolean => {
  const setA = new Set(a);
  const setB = new Set(b);
  if (setA.size !== setB.size) return false;
  for (const id of setB) {
    if (!setA.has(id)) return false;
  }
  return true;
};

const areOrderedStringsEqual = (a: readonly string[], b: readonly string[]): boolean => {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i += 1) {
    if (a[i] !== b[i]) return false;
  }
  return true;
};

const normalizeIdentitySet = (identities: readonly (string | undefined)[]): Set<string> => {
  const set = new Set<string>();
  for (const raw of identities) {
    const trimmed = String(raw ?? '').trim();
    if (trimmed) set.add(trimmed);
  }
  return set;
};

export function matchTargetGroupIds(
  groups: readonly ProviderGroupConfig[],
  identities: readonly (string | undefined)[]
): string[] {
  const candidates = normalizeIdentitySet(identities);
  if (candidates.size === 0) return [];
  return groups
    .filter((group) =>
      (group.members ?? []).some(
        (member) => member.kind === 'provider' && candidates.has(member.id)
      )
    )
    .map((group) => group.id);
}

export interface GroupMembershipDelta {
  addedGroupIds: string[];
  removedGroupIds: string[];
}

export function computeGroupMembershipDelta(
  initialGroupIds: readonly string[],
  selectedGroupIds: readonly string[]
): GroupMembershipDelta {
  const initialSet = new Set(initialGroupIds);
  const selectedSet = new Set(selectedGroupIds);
  const addedGroupIds: string[] = [];
  const removedGroupIds: string[] = [];

  for (const id of selectedSet) {
    if (!initialSet.has(id)) addedGroupIds.push(id);
  }
  for (const id of initialSet) {
    if (!selectedSet.has(id)) removedGroupIds.push(id);
  }
  return { addedGroupIds, removedGroupIds };
}

export interface DetectGroupPolicyConflictInput {
  initialPolicy: GroupPolicyResponse;
  freshPolicy: GroupPolicyResponse;
  initialGroupIds: readonly string[];
  targetIdentities: readonly (string | undefined)[];
  addedGroupIds: readonly string[];
}

/**
 * 核对重新拉取的最新分组策略快照是否被第三方并发修改：
 * 1. 必须包含有效非空 ETag（严禁丢弃 If-Match）；
 * 2. 分组列表（分组集合、启用状态、策略、备选链）不得发生第三方并发变动；
 * 3. 目标供应商当前的组成员关系不得与初始快照偏离。
 */
export function detectConcurrentGroupPolicyConflict({
  initialPolicy,
  freshPolicy,
  initialGroupIds,
  targetIdentities,
  addedGroupIds,
}: DetectGroupPolicyConflictInput): {
  reason: ProviderGroupBindingConflictReason;
  message: string;
} | null {
  if (freshPolicy.status === 'trial_hold_uninitialized') {
    return {
      reason: 'trial_hold',
      message: 'Group routing is in read-only trial hold.',
    };
  }
  if (!freshPolicy.etag?.trim()) {
    return {
      reason: 'missing_etag',
      message: 'Latest group policy is missing a strong ETag (If-Match required).',
    };
  }

  const initialGroups = initialPolicy['provider-groups'] ?? [];
  const freshGroups = freshPolicy['provider-groups'] ?? [];
  const initialById = new Map(initialGroups.map((group) => [group.id, group]));
  const freshById = new Map(freshGroups.map((group) => [group.id, group]));

  if (!areIdSetsEqual(Array.from(initialById.keys()), Array.from(freshById.keys()))) {
    return {
      reason: 'group_list_changed',
      message: 'Provider group list was modified concurrently.',
    };
  }

  for (const addedId of addedGroupIds) {
    if (!freshById.has(addedId)) {
      return {
        reason: 'group_list_changed',
        message: `Target group "${addedId}" no longer exists.`,
      };
    }
  }

  for (const [groupId, initialGroup] of initialById.entries()) {
    const freshGroup = freshById.get(groupId);
    if (!freshGroup) {
      return {
        reason: 'group_list_changed',
        message: `Group "${groupId}" was removed concurrently.`,
      };
    }
    if (
      Boolean(initialGroup.enabled) !== Boolean(freshGroup.enabled) ||
      (initialGroup.name ?? '') !== (freshGroup.name ?? '') ||
      (initialGroup.strategy ?? 'round-robin') !== (freshGroup.strategy ?? 'round-robin') ||
      !areOrderedStringsEqual(
        initialGroup['fallback-groups'] ?? [],
        freshGroup['fallback-groups'] ?? []
      )
    ) {
      return {
        reason: 'group_list_changed',
        message: `Group "${groupId}" configuration was modified concurrently.`,
      };
    }
  }

  const freshTargetGroupIds = matchTargetGroupIds(freshGroups, targetIdentities);
  if (!areIdSetsEqual(freshTargetGroupIds, initialGroupIds)) {
    return {
      reason: 'target_membership_changed',
      message: 'Target provider group memberships were modified concurrently.',
    };
  }

  return null;
}

export interface ApplyGroupMembershipDeltaInput {
  freshGroups: readonly ProviderGroupConfig[];
  staticId: string;
  targetIdentities?: readonly (string | undefined)[];
  addedGroupIds: readonly string[];
  removedGroupIds: readonly string[];
}

/**
 * 仅将本次编辑产生的 `addedGroupIds / removedGroupIds` 差集合并到最新分组列表，
 * 保留其他成员与未涉及分组的现状，避免盲目覆盖无关并发修改。
 */
export function applyGroupMembershipDelta({
  freshGroups,
  staticId,
  targetIdentities = [],
  addedGroupIds,
  removedGroupIds,
}: ApplyGroupMembershipDeltaInput): ProviderGroupConfig[] {
  const addedSet = new Set(addedGroupIds);
  const removedSet = new Set(removedGroupIds);
  const identitySet = normalizeIdentitySet([staticId, ...targetIdentities]);

  return freshGroups.map((group) => {
    const existingMembers = group.members ?? [];
    if (addedSet.has(group.id)) {
      const hasMember = existingMembers.some(
        (member) => member.kind === 'provider' && identitySet.has(member.id)
      );
      if (hasMember) {
        return group;
      }
      return {
        ...group,
        members: [...existingMembers, { kind: 'provider', id: staticId, weight: 1, enabled: true }],
      };
    }
    if (removedSet.has(group.id)) {
      const nextMembers = existingMembers.filter(
        (member) => !(member.kind === 'provider' && identitySet.has(member.id))
      );
      if (nextMembers.length === existingMembers.length) {
        return group;
      }
      return {
        ...group,
        members: nextMembers,
      };
    }
    return group;
  });
}

export interface CommitProviderGroupBindingInput {
  managerServiceBase: string;
  managementKey: string;
  policy: GroupPolicyResponse;
  staticId: string;
  providerName?: string;
  authIndex?: string;
  selectedGroupIds: readonly string[];
  initialGroupIds?: readonly string[];
  targetIdentities?: readonly (string | undefined)[];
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
  initialGroupIds,
  targetIdentities = [],
}: CommitProviderGroupBindingInput): Promise<GroupPolicyResponse> {
  if (!policy.etag?.trim()) {
    throw new ProviderGroupBindingConflictError(
      'missing_etag',
      'Group policy is missing a strong ETag (If-Match required).',
      policy
    );
  }

  const allIdentities = [staticId, ...targetIdentities];
  const resolvedInitialGroupIds =
    initialGroupIds ?? matchTargetGroupIds(policy['provider-groups'] ?? [], allIdentities);
  const { addedGroupIds, removedGroupIds } = computeGroupMembershipDelta(
    resolvedInitialGroupIds,
    selectedGroupIds
  );

  const nextGroups = applyGroupMembershipDelta({
    freshGroups: policy['provider-groups'] ?? [],
    staticId,
    targetIdentities: allIdentities,
    addedGroupIds,
    removedGroupIds,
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

export interface CommitProviderGroupBindingRebaseInput {
  managerServiceBase: string;
  managementKey: string;
  initialPolicy: GroupPolicyResponse;
  initialGroupIds: readonly string[];
  selectedGroupIds: readonly string[];
  staticId: string;
  providerName?: string;
  authIndex?: string;
  targetIdentities?: readonly (string | undefined)[];
  isCurrent?: () => boolean;
}

/**
 * 两步保存的第二步：先重新 `GET /routing/group-policy` 获取最新 ETag 与 applied_rev，
 * 校验分组列表与目标成员关系未被第三方并发改写后，仅合并差集并以最新 If-Match 提交 PUT。
 */
export async function commitProviderGroupBindingsWithRebase({
  managerServiceBase,
  managementKey,
  initialPolicy,
  initialGroupIds,
  selectedGroupIds,
  staticId,
  providerName,
  authIndex,
  targetIdentities = [],
  isCurrent,
}: CommitProviderGroupBindingRebaseInput): Promise<GroupPolicyResponse | null> {
  const freshPolicy = await extensionsApi.getGroupPolicy(managerServiceBase, managementKey);
  if (isCurrent && !isCurrent()) {
    return null;
  }
  const allIdentities = [staticId, ...targetIdentities];
  const { addedGroupIds, removedGroupIds } = computeGroupMembershipDelta(
    initialGroupIds,
    selectedGroupIds
  );

  const conflict = detectConcurrentGroupPolicyConflict({
    initialPolicy,
    freshPolicy,
    initialGroupIds,
    targetIdentities: allIdentities,
    addedGroupIds,
  });
  if (conflict) {
    throw new ProviderGroupBindingConflictError(conflict.reason, conflict.message, freshPolicy);
  }

  const nextGroups = applyGroupMembershipDelta({
    freshGroups: freshPolicy['provider-groups'] ?? [],
    staticId,
    targetIdentities: allIdentities,
    addedGroupIds,
    removedGroupIds,
  });

  if (isCurrent && !isCurrent()) {
    return null;
  }

  return extensionsApi.saveGroupPolicy(managerServiceBase, managementKey, {
    etag: freshPolicy.etag,
    expected_applied_rev: freshPolicy.applied_rev,
    'provider-groups': nextGroups,
    'group-routing': freshPolicy['group-routing'],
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
  /**
   * 固定编辑会话标识（如 `openai:0` 或 `openai:new`）；提供后第一步保存更新本地列表
   * 或补写静态 ID 时不会误重置草稿与初始策略快照。
   */
  sessionKey?: string;
  /** 第一步保存完成或待重试分组期间锁定当前草稿，避免本地列表更新触发重载。 */
  preserveDraft?: boolean;
}

export interface ProviderGroupBindingState {
  loading: boolean;
  reloading: boolean;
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
    mode?: 'direct' | 'rebase';
  }) => Promise<GroupPolicyResponse | null>;
  reloadLatestPolicy: (options?: {
    preserveDraft?: boolean;
    extraIdentities?: readonly (string | undefined)[];
  }) => Promise<GroupPolicyResponse | null>;
}

export function useProviderGroupBinding({
  enabled,
  managerServiceBase,
  staticId,
  fallbackName,
  sessionKey,
  preserveDraft = false,
}: UseProviderGroupBindingOptions): ProviderGroupBindingState {
  const managementKey = useDirectAuthStore((state) => state.managementKey);
  const canQuery = Boolean(enabled && managerServiceBase && managementKey);
  const scopeKey = canQuery
    ? sessionKey
      ? `${managerServiceBase}\u001f${managementKey}\u001f${sessionKey}`
      : `${managerServiceBase}\u001f${managementKey}\u001f${staticId ?? ''}\u001f${fallbackName ?? ''}`
    : '';

  const [state, setState] = useState<{
    scopeKey: string;
    loaded: boolean;
    reloading: boolean;
    policy: GroupPolicyResponse | null;
    initialGroupIds: string[];
    selectedGroupIds: string[] | null;
    initialIdentities: string[];
    identityLocked: boolean;
  }>({
    scopeKey: '',
    loaded: false,
    reloading: false,
    policy: null,
    initialGroupIds: EMPTY_STRING_LIST,
    selectedGroupIds: null,
    initialIdentities: EMPTY_STRING_LIST,
    identityLocked: false,
  });

  const abortRef = useRef<AbortController | null>(null);
  const reloadRequestIdRef = useRef(0);
  const latestScopeKeyRef = useRef(scopeKey);
  const latestStaticIdRef = useRef(staticId);
  const latestFallbackNameRef = useRef(fallbackName);

  useEffect(() => {
    latestScopeKeyRef.current = scopeKey;
    latestStaticIdRef.current = staticId;
    latestFallbackNameRef.current = fallbackName;
  }, [fallbackName, scopeKey, staticId]);

  useEffect(() => {
    if (!canQuery || !scopeKey) {
      abortRef.current?.abort();
      return;
    }

    const controller = new AbortController();
    abortRef.current?.abort();
    abortRef.current = controller;
    reloadRequestIdRef.current += 1;

    extensionsApi
      .getGroupPolicy(managerServiceBase, managementKey, controller.signal)
      .then((res) => {
        if (controller.signal.aborted) return;
        if (res.status === 'trial_hold_uninitialized') {
          setState({
            scopeKey,
            loaded: true,
            reloading: false,
            policy: null,
            initialGroupIds: EMPTY_STRING_LIST,
            selectedGroupIds: null,
            initialIdentities: EMPTY_STRING_LIST,
            identityLocked: false,
          });
          return;
        }
        const identities = Array.from(
          normalizeIdentitySet([latestStaticIdRef.current, latestFallbackNameRef.current])
        );
        const matched = matchTargetGroupIds(res['provider-groups'] ?? [], identities);
        setState({
          scopeKey,
          loaded: true,
          reloading: false,
          policy: res,
          initialGroupIds: matched,
          selectedGroupIds: null,
          initialIdentities: identities,
          identityLocked: false,
        });
      })
      .catch(() => {
        if (controller.signal.aborted) return;
        setState({
          scopeKey,
          loaded: true,
          reloading: false,
          policy: null,
          initialGroupIds: EMPTY_STRING_LIST,
          selectedGroupIds: null,
          initialIdentities: EMPTY_STRING_LIST,
          identityLocked: false,
        });
      });

    return () => controller.abort();
  }, [canQuery, managementKey, managerServiceBase, scopeKey]);

  const inScope = Boolean(scopeKey) && state.scopeKey === scopeKey;
  const policy = inScope ? state.policy : null;

  // When sessionKey is used, the provider's initial staticId/name may arrive right after
  // mount config fetch completes. Derive initial memberships dynamically while unlocked
  // so no cascading setState-in-effect is needed and locked Step 1 state is never overwritten.
  const derivedIdentitySet = useMemo(() => {
    if (!inScope || !policy) return EMPTY_STRING_LIST;
    if (!sessionKey || preserveDraft || state.identityLocked) {
      return state.initialIdentities;
    }
    const nextIdentities = Array.from(normalizeIdentitySet([staticId, fallbackName]));
    return nextIdentities.length > 0 ? nextIdentities : state.initialIdentities;
  }, [
    fallbackName,
    inScope,
    policy,
    preserveDraft,
    sessionKey,
    state.identityLocked,
    state.initialIdentities,
    staticId,
  ]);

  const initialGroupIds = useMemo(() => {
    if (!inScope || !policy) return EMPTY_STRING_LIST;
    if (
      !sessionKey ||
      preserveDraft ||
      state.identityLocked ||
      areIdSetsEqual(derivedIdentitySet, state.initialIdentities)
    ) {
      return state.initialGroupIds;
    }
    return matchTargetGroupIds(policy['provider-groups'] ?? [], derivedIdentitySet);
  }, [
    derivedIdentitySet,
    inScope,
    policy,
    preserveDraft,
    sessionKey,
    state.identityLocked,
    state.initialGroupIds,
    state.initialIdentities,
  ]);

  const selectedGroupIds = inScope
    ? state.selectedGroupIds ?? initialGroupIds
    : EMPTY_STRING_LIST;
  const initialIdentities = derivedIdentitySet;
  const loading = canQuery && (!inScope || !state.loaded);
  const reloading = inScope && state.reloading;
  const isDirty = !areIdSetsEqual(initialGroupIds, selectedGroupIds);

  const setSelectedGroupIds = useCallback(
    (next: string[]) => {
      if (!scopeKey) return;
      setState((prev) =>
        prev.scopeKey === scopeKey
          ? {
              ...prev,
              initialGroupIds,
              initialIdentities,
              selectedGroupIds: next,
              identityLocked: true,
            }
          : {
              scopeKey,
              loaded: true,
              reloading: false,
              policy: null,
              initialGroupIds: EMPTY_STRING_LIST,
              selectedGroupIds: next,
              initialIdentities: EMPTY_STRING_LIST,
              identityLocked: true,
            }
      );
    },
    [initialGroupIds, initialIdentities, scopeKey]
  );

  const reloadLatestPolicy = useCallback(
    async (options?: {
      preserveDraft?: boolean;
      extraIdentities?: readonly (string | undefined)[];
    }): Promise<GroupPolicyResponse | null> => {
      if (!canQuery || !managerServiceBase || !managementKey || !scopeKey) {
        return null;
      }
      const reqId = (reloadRequestIdRef.current += 1);
      setState((prev) => (prev.scopeKey === scopeKey ? { ...prev, reloading: true } : prev));
      try {
        const fresh = await extensionsApi.getGroupPolicy(managerServiceBase, managementKey);
        if (reloadRequestIdRef.current !== reqId) return null;
        if (fresh.status === 'trial_hold_uninitialized') {
          setState((prev) =>
            prev.scopeKey === scopeKey
              ? {
                  ...prev,
                  loaded: true,
                  reloading: false,
                  policy: null,
                  initialGroupIds: EMPTY_STRING_LIST,
                  identityLocked: true,
                }
              : prev
          );
          return null;
        }
        const identities = Array.from(
          normalizeIdentitySet([
            ...initialIdentities,
            latestStaticIdRef.current,
            latestFallbackNameRef.current,
            ...(options?.extraIdentities ?? []),
          ])
        );
        const freshGroups = fresh['provider-groups'] ?? [];
        const validGroupIdSet = new Set(freshGroups.map((g) => g.id));
        const matched = matchTargetGroupIds(freshGroups, identities);
        setState((prev) => {
          if (prev.scopeKey !== scopeKey) return prev;
          const prevSelected = prev.selectedGroupIds ?? matched;
          const nextSelected = options?.preserveDraft
            ? prevSelected.filter((id) => validGroupIdSet.has(id))
            : matched;
          return {
            ...prev,
            loaded: true,
            reloading: false,
            policy: fresh,
            initialGroupIds: matched,
            selectedGroupIds: nextSelected,
            initialIdentities: identities,
            identityLocked: true,
          };
        });
        return fresh;
      } catch (err) {
        if (reloadRequestIdRef.current === reqId) {
          setState((prev) => (prev.scopeKey === scopeKey ? { ...prev, reloading: false } : prev));
        }
        throw err;
      }
    },
    [canQuery, initialIdentities, managementKey, managerServiceBase, scopeKey]
  );

  const commitBindings = useCallback(
    async ({
      staticId: resolvedStaticId,
      providerName,
      authIndex,
      mode = 'direct',
    }: {
      staticId: string;
      providerName?: string;
      authIndex?: string;
      mode?: 'direct' | 'rebase';
    }) => {
      if (!canQuery || !policy || !managerServiceBase || !managementKey || !isDirty) {
        return null;
      }
      const activeScopeKey = scopeKey;
      const isCurrentScope = () => latestScopeKeyRef.current === activeScopeKey;
      const targetIdentities = [
        resolvedStaticId,
        ...initialIdentities,
        latestStaticIdRef.current,
        latestFallbackNameRef.current,
      ];
      const saved =
        mode === 'rebase'
          ? await commitProviderGroupBindingsWithRebase({
              managerServiceBase,
              managementKey,
              initialPolicy: policy,
              initialGroupIds,
              selectedGroupIds,
              staticId: resolvedStaticId,
              providerName,
              authIndex,
              targetIdentities,
              isCurrent: isCurrentScope,
            })
          : await commitProviderGroupBindings({
              managerServiceBase,
              managementKey,
              policy,
              staticId: resolvedStaticId,
              providerName,
              authIndex,
              selectedGroupIds,
              initialGroupIds,
              targetIdentities,
            });
      if (!saved || !isCurrentScope()) {
        return null;
      }
      setState((prev) =>
        prev.scopeKey === activeScopeKey
          ? {
              ...prev,
              policy: saved,
              initialGroupIds: [...selectedGroupIds],
              selectedGroupIds: [...selectedGroupIds],
              initialIdentities: Array.from(
                normalizeIdentitySet([...initialIdentities, resolvedStaticId])
              ),
              identityLocked: true,
            }
          : prev
      );
      return saved;
    },
    [
      canQuery,
      initialGroupIds,
      initialIdentities,
      isDirty,
      managementKey,
      managerServiceBase,
      policy,
      scopeKey,
      selectedGroupIds,
    ]
  );

  return {
    loading,
    reloading,
    policy,
    availableGroups: policy?.['provider-groups'] ?? EMPTY_GROUPS,
    initialGroupIds,
    selectedGroupIds,
    setSelectedGroupIds,
    isDirty,
    commitBindings,
    reloadLatestPolicy,
  };
}
