import type { GroupRoutingConfig, ProviderGroupConfig } from '@/types';

/**
 * 判定初始与草稿分组策略变更是否属于高危切换，需要弹出影响范围预览
 * 并携带一次性 `preview_id` 提交。
 */
export function isHighRiskPolicyTransition(
  initial: { groups: ProviderGroupConfig[]; routing: GroupRoutingConfig } | null,
  draft: { groups: ProviderGroupConfig[]; routing: GroupRoutingConfig }
): boolean {
  const prevUnbound = initial?.routing['unbound-policy'] ?? 'default';
  const nextUnbound = draft.routing['unbound-policy'] ?? 'default';
  if (prevUnbound !== 'deny' && nextUnbound === 'deny') {
    return true;
  }

  // 路由启用期间停用或删除当前默认分组。
  const prevDefault = initial?.routing['default-group']?.trim() ?? '';
  if (draft.routing.enabled && prevDefault) {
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
