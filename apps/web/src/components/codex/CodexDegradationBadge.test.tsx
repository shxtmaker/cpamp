import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { describe, expect, it, vi } from 'vitest';
import type { CodexTargetDegradationSummary } from '@/types';
import { CodexDegradationBadge } from './CodexDegradationBadge';
import { CodexDegradationStatusCard } from './CodexDegradationStatusCard';
import { isTopPNormal, resolveCodexAuthProbeTarget } from './codexFormatters';

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
    i18n: { language: 'zh-CN' },
  }),
}));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const extractText = (node: ReactTestInstance): string =>
  node.children
    .map((child) =>
      typeof child === 'string' || typeof child === 'number' ? String(child) : extractText(child)
    )
    .join(' ');

const makeSummary = (
  overrides: Partial<CodexTargetDegradationSummary> = {}
): CodexTargetDegradationSummary => ({
  target_kind: 'auth',
  target_id: 'codex-acct-1',
  display_name: 'plus-user@example.com',
  model: 'gpt-6.3-astra',
  badge: 'normal',
  badge_reason: 'top_p=1.0 & audio BEEP ok',
  passive_anomaly_count: 0,
  active_anomaly_count_3h: 0,
  latest_top_p: 1.0,
  latest_audio_status: 'ok',
  service_tier: 'priority',
  safety_buffering_enabled: false,
  cf_ray_pop: 'NRT',
  latest_run_id: 'run-100',
  last_probed_at_ms: 1_760_000_000_000,
  ...overrides,
});

describe('CodexDegradationBadge & CodexDegradationStatusCard', () => {
  it('validates top_p within 1e-9 tolerance', () => {
    expect(isTopPNormal(1.0)).toBe(true);
    expect(isTopPNormal(1.0 + 1e-11)).toBe(true);
    expect(isTopPNormal(0.98)).toBe(false);
    expect(isTopPNormal(0.98, true)).toBe(true);
    expect(isTopPNormal(null)).toBeNull();
  });

  it('resolves canonical Codex auth target_id preferring matchedSummary -> raw.id -> fileName -> authIndex and omitting audio_capable', () => {
    const withMatched = resolveCodexAuthProbeTarget({
      matchedSummary: { target_id: 'canonical-auth-id', binding_rev: 'rev-9', model: 'gpt-6.3-astra' },
      rawId: 'other-id',
      fileName: 'codex-1.json',
      authIndex: 'idx-99',
      displayName: 'alice@example.com',
    });
    expect(withMatched).toEqual({
      target_kind: 'auth',
      target_id: 'canonical-auth-id',
      binding_rev: 'rev-9',
      display_name: 'alice@example.com',
      model: 'gpt-6.3-astra',
    });
    expect('audio_capable' in withMatched).toBe(false);

    const withRawId = resolveCodexAuthProbeTarget({
      matchedSummary: null,
      rawId: 'auth-id-from-cpa',
      fileName: 'codex-2.json',
      authIndex: 'idx-2',
      displayName: 'bob@example.com',
    });
    expect(withRawId.target_id).toBe('auth-id-from-cpa');

    const withFileNameFallback = resolveCodexAuthProbeTarget({
      matchedSummary: null,
      rawId: '',
      fileName: 'codex-3.json',
      authIndex: 'idx-3',
    });
    expect(withFileNameFallback.target_id).toBe('codex-3.json');

    const withAuthIndexLastResort = resolveCodexAuthProbeTarget({
      matchedSummary: null,
      rawId: '',
      fileName: '',
      authIndex: 'idx-4',
    });
    expect(withAuthIndexLastResort.target_id).toBe('idx-4');
  });

  it('renders 正常, 疑似降智, 确认降智, and 已抑制：无可用替代路径 badges with reasons', () => {
    const cases: Array<{
      summary: CodexTargetDegradationSummary;
      expectedState: string;
      expectedLabel: string;
    }> = [
      {
        summary: makeSummary({ badge: 'normal', badge_reason: '正常响应' }),
        expectedState: 'normal',
        expectedLabel: '正常',
      },
      {
        summary: makeSummary({ badge: 'suspected', badge_reason: '被动流首次检出 top_p=0.98' }),
        expectedState: 'suspected',
        expectedLabel: '疑似降智',
      },
      {
        summary: makeSummary({
          badge: 'confirmed_degraded',
          badge_reason: '被动异常 + 主动复核确认音频降级',
        }),
        expectedState: 'confirmed_degraded',
        expectedLabel: '确认降智',
      },
      {
        summary: makeSummary({
          badge: 'confirmed_degraded',
          active_action: 'suppressed_no_alternative',
          suppressed_reason: 'coding-primary 组无其余健康节点',
        }),
        expectedState: 'suppressed_no_alternative',
        expectedLabel: '已抑制：无可用替代路径',
      },
    ];

    for (const tc of cases) {
      let renderer!: ReactTestRenderer;
      act(() => {
        renderer = create(<CodexDegradationBadge summary={tc.summary} />);
      });
      const badge = renderer.root.findByProps({ 'data-testid': 'codex-degradation-badge' });
      expect(badge.props['data-badge-state']).toBe(tc.expectedState);
      expect(extractText(badge)).toContain(tc.expectedLabel);
      expect(String(badge.props.title)).toContain(tc.expectedLabel);
      act(() => renderer.unmount());
    }
  });

  it('invokes onClick and stops event propagation when clickable', () => {
    const onClick = vi.fn();
    const stopPropagation = vi.fn();
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(<CodexDegradationBadge summary={makeSummary()} onClick={onClick} />);
    });
    const btn = renderer.root.findByProps({ 'data-testid': 'codex-degradation-badge' });
    expect(btn.type).toBe('button');
    act(() => {
      btn.props.onClick({ stopPropagation });
    });
    expect(stopPropagation).toHaveBeenCalledTimes(1);
    expect(onClick).toHaveBeenCalledTimes(1);
    act(() => renderer.unmount());
  });

  it('hides CodexDegradationStatusCard completely in Panel Lite (managerServiceAvailable=false)', () => {
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexDegradationStatusCard
          managerServiceAvailable={false}
          summary={makeSummary()}
          onRunProbe={vi.fn()}
        />
      );
    });
    expect(renderer.toJSON()).toBeNull();
    act(() => renderer.unmount());
  });

  it('shows non-error Trial Hold banner when trialHold=true', () => {
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexDegradationStatusCard
          managerServiceAvailable
          trialHold
          summary={null}
          onRunProbe={vi.fn()}
        />
      );
    });
    const banner = renderer.root.findByProps({ 'data-testid': 'trial-hold-banner' });
    expect(extractText(banner)).toContain('trial_hold_uninitialized');
    expect(renderer.root.findAllByProps({ 'data-testid': 'degradation-card-probe-btn' })).toHaveLength(
      0
    );
    act(() => renderer.unmount());
  });
});
