import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  extensionsApi,
  type ExtensionsApiError,
} from '@/services/api/extensions';
import { useAuthStore as useDirectAuthStore } from '@/stores/useAuthStore';
import type { ExtensionRuntimeMode } from '@/components/providers/hooks/useExtensionCapabilities';
import type {
  ExtensionCapabilitiesResponse,
  GroupMemberKind,
  GroupPolicyResponse,
  ProviderBindingUpsert,
  ProviderGroupConfig,
  RoutingTargetItem,
  WireUint64,
} from '@/types';
import {
  isStrongEtag,
  parseWireUint64,
  useMonotonicScopeGeneration,
} from '@/utils/connectionScopeGeneration';

export type ProviderTargetFamily =
  | 'openai'
  | 'claude'
  | 'gemini'
  | 'codex'
  | 'vertex'
  | 'interactions'
  | 'xai'
  | 'meta';

/**
 * Generates or retains a persistent static ID for a provider/key so staged save
 * and group binding always reference a stable, unambiguous identity.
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

/**
 * Resolves the canonical CPA `TargetKind` for a provider edit family:
 * - `openai` (openai-compatibility) persists `id` on the provider group node -> `'provider'`
 * - Native key families (`claude`, `gemini`, `codex`, `vertex`, etc.) persist `id` on `keys[].id` -> `'key'`
 */
export function resolveDefaultTargetKindForProvider(
  providerKind?: ProviderTargetFamily | string
): 'provider' | 'key' {
  const normalized = String(providerKind ?? '').trim().toLowerCase();
  if (
    normalized === 'claude' ||
    normalized === 'gemini' ||
    normalized === 'codex' ||
    normalized === 'vertex' ||
    normalized === 'interactions' ||
    normalized === 'xai' ||
    normalized === 'meta'
  ) {
    return 'key';
  }
  return 'provider';
}

export type ProviderGroupBindingConflictReason =
  | 'missing_etag'
  | 'weak_etag'
  | 'trial_hold'
  | 'group_list_changed'
  | 'target_membership_changed'
  | 'missing_preconditions'
  | 'unsafe_integer_precondition'
  | 'missing_binding_rev'
  | 'binding_rev_mismatch'
  | 'ambiguous_target'
  | 'generation_mismatch'
  | 'precondition_failed'
  | 'client_precondition_required'
  | 'preview_required'
  | 'preview_mismatch'
  | 'unsupported'
  | 'read_only';

export class ProviderGroupBindingConflictError extends Error {
  readonly code: string;
  readonly status?: number;
  readonly reason: ProviderGroupBindingConflictReason;
  readonly latestPolicy?: GroupPolicyResponse;

  constructor(
    reason: ProviderGroupBindingConflictReason,
    message: string,
    latestPolicy?: GroupPolicyResponse,
    options?: { code?: string; status?: number }
  ) {
    super(message);
    this.name = 'ProviderGroupBindingConflictError';
    this.reason = reason;
    this.latestPolicy = latestPolicy;
    this.code = options?.code ?? 'group_policy_conflict';
    this.status = options?.status;
  }
}

export type RoutingTargetMatchResult =
  | {
      status: 'unique';
      target: RoutingTargetItem;
      targetKind: GroupMemberKind;
      bindingRev: string;
    }
  | {
      status: 'missing';
    }
  | {
      status: 'duplicate';
      matchCount: number;
    }
  | {
      status: 'invalid_binding_rev';
      target: RoutingTargetItem;
    };

export function isValidBindingRev(value: unknown): value is string {
  if (typeof value !== 'string') return false;
  const trimmed = value.trim();
  return Boolean(trimmed) && trimmed.toLowerCase() !== 'default';
}

const NATIVE_ONLY_PROVIDERS = new Set([
  'claude',
  'gemini',
  'codex',
  'vertex',
  'interactions',
  'xai',
  'meta',
]);

function targetMatchesProviderFamily(
  target: RoutingTargetItem,
  providerKind?: ProviderTargetFamily | string
): boolean {
  const normalizedFamily = String(providerKind ?? '').trim().toLowerCase();
  if (!normalizedFamily) return true;
  const targetProvider = String(target.provider ?? '').trim().toLowerCase();
  if (normalizedFamily === 'openai') {
    if (target.target_kind !== 'provider') return false;
    return !NATIVE_ONLY_PROVIDERS.has(targetProvider) || targetProvider === 'openai-compatibility';
  }
  return targetProvider === normalizedFamily;
}

/**
 * Strictly resolves a single target in CPA's `/routing/targets` catalog by exact `static_id`
 * and provider family. Never falls back to display name or index; rejects missing, duplicate,
 * or invalid `binding_rev` entries.
 */
export function resolveUniqueRoutingTarget(
  targets: readonly RoutingTargetItem[],
  options: {
    staticId: string;
    providerKind?: ProviderTargetFamily | string;
    expectedTargetKind?: GroupMemberKind;
  }
): RoutingTargetMatchResult {
  const trimmedStaticId = String(options.staticId ?? '').trim();
  if (!trimmedStaticId) {
    return { status: 'missing' };
  }

  const matches = targets.filter((target) => {
    const tStaticId = String(target.static_id ?? '').trim();
    const tTargetId = String(target.target_id ?? '').trim();
    const idMatched = tStaticId ? tStaticId === trimmedStaticId : tTargetId === trimmedStaticId;
    if (!idMatched) return false;
    if (options.expectedTargetKind && target.target_kind !== options.expectedTargetKind) {
      return false;
    }
    return targetMatchesProviderFamily(target, options.providerKind);
  });

  if (matches.length === 0) {
    return { status: 'missing' };
  }
  if (matches.length > 1) {
    return { status: 'duplicate', matchCount: matches.length };
  }
  const matched = matches[0];
  if (!isValidBindingRev(matched.binding_rev)) {
    return { status: 'invalid_binding_rev', target: matched };
  }
  return {
    status: 'unique',
    target: matched,
    targetKind: matched.target_kind,
    bindingRev: matched.binding_rev.trim(),
  };
}

/**
 * Builds a compliant `provider_bindings[]` entry matching CPA `v8_handler.go` & Manager `extrouting`:
 * - Uses the authoritative `TargetKind` (`'provider'` or `'key'`).
 * - Includes `expected_binding_rev`.
 * - Includes `name` ONLY for `kind === 'provider'` (omitted for native `kind === 'key'` because
 *   CPA rejects `kind="key"` when `name` differs from an empty/auto YAML group name).
 */
export function buildProviderBindingUpsert(input: {
  kind: GroupMemberKind;
  staticId: string;
  expectedBindingRev?: string;
  providerName?: string;
  authIndex?: string;
}): ProviderBindingUpsert {
  const kind = input.kind;
  const staticId = String(input.staticId ?? '').trim();
  const expectedBindingRev = String(input.expectedBindingRev ?? '').trim();
  const providerName = String(input.providerName ?? '').trim();
  const authIndex = String(input.authIndex ?? '').trim();

  return {
    kind,
    static_id: staticId,
    ...(expectedBindingRev ? { expected_binding_rev: expectedBindingRev } : {}),
    ...(kind === 'provider' && providerName ? { name: providerName } : {}),
    ...(authIndex ? { auth_index: authIndex } : {}),
  };
}

export interface ValidatedGroupPolicyPreconditions {
  etag: string;
  expected_server_id: string;
  expected_boot_id: string;
  expected_applied_rev: WireUint64;
  expected_connection_epoch?: WireUint64;
}

/**
 * Validates and builds strong preconditions branched by runtime mode (Correction #4):
 * - Full Web: requires strong `If-Match` ETag, `expected_server_id`, `expected_boot_id`,
 *   `expected_connection_epoch` (safe integer or lossless base-10 string), `expected_applied_rev`,
 *   and valid `expected_binding_rev` on every `provider_bindings[]` entry.
 * - Panel Lite: requires CPA native 4 strong preconditions (`etag`, `expected_server_id`,
 *   `expected_boot_id`, `expected_applied_rev`) plus `provider_bindings[].expected_binding_rev`;
 *   does NOT require Manager-only `expected_connection_epoch` or `allowed_actions`.
 */
export function validateAndBuildGroupPolicyPreconditions(input: {
  runtimeMode: ExtensionRuntimeMode;
  policy: GroupPolicyResponse;
  capabilities?: ExtensionCapabilitiesResponse | null;
  connectionEpoch?: number;
  connectionEpochStr?: string;
  bindings?: readonly ProviderBindingUpsert[];
}): ValidatedGroupPolicyPreconditions {
  const { runtimeMode, policy, capabilities, bindings } = input;
  const rawEtag = String(policy.etag ?? '').trim();
  if (!rawEtag) {
    throw new ProviderGroupBindingConflictError(
      'missing_etag',
      'Group policy is missing a strong ETag (If-Match required).',
      policy,
      { code: 'precondition_required', status: 428 }
    );
  }
  if (!isStrongEtag(rawEtag)) {
    throw new ProviderGroupBindingConflictError(
      'weak_etag',
      'Weak or wildcard ETag is rejected; reload a strong ETag before saving.',
      policy,
      { code: 'weak_etag_rejected', status: 412 }
    );
  }

  const serverId = String(policy.server_id || capabilities?.server_id || '').trim();
  const bootId = String(policy.boot_id || capabilities?.boot_id || '').trim();
  if (!serverId || !bootId) {
    throw new ProviderGroupBindingConflictError(
      'missing_preconditions',
      'Group policy is missing required server_id or boot_id precondition.',
      policy,
      { code: 'client_precondition_required', status: 428 }
    );
  }

  const parsedAppliedRev = parseWireUint64(
    'expected_applied_rev',
    policy.applied_rev,
    policy.applied_rev_str
  );
  if (!parsedAppliedRev.ok) {
    throw new ProviderGroupBindingConflictError(
      parsedAppliedRev.code === 'unsafe_integer_precondition'
        ? 'unsafe_integer_precondition'
        : 'missing_preconditions',
      parsedAppliedRev.message,
      policy,
      {
        code: parsedAppliedRev.code,
        status: parsedAppliedRev.code === 'unsafe_integer_precondition' ? 400 : 428,
      }
    );
  }

  if (bindings && bindings.length > 0) {
    for (const binding of bindings) {
      if (!binding.static_id?.trim()) {
        throw new ProviderGroupBindingConflictError(
          'missing_preconditions',
          'provider_bindings entry is missing static_id.',
          policy,
          { code: 'invalid_provider_binding', status: 422 }
        );
      }
      if (!isValidBindingRev(binding.expected_binding_rev)) {
        throw new ProviderGroupBindingConflictError(
          'missing_binding_rev',
          `provider_bindings entry "${binding.static_id}" is missing a verified expected_binding_rev.`,
          policy,
          { code: 'binding_rev_mismatch', status: 409 }
        );
      }
    }
  }

  if (runtimeMode === 'full_web') {
    const epochNum =
      policy.connection_epoch ?? input.connectionEpoch ?? capabilities?.connection_epoch;
    const epochStr =
      policy.connection_epoch_str ?? input.connectionEpochStr ?? capabilities?.connection_epoch_str;
    const parsedEpoch = parseWireUint64('expected_connection_epoch', epochNum, epochStr);
    if (!parsedEpoch.ok) {
      throw new ProviderGroupBindingConflictError(
        parsedEpoch.code === 'unsafe_integer_precondition'
          ? 'unsafe_integer_precondition'
          : 'missing_preconditions',
        parsedEpoch.message,
        policy,
        {
          code: parsedEpoch.code,
          status: parsedEpoch.code === 'unsafe_integer_precondition' ? 400 : 428,
        }
      );
    }

    return {
      etag: rawEtag,
      expected_server_id: serverId,
      expected_boot_id: bootId,
      expected_applied_rev: parsedAppliedRev.value,
      expected_connection_epoch: parsedEpoch.value,
    };
  }

  // Panel Lite: CPA native 4 strong preconditions only (no Manager connection_epoch).
  if (!parsedAppliedRev.isSafeNumber) {
    throw new ProviderGroupBindingConflictError(
      'unsafe_integer_precondition',
      'expected_applied_rev exceeds JavaScript safe integer range for direct CPA write.',
      policy,
      { code: 'unsafe_integer_precondition', status: 400 }
    );
  }
  return {
    etag: rawEtag,
    expected_server_id: serverId,
    expected_boot_id: bootId,
    expected_applied_rev: parsedAppliedRev.value,
  };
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
  identities: readonly (string | undefined)[],
  targetKind: GroupMemberKind = 'provider'
): string[] {
  const candidates = normalizeIdentitySet(identities);
  if (candidates.size === 0) return [];
  return groups
    .filter((group) =>
      (group.members ?? []).some(
        (member) => member.kind === targetKind && candidates.has(member.id)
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
  targetKind?: GroupMemberKind;
  addedGroupIds: readonly string[];
}

/**
 * Verifies that a freshly re-fetched group policy snapshot was not concurrently altered:
 * 1. Must carry a valid strong ETag (never drop `If-Match` or accept weak/wildcard tags).
 * 2. Group list (IDs, enabled state, strategy, fallback chains) must not drift concurrently.
 * 3. Target provider/key memberships must still match the initial snapshot.
 */
export function detectConcurrentGroupPolicyConflict({
  initialPolicy,
  freshPolicy,
  initialGroupIds,
  targetIdentities,
  targetKind = 'provider',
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
  if (!isStrongEtag(freshPolicy.etag)) {
    return {
      reason: 'weak_etag',
      message: 'Latest group policy returned a weak or invalid ETag.',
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

  const freshTargetGroupIds = matchTargetGroupIds(freshGroups, targetIdentities, targetKind);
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
  targetKind?: GroupMemberKind;
  targetIdentities?: readonly (string | undefined)[];
  addedGroupIds: readonly string[];
  removedGroupIds: readonly string[];
}

/**
 * Merges only the edited `addedGroupIds / removedGroupIds` delta onto the latest group list,
 * preserving concurrent edits to other members and groups.
 */
export function applyGroupMembershipDelta({
  freshGroups,
  staticId,
  targetKind = 'provider',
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
        (member) => member.kind === targetKind && identitySet.has(member.id)
      );
      if (hasMember) {
        return group;
      }
      return {
        ...group,
        members: [...existingMembers, { kind: targetKind, id: staticId, weight: 1, enabled: true }],
      };
    }
    if (removedSet.has(group.id)) {
      const nextMembers = existingMembers.filter(
        (member) => !(member.kind === targetKind && identitySet.has(member.id))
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

function isAbortLikeError(err: unknown): boolean {
  if (!err || typeof err !== 'object') return false;
  const rec = err as { name?: unknown; code?: unknown };
  return (
    rec.name === 'AbortError' ||
    rec.name === 'CanceledError' ||
    rec.code === 'ERR_CANCELED' ||
    rec.code === 'ABORT_ERR'
  );
}

/**
 * Determines whether a Step 2 error is a 409/412 conflict or an ambiguous/unknown network outcome
 * that warrants a policy readback check to see if the desired group memberships were already applied.
 */
export function isAmbiguousOrConflictGroupWriteError(err: unknown): boolean {
  if (isAbortLikeError(err)) return false;
  if (err instanceof ProviderGroupBindingConflictError) {
    return (
      err.status === 409 ||
      err.status === 412 ||
      err.reason === 'precondition_failed' ||
      err.reason === 'generation_mismatch' ||
      err.reason === 'binding_rev_mismatch'
    );
  }
  const apiErr = err as ExtensionsApiError | undefined;
  const status = apiErr?.status;
  if (status === 409 || status === 412 || status === 502 || status === 503 || status === 504) {
    return true;
  }
  if (status === undefined) {
    const code = String(apiErr?.code ?? '').toUpperCase();
    const message = String(apiErr?.message ?? '').toLowerCase();
    if (
      code === 'ECONNABORTED' ||
      code === 'ERR_NETWORK' ||
      code === 'ETIMEDOUT' ||
      message.includes('timeout') ||
      message.includes('network') ||
      message.includes('disconnected') ||
      message.includes('412') ||
      message.includes('409') ||
      message.includes('502') ||
      message.includes('503') ||
      message.includes('504')
    ) {
      return true;
    }
  }
  return false;
}

export function classifyGroupSaveApiError(
  err: unknown,
  latestPolicy?: GroupPolicyResponse
): ProviderGroupBindingConflictError | null {
  if (err instanceof ProviderGroupBindingConflictError) {
    return latestPolicy && !err.latestPolicy
      ? new ProviderGroupBindingConflictError(err.reason, err.message, latestPolicy, {
          code: err.code,
          status: err.status,
        })
      : err;
  }
  const apiErr = err as ExtensionsApiError | undefined;
  const status = apiErr?.status;
  const code = String(apiErr?.code ?? '').trim();
  const message =
    (err instanceof Error ? err.message : typeof err === 'string' ? err : '') ||
    'Group policy save conflict.';

  if (code === 'unsafe_integer_precondition') {
    return new ProviderGroupBindingConflictError('unsafe_integer_precondition', message, latestPolicy, {
      code,
      status,
    });
  }
  if (code === 'weak_etag_rejected') {
    return new ProviderGroupBindingConflictError('weak_etag', message, latestPolicy, {
      code,
      status,
    });
  }
  if (code === 'client_precondition_required') {
    return new ProviderGroupBindingConflictError(
      'client_precondition_required',
      message,
      latestPolicy,
      { code, status }
    );
  }
  if (code === 'preview_confirmation_required') {
    return new ProviderGroupBindingConflictError('preview_required', message, latestPolicy, {
      code,
      status,
    });
  }
  if (
    code === 'preview_digest_mismatch' ||
    code === 'preview_expired' ||
    code === 'preview_invalid' ||
    code === 'preview_session_mismatch'
  ) {
    return new ProviderGroupBindingConflictError('preview_mismatch', message, latestPolicy, {
      code,
      status,
    });
  }
  if (code === 'binding_rev_mismatch') {
    return new ProviderGroupBindingConflictError('binding_rev_mismatch', message, latestPolicy, {
      code,
      status,
    });
  }
  if (code === 'ambiguous_target') {
    return new ProviderGroupBindingConflictError('ambiguous_target', message, latestPolicy, {
      code,
      status,
    });
  }
  if (code === 'generation_mismatch' || code === 'identity_not_persisted') {
    return new ProviderGroupBindingConflictError('generation_mismatch', message, latestPolicy, {
      code,
      status,
    });
  }
  if (status === 412 || code === 'precondition_failed') {
    return new ProviderGroupBindingConflictError('precondition_failed', message, latestPolicy, {
      code: code || 'precondition_failed',
      status: status ?? 412,
    });
  }
  if (status === 409) {
    return new ProviderGroupBindingConflictError('generation_mismatch', message, latestPolicy, {
      code: code || 'conflict',
      status: 409,
    });
  }
  if (status === 428) {
    return new ProviderGroupBindingConflictError('missing_preconditions', message, latestPolicy, {
      code: code || 'precondition_required',
      status: 428,
    });
  }
  if (status === 501 || code === 'extension_unsupported') {
    return new ProviderGroupBindingConflictError('unsupported', message, latestPolicy, {
      code: code || 'extension_unsupported',
      status: status ?? 501,
    });
  }
  if (
    status === 403 ||
    code === 'write_mode_observe' ||
    code === 'action_not_enabled' ||
    code === 'read_only'
  ) {
    return new ProviderGroupBindingConflictError('read_only', message, latestPolicy, {
      code: code || 'read_only',
      status: status ?? 403,
    });
  }
  return null;
}

async function fetchGroupPolicyForRuntime(
  runtimeMode: ExtensionRuntimeMode,
  managerServiceBase: string,
  managementKey: string,
  signal?: AbortSignal
): Promise<GroupPolicyResponse> {
  if (runtimeMode === 'panel_lite') {
    return extensionsApi.getDirectCpaGroupPolicy(signal);
  }
  return extensionsApi.getGroupPolicy(managerServiceBase, managementKey, signal);
}

async function fetchRoutingTargetsForRuntime(
  runtimeMode: ExtensionRuntimeMode,
  managerServiceBase: string,
  managementKey: string,
  signal?: AbortSignal
) {
  if (runtimeMode === 'panel_lite') {
    return extensionsApi.getDirectCpaRoutingTargets(signal);
  }
  return extensionsApi.getRoutingTargets(managerServiceBase, managementKey, signal);
}

async function putGroupPolicyForRuntime(
  runtimeMode: ExtensionRuntimeMode,
  managerServiceBase: string,
  managementKey: string,
  preconditions: ValidatedGroupPolicyPreconditions,
  nextGroups: ProviderGroupConfig[],
  groupRouting: GroupPolicyResponse['group-routing'],
  bindings: ProviderBindingUpsert[],
  signal?: AbortSignal
): Promise<GroupPolicyResponse> {
  if (runtimeMode === 'panel_lite') {
    return extensionsApi.saveDirectCpaGroupPolicy(
      {
        etag: preconditions.etag,
        expected_server_id: preconditions.expected_server_id,
        expected_boot_id: preconditions.expected_boot_id,
        expected_applied_rev: preconditions.expected_applied_rev,
        'provider-groups': nextGroups,
        'group-routing': groupRouting,
        provider_bindings: bindings,
      },
      signal
    );
  }
  return extensionsApi.saveGroupPolicy(
    managerServiceBase,
    managementKey,
    {
      etag: preconditions.etag,
      expected_server_id: preconditions.expected_server_id,
      expected_boot_id: preconditions.expected_boot_id,
      expected_connection_epoch: preconditions.expected_connection_epoch,
      expected_applied_rev: preconditions.expected_applied_rev,
      'provider-groups': nextGroups,
      'group-routing': groupRouting,
      provider_bindings: bindings,
    },
    signal
  );
}

export interface CommitProviderGroupBindingInput {
  runtimeMode?: ExtensionRuntimeMode;
  managerServiceBase: string;
  managementKey: string;
  policy: GroupPolicyResponse;
  capabilities?: ExtensionCapabilitiesResponse | null;
  connectionEpoch?: number;
  connectionEpochStr?: string;
  providerKind?: ProviderTargetFamily;
  targetKind?: GroupMemberKind;
  staticId: string;
  expectedBindingRev?: string;
  providerName?: string;
  authIndex?: string;
  selectedGroupIds: readonly string[];
  initialGroupIds?: readonly string[];
  targetIdentities?: readonly (string | undefined)[];
  isCurrent?: () => boolean;
  signal?: AbortSignal;
}

/**
 * Single-step conditional group binding write (Case A) supporting both Full Web and Panel Lite.
 * Checks generation + AbortSignal before and after every await, and on 409/412 or unknown
 * transport error reads back current policy first to check if desired state is already applied.
 */
export async function commitProviderGroupBindings({
  runtimeMode = 'full_web',
  managerServiceBase,
  managementKey,
  policy,
  capabilities,
  connectionEpoch,
  connectionEpochStr,
  providerKind,
  targetKind,
  staticId,
  expectedBindingRev,
  providerName,
  authIndex,
  selectedGroupIds,
  initialGroupIds,
  targetIdentities = [],
  isCurrent,
  signal,
}: CommitProviderGroupBindingInput): Promise<GroupPolicyResponse | null> {
  const stillActive = () => !signal?.aborted && (!isCurrent || isCurrent());
  if (!stillActive()) return null;

  let resolvedKind: GroupMemberKind =
    targetKind ?? resolveDefaultTargetKindForProvider(providerKind);
  let resolvedBindingRev = expectedBindingRev?.trim() ?? '';

  if (!isValidBindingRev(resolvedBindingRev)) {
    const targetsResp = await fetchRoutingTargetsForRuntime(
      runtimeMode,
      managerServiceBase,
      managementKey,
      signal
    );
    if (!stillActive()) return null;
    const match = resolveUniqueRoutingTarget(targetsResp.targets ?? [], {
      staticId,
      providerKind,
      expectedTargetKind: targetKind,
    });
    if (match.status === 'duplicate') {
      throw new ProviderGroupBindingConflictError(
        'ambiguous_target',
        `Target static_id "${staticId}" matched ${match.matchCount} routing targets; aborting group write.`,
        policy,
        { code: 'ambiguous_target', status: 409 }
      );
    }
    if (match.status !== 'unique') {
      throw new ProviderGroupBindingConflictError(
        'missing_binding_rev',
        `Target static_id "${staticId}" is not uniquely published with a valid binding_rev in CPA catalog.`,
        policy,
        { code: 'binding_rev_mismatch', status: 409 }
      );
    }
    resolvedKind = match.targetKind;
    resolvedBindingRev = match.bindingRev;
  }

  const allIdentities = [staticId, ...targetIdentities];
  const resolvedInitialGroupIds =
    initialGroupIds ??
    matchTargetGroupIds(policy['provider-groups'] ?? [], allIdentities, resolvedKind);
  const { addedGroupIds, removedGroupIds } = computeGroupMembershipDelta(
    resolvedInitialGroupIds,
    selectedGroupIds
  );

  const nextGroups = applyGroupMembershipDelta({
    freshGroups: policy['provider-groups'] ?? [],
    staticId,
    targetKind: resolvedKind,
    targetIdentities: allIdentities,
    addedGroupIds,
    removedGroupIds,
  });

  const bindings = [
    buildProviderBindingUpsert({
      kind: resolvedKind,
      staticId,
      expectedBindingRev: resolvedBindingRev,
      providerName,
      authIndex,
    }),
  ];

  const preconditions = validateAndBuildGroupPolicyPreconditions({
    runtimeMode,
    policy,
    capabilities,
    connectionEpoch,
    connectionEpochStr,
    bindings,
  });

  if (!stillActive()) return null;

  try {
    const saved = await putGroupPolicyForRuntime(
      runtimeMode,
      managerServiceBase,
      managementKey,
      preconditions,
      nextGroups,
      policy['group-routing'],
      bindings,
      signal
    );
    if (!stillActive()) return null;
    return saved;
  } catch (err) {
    if (!stillActive() || isAbortLikeError(err)) {
      return null;
    }
    if (isAmbiguousOrConflictGroupWriteError(err)) {
      try {
        const readBackPolicy = await fetchGroupPolicyForRuntime(
          runtimeMode,
          managerServiceBase,
          managementKey,
          signal
        );
        if (!stillActive()) return null;
        const appliedGroupIds = matchTargetGroupIds(
          readBackPolicy['provider-groups'] ?? [],
          [staticId],
          resolvedKind
        );
        if (areIdSetsEqual(appliedGroupIds, selectedGroupIds)) {
          return readBackPolicy;
        }
        const classified = classifyGroupSaveApiError(err, readBackPolicy);
        if (classified) throw classified;
      } catch (readBackErr) {
        if (readBackErr instanceof ProviderGroupBindingConflictError) {
          throw readBackErr;
        }
        if (!stillActive() || isAbortLikeError(readBackErr)) {
          return null;
        }
      }
    }
    const classified = classifyGroupSaveApiError(err);
    if (classified) throw classified;
    throw err;
  }
}

export interface CommitProviderGroupBindingRebaseInput {
  runtimeMode?: ExtensionRuntimeMode;
  managerServiceBase: string;
  managementKey: string;
  initialPolicy: GroupPolicyResponse;
  capabilities?: ExtensionCapabilitiesResponse | null;
  connectionEpoch?: number;
  connectionEpochStr?: string;
  providerKind?: ProviderTargetFamily;
  targetKind?: GroupMemberKind;
  initialGroupIds: readonly string[];
  selectedGroupIds: readonly string[];
  staticId: string;
  expectedBindingRev?: string;
  providerName?: string;
  authIndex?: string;
  targetIdentities?: readonly (string | undefined)[];
  isCurrent?: () => boolean;
  signal?: AbortSignal;
}

/**
 * Step 2 of staged save: re-fetches `/routing/group-policy` (and verifies unique target
 * + `binding_rev` in `/routing/targets`), checks for concurrent third-party modifications,
 * merges only the original membership delta, and submits PUT with full runtime preconditions.
 *
 * Checks `isCurrent()` and `signal.aborted` after every `await` and right before PUT.
 * On 409/412 or unknown transport error, reads back current policy first: if the desired
 * group membership is already applied, completes cleanly; otherwise prompts re-confirmation.
 */
export async function commitProviderGroupBindingsWithRebase({
  runtimeMode = 'full_web',
  managerServiceBase,
  managementKey,
  initialPolicy,
  capabilities,
  connectionEpoch,
  connectionEpochStr,
  providerKind,
  targetKind,
  initialGroupIds,
  selectedGroupIds,
  staticId,
  expectedBindingRev,
  providerName,
  authIndex,
  targetIdentities = [],
  isCurrent,
  signal,
}: CommitProviderGroupBindingRebaseInput): Promise<GroupPolicyResponse | null> {
  const stillActive = () => !signal?.aborted && (!isCurrent || isCurrent());
  if (!stillActive()) return null;

  let resolvedKind: GroupMemberKind =
    targetKind ?? resolveDefaultTargetKindForProvider(providerKind);
  let resolvedBindingRev = expectedBindingRev?.trim() ?? '';

  if (!isValidBindingRev(resolvedBindingRev)) {
    const targetsResp = await fetchRoutingTargetsForRuntime(
      runtimeMode,
      managerServiceBase,
      managementKey,
      signal
    );
    if (!stillActive()) return null;
    const match = resolveUniqueRoutingTarget(targetsResp.targets ?? [], {
      staticId,
      providerKind,
      expectedTargetKind: targetKind,
    });
    if (match.status === 'duplicate') {
      throw new ProviderGroupBindingConflictError(
        'ambiguous_target',
        `Target static_id "${staticId}" matched ${match.matchCount} routing targets; aborting group write.`,
        initialPolicy,
        { code: 'ambiguous_target', status: 409 }
      );
    }
    if (match.status !== 'unique') {
      throw new ProviderGroupBindingConflictError(
        'missing_binding_rev',
        `Target static_id "${staticId}" is not uniquely published with a valid binding_rev in CPA catalog.`,
        initialPolicy,
        { code: 'binding_rev_mismatch', status: 409 }
      );
    }
    resolvedKind = match.targetKind;
    resolvedBindingRev = match.bindingRev;
  }

  let freshPolicy: GroupPolicyResponse;
  try {
    freshPolicy = await fetchGroupPolicyForRuntime(
      runtimeMode,
      managerServiceBase,
      managementKey,
      signal
    );
  } catch (err) {
    if (!stillActive() || isAbortLikeError(err)) return null;
    throw err;
  }
  if (!stillActive()) return null;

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
    targetKind: resolvedKind,
    addedGroupIds,
  });
  if (conflict) {
    throw new ProviderGroupBindingConflictError(conflict.reason, conflict.message, freshPolicy);
  }

  const nextGroups = applyGroupMembershipDelta({
    freshGroups: freshPolicy['provider-groups'] ?? [],
    staticId,
    targetKind: resolvedKind,
    targetIdentities: allIdentities,
    addedGroupIds,
    removedGroupIds,
  });

  const bindings = [
    buildProviderBindingUpsert({
      kind: resolvedKind,
      staticId,
      expectedBindingRev: resolvedBindingRev,
      providerName,
      authIndex,
    }),
  ];

  const preconditions = validateAndBuildGroupPolicyPreconditions({
    runtimeMode,
    policy: freshPolicy,
    capabilities,
    connectionEpoch,
    connectionEpochStr,
    bindings,
  });

  if (!stillActive()) return null;

  try {
    const saved = await putGroupPolicyForRuntime(
      runtimeMode,
      managerServiceBase,
      managementKey,
      preconditions,
      nextGroups,
      freshPolicy['group-routing'],
      bindings,
      signal
    );
    if (!stillActive()) return null;
    return saved;
  } catch (err) {
    if (!stillActive() || isAbortLikeError(err)) {
      return null;
    }
    if (isAmbiguousOrConflictGroupWriteError(err)) {
      try {
        const readBackPolicy = await fetchGroupPolicyForRuntime(
          runtimeMode,
          managerServiceBase,
          managementKey,
          signal
        );
        if (!stillActive()) return null;
        const appliedGroupIds = matchTargetGroupIds(
          readBackPolicy['provider-groups'] ?? [],
          [staticId],
          resolvedKind
        );
        if (areIdSetsEqual(appliedGroupIds, selectedGroupIds)) {
          return readBackPolicy;
        }
        const classified = classifyGroupSaveApiError(err, readBackPolicy);
        if (classified) throw classified;
      } catch (readBackErr) {
        if (readBackErr instanceof ProviderGroupBindingConflictError) {
          throw readBackErr;
        }
        if (!stillActive() || isAbortLikeError(readBackErr)) {
          return null;
        }
      }
    }
    const classified = classifyGroupSaveApiError(err);
    if (classified) throw classified;
    throw err;
  }
}

export interface UseProviderGroupBindingOptions {
  enabled: boolean;
  runtimeMode?: ExtensionRuntimeMode;
  managerServiceBase: string;
  capabilities?: ExtensionCapabilitiesResponse | null;
  connectionEpoch?: number;
  connectionEpochStr?: string;
  /** Write authorization flag (change bumps monotonic generation so stale writes abort). */
  canWrite?: boolean;
  providerKind?: ProviderTargetFamily;
  targetKind?: GroupMemberKind;
  staticId?: string;
  fallbackName?: string;
  /**
   * Stable editing session key (e.g. `openai:0` or `openai:new`); prevents Step 1 local list
   * updates from resetting group draft and initial policy snapshot.
   */
  sessionKey?: string;
  /** Preserves draft while Step 1 is locked or Step 2 retry/verification is pending. */
  preserveDraft?: boolean;
}

export interface VerifyTargetCatalogResult {
  status: 'verified' | 'missing' | 'duplicate' | 'invalid_binding_rev' | 'error' | 'aborted';
  target?: RoutingTargetItem;
  targetKind?: GroupMemberKind;
  bindingRev?: string;
  matchCount?: number;
  appliedRev?: number;
  message?: string;
}

export interface ProviderGroupBindingState {
  loading: boolean;
  reloading: boolean;
  runtimeMode: ExtensionRuntimeMode;
  targetKind: GroupMemberKind;
  policy: GroupPolicyResponse | null;
  availableGroups: ProviderGroupConfig[];
  initialGroupIds: string[];
  selectedGroupIds: string[];
  setSelectedGroupIds: (next: string[]) => void;
  isDirty: boolean;
  verifyTargetCatalog: (params: {
    staticId: string;
    providerKind?: ProviderTargetFamily;
    signal?: AbortSignal;
    isCurrent?: () => boolean;
  }) => Promise<VerifyTargetCatalogResult>;
  commitBindings: (params: {
    staticId: string;
    targetKind?: GroupMemberKind;
    expectedBindingRev?: string;
    providerName?: string;
    authIndex?: string;
    mode?: 'direct' | 'rebase';
    signal?: AbortSignal;
    isCurrent?: () => boolean;
  }) => Promise<GroupPolicyResponse | null>;
  reloadLatestPolicy: (options?: {
    preserveDraft?: boolean;
    extraIdentities?: readonly (string | undefined)[];
  }) => Promise<GroupPolicyResponse | null>;
}

export function useProviderGroupBinding({
  enabled,
  runtimeMode = 'full_web',
  managerServiceBase,
  capabilities,
  connectionEpoch,
  connectionEpochStr,
  canWrite = true,
  providerKind,
  targetKind: explicitTargetKind,
  staticId,
  fallbackName,
  sessionKey,
  preserveDraft = false,
}: UseProviderGroupBindingOptions): ProviderGroupBindingState {
  const apiBase = useDirectAuthStore((state) => state?.apiBase ?? '');
  const managementKey = useDirectAuthStore((state) => state?.managementKey ?? '');
  const connectionStatus = useDirectAuthStore((state) => state?.connectionStatus ?? 'disconnected');

  const resolvedTargetKind: GroupMemberKind =
    explicitTargetKind ?? resolveDefaultTargetKindForProvider(providerKind);

  const canQuery =
    runtimeMode === 'panel_lite'
      ? Boolean(enabled && apiBase && managementKey)
      : Boolean(enabled && managerServiceBase && managementKey);

  // Monotonic non-sensitive scope generation (zero plaintext managementKey in React state/keys).
  // Changes on connection switch (including A->B->A), credential change, permission toggle, or unmount.
  const epochIdentity =
    connectionEpochStr ?? (connectionEpoch !== undefined ? String(connectionEpoch) : '');
  const { scopeGeneration, scopeToken, generationRef, isCurrent } = useMonotonicScopeGeneration(
    [
      canQuery,
      runtimeMode,
      managerServiceBase,
      apiBase,
      connectionStatus,
      canWrite,
      epochIdentity,
      resolvedTargetKind,
      sessionKey ?? `${staticId ?? ''}\u001f${fallbackName ?? ''}`,
    ],
    managementKey
  );

  const [state, setState] = useState<{
    scopeToken: string;
    loaded: boolean;
    reloading: boolean;
    policy: GroupPolicyResponse | null;
    initialGroupIds: string[];
    selectedGroupIds: string[] | null;
    initialIdentities: string[];
    identityLocked: boolean;
  }>({
    scopeToken: '',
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
  const latestStaticIdRef = useRef(staticId);
  const latestFallbackNameRef = useRef(fallbackName);

  useEffect(() => {
    latestStaticIdRef.current = staticId;
    latestFallbackNameRef.current = fallbackName;
  }, [fallbackName, staticId]);

  useEffect(() => {
    if (!canQuery) {
      abortRef.current?.abort();
      return;
    }

    const capturedGen = scopeGeneration;
    const capturedScopeToken = scopeToken;
    const controller = new AbortController();
    abortRef.current?.abort();
    abortRef.current = controller;
    reloadRequestIdRef.current += 1;

    fetchGroupPolicyForRuntime(runtimeMode, managerServiceBase, managementKey, controller.signal)
      .then((res) => {
        if (controller.signal.aborted || !isCurrent(capturedGen)) return;
        if (res.status === 'trial_hold_uninitialized') {
          setState({
            scopeToken: capturedScopeToken,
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
        const matched = matchTargetGroupIds(
          res['provider-groups'] ?? [],
          identities,
          resolvedTargetKind
        );
        setState({
          scopeToken: capturedScopeToken,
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
        if (controller.signal.aborted || !isCurrent(capturedGen)) return;
        setState({
          scopeToken: capturedScopeToken,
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
  }, [
    canQuery,
    isCurrent,
    managementKey,
    managerServiceBase,
    resolvedTargetKind,
    runtimeMode,
    scopeGeneration,
    scopeToken,
  ]);

  const inScope = canQuery && state.scopeToken === scopeToken;
  const policy = inScope ? state.policy : null;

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
    return matchTargetGroupIds(
      policy['provider-groups'] ?? [],
      derivedIdentitySet,
      resolvedTargetKind
    );
  }, [
    derivedIdentitySet,
    inScope,
    policy,
    preserveDraft,
    resolvedTargetKind,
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
      if (!canQuery) return;
      const activeToken = scopeToken;
      setState((prev) =>
        prev.scopeToken === activeToken
          ? {
              ...prev,
              initialGroupIds,
              initialIdentities,
              selectedGroupIds: next,
              identityLocked: true,
            }
          : {
              scopeToken: activeToken,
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
    [canQuery, initialGroupIds, initialIdentities, scopeToken]
  );

  const reloadLatestPolicy = useCallback(
    async (options?: {
      preserveDraft?: boolean;
      extraIdentities?: readonly (string | undefined)[];
    }): Promise<GroupPolicyResponse | null> => {
      if (!canQuery) {
        return null;
      }
      const capturedGen = generationRef.current;
      const capturedToken = scopeToken;
      const reqId = (reloadRequestIdRef.current += 1);
      setState((prev) => (prev.scopeToken === capturedToken ? { ...prev, reloading: true } : prev));
      try {
        const fresh = await fetchGroupPolicyForRuntime(
          runtimeMode,
          managerServiceBase,
          managementKey
        );
        if (reloadRequestIdRef.current !== reqId || !isCurrent(capturedGen)) return null;
        if (fresh.status === 'trial_hold_uninitialized') {
          setState((prev) =>
            prev.scopeToken === capturedToken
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
        const matched = matchTargetGroupIds(freshGroups, identities, resolvedTargetKind);
        setState((prev) => {
          if (prev.scopeToken !== capturedToken) return prev;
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
        if (reloadRequestIdRef.current === reqId && isCurrent(capturedGen)) {
          setState((prev) =>
            prev.scopeToken === capturedToken ? { ...prev, reloading: false } : prev
          );
        }
        throw err;
      }
    },
    [
      canQuery,
      generationRef,
      initialIdentities,
      isCurrent,
      managementKey,
      managerServiceBase,
      resolvedTargetKind,
      runtimeMode,
      scopeToken,
    ]
  );

  const verifyTargetCatalog: ProviderGroupBindingState['verifyTargetCatalog'] = useCallback(
    async ({
      staticId: targetStaticId,
      providerKind: overrideProviderKind,
      signal,
      isCurrent: callerIsCurrent,
    }) => {
      const capturedGen = generationRef.current;
      const stillActive = () =>
        !signal?.aborted &&
        isCurrent(capturedGen) &&
        (!callerIsCurrent || callerIsCurrent());

      if (!canQuery || !stillActive()) {
        return { status: 'aborted' };
      }

      try {
        const res = await fetchRoutingTargetsForRuntime(
          runtimeMode,
          managerServiceBase,
          managementKey,
          signal
        );
        if (!stillActive()) {
          return { status: 'aborted' };
        }
        const match = resolveUniqueRoutingTarget(res.targets ?? [], {
          staticId: targetStaticId,
          providerKind: overrideProviderKind ?? providerKind,
          expectedTargetKind: explicitTargetKind,
        });
        if (match.status === 'unique') {
          return {
            status: 'verified',
            target: match.target,
            targetKind: match.targetKind,
            bindingRev: match.bindingRev,
            appliedRev: res.applied_rev,
          };
        }
        if (match.status === 'duplicate') {
          return {
            status: 'duplicate',
            matchCount: match.matchCount,
            message: `CPA target catalog contains ${match.matchCount} duplicate entries for static_id "${targetStaticId}".`,
          };
        }
        if (match.status === 'invalid_binding_rev') {
          return {
            status: 'invalid_binding_rev',
            target: match.target,
            message: `CPA target catalog entry "${targetStaticId}" is missing a valid binding_rev.`,
          };
        }
        return {
          status: 'missing',
          message: `CPA target catalog has not yet published static_id "${targetStaticId}".`,
        };
      } catch (err) {
        if (!stillActive() || isAbortLikeError(err)) {
          return { status: 'aborted' };
        }
        return {
          status: 'error',
          message: err instanceof Error ? err.message : String(err ?? ''),
        };
      }
    },
    [
      canQuery,
      explicitTargetKind,
      generationRef,
      isCurrent,
      managementKey,
      managerServiceBase,
      providerKind,
      runtimeMode,
    ]
  );

  const commitBindings: ProviderGroupBindingState['commitBindings'] = useCallback(
    async ({
      staticId: resolvedStaticId,
      targetKind: overrideTargetKind,
      expectedBindingRev,
      providerName,
      authIndex,
      mode = 'direct',
      signal,
      isCurrent: callerIsCurrent,
    }) => {
      if (!canQuery || !canWrite || !policy || !isDirty) {
        return null;
      }
      const capturedGen = generationRef.current;
      const capturedToken = scopeToken;
      const isStillCurrent = () =>
        !signal?.aborted &&
        isCurrent(capturedGen) &&
        (!callerIsCurrent || callerIsCurrent());
      if (!isStillCurrent()) {
        return null;
      }

      const effectiveTargetKind = overrideTargetKind ?? resolvedTargetKind;
      const targetIdentities = [
        resolvedStaticId,
        ...initialIdentities,
        latestStaticIdRef.current,
        latestFallbackNameRef.current,
      ];

      const saved =
        mode === 'rebase'
          ? await commitProviderGroupBindingsWithRebase({
              runtimeMode,
              managerServiceBase,
              managementKey,
              initialPolicy: policy,
              capabilities,
              connectionEpoch,
              connectionEpochStr,
              providerKind,
              targetKind: effectiveTargetKind,
              initialGroupIds,
              selectedGroupIds,
              staticId: resolvedStaticId,
              expectedBindingRev,
              providerName,
              authIndex,
              targetIdentities,
              isCurrent: isStillCurrent,
              signal,
            })
          : await commitProviderGroupBindings({
              runtimeMode,
              managerServiceBase,
              managementKey,
              policy,
              capabilities,
              connectionEpoch,
              connectionEpochStr,
              providerKind,
              targetKind: effectiveTargetKind,
              staticId: resolvedStaticId,
              expectedBindingRev,
              providerName,
              authIndex,
              selectedGroupIds,
              initialGroupIds,
              targetIdentities,
              isCurrent: isStillCurrent,
              signal,
            });
      if (!saved || !isStillCurrent()) {
        return null;
      }
      setState((prev) =>
        prev.scopeToken === capturedToken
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
      canWrite,
      capabilities,
      connectionEpoch,
      connectionEpochStr,
      generationRef,
      initialGroupIds,
      initialIdentities,
      isCurrent,
      isDirty,
      managementKey,
      managerServiceBase,
      policy,
      providerKind,
      resolvedTargetKind,
      runtimeMode,
      scopeToken,
      selectedGroupIds,
    ]
  );

  return {
    loading,
    reloading,
    runtimeMode,
    targetKind: resolvedTargetKind,
    policy,
    availableGroups: policy?.['provider-groups'] ?? EMPTY_GROUPS,
    initialGroupIds,
    selectedGroupIds,
    setSelectedGroupIds,
    isDirty,
    verifyTargetCatalog,
    commitBindings,
    reloadLatestPolicy,
  };
}
