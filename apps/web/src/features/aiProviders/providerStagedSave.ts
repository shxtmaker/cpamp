import { useCallback, useEffect, useRef, useState } from 'react';
import { useAuthStore as useDirectAuthStore } from '@/stores/useAuthStore';
import type { GroupMemberKind, GroupPolicyResponse, NotificationType } from '@/types';
import { useMonotonicScopeGeneration } from '@/utils/connectionScopeGeneration';
import {
  ProviderGroupBindingConflictError,
  ensureProviderStaticId,
  resolveDefaultTargetKindForProvider,
  type ProviderGroupBindingState,
  type VerifyTargetCatalogResult,
} from './providerGroupBinding';

export type StagedProviderKind = 'openai' | 'claude' | 'gemini' | 'codex' | 'vertex';

export type StagedSavePhase =
  | 'editing'
  | 'step1_pending_verify'
  | 'step1_saved_group_pending'
  | 'step2_pending_retry';

export interface StagedSaveNotification {
  message: string;
  type: NotificationType;
}

export interface LockedProviderSaveState {
  editIndex: number | null;
  staticId: string;
  targetKind: GroupMemberKind;
  bindingRev?: string;
  providerName?: string;
  authIndex?: string;
}

export interface PendingGroupBindingRetryState {
  phase: 'step1_pending_verify' | 'step1_saved_group_pending' | 'step2_pending_retry';
  staticId: string;
  targetKind: GroupMemberKind;
  bindingRev?: string;
  providerName?: string;
  authIndex?: string;
  reason: string;
  isConflict: boolean;
  step1Warning?: StagedSaveNotification;
}

export interface Step1ProviderReadbackResult<T extends { id?: string } = { id?: string }> {
  items: readonly T[];
  rawRecords?: readonly Record<string, unknown>[];
  etag?: string;
}

export interface Step1ProviderWriteContext {
  effectiveEditIndex: number | null;
  staticId: string;
  isLegacyIdentityBackfill: boolean;
  signal?: AbortSignal;
}

export interface Step1ProviderSyncContext<T extends { id?: string } = { id?: string }> {
  effectiveEditIndex: number | null;
  staticId: string;
  readBack: Step1ProviderReadbackResult<T>;
  verifiedIndex: number | null;
  verifiedItem?: T;
}

export interface Step1ProviderNotificationContext<T extends { id?: string } = { id?: string }> {
  effectiveEditIndex: number | null;
  staticId: string;
  readBack: Step1ProviderReadbackResult<T> | null;
  verifiedIndex: number | null;
  verifiedItem?: T;
}

export interface Step1ProviderAdapter<
  T extends { id?: string; name?: string; authIndex?: string } = {
    id?: string;
    name?: string;
    authIndex?: string;
  },
> {
  /** Executes the single provider create/update write with the pinned `staticId`. */
  writeProvider: (ctx: Step1ProviderWriteContext) => Promise<void>;
  /**
   * Called immediately once Step 1 writeProvider resolves on the server so the editor
   * commits its form baseline (provider is now saved even if readback/Step 2 needs re-verification).
   */
  onWriteCommitted?: () => void;
  /**
   * Reads back the real persisted provider list from the server.
   * MUST throw on network/read failure — NEVER synthesize or fall back to local lists!
   */
  readBackProviders: (signal?: AbortSignal) => Promise<Step1ProviderReadbackResult<T>>;
  /** Updates local React/store state ONLY after real server readback succeeds. */
  applySyncedList?: (ctx: Step1ProviderSyncContext<T>) => void;
  /** Clears stale section cache when readback fails on a provider-only save. */
  onReadBackUnavailable?: () => void;
  /** Builds provider-specific completion/warning notification. */
  buildNotification: (ctx: Step1ProviderNotificationContext<T>) => StagedSaveNotification;
}

export interface ExecuteStagedProviderSaveInput<
  T extends { id?: string; name?: string; authIndex?: string } = {
    id?: string;
    name?: string;
    authIndex?: string;
  },
> {
  providerKind: StagedProviderKind;
  routeEditIndex: number | null;
  pinnedCreateStaticId: string | null;
  lockedState: LockedProviderSaveState | null;
  pendingGroupRetry: PendingGroupBindingRetryState | null;
  isProviderDirty: boolean;
  canCommitGroupBinding: boolean;
  isGroupBindingDirty: boolean;
  existingStaticId?: string;
  providerName?: string;
  authIndex?: string;
  providerStep: Step1ProviderAdapter<T>;
  verifyTargetCatalog?: (params: {
    staticId: string;
    providerKind: StagedProviderKind;
    signal?: AbortSignal;
    isCurrent?: () => boolean;
  }) => Promise<VerifyTargetCatalogResult>;
  commitGroupDirect: (params: {
    staticId: string;
    targetKind?: GroupMemberKind;
    expectedBindingRev?: string;
    providerName?: string;
    authIndex?: string;
    signal?: AbortSignal;
    isCurrent?: () => boolean;
  }) => Promise<GroupPolicyResponse | null>;
  commitGroupRebase: (params: {
    staticId: string;
    targetKind?: GroupMemberKind;
    expectedBindingRev?: string;
    providerName?: string;
    authIndex?: string;
    signal?: AbortSignal;
    isCurrent?: () => boolean;
  }) => Promise<GroupPolicyResponse | null>;
  onPinCreateStaticId: (staticId: string) => void;
  onStep1Locked: (locked: LockedProviderSaveState) => void;
  onPendingGroupRetry: (pending: PendingGroupBindingRetryState | null) => void;
  isCurrent?: () => boolean;
  signal?: AbortSignal;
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
      outcome: 'step1_pending_verify';
      staticId: string;
      reason: string;
      error?: unknown;
    }
  | {
      outcome: 'step1_saved_group_pending';
      staticId: string;
      reason: string;
      error?: unknown;
    }
  | {
      outcome: 'step2_failed';
      isConflict: boolean;
      reason: string;
      error: unknown;
    };

export type SavedProviderReadbackVerification<T extends { id?: string }> =
  | { status: 'verified'; index: number; item: T }
  | { status: 'missing' }
  | { status: 'duplicate'; matchCount: number }
  | { status: 'invalid_id' };

const getErrorMessage = (err: unknown): string => {
  if (err instanceof Error) return err.message;
  if (typeof err === 'string') return err;
  return '';
};

const isAbortError = (err: unknown): boolean => {
  if (!err || typeof err !== 'object') return false;
  const rec = err as { name?: unknown; code?: unknown };
  return (
    rec.name === 'AbortError' ||
    rec.name === 'CanceledError' ||
    rec.code === 'ERR_CANCELED' ||
    rec.code === 'ABORT_ERR' ||
    rec.code === 'CONNECTION_CHANGED'
  );
};

/**
 * Classifies whether a Step 1 write failure has an unknown server outcome (timeout,
 * disconnect, or gateway 502/503/504) where auto-recreating would risk duplicates.
 */
export function isStep1UnknownWriteError(err: unknown): boolean {
  if (isAbortError(err)) return false;
  if (!err || typeof err !== 'object') return false;
  const rec = err as { status?: unknown; code?: unknown; message?: unknown };
  const status = typeof rec.status === 'number' ? rec.status : undefined;
  if (status === 408 || status === 502 || status === 503 || status === 504) {
    return true;
  }
  if (status !== undefined) {
    return false;
  }
  const code = String(rec.code ?? '').toUpperCase();
  const msg = String(rec.message ?? '').toLowerCase();
  return (
    code === 'ECONNABORTED' ||
    code === 'ERR_NETWORK' ||
    code === 'ETIMEDOUT' ||
    code === 'ECONNRESET' ||
    msg.includes('timeout') ||
    msg.includes('network') ||
    msg.includes('disconnect') ||
    msg.includes('aborted') ||
    msg.includes('lost')
  );
}

/**
 * Strictly verifies readback of a saved provider by exact unique `staticId` match ONLY.
 * All unsafe fallbacks (old index, signature/feature matching, last-row fallback) are removed.
 */
export function verifySavedProviderReadback<T extends { id?: string }>(
  list: readonly T[],
  staticId?: string
): SavedProviderReadbackVerification<T> {
  const trimmedStaticId = String(staticId ?? '').trim();
  if (!trimmedStaticId) {
    return { status: 'invalid_id' };
  }
  let matchedIndex = -1;
  let matchCount = 0;
  for (let i = 0; i < list.length; i += 1) {
    if (list[i]?.id?.trim() === trimmedStaticId) {
      matchedIndex = i;
      matchCount += 1;
    }
  }
  if (matchCount === 0) {
    return { status: 'missing' };
  }
  if (matchCount > 1) {
    return { status: 'duplicate', matchCount };
  }
  return { status: 'verified', index: matchedIndex, item: list[matchedIndex] };
}

/**
 * Strict unique `staticId` lookup with ZERO fallbacks to previousEditIndex, signature matching,
 * or the last list entry. Returns `null` when missing, empty, or duplicated (V01).
 */
export function resolveSavedProviderIndex<T extends { id?: string }>(
  list: readonly T[],
  staticIdOrOptions: string | { staticId?: string }
): number | null {
  const staticId =
    typeof staticIdOrOptions === 'string' ? staticIdOrOptions : staticIdOrOptions?.staticId;
  const verification = verifySavedProviderReadback(list, staticId);
  return verification.status === 'verified' ? verification.index : null;
}

/**
 * Formats unified user notice when Step 1 write outcome is unknown (timeout/disconnect).
 */
export function formatProviderStep1PendingVerifyNotice(
  t: (key: string, options?: Record<string, unknown>) => string,
  reason?: string
): string {
  const base = t('ai_providers.provider_save_pending_verify', {
    defaultValue: '保存结果待核对',
  });
  const trimmedReason = String(reason ?? '').trim();
  return trimmedReason ? `${base}：${trimmedReason}` : base;
}

/**
 * Formats unified user notice when Step 1 saved, but readback or CPA target catalog
 * publication could not be uniquely verified ("供应商已保存，分组待核对").
 */
export function formatProviderSavedGroupPendingVerifyNotice(
  t: (key: string, options?: Record<string, unknown>) => string,
  reason?: string
): string {
  const base = t('ai_providers.provider_saved_group_pending_verify', {
    defaultValue: '供应商已保存，分组待核对',
  });
  const trimmedReason = String(reason ?? '').trim();
  return trimmedReason ? `${base}：${trimmedReason}` : base;
}

/**
 * Formats unified user notice when Step 1 succeeded and Step 2 group binding failed or conflicted.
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

export function formatPendingStagedSaveNotice(
  t: (key: string, options?: Record<string, unknown>) => string,
  pending: PendingGroupBindingRetryState | null
): string | undefined {
  if (!pending) return undefined;
  if (pending.phase === 'step1_pending_verify') {
    return formatProviderStep1PendingVerifyNotice(t, pending.reason);
  }
  if (pending.phase === 'step1_saved_group_pending') {
    return formatProviderSavedGroupPendingVerifyNotice(t, pending.reason);
  }
  return formatProviderSavedGroupBindingFailedNotice(t, pending.reason);
}

export function formatStagedSaveButtonLabel(
  t: (key: string, options?: Record<string, unknown>) => string,
  phase: StagedSavePhase,
  isProviderDirty: boolean
): string {
  if (phase === 'step1_pending_verify') {
    return t('ai_providers.verify_provider_save_status', { defaultValue: '核对保存结果' });
  }
  if (phase === 'step1_saved_group_pending' && !isProviderDirty) {
    return t('ai_providers.recheck_group_binding_save', { defaultValue: '重新核对分组' });
  }
  if (phase === 'step2_pending_retry' && !isProviderDirty) {
    return t('ai_providers.retry_group_binding_save', { defaultValue: '仅重试分组绑定' });
  }
  return t('common.save');
}

/**
 * Unified five-provider staged save state machine (S1, S2, V01–V05):
 * - Create mode pins a single `static_id` before Step 1 so timeouts/retries never duplicate-create.
 * - Legacy records without `static_id` execute standalone identity backfill + strict readback
 *   verification before attempting Step 2 group binding.
 * - Step 1 timeout/disconnect transitions to `step1_pending_verify` ("保存结果待核对") and checks
 *   server state by pinned `static_id` ONLY.
 * - Step 1 readback MUST uniquely match `(providerKind, static_id)` and verify CPA target catalog
 *   publication (`binding_rev`). Any readback failure, missing row, duplicate ID, or unverified
 *   catalog entry enters `step1_saved_group_pending` ("供应商已保存，分组待核对") with ZERO
 *   group PUTs, never modifying a neighbor row and never auto-rolling back the saved provider.
 * - Step 2 verifies `isCurrent()` + `AbortSignal` across every `await`, maps `null`/cancel to
 *   `aborted`, and on conflict/failure retains draft for Step 2-only retry.
 */
export async function executeStagedProviderSave<
  T extends { id?: string; name?: string; authIndex?: string } = {
    id?: string;
    name?: string;
    authIndex?: string;
  },
>({
  providerKind,
  routeEditIndex,
  pinnedCreateStaticId,
  lockedState,
  pendingGroupRetry,
  isProviderDirty,
  canCommitGroupBinding,
  isGroupBindingDirty,
  existingStaticId,
  providerName,
  authIndex,
  providerStep,
  verifyTargetCatalog,
  commitGroupDirect,
  commitGroupRebase,
  onPinCreateStaticId,
  onStep1Locked,
  onPendingGroupRetry,
  isCurrent,
  signal,
}: ExecuteStagedProviderSaveInput<T>): Promise<StagedProviderSaveResult> {
  const stillCurrent = () => !signal?.aborted && (!isCurrent || isCurrent());
  const defaultTargetKind = resolveDefaultTargetKindForProvider(providerKind);
  const effectiveEditIndex = lockedState?.editIndex ?? routeEditIndex;
  const isCreate = effectiveEditIndex === null;
  const shouldCommitGroups = canCommitGroupBinding && isGroupBindingDirty;

  const verifyStep1AndCatalog = async (
    targetStaticId: string,
    stepEditIndex: number | null,
    requireCatalogVerification: boolean,
    phaseOnUnverified: 'step1_pending_verify' | 'step1_saved_group_pending',
    step1Warning?: StagedSaveNotification
  ): Promise<
    | {
        status: 'verified';
        locked: LockedProviderSaveState;
        notification: StagedSaveNotification;
      }
    | { status: 'aborted' }
    | { status: 'unverified'; result: StagedProviderSaveResult }
  > => {
    let readBack: Step1ProviderReadbackResult<T>;
    try {
      readBack = await providerStep.readBackProviders(signal);
    } catch (err) {
      if (!stillCurrent() || isAbortError(err)) {
        return { status: 'aborted' };
      }
      providerStep.onReadBackUnavailable?.();
      const reason =
        getErrorMessage(err) || 'Failed to read back saved provider configuration from server.';
      onPendingGroupRetry({
        phase: phaseOnUnverified,
        staticId: targetStaticId,
        targetKind: defaultTargetKind,
        providerName,
        authIndex,
        reason,
        isConflict: false,
        step1Warning,
      });
      return {
        status: 'unverified',
        result:
          phaseOnUnverified === 'step1_pending_verify'
            ? { outcome: 'step1_pending_verify', staticId: targetStaticId, reason, error: err }
            : {
                outcome: 'step1_saved_group_pending',
                staticId: targetStaticId,
                reason,
                error: err,
              },
      };
    }

    if (!stillCurrent()) {
      return { status: 'aborted' };
    }

    const verification = verifySavedProviderReadback(readBack.items, targetStaticId);
    if (verification.status !== 'verified') {
      const reason =
        verification.status === 'duplicate'
          ? `Duplicate provider static_id "${targetStaticId}" detected (${verification.matchCount} matches).`
          : verification.status === 'missing'
            ? `Saved provider static_id "${targetStaticId}" was not found in server readback.`
            : 'Saved provider is missing a valid persistent static_id.';
      onPendingGroupRetry({
        phase: phaseOnUnverified,
        staticId: targetStaticId,
        targetKind: defaultTargetKind,
        providerName,
        authIndex,
        reason,
        isConflict: verification.status === 'duplicate',
        step1Warning,
      });
      return {
        status: 'unverified',
        result:
          phaseOnUnverified === 'step1_pending_verify'
            ? { outcome: 'step1_pending_verify', staticId: targetStaticId, reason }
            : { outcome: 'step1_saved_group_pending', staticId: targetStaticId, reason },
      };
    }

    providerStep.applySyncedList?.({
      effectiveEditIndex: stepEditIndex,
      staticId: targetStaticId,
      readBack,
      verifiedIndex: verification.index,
      verifiedItem: verification.item,
    });

    const notification = providerStep.buildNotification({
      effectiveEditIndex: stepEditIndex,
      staticId: targetStaticId,
      readBack,
      verifiedIndex: verification.index,
      verifiedItem: verification.item,
    });

    let resolvedTargetKind: GroupMemberKind = defaultTargetKind;
    let resolvedBindingRev: string | undefined;

    if (requireCatalogVerification && verifyTargetCatalog) {
      const catalog = await verifyTargetCatalog({
        staticId: targetStaticId,
        providerKind,
        signal,
        isCurrent: stillCurrent,
      });
      if (!stillCurrent() || catalog.status === 'aborted') {
        return { status: 'aborted' };
      }
      if (catalog.status !== 'verified' || !catalog.bindingRev) {
        const reason =
          catalog.message ||
          `CPA target catalog has not uniquely published static_id "${targetStaticId}".`;
        const lockedWithoutRev: LockedProviderSaveState = {
          editIndex: verification.index,
          staticId: targetStaticId,
          targetKind: resolvedTargetKind,
          providerName: verification.item.name ?? providerName,
          authIndex: verification.item.authIndex ?? authIndex,
        };
        onStep1Locked(lockedWithoutRev);
        onPendingGroupRetry({
          phase: 'step1_saved_group_pending',
          staticId: targetStaticId,
          targetKind: resolvedTargetKind,
          providerName: lockedWithoutRev.providerName,
          authIndex: lockedWithoutRev.authIndex,
          reason,
          isConflict: catalog.status === 'duplicate',
          step1Warning: notification.type === 'warning' ? notification : step1Warning,
        });
        return {
          status: 'unverified',
          result: {
            outcome: 'step1_saved_group_pending',
            staticId: targetStaticId,
            reason,
          },
        };
      }
      resolvedTargetKind = catalog.targetKind ?? defaultTargetKind;
      resolvedBindingRev = catalog.bindingRev;
    }

    const locked: LockedProviderSaveState = {
      editIndex: verification.index,
      staticId: targetStaticId,
      targetKind: resolvedTargetKind,
      bindingRev: resolvedBindingRev,
      providerName: verification.item.name ?? providerName,
      authIndex: verification.item.authIndex ?? authIndex,
    };
    onStep1Locked(locked);
    return { status: 'verified', locked, notification };
  };

  // =========================================================================
  // Recovery Path 1: Step 1 timed out / disconnected ("保存结果待核对")
  // NEVER auto-duplicate create! Read back strictly by pinned static_id first.
  // =========================================================================
  if (pendingGroupRetry?.phase === 'step1_pending_verify') {
    const pinnedId = pendingGroupRetry.staticId;
    const verified = await verifyStep1AndCatalog(
      pinnedId,
      effectiveEditIndex,
      shouldCommitGroups,
      'step1_pending_verify',
      pendingGroupRetry.step1Warning
    );
    if (verified.status === 'aborted') return { outcome: 'aborted', notification: null };
    if (verified.status === 'unverified') return verified.result;

    if (!shouldCommitGroups) {
      if (!stillCurrent()) return { outcome: 'aborted', notification: null };
      onPendingGroupRetry(null);
      return { outcome: 'completed', notification: verified.notification };
    }

    try {
      const savedPolicy = await commitGroupRebase({
        staticId: verified.locked.staticId,
        targetKind: verified.locked.targetKind,
        expectedBindingRev: verified.locked.bindingRev,
        providerName: verified.locked.providerName,
        authIndex: verified.locked.authIndex,
        signal,
        isCurrent: stillCurrent,
      });
      if (!savedPolicy || !stillCurrent()) return { outcome: 'aborted', notification: null };
      onPendingGroupRetry(null);
      return { outcome: 'completed', notification: verified.notification };
    } catch (err) {
      if (!stillCurrent() || isAbortError(err)) return { outcome: 'aborted', notification: null };
      const isConflict = err instanceof ProviderGroupBindingConflictError;
      const reason = getErrorMessage(err);
      onPendingGroupRetry({
        phase: 'step2_pending_retry',
        staticId: verified.locked.staticId,
        targetKind: verified.locked.targetKind,
        bindingRev: verified.locked.bindingRev,
        providerName: verified.locked.providerName,
        authIndex: verified.locked.authIndex,
        reason,
        isConflict,
        step1Warning:
          verified.notification.type === 'warning' ? verified.notification : undefined,
      });
      return { outcome: 'step2_failed', isConflict, reason, error: err };
    }
  }

  // =========================================================================
  // Recovery Path 2: Step 1 saved, group pending verify ("供应商已保存，分组待核对")
  // NEVER re-submit Step 1 unless user dirtied provider form again!
  // Re-verify readback + CPA catalog strictly before allowing Step 2.
  // =========================================================================
  if (pendingGroupRetry?.phase === 'step1_saved_group_pending' && !isProviderDirty) {
    if (!isGroupBindingDirty) {
      if (!stillCurrent()) return { outcome: 'aborted', notification: null };
      onPendingGroupRetry(null);
      return { outcome: 'completed', notification: pendingGroupRetry.step1Warning ?? null };
    }
    if (!canCommitGroupBinding) {
      const error = new Error('Group policy service is unavailable or read-only.');
      return { outcome: 'step2_failed', isConflict: false, reason: error.message, error };
    }

    const verified = await verifyStep1AndCatalog(
      pendingGroupRetry.staticId,
      effectiveEditIndex,
      true,
      'step1_saved_group_pending',
      pendingGroupRetry.step1Warning
    );
    if (verified.status === 'aborted') return { outcome: 'aborted', notification: null };
    if (verified.status === 'unverified') return verified.result;

    try {
      const savedPolicy = await commitGroupRebase({
        staticId: verified.locked.staticId,
        targetKind: verified.locked.targetKind,
        expectedBindingRev: verified.locked.bindingRev,
        providerName: verified.locked.providerName,
        authIndex: verified.locked.authIndex,
        signal,
        isCurrent: stillCurrent,
      });
      if (!savedPolicy || !stillCurrent()) return { outcome: 'aborted', notification: null };
      onPendingGroupRetry(null);
      return {
        outcome: 'completed',
        notification: pendingGroupRetry.step1Warning ?? verified.notification,
      };
    } catch (err) {
      if (!stillCurrent() || isAbortError(err)) return { outcome: 'aborted', notification: null };
      const isConflict = err instanceof ProviderGroupBindingConflictError;
      const reason = getErrorMessage(err);
      onPendingGroupRetry({
        phase: 'step2_pending_retry',
        staticId: verified.locked.staticId,
        targetKind: verified.locked.targetKind,
        bindingRev: verified.locked.bindingRev,
        providerName: verified.locked.providerName,
        authIndex: verified.locked.authIndex,
        reason,
        isConflict,
        step1Warning: pendingGroupRetry.step1Warning,
      });
      return { outcome: 'step2_failed', isConflict, reason, error: err };
    }
  }

  // =========================================================================
  // Recovery Path 3: Step 2-only retry ("供应商已保存，分组绑定未保存")
  // Step 1 already succeeded and verified; NEVER re-submit Step 1!
  // =========================================================================
  if (pendingGroupRetry?.phase === 'step2_pending_retry' && !isProviderDirty) {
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

    let retryTargetKind = pendingGroupRetry.targetKind;
    let retryBindingRev = pendingGroupRetry.bindingRev;
    if (verifyTargetCatalog) {
      const catalog = await verifyTargetCatalog({
        staticId: pendingGroupRetry.staticId,
        providerKind,
        signal,
        isCurrent: stillCurrent,
      });
      if (!stillCurrent() || catalog.status === 'aborted') {
        return { outcome: 'aborted', notification: null };
      }
      if (catalog.status !== 'verified' || !catalog.bindingRev) {
        const reason =
          catalog.message ||
          `CPA target catalog cannot uniquely verify static_id "${pendingGroupRetry.staticId}".`;
        onPendingGroupRetry({
          ...pendingGroupRetry,
          phase: 'step1_saved_group_pending',
          reason,
          isConflict: catalog.status === 'duplicate',
        });
        return {
          outcome: 'step1_saved_group_pending',
          staticId: pendingGroupRetry.staticId,
          reason,
        };
      }
      retryTargetKind = catalog.targetKind ?? retryTargetKind;
      retryBindingRev = catalog.bindingRev;
    }

    try {
      const savedPolicy = await commitGroupRebase({
        staticId: pendingGroupRetry.staticId,
        targetKind: retryTargetKind,
        expectedBindingRev: retryBindingRev,
        providerName: pendingGroupRetry.providerName ?? providerName,
        authIndex: pendingGroupRetry.authIndex ?? authIndex,
        signal,
        isCurrent: stillCurrent,
      });
      if (!savedPolicy || !stillCurrent()) return { outcome: 'aborted', notification: null };
      onPendingGroupRetry(null);
      return {
        outcome: 'completed',
        notification: pendingGroupRetry.step1Warning ?? null,
      };
    } catch (err) {
      if (!stillCurrent() || isAbortError(err)) return { outcome: 'aborted', notification: null };
      const isConflict = err instanceof ProviderGroupBindingConflictError;
      const reason = getErrorMessage(err);
      onPendingGroupRetry({
        ...pendingGroupRetry,
        targetKind: retryTargetKind,
        bindingRev: retryBindingRev,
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

  // =========================================================================
  // Case A: Group-only edit on an existing provider WITH persistent static_id.
  // If a legacy existing record has NO static_id, fall through to Case B to
  // perform standalone identity backfill + strict readback verification first.
  // =========================================================================
  const existingPersistedId = (lockedState?.staticId ?? existingStaticId)?.trim() || '';
  if (shouldCommitGroups && !isCreate && !isProviderDirty && existingPersistedId) {
    let directTargetKind: GroupMemberKind = lockedState?.targetKind ?? defaultTargetKind;
    let directBindingRev = lockedState?.bindingRev;
    if (verifyTargetCatalog) {
      const catalog = await verifyTargetCatalog({
        staticId: existingPersistedId,
        providerKind,
        signal,
        isCurrent: stillCurrent,
      });
      if (!stillCurrent() || catalog.status === 'aborted') {
        return { outcome: 'aborted', notification: null };
      }
      if (catalog.status !== 'verified' || !catalog.bindingRev) {
        const reason =
          catalog.message ||
          `CPA target catalog cannot uniquely verify static_id "${existingPersistedId}".`;
        onPendingGroupRetry({
          phase: 'step1_saved_group_pending',
          staticId: existingPersistedId,
          targetKind: directTargetKind,
          providerName,
          authIndex,
          reason,
          isConflict: catalog.status === 'duplicate',
        });
        return {
          outcome: 'step1_saved_group_pending',
          staticId: existingPersistedId,
          reason,
        };
      }
      directTargetKind = catalog.targetKind ?? directTargetKind;
      directBindingRev = catalog.bindingRev;
    }

    try {
      const savedPolicy = await commitGroupDirect({
        staticId: existingPersistedId,
        targetKind: directTargetKind,
        expectedBindingRev: directBindingRev,
        providerName,
        authIndex,
        signal,
        isCurrent: stillCurrent,
      });
      if (!savedPolicy || !stillCurrent()) return { outcome: 'aborted', notification: null };
      onPendingGroupRetry(null);
      return {
        outcome: 'completed_group_only',
        notification: null,
      };
    } catch (err) {
      if (!stillCurrent() || isAbortError(err)) return { outcome: 'aborted', notification: null };
      throw err;
    }
  }

  // =========================================================================
  // Case B: Provider create/edit + group binding (or legacy identity backfill + group binding).
  // =========================================================================
  if (shouldCommitGroups) {
    const isLegacyIdentityBackfill = !isCreate && !existingPersistedId;
    const pinnedStaticId = ensureProviderStaticId(
      existingPersistedId || pinnedCreateStaticId || undefined,
      providerKind,
      providerName
    );
    if (isCreate || isLegacyIdentityBackfill) {
      onPinCreateStaticId(pinnedStaticId);
    }

    try {
      await providerStep.writeProvider({
        effectiveEditIndex,
        staticId: pinnedStaticId,
        isLegacyIdentityBackfill,
        signal,
      });
    } catch (err) {
      if (!stillCurrent() || isAbortError(err)) {
        return { outcome: 'aborted', notification: null };
      }
      if (isStep1UnknownWriteError(err)) {
        // Step 1 timed out or disconnected: enter "保存结果待核对" and check readback by pinned static_id.
        const reason = getErrorMessage(err) || 'Provider save timed out or disconnected.';
        onPendingGroupRetry({
          phase: 'step1_pending_verify',
          staticId: pinnedStaticId,
          targetKind: defaultTargetKind,
          providerName,
          authIndex,
          reason,
          isConflict: false,
        });
        return {
          outcome: 'step1_pending_verify',
          staticId: pinnedStaticId,
          reason,
          error: err,
        };
      }
      throw err;
    }

    if (!stillCurrent()) return { outcome: 'aborted', notification: null };

    // Step 1 write succeeded on the server: commit provider form baseline immediately so
    // even if readback fails or cannot uniquely verify, the UI enters "供应商已保存，分组待核对"
    // and re-checking does NOT re-run Step 1 (V01).
    providerStep.onWriteCommitted?.();

    const verified = await verifyStep1AndCatalog(
      pinnedStaticId,
      effectiveEditIndex,
      true,
      'step1_saved_group_pending'
    );
    if (verified.status === 'aborted') return { outcome: 'aborted', notification: null };
    if (verified.status === 'unverified') return verified.result;

    try {
      const savedPolicy = await commitGroupRebase({
        staticId: verified.locked.staticId,
        targetKind: verified.locked.targetKind,
        expectedBindingRev: verified.locked.bindingRev,
        providerName: verified.locked.providerName,
        authIndex: verified.locked.authIndex,
        signal,
        isCurrent: stillCurrent,
      });
      if (!savedPolicy || !stillCurrent()) return { outcome: 'aborted', notification: null };
      onPendingGroupRetry(null);
      return {
        outcome: 'completed',
        notification: verified.notification,
      };
    } catch (err) {
      if (!stillCurrent() || isAbortError(err)) return { outcome: 'aborted', notification: null };
      const isConflict = err instanceof ProviderGroupBindingConflictError;
      const reason = getErrorMessage(err);
      onPendingGroupRetry({
        phase: 'step2_pending_retry',
        staticId: verified.locked.staticId,
        targetKind: verified.locked.targetKind,
        bindingRev: verified.locked.bindingRev,
        providerName: verified.locked.providerName,
        authIndex: verified.locked.authIndex,
        reason,
        isConflict,
        step1Warning:
          verified.notification.type === 'warning' ? verified.notification : undefined,
      });
      return {
        outcome: 'step2_failed',
        isConflict,
        reason,
        error: err,
      };
    }
  }

  // =========================================================================
  // Case C: Provider-only save (no group binding changes).
  // Still pre-pins static_id on create so timeout/disconnect enters "保存结果待核对"
  // and never auto-duplicates creation.
  // =========================================================================
  const staticId = isCreate
    ? ensureProviderStaticId(pinnedCreateStaticId ?? undefined, providerKind, providerName)
    : existingPersistedId;
  if (isCreate && staticId) {
    onPinCreateStaticId(staticId);
  }

  try {
    await providerStep.writeProvider({
      effectiveEditIndex,
      staticId,
      isLegacyIdentityBackfill: false,
      signal,
    });
  } catch (err) {
    if (!stillCurrent() || isAbortError(err)) {
      return { outcome: 'aborted', notification: null };
    }
    if (isCreate && staticId && isStep1UnknownWriteError(err)) {
      const reason = getErrorMessage(err) || 'Provider save timed out or disconnected.';
      onPendingGroupRetry({
        phase: 'step1_pending_verify',
        staticId,
        targetKind: defaultTargetKind,
        providerName,
        authIndex,
        reason,
        isConflict: false,
      });
      return {
        outcome: 'step1_pending_verify',
        staticId,
        reason,
        error: err,
      };
    }
    throw err;
  }

  if (!stillCurrent()) return { outcome: 'aborted', notification: null };

  providerStep.onWriteCommitted?.();

  // Real readback with ZERO fabricated local-list fallback.
  let readBack: Step1ProviderReadbackResult<T> | null = null;
  try {
    readBack = await providerStep.readBackProviders(signal);
  } catch (err) {
    if (!stillCurrent() || isAbortError(err)) {
      return { outcome: 'aborted', notification: null };
    }
    readBack = null;
    providerStep.onReadBackUnavailable?.();
  }

  if (!stillCurrent()) return { outcome: 'aborted', notification: null };

  let verifiedIndex: number | null = null;
  let verifiedItem: T | undefined;
  if (readBack) {
    if (staticId) {
      const verification = verifySavedProviderReadback(readBack.items, staticId);
      if (verification.status === 'verified') {
        verifiedIndex = verification.index;
        verifiedItem = verification.item;
      }
    }
    providerStep.applySyncedList?.({
      effectiveEditIndex,
      staticId,
      readBack,
      verifiedIndex,
      verifiedItem,
    });
  }

  const notification = providerStep.buildNotification({
    effectiveEditIndex,
    staticId,
    readBack,
    verifiedIndex,
    verifiedItem,
  });

  onPendingGroupRetry(null);
  return {
    outcome: 'completed',
    notification,
  };
}

export interface UseStagedProviderSaveOptions {
  /** Non-sensitive permission or connection epoch signature; changes invalidate in-flight tasks. */
  permissionKey?: string;
}

export interface UseStagedProviderSaveResult {
  saving: boolean;
  phase: StagedSavePhase;
  pinnedCreateStaticId: string | null;
  lockedState: LockedProviderSaveState | null;
  pendingGroupRetry: PendingGroupBindingRetryState | null;
  hasPendingGroupRetry: boolean;
  hasPendingVerification: boolean;
  runStagedSave: <
    T extends { id?: string; name?: string; authIndex?: string } = {
      id?: string;
      name?: string;
      authIndex?: string;
    },
  >(
    input: Omit<
      ExecuteStagedProviderSaveInput<T>,
      | 'pinnedCreateStaticId'
      | 'lockedState'
      | 'pendingGroupRetry'
      | 'onPinCreateStaticId'
      | 'onStep1Locked'
      | 'onPendingGroupRetry'
      | 'verifyTargetCatalog'
      | 'commitGroupDirect'
      | 'commitGroupRebase'
      | 'isCurrent'
      | 'signal'
    > & {
      groupBinding: Pick<ProviderGroupBindingState, 'commitBindings' | 'verifyTargetCatalog'>;
    }
  ) => Promise<StagedProviderSaveResult>;
  clearPendingConflictNotice: () => void;
}

/**
 * Shared React hook for all 5 provider edit pages providing:
 * - Monotonic non-sensitive scope generation (ZERO plaintext `managementKey` in state/keys)
 * - Permanent invalidation on unmount, connection switch (including A->B->A), credential change,
 *   permission revoke/restore, or a new save starting
 * - Safe per-run `saving` lock so an old aborted task's `finally` never unlocks a new task
 * - Explicit `AbortSignal` threaded into every readback, target catalog check, and group PUT
 */
export function useStagedProviderSave(
  resetKey: string,
  options?: UseStagedProviderSaveOptions
): UseStagedProviderSaveResult {
  const managementKey = useDirectAuthStore((state) => state?.managementKey ?? '');
  const apiBase = useDirectAuthStore((state) => state?.apiBase ?? '');
  const connectionStatus = useDirectAuthStore((state) => state?.connectionStatus ?? 'disconnected');
  const permissionKey = options?.permissionKey ?? '';

  const { scopeGeneration, scopeToken, generationRef, isCurrent } = useMonotonicScopeGeneration(
    [resetKey, apiBase, connectionStatus, permissionKey],
    managementKey
  );

  const [scopedState, setScopedState] = useState<{
    scopeToken: string;
    saving: boolean;
    pinnedCreateStaticId: string | null;
    lockedState: LockedProviderSaveState | null;
    pendingGroupRetry: PendingGroupBindingRetryState | null;
  }>({
    scopeToken,
    saving: false,
    pinnedCreateStaticId: null,
    lockedState: null,
    pendingGroupRetry: null,
  });

  const activeRunIdRef = useRef(0);
  const activeAbortControllerRef = useRef<AbortController | null>(null);

  useEffect(() => {
    // Scope changed or component unmounting: abort any in-flight save and supersede run ID.
    activeRunIdRef.current += 1;
    activeAbortControllerRef.current?.abort();
    activeAbortControllerRef.current = null;
    return () => {
      activeRunIdRef.current += 1;
      activeAbortControllerRef.current?.abort();
      activeAbortControllerRef.current = null;
    };
  }, [scopeGeneration]);

  const inScope = scopedState.scopeToken === scopeToken;
  const saving = inScope ? scopedState.saving : false;
  const pinnedCreateStaticId = inScope ? scopedState.pinnedCreateStaticId : null;
  const lockedState = inScope ? scopedState.lockedState : null;
  const pendingGroupRetry = inScope ? scopedState.pendingGroupRetry : null;
  const phase: StagedSavePhase = pendingGroupRetry ? pendingGroupRetry.phase : 'editing';

  const runStagedSave: UseStagedProviderSaveResult['runStagedSave'] = useCallback(
    async ({ groupBinding, ...rest }) => {
      const capturedGeneration = generationRef.current;
      const activeToken = scopeToken;
      const runId = (activeRunIdRef.current += 1);
      activeAbortControllerRef.current?.abort();
      const controller = new AbortController();
      activeAbortControllerRef.current = controller;

      const isRunCurrent = () =>
        !controller.signal.aborted &&
        activeRunIdRef.current === runId &&
        isCurrent(capturedGeneration);

      setScopedState((prev) => ({
        scopeToken: activeToken,
        saving: true,
        pinnedCreateStaticId: prev.scopeToken === activeToken ? prev.pinnedCreateStaticId : null,
        lockedState: prev.scopeToken === activeToken ? prev.lockedState : null,
        pendingGroupRetry: prev.scopeToken === activeToken ? prev.pendingGroupRetry : null,
      }));

      try {
        return await executeStagedProviderSave({
          ...rest,
          pinnedCreateStaticId,
          lockedState,
          pendingGroupRetry,
          isCurrent: isRunCurrent,
          signal: controller.signal,
          verifyTargetCatalog: groupBinding.verifyTargetCatalog,
          commitGroupDirect: (params) =>
            groupBinding.commitBindings({ ...params, mode: 'direct' }),
          commitGroupRebase: (params) =>
            groupBinding.commitBindings({ ...params, mode: 'rebase' }),
          onPinCreateStaticId: (staticId) => {
            if (!isRunCurrent()) return;
            setScopedState((prev) => ({
              scopeToken: activeToken,
              saving: prev.scopeToken === activeToken ? prev.saving : true,
              pinnedCreateStaticId: staticId,
              lockedState: prev.scopeToken === activeToken ? prev.lockedState : null,
              pendingGroupRetry: prev.scopeToken === activeToken ? prev.pendingGroupRetry : null,
            }));
          },
          onStep1Locked: (locked) => {
            if (!isRunCurrent()) return;
            setScopedState((prev) => ({
              scopeToken: activeToken,
              saving: prev.scopeToken === activeToken ? prev.saving : true,
              pinnedCreateStaticId:
                prev.scopeToken === activeToken ? prev.pinnedCreateStaticId : locked.staticId,
              lockedState: locked,
              pendingGroupRetry: prev.scopeToken === activeToken ? prev.pendingGroupRetry : null,
            }));
          },
          onPendingGroupRetry: (pending) => {
            if (!isRunCurrent()) return;
            setScopedState((prev) => ({
              scopeToken: activeToken,
              saving: prev.scopeToken === activeToken ? prev.saving : true,
              pinnedCreateStaticId:
                prev.scopeToken === activeToken ? prev.pinnedCreateStaticId : pending?.staticId ?? null,
              lockedState: prev.scopeToken === activeToken ? prev.lockedState : null,
              pendingGroupRetry: pending,
            }));
          },
        });
      } finally {
        // Old task's finally MUST NEVER clear a newer task's saving lock or state (V04)!
        if (activeRunIdRef.current === runId && isCurrent(capturedGeneration)) {
          if (activeAbortControllerRef.current === controller) {
            activeAbortControllerRef.current = null;
          }
          setScopedState((prev) =>
            prev.scopeToken === activeToken ? { ...prev, saving: false } : prev
          );
        }
      }
    },
    [generationRef, isCurrent, lockedState, pendingGroupRetry, pinnedCreateStaticId, scopeToken]
  );

  const clearPendingConflictNotice = useCallback(() => {
    setScopedState((prev) => {
      if (prev.scopeToken !== scopeToken || !prev.pendingGroupRetry) {
        return prev;
      }
      return {
        ...prev,
        pendingGroupRetry: { ...prev.pendingGroupRetry, isConflict: false, reason: '' },
      };
    });
  }, [scopeToken]);

  return {
    saving,
    phase,
    pinnedCreateStaticId,
    lockedState,
    pendingGroupRetry,
    hasPendingGroupRetry:
      pendingGroupRetry?.phase === 'step2_pending_retry' ||
      pendingGroupRetry?.phase === 'step1_saved_group_pending',
    hasPendingVerification:
      pendingGroupRetry?.phase === 'step1_pending_verify' ||
      pendingGroupRetry?.phase === 'step1_saved_group_pending',
    runStagedSave,
    clearPendingConflictNotice,
  };
}
