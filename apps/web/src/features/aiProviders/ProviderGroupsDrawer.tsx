import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  DRAWER_WIDTH,
  DrawerActionFooter,
} from '@/components/common/WorkspaceDrawer';
import { Button } from '@/components/ui/Button';
import { Drawer } from '@/components/ui/Drawer';
import { Input } from '@/components/ui/Input';
import { Modal } from '@/components/ui/Modal';
import { Select } from '@/components/ui/Select';
import { ToggleSwitch } from '@/components/ui/ToggleSwitch';
import {
  IconChevronDown,
  IconChevronUp,
  IconInfo,
  IconModelCluster,
  IconPlus,
  IconRefreshCw,
  IconShield,
  IconTrash2,
} from '@/components/ui/icons';
import { extensionsApi, type ExtensionsApiError } from '@/services/api/extensions';
import { useNotificationStore } from '@/stores';
import { useAuthStore as useDirectAuthStore } from '@/stores/useAuthStore';
import type {
  ClientKeyBinding,
  GroupModelRule,
  GroupPolicyResponse,
  GroupRoutingConfig,
  ProviderGroupConfig,
  ProviderGroupStrategy,
  RoutingPreviewResponse,
  RoutingTargetItem,
  UnboundGroupPolicy,
} from '@/types';
import { isHighRiskPolicyTransition } from './providerGroupsPolicy';
import styles from './ProviderGroupsDrawer.module.scss';

export interface ProviderGroupsDrawerProps {
  open: boolean;
  onClose: () => void;
  managerServiceAvailable: boolean;
  managerServiceBase: string;
  writable?: boolean;
  trialHold?: boolean;
  onSaved?: (policy: GroupPolicyResponse) => void;
}

const DEFAULT_GROUP_ROUTING: GroupRoutingConfig = {
  enabled: false,
  'max-attempts': 3,
  'reserve-backup-attempt': true,
  'allow-group-prefix': true,
  'default-group': '',
  'unbound-policy': 'default',
  'model-rules': [],
  'client-key-bindings': [],
};

const cloneGroup = (group: ProviderGroupConfig): ProviderGroupConfig => ({
  ...group,
  'fallback-groups': [...(group['fallback-groups'] ?? [])],
  members: (group.members ?? []).map((member) => ({ ...member })),
});

const cloneRouting = (routing: GroupRoutingConfig): GroupRoutingConfig => ({
  ...DEFAULT_GROUP_ROUTING,
  ...routing,
  'model-rules': (routing['model-rules'] ?? []).map((rule) => ({ ...rule })),
  'client-key-bindings': (routing['client-key-bindings'] ?? []).map((binding) => ({
    ...binding,
    'allowed-groups': [...(binding['allowed-groups'] ?? [])],
  })),
});

export function ProviderGroupsDrawer({
  open,
  onClose,
  managerServiceAvailable,
  managerServiceBase,
  writable = true,
  trialHold = false,
  onSaved,
}: ProviderGroupsDrawerProps) {
  const { t } = useTranslation();
  const showNotification = useNotificationStore((state) => state.showNotification);
  const managementKey = useDirectAuthStore((state) => state.managementKey);

  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [previewing, setPreviewing] = useState(false);
  const [loadError, setLoadError] = useState('');
  const [conflictError, setConflictError] = useState('');
  const [trialHoldUninitialized, setTrialHoldUninitialized] = useState(trialHold);

  const [policyMeta, setPolicyMeta] = useState<{
    etag: string;
    appliedRev: number;
    serverId: string;
  }>({ etag: '', appliedRev: 0, serverId: '' });

  const [initialSnapshot, setInitialSnapshot] = useState<{
    groups: ProviderGroupConfig[];
    routing: GroupRoutingConfig;
  } | null>(null);

  const [groups, setGroups] = useState<ProviderGroupConfig[]>([]);
  const [routing, setRouting] = useState<GroupRoutingConfig>(DEFAULT_GROUP_ROUTING);
  const [targets, setTargets] = useState<RoutingTargetItem[]>([]);

  const [pendingMemberByGroup, setPendingMemberByGroup] = useState<Record<string, string>>({});
  const [pendingFallbackByGroup, setPendingFallbackByGroup] = useState<Record<string, string>>({});

  const [sampleModel, setSampleModel] = useState('');
  const [sampleClientId, setSampleClientId] = useState('');
  const [previewResult, setPreviewResult] = useState<RoutingPreviewResponse | null>(null);
  const [riskModalOpen, setRiskModalOpen] = useState(false);
  const [riskPreview, setRiskPreview] = useState<RoutingPreviewResponse | null>(null);

  const abortControllerRef = useRef<AbortController | null>(null);

  const loadPolicyAndTargets = useCallback(async () => {
    if (!managerServiceAvailable || !managerServiceBase || !managementKey) return;
    abortControllerRef.current?.abort();
    const controller = new AbortController();
    abortControllerRef.current = controller;

    setLoading(true);
    setLoadError('');
    setConflictError('');
    setPreviewResult(null);

    try {
      const [policyRes, targetsRes] = await Promise.all([
        extensionsApi.getGroupPolicy(managerServiceBase, managementKey, controller.signal),
        extensionsApi.getRoutingTargets(managerServiceBase, managementKey, controller.signal),
      ]);
      if (controller.signal.aborted) return;

      const isTrial =
        trialHold ||
        policyRes.status === 'trial_hold_uninitialized' ||
        targetsRes.status === 'trial_hold_uninitialized';
      setTrialHoldUninitialized(isTrial);

      const loadedGroups = (policyRes['provider-groups'] ?? []).map(cloneGroup);
      const loadedRouting = cloneRouting(policyRes['group-routing'] ?? DEFAULT_GROUP_ROUTING);
      setPolicyMeta({
        etag: policyRes.etag ?? '',
        appliedRev: policyRes.applied_rev ?? 0,
        serverId: policyRes.server_id ?? '',
      });
      setInitialSnapshot({
        groups: loadedGroups.map(cloneGroup),
        routing: cloneRouting(loadedRouting),
      });
      setGroups(loadedGroups);
      setRouting(loadedRouting);
      setTargets(targetsRes.targets ?? []);
    } catch (err: unknown) {
      if (controller.signal.aborted) return;
      setLoadError(err instanceof Error ? err.message : String(err ?? ''));
    } finally {
      if (!controller.signal.aborted) {
        setLoading(false);
      }
    }
  }, [managementKey, managerServiceAvailable, managerServiceBase, trialHold]);

  useEffect(() => {
    if (!open || !managerServiceAvailable) return;
    void loadPolicyAndTargets();
    return () => {
      abortControllerRef.current?.abort();
    };
  }, [loadPolicyAndTargets, managerServiceAvailable, open]);

  const targetById = useMemo(() => {
    const map = new Map<string, RoutingTargetItem>();
    targets.forEach((item) => {
      map.set(item.target_id, item);
      if (item.static_id) map.set(item.static_id, item);
    });
    return map;
  }, [targets]);

  const controlsDisabled = loading || saving || !writable || trialHoldUninitialized;

  const handleAddGroup = () => {
    let idx = groups.length + 1;
    const existingIds = new Set(groups.map((g) => g.id));
    while (existingIds.has(`group-${idx}`)) {
      idx += 1;
    }
    setGroups((prev) => [
      ...prev,
      {
        id: `group-${idx}`,
        name: `Group ${idx}`,
        enabled: true,
        strategy: 'round-robin',
        'fallback-groups': [],
        members: [],
      },
    ]);
  };

  const updateGroup = (groupIdx: number, updater: (group: ProviderGroupConfig) => ProviderGroupConfig) => {
    setGroups((prev) => prev.map((item, idx) => (idx === groupIdx ? updater(item) : item)));
  };

  const removeGroup = (groupIdx: number) => {
    const targetId = groups[groupIdx]?.id;
    setGroups((prev) =>
      prev
        .filter((_, idx) => idx !== groupIdx)
        .map((group) => ({
          ...group,
          'fallback-groups': (group['fallback-groups'] ?? []).filter((fb) => fb !== targetId),
        }))
    );
    if (targetId && routing['default-group'] === targetId) {
      setRouting((prev) => ({ ...prev, 'default-group': '' }));
    }
  };

  const handleAddMember = (groupIdx: number) => {
    const group = groups[groupIdx];
    if (!group) return;
    const selectedTargetKey = pendingMemberByGroup[group.id];
    if (!selectedTargetKey) return;
    const target = targets.find((tItem) => `${tItem.target_kind}:${tItem.target_id}` === selectedTargetKey);
    if (!target) return;
    const memberId = target.static_id || target.target_id;
    updateGroup(groupIdx, (current) => {
      const existing = current.members ?? [];
      if (existing.some((m) => m.kind === target.target_kind && m.id === memberId)) {
        return current;
      }
      return {
        ...current,
        members: [
          ...existing,
          { kind: target.target_kind, id: memberId, weight: 1, enabled: true },
        ],
      };
    });
    setPendingMemberByGroup((prev) => ({ ...prev, [group.id]: '' }));
  };

  const handleMoveFallback = (groupIdx: number, fbIdx: number, direction: -1 | 1) => {
    updateGroup(groupIdx, (current) => {
      const list = [...(current['fallback-groups'] ?? [])];
      const targetIdx = fbIdx + direction;
      if (targetIdx < 0 || targetIdx >= list.length) return current;
      const [moved] = list.splice(fbIdx, 1);
      list.splice(targetIdx, 0, moved);
      return { ...current, 'fallback-groups': list };
    });
  };

  const handleRunPreview = async () => {
    if (!managerServiceBase || !managementKey) return;
    setPreviewing(true);
    setConflictError('');
    try {
      const res = await extensionsApi.previewGroupPolicy(managerServiceBase, managementKey, {
        'provider-groups': groups,
        'group-routing': routing,
        ...(sampleModel.trim() ? { sample_model: sampleModel.trim() } : {}),
        ...(sampleClientId.trim() ? { sample_client_id: sampleClientId.trim() } : {}),
      });
      setPreviewResult(res);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : String(err ?? '');
      showNotification(msg, 'error');
    } finally {
      setPreviewing(false);
    }
  };

  const commitPolicySave = async (previewId?: string) => {
    if (!managerServiceBase || !managementKey || saving) return;
    setSaving(true);
    setConflictError('');
    try {
      const saved = await extensionsApi.saveGroupPolicy(managerServiceBase, managementKey, {
        etag: policyMeta.etag,
        expected_applied_rev: policyMeta.appliedRev,
        ...(previewId ? { preview_id: previewId } : {}),
        'provider-groups': groups,
        'group-routing': routing,
      });
      const savedGroups = (saved['provider-groups'] ?? []).map(cloneGroup);
      const savedRouting = cloneRouting(saved['group-routing'] ?? routing);
      setPolicyMeta({
        etag: saved.etag ?? '',
        appliedRev: saved.applied_rev ?? policyMeta.appliedRev + 1,
        serverId: saved.server_id ?? policyMeta.serverId,
      });
      setInitialSnapshot({
        groups: savedGroups.map(cloneGroup),
        routing: cloneRouting(savedRouting),
      });
      setGroups(savedGroups);
      setRouting(savedRouting);
      setRiskModalOpen(false);
      setRiskPreview(null);
      showNotification(
        t('ai_providers.groups_save_success', { defaultValue: '供应商分组策略已无停顿发布' }),
        'success'
      );
      onSaved?.(saved);
    } catch (err: unknown) {
      const apiErr = err as ExtensionsApiError;
      if (apiErr?.status === 412) {
        setConflictError(
          t('ai_providers.groups_etag_conflict', {
            defaultValue: '配置版本已变更（HTTP 412），请点击「重新加载」获取最新 ETag 后再保存。',
          })
        );
      } else {
        showNotification(
          `${t('notification.update_failed', { defaultValue: '更新失败' })}: ${
            apiErr?.message || String(err ?? '')
          }`,
          'error'
        );
      }
    } finally {
      setSaving(false);
    }
  };

  const handleRequestSave = async () => {
    if (controlsDisabled) return;
    const highRisk = isHighRiskPolicyTransition(initialSnapshot, { groups, routing });
    if (!highRisk) {
      await commitPolicySave(previewResult?.preview_id || undefined);
      return;
    }

    // High-risk transition: call /routing/preview and open confirmation modal carrying preview_id.
    setPreviewing(true);
    setConflictError('');
    try {
      const preview = await extensionsApi.previewGroupPolicy(managerServiceBase, managementKey, {
        'provider-groups': groups,
        'group-routing': routing,
        ...(sampleModel.trim() ? { sample_model: sampleModel.trim() } : {}),
        ...(sampleClientId.trim() ? { sample_client_id: sampleClientId.trim() } : {}),
      });
      setRiskPreview(preview);
      setRiskModalOpen(true);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : String(err ?? '');
      showNotification(msg, 'error');
    } finally {
      setPreviewing(false);
    }
  };

  if (!open || !managerServiceAvailable) {
    return null;
  }

  const groupIdOptions = [
    { value: '', label: t('ai_providers.groups_default_none', { defaultValue: '未指定（回退原生池）' }) },
    ...groups
      .filter((g) => g.id.trim())
      .map((g) => ({ value: g.id, label: g.name ? `${g.name} (${g.id})` : g.id })),
  ];

  const modelRules: GroupModelRule[] = routing['model-rules'] ?? [];
  const clientBindings: ClientKeyBinding[] = routing['client-key-bindings'] ?? [];

  return (
    <>
      <Drawer
        open={open}
        onClose={onClose}
        closeDisabled={saving}
        width={DRAWER_WIDTH.LG}
        title={
          <span className={styles.sectionTitle}>
            <IconModelCluster size={16} />
            <span>{t('ai_providers.groups_drawer_title', { defaultValue: '供应商分组路由管理' })}</span>
          </span>
        }
        footer={
          <DrawerActionFooter
            left={
              <Button
                type="button"
                variant="secondary"
                size="sm"
                onClick={() => void loadPolicyAndTargets()}
                loading={loading}
                disabled={saving}
              >
                <IconRefreshCw size={14} />
                {t('common.refresh')}
              </Button>
            }
            right={
              <>
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  onClick={() => void handleRunPreview()}
                  loading={previewing}
                  disabled={loading || saving || trialHoldUninitialized}
                  data-testid="groups-preview-btn"
                >
                  {t('ai_providers.groups_preview_button', { defaultValue: '影响预览' })}
                </Button>
                <Button
                  type="button"
                  variant="primary"
                  size="sm"
                  onClick={() => void handleRequestSave()}
                  loading={saving}
                  disabled={controlsDisabled}
                  data-testid="groups-save-btn"
                >
                  {t('common.save')}
                </Button>
              </>
            }
          />
        }
      >
        <div className={styles.drawerContent} data-testid="provider-groups-drawer">
          {trialHoldUninitialized && (
            <div className={styles.noticeInfo} role="status" data-testid="groups-trial-hold-notice">
              <IconInfo size={15} />
              <span>
                {t('ai_providers.groups_trial_hold_notice', {
                  defaultValue: '系统升级试运行写冻结期间仅提供只读查看，观察期结束后可保存分组策略。',
                })}
              </span>
            </div>
          )}

          {loadError && (
            <div className={styles.noticeDanger} role="alert">
              {loadError}
            </div>
          )}

          {conflictError && (
            <div className={styles.noticeDanger} role="alert" data-testid="groups-conflict-banner">
              <span>{conflictError}</span>
            </div>
          )}

          {/* 全局分组路由配置 */}
          <section className={styles.sectionCard}>
            <div className={styles.sectionHeader}>
              <h4 className={styles.sectionTitle}>
                <IconShield size={15} />
                {t('ai_providers.groups_global_settings_title', { defaultValue: '全局路由与隔离策略' })}
              </h4>
              <ToggleSwitch
                size="sm"
                checked={routing.enabled}
                onChange={(enabled) => setRouting((prev) => ({ ...prev, enabled }))}
                disabled={controlsDisabled}
                label={
                  routing.enabled
                    ? t('common.enabled', { defaultValue: '已开启' })
                    : t('common.disabled', { defaultValue: '未开启' })
                }
              />
            </div>

            <div className={styles.gridTwo}>
              <div className="form-group">
                <label>{t('ai_providers.groups_default_group_label', { defaultValue: '默认起始分组' })}</label>
                <Select
                  value={routing['default-group'] ?? ''}
                  options={groupIdOptions}
                  onChange={(value) => setRouting((prev) => ({ ...prev, 'default-group': value }))}
                  disabled={controlsDisabled}
                  ariaLabel={t('ai_providers.groups_default_group_label', { defaultValue: '默认起始分组' })}
                />
              </div>

              <div className="form-group">
                <label>{t('ai_providers.groups_unbound_policy_label', { defaultValue: '未绑定客户端策略' })}</label>
                <Select
                  value={routing['unbound-policy'] ?? 'default'}
                  options={[
                    {
                      value: 'default',
                      label: t('ai_providers.groups_unbound_default', {
                        defaultValue: 'default（开箱即用按规则/默认组路由）',
                      }),
                    },
                    {
                      value: 'deny',
                      label: t('ai_providers.groups_unbound_deny', {
                        defaultValue: 'deny（零信任多租户强隔离，未绑定返回 403）',
                      }),
                    },
                  ]}
                  onChange={(value) =>
                    setRouting((prev) => ({
                      ...prev,
                      'unbound-policy': value as UnboundGroupPolicy,
                    }))
                  }
                  disabled={controlsDisabled}
                  ariaLabel={t('ai_providers.groups_unbound_policy_label', {
                    defaultValue: '未绑定客户端策略',
                  })}
                />
              </div>
            </div>

            <div className={styles.gridTwo}>
              <Input
                label={t('ai_providers.groups_max_attempts_label', {
                  defaultValue: '全链路最大尝试次数 (max-attempts)',
                })}
                type="number"
                min={1}
                max={10}
                value={routing['max-attempts'] ?? 3}
                onChange={(e) => {
                  const parsed = Number(e.target.value);
                  setRouting((prev) => ({
                    ...prev,
                    'max-attempts': Number.isFinite(parsed) && parsed >= 1 ? Math.trunc(parsed) : 3,
                  }));
                }}
                disabled={controlsDisabled}
              />

              <div className={styles.toggleRow}>
                <div className={styles.toggleMeta}>
                  <strong>
                    {t('ai_providers.groups_reserve_backup_label', {
                      defaultValue: '动态预留备组尝试位',
                    })}
                  </strong>
                  <span>
                    {t('ai_providers.groups_reserve_backup_hint', {
                      defaultValue: '存在健康不重叠备组时保留最后 1 次尝试',
                    })}
                  </span>
                </div>
                <ToggleSwitch
                  size="sm"
                  checked={routing['reserve-backup-attempt'] !== false}
                  onChange={(checked) =>
                    setRouting((prev) => ({ ...prev, 'reserve-backup-attempt': checked }))
                  }
                  disabled={controlsDisabled}
                />
              </div>
            </div>

            <div className={styles.toggleRow}>
              <div className={styles.toggleMeta}>
                <strong>
                  {t('ai_providers.groups_allow_prefix_label', {
                    defaultValue: '允许请求显式分组前缀',
                  })}
                </strong>
                <span>
                  {t('ai_providers.groups_allow_prefix_hint', {
                    defaultValue: '支持 @group/<id>/<model> 与 group:<id>/<model> 单次剥离路由',
                  })}
                </span>
              </div>
              <ToggleSwitch
                size="sm"
                checked={routing['allow-group-prefix'] !== false}
                onChange={(checked) =>
                  setRouting((prev) => ({ ...prev, 'allow-group-prefix': checked }))
                }
                disabled={controlsDisabled}
              />
            </div>
          </section>

          {/* 提供商分组列表 CRUD */}
          <section className={styles.sectionCard}>
            <div className={styles.sectionHeader}>
              <h4 className={styles.sectionTitle}>
                {t('ai_providers.groups_list_title', {
                  count: groups.length,
                  defaultValue: `供应商分组 (${groups.length})`,
                })}
              </h4>
              <Button
                type="button"
                variant="secondary"
                size="xs"
                onClick={handleAddGroup}
                disabled={controlsDisabled}
                data-testid="groups-add-btn"
              >
                <IconPlus size={13} />
                {t('ai_providers.groups_add_button', { defaultValue: '新建分组' })}
              </Button>
            </div>

            {groups.length === 0 ? (
              <p className={styles.emptyHint}>
                {t('ai_providers.groups_empty_hint', {
                  defaultValue: '尚未配置供应商分组；点击右上角新建主力/备用组并编排成员与故障回退链。',
                })}
              </p>
            ) : (
              groups.map((group, groupIdx) => {
                const members = group.members ?? [];
                const fallbacks = group['fallback-groups'] ?? [];
                const fallbackCandidates = groups
                  .filter((other) => other.id && other.id !== group.id && !fallbacks.includes(other.id))
                  .map((other) => ({
                    value: other.id,
                    label: other.name ? `${other.name} (${other.id})` : other.id,
                  }));

                const memberTargetOptions = targets.map((item) => ({
                  value: `${item.target_kind}:${item.target_id}`,
                  label: `[${item.target_kind}] ${item.display_name || item.target_id}${
                    item.disabled ? ' (disabled)' : ''
                  }`,
                }));

                return (
                  <div
                    key={`${groupIdx}-${group.id}`}
                    className={styles.groupCard}
                    data-testid={`group-card-${group.id}`}
                  >
                    <div className={styles.groupCardHeader}>
                      <span className={styles.groupCardTitle}>
                        {group.name || group.id || `#${groupIdx + 1}`}
                      </span>
                      <div className={styles.memberControls}>
                        <ToggleSwitch
                          size="sm"
                          checked={group.enabled}
                          onChange={(enabled) =>
                            updateGroup(groupIdx, (cur) => ({ ...cur, enabled }))
                          }
                          disabled={controlsDisabled}
                          ariaLabel={t('ai_providers.groups_enable_toggle_aria', {
                            name: group.id,
                            defaultValue: `启用分组 ${group.id}`,
                          })}
                        />
                        <Button
                          type="button"
                          variant="ghost"
                          size="xs"
                          onClick={() => removeGroup(groupIdx)}
                          disabled={controlsDisabled}
                          aria-label={t('common.delete')}
                        >
                          <IconTrash2 size={13} />
                        </Button>
                      </div>
                    </div>

                    <div className={styles.gridThree}>
                      <Input
                        label={t('ai_providers.groups_id_label', { defaultValue: '分组 ID' })}
                        value={group.id}
                        onChange={(e) =>
                          updateGroup(groupIdx, (cur) => ({ ...cur, id: e.target.value.trim() }))
                        }
                        disabled={controlsDisabled}
                      />
                      <Input
                        label={t('ai_providers.groups_name_label', { defaultValue: '显示名称' })}
                        value={group.name ?? ''}
                        onChange={(e) =>
                          updateGroup(groupIdx, (cur) => ({ ...cur, name: e.target.value }))
                        }
                        disabled={controlsDisabled}
                      />
                      <div className="form-group">
                        <label>{t('ai_providers.groups_strategy_label', { defaultValue: '组内调度策略' })}</label>
                        <Select
                          value={group.strategy ?? 'round-robin'}
                          options={[
                            { value: 'round-robin', label: 'Round-Robin (RR)' },
                            { value: 'weighted-round-robin', label: 'Weighted Round-Robin (WRR)' },
                            { value: 'fill-first', label: 'Fill-First' },
                          ]}
                          onChange={(value) =>
                            updateGroup(groupIdx, (cur) => ({
                              ...cur,
                              strategy: value as ProviderGroupStrategy,
                            }))
                          }
                          disabled={controlsDisabled}
                          ariaLabel={t('ai_providers.groups_strategy_label', {
                            defaultValue: '组内调度策略',
                          })}
                        />
                      </div>
                    </div>

                    {/* 组成员与权重 */}
                    <div className={styles.subBlock}>
                      <div className={styles.subBlockHeader}>
                        <h5 className={styles.subBlockTitle}>
                          {t('ai_providers.groups_members_title', {
                            count: members.length,
                            defaultValue: `组成员与权重 (${members.length})`,
                          })}
                        </h5>
                      </div>

                      {members.map((member, mIdx) => {
                        const targetInfo = targetById.get(member.id);
                        return (
                          <div key={`${member.kind}:${member.id}`} className={styles.memberRow}>
                            <div className={styles.memberIdentity}>
                              <span className={styles.memberKindBadge}>{member.kind}</span>
                              <span className={styles.memberName}>
                                {targetInfo?.display_name
                                  ? `${targetInfo.display_name} (${member.id})`
                                  : member.id}
                              </span>
                            </div>
                            <div className={styles.memberControls}>
                              <input
                                type="number"
                                min={1}
                                max={1000}
                                className={`input ${styles.weightInput}`}
                                value={member.weight ?? 1}
                                onChange={(e) => {
                                  const w = Math.max(1, Math.trunc(Number(e.target.value) || 1));
                                  updateGroup(groupIdx, (cur) => ({
                                    ...cur,
                                    members: (cur.members ?? []).map((m, idx) =>
                                      idx === mIdx ? { ...m, weight: w } : m
                                    ),
                                  }));
                                }}
                                disabled={controlsDisabled}
                                aria-label={`${member.id} weight`}
                              />
                              <Button
                                type="button"
                                variant="ghost"
                                size="xs"
                                onClick={() =>
                                  updateGroup(groupIdx, (cur) => ({
                                    ...cur,
                                    members: (cur.members ?? []).filter((_, idx) => idx !== mIdx),
                                  }))
                                }
                                disabled={controlsDisabled}
                                aria-label={t('common.delete')}
                              >
                                <IconTrash2 size={13} />
                              </Button>
                            </div>
                          </div>
                        );
                      })}

                      {memberTargetOptions.length > 0 && (
                        <div className={styles.addControlRow}>
                          <div className={styles.addSelectWrap}>
                            <Select
                              value={pendingMemberByGroup[group.id] ?? ''}
                              options={[
                                {
                                  value: '',
                                  label: t('ai_providers.groups_select_member_placeholder', {
                                    defaultValue: '选择提供商 / Key / OAuth 池加入分组...',
                                  }),
                                },
                                ...memberTargetOptions,
                              ]}
                              onChange={(val) =>
                                setPendingMemberByGroup((prev) => ({ ...prev, [group.id]: val }))
                              }
                              disabled={controlsDisabled}
                              ariaLabel={t('ai_providers.groups_select_member_placeholder', {
                                defaultValue: '选择成员',
                              })}
                            />
                          </div>
                          <Button
                            type="button"
                            variant="secondary"
                            size="xs"
                            onClick={() => handleAddMember(groupIdx)}
                            disabled={controlsDisabled || !pendingMemberByGroup[group.id]}
                          >
                            <IconPlus size={13} />
                            {t('ai_providers.groups_add_member_btn', { defaultValue: '加入成员' })}
                          </Button>
                        </div>
                      )}
                    </div>

                    {/* Fallback Groups 排序 */}
                    <div className={styles.subBlock}>
                      <div className={styles.subBlockHeader}>
                        <h5 className={styles.subBlockTitle}>
                          {t('ai_providers.groups_fallbacks_title', {
                            defaultValue: '故障备选组顺序 (fallback-groups)',
                          })}
                        </h5>
                      </div>

                      {fallbacks.map((fbId, fbIdx) => (
                        <div key={fbId} className={styles.fallbackRow}>
                          <div className={styles.memberIdentity}>
                            <span className={styles.fallbackIndex}>#{fbIdx + 1}</span>
                            <span className={styles.memberName}>{fbId}</span>
                          </div>
                          <div className={styles.memberControls}>
                            <Button
                              type="button"
                              variant="ghost"
                              size="xs"
                              onClick={() => handleMoveFallback(groupIdx, fbIdx, -1)}
                              disabled={controlsDisabled || fbIdx === 0}
                              aria-label={t('ai_providers.groups_move_up', { defaultValue: '上移' })}
                            >
                              <IconChevronUp size={13} />
                            </Button>
                            <Button
                              type="button"
                              variant="ghost"
                              size="xs"
                              onClick={() => handleMoveFallback(groupIdx, fbIdx, 1)}
                              disabled={controlsDisabled || fbIdx === fallbacks.length - 1}
                              aria-label={t('ai_providers.groups_move_down', { defaultValue: '下移' })}
                            >
                              <IconChevronDown size={13} />
                            </Button>
                            <Button
                              type="button"
                              variant="ghost"
                              size="xs"
                              onClick={() =>
                                updateGroup(groupIdx, (cur) => ({
                                  ...cur,
                                  'fallback-groups': (cur['fallback-groups'] ?? []).filter(
                                    (id) => id !== fbId
                                  ),
                                }))
                              }
                              disabled={controlsDisabled}
                              aria-label={t('common.delete')}
                            >
                              <IconTrash2 size={13} />
                            </Button>
                          </div>
                        </div>
                      ))}

                      {fallbackCandidates.length > 0 && (
                        <div className={styles.addControlRow}>
                          <div className={styles.addSelectWrap}>
                            <Select
                              value={pendingFallbackByGroup[group.id] ?? ''}
                              options={[
                                {
                                  value: '',
                                  label: t('ai_providers.groups_select_fallback_placeholder', {
                                    defaultValue: '追加备选分组...',
                                  }),
                                },
                                ...fallbackCandidates,
                              ]}
                              onChange={(val) =>
                                setPendingFallbackByGroup((prev) => ({ ...prev, [group.id]: val }))
                              }
                              disabled={controlsDisabled}
                              ariaLabel={t('ai_providers.groups_select_fallback_placeholder', {
                                defaultValue: '追加备选分组',
                              })}
                            />
                          </div>
                          <Button
                            type="button"
                            variant="secondary"
                            size="xs"
                            onClick={() => {
                              const nextFb = pendingFallbackByGroup[group.id];
                              if (!nextFb) return;
                              updateGroup(groupIdx, (cur) => ({
                                ...cur,
                                'fallback-groups': [...(cur['fallback-groups'] ?? []), nextFb],
                              }));
                              setPendingFallbackByGroup((prev) => ({ ...prev, [group.id]: '' }));
                            }}
                            disabled={controlsDisabled || !pendingFallbackByGroup[group.id]}
                          >
                            <IconPlus size={13} />
                            {t('ai_providers.groups_add_fallback_btn', { defaultValue: '添加备组' })}
                          </Button>
                        </div>
                      )}
                    </div>
                  </div>
                );
              })
            )}
          </section>

          {/* 模型规则与客户端 ACL 绑定 */}
          <section className={styles.sectionCard}>
            <div className={styles.sectionHeader}>
              <h4 className={styles.sectionTitle}>
                {t('ai_providers.groups_model_rules_title', { defaultValue: '模型路由规则 (model-rules)' })}
              </h4>
              <Button
                type="button"
                variant="secondary"
                size="xs"
                onClick={() =>
                  setRouting((prev) => ({
                    ...prev,
                    'model-rules': [
                      ...(prev['model-rules'] ?? []),
                      { match: '', group: groups[0]?.id ?? '' },
                    ],
                  }))
                }
                disabled={controlsDisabled}
              >
                <IconPlus size={13} />
                {t('ai_providers.groups_add_rule_btn', { defaultValue: '添加规则' })}
              </Button>
            </div>

            {modelRules.length === 0 ? (
              <p className={styles.emptyHint}>
                {t('ai_providers.groups_model_rules_empty', {
                  defaultValue: '按模型通配规则自动命中目标分组（如 deepseek-* -> coding-primary）。',
                })}
              </p>
            ) : (
              modelRules.map((rule, rIdx) => (
                <div key={rIdx} className={styles.ruleGrid}>
                  <Input
                    placeholder="deepseek-*"
                    value={rule.match}
                    onChange={(e) =>
                      setRouting((prev) => ({
                        ...prev,
                        'model-rules': (prev['model-rules'] ?? []).map((item, idx) =>
                          idx === rIdx ? { ...item, match: e.target.value } : item
                        ),
                      }))
                    }
                    disabled={controlsDisabled}
                  />
                  <Select
                    value={rule.group}
                    options={groupIdOptions}
                    onChange={(value) =>
                      setRouting((prev) => ({
                        ...prev,
                        'model-rules': (prev['model-rules'] ?? []).map((item, idx) =>
                          idx === rIdx ? { ...item, group: value } : item
                        ),
                      }))
                    }
                    disabled={controlsDisabled}
                    ariaLabel={`model-rule-group-${rIdx}`}
                  />
                  <Button
                    type="button"
                    variant="ghost"
                    size="xs"
                    onClick={() =>
                      setRouting((prev) => ({
                        ...prev,
                        'model-rules': (prev['model-rules'] ?? []).filter((_, idx) => idx !== rIdx),
                      }))
                    }
                    disabled={controlsDisabled}
                    aria-label={t('common.delete')}
                  >
                    <IconTrash2 size={13} />
                  </Button>
                </div>
              ))
            )}

            <div className={styles.subBlock}>
              <div className={styles.subBlockHeader}>
                <h5 className={styles.subBlockTitle}>
                  {t('ai_providers.groups_client_bindings_title', {
                    defaultValue: '客户端专属组与 ACL 绑定 (client-key-bindings)',
                  })}
                </h5>
                <Button
                  type="button"
                  variant="secondary"
                  size="xs"
                  onClick={() =>
                    setRouting((prev) => ({
                      ...prev,
                      'client-key-bindings': [
                        ...(prev['client-key-bindings'] ?? []),
                        {
                          'client-id': '',
                          group: groups[0]?.id ?? '',
                          'allowed-groups': groups[0]?.id ? [groups[0].id] : [],
                        },
                      ],
                    }))
                  }
                  disabled={controlsDisabled}
                >
                  <IconPlus size={13} />
                  {t('ai_providers.groups_add_binding_btn', { defaultValue: '添加绑定' })}
                </Button>
              </div>

              {clientBindings.map((binding, bIdx) => (
                <div key={bIdx} className={styles.clientRuleGrid}>
                  <Input
                    placeholder="client-id"
                    value={binding['client-id']}
                    onChange={(e) =>
                      setRouting((prev) => ({
                        ...prev,
                        'client-key-bindings': (prev['client-key-bindings'] ?? []).map((item, idx) =>
                          idx === bIdx ? { ...item, 'client-id': e.target.value } : item
                        ),
                      }))
                    }
                    disabled={controlsDisabled}
                  />
                  <Select
                    value={binding.group}
                    options={groupIdOptions}
                    onChange={(value) =>
                      setRouting((prev) => ({
                        ...prev,
                        'client-key-bindings': (prev['client-key-bindings'] ?? []).map((item, idx) =>
                          idx === bIdx ? { ...item, group: value } : item
                        ),
                      }))
                    }
                    disabled={controlsDisabled}
                    ariaLabel={`client-binding-group-${bIdx}`}
                  />
                  <Input
                    placeholder="allowed-groups (a, b)"
                    value={(binding['allowed-groups'] ?? []).join(', ')}
                    onChange={(e) => {
                      const allowed = e.target.value
                        .split(',')
                        .map((item) => item.trim())
                        .filter(Boolean);
                      setRouting((prev) => ({
                        ...prev,
                        'client-key-bindings': (prev['client-key-bindings'] ?? []).map((item, idx) =>
                          idx === bIdx ? { ...item, 'allowed-groups': allowed } : item
                        ),
                      }));
                    }}
                    disabled={controlsDisabled}
                  />
                  <Button
                    type="button"
                    variant="ghost"
                    size="xs"
                    onClick={() =>
                      setRouting((prev) => ({
                        ...prev,
                        'client-key-bindings': (prev['client-key-bindings'] ?? []).filter(
                          (_, idx) => idx !== bIdx
                        ),
                      }))
                    }
                    disabled={controlsDisabled}
                    aria-label={t('common.delete')}
                  >
                    <IconTrash2 size={13} />
                  </Button>
                </div>
              ))}
            </div>
          </section>

          {/* 路由影响预览区 */}
          <section className={styles.sectionCard}>
            <div className={styles.sectionHeader}>
              <h4 className={styles.sectionTitle}>
                {t('ai_providers.groups_preview_section_title', { defaultValue: '路由解析模拟与校验' })}
              </h4>
            </div>
            <div className={styles.gridTwo}>
              <Input
                label={t('ai_providers.groups_sample_model_label', { defaultValue: '示例模型（可选）' })}
                placeholder="deepseek-chat"
                value={sampleModel}
                onChange={(e) => setSampleModel(e.target.value)}
                disabled={loading}
              />
              <Input
                label={t('ai_providers.groups_sample_client_label', { defaultValue: '示例客户端 ID（可选）' })}
                placeholder="c_cursor_workstation"
                value={sampleClientId}
                onChange={(e) => setSampleClientId(e.target.value)}
                disabled={loading}
              />
            </div>

            {previewResult && (
              <div className={styles.previewBox} data-testid="groups-preview-result">
                {previewResult.errors.length > 0 && (
                  <div className={styles.noticeDanger}>
                    <strong>{t('ai_providers.groups_preview_errors', { defaultValue: '校验错误' })}</strong>
                    <ul className={styles.previewList}>
                      {previewResult.errors.map((err, i) => (
                        <li key={i}>{err}</li>
                      ))}
                    </ul>
                  </div>
                )}
                {previewResult.warnings.length > 0 && (
                  <div className={styles.noticeWarn}>
                    <strong>{t('ai_providers.groups_preview_warnings', { defaultValue: '影响告警' })}</strong>
                    <ul className={styles.previewList}>
                      {previewResult.warnings.map((warn, i) => (
                        <li key={i}>{warn}</li>
                      ))}
                    </ul>
                  </div>
                )}
                {(previewResult.resolved_chain?.length ?? 0) > 0 && (
                  <div className={styles.chainPills}>
                    <span className={styles.subBlockTitle}>
                      {t('ai_providers.groups_resolved_chain_label', { defaultValue: '解析分组链：' })}
                    </span>
                    {previewResult.resolved_chain?.map((gId) => (
                      <span key={gId} className={styles.chainPill}>
                        {gId}
                      </span>
                    ))}
                  </div>
                )}
              </div>
            )}
          </section>
        </div>
      </Drawer>

      {/* 高危切换（如 default -> deny）影响范围确认框，携带 preview_id 提交，无需重输 Admin Key */}
      <Modal
        open={riskModalOpen}
        onClose={() => {
          if (!saving) setRiskModalOpen(false);
        }}
        title={t('ai_providers.groups_high_risk_confirm_title', {
          defaultValue: '高危路由变更影响范围确认',
        })}
        width={520}
        footer={
          <>
            <Button
              type="button"
              variant="secondary"
              size="sm"
              onClick={() => setRiskModalOpen(false)}
              disabled={saving}
            >
              {t('common.cancel')}
            </Button>
            <Button
              type="button"
              variant="danger"
              size="sm"
              loading={saving}
              disabled={!riskPreview?.valid || (riskPreview?.errors?.length ?? 0) > 0}
              onClick={() => void commitPolicySave(riskPreview?.preview_id)}
              data-testid="groups-high-risk-confirm-btn"
            >
              {t('ai_providers.groups_high_risk_confirm_action', {
                defaultValue: '确认并应用分组策略',
              })}
            </Button>
          </>
        }
      >
        <div className={styles.drawerContent} data-testid="groups-high-risk-modal">
          <p className={styles.emptyHint}>
            {t('ai_providers.groups_high_risk_desc', {
              defaultValue:
                '检测到高危隔离或默认路由变更（如切换至 unbound-policy: deny）。请核对以下影响范围后确认提交（携带短期 preview_id，无需重输管理密钥）。',
            })}
          </p>

          {(riskPreview?.errors?.length ?? 0) > 0 && (
            <div className={styles.noticeDanger} role="alert">
              <strong>{t('ai_providers.groups_preview_errors', { defaultValue: '校验错误' })}</strong>
              <ul className={styles.previewList}>
                {riskPreview?.errors.map((err, i) => (
                  <li key={i}>{err}</li>
                ))}
              </ul>
            </div>
          )}

          {(riskPreview?.warnings?.length ?? 0) > 0 && (
            <div className={styles.noticeWarn}>
              <strong>{t('ai_providers.groups_preview_warnings', { defaultValue: '影响告警' })}</strong>
              <ul className={styles.previewList}>
                {riskPreview?.warnings.map((warn, i) => (
                  <li key={i}>{warn}</li>
                ))}
              </ul>
            </div>
          )}

          {(riskPreview?.affected_clients?.length ?? 0) > 0 && (
            <div className={styles.previewBox}>
              <strong className={styles.subBlockTitle}>
                {t('ai_providers.groups_affected_clients_label', {
                  count: riskPreview?.affected_clients?.length ?? 0,
                  defaultValue: `受影响客户端 (${riskPreview?.affected_clients?.length ?? 0})`,
                })}
              </strong>
              <div className={styles.chainPills}>
                {riskPreview?.affected_clients?.map((clientId) => (
                  <span key={clientId} className={styles.chainPill}>
                    {clientId}
                  </span>
                ))}
              </div>
            </div>
          )}
        </div>
      </Modal>
    </>
  );
}
