import type { ProviderQuotaSnapshot, QuotaMetricItem } from '@/types';

type TranslateFn = (key: string, options?: Record<string, unknown>) => string;

export const QUOTA_SOURCE_LABELS: Record<string, string> = {
  auto: 'Auto',
  disabled: 'Disabled',
  deepseek: 'DeepSeek',
  siliconflow: 'SiliconFlow',
  moonshot: 'Moonshot',
  openrouter: 'OpenRouter',
  'openrouter-account': 'OpenRouter Account',
  opencode: 'OpenCode',
  'opencode-allowance': 'OpenCode Allowance',
  commandcode: 'CommandCode',
  fireworks: 'Fireworks',
  opendesign: 'OpenDesign',
  'newapi-token': 'NewAPI Token',
  'newapi-user': 'NewAPI User',
  zhipu: 'Zhipu',
  subscription: 'Subscription',
};

export function formatQuotaSourceLabel(source?: string): string {
  const normalized = String(source ?? '').trim().toLowerCase();
  if (!normalized) return 'Auto';
  return QUOTA_SOURCE_LABELS[normalized] ?? source ?? 'Auto';
}

const CURRENCY_PREFIX: Record<string, string> = {
  CNY: '¥ ',
  RMB: '¥ ',
  USD: '$ ',
  EUR: '€ ',
  JPY: '¥ ',
};

export function formatCurrencyValue(value: string, currency?: string): string {
  const trimmed = value.trim();
  const upper = String(currency ?? '').trim().toUpperCase();
  const prefix = CURRENCY_PREFIX[upper];
  if (prefix) return `${prefix}${trimmed}`;
  return upper ? `${trimmed} ${upper}` : trimmed;
}

export function formatDecimalNumberString(value: string): string {
  const trimmed = value.trim();
  if (!trimmed) return '';
  if (!/^-?\d+(?:\.\d+)?$/.test(trimmed)) return trimmed;
  const [intPart, decPart] = trimmed.split('.');
  const formattedInt = intPart.replace(/\B(?=(\d{3})+(?!\d))/g, ',');
  return decPart !== undefined ? `${formattedInt}.${decPart}` : formattedInt;
}

export function formatRelativeSampleTime(
  timestampMs: number | undefined | null,
  nowMs: number,
  t: TranslateFn
): { relative: string; full: string } {
  if (typeof timestampMs !== 'number' || !Number.isFinite(timestampMs) || timestampMs <= 0) {
    return {
      relative: t('ai_providers.quota_never_sampled', { defaultValue: '尚未采样' }),
      full: '',
    };
  }
  const full = new Date(timestampMs).toLocaleString();
  const diffSec = Math.max(0, Math.floor((nowMs - timestampMs) / 1000));
  if (diffSec < 45) {
    return {
      relative: t('ai_providers.quota_sampled_just_now', { defaultValue: '刚刚' }),
      full,
    };
  }
  if (diffSec < 3600) {
    const minutes = Math.floor(diffSec / 60);
    return {
      relative: t('ai_providers.quota_sampled_minutes_ago', {
        count: minutes,
        defaultValue: `${minutes} 分钟前`,
      }),
      full,
    };
  }
  if (diffSec < 86400) {
    const hours = Math.floor(diffSec / 3600);
    return {
      relative: t('ai_providers.quota_sampled_hours_ago', {
        count: hours,
        defaultValue: `${hours} 小时前`,
      }),
      full,
    };
  }
  const days = Math.floor(diffSec / 86400);
  return {
    relative: t('ai_providers.quota_sampled_days_ago', {
      count: days,
      defaultValue: `${days} 天前`,
    }),
    full,
  };
}

export function formatResetCountdown(
  resetAtMs: number | null | undefined,
  resetAfterSeconds: number | null | undefined,
  nowMs: number,
  t: TranslateFn
): string {
  let remainingSec: number | null = null;
  if (typeof resetAtMs === 'number' && Number.isFinite(resetAtMs) && resetAtMs > 0) {
    remainingSec = Math.max(0, Math.floor((resetAtMs - nowMs) / 1000));
  } else if (
    typeof resetAfterSeconds === 'number' &&
    Number.isFinite(resetAfterSeconds) &&
    resetAfterSeconds >= 0
  ) {
    remainingSec = Math.floor(resetAfterSeconds);
  }
  if (remainingSec === null) return '';
  if (remainingSec <= 60) {
    return t('ai_providers.quota_reset_soon', { defaultValue: '即将重置' });
  }
  const days = Math.floor(remainingSec / 86400);
  const hours = Math.floor((remainingSec % 86400) / 3600);
  const minutes = Math.floor((remainingSec % 3600) / 60);
  if (days > 0) {
    return t('ai_providers.quota_reset_days_hours', {
      days,
      hours,
      defaultValue: `${days}d ${hours}h 后重置`,
    });
  }
  if (hours > 0) {
    return t('ai_providers.quota_reset_hours_minutes', {
      hours,
      minutes,
      defaultValue: `${hours}h ${minutes}m 后重置`,
    });
  }
  return t('ai_providers.quota_reset_minutes', {
    minutes,
    defaultValue: `${minutes}m 后重置`,
  });
}

export function formatQuotaMetricPrimaryValue(
  metric: QuotaMetricItem,
  t: TranslateFn
): string {
  if (metric.unlimited) {
    return t('ai_providers.quota_unlimited', { defaultValue: '无限' });
  }

  if (metric.kind === 'balance') {
    const val = metric.remaining ?? metric.total;
    if (val === null || val === undefined || val === '') {
      return t('ai_providers.quota_unknown', { defaultValue: '未知' });
    }
    return formatCurrencyValue(formatDecimalNumberString(val), metric.currency);
  }

  if (metric.kind === 'credits') {
    const unit = metric.unit?.trim() || t('ai_providers.quota_credits_unit', { defaultValue: '积分' });
    if (metric.remaining !== null && metric.remaining !== undefined && metric.remaining !== '') {
      const rem = formatDecimalNumberString(metric.remaining);
      if (metric.total !== null && metric.total !== undefined && metric.total !== '') {
        return `${rem} / ${formatDecimalNumberString(metric.total)} ${unit}`;
      }
      return `${rem} ${unit}`;
    }
    if (metric.total !== null && metric.total !== undefined && metric.total !== '') {
      return `${formatDecimalNumberString(metric.total)} ${unit}`;
    }
    return t('ai_providers.quota_unknown', { defaultValue: '未知' });
  }

  if (metric.kind === 'window') {
    const usedPercent = resolveWindowUsedPercent(metric);
    if (usedPercent !== null) {
      const remainingPct = Math.max(0, Math.round((100 - usedPercent) * 10) / 10);
      return t('ai_providers.quota_window_remaining_pct', {
        percent: remainingPct,
        defaultValue: `${remainingPct}% 剩余`,
      });
    }
    if (metric.remaining !== null && metric.remaining !== undefined && metric.remaining !== '') {
      return formatDecimalNumberString(metric.remaining);
    }
    return t('ai_providers.quota_unknown', { defaultValue: '未知' });
  }

  if (metric.kind === 'cost') {
    const val = metric.used ?? metric.total ?? metric.remaining;
    if (val === null || val === undefined || val === '') {
      return t('ai_providers.quota_unknown', { defaultValue: '未知' });
    }
    return formatCurrencyValue(formatDecimalNumberString(val), metric.currency || 'USD');
  }

  const fallback = metric.remaining ?? metric.used ?? metric.total;
  if (fallback === null || fallback === undefined || fallback === '') {
    return t('ai_providers.quota_unknown', { defaultValue: '未知' });
  }
  const unitSuffix = metric.unit?.trim() ? ` ${metric.unit.trim()}` : '';
  return `${formatDecimalNumberString(fallback)}${unitSuffix}`;
}

export function resolveWindowUsedPercent(metric: QuotaMetricItem): number | null {
  if (typeof metric.used_percent === 'number' && Number.isFinite(metric.used_percent)) {
    return Math.min(100, Math.max(0, metric.used_percent));
  }
  const total = metric.total !== null && metric.total !== undefined ? Number(metric.total) : NaN;
  const used = metric.used !== null && metric.used !== undefined ? Number(metric.used) : NaN;
  const remaining =
    metric.remaining !== null && metric.remaining !== undefined ? Number(metric.remaining) : NaN;
  if (Number.isFinite(total) && total > 0) {
    if (Number.isFinite(used)) {
      return Math.min(100, Math.max(0, (used / total) * 100));
    }
    if (Number.isFinite(remaining)) {
      return Math.min(100, Math.max(0, ((total - remaining) / total) * 100));
    }
  }
  return null;
}

export interface CompactQuotaBadgeInfo {
  text: string;
  tone: 'good' | 'warn' | 'bad' | 'neutral';
  stale: boolean;
  title: string;
}

export function resolveCompactQuotaSummary(
  snapshot: ProviderQuotaSnapshot | undefined | null,
  t: TranslateFn
): CompactQuotaBadgeInfo | null {
  if (!snapshot) return null;
  if (
    snapshot.status === 'unconfigured' ||
    snapshot.status === 'unsupported' ||
    snapshot.status === 'trial_hold_uninitialized'
  ) {
    return null;
  }

  const isBindingUnverified =
    snapshot.status === 'binding_unverified' ||
    snapshot.error_code === 'binding_unverified' ||
    snapshot.error_code === 'binding_rev_mismatch';
  const stale = Boolean(snapshot.stale || snapshot.status === 'stale');
  const sourceLabel = formatQuotaSourceLabel(snapshot.source);

  if (snapshot.compact_summary?.trim()) {
    const tone: CompactQuotaBadgeInfo['tone'] =
      snapshot.status === 'error'
        ? 'bad'
        : stale || isBindingUnverified
          ? 'warn'
          : 'good';
    return {
      text: snapshot.compact_summary.trim(),
      tone,
      stale,
      title: `${sourceLabel} · ${snapshot.compact_summary.trim()}${
        isBindingUnverified
          ? ` (${t('ai_providers.quota_binding_unverified_badge', { defaultValue: '待核对' })})`
          : stale
            ? ` (${t('ai_providers.quota_stale_badge', { defaultValue: '更新失败 · 上次数据' })})`
            : ''
      }`,
    };
  }

  const metrics = snapshot.metrics ?? [];
  if (metrics.length === 0) {
    if (isBindingUnverified) {
      return {
        text: t('ai_providers.quota_binding_unverified_badge', { defaultValue: '待核对' }),
        tone: 'warn',
        stale,
        title: snapshot.error_message || sourceLabel,
      };
    }
    if (snapshot.status === 'error') {
      return {
        text: t('ai_providers.quota_error_short', { defaultValue: '额度异常' }),
        tone: 'bad',
        stale: false,
        title: snapshot.error_message || sourceLabel,
      };
    }
    return null;
  }

  const primary =
    metrics.find((m) => m.kind === 'credits' && (m.pool === 'primary' || !m.pool)) ??
    metrics.find((m) => m.kind === 'balance') ??
    metrics.find((m) => m.kind === 'window') ??
    metrics.find((m) => m.kind === 'credits') ??
    metrics[0];

  if (!primary) return null;

  let text = formatQuotaMetricPrimaryValue(primary, t);
  if (primary.kind === 'window' && primary.period) {
    text = `${primary.period}: ${text}`;
  }

  let tone: CompactQuotaBadgeInfo['tone'] = 'good';
  if (primary.unlimited) {
    tone = 'neutral';
  } else if (primary.kind === 'window') {
    const used = resolveWindowUsedPercent(primary);
    if (used !== null) {
      if (used >= 95) tone = 'bad';
      else if (used >= 80) tone = 'warn';
    }
  } else if (primary.remaining !== null && primary.remaining !== undefined) {
    const num = Number(primary.remaining);
    if (Number.isFinite(num) && num <= 0) {
      tone = 'bad';
    }
  }
  if ((stale || isBindingUnverified) && tone === 'good') {
    tone = 'warn';
  }

  return {
    text,
    tone,
    stale,
    title: `${sourceLabel} · ${text}${
      isBindingUnverified
        ? ` (${t('ai_providers.quota_binding_unverified_badge', { defaultValue: '待核对' })})`
        : stale
          ? ` (${t('ai_providers.quota_stale_badge', { defaultValue: '更新失败 · 上次数据' })})`
          : ''
    }`,
  };
}

export interface CompactLeaseBadgeInfo {
  label: string;
  tone: 'danger' | 'warning' | 'info';
  title: string;
}

export function resolveLeaseBadgeInfo(
  snapshot: ProviderQuotaSnapshot | undefined | null,
  t: TranslateFn
): CompactLeaseBadgeInfo | null {
  const lease = snapshot?.lease_badge;
  if (!lease) return null;

  if (lease.binding_matched === false || lease.status === 'binding_mismatch') {
    return {
      label: t('ai_providers.lease_binding_mismatch_badge', { defaultValue: '绑定不匹配' }),
      tone: 'warning',
      title: lease.current_binding_rev
        ? t('ai_providers.lease_binding_mismatch_hint', {
            rev: lease.current_binding_rev,
            defaultValue: `目标绑定已变更（当前版本：${lease.current_binding_rev}），未生效`,
          })
        : t('ai_providers.lease_binding_mismatch_default_hint', {
            defaultValue: '目标绑定版本不匹配，租约未生效',
          }),
    };
  }

  if (lease.status === 'unverified' || lease.binding_matched === null) {
    return {
      label: t('ai_providers.lease_unverified_badge', { defaultValue: '待核实' }),
      tone: 'info',
      title: t('ai_providers.lease_unverified_hint', {
        defaultValue: '远端绑定状态尚未核实，不代表已切流',
      }),
    };
  }

  if (lease.suppressed || lease.status === 'suppressed') {
    return {
      label: t('ai_providers.lease_suppressed_badge', { defaultValue: '已抑制' }),
      tone: 'info',
      title:
        lease.suppressed_reason ||
        t('ai_providers.lease_suppressed_hint', { defaultValue: '已抑制：无可用替代路径' }),
    };
  }

  const isDegradation =
    /degrad|probe|quality|top_p/i.test(lease.source || '') ||
    /degrad|probe|quality|top_p/i.test(lease.reason || '');

  if (lease.action === 'cooldown') {
    return {
      label: isDegradation
        ? t('ai_providers.lease_degraded_cooldown_badge', { defaultValue: '降智冷却' })
        : t('ai_providers.lease_cooldown_badge', { defaultValue: '额度冷却' }),
      tone: 'danger',
      title: lease.reason || lease.source,
    };
  }

  return {
    label: isDegradation
      ? t('ai_providers.lease_degraded_badge', { defaultValue: '疑似降智' })
      : t('ai_providers.lease_deprioritized_badge', { defaultValue: '已降权' }),
    tone: 'warning',
    title: lease.reason || lease.source,
  };
}

/**
 * Computes summed key metrics ONLY when `can_sum_keys === true`.
 * Groups by metric kind + currency/unit so incompatible dimensions are never summed together.
 */
export function computeAdditiveKeySummary(
  snapshot: ProviderQuotaSnapshot
): Array<{ label: string; value: string }> {
  if (snapshot.can_sum_keys !== true || !snapshot.key_breakdowns?.length) {
    return [];
  }
  const totals = new Map<string, { label: string; kind: string; currency?: string; unit?: string; sum: number }>();
  for (const keyItem of snapshot.key_breakdowns) {
    for (const metric of keyItem.metrics) {
      if (metric.kind !== 'balance' && metric.kind !== 'credits') continue;
      if (metric.remaining === null || metric.remaining === undefined) continue;
      const numeric = Number(metric.remaining);
      if (!Number.isFinite(numeric)) continue;
      const bucketKey = `${metric.kind}:${metric.currency ?? ''}:${metric.unit ?? ''}`;
      const existing = totals.get(bucketKey);
      if (existing) {
        existing.sum += numeric;
      } else {
        totals.set(bucketKey, {
          label: metric.label || metric.kind,
          kind: metric.kind,
          currency: metric.currency,
          unit: metric.unit,
          sum: numeric,
        });
      }
    }
  }
  return Array.from(totals.values()).map((item) => {
    const rounded = Number.isInteger(item.sum) ? String(item.sum) : item.sum.toFixed(2);
    const formatted =
      item.kind === 'balance'
        ? formatCurrencyValue(formatDecimalNumberString(rounded), item.currency)
        : `${formatDecimalNumberString(rounded)}${item.unit ? ` ${item.unit}` : ''}`;
    return { label: item.label, value: formatted };
  });
}
