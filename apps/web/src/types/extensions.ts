/**
 * Wave 1+ CPAMP / CLIProxyAPI 扩展契约类型定义
 * 与 CLIProxyAPI /v8/management/extensions/* 及 CPAMP /api/v2/extensions/* 保持一致
 */

export type ExtensionCapabilityKey =
  | 'group_routing_v1'
  | 'runtime_lease_v1'
  | 'quota_read_v1'
  | 'diagnostic_run_v1'
  | 'key_headers_v1';

export type ExtensionReadStatus = 'ok' | 'trial_hold_uninitialized' | 'unsupported';

export interface OAuthChannelCapability {
  login: string;
  import: string;
  refresh: string;
  models: string;
  inference: string;
  streaming: string;
  quota: string;
  groupable: string;
  region?: string;
  evidence_source?: string;
}

export interface ExtensionCapabilitiesResponse {
  status?: ExtensionReadStatus;
  mode?: 'managed' | 'external' | 'unknown';
  supported: boolean;
  writable: boolean;
  read_only_reason?: string;
  server_id?: string;
  identity_persisted?: boolean;
  boot_id?: string;
  contract_version?: string;
  applied_rev?: number;
  capabilities: ExtensionCapabilityKey[];
  oauth_channels?: Record<string, OAuthChannelCapability>;
}

export type QuotaMetricKind = 'balance' | 'credits' | 'window' | 'tokens' | 'cost';

export type QuotaPoolKind = 'primary' | 'addon' | 'bonus' | 'paid' | 'shared' | 'key';

export type ProviderQuotaSource =
  | 'auto'
  | 'disabled'
  | 'deepseek'
  | 'siliconflow'
  | 'moonshot'
  | 'openrouter'
  | 'openrouter-account'
  | 'opencode'
  | 'opencode-allowance'
  | 'commandcode'
  | 'fireworks'
  | 'opendesign'
  | 'newapi-token'
  | 'newapi-user'
  | 'zhipu'
  | 'subscription';

export interface QuotaMetricItem {
  key: string;
  label?: string;
  kind: QuotaMetricKind;
  pool?: QuotaPoolKind | string;
  currency?: string;
  unit?: string;
  period?: string;
  total?: string | null;
  used?: string | null;
  remaining?: string | null;
  used_percent?: number | null;
  unlimited?: boolean;
  reset_at_ms?: number | null;
  reset_after_seconds?: number | null;
  expires_at_ms?: number | null;
  model_scope?: string;
  status: string;
  note?: string;
}

export interface ProviderQuotaKeyBreakdown {
  target_id: string;
  label: string;
  auth_index?: string;
  status: string;
  stale?: boolean;
  metrics: QuotaMetricItem[];
}

export interface ProviderQuotaSnapshot {
  target_kind: 'provider' | 'key' | 'oauth_pool' | 'auth';
  target_id: string;
  binding_rev?: string;
  source: ProviderQuotaSource | string;
  status: 'ok' | 'stale' | 'error' | 'unconfigured' | 'unsupported' | 'trial_hold_uninitialized';
  stale: boolean;
  can_sum_keys?: boolean;
  checked_at_ms?: number;
  last_success_at_ms?: number;
  next_refresh_at_ms?: number;
  error_code?: string;
  error_message?: string;
  note?: string;
  compact_summary?: string;
  lease_badge?: {
    action: 'cooldown' | 'deprioritize';
    source: string;
    reason: string;
    expires_at_ms?: number;
    suppressed?: boolean;
    suppressed_reason?: string;
  } | null;
  metrics: QuotaMetricItem[];
  key_breakdowns?: ProviderQuotaKeyBreakdown[];
}

export interface ProviderQuotaConfig {
  target_kind: 'provider' | 'key' | 'oauth_pool' | 'auth';
  target_id: string;
  source: ProviderQuotaSource | string;
  scope_key?: string;
  enabled: boolean;
  poll_interval_sec: number;
  auto_action: 'none' | 'cooldown' | 'deprioritize';
  threshold?: {
    min_remaining?: string;
    max_used_percent?: number;
    recovery_remaining?: string;
    recovery_used_percent?: number;
    consecutive_samples?: number;
  };
  has_secret?: boolean;
  secret_updated_at_ms?: number;
  custom_endpoint?: string;
  account_id?: string;
  workspace_id?: string;
  extra_config?: Record<string, unknown>;
}

export interface ProviderQuotaQueryRequest {
  targets: Array<{
    target_kind: 'provider' | 'key' | 'oauth_pool' | 'auth';
    target_id: string;
  }>;
}

export interface ProviderQuotaQueryResponse {
  status: ExtensionReadStatus;
  server_id?: string;
  items: ProviderQuotaSnapshot[];
}

export type ProviderGroupStrategy = 'round-robin' | 'weighted-round-robin' | 'fill-first';

export type GroupMemberKind = 'provider' | 'key' | 'oauth_pool' | 'auth';

export type UnboundGroupPolicy = 'default' | 'deny';

export interface ProviderGroupMember {
  kind: GroupMemberKind;
  id: string;
  weight?: number;
  enabled?: boolean;
}

export interface ProviderGroupConfig {
  id: string;
  name?: string;
  enabled: boolean;
  strategy?: ProviderGroupStrategy;
  'fallback-groups'?: string[];
  members?: ProviderGroupMember[];
}

export interface GroupModelRule {
  match: string;
  group: string;
}

export interface ClientKeyBinding {
  'client-id': string;
  group: string;
  'allowed-groups'?: string[];
}

export interface GroupRoutingConfig {
  enabled: boolean;
  'max-attempts'?: number;
  'reserve-backup-attempt'?: boolean;
  'allow-group-prefix'?: boolean;
  'default-group'?: string;
  'unbound-policy'?: UnboundGroupPolicy;
  'model-rules'?: GroupModelRule[];
  'client-key-bindings'?: ClientKeyBinding[];
}

export interface ProviderBindingUpsert {
  kind: GroupMemberKind;
  static_id: string;
  name?: string;
  auth_index?: string;
}

export interface GroupPolicyResponse {
  status?: ExtensionReadStatus;
  server_id: string;
  boot_id?: string;
  applied_rev: number;
  etag: string;
  'provider-groups': ProviderGroupConfig[];
  'group-routing': GroupRoutingConfig;
}

export interface GroupPolicySaveRequest {
  etag: string;
  expected_applied_rev?: number;
  preview_id?: string;
  'provider-groups': ProviderGroupConfig[];
  'group-routing': GroupRoutingConfig;
  provider_bindings?: ProviderBindingUpsert[];
}

export interface TargetModelCapability {
  name: string;
  alias?: string;
  input_modalities?: string[];
  output_modalities?: string[];
}

export interface RoutingTargetItem {
  target_id: string;
  target_kind: GroupMemberKind;
  provider: string;
  display_name: string;
  static_id?: string;
  auth_index?: string;
  parent_target_id?: string;
  region?: string;
  binding_rev: string;
  disabled: boolean;
  available: boolean;
  models?: TargetModelCapability[];
}

export interface RoutingTargetsResponse {
  status?: ExtensionReadStatus;
  server_id: string;
  boot_id?: string;
  applied_rev: number;
  targets: RoutingTargetItem[];
}

export interface RoutingPreviewRequest {
  'provider-groups': ProviderGroupConfig[];
  'group-routing': GroupRoutingConfig;
  sample_model?: string;
  sample_client_id?: string;
}

export interface RoutingPreviewResponse {
  preview_id: string;
  valid: boolean;
  warnings: string[];
  errors: string[];
  affected_clients?: string[];
  resolved_chain?: string[];
}

export interface RuntimeOverrideSlot {
  slot_id: string;
  server_id: string;
  boot_id: string;
  target_kind: GroupMemberKind;
  target_id: string;
  binding_rev: string;
  model_scope: string;
  source: string;
  reason: string;
  constraint_id: string;
  action: 'cooldown' | 'deprioritize';
  writer_epoch: number;
  revision: number;
  ttl_seconds: number;
  remaining_seconds: number;
  policy_deadline_ms?: number;
  active: boolean;
  suppressed?: boolean;
  suppressed_reason?: string;
  updated_at_ms: number;
  expires_at_ms?: number;
}
