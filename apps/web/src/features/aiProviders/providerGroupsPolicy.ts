import type { GroupRoutingConfig, ProviderGroupConfig } from '@/types';

const normalizeUnboundPolicy = (value?: string): 'default' | 'deny' =>
  (value ?? '').trim().toLowerCase() === 'deny' ? 'deny' : 'default';

/**
 * 判定初始与草稿分组策略变更是否属于高危切换，需要弹出影响范围预览
 * 并携带一次性 `preview_id` 提交。
 *
 * 与 Manager `extrouting.IsHighRiskPolicyTransition` 对齐：
 * 只要目标状态启用了分组路由且 `unbound-policy === 'deny'`，且此前未启用或此前非 `deny`，
 * 均视为激活未绑定拒绝隔离的高危切换。
 */
export function isHighRiskPolicyTransition(
  initial: { groups: ProviderGroupConfig[]; routing: GroupRoutingConfig } | null,
  draft: { groups: ProviderGroupConfig[]; routing: GroupRoutingConfig }
): boolean {
  const prevEnabled = Boolean(initial?.routing.enabled);
  const nextEnabled = Boolean(draft.routing.enabled);
  const prevUnbound = normalizeUnboundPolicy(initial?.routing['unbound-policy']);
  const nextUnbound = normalizeUnboundPolicy(draft.routing['unbound-policy']);

  if (nextEnabled && nextUnbound === 'deny' && (!initial || !prevEnabled || prevUnbound !== 'deny')) {
    return true;
  }

  // 路由启用期间停用或删除当前默认分组。
  const prevDefault = initial?.routing['default-group']?.trim() ?? '';
  if (nextEnabled && prevDefault) {
    const nextDefaultGroup = draft.groups.find((g) => g.id === prevDefault);
    if (!nextDefaultGroup || !nextDefaultGroup.enabled) {
      return true;
    }
  }

  // 新增严格客户端 allowed-groups ACL 限制。
  const prevBindingsCount = (initial?.routing['client-key-bindings'] ?? []).filter(
    (b) => (b['allowed-groups']?.length ?? 0) > 0
  ).length;
  const nextBindingsCount = (draft.routing['client-key-bindings'] ?? []).filter(
    (b) => (b['allowed-groups']?.length ?? 0) > 0
  ).length;
  if (nextBindingsCount > prevBindingsCount) {
    return true;
  }

  return false;
}

/**
 * 计算与后端 `CanonicalPolicyDigest` 对齐的规范化草稿签名，
 * 用于在任意影响策略摘要的字段编辑后立即失效旧预览结果。
 */
export function computePolicyDraftDigestKey(
  groups: readonly ProviderGroupConfig[],
  routing: GroupRoutingConfig
): string {
  const normGroups = (groups ?? []).map((group) => ({
    id: group.id ?? '',
    name: group.name ?? '',
    enabled: Boolean(group.enabled),
    strategy: group.strategy || 'round-robin',
    'fallback-groups': [...(group['fallback-groups'] ?? [])],
    members: (group.members ?? []).map((member) => ({
      kind: member.kind,
      id: member.id,
      weight: member.weight && member.weight > 0 ? member.weight : 1,
      enabled: member.enabled !== false,
    })),
  }));

  const normRouting = {
    enabled: Boolean(routing.enabled),
    'max-attempts': routing['max-attempts'] && routing['max-attempts'] > 0 ? routing['max-attempts'] : 3,
    'reserve-backup-attempt': routing['reserve-backup-attempt'] !== false,
    'allow-group-prefix': routing['allow-group-prefix'] !== false,
    'default-group': routing['default-group'] ?? '',
    'unbound-policy': normalizeUnboundPolicy(routing['unbound-policy']),
    'model-rules': (routing['model-rules'] ?? []).map((rule) => ({
      match: rule.match,
      group: rule.group,
    })),
    'client-key-bindings': (routing['client-key-bindings'] ?? []).map((binding) => ({
      'client-id': binding['client-id'],
      group: binding.group,
      'allowed-groups': [...(binding['allowed-groups'] ?? [])],
    })),
  };

  return JSON.stringify({
    'provider-groups': normGroups,
    'group-routing': normRouting,
  });
}

const extractErrorPayload = (
  err: unknown
): { status?: number; code: string; previewRequired: boolean } => {
  if (!err || typeof err !== 'object') {
    return { code: '', previewRequired: false };
  }
  const apiErr = err as {
    status?: number;
    code?: string;
    data?: unknown;
    details?: unknown;
  };
  const rawPayload = apiErr.data ?? apiErr.details;
  const payload =
    rawPayload && typeof rawPayload === 'object' && !Array.isArray(rawPayload)
      ? (rawPayload as Record<string, unknown>)
      : null;
  const payloadCode = typeof payload?.code === 'string' ? payload.code.trim() : '';
  const payloadError = typeof payload?.error === 'string' ? payload.error.trim() : '';
  const code = (apiErr.code ?? '').trim() || payloadCode || payloadError;
  return {
    status: apiErr.status,
    code,
    previewRequired: payload?.preview_required === true,
  };
};

/**
 * 判断 `PUT /routing/group-policy` 错误是否属于 HTTP 428 预览确认前置要求
 * (`preview_confirmation_required` / `preview_required: true`)，
 * 排除仅缺少 `If-Match` 头的 `precondition_required`。
 */
export function isPreviewConfirmationRequiredError(err: unknown): boolean {
  const { status, code, previewRequired } = extractErrorPayload(err);
  if (status !== 428) {
    return false;
  }
  if (code === 'precondition_required' && !previewRequired) {
    return false;
  }
  return code === 'preview_confirmation_required' || previewRequired;
}

const RETRYABLE_PREVIEW_CONFLICT_CODES = new Set([
  'preview_expired',
  'preview_invalid',
  'preview_digest_mismatch',
  'preview_session_mismatch',
]);

/**
 * 判断 `PUT /routing/group-policy` 返回的 409 错误是否由确认预览超时/失效/摘要变化导致，
 * 应保留草稿并自动重新拉取最新影响预览以供再次确认。
 */
export function isRetryablePreviewTokenError(err: unknown): boolean {
  const { status, code, previewRequired } = extractErrorPayload(err);
  if (status !== 409) {
    return false;
  }
  return RETRYABLE_PREVIEW_CONFLICT_CODES.has(code) || previewRequired;
}
