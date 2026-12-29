import { useCallback, useEffect, useRef, useState } from 'react';
import { useAuthStore as useDirectAuthStore } from '@/stores/useAuthStore';
import type { GroupPolicyResponse, NotificationType } from '@/types';
import {
  ProviderGroupBindingConflictError,
  ensureProviderStaticId,
  type ProviderGroupBindingState,
} from './providerGroupBinding';

export type StagedProviderKind = 'openai' | 'claude' | 'gemini' | 'codex' | 'vertex';

export interface StagedSaveNotification {
  message: string;
  type: NotificationType;
}

export interface LockedProviderSaveState {
  editIndex: number | null;
  staticId: string;
  providerName?: string;
  authIndex?: string;
}

export interface PendingGroupBindingRetryState {
  staticId: string;
  providerName?: string;
  authIndex?: string;
  reason: string;
  isConflict: boolean;
  step1Warning?: StagedSaveNotification;
}

export interface Step1ProviderSaveResult {
  savedEditIndex: number | null;
  staticId?: string;
  providerName?: string;
  authIndex?: string;
  notification: StagedSaveNotification;
}

export interface ExecuteStagedProviderSaveInput {
  providerKind: StagedProviderKind;
  routeEditIndex: number | null;
  lockedState: LockedProviderSaveState | null;
  pendingGroupRetry: PendingGroupBindingRetryState | null;
  isProviderDirty: boolean;
  canCommitGroupBinding: boolean;
  isGroupBindingDirty: boolean;
  existingStaticId?: string;
  providerName?: string;
  authIndex?: string;
  saveProviderStep: (ctx: {
    effectiveEditIndex: number | null;
    staticId?: string;
  }) => Promise<Step1ProviderSaveResult>;
  commitGroupDirect: (params: {
    staticId: string;
    providerName?: string;
    authIndex?: string;
  }) => Promise<GroupPolicyResponse | null>;
  commitGroupRebase: (params: {
    staticId: string;
    providerName?: string;
    authIndex?: string;
  }) => Promise<GroupPolicyResponse | null>;
  onStep1Locked: (locked: LockedProviderSaveState) => void;
  onPendingGroupRetry: (pending: PendingGroupBindingRetryState | null) => void;
  isCurrent?: () => boolean;
}

export type StagedProviderSaveResult =
  | {
      outcome: 'completed';
      notification: StagedSaveNotification | null;
    }
  | {
      outcome: 'completed_group_only';
      notification: null;
    }
  | {
      outcome: 'aborted';
      notification: null;
    }
  | {
      outcome: 'step2_failed';
      isConflict: boolean;
      reason: string;
      error: unknown;
    };

const getErrorMessage = (err: unknown): string => {
  if (err instanceof Error) return err.message;
  if (typeof err === 'string') return err;
  return '';
};

/**
 * 在第一步保存供应商并回读列表后解析该供应商在列表中的索引，
 * 用于在新建模式下立即锁定本地编辑索引，防止第二步失败重试时重复创建。
 */
export function resolveSavedProviderIndex<T extends { id?: string }>(
  list: readonly T[],
  options: {
    previousEditIndex: number | null;
    staticId?: string;
    matchFallback?: (item: T) => boolean;
  }
): number | null {
  const trimmedStaticId = options.staticId?.trim();
  if (trimmedStaticId) {
    const byId = list.findIndex((item) => item.id?.trim() === trimmedStaticId);
    if (byId >= 0) return byId;
  }

  if (
    options.previousEditIndex !== null &&
    options.previousEditIndex >= 0 &&
    options.previousEditIndex < list.length
  ) {
    return options.previousEditIndex;
  }

  if (options.matchFallback) {
    for (let i = list.length - 1; i >= 0; i -= 1) {
      if (options.matchFallback(list[i])) {
        return i;
      }
    }
  }

  return list.length > 0 ? list.length - 1 : null;
}

/**
 * 统一构造“供应商已保存，分组绑定未保存”文案，便于所有五个编辑页展示一致提示。
 */
export function formatProviderSavedGroupBindingFailedNotice(
  t: (key: string, options?: Record<string, unknown>) => string,
  reason?: string
): string {
  const base = t('ai_providers.provider_saved_group_binding_failed', {
    defaultValue: '供应商已保存，分组绑定未保存',
  });
  const trimmedReason = String(reason ?? '').trim();
  return trimmedReason ? `${base}：${trimmedReason}` : base;
}

/**
 * 五个供应商编辑页共用的分步保存编排器：
 * - Case A（仅分组变更、供应商表单未变）：单步调用 `saveGroupPolicy`；
 * - Case B（供应商与分组同时变更或新建入组）：
 *   Step 1 保存供应商并携带持久化 `staticId`，成功后立即锁定本地基线与编辑索引；
 *   Step 2 重新 `GET /routing/group-policy` 校验无第三方并发修改后合并差集并用最新 `If-Match` 提交 PUT；
 *   Step 2 失败或冲突时保留分组草稿，切换保存操作为“仅重试分组绑定”，绝不重复提交 Step 1。
 * - Case C（仅供应商保存）：保持原有单步保存行为。
 */
export async function executeStagedProviderSave({
  providerKind,
  routeEditIndex,
  lockedState,
  pendingGroupRetry,
  isProviderDirty,
  canCommitGroupBinding,
  isGroupBindingDirty,
  existingStaticId,
  providerName,
  authIndex,
  saveProviderStep,
  commitGroupDirect,
  commitGroupRebase,
  onStep1Locked,
  onPendingGroupRetry,
  isCurrent,
}: ExecuteStagedProviderSaveInput): Promise<StagedProviderSaveResult> {
  const stillCurrent = () => (isCurrent ? isCurrent() : true);
  const effectiveEditIndex = lockedState?.editIndex ?? routeEditIndex;
  const isCreate = effectiveEditIndex === null;
  const shouldCommitGroups = canCommitGroupBinding && isGroupBindingDirty;

  // Step 2 retry path: Step 1 already succeeded and provider form was not dirtied again.
  // Never re-submit Step 1!
  if (pendingGroupRetry && !isProviderDirty) {
    if (!isGroupBindingDirty) {
      if (!stillCurrent()) return { outcome: 'aborted', notification: null };
      onPendingGroupRetry(null);
      return {
        outcome: 'completed',
        notification: pendingGroupRetry.step1Warning ?? null,
      };
    }
    if (!canCommitGroupBinding) {
      const error = new Error('Group policy service is unavailable or read-only.');
      return {
        outcome: 'step2_failed',
        isConflict: false,
        reason: error.message,
        error,
      };
    }

    try {
      await commitGroupRebase({
        staticId: pendingGroupRetry.staticId,
        providerName: pendingGroupRetry.providerName ?? providerName,
        authIndex: pendingGroupRetry.authIndex ?? authIndex,
      });
      if (!stillCurrent()) return { outcome: 'aborted', notification: null };
      onPendingGroupRetry(null);
      return {
        outcome: 'completed',
        notification: pendingGroupRetry.step1Warning ?? null,
      };
    } catch (err) {
      if (!stillCurrent()) return { outcome: 'aborted', notification: null };
      const isConflict = err instanceof ProviderGroupBindingConflictError;
      const reason = getErrorMessage(err);
      onPendingGroupRetry({
        ...pendingGroupRetry,
        reason,
        isConflict,
      });
      return {
        outcome: 'step2_failed',
        isConflict,
        reason,
        error: err,
      };
    }
  }

  // Case A: Only group memberships changed on an existing provider (provider form unchanged).
  if (shouldCommitGroups && !isCreate && !isProviderDirty) {
    const staticId = ensureProviderStaticId(
      lockedState?.staticId ?? existingStaticId,
      providerKind,
      providerName
    );
    await commitGroupDirect({
      staticId,
      providerName,
      authIndex,
    });
    if (!stillCurrent()) return { outcome: 'aborted', notification: null };
    onPendingGroupRetry(null);
    return {
      outcome: 'completed_group_only',
      notification: null,
    };
  }

  // Case B: Both provider (or create) and group memberships changed.
  if (shouldCommitGroups) {
    const staticId = ensureProviderStaticId(
      lockedState?.staticId ?? existingStaticId,
      providerKind,
      providerName
    );
    const step1 = await saveProviderStep({
      effectiveEditIndex,
      staticId,
    });
    if (!stillCurrent()) return { outcome: 'aborted', notification: null };
    const resolvedStaticId = step1.staticId?.trim() || staticId;
    const locked: LockedProviderSaveState = {
      editIndex: step1.savedEditIndex,
      staticId: resolvedStaticId,
      providerName: step1.providerName ?? providerName,
      authIndex: step1.authIndex ?? authIndex,
    };
    // Immediately lock saved provider identity/index so any retry never duplicates Step 1.
    onStep1Locked(locked);

    try {
      await commitGroupRebase({
        staticId: resolvedStaticId,
        providerName: locked.providerName,
        authIndex: locked.authIndex,
      });
      if (!stillCurrent()) return { outcome: 'aborted', notification: null };
      onPendingGroupRetry(null);
      return {
        outcome: 'completed',
        notification: step1.notification,
      };
    } catch (err) {
      if (!stillCurrent()) return { outcome: 'aborted', notification: null };
      const isConflict = err instanceof ProviderGroupBindingConflictError;
      const reason = getErrorMessage(err);
      onPendingGroupRetry({
        staticId: resolvedStaticId,
        providerName: locked.providerName,
        authIndex: locked.authIndex,
        reason,
        isConflict,
        step1Warning: step1.notification.type === 'warning' ? step1.notification : undefined,
      });
      return {
        outcome: 'step2_failed',
        isConflict,
        reason,
        error: err,
      };
    }
  }

  // Case C: Provider-only save (no group binding changes).
  const staticId = lockedState?.staticId ?? existingStaticId;
  const step1 = await saveProviderStep({
    effectiveEditIndex,
    staticId,
  });
  if (!stillCurrent()) return { outcome: 'aborted', notification: null };
  onPendingGroupRetry(null);
  return {
    outcome: 'completed',
    notification: step1.notification,
  };
}

export interface UseStagedProviderSaveResult {
  lockedState: LockedProviderSaveState | null;
  pendingGroupRetry: PendingGroupBindingRetryState | null;
  hasPendingGroupRetry: boolean;
  runStagedSave: (
    input: Omit<
      ExecuteStagedProviderSaveInput,
      | 'lockedState'
      | 'pendingGroupRetry'
      | 'onStep1Locked'
      | 'onPendingGroupRetry'
      | 'commitGroupDirect'
      | 'commitGroupRebase'
      | 'isCurrent'
    > & {
      groupBinding: Pick<ProviderGroupBindingState, 'commitBindings'>;
    }
  ) => Promise<StagedProviderSaveResult>;
  clearPendingConflictNotice: () => void;
}

/**
 * 为五个编辑页提供一致的阶段锁定状态与 Step 2 重试控制，随路由与连接会话重置。
 */
export function useStagedProviderSave(resetKey: string): UseStagedProviderSaveResult {
  const managementKey = useDirectAuthStore((state) => state?.managementKey ?? '');
  const apiBase = useDirectAuthStore((state) => state?.apiBase ?? '');
  const scopedResetKey = `${resetKey}\u001f${apiBase}\u001f${managementKey}`;

  const [scopedState, setScopedState] = useState<{
    scopeKey: string;
    lockedState: LockedProviderSaveState | null;
    pendingGroupRetry: PendingGroupBindingRetryState | null;
  }>({
    scopeKey: scopedResetKey,
    lockedState: null,
    pendingGroupRetry: null,
  });
  const generationRef = useRef(0);

  useEffect(() => {
    generationRef.current += 1;
    return () => {
      generationRef.current += 1;
    };
  }, [scopedResetKey]);

  const inScope = scopedState.scopeKey === scopedResetKey;
  const lockedState = inScope ? scopedState.lockedState : null;
  const pendingGroupRetry = inScope ? scopedState.pendingGroupRetry : null;

  const runStagedSave: UseStagedProviderSaveResult['runStagedSave'] = useCallback(
    async ({ groupBinding, ...rest }) => {
      const capturedGeneration = generationRef.current;
      const activeScopeKey = scopedResetKey;
      return executeStagedProviderSave({
        ...rest,
        lockedState,
        pendingGroupRetry,
        isCurrent: () => generationRef.current === capturedGeneration,
        commitGroupDirect: (params) =>
          groupBinding.commitBindings({ ...params, mode: 'direct' }),
        commitGroupRebase: (params) =>
          groupBinding.commitBindings({ ...params, mode: 'rebase' }),
        onStep1Locked: (locked) => {
          if (generationRef.current === capturedGeneration) {
            setScopedState((prev) => ({
              scopeKey: activeScopeKey,
              lockedState: locked,
              pendingGroupRetry: prev.scopeKey === activeScopeKey ? prev.pendingGroupRetry : null,
            }));
          }
        },
        onPendingGroupRetry: (pending) => {
          if (generationRef.current === capturedGeneration) {
            setScopedState((prev) => ({
              scopeKey: activeScopeKey,
              lockedState: prev.scopeKey === activeScopeKey ? prev.lockedState : null,
              pendingGroupRetry: pending,
            }));
          }
        },
      });
    },
    [lockedState, pendingGroupRetry, scopedResetKey]
  );

  const clearPendingConflictNotice = useCallback(() => {
    setScopedState((prev) => {
      if (prev.scopeKey !== scopedResetKey || !prev.pendingGroupRetry) {
        return prev;
      }
      return {
        ...prev,
        pendingGroupRetry: { ...prev.pendingGroupRetry, isConflict: false, reason: '' },
      };
    });
  }, [scopedResetKey]);

  return {
    lockedState,
    pendingGroupRetry,
    hasPendingGroupRetry: pendingGroupRetry !== null,
    runStagedSave,
    clearPendingConflictNotice,
  };
}
