/**
 * Wave 1+ CPAMP / CLIProxyAPI 扩展契约类型定义
 * 与 CLIProxyAPI /v8/management/extensions/* 及 CPAMP /api/v2/extensions/* 保持一致
 */

export type ExtensionCapabilityKey =
  | 'group_routing_v1'
  | 'group_binding_guard_v1'
  | 'runtime_lease_v1'
  | 'lease_guard_v1'
  | 'quota_read_v1'
  | 'diagnostic_run_v1'
  | 'diagnostic_binding_v1'
  | 'key_headers_v1'
  | 'oauth_extensions_v1'
  | 'excluded_models_override_v1'
  | 'subscription_session_headers_v1';

export type WireUint64 = number | string;

export type ExtensionReadStatus = 'ok' | 'trial_hold_uninitialized' | 'unsupported';

export type OAuthCapabilityDimension =
  | 'login'
  | 'import'
  | 'refresh'
  | 'models'
  | 'inference'
  | 'streaming'
  | 'quota'
  | 'groupable';

export type OAuthCapabilityStatus = 'verified' | 'unverified' | 'unsupported';

export type SubscriptionChannelId =
  | 'qoder-cn'
  | 'qoder-global'
  | 'qwencode'
  | 'glm-coding'
  | 'workbuddy-cn'
  | 'workbuddy-global'
  | 'codebuddy-cn'
  | 'trae-cn';

export const SUBSCRIPTION_CHANNEL_IDS: readonly SubscriptionChannelId[] = [
  'qoder-cn',
  'qoder-global',
  'qwencode',
  'glm-coding',
  'workbuddy-cn',
  'workbuddy-global',
  'codebuddy-cn',
  'trae-cn',
] as const;

export const OAUTH_CAPABILITY_DIMENSIONS: readonly OAuthCapabilityDimension[] = [
  'login',
  'import',
  'refresh',
  'models',
  'inference',
  'streaming',
  'quota',
  'groupable',
] as const;

export interface OAuthChannelCapability {
  login: OAuthCapabilityStatus | string;
  import: OAuthCapabilityStatus | string;
  refresh: OAuthCapabilityStatus | string;
  models: OAuthCapabilityStatus | string;
  inference: OAuthCapabilityStatus | string;
  streaming: OAuthCapabilityStatus | string;
  quota: OAuthCapabilityStatus | string;
  groupable: OAuthCapabilityStatus | string;
  region?: 'cn' | 'global' | string;
  display_name?: string;
  flows?: Array<'browser' | 'device' | 'client_credentials' | string>;
  import_modes?: Array<'pat' | 'api_key' | 'cli_json' | 'token_json' | 'client_credentials' | string>;
  requires_enterprise_host?: boolean;
  notes?: string;
  evidence_source?: string;
}

export type ExtensionWriteMode = 'observe' | 'guarded';

export type ExtensionAllowedAction =
  | 'quota_auto'
  | 'probe_auto'
  | 'auto_recover'
  | 'group_write'
  | 'controlled_disable'
  | 'oauth_write'
  | 'reconcile';

export interface ExtensionCapabilitiesResponse {
  status?: ExtensionReadStatus;
  mode?: 'managed' | 'external' | 'unknown';
  write_mode?: ExtensionWriteMode;
  supported: boolean;
  writable: boolean;
  read_only_reason?: string;
  read_only_reasons?: string[];
  server_id?: string;
  identity_persisted?: boolean;
  boot_id?: string;
  connection_epoch?: number;
  connection_epoch_str?: string;
  contract_version?: string;
  applied_rev?: number;
  applied_rev_str?: string;
  capabilities: ExtensionCapabilityKey[];
  allowed_actions?: Array<ExtensionAllowedAction | string>;
  last_confirmed_at_ms?: number;
  pending_reconcile_count?: number;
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
  scope_key?: string;
  status:
    | 'ok'
    | 'stale'
    | 'error'
    | 'unconfigured'
    | 'unsupported'
    | 'trial_hold_uninitialized'
    | 'binding_unverified';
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
    status?: 'active' | 'suppressed' | 'binding_mismatch' | 'revoked' | 'expired' | 'unverified' | string;
    binding_matched?: boolean | null;
    current_binding_rev?: string | null;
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
  connection_epoch?: number;
  connection_epoch_str?: string;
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
  expected_binding_rev?: string;
  name?: string;
  auth_index?: string;
}

export interface GroupPolicyResponse {
  status?: ExtensionReadStatus;
  server_id: string;
  boot_id?: string;
  connection_epoch?: number;
  connection_epoch_str?: string;
  applied_rev: number;
  applied_rev_str?: string;
  etag: string;
  'provider-groups': ProviderGroupConfig[];
  'group-routing': GroupRoutingConfig;
}

export interface GroupPolicySaveRequest {
  etag: string;
  expected_applied_rev?: WireUint64;
  expected_server_id?: string;
  expected_boot_id?: string;
  expected_connection_epoch?: WireUint64;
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
  connection_epoch?: number;
  connection_epoch_str?: string;
  applied_rev: number;
  applied_rev_str?: string;
  targets: RoutingTargetItem[];
}

export interface RoutingPreviewMemberDiffItem {
  kind: GroupMemberKind | string;
  id: string;
  binding_rev?: string;
}

export interface RoutingPreviewMemberDiff {
  group_id: string;
  added?: RoutingPreviewMemberDiffItem[];
  removed?: RoutingPreviewMemberDiffItem[];
}

export interface RoutingPreviewResolvedBinding {
  kind: GroupMemberKind | string;
  static_id: string;
  target_id: string;
  binding_rev: string;
  auth_index?: string;
  name?: string;
}

export interface RoutingPreviewRequest {
  'provider-groups': ProviderGroupConfig[];
  'group-routing': GroupRoutingConfig;
  provider_bindings?: ProviderBindingUpsert[];
  etag?: string;
  expected_applied_rev?: WireUint64;
  expected_server_id?: string;
  expected_boot_id?: string;
  expected_connection_epoch?: WireUint64;
  sample_model?: string;
  sample_client_id?: string;
}

export interface RoutingPreviewResponse {
  status?: ExtensionReadStatus;
  preview_id: string;
  valid: boolean;
  preview_required?: boolean;
  warnings: string[];
  errors: string[];
  affected_clients?: string[];
  resolved_chain?: string[];
  server_id?: string;
  boot_id?: string;
  connection_epoch?: number;
  connection_epoch_str?: string;
  applied_rev?: number;
  applied_rev_str?: string;
  etag?: string;
  member_diff?: RoutingPreviewMemberDiff[];
  resolved_bindings?: RoutingPreviewResolvedBinding[];
}

export type RuntimeOverrideSlotStatus =
  | 'active'
  | 'suppressed'
  | 'binding_mismatch'
  | 'revoked'
  | 'expired'
  | 'unverified';

export interface RuntimeOverrideSlot {
  slot_id: string;
  operation_id?: string;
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
  revoked_from_revision?: number;
  ttl_seconds: number;
  remaining_seconds: number;
  policy_deadline_ms?: number;
  active: boolean;
  suppressed?: boolean;
  suppressed_reason?: string;
  status?: RuntimeOverrideSlotStatus | string;
  binding_matched?: boolean | null;
  current_binding_rev?: string | null;
  updated_at_ms: number;
  expires_at_ms?: number;
}

// =============================================================================
// Wave 2: Codex Plus 5h 智能激活与 GPT 降智主被动检测契约类型
// =============================================================================

export type CodexScheduleMode = 'time_points' | 'interval' | 'cron' | 'reset_follow';

export type CodexAccountPolicyMode = 'inherit' | 'custom' | 'disabled';

export type CodexWindowState =
  | 'active_in_progress'
  | 'active_confirmed_zero'
  | 'unactivated_ready'
  | 'unknown'
  | 'skipped';

export type CodexActivationStatus =
  | 'dispatching'
  | 'confirmed'
  | 'uncertain'
  | 'skipped'
  | 'yielded'
  | 'failed';

export type CodexProbeAction = 'alert_only' | 'deprioritize' | 'cooldown_switch';

export type CodexProbeVerdict =
  | 'normal'
  | 'suspected'
  | 'confirmed_degraded'
  | 'transport_or_auth_error'
  | 'unknown';

export type CodexAudioProbeStatus =
  | 'ok'
  | 'audio_degraded'
  | 'audio_unsupported'
  | 'skipped'
  | 'transport_or_auth_error';

export type CodexDegradationBadge =
  | 'normal'
  | 'suspected'
  | 'confirmed_degraded'
  | 'unknown';

export interface CodexScheduleConfig {
  timezone?: string;
  time_points?: string[];
  weekdays_only?: boolean;
  interval_minutes?: number;
  anchor_time?: string;
  cron_expression?: string;
  post_reset_delay_sec?: number;
}

export interface CodexQuietHoursConfig {
  enabled: boolean;
  start?: string;
  end?: string;
  timezone?: string;
}

export interface CodexActivationSettings {
  server_id?: string;
  emergency_stop: boolean;
  enabled: boolean;
  allowed_plan_types: string[];
  default_schedule_mode: CodexScheduleMode;
  default_schedule_config: CodexScheduleConfig;
  default_daily_budget: number;
  weekly_usage_ceiling_percent: number;
  quiet_hours: CodexQuietHoursConfig;
  model: string;
  reasoning_effort: string;
  post_reset_delay_sec: number;
  policy_rev?: number;
  updated_at_ms?: number;
}

export interface CodexActivationSettingsResponse {
  status: ExtensionReadStatus;
  settings: CodexActivationSettings;
}

export interface CodexAccountPolicy {
  server_id?: string;
  account_id: string;
  workspace_id?: string;
  auth_index?: string;
  display_name?: string;
  plan_type?: string;
  mode: CodexAccountPolicyMode;
  schedule_mode?: CodexScheduleMode | '';
  schedule_config?: CodexScheduleConfig;
  daily_budget?: number;
  weekly_usage_ceiling_percent?: number;
  quiet_hours?: CodexQuietHoursConfig;
  last_confirmed_reset_at_ms?: number;
  last_window_state?: CodexWindowState | '';
  last_checked_at_ms?: number;
  policy_rev?: number;
  updated_at_ms?: number;
}

export interface CodexAccountPoliciesResponse {
  status: ExtensionReadStatus;
  items: CodexAccountPolicy[];
}

export interface CodexActivationLog {
  log_id: string;
  server_id?: string;
  billing_domain: string;
  account_id: string;
  workspace_id?: string;
  window_scope: string;
  cycle_bucket?: string;
  run_id?: string;
  step_id?: string;
  trigger_source: string;
  schedule_mode?: CodexScheduleMode | string;
  window_state: CodexWindowState | string;
  status: CodexActivationStatus | string;
  skip_reason?: string;
  error_code?: string;
  error_message?: string;
  observed_used_percent?: number | null;
  observed_reset_at_ms?: number;
  confirmed_reset_at_ms?: number;
  weekly_used_percent?: number | null;
  latency_ms?: number;
  input_tokens?: number;
  output_tokens?: number;
  created_at_ms: number;
  updated_at_ms: number;
}

export interface CodexActivationLogsResponse {
  status: ExtensionReadStatus;
  items: CodexActivationLog[];
}

export interface CodexActivationSchedulePreviewRequest {
  schedule_mode: CodexScheduleMode;
  schedule_config: CodexScheduleConfig;
  quiet_hours?: CodexQuietHoursConfig;
  daily_budget?: number;
  allowed_plan_types?: string[];
  confirmed_reset_at_ms?: number;
  count?: number;
}

export interface CodexActivationSchedulePreviewResponse {
  preview_id: string;
  valid: boolean;
  errors?: string[];
  warnings?: string[];
  next_fire_times_ms: number[];
  next_fire_times_iso: string[];
  eligible_accounts: number;
  estimated_daily_calls: number;
  estimated_daily_tokens: number;
}

export interface CodexActivationTriggerRequest {
  account_ids?: string[];
  reconcile_only?: boolean;
  preview_id?: string;
}

export interface CodexActivationTriggerResponse {
  status: string;
  results: CodexActivationLog[];
}

export interface CodexProbePolicyConfig {
  server_id?: string;
  action: CodexProbeAction;
  auto_recheck_on_passive: boolean;
  scheduled_enabled: boolean;
  scheduled_interval_min: number;
  hourly_budget_per_target: number;
  default_model: string;
  audio_capable_models?: string[];
  lease_duration_sec: number;
  policy_rev?: number;
  updated_at_ms?: number;
}

export interface CodexProbePolicyResponse {
  status: ExtensionReadStatus;
  policy: CodexProbePolicyConfig;
}

export interface CodexProbeTargetSpec {
  target_kind: 'auth' | 'provider' | 'key';
  target_id: string;
  binding_rev?: string;
  display_name?: string;
  model?: string;
  audio_capable?: boolean;
}

export interface CodexProbeBudgetPreviewTarget {
  target_kind: string;
  target_id: string;
  model: string;
  audio_capable: boolean;
  hourly_used: number;
  hourly_limit: number;
  can_run: boolean;
  blocked_reason?: string;
  estimated_steps: number;
  estimated_tokens: number;
}

export interface CodexProbeBudgetPreviewResponse {
  preview_id: string;
  eligible_count: number;
  blocked_count: number;
  total_estimated_steps: number;
  total_estimated_tokens: number;
  targets: CodexProbeBudgetPreviewTarget[];
}

export interface CodexProbeRunRecord {
  run_id: string;
  server_id?: string;
  boot_id?: string;
  target_kind: 'auth' | 'provider' | 'key' | string;
  target_id: string;
  binding_rev?: string;
  display_name?: string;
  model: string;
  trigger_source: string;
  status: string;
  verdict: CodexProbeVerdict | string;
  text_step_status: string;
  text_top_p?: number | null;
  text_top_p_ok?: boolean | null;
  text_latency_ms: number;
  text_input_tokens: number;
  text_output_tokens: number;
  audio_capable: boolean;
  audio_step_status: CodexAudioProbeStatus | string;
  audio_reply?: string;
  audio_http_status?: number;
  audio_latency_ms: number;
  audio_input_tokens: number;
  audio_output_tokens: number;
  response_model?: string;
  service_tier?: string;
  safety_buffering_enabled?: boolean | null;
  safety_buffering_faster_model?: string;
  cf_ray?: string;
  cf_ray_pop?: string;
  action_taken?: string;
  suppressed_reason?: string;
  detail_json?: string;
  started_at_ms: number;
  finished_at_ms?: number;
  updated_at_ms: number;
}

export interface CodexProbeRunsResponse {
  status: ExtensionReadStatus;
  items: CodexProbeRunRecord[];
}

export interface CodexProbeRunDetailResponse {
  status: ExtensionReadStatus;
  item: CodexProbeRunRecord | null;
}

export interface CodexTargetDegradationSummary {
  target_kind: 'auth' | 'provider' | 'key' | string;
  target_id: string;
  binding_rev?: string;
  display_name?: string;
  model?: string;
  badge: CodexDegradationBadge;
  badge_reason?: string;
  passive_anomaly_count: number;
  active_anomaly_count_3h: number;
  latest_top_p?: number | null;
  latest_audio_status?: CodexAudioProbeStatus | string;
  service_tier?: string;
  safety_buffering_enabled?: boolean | null;
  safety_buffering_faster_model?: string;
  cf_ray_pop?: string;
  active_action?: string;
  suppressed_reason?: string;
  latest_run_id?: string;
  last_observed_at_ms?: number;
  last_probed_at_ms?: number;
}

export interface CodexTargetDegradationListResponse {
  status: ExtensionReadStatus;
  items: CodexTargetDegradationSummary[];
}

export interface CodexResponseObservationRecord {
  server_id?: string;
  boot_id?: string;
  attempt_id: string;
  logical_request_id?: string;
  traffic_kind: 'business' | 'activation' | 'probe' | string;
  target_kind?: string;
  target_id?: string;
  auth_id?: string;
  auth_index?: string;
  provider?: string;
  model?: string;
  response_model?: string;
  transport?: string;
  schema_version: number;
  request_top_p?: number | null;
  request_top_p_source: string;
  response_top_p?: number | null;
  top_p_comparable: boolean;
  top_p_anomalous: boolean;
  service_tier?: string;
  safety_buffering_enabled?: boolean | null;
  safety_buffering_faster_model?: string;
  cf_ray?: string;
  cf_ray_pop?: string;
  http_status: number;
  observed_at_ms: number;
}

export interface CodexObservationsResponse {
  status: ExtensionReadStatus;
  items: CodexResponseObservationRecord[];
}

export interface CodexCoverageWindowRecord {
  server_id?: string;
  boot_id?: string;
  window_start_ms: number;
  window_end_ms: number;
  first_seq: number;
  last_seq: number;
  expected_count: number;
  observed_count: number;
  complete: boolean;
  updated_at_ms: number;
}

export interface CodexCoverageResponse {
  status: ExtensionReadStatus;
  items: CodexCoverageWindowRecord[];
}

// =============================================================================
// Wave 3: 受控双模 OAuth 会话、离线凭据导入与 8 区域订阅能力矩阵契约类型
// =============================================================================

export type OAuthExtensionFlow = 'browser' | 'device' | 'client_credentials';

export type OAuthExtensionImportMode =
  | 'pat'
  | 'api_key'
  | 'cli_json'
  | 'token_json'
  | 'client_credentials';

export type OAuthExtensionSessionStatus =
  | 'pending'
  | 'polling'
  | 'completed'
  | 'failed'
  | 'cancelled'
  | 'expired';

export interface OAuthExtensionSessionCreateRequest {
  provider: SubscriptionChannelId | string;
  flow?: OAuthExtensionFlow;
  proxy_url?: string;
  custom_host?: string;
  allowed_hosts?: string[];
  client_id?: string;
  client_secret?: string;
  target_auth_id?: string;
  label?: string;
  prefix?: string;
  metadata?: Record<string, unknown>;
}

export interface OAuthExtensionSession {
  session_id: string;
  provider: SubscriptionChannelId | string;
  region?: 'cn' | 'global' | string;
  flow: OAuthExtensionFlow | string;
  status: OAuthExtensionSessionStatus;
  auth_url?: string;
  redirect_uri?: string;
  state?: string;
  user_code?: string;
  verification_uri?: string;
  verification_uri_complete?: string;
  poll_interval_sec?: number;
  expires_at_ms: number;
  created_at_ms: number;
  updated_at_ms: number;
  auth_id?: string;
  file_name?: string;
  account_label?: string;
  error_code?: string;
  error_message?: string;
  connection_epoch?: number;
  server_id?: string;
  boot_id?: string;
}

export interface OAuthExtensionCallbackRequest {
  callback_url: string;
  code?: string;
  state?: string;
}

export interface OAuthExtensionImportRequest {
  provider: SubscriptionChannelId | string;
  mode: OAuthExtensionImportMode;
  token?: string;
  raw_json?: string;
  client_id?: string;
  client_secret?: string;
  custom_host?: string;
  allowed_hosts?: string[];
  proxy_url?: string;
  label?: string;
  prefix?: string;
  target_auth_id?: string;
  metadata?: Record<string, unknown>;
}

export interface OAuthExtensionImportResponse {
  status: string;
  provider: SubscriptionChannelId | string;
  region?: 'cn' | 'global' | string;
  auth_id: string;
  file_name?: string;
  account_label?: string;
  auth_kind?: string;
  non_refreshable: boolean;
  shadow_reconciliation?: Record<string, unknown>;
  server_id?: string;
  boot_id?: string;
}

export interface OAuthExtensionChannelsResponse {
  status: ExtensionReadStatus;
  supported: boolean;
  writable: boolean;
  read_only_reason?: string;
  server_id?: string;
  boot_id?: string;
  connection_epoch?: number;
  channels: Record<string, OAuthChannelCapability>;
}
