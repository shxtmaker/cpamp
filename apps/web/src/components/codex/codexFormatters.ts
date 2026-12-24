import type { TFunction } from 'i18next';
import type {
  CodexActivationStatus,
  CodexAudioProbeStatus,
  CodexDegradationBadge as CodexDegradationBadgeType,
  CodexProbeAction,
  CodexProbeVerdict,
  CodexTargetDegradationSummary,
  CodexWindowState,
} from '@/types';

export type SemanticTone = 'success' | 'warning' | 'danger' | 'info' | 'neutral';

export type ResolvedDegradationBadgeState =
  | 'normal'
  | 'suspected'
  | 'confirmed_degraded'
  | 'suppressed_no_alternative'
  | 'unknown';

export interface ResolvedDegradationBadgeInfo {
  state: ResolvedDegradationBadgeState;
  tone: SemanticTone;
  label: string;
  tooltip: string;
}

export const TOP_P_TOLERANCE = 1e-9;

export const COMMON_IANA_TIMEZONES: ReadonlyArray<string> = [
  'Asia/Shanghai',
  'UTC',
  'Asia/Tokyo',
  'Asia/Singapore',
  'Asia/Hong_Kong',
  'Europe/London',
  'Europe/Berlin',
  'America/New_York',
  'America/Los_Angeles',
];

export const DEFAULT_ACTIVATION_MODEL = 'gpt-6.3-astra';
export const DEFAULT_REASONING_EFFORT = 'low';
export const DEFAULT_DAILY_BUDGET = 2;
export const DEFAULT_WEEKLY_CEILING_PERCENT = 95;
export const DEFAULT_POST_RESET_DELAY_SEC = 30;
export const PLAN_TYPE_OPTIONS = ['plus', 'prolite', 'team'] as const;

export function isPanelLiteRuntime(): boolean {
  return typeof __PANEL_LITE__ !== 'undefined' && Boolean(__PANEL_LITE__);
}

export function detectBrowserTimeZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'Asia/Shanghai';
  } catch {
    return 'Asia/Shanghai';
  }
}

/**
 * 判定文本探针 top_p 是否正常：优先信任服务端布尔字段，否则按 |top_p - 1.0| < 1e-9 判定。
 */
export function isTopPNormal(
  topP: number | null | undefined,
  topPOk?: boolean | null
): boolean | null {
  if (typeof topPOk === 'boolean') {
    return topPOk;
  }
  if (typeof topP === 'number' && Number.isFinite(topP)) {
    return Math.abs(topP - 1.0) < TOP_P_TOLERANCE;
  }
  return null;
}

export function formatTopPValue(topP: number | null | undefined): string {
  if (typeof topP !== 'number' || !Number.isFinite(topP)) {
    return '—';
  }
  if (Math.abs(topP - Math.round(topP * 100) / 100) < 1e-9) {
    return topP.toFixed(2);
  }
  return String(Number(topP.toFixed(6)));
}

export function isSuppressedSummary(
  summary?: CodexTargetDegradationSummary | null,
  overrideSuppressedReason?: string
): boolean {
  const reason = (overrideSuppressedReason ?? summary?.suppressed_reason ?? '').trim();
  const action = (summary?.active_action ?? '').trim();
  return Boolean(reason) || action === 'suppressed_no_alternative';
}

export function resolveDegradationBadgeInfo(
  summary: CodexTargetDegradationSummary | null | undefined,
  t: TFunction,
  overrides?: {
    badge?: CodexDegradationBadgeType;
    badgeReason?: string;
    suppressedReason?: string;
  }
): ResolvedDegradationBadgeInfo {
  const rawBadge = overrides?.badge ?? summary?.badge ?? 'unknown';
  const badgeReason = (overrides?.badgeReason ?? summary?.badge_reason ?? '').trim();
  const suppressedReason = (overrides?.suppressedReason ?? summary?.suppressed_reason ?? '').trim();
  const suppressed = isSuppressedSummary(summary, suppressedReason);

  let state: ResolvedDegradationBadgeState = rawBadge;
  let tone: SemanticTone = 'neutral';
  let label = t('codex_ext.badge_unknown', { defaultValue: '待探测' });

  if (suppressed) {
    state = 'suppressed_no_alternative';
    tone = 'warning';
    label = t('codex_ext.badge_suppressed_no_alternative', {
      defaultValue: '已抑制：无可用替代路径',
    });
  } else if (rawBadge === 'confirmed_degraded') {
    state = 'confirmed_degraded';
    tone = 'danger';
    label = t('codex_ext.badge_confirmed_degraded', { defaultValue: '确认降智' });
  } else if (rawBadge === 'suspected') {
    state = 'suspected';
    tone = 'warning';
    label = t('codex_ext.badge_suspected', { defaultValue: '疑似降智' });
  } else if (rawBadge === 'normal') {
    state = 'normal';
    tone = 'success';
    label = t('codex_ext.badge_normal', { defaultValue: '正常' });
  }

  const tooltipParts: string[] = [label];
  if (badgeReason) {
    tooltipParts.push(badgeReason);
  }
  if (suppressedReason) {
    tooltipParts.push(
      t('codex_ext.tooltip_suppressed_reason', {
        reason: suppressedReason,
        defaultValue: `抑制原因：${suppressedReason}`,
      })
    );
  }
  if (typeof summary?.latest_top_p === 'number' && Number.isFinite(summary.latest_top_p)) {
    tooltipParts.push(`top_p=${formatTopPValue(summary.latest_top_p)}`);
  }
  if (summary?.latest_audio_status) {
    tooltipParts.push(`audio=${summary.latest_audio_status}`);
  }
  if (summary?.service_tier) {
    tooltipParts.push(`tier=${summary.service_tier}`);
  }
  if (summary?.cf_ray_pop) {
    tooltipParts.push(`PoP=${summary.cf_ray_pop}`);
  }

  return {
    state,
    tone,
    label,
    tooltip: tooltipParts.join(' · '),
  };
}

export function formatProbeVerdict(
  verdict: CodexProbeVerdict | string | undefined,
  t: TFunction
): { label: string; tone: SemanticTone } {
  switch (verdict) {
    case 'normal':
      return {
        label: t('codex_ext.verdict_normal', { defaultValue: '正常' }),
        tone: 'success',
      };
    case 'suspected':
      return {
        label: t('codex_ext.verdict_suspected', { defaultValue: '疑似降智' }),
        tone: 'warning',
      };
    case 'confirmed_degraded':
      return {
        label: t('codex_ext.verdict_confirmed_degraded', { defaultValue: '确认降智' }),
        tone: 'danger',
      };
    case 'transport_or_auth_error':
      return {
        label: t('codex_ext.verdict_transport_error', { defaultValue: '传输/鉴权异常' }),
        tone: 'info',
      };
    default:
      return {
        label: t('codex_ext.verdict_unknown', { defaultValue: '未知' }),
        tone: 'neutral',
      };
  }
}

export function formatProbeAction(
  action: CodexProbeAction | string | undefined,
  suppressedReason: string | undefined,
  t: TFunction
): { label: string; tone: SemanticTone } {
  if (suppressedReason?.trim() || action === 'suppressed_no_alternative') {
    return {
      label: t('codex_ext.action_suppressed_no_alternative', {
        defaultValue: '已抑制：无可用替代路径',
      }),
      tone: 'warning',
    };
  }
  switch (action) {
    case 'alert_only':
      return {
        label: t('codex_ext.action_alert_only', { defaultValue: '仅告警 (alert_only)' }),
        tone: 'info',
      };
    case 'deprioritize':
      return {
        label: t('codex_ext.action_deprioritize', { defaultValue: '软降权 (deprioritize)' }),
        tone: 'warning',
      };
    case 'cooldown_switch':
      return {
        label: t('codex_ext.action_cooldown_switch', {
          defaultValue: '临时冷却切换 (cooldown_switch)',
        }),
        tone: 'danger',
      };
    default:
      return {
        label: action?.trim()
          ? action
          : t('codex_ext.action_none', { defaultValue: '无处置动作' }),
        tone: 'neutral',
      };
  }
}

export function formatAudioProbeStatus(
  status: CodexAudioProbeStatus | string | undefined,
  t: TFunction
): { label: string; tone: SemanticTone } {
  switch (status) {
    case 'ok':
      return {
        label: t('codex_ext.audio_status_ok', { defaultValue: '正常 (ok)' }),
        tone: 'success',
      };
    case 'audio_degraded':
      return {
        label: t('codex_ext.audio_status_degraded', {
          defaultValue: '音频降级 (audio_degraded)',
        }),
        tone: 'danger',
      };
    case 'audio_unsupported':
      return {
        label: t('codex_ext.audio_status_unsupported', {
          defaultValue: '模型不支持音频 (audio_unsupported)',
        }),
        tone: 'neutral',
      };
    case 'skipped':
      return {
        label: t('codex_ext.audio_status_skipped', { defaultValue: '已跳过 (skipped)' }),
        tone: 'neutral',
      };
    case 'transport_or_auth_error':
      return {
        label: t('codex_ext.audio_status_transport_error', {
          defaultValue: '传输/鉴权异常 (transport_or_auth_error)',
        }),
        tone: 'info',
      };
    default:
      return {
        label: status || '—',
        tone: 'neutral',
      };
  }
}

export function formatWindowState(
  state: CodexWindowState | string | undefined,
  t: TFunction
): { label: string; tone: SemanticTone } {
  switch (state) {
    case 'active_in_progress':
      return {
        label: t('codex_ext.window_active_in_progress', {
          defaultValue: '已激活运行中 (active_in_progress)',
        }),
        tone: 'success',
      };
    case 'active_confirmed_zero':
      return {
        label: t('codex_ext.window_active_confirmed_zero', {
          defaultValue: '已确认 0% 锁定 (active_confirmed_zero)',
        }),
        tone: 'info',
      };
    case 'unactivated_ready':
      return {
        label: t('codex_ext.window_unactivated_ready', {
          defaultValue: '闲置待激活 (unactivated_ready)',
        }),
        tone: 'warning',
      };
    case 'skipped':
      return {
        label: t('codex_ext.window_skipped', { defaultValue: '已跳过 (skipped)' }),
        tone: 'neutral',
      };
    default:
      return {
        label: state || t('codex_ext.window_unknown', { defaultValue: '未知 (unknown)' }),
        tone: 'neutral',
      };
  }
}

export function formatActivationStatus(
  status: CodexActivationStatus | string | undefined,
  t: TFunction
): { label: string; tone: SemanticTone } {
  switch (status) {
    case 'confirmed':
      return {
        label: t('codex_ext.activation_status_confirmed', { defaultValue: '已确认 (confirmed)' }),
        tone: 'success',
      };
    case 'dispatching':
      return {
        label: t('codex_ext.activation_status_dispatching', {
          defaultValue: '下发中 (dispatching)',
        }),
        tone: 'info',
      };
    case 'skipped':
      return {
        label: t('codex_ext.activation_status_skipped', { defaultValue: '已跳过 (skipped)' }),
        tone: 'neutral',
      };
    case 'yielded':
      return {
        label: t('codex_ext.activation_status_yielded', { defaultValue: '业务让行 (yielded)' }),
        tone: 'info',
      };
    case 'uncertain':
      return {
        label: t('codex_ext.activation_status_uncertain', {
          defaultValue: '待对账 (uncertain)',
        }),
        tone: 'warning',
      };
    case 'failed':
      return {
        label: t('codex_ext.activation_status_failed', { defaultValue: '失败 (failed)' }),
        tone: 'danger',
      };
    default:
      return {
        label: status || '—',
        tone: 'neutral',
      };
  }
}

export function formatCodexTimestamp(ms?: number | null, locale?: string): string {
  if (!ms || !Number.isFinite(ms) || ms <= 0) {
    return '—';
  }
  try {
    return new Intl.DateTimeFormat(locale || undefined, {
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      hour12: false,
    }).format(new Date(ms));
  } catch {
    return new Date(ms).toISOString();
  }
}

export function formatLatencyMs(ms?: number | null): string {
  if (typeof ms !== 'number' || !Number.isFinite(ms) || ms < 0) {
    return '—';
  }
  return `${Math.round(ms)} ms`;
}

export function formatTokenPair(input?: number | null, output?: number | null): string {
  const inVal = typeof input === 'number' && Number.isFinite(input) ? input : 0;
  const outVal = typeof output === 'number' && Number.isFinite(output) ? output : 0;
  return `${inVal} / ${outVal}`;
}

export function normalizeTimePoint(raw: string): string | null {
  const match = raw.trim().match(/^(\d{1,2}):(\d{1,2})$/);
  if (!match) return null;
  const hh = Number(match[1]);
  const mm = Number(match[2]);
  if (!Number.isInteger(hh) || !Number.isInteger(mm)) return null;
  if (hh < 0 || hh > 23 || mm < 0 || mm > 59) return null;
  return `${String(hh).padStart(2, '0')}:${String(mm).padStart(2, '0')}`;
}

export function parseTimePointList(raw: string): { valid: string[]; invalid: string[] } {
  const tokens = raw
    .split(/[\s,;，；]+/)
    .map((item) => item.trim())
    .filter(Boolean);
  const validSet = new Set<string>();
  const invalid: string[] = [];
  for (const token of tokens) {
    const normalized = normalizeTimePoint(token);
    if (normalized) {
      validSet.add(normalized);
    } else {
      invalid.push(token);
    }
  }
  return {
    valid: Array.from(validSet).sort(),
    invalid,
  };
}

export function validateCronExpressionClient(expr: string): string | null {
  const trimmed = expr.trim();
  if (!trimmed) {
    return '请输入 5 段式 Cron 表达式（分 时 日 月 周）';
  }
  const fields = trimmed.split(/\s+/);
  if (fields.length !== 5) {
    return `Cron 表达式必须包含 5 个字段（当前 ${fields.length} 个），例如：0 7,13 * * 1-5`;
  }
  if (fields[0] === '*' || fields[0] === '*/1') {
    return '禁止每分钟触发的高频 Cron 表达式，请降低触发频率';
  }
  return null;
}

export function isCodexProbeEligibleProviderKind(kind: string): boolean {
  return kind === 'openai' || kind === 'codex';
}

export interface CodexAuthTargetIdentityInput {
  matchedSummary?: {
    target_id?: string | null;
    binding_rev?: string | null;
    model?: string | null;
  } | null;
  rawId?: string | null;
  fileName?: string | null;
  authIndex?: string | null;
  displayName?: string | null;
}

/**
 * 解析 Codex OAuth 账号探测的规范 target_id：
 * 优先复用已匹配的降智摘要 target_id，其次 CPA 规范 auth.ID (`raw.id`)，其次文件名，最后回退 authIndex，
 * 避免与 CPA `BuildRoutingTargets` 的 `auth:<auth.ID>` 分桶割裂导致双次确认门禁失效。
 */
export function resolveCodexAuthProbeTarget(input: CodexAuthTargetIdentityInput) {
  const targetId =
    String(input.matchedSummary?.target_id ?? '').trim() ||
    String(input.rawId ?? '').trim() ||
    String(input.fileName ?? '').trim() ||
    String(input.authIndex ?? '').trim();
  return {
    target_kind: 'auth' as const,
    target_id: targetId,
    ...(input.matchedSummary?.binding_rev
      ? { binding_rev: input.matchedSummary.binding_rev }
      : {}),
    display_name:
      String(input.displayName ?? '').trim() || String(input.fileName ?? '').trim() || targetId,
    model: String(input.matchedSummary?.model ?? '').trim() || DEFAULT_ACTIVATION_MODEL,
  };
}
